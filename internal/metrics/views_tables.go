package metrics

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// ---------------------------------------------------------------- qualifying PR contributions

// PRContribRow is one contributor's qualifying-PR measures (PR creator attribution).
type PRContribRow struct {
	PersonID        int64  `json:"person_id,omitempty"`
	ActorKey        string `json:"actor_key"`
	Name            string `json:"name"`
	Title           string `json:"title"`
	Class           string `json:"class"`
	QualPRs         int    `json:"qual_prs"`
	Added           int64  `json:"loc_added"`
	Removed         int64  `json:"loc_removed"`
	Net             int64  `json:"loc_net"`
	LOCMeasured     int    `json:"loc_measured"` // qualifying PRs with line counts (coverage numerator)
	ReviewKnown     int    `json:"review_known"` // qualifying PRs with review history (sample size)
	AvgIterations   Num    `json:"avg_review_iterations"`
	AvgMaxIteration Num    `json:"avg_max_review_iterations"`
}

// PRContribView is the PR contributions table.
type PRContribView struct {
	Node       NodeInfo       `json:"node"`
	Period     Period         `json:"period"`
	Membership string         `json:"membership"` // "subtree" | "outside"
	Rows       []PRContribRow `json:"rows"`
	Total      *Agg           `json:"total"`
	Basis      string         `json:"basis"`
}

// PRBasis is the one-line rule shown next to the PR contributions table.
const PRBasis = "Completed PRs into each repository's contribution branch (the most frequent target of completed PRs, unless overridden). " +
	"Attributed to the PR creator. LOC = integrated change measured with git numstat, all text files. " +
	"Review iterations count distinct material revisions on which a non-author human opened a comment thread; votes do not count."

// PRContributions lists people of the node's subtree (own work included) who have qualifying PRs in the
// selection. outside lists verified-outside and unmatched contributors instead (authorised view).
func (d *Dataset) PRContributions(nodeID int64, f Filter, outside bool) (*PRContribView, error) {
	n, err := d.Node(nodeID)
	if err != nil {
		return nil, err
	}
	scope, membership := d.SubtreeScope(n, true), "subtree"
	if outside {
		scope, membership = d.OutsideScope(), "outside"
	}
	v := &PRContribView{Node: nodeInfo(n), Period: d.period(f), Membership: membership, Basis: PRBasis, Rows: []PRContribRow{}}
	by := d.AggregateByActor(scope, f)
	for actor, a := range by {
		if a.QualPRs == 0 {
			continue
		}
		info := d.Actors[actor]
		row := PRContribRow{ActorKey: info.Key, Name: info.Label, Class: info.Class, QualPRs: a.QualPRs, Added: a.QualAdded, Removed: a.QualRemoved,
			Net: a.QualAdded - a.QualRemoved, LOCMeasured: a.QualLOCMeasured, ReviewKnown: a.QualReviewKnown,
			AvgIterations: a.Rates.AvgIterations, AvgMaxIteration: a.Rates.AvgMaxIterations}
		if p := d.People[info.PersonID]; p != nil {
			row.PersonID, row.Name, row.Title = p.ID, p.Name, p.Title
		}
		v.Rows = append(v.Rows, row)
	}
	sort.Slice(v.Rows, func(i, j int) bool {
		if v.Rows[i].QualPRs != v.Rows[j].QualPRs {
			return v.Rows[i].QualPRs > v.Rows[j].QualPRs
		}
		return v.Rows[i].Name < v.Rows[j].Name
	})
	v.Total = d.Aggregate(scope, f)
	return v, nil
}

// PRDetailRow is one qualifying PR with its feedback evidence.
type PRDetailRow struct {
	Repo              string           `json:"repo"`
	RepoID            int64            `json:"repo_id"`
	Number            int64            `json:"number"`
	URL               string           `json:"url,omitempty"`
	Created           time.Time        `json:"created"`
	Closed            *time.Time       `json:"closed,omitempty"`
	Target            string           `json:"target"`
	LOCStatus         string           `json:"loc_status"`
	Added             *int64           `json:"loc_added"`
	Removed           *int64           `json:"loc_removed"`
	ReviewStatus      string           `json:"review_status"`
	Commenters        *int             `json:"commenters"`
	Mean              Num              `json:"mean_iterations"`
	Max               *int             `json:"max_iterations"`
	MaterialRevisions *int             `json:"material_revisions"`
	Rounds            []CommenterRound `json:"rounds"`
	Scan              *ScanFact        `json:"scan,omitempty"`
}

