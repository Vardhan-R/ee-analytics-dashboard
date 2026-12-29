package collect

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/config"
	"ee-analytics/internal/httpx"
	"ee-analytics/internal/jira"
	"ee-analytics/internal/metrics"
	"ee-analytics/internal/orchestrator"
	"ee-analytics/internal/storage"
)

// jiraParams describes one JIRA unit.
type jiraParams struct {
	Scope     string     `json:"scope"`
	Kind      string     `json:"kind"` // "bugs" | "qa"
	JQL       string     `json:"jql"`
	By        string     `json:"by,omitempty"` // "created" | "updated" | "" (no time bound)
	From      *time.Time `json:"from,omitempty"`
	To        *time.Time `json:"to,omitempty"`
	ProjectID string     `json:"project_id,omitempty"` // set for the owed backfill of a newly accessible project
}

var changelogFields = []string{"status", "assignee", "resolution", "project", "issuetype", "labels"}

// jiraLocation returns the account time zone, in which JQL date literals are interpreted.
func (d *Deps) jiraLocation(ctx context.Context) (*time.Location, error) {
	d.jiraOnce.Do(func() {
		me, err := d.Jira.Myself(ctx)
		if err != nil {
			d.jiraErr = fmt.Errorf("jira account lookup: %w", err)
			return
		}
		d.jiraTZ = time.UTC
		if me.TimeZone != "" {
			loc, err := time.LoadLocation(me.TimeZone)
			if err != nil {
				d.jiraErr = fmt.Errorf("jira account time zone %q is unknown to this system: %w", me.TimeZone, err)
				return
			}
			d.jiraTZ = loc
		}
	})
	return d.jiraTZ, d.jiraErr
}

func scopeChain(scope string) string { return "jira:" + scope }

var reScopeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func (d *Deps) isBugType(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "Bug")
}

