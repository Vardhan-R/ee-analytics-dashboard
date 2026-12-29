package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/app"
	"ee-analytics/internal/collect"
	"ee-analytics/internal/config"
	"ee-analytics/internal/fixture"
	"ee-analytics/internal/metrics"
	"ee-analytics/internal/orchestrator"
	"ee-analytics/internal/storage"
)

func operator() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return "operator"
}

// ---------------------------------------------------------------- doctor

func (e *env) doctor(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	offline := fs.Bool("offline", false, "skip the read-only source access checks")
	if err := fs.Parse(args); err != nil {
		return app.ExitError
	}
	failed := false
	tw := tabwriter.NewWriter(e.out, 0, 4, 2, ' ', 0)
	row := func(status, check, detail string) {
		if status == "FAIL" {
			failed = true
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", status, check, detail)
	}
	row("PASS", "runtime", fmt.Sprintf("%s %s/%s, scraper %s, metrics %s", runtime.Version(), runtime.GOOS, runtime.GOARCH, version, metrics.Version))
	if out, err := exec.CommandContext(ctx, "git", "--version").Output(); err == nil {
		row("PASS", "git", strings.TrimSpace(string(out)))
	} else if e.cfg.Git.Enabled {
		row("FAIL", "git", "git not found in PATH (needed for line counts; install with `brew install git`)")
	} else {
		row("WARN", "git", "not found; git.enabled is false so LOC measures stay unavailable")
	}
	row("PASS", "configuration", fmt.Sprintf("%s (hash %s)", e.cfg.Path(), e.cfg.Hash()))

	// Credentials: presence only — values are never printed.
	cred := func(label, name string, required bool) {
		n := config.EnvName(name)
		switch {
		case n == "" && required:
			row("FAIL", label, "environment variable name not configured")
		case n == "":
			row("WARN", label, "not configured (placeholder)")
		case strings.TrimSpace(os.Getenv(n)) == "" && required:
			row("FAIL", label, n+" is not set in this shell (see README: launching from a shell that loaded your credentials)")
		case strings.TrimSpace(os.Getenv(n)) == "":
			row("WARN", label, n+" is not set")
		default:
			row("PASS", label, n+" is set")
		}
	}
	cred("credential: Azure DevOps", e.cfg.ADO.TokenEnv, true)
	cred("credential: JIRA", e.cfg.Jira.TokenEnv, true)
	o := e.cfg.Organisation
	switch {
	case config.EnvName(o.GraphTenantIDEnv) != "" && config.EnvName(o.GraphClientIDEnv) != "" && config.EnvName(o.GraphClientSecretEnv) != "":
		cred("credential: Graph tenant", o.GraphTenantIDEnv, true)
		cred("credential: Graph client id", o.GraphClientIDEnv, true)
		cred("credential: Graph client secret", o.GraphClientSecretEnv, true)
	case config.EnvName(o.GraphAccessTokenEnv) != "":
		cred("credential: Graph access token", o.GraphAccessTokenEnv, true)
	case o.GraphUseAzCLI:
		if _, err := exec.LookPath("az"); err != nil {
			row("FAIL", "credential: Graph", "graph_use_az_cli is true but `az` is not in PATH")
		} else {
			row("WARN", "credential: Graph", "Azure CLI delegated token (interactive only; provision an application identity for unattended runs)")
		}
	default:
		row("WARN", "credential: Graph", "no Graph authentication configured: hierarchy unavailable")
	}
	if e.cfg.Sonar.Enabled {
		cred("credential: SonarQube", e.cfg.Sonar.TokenEnv, true)
	} else {
		row("WARN", "source: SonarQube", "disabled (no connection details) — repository coverage and unit-test measures show N/A")
	}
	if len(e.cfg.Security.Feeds) == 0 {
		row("WARN", "source: security feed", "none configured — lifecycle vulnerability, dependency and secret measures show N/A")
	}

	// Database.
	dsn, origin := e.cfg.DatabaseURL()
	st, err := storage.Open(ctx, dsn)
	switch {
	case err != nil && storage.IsMissingDatabase(err):
		row("WARN", "database", "does not exist yet (URL from "+origin+"): run `scraper bootstrap`")
	case err != nil:
		row("FAIL", "database", fmt.Sprintf("URL from %s: %v", origin, err))
	default:
		defer st.Close()
		var ver string
		_ = st.Pool.QueryRow(ctx, `SHOW server_version`).Scan(&ver)
		pending, perr := st.PendingMigrations(ctx)
		switch {
		case perr != nil:
			row("FAIL", "database", perr.Error())
		case len(pending) > 0:
			row("WARN", "database", fmt.Sprintf("PostgreSQL %s reachable (URL from %s); %d migrations pending: run `scraper bootstrap`", ver, origin, len(pending)))
		default:
			row("PASS", "database", fmt.Sprintf("PostgreSQL %s reachable (URL from %s); schema up to date", ver, origin))
			var locks, unfinished int
			_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM scope_lock WHERE expires_at > now()`).Scan(&locks)
			_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM sync_run WHERE status IN ('RUNNING','PARTIAL','FAILED') AND mode = 'backfill'`).Scan(&unfinished)
			if locks > 0 || unfinished > 0 {
				row("WARN", "runs", fmt.Sprintf("%d active run locks, %d unfinished backfill runs (see `scraper status`)", locks, unfinished))
			}
		}
	}
	if e.cfg.Git.Enabled {
		dir := e.cfg.GitDataDir()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			row("FAIL", "git data directory", err.Error())
		} else {
			row("PASS", "git data directory", dir)
		}
	}

	// Source access: one or two read-only requests per source.
	if !*offline {
		deps, _ := app.Build(e.cfg, st, e.log)
		for _, src := range []string{collect.SrcADO, collect.SrcJira, collect.SrcGraph} {
			if reason, bad := deps.Unavailable[src]; bad {
				row("FAIL", "access: "+src, reason)
			}
		}
		cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		if deps.ADO != nil {
			if _, name, err := deps.ADO.CheckAuth(cctx); err != nil {
				row("FAIL", "access: ado", err.Error())
			} else if repos, err := deps.ADO.ListRepositories(cctx); err != nil {
				row("FAIL", "access: ado", "authenticated, but listing repositories of "+e.cfg.ADO.Project+" failed: "+err.Error())
			} else {
				_ = name
				row("PASS", "access: ado", fmt.Sprintf("authenticated; %d repositories visible in project %s", len(repos), e.cfg.ADO.Project))
			}
		}
		if deps.Jira != nil {
			info, err := deps.Jira.ServerInfo(cctx)
			if err != nil {
				row("FAIL", "access: jira", err.Error())
			} else if me, err := deps.Jira.Myself(cctx); err != nil {
				row("FAIL", "access: jira", err.Error())
			} else {
				row("PASS", "access: jira", fmt.Sprintf("%s deployment; authenticated; JQL dates use account time zone %s", info.Deployment, me.TimeZone))
			}
		}
		if deps.Graph != nil {
			if u, err := deps.Graph.GetUser(cctx, e.cfg.Organisation.EVPEmailOrObjectID); err != nil {
				row("FAIL", "access: graph", "root lookup failed: "+err.Error())
			} else {
				row("PASS", "access: graph", "hierarchy root resolved to one directory user (object id "+u.ID[:8]+"…)")
			}
		}
	}
	tw.Flush()
	if failed {
		fmt.Fprintln(e.out, "\ndoctor: at least one required check failed")
		return app.ExitError
	}
	fmt.Fprintln(e.out, "\ndoctor: no blocking problem found")
	return app.ExitOK
}