// CommenterRound is R_c for one commenter with its attribution provenance.
type CommenterRound struct {
	Name      string `json:"name"`
	Rounds    int    `json:"rounds"`
	Threads   int    `json:"threads"`
	ByContext int    `json:"by_context"`
	ByTime    int    `json:"by_time"`
	Ambiguous bool   `json:"ambiguous"`
}

// PRDetails lists the qualifying PRs of one contributor in the selection.
func (d *Dataset) PRDetails(actorKey string, f Filter) ([]PRDetailRow, error) {
	actor, ok := d.actorIx[actorKey]
	if !ok {
		return nil, fmt.Errorf("unknown contributor %q", actorKey)
	}
	out := []PRDetailRow{}
	for _, i := range d.prsByActor[actor] {
		p := &d.PRs[i]
		if !p.Qualifying || p.Closed == nil {
			continue
		}
		mi := d.MonthIndex(*p.Closed)
		if mi < f.From || mi > f.To || (f.Repos != nil && !f.Repos[p.RepoID]) {
			continue
		}
		row := PRDetailRow{RepoID: p.RepoID, Number: p.Number, Created: p.Created, Closed: p.Closed, Target: p.Target, LOCStatus: p.LOCStatus,
			Added: p.LOCAdded, Removed: p.LOCRemoved, ReviewStatus: p.ReviewStatus, Commenters: p.Commenters, Max: p.Max,
			MaterialRevisions: p.MaterialRevisions, Scan: p.Scan, Rounds: []CommenterRound{}}
		if r := d.repoByID[p.RepoID]; r != nil {
			row.Repo = r.Name
			if r.WebURL != "" {
				row.URL = fmt.Sprintf("%s/pullrequest/%d", strings.TrimRight(r.WebURL, "/"), p.Number)
			}
		}
		switch {
		case p.ReviewStatus != "COMPLETE" || p.Commenters == nil:
			row.Mean = na("review history unavailable")
		case *p.Commenters == 0:
			row.Mean = val(0, 0)
		default:
			row.Mean = val(float64(*p.Sum)/float64(*p.Commenters), int64(*p.Commenters))
		}
		for _, c := range p.CommenterRounds {
			row.Rounds = append(row.Rounds, CommenterRound{Name: d.Actors[c.Actor].Label, Rounds: c.Rounds, Threads: c.Threads,
				ByContext: c.ByContext, ByTime: c.ByTime, Ambiguous: c.Ambiguous})
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Closed.After(*out[j].Closed) })
	return out, nil
}

// ---------------------------------------------------------------- initiatives and quality

// InitiativeRow is one JIRA project (ticket prefix).
type InitiativeRow struct {
	ProjectID   string     `json:"project_id"`
	Key         string     `json:"key"`
	Name        string     `json:"name"`
	ConfigState string     `json:"config_state"`
	Summary     BugSummary `json:"summary"`
}

// TeamQualityRow is one mapped team.
type TeamQualityRow struct {
	Key      string     `json:"key"`
	Name     string     `json:"name"`
	Lead     string     `json:"lead,omitempty"`
	LeadNote string     `json:"lead_note,omitempty"`
	Modules  []string   `json:"modules"`
	Bugs     BugSummary `json:"bugs"`
	QA       QAView     `json:"qa"`
}

// RepoAnalysisRow is one repository with its applicable analysis.
type RepoAnalysisRow struct {
	Name string `json:"name"`
	RepoQuality
}

// ScanRow is the Veracode new-findings picture of one repository.
type ScanRow struct {
	RepoID   int64          `json:"repo_id"`
	Name     string         `json:"name"`
	QualPRs  int            `json:"qual_prs"`
	Compared int            `json:"compared"`
	New      map[string]int `json:"new_by_severity"`
	Reasons  map[string]int `json:"na_reasons,omitempty"`
}