// handleJiraDiscover detects the deployment, snapshots projects and workflow metadata, resolves the
// configured scopes (site search, custom JQL, issue seeds, explicit project keys, QA inventory) and plans
// their units. Scopes without a completed backfill — and projects that became visible since the last
// run — are backfilled from inception rather than started at the weekly checkpoint.
func (d *Deps) handleJiraDiscover(ctx context.Context, uc *orchestrator.UnitContext) error {
	info, err := d.Jira.ServerInfo(ctx)
	if err != nil {
		return fmt.Errorf("jira server info: %w", err)
	}
	if _, err := d.jiraLocation(ctx); err != nil {
		return err
	}
	projects, err := d.Jira.ListProjects(ctx)
	if err != nil {
		return fmt.Errorf("jira projects: %w", err)
	}
	statuses, err := d.Jira.ListStatuses(ctx)
	if err != nil {
		return fmt.Errorf("jira statuses: %w", err)
	}
	resolutions, err := d.Jira.ListResolutions(ctx)
	if err != nil {
		return fmt.Errorf("jira resolutions: %w", err)
	}
	fields, err := d.Jira.ListFields(ctx)
	if err != nil {
		return fmt.Errorf("jira fields: %w", err)
	}
	fieldSet := map[string]bool{}
	for _, f := range fields {
		fieldSet[f.ID] = true
	}
	site := d.Site()
	run := uc.Run
	at := d.now()

	// Resolve scopes.
	type scope struct{ key, kind, jql string }
	var scopes []scope
	seen := map[string]bool{}
	add := func(s scope) {
		if !seen[s.key] {
			seen[s.key] = true
			scopes = append(scopes, s)
		}
	}
	for _, s := range d.Cfg.Jira.BugScopes {
		jql := strings.TrimSpace(s.JQL)
		if jql == "" {
			jql, err = jira.ParseSearchURL(s.URL, site)
			if err != nil {
				return orchestrator.Permanent(fmt.Errorf("jira.bug_scopes %q: %w", s.Name, err))
			}
		}
		add(scope{key: s.Name, kind: "bugs", jql: cleanJQL(jql)})
	}
	projectScope := func(id string) {
		add(scope{key: "project-" + id, kind: "bugs", jql: fmt.Sprintf("project = %s AND issuetype = Bug", id)})
	}
	// A seed or project that has disappeared must not stop the other scopes: it is reported as an inaccessible scope.
	type lost struct{ key, detail string }
	var unresolved []lost
	for _, raw := range d.Cfg.Jira.SeedIssueURLs {
		key, err := jira.ParseIssueURL(raw, site)
		if err != nil {
			return orchestrator.Permanent(fmt.Errorf("jira.seed_issue_urls: %w", err)) // a configuration mistake: fix the URL
		}
		iss, err := d.Jira.GetIssue(ctx, key, nil)
		if err != nil {
			if httpx.IsNotFound(err) {
				unresolved = append(unresolved, lost{"seed:" + key, "seed issue " + key + " does not exist or is not visible to the configured account"})
				continue
			}
			return fmt.Errorf("resolve seed issue %s: %w", key, err)
		}
		projectScope(iss.ProjectID)
	}
	for _, key := range d.Cfg.Jira.AdditionalProjectKeys {
		pr, err := d.Jira.GetProject(ctx, key)
		if err != nil {
			if httpx.IsNotFound(err) {
				unresolved = append(unresolved, lost{"project:" + key, "project " + key + " does not exist or is not visible to the configured account"})
				continue
			}
			return fmt.Errorf("resolve project %s: %w", key, err)
		}
		projectScope(pr.ID)
	}
	var qaNote string
	if d.Cfg.QA.Enabled {
		switch {
		case config.IsPlaceholder(d.Cfg.QA.ProjectKey):
			qaNote = "qa.project_key not configured"
		default:
			pr, err := d.Jira.GetProject(ctx, d.Cfg.QA.ProjectKey)
			switch {
			case err != nil && httpx.IsNotFound(err):
				qaNote = "QA project " + d.Cfg.QA.ProjectKey + " does not exist or is not visible"
			case err != nil:
				return fmt.Errorf("resolve QA project: %w", err)
			default:
				types := make([]string, 0, len(d.Cfg.QA.IssueTypes))
				for _, t := range d.Cfg.QA.IssueTypes {
					types = append(types, jira.QuoteJQL(t))
				}
				jql := fmt.Sprintf("project = %s AND issuetype in (%s)", pr.ID, strings.Join(types, ", "))
				if len(d.Cfg.QA.ModuleIDs) > 0 && len(d.Cfg.Jira.ModuleFieldIDs) > 0 {
					num := strings.TrimPrefix(d.Cfg.Jira.ModuleFieldIDs[0], "customfield_")
					jql += fmt.Sprintf(" AND cf[%s] in (%s)", num, strings.Join(d.Cfg.QA.ModuleIDs, ", "))
				}
				add(scope{key: "qa", kind: "qa", jql: jql})
			}
		}
	}
	// Checkpoints and scope inceptions are read before the transaction: no remote call runs inside it.
	type plan struct {
		cp        *orchestrator.Checkpoint
		inception time.Time
		found     bool
	}
	plans := map[string]plan{}
	if run.Mode != orchestrator.ModeDiscover && run.Mode != orchestrator.ModeProbe {
		for _, s := range scopes {
			stream := StreamIssues
			if s.kind == "qa" {
				stream = StreamTests
			}
			var pl plan
			if pl.cp, err = orchestrator.GetCheckpoint(ctx, d.Store.Pool, SrcJira, s.key, stream); err != nil {
				return err
			}
			if run.WindowFrom == nil && run.WindowTo == nil && (run.Mode == orchestrator.ModeBackfill || pl.cp == nil) {
				if pl.inception, pl.found, err = d.jiraInception(ctx, s.jql); err != nil {
					return fmt.Errorf("inception of scope %s: %w", s.key, err)
				}
			}
			plans[s.key] = pl
		}
	}

	var kids []orchestrator.NewUnit
	var owed []string
	err = uc.Complete(ctx, progress{Items: int64(len(projects))}, func(tx pgx.Tx) error {
		rows := make([]storage.JiraProject, 0, len(projects))
		type item struct {
			ID, Key string
		}
		items := make([]item, 0, len(projects))
		for _, p := range projects {
			rows = append(rows, storage.JiraProject{ID: p.ID, Key: p.Key, Name: p.Name, TypeKey: p.TypeKey, Style: p.Style})
			items = append(items, item{p.ID, p.Key})
		}
		var err error
		if owed, err = storage.SaveJiraProjects(ctx, tx, site, rows, at); err != nil {
			return err
		}
		st := make([][4]string, 0, len(statuses))
		for _, s := range statuses {
			st = append(st, [4]string{s.ID, s.Name, s.CategoryKey, s.ScopeProjectID})
		}
		rs := make([][2]string, 0, len(resolutions))
		for _, r := range resolutions {
			rs = append(rs, [2]string{r.ID, r.Name})
		}
		if err := storage.SaveJiraMetadata(ctx, tx, site, st, rs, at); err != nil {
			return err
		}
		if err := storage.SaveDiscoverySnapshot(ctx, tx, SrcJira, site, at, run.ID, true, items, len(items)); err != nil {
			return err
		}
		n := int64(len(projects))
		if err := storage.PutCoverage(ctx, tx, storage.Coverage{Source: SrcJira, ScopeKey: "site", Stream: "projects",
			Label: "JIRA project discovery (" + string(info.Deployment) + ")", Status: "OK", DataThrough: &at, Success: true, At: at,
			SampleSize: &n, RunID: run.ID}); err != nil {
			return err
		}
		for _, u := range unresolved {
			if err := storage.PutCoverage(ctx, tx, storage.Coverage{Source: SrcJira, ScopeKey: u.key, Stream: StreamIssues, Label: "JIRA bugs: " + u.key,
				Status: "INACCESSIBLE", Detail: u.detail, At: at, RunID: run.ID}); err != nil {
				return err
			}
		}
		// Field verification: a missing optional field never stops bug collection.
		for _, f := range d.Cfg.Jira.ModuleFieldIDs {
			status, detail := "OK", "module field present"
			if !fieldSet[f] {
				status, detail = "UNAVAILABLE", "configured module field "+f+" does not exist on this site; bugs are still collected, team roll-ups unavailable"
			}
			if err := storage.PutCoverage(ctx, tx, storage.Coverage{Source: SrcJira, ScopeKey: "field:" + f, Stream: "fields", Label: "Module field " + f,
				Status: status, Detail: detail, At: at, Success: status == "OK", RunID: run.ID}); err != nil {
				return err
			}
		}
		if d.Cfg.QA.Enabled {
			status, detail := "OK", "QA inventory scope resolved"
			switch {
			case qaNote != "":
				status, detail = "UNAVAILABLE", qaNote
			case d.Cfg.QA.AutomationFieldID == "" || !fieldSet[d.Cfg.QA.AutomationFieldID]:
				status, detail = "PARTIAL", "automation field not configured or not present; cases are inventoried but unclassified"
			}
			if err := storage.PutCoverage(ctx, tx, storage.Coverage{Source: SrcJira, ScopeKey: "qa", Stream: "fields", Label: "QA automation field",
				Status: status, Detail: detail, At: at, Success: status == "OK", RunID: run.ID}); err != nil {
				return err
			}
		}
		// Every search scope was resolved above (a transient failure returns before this point), so a checkpoint of
		// a scope that is no longer configured or no longer visible is retired: kept, but not judged for freshness.
		if run.Mode != orchestrator.ModeProbe {
			live := make([]string, 0, len(scopes))
			for _, s := range scopes {
				live = append(live, s.key)
			}
			if _, err := orchestrator.RetireCheckpoints(ctx, tx, SrcJira, "", live,
				"search scope is no longer configured or no longer visible to the configured account", at); err != nil {
				return err
			}
		}
		if run.Mode == orchestrator.ModeDiscover || run.Mode == orchestrator.ModeProbe {
			return nil
		}
		for _, s := range scopes {
			kind, st := KindJiraIssues, stJira
			if s.kind == "qa" {
				kind, st = KindQATests, stQA
			}
			chain := scopeChain(s.key)
			base := jiraParams{Scope: s.key, Kind: s.kind, JQL: s.jql}
			cp, inception, found := plans[s.key].cp, plans[s.key].inception, plans[s.key].found
			switch {
			case run.WindowFrom != nil || run.WindowTo != nil:
				p := base
				p.By, p.From, p.To = "updated", run.WindowFrom, run.WindowTo
				kids = append(kids, unit(st, kind, SrcJira, chain, s.key+":repair", p))
			case run.Mode == orchestrator.ModeBackfill || cp == nil:
				if !found {
					p := base // empty scope: one unbounded unit proves emptiness
					kids = append(kids, unit(st, kind, SrcJira, chain, s.key+":all", p))
					break
				}
				step := time.Duration(d.Cfg.Collection.JiraWindowDays) * 24 * time.Hour
				from := time.Date(inception.Year(), inception.Month(), 1, 0, 0, 0, 0, time.UTC)
				for ; from.Before(run.Cutoff); from = from.Add(step) {
					f, t := from, from.Add(step)
					if t.After(run.Cutoff) {
						t = run.Cutoff
					}
					p := base
					p.By, p.From, p.To = "created", &f, &t
					kids = append(kids, unit(st, kind, SrcJira, chain, fmt.Sprintf("%s:created:%s", s.key, f.Format("2006-01-02")), p))
				}
			default:
				since := cp.HighWater.Add(-d.Cfg.Overlap())
				to := run.Cutoff
				p := base
				p.By, p.From, p.To = "updated", &since, &to
				kids = append(kids, unit(st, kind, SrcJira, chain, s.key+":updated", p))
				// Projects that became visible since the last run are already in scope of a site search and owe
				// their own historical backfill (their old issues were not "updated" recently).
				if s.kind == "bugs" {
					for _, pid := range owed {
						pp := base
						pp.JQL = fmt.Sprintf("(%s) AND project = %s", s.jql, pid)
						pp.ProjectID = pid
						kids = append(kids, unit(st, kind, SrcJira, chain, fmt.Sprintf("%s:project:%s", s.key, pid), pp))
					}
				}
				due := run.Reconcile || cp.LastReconciledAt == nil ||
					run.Cutoff.Sub(*cp.LastReconciledAt) >= time.Duration(d.Cfg.Collection.ReconcileDays)*24*time.Hour
				if due {
					kids = append(kids, unit(st, KindJiraReconcile, SrcJira, chain, s.key+":reconcile", base))
				}
			}
		}
		return uc.Spawn(ctx, tx, kids)
	})
	return err
}

