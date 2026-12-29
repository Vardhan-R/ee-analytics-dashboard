package collect

import (
	"context"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/config"
	"ee-analytics/internal/jira"
	"ee-analytics/internal/orchestrator"
)

// PlanLine is one row of a dry-run plan.
type PlanLine struct {
	Source, Scope, Action, Estimate string
}

// PlanReport is the outcome of a dry run: what a run would do and roughly what it would cost.
// Building it performs a handful of read-only discovery calls and writes nothing anywhere.
type PlanReport struct {
	Mode     string
	Cutoff   time.Time
	Lines    []PlanLine
	Warnings []string
	Requests int // remote read requests spent on the plan itself
}

func human(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(bytes)/float64(div), "KMGT"[exp])
}

// DryRun describes a backfill or sync without starting it.
func (d *Deps) DryRun(ctx context.Context, mode string, sources []string, cutoff time.Time) (*PlanReport, error) {
	rep := &PlanReport{Mode: mode, Cutoff: cutoff}
	want := func(s string) bool {
		if len(sources) == 0 {
			return true
		}
		for _, x := range sources {
			if x == s {
				return true
			}
		}
		return false
	}
	add := func(source, scope, action, estimate string) {
		rep.Lines = append(rep.Lines, PlanLine{source, scope, action, estimate})
	}
	for _, src := range AllSources {
		if want(src) && !d.Available(src) {
			reason := d.Unavailable[src]
			if reason == "" {
				reason = "not configured"
			}
			add(src, "-", "skipped", "source unavailable: "+reason)
		}
	}

	if want(SrcGraph) && d.Graph != nil {
		var people int
		_ = d.Store.Pool.QueryRow(ctx, `SELECT COALESCE((SELECT person_count FROM org_snapshot ORDER BY taken_at DESC LIMIT 1), 0)`).Scan(&people)
		est := "1 request per person (full recursive snapshot); size unknown until traversal"
		if people > 0 {
			est = fmt.Sprintf("≈ %d requests (last snapshot had %d people)", people+1, people)
		}
		add(SrcGraph, "hierarchy under "+d.Cfg.Organisation.EVPEmailOrObjectID, "full snapshot", est)
	}

	if want(SrcADO) && d.ADO != nil {
		repos, err := d.ADO.ListRepositories(ctx)
		rep.Requests++
		if err != nil {
			return nil, fmt.Errorf("plan: list repositories: %w", err)
		}
		var full, incr, empty, disabled int
		var cloneBytes int64
		var prKnown int64
		for _, r := range repos {
			if !strings.EqualFold(r.ProjectName, d.Cfg.ADO.Project) || !d.repoAllowed(r.Name) {
				continue
			}
			switch {
			case r.IsDisabled:
				disabled++
				continue
			case r.DefaultBranch == "":
				empty++
			}
			cp, err := orchestrator.GetCheckpoint(ctx, d.Store.Pool, SrcADO, repoScope(strings.ToLower(r.ID)), StreamPRs)
			if err != nil {
				return nil, err
			}
			if mode == orchestrator.ModeBackfill || cp == nil {
				full++
			} else {
				incr++
			}
			var fetched string
			_ = d.Store.Pool.QueryRow(ctx, `SELECT g.fetch_status FROM repo_git_state g JOIN repo r ON r.id = g.repo_id
				WHERE r.org = $1 AND r.ado_repo_id = $2`, d.ADOOrg, strings.ToLower(r.ID)).Scan(&fetched)
			if fetched != "OK" && r.DefaultBranch != "" {
				cloneBytes += r.Size
			}
		}
		_ = d.Store.Pool.QueryRow(ctx, `SELECT count(*) FROM pull_request`).Scan(&prKnown)
		add(SrcADO, "project "+d.Cfg.ADO.Project, "repository discovery",
			fmt.Sprintf("%d repositories (%d empty, %d disabled)", full+incr+disabled, empty, disabled))
		if full > 0 {
			est := "PR metadata: 1 request per 100 PRs; detail: 2–3 requests per PR + 1 per revision of multi-revision qualifying PRs"
			if prKnown > 0 {
				est += fmt.Sprintf(" (database currently holds %d PRs)", prKnown)
			}
			add(SrcADO, fmt.Sprintf("%d repositories", full), "inception backfill (all targets, all statuses)", est)
		}
		if incr > 0 {
			add(SrcADO, fmt.Sprintf("%d repositories", incr), "incremental sync",
				fmt.Sprintf("PRs created in the last %d days, closed since checkpoint − %dh, and all active PRs; detail re-fetched for those",
					d.Cfg.Collection.PRRefetchDays, d.Cfg.Collection.OverlapHours))
		}
		switch {
		case !d.Cfg.Git.Enabled || d.Git == nil:
			add("git", "-", "skipped", "native Git fallback disabled: commit and LOC measures stay unavailable")
		case cloneBytes > 0:
			add("git", d.Cfg.GitDataDir(), "bare clone + numstat", "≈ "+human(cloneBytes)+" to download for repositories not cloned yet; incremental fetch for the rest")
		default:
			add("git", d.Cfg.GitDataDir(), "incremental fetch + numstat", "only new commits")
		}
		if d.Cfg.Security.VeracodeCI.Enabled {
			add(SrcADO, "pipelines matching "+d.Cfg.Security.VeracodeCI.DefinitionPattern, "read scan artifacts",
				fmt.Sprintf("runs of the last %d days; ≈ 3–5 requests per run not stored yet", d.Cfg.Security.VeracodeCI.LookbackDays))
		}
	}

	if want(SrcJira) && d.Jira != nil {
		info, err := d.Jira.ServerInfo(ctx)
		rep.Requests++
		if err != nil {
			return nil, fmt.Errorf("plan: jira: %w", err)
		}
		type sc struct{ key, jql, stream string }
		var scopes []sc
		for _, s := range d.Cfg.Jira.BugScopes {
			jql := s.JQL
			if jql == "" {
				if jql, err = jira.ParseSearchURL(s.URL, d.Site()); err != nil {
					return nil, fmt.Errorf("plan: jira.bug_scopes %q: %w", s.Name, err)
				}
			}
			scopes = append(scopes, sc{s.Name, cleanJQL(jql), StreamIssues})
		}
		for _, k := range d.Cfg.Jira.AdditionalProjectKeys {
			scopes = append(scopes, sc{"project " + k, fmt.Sprintf("project = %s AND issuetype = Bug", jira.QuoteJQL(k)), StreamIssues})
		}
		if n := len(d.Cfg.Jira.SeedIssueURLs); n > 0 {
			add(SrcJira, fmt.Sprintf("%d seed issue URLs", n), "resolve project, then backfill its bugs", "1 request per seed + the project's bugs")
		}
		if d.Cfg.QA.Enabled && !config.IsPlaceholder(d.Cfg.QA.ProjectKey) {
			types := make([]string, 0, len(d.Cfg.QA.IssueTypes))
			for _, t := range d.Cfg.QA.IssueTypes {
				types = append(types, jira.QuoteJQL(t))
			}
			scopes = append(scopes, sc{"qa", fmt.Sprintf("project = %s AND issuetype in (%s)", jira.QuoteJQL(d.Cfg.QA.ProjectKey), strings.Join(types, ", ")), StreamTests})
		}
		for _, s := range scopes {
			n, err := d.Jira.Count(ctx, s.jql)
			rep.Requests++
			if err != nil {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("jira scope %s: count failed: %v", s.key, err))
				continue
			}
			cp, err := orchestrator.GetCheckpoint(ctx, d.Store.Pool, SrcJira, s.key, s.stream)
			if err != nil {
				return nil, err
			}
			pages := n/100 + 1
			if mode == orchestrator.ModeBackfill || cp == nil {
				calls := pages
				if s.stream == StreamIssues {
					calls *= 2 // search page + bulk changelog
				}
				add(SrcJira, s.key+" ("+string(info.Deployment)+")", "inception backfill in "+fmt.Sprint(d.Cfg.Collection.JiraWindowDays)+"-day windows",
					fmt.Sprintf("≈ %d issues, ≈ %d requests", n, calls))
			} else {
				add(SrcJira, s.key+" ("+string(info.Deployment)+")", "incremental sync by updated time",
					fmt.Sprintf("issues updated since %s (checkpoint − %dh); scope holds ≈ %d issues",
						cp.HighWater.Add(-d.Cfg.Overlap()).UTC().Format("2006-01-02 15:04Z"), d.Cfg.Collection.OverlapHours, n))
			}
		}
	}
	if want(SrcSonar) && d.Available(SrcSonar) {
		add(SrcSonar, fmt.Sprintf("%d mapped projects", len(d.Cfg.Sonar.Projects)), "analysis history", "2+ requests per project")
	}
	if want(SrcSecurity) && d.Available(SrcSecurity) {
		add(SrcSecurity, fmt.Sprintf("%d feed files", len(d.Cfg.Security.Feeds)), "import", "local files, no network")
	}
	add("metrics", "-", "recompute and publish", "offline, from stored data")

	// Locks held by other runs would block a real run.
	rows, err := d.Store.Pool.Query(ctx, `SELECT scope_key, owner, expires_at FROM scope_lock WHERE expires_at > now() ORDER BY 1`)
	if err == nil {
		type lock struct {
			key, owner string
			until      time.Time
		}
		locks, _ := pgx.CollectRows(rows, func(r pgx.CollectableRow) (lock, error) {
			var l lock
			err := r.Scan(&l.key, &l.owner, &l.until)
			return l, err
		})
		for _, l := range locks {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s is locked by %s until %s", l.key, l.owner, l.until.UTC().Format(time.RFC3339)))
		}
	}
	return rep, nil
}

// Print writes the plan as an aligned table.
func (p *PlanReport) Print(w io.Writer) {
	fmt.Fprintf(w, "DRY RUN — %s plan, cutoff %s (nothing was written; %d read-only discovery requests were made)\n\n",
		p.Mode, p.Cutoff.UTC().Format(time.RFC3339), p.Requests)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SOURCE\tSCOPE\tACTION\tESTIMATE")
	for _, l := range p.Lines {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", l.Source, l.Scope, l.Action, l.Estimate)
	}
	tw.Flush()
	for _, wmsg := range p.Warnings {
		fmt.Fprintln(w, "warning:", wmsg)
	}
}