// InitiativesView is the initiatives and quality screen.
type InitiativesView struct {
	Period    Period            `json:"period"`
	Site      BugSummary        `json:"site"`
	Projects  []InitiativeRow   `json:"projects"`
	Teams     []TeamQualityRow  `json:"teams"`
	QAAll     QAView            `json:"qa_all"`
	Analyses  []RepoAnalysisRow `json:"analyses"`
	Security  SecuritySummary   `json:"security"`
	Scans     []ScanRow         `json:"scans"`
	ScanTotal ScanRow           `json:"scan_total"`
	Note      string            `json:"note"`
}

// Initiatives builds project, team, QA, analysis and security tables for the selection.
func (d *Dataset) Initiatives(f Filter) *InitiativesView {
	v := &InitiativesView{Period: d.period(f), Site: d.SummariseBugs(d.AllBugs(), f), Projects: []InitiativeRow{}, Teams: []TeamQualityRow{},
		Analyses: []RepoAnalysisRow{}, Scans: []ScanRow{},
		Note: "Grouped by the bug's current project. Running time = time in non-pausing statuses; elapsed = creation to resolution. Never attributed to individuals."}
	byProject := map[string]bool{}
	for i := range d.Bugs {
		byProject[d.Bugs[i].ProjectID] = true
	}
	for _, p := range d.Context.Projects {
		if !byProject[p.ID] {
			continue
		}
		v.Projects = append(v.Projects, InitiativeRow{ProjectID: p.ID, Key: p.Key, Name: p.Name, ConfigState: p.ConfigState,
			Summary: d.SummariseBugs(d.BugsOfProject(p.ID), f)})
		delete(byProject, p.ID)
	}
	for id := range byProject { // bugs of a project that is no longer listed
		v.Projects = append(v.Projects, InitiativeRow{ProjectID: id, Key: "project " + id, ConfigState: "NONE", Summary: d.SummariseBugs(d.BugsOfProject(id), f)})
	}
	sort.Slice(v.Projects, func(i, j int) bool { return v.Projects[i].Key < v.Projects[j].Key })

	hasTests := len(d.Tests) > 0
	for _, t := range d.Context.Teams {
		row := TeamQualityRow{Key: t.Key, Name: t.Name, LeadNote: t.LeadNote, Modules: []string{}}
		if t.LeadPersonID != nil {
			if p := d.People[*t.LeadPersonID]; p != nil {
				row.Lead = p.Name
			}
		}
		for id := range activeIDs(t.JiraModules, d.Cutoff) {
			name := d.Context.Modules[id]
			if name == "" {
				name = "module " + id
			}
			row.Modules = append(row.Modules, name)
		}
		sort.Strings(row.Modules)
		one := []TeamInfo{t}
		row.Bugs = d.SummariseBugs(d.BugsOfTeams(one), f)
		row.QA = NewQAView(d.QAOfTeams(one, false), hasTests)
		v.Teams = append(v.Teams, row)
	}
	v.QAAll = NewQAView(d.QAOfTeams(nil, true), hasTests)

	asOf := d.AsOf(f)
	org := d.OrgScope()
	byRepo := d.AggregateByRepo(org, f)
	for _, r := range d.Context.Repos {
		a := byRepo[r.ID]
		q := d.RepoQualityAt(r.ID, asOf)
		if q.AnalysedAt == nil && (a == nil || a.Commits == 0) {
			continue
		}
		if f.Repos != nil && !f.Repos[r.ID] {
			continue
		}
		v.Analyses = append(v.Analyses, RepoAnalysisRow{Name: r.Name, RepoQuality: q})
	}
	sort.Slice(v.Analyses, func(i, j int) bool { return v.Analyses[i].Name < v.Analyses[j].Name })
	v.Security = d.SummariseSecurity(f.Repos, f)

	// New Veracode findings on qualifying PRs, one comparison per PR, by repository and completion month range.
	rows := map[int64]*ScanRow{}
	v.ScanTotal = ScanRow{Name: "All repositories", New: map[string]int{}, Reasons: map[string]int{}}
	for i := range d.PRs {
		p := &d.PRs[i]
		if !p.Qualifying || p.Closed == nil || !org[p.Actor] {
			continue
		}
		mi := d.MonthIndex(*p.Closed)
		if mi < f.From || mi > f.To || (f.Repos != nil && !f.Repos[p.RepoID]) {
			continue
		}
		row := rows[p.RepoID]
		if row == nil {
			row = &ScanRow{RepoID: p.RepoID, New: map[string]int{}, Reasons: map[string]int{}}
			if r := d.repoByID[p.RepoID]; r != nil {
				row.Name = r.Name
			}
			rows[p.RepoID] = row
		}
		for _, t := range []*ScanRow{row, &v.ScanTotal} {
			t.QualPRs++
			switch {
			case p.Scan == nil:
				t.Reasons["no scan evidence collected"]++
			case p.Scan.Status == "COMPARED":
				t.Compared++
				for sev, n := range p.Scan.NewBySeverity {
					t.New[sev] += n
				}
			default:
				t.Reasons[p.Scan.Reason]++
			}
		}
	}
	for _, r := range rows {
		v.Scans = append(v.Scans, *r)
	}
	sort.Slice(v.Scans, func(i, j int) bool { return v.Scans[i].Name < v.Scans[j].Name })
	return v
}