var reOrderBy = regexp.MustCompile(`(?is)\s+order\s+by\s+[^()"']*$`)

// cleanJQL removes a trailing top-level ORDER BY from a configured search (searches copied from the issue navigator
// usually end with one). The collector wraps the search in parentheses and adds its own bounds and order, which
// JIRA rejects when the inner query still carries an ORDER BY.
func cleanJQL(jql string) string {
	return strings.TrimSpace(reOrderBy.ReplaceAllString(strings.TrimSpace(jql), ""))
}

var errStop = errors.New("stop")

// jiraInception finds the creation instant of the oldest issue of a scope.
func (d *Deps) jiraInception(ctx context.Context, jql string) (time.Time, bool, error) {
	var first time.Time
	found := false
	err := d.Jira.Search(ctx, jira.SearchRequest{JQL: "(" + jql + ") ORDER BY created ASC"}, func(page []jira.Issue) error {
		for _, i := range page {
			if !found || i.Created.Before(first) {
				first, found = i.Created, true
			}
		}
		return errStop
	})
	if err != nil && !errors.Is(err, errStop) {
		return first, false, err
	}
	return first, found, nil
}

// windowJQL adds the time bounds. JQL has minute precision and uses the account time zone: the lower
// bound is truncated and the upper bound rounded up, so windows overlap slightly and never leave a gap.
func windowJQL(p jiraParams, loc *time.Location) string {
	jql := "(" + p.JQL + ")"
	if p.By != "" && p.From != nil {
		jql += fmt.Sprintf(` AND %s >= "%s"`, p.By, jira.FormatJQLTime(*p.From, loc))
	}
	if p.By != "" && p.To != nil {
		jql += fmt.Sprintf(` AND %s < "%s"`, p.By, jira.FormatJQLTime(p.To.Add(time.Minute), loc))
	}
	// A stable order keeps offset-based paging (Data Center) from skipping issues while pages are read.
	return jql + " ORDER BY created ASC, key ASC"
}