// ---------------------------------------------------------------- status

func (e *env) status(ctx context.Context) int {
	st, err := e.open(ctx)
	if err != nil {
		return e.fail(err)
	}
	defer st.Close()
	tw := tabwriter.NewWriter(e.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "RUN\tMODE\tSTATUS\tCUTOFF\tSTARTED\tFINISHED\tUNITS done/failed/total")
	rows, err := st.Pool.Query(ctx, `
		SELECT r.id, r.mode, r.status, r.cutoff, r.started_at, r.finished_at,
		       count(u.id) FILTER (WHERE u.status = 'COMPLETED'), count(u.id) FILTER (WHERE u.status = 'FAILED'), count(u.id)
		FROM sync_run r LEFT JOIN work_unit u ON u.run_id = r.id GROUP BY r.id ORDER BY r.id DESC LIMIT 8`)
	if err != nil {
		return e.fail(err)
	}
	var latest int64
	for rows.Next() {
		var id int64
		var mode, status string
		var cutoff, started time.Time
		var finished *time.Time
		var done, failedN, total int
		if err := rows.Scan(&id, &mode, &status, &cutoff, &started, &finished, &done, &failedN, &total); err != nil {
			rows.Close()
			return e.fail(err)
		}
		if latest == 0 {
			latest = id
		}
		fin := "-"
		if finished != nil {
			fin = finished.UTC().Format("2006-01-02 15:04Z")
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%d/%d/%d\n", id, mode, status, cutoff.UTC().Format("2006-01-02 15:04Z"),
			started.UTC().Format("2006-01-02 15:04Z"), fin, done, failedN, total)
	}
	rows.Close()
	tw.Flush()
	if latest != 0 {
		eng := orchestrator.New(st, e.log, app.EngineSettings(e.cfg))
		stages, err := eng.Progress(ctx, latest)
		if err == nil && len(stages) > 0 {
			fmt.Fprintf(e.out, "\nstages of run %d:\n", latest)
			for _, s := range stages {
				last := "-"
				if s.LastCheckpoint != nil {
					last = s.LastCheckpoint.UTC().Format("2006-01-02 15:04:05Z")
				}
				fmt.Fprintf(e.out, "  %-18s %-11s %d/%d  failed %d  retrying %d  records %d  last checkpoint %s\n", s.Stage, s.Status(), s.Completed, s.Total,
					s.Failed, s.Retrying, s.Items, last)
			}
			frows, err := st.Pool.Query(ctx, `SELECT kind, scope_key, attempts, COALESCE(error,'') FROM work_unit WHERE run_id = $1 AND status = 'FAILED' ORDER BY id LIMIT 15`, latest)
			if err == nil {
				for frows.Next() {
					var kind, scope, msg string
					var attempts int
					if frows.Scan(&kind, &scope, &attempts, &msg) == nil {
						fmt.Fprintf(e.out, "  failed: %s %s (attempts %d): %s\n", kind, scope, attempts, msg)
					}
				}
				frows.Close()
			}
		}
	}
	var cps, retired int
	var oldest, newest *time.Time
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE retired_at IS NULL), min(high_water) FILTER (WHERE retired_at IS NULL),
		max(high_water) FILTER (WHERE retired_at IS NULL), count(*) FILTER (WHERE retired_at IS NOT NULL) FROM checkpoint`).
		Scan(&cps, &oldest, &newest, &retired)
	fmt.Fprintf(e.out, "\ncheckpoints: %d scopes with a completed backfill", cps)
	if oldest != nil {
		fmt.Fprintf(e.out, " (high-water marks from %s to %s)", oldest.UTC().Format("2006-01-02 15:04Z"), newest.UTC().Format("2006-01-02 15:04Z"))
	}
	if retired > 0 {
		fmt.Fprintf(e.out, "; %d retired (scope no longer collected, kept for a possible return)", retired)
	}
	fmt.Fprintln(e.out)
	if ds, err := metrics.LoadPublished(ctx, st); err == nil {
		fmt.Fprintf(e.out, "published metrics: run %d, %s, cutoff %s, published %s\n", ds.RunID, ds.Version, ds.Cutoff.Format(time.RFC3339),
			ds.PublishedAt.UTC().Format(time.RFC3339))
		cov := ds.Coverage(false)
		ctw := tabwriter.NewWriter(e.out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(ctw, "SOURCE\tSTREAM\tSCOPES\tOK\tPARTIAL\tFAILED\tUNAVAILABLE\tDATA THROUGH\tSAMPLE\tGAPS")
		for _, g := range cov.Groups {
			through := "-"
			if g.DataThrough != nil {
				through = g.DataThrough.UTC().Format("2006-01-02 15:04Z")
			}
			fmt.Fprintf(ctw, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%s\t%d\t%d\n", g.Source, g.Stream, g.Scopes, g.OK, g.Partial, g.Failed, g.Unavailable, through, g.Sample, g.Gaps)
		}
		ctw.Flush()
	} else {
		fmt.Fprintln(e.out, "published metrics: none yet")
	}
	return app.ExitOK
}

// ---------------------------------------------------------------- branch rules

func (e *env) branch(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return e.fail(errors.New("usage: branch list | branch set --repo NAME --ref refs/heads/X [--from DATE] --reason TEXT"))
	}
	st, err := e.open(ctx)
	if err != nil {
		return e.fail(err)
	}
	defer st.Close()
	switch args[0] {
	case "list":
		tw := tabwriter.NewWriter(e.out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "REPOSITORY\tSTATUS\tDEFAULT REF\tCONTRIBUTION BRANCH\tORIGIN\tINFERENCE\tSAMPLE\tTOP TARGETS")
		rows, err := st.Pool.Query(ctx, `
			SELECT r.name, r.status, COALESCE(r.default_ref,'-'),
			       COALESCE((SELECT string_agg(c.ref || CASE WHEN c.effective_from > '-infinity' THEN ' (from ' || to_char(c.effective_from AT TIME ZONE 'UTC','YYYY-MM-DD') || ')' ELSE '' END, ' → ' ORDER BY c.effective_from, c.id)
			                 FROM contribution_branch c WHERE c.repo_id = r.id), '-'),
			       COALESCE((SELECT c.origin FROM contribution_branch c WHERE c.repo_id = r.id ORDER BY c.effective_from DESC, c.id DESC LIMIT 1), '-'),
			       COALESCE(i.status,'-'), COALESCE(i.sample,0), COALESCE(i.distribution::text,'[]')
			FROM repo r LEFT JOIN LATERAL (SELECT status, sample, distribution FROM branch_inference b WHERE b.repo_id = r.id ORDER BY at DESC, id DESC LIMIT 1) i ON true
			ORDER BY lower(r.name)`)
		if err != nil {
			return e.fail(err)
		}
		defer rows.Close()
		for rows.Next() {
			var name, status, def, contrib, origin, inf, dist string
			var sample int
			if err := rows.Scan(&name, &status, &def, &contrib, &origin, &inf, &sample, &dist); err != nil {
				return e.fail(err)
			}
			if len(dist) > 110 {
				dist = dist[:110] + "…"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n", name, status, def, contrib, origin, inf, sample, dist)
		}
		tw.Flush()
		return app.ExitOK
	case "set":
		fs := flag.NewFlagSet("branch set", flag.ContinueOnError)
		repo := fs.String("repo", "", "repository name or Azure DevOps repository id")
		ref := fs.String("ref", "", "full ref name, e.g. refs/heads/main")
		from := fs.String("from", "", "effective from (UTC); omit to replace the setting since inception")
		reason := fs.String("reason", "", "why (stored in the audit log)")
		if err := fs.Parse(args[1:]); err != nil {
			return app.ExitError
		}
		if *repo == "" || *ref == "" || *reason == "" {
			return e.fail(errors.New("branch set needs --repo, --ref and --reason"))
		}
		at, err := optDate(*from)
		if err != nil {
			return e.fail(fmt.Errorf("--from: %w", err))
		}
		var id int64
		var name string
		err = st.Pool.QueryRow(ctx, `SELECT id, name FROM repo WHERE name = $1 OR ado_repo_id = lower($1) ORDER BY (ado_repo_id = lower($1)) DESC LIMIT 1`, *repo).Scan(&id, &name)
		if errors.Is(err, pgx.ErrNoRows) {
			return e.fail(fmt.Errorf("repository %q has not been discovered", *repo))
		}
		if err != nil {
			return e.fail(err)
		}
		if err := st.Tx(ctx, func(tx pgx.Tx) error {
			return storage.SetContributionBranch(ctx, tx, id, *ref, at, *reason, operator())
		}); err != nil {
			return e.fail(err)
		}
		fmt.Fprintf(e.out, "contribution branch of %s set to %s", name, *ref)
		if at != nil {
			fmt.Fprintf(e.out, " from %s", at.Format(time.RFC3339))
		} else {
			fmt.Fprint(e.out, " since inception")
		}
		fmt.Fprintln(e.out, " (audited).\nPublished metrics are unchanged until you run `scraper recompute`: historical recomputation is explicit.")
		return app.ExitOK
	}
	return e.fail(fmt.Errorf("unknown branch subcommand %q", args[0]))
}

// ---------------------------------------------------------------- JIRA status classification

func splitIDs(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (e *env) jira(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return e.fail(errors.New("usage: jira statuses --project KEY | jira approve --project KEY [--pausing … --terminal … --excluded-status … --excluded-resolution …]"))
	}
	fs := flag.NewFlagSet("jira "+args[0], flag.ContinueOnError)
	project := fs.String("project", "", "project key")
	pausing := fs.String("pausing", "", "comma-separated status ids in which the timer pauses")
	terminal := fs.String("terminal", "", "comma-separated terminal (resolved/closed) status ids")
	exStatus := fs.String("excluded-status", "", "comma-separated terminal status ids excluded from averages (Duplicate, Not a Bug, …)")
	exRes := fs.String("excluded-resolution", "", "comma-separated resolution ids excluded from averages")
	if err := fs.Parse(args[1:]); err != nil {
		return app.ExitError
	}
	st, err := e.open(ctx)
	if err != nil {
		return e.fail(err)
	}
	defer st.Close()
	site := e.cfg.Jira.SiteURL
	if args[0] == "statuses" && *project == "" {
		tw := tabwriter.NewWriter(e.out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "PROJECT\tNAME\tBUGS\tMAPPING\tVERSION")
		rows, err := st.Pool.Query(ctx, `
			SELECT p.key, p.name, (SELECT count(*) FROM jira_issue i WHERE i.site = p.site AND i.project_id = p.project_id AND i.is_bug AND i.in_scope),
			       COALESCE((SELECT c.state FROM jira_status_config c WHERE c.site = p.site AND c.project_id = p.project_id AND c.state IN ('APPROVED','PROPOSED') ORDER BY (c.state='APPROVED') DESC, c.version DESC LIMIT 1), 'NONE'),
			       COALESCE((SELECT c.version FROM jira_status_config c WHERE c.site = p.site AND c.project_id = p.project_id AND c.state IN ('APPROVED','PROPOSED') ORDER BY (c.state='APPROVED') DESC, c.version DESC LIMIT 1), 0)
			FROM jira_project p WHERE p.site = $1 ORDER BY 3 DESC, 1`, site)
		if err != nil {
			return e.fail(err)
		}
		defer rows.Close()
		for rows.Next() {
			var key, name, state string
			var bugs, ver int
			if err := rows.Scan(&key, &name, &bugs, &state, &ver); err != nil {
				return e.fail(err)
			}
			fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%d\n", key, name, bugs, state, ver)
		}
		tw.Flush()
		fmt.Fprintln(e.out, "\nInspect one project with `scraper jira statuses --project KEY`; durations are incomplete until its mapping is APPROVED.")
		return app.ExitOK
	}
	if *project == "" {
		return e.fail(errors.New("--project is required"))
	}
	var pid string
	if err := st.Pool.QueryRow(ctx, `SELECT project_id FROM jira_project WHERE site = $1 AND upper(key) = upper($2)`, site, *project).Scan(&pid); err != nil {
		return e.fail(fmt.Errorf("project %s has not been discovered on %s (run `scraper discover`)", *project, site))
	}
	cur, err := storage.CurrentStatusConfig(ctx, st.Pool, site, pid)
	if err != nil {
		return e.fail(err)
	}
	has := func(list []string, id string) string {
		for _, x := range list {
			if x == id {
				return "yes"
			}
		}
		return ""
	}
	switch args[0] {
	case "statuses":
		if cur == nil {
			cur = &storage.StatusConfigRow{State: "NONE"}
		}
		fmt.Fprintf(e.out, "project %s — mapping %s (version %d, origin %s)\n\n", strings.ToUpper(*project), cur.State, cur.Version, cur.Origin)
		tw := tabwriter.NewWriter(e.out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "STATUS ID\tNAME\tCATEGORY\tSEEN IN\tBUGS NOW\tTIMER PAUSES\tTERMINAL\tEXCLUDED")
		rows, err := st.Pool.Query(ctx, `
			SELECT ps.status_id, COALESCE(s.name,'?'), COALESCE(s.category_key,'?'), ps.origin,
			       (SELECT count(*) FROM jira_issue i WHERE i.site = ps.site AND i.project_id = ps.project_id AND i.status_id = ps.status_id AND i.is_bug AND i.in_scope)
			FROM jira_project_status ps LEFT JOIN jira_status s ON s.site = ps.site AND s.status_id = ps.status_id
			WHERE ps.site = $1 AND ps.project_id = $2 ORDER BY 3, 2`, site, pid)
		if err != nil {
			return e.fail(err)
		}
		for rows.Next() {
			var id, name, cat, origin string
			var n int
			if err := rows.Scan(&id, &name, &cat, &origin, &n); err != nil {
				rows.Close()
				return e.fail(err)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n", id, name, cat, origin, n, has(cur.Pausing, id), has(cur.Terminal, id), has(cur.ExcludedStatus, id))
		}
		rows.Close()
		tw.Flush()
		fmt.Fprintln(e.out, "\nresolutions (excluded = left out of averages):")
		rrows, err := st.Pool.Query(ctx, `SELECT resolution_id, name FROM jira_resolution WHERE site = $1 ORDER BY 2`, site)
		if err == nil {
			for rrows.Next() {
				var id, name string
				if rrows.Scan(&id, &name) == nil {
					mark := ""
					if has(cur.ExcludedResolution, id) == "yes" {
						mark = "  [excluded]"
					}
					fmt.Fprintf(e.out, "  %s  %s%s\n", id, name, mark)
				}
			}
			rrows.Close()
		}
		fmt.Fprintf(e.out, "\nApprove as shown:   scraper jira approve --project %s\n", strings.ToUpper(*project))
		fmt.Fprintf(e.out, "Approve explicitly: scraper jira approve --project %s --pausing %s --terminal %s --excluded-status %s --excluded-resolution %s\n",
			strings.ToUpper(*project), strings.Join(cur.Pausing, ","), strings.Join(cur.Terminal, ","), strings.Join(cur.ExcludedStatus, ","), strings.Join(cur.ExcludedResolution, ","))
		return app.ExitOK
	case "approve":
		next := storage.StatusConfigRow{Site: site, ProjectID: pid, State: "APPROVED", Origin: "operator"}
		given := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
		if cur == nil && !(given["pausing"] && given["terminal"]) {
			return e.fail(errors.New("no proposed mapping exists for this project yet: pass at least --pausing and --terminal"))
		}
		if cur != nil { // a list that is not given keeps its current value; an explicitly empty flag clears it
			next.Pausing, next.Terminal, next.ExcludedStatus, next.ExcludedResolution = cur.Pausing, cur.Terminal, cur.ExcludedStatus, cur.ExcludedResolution
		}
		if given["pausing"] {
			next.Pausing = splitIDs(*pausing)
		}
		if given["terminal"] {
			next.Terminal = splitIDs(*terminal)
		}
		if given["excluded-status"] {
			next.ExcludedStatus = splitIDs(*exStatus)
		}
		if given["excluded-resolution"] {
			next.ExcludedResolution = splitIDs(*exRes)
		}
		set := func(ids []string) map[string]bool {
			m := map[string]bool{}
			for _, id := range ids {
				m[id] = true
			}
			return m
		}
		if err := (metrics.StatusConfig{Pausing: set(next.Pausing), Terminal: set(next.Terminal), ExcludedStatus: set(next.ExcludedStatus)}).Validate(); err != nil {
			return e.fail(err)
		}
		var changed bool
		if err := st.Tx(ctx, func(tx pgx.Tx) error {
			var err error
			changed, err = storage.PutStatusConfig(ctx, tx, next, operator())
			return err
		}); err != nil {
			return e.fail(err)
		}
		if !changed {
			// Same values: record that the operator reviewed the current status and resolution lists again, so that
			// statuses and resolutions first seen since the last approval stop being flagged as unclassified.
			if err := st.Tx(ctx, func(tx pgx.Tx) error {
				_, err := storage.ReapproveStatusConfig(ctx, tx, site, pid, operator())
				return err
			}); err != nil {
				return e.fail(err)
			}
			fmt.Fprintf(e.out, "mapping of %s re-approved with unchanged values (audited): statuses and resolutions seen so far now count as classified.\nRun `scraper recompute` to apply.\n", strings.ToUpper(*project))
			return app.ExitOK
		}
		fmt.Fprintf(e.out, "status mapping of %s approved (audited). Run `scraper recompute` to apply it to the published metrics.\n", strings.ToUpper(*project))
		return app.ExitOK
	}
	return e.fail(fmt.Errorf("unknown jira subcommand %q", args[0]))
}

// ---------------------------------------------------------------- identity mapping

func (e *env) identity(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return e.fail(errors.New("usage: identity list [--class C] | identity map --id N --person EMAIL_OR_OBJECT_ID | identity bot --id N | identity external --id N"))
	}
	fs := flag.NewFlagSet("identity "+args[0], flag.ContinueOnError)
	class := fs.String("class", "", "UNMATCHED, AMBIGUOUS or OUTSIDE (default: all three)")
	id := fs.Int64("id", 0, "identity id (first column of `identity list`)")
	person := fs.String("person", "", "verified e-mail/UPN or Entra object id of the person")
	if err := fs.Parse(args[1:]); err != nil {
		return app.ExitError
	}
	st, err := e.open(ctx)
	if err != nil {
		return e.fail(err)
	}
	defer st.Close()
	switch args[0] {
	case "list":
		classes := []string{"UNMATCHED", "AMBIGUOUS", "OUTSIDE"}
		if *class != "" {
			classes = []string{strings.ToUpper(*class)}
		}
		rows, err := st.Pool.Query(ctx, `
			SELECT a.identity_id, i.source, a.class, a.method, a.label,
			       (SELECT count(*) FROM m_commit c WHERE c.run_id = a.run_id AND c.identity_id = a.identity_id AND c.counted),
			       (SELECT count(*) FROM m_pr p WHERE p.run_id = a.run_id AND p.identity_id = a.identity_id)
			FROM m_actor a JOIN identity i ON i.id = a.identity_id
			WHERE a.run_id = (SELECT id FROM metric_run WHERE status = 'PUBLISHED') AND a.class = ANY($1)
			ORDER BY 6 DESC, 7 DESC, 1 LIMIT 500`, classes)
		if err != nil {
			return e.fail(err)
		}
		defer rows.Close()
		tw := tabwriter.NewWriter(e.out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tSOURCE\tCLASS\tCOMMITS\tPRS\tIDENTITY\tPROVENANCE")
		n := 0
		for rows.Next() {
			var iid int64
			var source, cls, method, label string
			var commits, prs int
			if err := rows.Scan(&iid, &source, &cls, &method, &label, &commits, &prs); err != nil {
				return e.fail(err)
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%d\t%d\t%s\t%s\n", iid, source, cls, commits, prs, label, method)
			n++
		}
		tw.Flush()
		if n == 0 {
			fmt.Fprintln(e.out, "no identities in these classes in the published metric run (run `scraper recompute` after collection)")
		}
		return app.ExitOK
	case "map", "bot", "external":
		if *id == 0 {
			return e.fail(errors.New("--id is required"))
		}
		var exists bool
		if err := st.Pool.QueryRow(ctx, `SELECT true FROM identity WHERE id = $1`, *id).Scan(&exists); err != nil {
			return e.fail(fmt.Errorf("identity %d does not exist", *id))
		}
		kind := map[string]string{"map": "PERSON", "bot": "BOT", "external": "EXTERNAL"}[args[0]]
		var pid *int64
		if kind == "PERSON" {
			if *person == "" {
				return e.fail(errors.New("--person is required (verified e-mail/UPN or Entra object id; display names are not accepted)"))
			}
			rows, err := st.Pool.Query(ctx, `SELECT id FROM person WHERE object_id = lower($1) OR lower(mail) = lower($1) OR lower(upn) = lower($1)`, *person)
			if err != nil {
				return e.fail(err)
			}
			ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
			if err != nil {
				return e.fail(err)
			}
			if len(ids) != 1 {
				return e.fail(fmt.Errorf("%q matches %d people; use the Entra object id", *person, len(ids)))
			}
			pid = &ids[0]
		}
		err := st.Tx(ctx, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE identity_mapping SET effective_to = now() WHERE identity_id = $1 AND effective_to IS NULL`, *id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO identity_mapping (identity_id, kind, person_id, provenance, created_by, effective_from)
				VALUES ($1,$2,$3,$4,$5,'-infinity')`, *id, kind, pid, "operator mapping via CLI", operator()); err != nil {
				return err
			}
			return storage.Audit(ctx, tx, operator(), "identity."+args[0], fmt.Sprintf("identity:%d", *id), map[string]any{"kind": kind, "person_id": pid})
		})
		if err != nil {
			return e.fail(err)
		}
		fmt.Fprintf(e.out, "identity %d mapped as %s (audited). Run `scraper recompute` to apply.\n", *id, kind)
		return app.ExitOK
	}
	return e.fail(fmt.Errorf("unknown identity subcommand %q", args[0]))
}

// ---------------------------------------------------------------- recovery

func (e *env) runs(ctx context.Context, args []string) int {
	if len(args) != 2 || args[0] != "abandon" {
		return e.fail(errors.New("usage: runs abandon ID"))
	}
	st, err := e.open(ctx)
	if err != nil {
		return e.fail(err)
	}
	defer st.Close()
	var locked int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM scope_lock WHERE run_id = $1::bigint AND expires_at > now()`, args[1]).Scan(&locked); err != nil {
		return e.fail(fmt.Errorf("run id: %w", err))
	}
	if locked > 0 {
		return e.fail(errors.New("that run still holds live locks: a scraper process appears to be working on it"))
	}
	tag, err := st.Pool.Exec(ctx, `UPDATE sync_run SET status = 'CANCELLED', finished_at = COALESCE(finished_at, now()), error = 'abandoned by operator'
		WHERE id = $1::bigint AND status IN ('RUNNING','PARTIAL','FAILED')`, args[1])
	if err != nil {
		return e.fail(err)
	}
	if tag.RowsAffected() == 0 {
		return e.fail(errors.New("no unfinished run with that id"))
	}
	_ = storage.Audit(ctx, st.Pool, operator(), "run.abandon", "run:"+args[1], map[string]any{})
	fmt.Fprintln(e.out, "run abandoned; collected data is kept, checkpoints are unchanged")
	return app.ExitOK
}