// BugRow is one bug in a drill-down list.
type BugRow struct {
	Key            string     `json:"key"`
	URL            string     `json:"url,omitempty"`
	State          string     `json:"state"`
	Status         string     `json:"status"`
	Priority       string     `json:"priority"`
	Created        time.Time  `json:"created"`
	ResolvedAt     *time.Time `json:"resolved_at,omitempty"`
	Eligible       bool       `json:"eligible"`
	Exclusion      string     `json:"exclusion,omitempty"`
	Complete       bool       `json:"complete"`
	Incomplete     string     `json:"incomplete_reason,omitempty"`
	RunningSeconds *int64     `json:"running_seconds"`
	ElapsedSeconds *int64     `json:"elapsed_seconds"`
	Reopens        *int       `json:"reopens"`
	QADetected     *bool      `json:"qa_detected"`
	Modules        []string   `json:"modules"`
}

// BugList drills into the bugs of a project ("project:<id>"), a team ("team:<key>") or the site ("site").
func (d *Dataset) BugList(scope string, limit int) ([]BugRow, int, error) {
	var bugs []*BugFact
	switch {
	case scope == "site":
		bugs = d.AllBugs()
	case strings.HasPrefix(scope, "project:"):
		bugs = d.BugsOfProject(strings.TrimPrefix(scope, "project:"))
	case strings.HasPrefix(scope, "team:"):
		key := strings.TrimPrefix(scope, "team:")
		found := false
		for _, t := range d.Context.Teams {
			if t.Key == key {
				bugs, found = d.BugsOfTeams([]TeamInfo{t}), true
			}
		}
		if !found {
			return nil, 0, fmt.Errorf("unknown team %q", key)
		}
	default:
		return nil, 0, fmt.Errorf("unknown bug scope %q (use site, project:<id> or team:<key>)", scope)
	}
	sort.Slice(bugs, func(i, j int) bool { return bugs[i].Created.After(bugs[j].Created) })
	total := len(bugs)
	if limit > 0 && len(bugs) > limit {
		bugs = bugs[:limit]
	}
	out := make([]BugRow, 0, len(bugs))
	for _, b := range bugs {
		row := BugRow{Key: b.Key, State: b.State, Status: b.StatusName, Priority: b.Priority, Created: b.Created, ResolvedAt: b.ResolvedAt,
			Eligible: b.Eligible, Exclusion: b.Exclusion, Complete: b.Complete, Incomplete: b.IncompleteReason, RunningSeconds: b.Running,
			ElapsedSeconds: b.Elapsed, Reopens: b.ReopenCount, QADetected: b.QADetected, Modules: []string{}}
		if b.Site != "" {
			row.URL = strings.TrimRight(b.Site, "/") + "/browse/" + b.Key
		}
		for _, m := range b.Modules {
			if name := d.Context.Modules[m]; name != "" {
				row.Modules = append(row.Modules, name)
			} else {
				row.Modules = append(row.Modules, m)
			}
		}
		out = append(out, row)
	}
	return out, total, nil
}

// ---------------------------------------------------------------- coverage