func parseIDList(s string) []string {
	s = strings.Trim(strings.TrimSpace(s), "[]")
	if s == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func (d *Deps) moduleIDs(i jira.Issue) (ids []string, known bool, err error) {
	for _, f := range d.Cfg.Jira.ModuleFieldIDs {
		raw, present := i.Custom[f]
		if !present {
			continue
		}
		known = true
		opts, perr := jira.ParseOptions(raw)
		if perr != nil {
			return nil, false, fmt.Errorf("issue %s field %s: %w", i.Key, f, perr)
		}
		for _, o := range opts {
			ids = append(ids, o.ID)
			d.noteOption(f, o.ID, o.Value)
		}
	}
	sort.Strings(ids)
	return ids, known, nil
}

// noteOption buffers a select-list option name; flushOptions persists the buffer.
func (d *Deps) noteOption(field, id, value string) {
	d.optMu.Lock()
	defer d.optMu.Unlock()
	if d.options == nil {
		d.options = map[string]map[string]string{}
	}
	if d.options[field] == nil {
		d.options[field] = map[string]string{}
	}
	d.options[field][id] = value
}

func (d *Deps) flushOptions(ctx context.Context) error {
	d.optMu.Lock()
	pending := d.options
	d.options = nil
	d.optMu.Unlock()
	for field, names := range pending {
		if err := storage.SaveJiraOptions(ctx, d.Store.Pool, d.Site(), field, names, d.now()); err != nil {
			return err
		}
	}
	return nil
}

func (d *Deps) toStorageIssue(i jira.Issue, cl *jira.Changelog, scope string) (storage.JiraIssue, error) {
	out := storage.JiraIssue{Site: d.Site(), ID: i.ID, Key: i.Key, ProjectID: i.ProjectID, IssueTypeID: i.IssueTypeID,
		IssueTypeName: i.IssueTypeName, IsBug: d.isBugType(i.IssueTypeName), StatusID: i.StatusID, StatusName: i.StatusName,
		StatusCategory: i.StatusCategory, ResolutionID: i.ResolutionID, ResolutionName: i.ResolutionName, ResolutionAt: i.ResolutionDate,
		CreatedAt: i.Created, UpdatedAt: i.Updated, PriorityID: i.PriorityID, PriorityName: i.PriorityName, Labels: i.Labels,
		AssigneeID: i.AssigneeID, Scope: scope, HistoryStatus: "MISSING"}
	var err error
	if out.ModuleIDs, out.ModuleKnown, err = d.moduleIDs(i); err != nil {
		return out, err
	}
	if cl == nil {
		return out, nil
	}
	out.HistoryStatus = "COMPLETE"
	if cl.Truncated {
		out.HistoryStatus = "TRUNCATED"
	}
	moduleField := map[string]bool{}
	for _, f := range d.Cfg.Jira.ModuleFieldIDs {
		moduleField[f] = true
	}
	for _, h := range cl.Histories {
		for seq, it := range h.Items {
			field := strings.ToLower(it.FieldID)
			if field == "" {
				field = strings.ToLower(it.Field)
			}
			switch {
			case moduleField[it.FieldID]:
				field = "module"
			case field == "status" || field == "assignee" || field == "resolution" || field == "project" || field == "issuetype" || field == "labels":
			default:
				continue // not needed by any metric: not retained
			}
			out.Changes = append(out.Changes, storage.JiraChange{ChangelogID: h.ID, Seq: seq, At: h.Created, Field: field,
				From: it.From, To: it.To, FromString: it.FromString, ToString: it.ToString})
		}
	}
	return out, nil
}

type rawIssue struct {
	Issue   jira.Issue           `json:"issue"`
	Changes []storage.JiraChange `json:"changes,omitempty"`
	History string               `json:"history"`
}

// saveIssues fetches the full relevant history of a page of issues (one bulk call) and persists both.
func (d *Deps) saveIssues(ctx context.Context, uc *orchestrator.UnitContext, p jiraParams, page []jira.Issue, total *int64) error {
	ids := make([]string, 0, len(page))
	for _, i := range page {
		ids = append(ids, i.ID)
	}
	logs, err := d.Jira.BulkChangelogs(ctx, ids, append(append([]string(nil), changelogFields...), d.Cfg.Jira.ModuleFieldIDs...))
	if err != nil {
		return fmt.Errorf("changelogs: %w", err)
	}
	at := d.now()
	rows := make([]storage.JiraIssue, 0, len(page))
	for _, i := range page {
		if !i.Created.Before(uc.Run.Cutoff) {
			continue
		}
		row, err := d.toStorageIssue(i, logs[i.ID], p.Scope)
		if err != nil {
			return err
		}
		rows = append(rows, row)
	}
	*total += int64(len(rows))
	return uc.Checkpoint(ctx, progress{Items: *total}, func(tx pgx.Tx) error {
		for k, row := range rows {
			applied, err := storage.SaveJiraIssue(ctx, tx, row, at)
			if err != nil {
				return err
			}
			if !applied {
				continue
			}
			var src jira.Issue
			for _, i := range page {
				if i.ID == row.ID {
					src = i
				}
			}
			if err := storage.PutRaw(ctx, tx, storage.Raw{Source: SrcJira, EntityKind: "issue", EntityKey: row.ID, Endpoint: "search+changelog",
				SchemaVersion: 1, Payload: rawIssue{Issue: src, Changes: rows[k].Changes, History: row.HistoryStatus}, ObservedAt: at, RunID: uc.Run.ID}); err != nil {
				return err
			}
		}
		return nil
	})
}

// handleJiraIssues collects one bounded window of a bug scope: every matching issue with its status,
// assignee, resolution, project, type, label and module history. If a page cursor expires the unit fails
// and the whole bounded window is replayed (idempotent).
func (d *Deps) handleJiraIssues(ctx context.Context, uc *orchestrator.UnitContext) error {
	var p jiraParams
	if err := uc.Params(&p); err != nil {
		return orchestrator.Permanent(err)
	}
	loc, err := d.jiraLocation(ctx)
	if err != nil {
		return err
	}
	var total int64
	err = d.Jira.Search(ctx, jira.SearchRequest{JQL: windowJQL(p, loc), CustomFields: d.Cfg.Jira.ModuleFieldIDs}, func(page []jira.Issue) error {
		return d.saveIssues(ctx, uc, p, page, &total)
	})
	if err != nil {
		return fmt.Errorf("scope %s: %w", p.Scope, err)
	}
	if err := d.flushOptions(ctx); err != nil {
		return err
	}
	return uc.Complete(ctx, progress{Items: total}, func(tx pgx.Tx) error {
		if p.ProjectID == "" || !uc.Run.AdvancesCheckpoints() {
			return nil
		}
		// The owed backfill of a newly accessible project is now complete.
		_, err := tx.Exec(ctx, `UPDATE jira_project SET backfill_cutoff = $3 WHERE site = $1 AND project_id = $2`, d.Site(), p.ProjectID, uc.Run.Cutoff)
		return err
	})
}

func (d *Deps) qaCustomFields() []string {
	fields := append([]string(nil), d.Cfg.Jira.ModuleFieldIDs...)
	if f := d.Cfg.QA.AutomationFieldID; f != "" {
		fields = append(fields, f)
	}
	return fields
}

func (d *Deps) toTestCase(i jira.Issue) (storage.TestCase, error) {
	t := storage.TestCase{Site: d.Site(), ID: i.ID, Key: i.Key, ProjectID: i.ProjectID, StatusID: i.StatusID, StatusName: i.StatusName,
		AutomationFieldID: d.Cfg.QA.AutomationFieldID, CreatedAt: i.Created, UpdatedAt: i.Updated}
	var err error
	if t.ModuleIDs, t.ModuleKnown, err = d.moduleIDs(i); err != nil {
		return t, err
	}
	if raw, ok := i.Custom[d.Cfg.QA.AutomationFieldID]; ok {
		opt, perr := jira.ParseOption(raw)
		if perr != nil {
			return t, fmt.Errorf("test %s automation field: %w", i.Key, perr)
		}
		if opt != nil {
			t.OptionID, t.RawValue = opt.ID, opt.Value
			d.noteOption(d.Cfg.QA.AutomationFieldID, opt.ID, opt.Value)
		}
	}
	return t, nil
}

// handleQATests snapshots test cases of the QA inventory scope (id, modules, status, raw automation value).
func (d *Deps) handleQATests(ctx context.Context, uc *orchestrator.UnitContext) error {
	var p jiraParams
	if err := uc.Params(&p); err != nil {
		return orchestrator.Permanent(err)
	}
	loc, err := d.jiraLocation(ctx)
	if err != nil {
		return err
	}
	var total int64
	err = d.Jira.Search(ctx, jira.SearchRequest{JQL: windowJQL(p, loc), CustomFields: d.qaCustomFields()}, func(page []jira.Issue) error {
		at := uc.Run.Cutoff // inventory observations are dated with the run cutoff ("as of")
		rows := make([]storage.TestCase, 0, len(page))
		for _, i := range page {
			if !i.Created.Before(uc.Run.Cutoff) {
				continue
			}
			t, err := d.toTestCase(i)
			if err != nil {
				return err
			}
			rows = append(rows, t)
		}
		total += int64(len(rows))
		return uc.Checkpoint(ctx, progress{Items: total}, func(tx pgx.Tx) error {
			for _, t := range rows {
				if err := storage.SaveTestCase(ctx, tx, t, at); err != nil {
					return err
				}
			}
			return nil
		})
	})
	if err != nil {
		return fmt.Errorf("scope %s: %w", p.Scope, err)
	}
	if err := d.flushOptions(ctx); err != nil {
		return err
	}
	return uc.Complete(ctx, progress{Items: total}, nil)
}

// handleJiraReconcile compares the complete id inventory of a scope with what is stored. Issues that left
// the search are re-read individually to record why (issue type changed, or deleted / access lost — JIRA
// answers both with 404); issues that the incremental windows missed are collected. A failed listing leaves
// everything untouched, so a partial fetch is never mistaken for a complete inventory.
func (d *Deps) handleJiraReconcile(ctx context.Context, uc *orchestrator.UnitContext) error {
	var p jiraParams
	if err := uc.Params(&p); err != nil {
		return orchestrator.Permanent(err)
	}
	site := d.Site()
	remote := map[string]bool{}
	err := d.Jira.Search(ctx, jira.SearchRequest{JQL: "(" + p.JQL + ")"}, func(page []jira.Issue) error {
		for _, i := range page {
			remote[i.ID] = true
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("inventory of scope %s: %w", p.Scope, err)
	}
	table, filter := "jira_issue", "AND $2 = ANY(scopes)"
	if p.Kind == "qa" {
		table, filter = "qa_test_case", "AND $2 <> ''"
	}
	rows, err := d.Store.Pool.Query(ctx, `SELECT issue_id FROM `+table+` WHERE site = $1 AND in_scope `+filter, site, p.Scope)
	if err != nil {
		return err
	}
	stored, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	have := map[string]bool{}
	var gone []string
	for _, id := range stored {
		have[id] = true
		if !remote[id] {
			gone = append(gone, id)
		}
	}
	var missing []string
	for id := range remote {
		if !have[id] {
			missing = append(missing, id)
		}
	}
	sort.Strings(gone)
	sort.Strings(missing)
	var total int64
	for _, id := range gone {
		at := d.now()
		if p.Kind == "qa" {
			at = uc.Run.Cutoff
		}
		custom := d.Cfg.Jira.ModuleFieldIDs
		if p.Kind == "qa" {
			custom = d.qaCustomFields()
		}
		iss, gerr := d.Jira.GetIssue(ctx, id, custom)
		switch {
		case gerr != nil && httpx.IsNotFound(gerr):
			if p.Kind == "qa" {
				err = d.Store.Tx(ctx, func(tx pgx.Tx) error { return storage.MarkTestCaseOutOfScope(ctx, tx, site, id, at) })
			} else {
				err = storage.MarkJiraIssueOutOfScope(ctx, d.Store.Pool, site, id, "", "deleted or no longer accessible (HTTP 404)", at)
			}
		case gerr != nil:
			return fmt.Errorf("re-read issue %s: %w", id, gerr)
		case p.Kind == "qa":
			err = d.Store.Tx(ctx, func(tx pgx.Tx) error { return storage.MarkTestCaseOutOfScope(ctx, tx, site, id, at) })
		default:
			// Still visible but no longer matched by the scope search: store the fresh state, then flag it.
			one := []jira.Issue{*iss}
			if err = d.saveIssues(ctx, uc, p, one, &total); err == nil {
				note := "no longer matched by the scope search"
				if !d.isBugType(iss.IssueTypeName) {
					note = "issue type changed to " + iss.IssueTypeName
				}
				err = storage.MarkJiraIssueOutOfScope(ctx, d.Store.Pool, site, id, p.Scope, note, d.now())
			}
		}
		if err != nil {
			return err
		}
	}
	// Late arrivals: fetch in id batches through the normal path.
	for len(missing) > 0 {
		n := min(len(missing), 50)
		batch := missing[:n]
		missing = missing[n:]
		q := jiraParams{Scope: p.Scope, Kind: p.Kind, JQL: "id in (" + strings.Join(batch, ", ") + ")"}
		if p.Kind == "qa" {
			err = d.Jira.Search(ctx, jira.SearchRequest{JQL: q.JQL, CustomFields: d.qaCustomFields()}, func(page []jira.Issue) error {
				at := uc.Run.Cutoff
				return d.Store.Tx(ctx, func(tx pgx.Tx) error {
					for _, i := range page {
						t, err := d.toTestCase(i)
						if err != nil {
							return err
						}
						if err := storage.SaveTestCase(ctx, tx, t, at); err != nil {
							return err
						}
					}
					total += int64(len(page))
					return nil
				})
			})
		} else {
			err = d.Jira.Search(ctx, jira.SearchRequest{JQL: q.JQL, CustomFields: d.Cfg.Jira.ModuleFieldIDs}, func(page []jira.Issue) error {
				return d.saveIssues(ctx, uc, q, page, &total)
			})
		}
		if err != nil {
			return fmt.Errorf("late arrivals of scope %s: %w", p.Scope, err)
		}
	}
	stream := StreamIssues
	if p.Kind == "qa" {
		stream = StreamTests
	}
	return uc.Complete(ctx, progress{Items: total, Note: fmt.Sprintf("%d left scope", len(gone))}, func(tx pgx.Tx) error {
		return uc.MarkReconciled(ctx, tx, SrcJira, p.Scope, stream)
	})
}

var (
	rePauseName   = regexp.MustCompile(`(?i)\b(qa|test|uat|review|verif|ready for|deploy|complete|done|resolved|closed|released)`)
	reExcludeName = regexp.MustCompile(`(?i)(duplicate|cancel|won'?t (fix|do)|not a bug|no action|declin|invalid|cannot reproduce|can'?t reproduce|rejected|as designed)`)
)

// handleJiraConfig applies explicit status classifications from the configuration (approved) and proposes a
// heuristic one for every other project that has bugs. A proposal is only a starting point for the operator:
// until it is approved, duration metrics of that project are reported as incomplete.
func (d *Deps) handleJiraConfig(ctx context.Context, uc *orchestrator.UnitContext) error {
	site := d.Site()
	return uc.Complete(ctx, nil, func(tx pgx.Tx) error {
		keyToID := map[string]string{}
		rows, err := tx.Query(ctx, `SELECT project_id, key FROM jira_project WHERE site = $1`, site)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, key string
			if err := rows.Scan(&id, &key); err != nil {
				rows.Close()
				return err
			}
			keyToID[strings.ToUpper(key)] = id
		}
		rows.Close()
		for _, c := range d.Cfg.Jira.StatusConfig {
			pid, ok := keyToID[strings.ToUpper(c.ProjectKey)]
			if !ok {
				return orchestrator.Permanent(fmt.Errorf("jira.status_config: project %s is not visible on %s", c.ProjectKey, site))
			}
			sc := metrics.StatusConfig{Pausing: set(c.PausingStatusIDs), Terminal: set(c.TerminalStatusIDs), ExcludedStatus: set(c.ExcludedStatusIDs)}
			if err := sc.Validate(); err != nil {
				return orchestrator.Permanent(fmt.Errorf("jira.status_config for %s: %w", c.ProjectKey, err))
			}
			if cur, err := storage.CurrentStatusConfig(ctx, tx, site, pid); err != nil {
				return err
			} else if cur != nil && cur.State == "APPROVED" && cur.Origin == "operator" {
				continue // an approval given with `scraper jira approve` is newer than the file and wins
			}
			if _, err := storage.PutStatusConfig(ctx, tx, storage.StatusConfigRow{Site: site, ProjectID: pid, State: "APPROVED", Origin: "config",
				Pausing: c.PausingStatusIDs, Terminal: c.TerminalStatusIDs, ExcludedStatus: c.ExcludedStatusIDs,
				ExcludedResolution: c.ExcludedResolutionIDs}, "config"); err != nil {
				return err
			}
		}
		prows, err := tx.Query(ctx, `SELECT DISTINCT project_id FROM jira_issue WHERE site = $1 AND is_bug ORDER BY 1`, site)
		if err != nil {
			return err
		}
		projects, err := pgx.CollectRows(prows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, pid := range projects {
			cur, err := storage.CurrentStatusConfig(ctx, tx, site, pid)
			if err != nil {
				return err
			}
			if cur != nil && cur.State == "APPROVED" {
				continue
			}
			srows, err := tx.Query(ctx, `SELECT ps.status_id, COALESCE(s.name,''), COALESCE(s.category_key,'')
				FROM jira_project_status ps LEFT JOIN jira_status s ON s.site = ps.site AND s.status_id = ps.status_id
				WHERE ps.site = $1 AND ps.project_id = $2 ORDER BY 1`, site, pid)
			if err != nil {
				return err
			}
			prop := storage.StatusConfigRow{Site: site, ProjectID: pid, State: "PROPOSED", Origin: "heuristic"}
			for srows.Next() {
				var id, name, cat string
				if err := srows.Scan(&id, &name, &cat); err != nil {
					srows.Close()
					return err
				}
				terminal := cat == "done"
				if terminal {
					prop.Terminal = append(prop.Terminal, id)
					if reExcludeName.MatchString(name) {
						prop.ExcludedStatus = append(prop.ExcludedStatus, id)
					}
				}
				if terminal || rePauseName.MatchString(name) {
					prop.Pausing = append(prop.Pausing, id)
				}
			}
			srows.Close()
			rrows, err := tx.Query(ctx, `SELECT resolution_id, name FROM jira_resolution WHERE site = $1 ORDER BY 1`, site)
			if err != nil {
				return err
			}
			for rrows.Next() {
				var id, name string
				if err := rrows.Scan(&id, &name); err != nil {
					rrows.Close()
					return err
				}
				if reExcludeName.MatchString(name) {
					prop.ExcludedResolution = append(prop.ExcludedResolution, id)
				}
			}
			rrows.Close()
			if _, err := storage.PutStatusConfig(ctx, tx, prop, "scraper"); err != nil {
				return err
			}
		}
		return nil
	})
}

func set(ids []string) map[string]bool {
	m := map[string]bool{}
	for _, id := range ids {
		m[id] = true
	}
	return m
}