func (e *env) unlock(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("unlock", flag.ContinueOnError)
	force := fs.Bool("force", false, "remove every run lock, including live ones")
	if err := fs.Parse(args); err != nil {
		return app.ExitError
	}
	st, err := e.open(ctx)
	if err != nil {
		return e.fail(err)
	}
	defer st.Close()
	n, err := orchestrator.ForceUnlock(ctx, st.Pool, !*force)
	if err != nil {
		return e.fail(err)
	}
	_ = storage.Audit(ctx, st.Pool, operator(), "locks.release", "scope_lock", map[string]any{"force": *force, "released": n})
	fmt.Fprintf(e.out, "%d locks released\n", n)
	return app.ExitOK
}

// ---------------------------------------------------------------- demo data and bounded probe

func siblingDSN(dsn, suffix string) (string, string, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return "", "", err
	}
	name := cfg.Database + suffix
	i := strings.LastIndex(dsn, "/"+cfg.Database)
	if i < 0 {
		return "", "", fmt.Errorf("cannot derive a sibling database name from the configured URL")
	}
	return dsn[:i] + "/" + name + dsn[i+1+len(cfg.Database):], name, nil
}

// demo fills a separate, clearly named database with SYNTHETIC data to preview the dashboard.
func (e *env) demo(ctx context.Context, args []string) int {
	dsn, _ := e.cfg.DatabaseURL()
	demoDSN, name, err := siblingDSN(dsn, "_demo")
	if err != nil {
		return e.fail(err)
	}
	st, res, err := storage.Bootstrap(ctx, demoDSN)
	if err != nil {
		return e.fail(err)
	}
	defer st.Close()
	var existing int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM person`).Scan(&existing)
	if existing > 0 {
		// Keep the data, refresh the derived metrics with the current metric definitions at the same cutoff.
		prev := time.Now().UTC().Truncate(time.Hour)
		var published *time.Time
		if err := st.Pool.QueryRow(ctx, `SELECT max(cutoff) FROM metric_run WHERE status = 'PUBLISHED'`).Scan(&published); err == nil && published != nil {
			prev = published.UTC()
		}
		if _, err := (&metrics.Recomputer{Store: st, Cfg: fixture.DemoConfig(e.cfg), Log: e.log}).Recompute(ctx, prev, "demo"); err != nil {
			return e.fail(err)
		}
		fmt.Fprintf(e.out, "database %s already holds synthetic demo data; its metrics were recomputed. Serve it with:\n  ENGINEERING_EXCELLENCE_DATABASE_URL=%s scraper serve\n", name, demoDSN)
		return app.ExitOK
	}
	cutoff := time.Now().UTC().Truncate(time.Hour)
	cfg := fixture.Demo(ctx, st, cutoff, e.cfg)
	if _, err := (&metrics.Recomputer{Store: st, Cfg: cfg, Log: e.log}).Recompute(ctx, cutoff, "demo"); err != nil {
		return e.fail(err)
	}
	fmt.Fprintf(e.out, "synthetic demo data written to database %s (created: %v). Nothing in it describes real people or systems.\n", name, res.CreatedDatabase)
	fmt.Fprintf(e.out, "serve it with:\n  ENGINEERING_EXCELLENCE_DATABASE_URL=%s scraper serve\n", demoDSN)
	return app.ExitOK
}

// probe runs the real pipeline on a deliberately small, recent slice of the live sources into a separate
// database: the seed repository only, a short window, a capped hierarchy. Read-only on every source.
func (e *env) probe(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	days := fs.Int("days", 14, "how many days back the probe window reaches")
	people := fs.Int("max-people", 40, "cap on hierarchy traversal (the snapshot is then marked partial)")
	scanDays := fs.Int("scan-days", 3, "how many days of CI scan runs to read")
	if err := fs.Parse(args); err != nil {
		return app.ExitError
	}
	if *days < 1 || *days > 60 {
		return e.fail(errors.New("--days must be between 1 and 60: the probe is meant to stay small"))
	}
	cfg := *e.cfg
	seed := ""
	if !config.IsPlaceholder(cfg.ADO.SeedRepositoryURL) {
		parts := strings.Split(strings.TrimRight(cfg.ADO.SeedRepositoryURL, "/"), "/")
		seed = parts[len(parts)-1]
	}
	if seed == "" {
		return e.fail(errors.New("ado.seed_repository_url is required for a bounded probe"))
	}
	cfg.ADO.RepositoryInclude = []string{seed}
	cfg.Organisation.MaxPeople = *people
	cfg.Security.VeracodeCI.LookbackDays = *scanDays
	cfg.Git.DataDir = cfg.GitDataDir() // same clones as the real run: the seed clone is reused later
	dsn, _ := e.cfg.DatabaseURL()
	probeDSN, name, err := siblingDSN(dsn, "_probe")
	if err != nil {
		return e.fail(err)
	}
	st, _, err := storage.Bootstrap(ctx, probeDSN)
	if err != nil {
		return e.fail(err)
	}
	defer st.Close()
	deps, clients := app.Build(&cfg, st, e.log)
	for _, src := range collect.AllSources {
		if reason, bad := deps.Unavailable[src]; bad {
			fmt.Fprintf(e.out, "probe: %s skipped — %s\n", src, reason)
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	from := now.AddDate(0, 0, -*days)
	fmt.Fprintf(e.out, "bounded live probe: repository %q, window %s … %s, hierarchy capped at %d people, scans of %d days → database %s\n\n",
		seed, from.Format("2006-01-02"), now.Format("2006-01-02"), *people, *scanDays, name)
	sum, err := app.Run(ctx, &cfg, st, e.log, deps, app.RunOptions{Mode: orchestrator.ModeRepair, From: &from, To: &now, Out: e.out, TTY: e.tty})
	app.PrintSummary(e.out, sum, clients)
	app.PrintDBStats(e.out, st)
	if err != nil {
		return e.fail(err)
	}
	// Sanitised result counts only.
	counts := []struct{ label, q string }{
		{"people in (partial) snapshot", `SELECT COALESCE((SELECT person_count FROM org_snapshot ORDER BY id DESC LIMIT 1),0)`},
		{"repositories stored", `SELECT count(*) FROM repo`},
		{"pull requests", `SELECT count(*) FROM pull_request`},
		{"… with complete review history", `SELECT count(*) FROM pull_request WHERE detail_status = 'COMPLETE'`},
		{"PR iterations", `SELECT count(*) FROM pr_iteration`},
		{"… with content signature", `SELECT count(*) FROM pr_iteration WHERE sig_status = 'OK'`},
		{"review threads", `SELECT count(*) FROM pr_thread`},
		{"vote events", `SELECT count(*) FROM pr_thread WHERE thread_type = 'VoteUpdate'`},
		{"ADO identities resolved to Entra ids", `SELECT count(*) FROM identity WHERE source = 'ado' AND entra_object_id IS NOT NULL`},
		{"commits on default ref", `SELECT count(*) FROM commit_ref WHERE removed_at IS NULL`},
		{"commits with line statistics", `SELECT count(*) FROM commit_stat WHERE status = 'MEASURED'`},
		{"PR diffs measured", `SELECT count(*) FROM pr_loc WHERE status = 'MEASURED'`},
		{"PR diffs unavailable/ambiguous", `SELECT count(*) FROM pr_loc WHERE status <> 'MEASURED'`},
		{"CI scan runs", `SELECT count(*) FROM ci_scan`},
		{"… with parsed findings", `SELECT count(*) FROM ci_scan WHERE evidence_status = 'OK'`},
		{"JIRA bugs", `SELECT count(*) FROM jira_issue WHERE is_bug`},
		{"… with complete history", `SELECT count(*) FROM jira_issue WHERE is_bug AND history_status = 'COMPLETE'`},
		{"JIRA status transitions", `SELECT count(*) FROM jira_change WHERE field = 'status'`},
		{"QA test cases", `SELECT count(*) FROM qa_test_case`},
		{"raw payload versions", `SELECT count(*) FROM raw_payload`},
	}
	fmt.Fprintln(e.out, "\nprobe result (counts only):")
	for _, c := range counts {
		var n int64
		if err := st.Pool.QueryRow(ctx, c.q).Scan(&n); err == nil {
			fmt.Fprintf(e.out, "  %-40s %d\n", c.label, n)
		}
	}
	var autoOpts []string
	rows, err := st.Pool.Query(ctx, `SELECT option_id || ' = ' || value FROM jira_option WHERE field_id = $1 ORDER BY 1`, cfg.QA.AutomationFieldID)
	if err == nil {
		autoOpts, _ = pgx.CollectRows(rows, pgx.RowTo[string])
	}
	if len(autoOpts) > 0 {
		sort.Strings(autoOpts)
		fmt.Fprintf(e.out, "  automation field options seen (map them in qa.automation_map): %s\n", strings.Join(autoOpts, "; "))
	}
	fmt.Fprintf(e.out, "\ninspect it with:\n  ENGINEERING_EXCELLENCE_DATABASE_URL=%s scraper status\n  ENGINEERING_EXCELLENCE_DATABASE_URL=%s scraper serve\n", probeDSN, probeDSN)
	return app.ExitCode(sum, nil)
}