// CoverageGroup summarises one source stream across its scopes.
type CoverageGroup struct {
	Source      string     `json:"source"`
	Stream      string     `json:"stream"`
	Scopes      int        `json:"scopes"`
	OK          int        `json:"ok"`
	Partial     int        `json:"partial"`
	Failed      int        `json:"failed"`
	Unavailable int        `json:"unavailable"`
	LastSuccess *time.Time `json:"last_success,omitempty"` // oldest last-success among the scopes
	DataThrough *time.Time `json:"data_through,omitempty"` // earliest data-through among the scopes
	Sample      int64      `json:"sample"`
	Gaps        int64      `json:"gaps"`
}

// CoverageView is the compact source-coverage table plus the scopes that need attention.
type CoverageView struct {
	Groups    []CoverageGroup `json:"groups"`
	Attention []CoverageRow   `json:"attention"`
	All       []CoverageRow   `json:"all,omitempty"`
}

// Coverage builds the source coverage view; all includes every scope row.
func (d *Dataset) Coverage(all bool) *CoverageView {
	v := &CoverageView{Groups: []CoverageGroup{}, Attention: []CoverageRow{}}
	idx := map[string]int{}
	for _, c := range d.Context.Coverage {
		k := c.Source + "\x00" + c.Stream
		i, ok := idx[k]
		if !ok {
			v.Groups = append(v.Groups, CoverageGroup{Source: c.Source, Stream: c.Stream})
			i = len(v.Groups) - 1
			idx[k] = i
		}
		g := &v.Groups[i]
		g.Scopes++
		switch c.Status {
		case "OK", "EMPTY":
			g.OK++
		case "PARTIAL", "PENDING":
			g.Partial++
		case "FAILED", "INACCESSIBLE", "DELETED":
			g.Failed++
		default:
			g.Unavailable++
		}
		if c.LastSuccess != nil && (g.LastSuccess == nil || c.LastSuccess.Before(*g.LastSuccess)) {
			t := *c.LastSuccess
			g.LastSuccess = &t
		}
		if c.DataThrough != nil && (g.DataThrough == nil || c.DataThrough.Before(*g.DataThrough)) {
			t := *c.DataThrough
			g.DataThrough = &t
		}
		if c.Sample != nil {
			g.Sample += *c.Sample
		}
		g.Gaps += c.Gaps
		if (c.Status != "OK" && c.Status != "EMPTY") || c.Gaps > 0 {
			v.Attention = append(v.Attention, c)
		}
	}
	if all {
		v.All = d.Context.Coverage
	}
	return v
}

// ---------------------------------------------------------------- outside / unmatched contributors

// OutsideRow is one contributor that is not counted in subtree totals.
type OutsideRow struct {
	ActorKey string `json:"actor_key"`
	Label    string `json:"label"`
	Class    string `json:"class"`  // OUTSIDE (verified) | UNMATCHED | AMBIGUOUS
	Method   string `json:"method"` // mapping provenance
	*Agg
}

// Outside lists verified-outside and unmatched contributors with their activity, kept out of the default totals.
func (d *Dataset) Outside(f Filter) []OutsideRow {
	by := d.AggregateByActor(d.OutsideScope(), f)
	out := []OutsideRow{}
	for actor, a := range by {
		info := d.Actors[actor]
		out = append(out, OutsideRow{ActorKey: info.Key, Label: info.Label, Class: info.Class, Method: info.Method, Agg: a})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Commits != out[j].Commits {
			return out[i].Commits > out[j].Commits
		}
		return out[i].ActorKey < out[j].ActorKey
	})
	return out
}

// BranchRow is the branch-rule inspection row of one repository.
type BranchRow struct {
	RepoID       int64          `json:"repo_id"`
	Name         string         `json:"name"`
	Status       string         `json:"status"`
	DefaultRef   string         `json:"default_ref,omitempty"`
	Contribution []ContribInfo  `json:"contribution"`
	Inference    *InferenceInfo `json:"inference,omitempty"`
}

// Branches lists default and contribution refs with the inference evidence.
func (d *Dataset) Branches() []BranchRow {
	out := make([]BranchRow, 0, len(d.Context.Repos))
	for _, r := range d.Context.Repos {
		c := r.Contribution
		if c == nil {
			c = []ContribInfo{}
		}
		out = append(out, BranchRow{RepoID: r.ID, Name: r.Name, Status: r.Status, DefaultRef: r.DefaultRef, Contribution: c, Inference: r.Inference})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}
