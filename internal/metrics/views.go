package metrics

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// ---------------------------------------------------------------- shared view pieces

// NodeInfo identifies a person of the organisation tree.
type NodeInfo struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Title       string `json:"title"`
	Depth       int    `json:"depth"`
	Descendants int    `json:"descendants"`
	IsRoot      bool   `json:"is_root"`
	InTotals    bool   `json:"in_totals"` // false for a root excluded by the root inclusion rule
}

func nodeInfo(n *PersonNode) NodeInfo {
	return NodeInfo{ID: n.ID, Name: n.Name, Title: n.Title, Depth: n.Depth, Descendants: n.Descendants, IsRoot: n.Depth == 0, InTotals: n.InTotals}
}

// Period describes the selected month range.
type Period struct {
	From         string `json:"from"`
	To           string `json:"to"`
	Inception    bool   `json:"inception"`               // range starts at the first month with data
	PartialMonth string `json:"partial_month,omitempty"` // month-to-date month inside the range, if any
	DataThrough  string `json:"data_through"`            // reporting cutoff (UTC)
}

// PartialMonth returns the month that is only partly covered by the cutoff ("" when the cutoff falls
// exactly on a month boundary).
func (d *Dataset) PartialMonth() string {
	if len(d.Months) == 0 {
		return ""
	}
	if monthOf(d.Cutoff).Equal(d.Cutoff) {
		return ""
	}
	return monthOf(d.Cutoff).Format("2006-01")
}

func (d *Dataset) period(f Filter) Period {
	p := Period{DataThrough: d.Cutoff.UTC().Format("2006-01-02 15:04 UTC"), Inception: f.From == 0}
	if len(d.Months) == 0 {
		return p
	}
	p.From, p.To = d.Months[f.From].Format("2006-01"), d.Months[f.To].Format("2006-01")
	if pm := d.PartialMonth(); pm != "" && pm >= p.From && pm <= p.To {
		p.PartialMonth = pm
	}
	return p
}

// ---------------------------------------------------------------- meta and tree

// RepoRef is a repository in filter lists.
type RepoRef struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	DefaultRef string `json:"default_ref,omitempty"`
}

// MetaView describes the published run.
type MetaView struct {
	RunID            int64      `json:"run_id"`
	Version          string     `json:"version"`
	ConfigHash       string     `json:"config_hash"`
	Cutoff           time.Time  `json:"cutoff"`
	PublishedAt      time.Time  `json:"published_at"`
	Months           []string   `json:"months"`
	PartialMonth     string     `json:"partial_month,omitempty"`
	Repos            []RepoRef  `json:"repos"`
	Root             *NodeInfo  `json:"root,omitempty"`
	SnapshotAt       *time.Time `json:"snapshot_at,omitempty"`
	SnapshotComplete bool       `json:"snapshot_complete"`
	Notes            []string   `json:"notes,omitempty"`
	Policy           PolicyInfo `json:"policy"`
	Site             string     `json:"site"`
	Teams            []string   `json:"teams"`
	// MembershipNote reminds readers that totals follow CURRENT membership of the pinned snapshot.
	MembershipNote string `json:"membership_note,omitempty"`
}

// Meta builds the run description.
func (d *Dataset) Meta() MetaView {
	m := MetaView{RunID: d.RunID, Version: d.Version, ConfigHash: d.ConfigHash, Cutoff: d.Cutoff, PublishedAt: d.PublishedAt,
		PartialMonth: d.PartialMonth(), SnapshotAt: d.Context.SnapshotAt, SnapshotComplete: d.Context.SnapshotComplete,
		Notes: d.Context.Notes, Policy: d.Context.Policy, Site: d.Context.Site}
	for _, mo := range d.Months {
		m.Months = append(m.Months, mo.Format("2006-01"))
	}
	for _, r := range d.Context.Repos {
		m.Repos = append(m.Repos, RepoRef{ID: r.ID, Name: r.Name, Status: r.Status, DefaultRef: r.DefaultRef})
	}
	sort.Slice(m.Repos, func(i, j int) bool { return strings.ToLower(m.Repos[i].Name) < strings.ToLower(m.Repos[j].Name) })
	if d.Root != nil {
		ri := nodeInfo(d.Root)
		m.Root = &ri
	}
	if d.Context.SnapshotAt != nil {
		m.MembershipNote = "Totals follow organisation membership as of " + d.Context.SnapshotAt.UTC().Format("2006-01-02") +
			"; a person's earlier contributions are included even if they pre-date joining this subtree. Membership history starts at the first snapshot."
	}
	for _, t := range d.Context.Teams {
		m.Teams = append(m.Teams, t.Key)
	}
	return m
}

// TreeNode is one row of the organisation tree.
type TreeNode struct {
	NodeInfo
	Parent   *int64 `json:"parent,omitempty"`
	NetPerPM Num    `json:"net_per_pm"` // net commit LOC per active person-month of the node's subtree (own work included)
	Activity string `json:"activity"`   // "active" | "review_only" | "none" for the node's own work
}

// Tree returns every person (searchable, counted in headcount) with the subtree rate under the filter.
func (d *Dataset) Tree(f Filter) []TreeNode {
	if d.Root == nil {
		return nil
	}
	by := d.AggregateByActor(d.OrgScope(), f)
	type sums struct {
		net int64
		pm  int
		loc int
		c   int
	}
	memo := map[int64]sums{}
	var total func(n *PersonNode) sums
	total = func(n *PersonNode) sums {
		var s sums
		if a := by[n.Actor]; a != nil && n.InTotals {
			s = sums{net: a.Added - a.Removed, pm: a.PersonMonths, loc: a.LOCMeasured, c: a.Commits}
		}
		for _, c := range n.Children {
			cs := total(c)
			s.net += cs.net
			s.pm += cs.pm
			s.loc += cs.loc
			s.c += cs.c
		}
		memo[n.ID] = s
		return s
	}
	total(d.Root)
	var out []TreeNode
	var walk func(n *PersonNode)
	walk = func(n *PersonNode) {
		t := TreeNode{NodeInfo: nodeInfo(n), Parent: n.ManagerID, Activity: "none"}
		s := memo[n.ID]
		switch {
		case s.pm == 0:
			t.NetPerPM = na("no commit-active person-months")
		case s.c > 0 && s.loc == 0:
			t.NetPerPM = na("no commit with line statistics")
		default:
			t.NetPerPM = val(float64(s.net)/float64(s.pm), int64(s.pm))
		}
		if a := by[n.Actor]; a != nil && n.InTotals {
			switch {
			case a.Commits > 0 || a.Authored > 0 || a.Completed > 0:
				t.Activity = "active"
			case a.Participations > 0:
				t.Activity = "review_only"
			}
		}
		out = append(out, t)
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(d.Root)
	return out
}

// ---------------------------------------------------------------- personal metric groups

// GroupState tells the personal view whether to show a metric group.
type GroupState struct {
	Key      string `json:"key"` // "commits" | "prs" | "reviews"
	Label    string `json:"label"`
	State    string `json:"state"`    // "visible" | "hidden" | "unknown"
	Coverage string `json:"coverage"` // "complete" | "partial"
	Reason   string `json:"reason,omitempty"`
}

// streamCoverage reports whether a source stream is verified complete for the filtered repositories.
func (d *Dataset) streamCoverage(stream string, f Filter, needNoGaps bool) (bool, string) {
	adoToID := map[string]int64{}
	for _, r := range d.Context.Repos {
		adoToID["repo:"+r.ADOID] = r.ID
	}
	want := func(id int64) bool { return f.Repos == nil || f.Repos[id] }
	seen := map[int64]bool{}
	bad := 0
	first := ""
	for _, c := range d.Context.Coverage {
		if c.Source != "ado" || c.Stream != stream {
			continue
		}
		id, ok := adoToID[c.Scope]
		if !ok || !want(id) {
			continue
		}
		seen[id] = true
		okStatus := c.Status == "OK" || c.Status == "EMPTY"
		if !okStatus || (needNoGaps && c.Gaps > 0) {
			bad++
			if first == "" {
				first = c.Label + ": " + strings.ToLower(c.Status)
				if c.Detail != "" {
					first += " (" + c.Detail + ")"
				}
			}
		}
	}
	for _, r := range d.Context.Repos {
		if !want(r.ID) || seen[r.ID] {
			continue
		}
		bad++
		if first == "" {
			first = r.Name + ": " + strings.ToLower(r.Status) + " (not collected)"
		}
	}
	if bad == 0 {
		return true, ""
	}
	if bad == 1 {
		return false, "coverage partial — " + first
	}
	return false, fmt.Sprintf("coverage partial in %d repositories — e.g. %s", bad, first)
}

// PersonalGroups evaluates each personal metric group independently for a person and a filter.
//
//   - any activity → visible (internal zeros stay meaningful);
//   - verified complete coverage and zero activity → hidden;
//   - missing/partial coverage, or an unresolved identity that may be this person → unknown, with the reason.
//
// Suppression is presentation only: stored facts, headcount and subtree totals are unaffected.
func (d *Dataset) PersonalGroups(n *PersonNode, f Filter) []GroupState {
	a := d.Aggregate(d.SelfScope(n), f)
	identityNote := ""
	for _, act := range d.Actors {
		if act.Class != ClassAmbiguous {
			continue
		}
		for _, c := range act.Candidates {
			if c == n.ID {
				identityNote = "an identity that may belong to this person is ambiguous (" + act.Method + ")"
			}
		}
	}
	if !n.InTotals {
		identityNote = "the root is excluded from totals by the root inclusion rule"
	}
	mk := func(key, label string, activity bool, stream string, noGaps bool) GroupState {
		g := GroupState{Key: key, Label: label, Coverage: "complete"}
		complete, reason := d.streamCoverage(stream, f, noGaps)
		if identityNote != "" {
			complete, reason = false, identityNote
		}
		if !complete {
			g.Coverage, g.Reason = "partial", reason
		}
		switch {
		case activity:
			g.State = "visible"
		case complete:
			g.State = "hidden"
		default:
			g.State = "unknown"
		}
		return g
	}
	return []GroupState{
		mk("commits", "Commits and commit LOC", a.Commits > 0, "commits", false),
		mk("prs", "Pull requests authored", a.Authored > 0 || a.Completed > 0, "pull-requests", false),
		mk("reviews", "Review participation", a.Participations > 0, "pull-requests", true),
	}
}

// ---------------------------------------------------------------- scope view

// MonthPoint is one month of the trend.
type MonthPoint struct {
	Month      string `json:"month"`
	Partial    bool   `json:"partial"`
	Restricted bool   `json:"restricted,omitempty"` // withheld from this role (too few contributors); no metric fields
	*Agg
	BugsRaised   *int `json:"bugs_raised,omitempty"`
	BugsResolved *int `json:"bugs_resolved,omitempty"`
}

// RepoRow is one repository of a scope.
type RepoRow struct {
	RepoID        int64       `json:"repo_id"`
	Name          string      `json:"name"`
	Commits       int         `json:"commits"`
	Merged        int         `json:"prs_merged"`
	Completed     int         `json:"prs_completed"`
	Reviewed      int         `json:"participations"`
	People        int         `json:"people"` // distinct people committing or reviewing
	Contributors  int         `json:"contributors"`
	Restricted    bool        `json:"restricted,omitempty"` // numbers withheld from this role (too few contributors)
	Added         int64       `json:"added"`
	Removed       int64       `json:"removed"`
	ChurnSharePct Num         `json:"churn_share_pct"` // share of the selection's measured churn
	LOCCoverage   Num         `json:"loc_coverage_pct"`
	Quality       RepoQuality `json:"quality"`
	DefaultRef    string      `json:"default_ref,omitempty"`
	ContribRef    string      `json:"contribution_ref,omitempty"`
	Inference     string      `json:"inference,omitempty"`
	Series        [][3]int    `json:"series,omitempty"` // per month of the range: commits, merged, participations
}

// ChildRow is one row of a team comparison (own work, a direct-report subtree, or the total).
type ChildRow struct {
	Kind string    `json:"kind"` // "own" | "report" | "total"
	Node *NodeInfo `json:"node,omitempty"`
	*Agg
	State string `json:"state"` // "active" | "review_only" | "none"
}

func activityState(a *Agg) string {
	switch {
	case a.Commits > 0 || a.Authored > 0 || a.Completed > 0:
		return "active"
	case a.Participations > 0:
		return "review_only"
	}
	return "none"
}

// QualityView is the mapped-team quality and security picture of a subtree (never of an individual).
type QualityView struct {
	Available bool            `json:"available"`
	Reason    string          `json:"reason,omitempty"`
	Teams     []string        `json:"teams"`
	Bugs      BugSummary      `json:"bugs"`
	QA        QAView          `json:"qa"`
	Analyses  WeightedQuality `json:"analyses"`
	Security  SecuritySummary `json:"security"`
}

// ScopeView is everything the organisation / delivery screen shows for one selection.
type ScopeView struct {
	Node            NodeInfo     `json:"node"`
	Mode            string       `json:"mode"` // "subtree" | "self"
	Breadcrumbs     []NodeInfo   `json:"breadcrumbs"`
	Period          Period       `json:"period"`
	Headcount       int          `json:"headcount"`
	Summary         *Agg         `json:"summary"`
	Org             *Agg         `json:"org"`
	OrgHeadcount    int          `json:"org_headcount"`
	Groups          []GroupState `json:"groups,omitempty"`
	Monthly         []MonthPoint `json:"monthly"`
	Compare         []CompareRow `json:"compare"`
	Repos           []RepoRow    `json:"repos"`
	ReposActive     int          `json:"repos_active"`
	ReposDiscovered int          `json:"repos_discovered"`
	Team            []ChildRow   `json:"team,omitempty"`
	Quality         QualityView  `json:"quality"`
	ScopeNote       string       `json:"scope_note,omitempty"`
}

// Node resolves a person id (0 = root).
func (d *Dataset) Node(id int64) (*PersonNode, error) {
	if d.Root == nil {
		return nil, fmt.Errorf("no organisation snapshot in this metric run")
	}
	if id == 0 {
		return d.Root, nil
	}
	n := d.People[id]
	if n == nil {
		return nil, fmt.Errorf("person %d is not part of the organisation snapshot of this run", id)
	}
	return n, nil
}

func (d *Dataset) breadcrumbs(n *PersonNode) []NodeInfo {
	var out []NodeInfo
	for x := n; x != nil; {
		out = append([]NodeInfo{nodeInfo(x)}, out...)
		if x.ManagerID == nil {
			break
		}
		x = d.People[*x.ManagerID]
	}
	return out
}

func (d *Dataset) headcount(n *PersonNode, self bool) int {
	if self {
		return 1
	}
	return n.Descendants
}

func (d *Dataset) repoRows(s Scope, f Filter, series bool) ([]RepoRow, map[int64]*Agg) {
	by := d.AggregateByRepo(s, f)
	asOf := d.AsOf(f)
	var churn int64
	for _, a := range by {
		churn += a.Added + a.Removed
	}
	var perMonth map[int64][][3]int
	if series {
		perMonth = map[int64][][3]int{}
		for i := range d.Cells {
			c := &d.Cells[i]
			if !s[c.Actor] || !f.match(c) {
				continue
			}
			row := perMonth[c.Repo]
			if row == nil {
				row = make([][3]int, f.To-f.From+1)
				perMonth[c.Repo] = row
			}
			row[c.Month-f.From][0] += c.Commits
			row[c.Month-f.From][1] += c.Merged
			row[c.Month-f.From][2] += c.Participations
		}
	}
	rows := make([]RepoRow, 0, len(by))
	for _, id := range d.SortedRepoIDs(by) {
		a := by[id]
		if a.Commits == 0 && a.Participations == 0 && a.Completed == 0 && a.Authored == 0 {
			continue
		}
		r := RepoRow{RepoID: id, Commits: a.Commits, Merged: a.Merged, Completed: a.Completed, Reviewed: a.Participations,
			People: a.ActivePeople, Contributors: a.Contributors, Added: a.Added, Removed: a.Removed, LOCCoverage: a.Rates.LOCCoveragePct, Quality: d.RepoQualityAt(id, asOf)}
		if info := d.repoByID[id]; info != nil {
			r.Name, r.DefaultRef = info.Name, info.DefaultRef
			if n := len(info.Contribution); n > 0 {
				r.ContribRef = info.Contribution[n-1].Ref
			}
			if info.Inference != nil {
				r.Inference = info.Inference.Status
			}
		}
		if churn > 0 {
			r.ChurnSharePct = val(100*float64(a.Added+a.Removed)/float64(churn), churn)
		} else {
			r.ChurnSharePct = na("no measured churn in this selection")
		}
		if series {
			r.Series = perMonth[id]
		}
		rows = append(rows, r)
	}
	return rows, by
}

func (d *Dataset) quality(n *PersonNode, self bool, byRepo map[int64]*Agg, f Filter) QualityView {
	q := QualityView{Teams: []string{}}
	if self {
		q.Reason = "quality and security measures exist only at initiative, team, repository or organisation scope"
		return q
	}
	var bugs []*BugFact
	var teams []TeamInfo
	if n.Depth == 0 {
		bugs = d.AllBugs() // organisation scope: every bug of the site, mapped or not
		teams = d.Context.Teams
		q.QA = NewQAView(d.QAOfTeams(nil, true), len(d.Tests) > 0)
	} else {
		teams = d.TeamsUnder(n)
		if len(teams) == 0 {
			q.Reason = "no team scope is mapped to this subtree"
			q.Analyses = d.WeightedRepoQuality(byRepo, d.AsOf(f))
			q.Security = d.SummariseSecurity(repoSet(byRepo), f)
			q.Bugs = d.SummariseBugs(nil, f)
			q.QA = NewQAView(QASummary{}, false)
			q.QA.CoveragePct = na(q.Reason)
			return q
		}
		bugs = d.BugsOfTeams(teams)
		q.QA = NewQAView(d.QAOfTeams(teams, false), len(d.Tests) > 0)
	}
	q.Available = true
	for _, t := range teams {
		q.Teams = append(q.Teams, t.Key)
	}
	q.Bugs = d.SummariseBugs(bugs, f)
	q.Analyses = d.WeightedRepoQuality(byRepo, d.AsOf(f))
	if n.Depth == 0 {
		q.Security = d.SummariseSecurity(nil, f)
	} else {
		q.Security = d.SummariseSecurity(repoSet(byRepo), f)
	}
	return q
}

func repoSet(by map[int64]*Agg) map[int64]bool {
	m := map[int64]bool{}
	for id, a := range by {
		if a.Commits > 0 {
			m[id] = true
		}
	}
	return m
}

// Scope builds the view for a person (self) or their subtree.
func (d *Dataset) Scope(nodeID int64, self bool, f Filter) (*ScopeView, error) {
	n, err := d.Node(nodeID)
	if err != nil {
		return nil, err
	}
	if len(n.Children) == 0 {
		self = true // a leaf has no subtree: its view is the personal view
	}
	scope := d.SubtreeScope(n, true)
	if self {
		scope = d.SelfScope(n)
	}
	org := d.OrgScope()
	v := &ScopeView{Node: nodeInfo(n), Mode: "subtree", Breadcrumbs: d.breadcrumbs(n), Period: d.period(f), Headcount: d.headcount(n, self),
		OrgHeadcount: d.Root.Descendants, ReposDiscovered: len(d.Context.Repos)}
	if self {
		v.Mode = "self"
		v.Groups = d.PersonalGroups(n, f)
	}
	v.Summary = d.Aggregate(scope, f)
	v.Org = d.Aggregate(org, f)
	v.Compare = CompareActivity(v.Summary, v.Org, v.Headcount, v.OrgHeadcount)

	var byRepo map[int64]*Agg
	v.Repos, byRepo = d.repoRows(scope, f, true)
	v.ReposActive = v.Summary.ReposTouched
	v.Quality = d.quality(n, self, byRepo, f)
	orgRepos := d.AggregateByRepo(org, f)
	orgQ := d.WeightedRepoQuality(orgRepos, d.AsOf(f))
	rate := func(group, key, label, unit string, s, o Num) CompareRow {
		return CompareRow{Group: group, Key: key, Label: label, Unit: unit, Kind: "rate", Selected: s, Org: o, DiffPct: diff(s, o)}
	}
	if !self { // quality and security exist at team/repository/organisation scope only, never for an individual
		v.Compare = append(v.Compare,
			rate("Quality", "coverage_pct", "Code coverage (commit-weighted)", "%", v.Quality.Analyses.Coverage, orgQ.Coverage),
			rate("Quality", "pass_pct", "Unit test pass rate (commit-weighted)", "%", v.Quality.Analyses.PassPct, orgQ.PassPct))
		orgBugs := d.SummariseBugs(d.AllBugs(), f)
		orgQA := NewQAView(d.QAOfTeams(nil, true), len(d.Tests) > 0)
		orgSec := d.SummariseSecurity(nil, f)
		cnt := func(group, key, label, unit string, s, o Num) CompareRow {
			return CompareRow{Group: group, Key: key, Label: label, Unit: unit, Kind: "count", Selected: s, Org: o,
				DiffPct: na("absolute count (not a comparable rate)")}
		}
		b := v.Quality.Bugs
		selN := func(n int) Num {
			if !v.Quality.Available {
				return na(v.Quality.Reason)
			}
			return count(n)
		}
		selNum := func(x Num) Num {
			if !v.Quality.Available {
				return na(v.Quality.Reason)
			}
			return x
		}
		v.Compare = append(v.Compare,
			cnt("Quality", "bugs_raised", "Bugs raised", "bugs", selN(b.Raised), count(orgBugs.Raised)),
			cnt("Quality", "bugs_resolved", "Bugs resolved", "bugs", selN(b.Resolved), count(orgBugs.Resolved)),
			cnt("Quality", "bugs_open", "Bugs open at cutoff", "bugs", selN(b.OpenAtCutoff), count(orgBugs.OpenAtCutoff)),
			rate("Quality", "bug_median_elapsed", "Median bug resolution time (elapsed)", "duration", selNum(b.MedianElapsed), orgBugs.MedianElapsed),
			rate("Quality", "bug_resolved_running", "Average resolved bug time in running states", "duration", selNum(b.ResolvedMeanRunning), orgBugs.ResolvedMeanRunning),
			rate("Quality", "bug_ongoing_running", "Average ongoing bug time in running states", "duration", selNum(b.OngoingMeanRunning), orgBugs.OngoingMeanRunning),
			cnt("Quality", "bugs_reopened", "Bugs reopened", "bugs", selN(b.Reopened), count(orgBugs.Reopened)),
			cnt("Quality", "bugs_qa_detected", "Bugs found by automation", "bugs", selN(b.QADetected), count(orgBugs.QADetected)),
			rate("Quality", "qa_automation_pct", "QA automation coverage", "%", selNum(v.Quality.QA.CoveragePct), orgQA.CoveragePct),
			cnt("Security", "open_critical_high", "Open critical and high vulnerabilities", "findings", v.Quality.Security.OpenCriticalHigh, orgSec.OpenCriticalHigh),
			rate("Security", "mean_time_to_fix", "Mean time to fix a vulnerability", "duration", v.Quality.Security.MeanTimeToFix, orgSec.MeanTimeToFix),
			cnt("Security", "open_dependency", "Open dependency alerts", "alerts", v.Quality.Security.OpenDependency, orgSec.OpenDependency),
			cnt("Security", "secrets_exposed", "Secrets exposed in code", "detections", v.Quality.Security.SecretsExposed, orgSec.SecretsExposed))
	}

	months := d.AggregateByMonth(scope, f)
	partial := d.PartialMonth()
	for i, a := range months {
		mp := MonthPoint{Month: d.Months[f.From+i].Format("2006-01"), Agg: a}
		mp.Partial = mp.Month == partial
		if !self && v.Quality.Available && i < len(v.Quality.Bugs.Monthly) {
			r, s := v.Quality.Bugs.Monthly[i].Raised, v.Quality.Bugs.Monthly[i].Resolved
			mp.BugsRaised, mp.BugsResolved = &r, &s
		}
		v.Monthly = append(v.Monthly, mp)
	}
	if !self {
		v.Team = d.team(n, f)
	}
	if v.Summary.LOCOversize > 0 || v.Summary.LOCUnavailable > 0 {
		v.ScopeNote = fmt.Sprintf("Commit LOC excludes lockfiles, generated, minified, vendored and binary files; %d commits above %d changed lines and %d commits without line statistics are counted as commits but not as lines. Configuration files, data exports and unrecognised generated files may remain.",
			v.Summary.LOCOversize, d.Context.Policy.OversizeThreshold, v.Summary.LOCUnavailable)
	} else if v.Summary.Commits > 0 {
		v.ScopeNote = "Commit LOC excludes lockfiles, generated, minified, vendored and binary files. Configuration files, data exports and unrecognised generated files may remain."
	}
	return v, nil
}

// team returns the manager's own work, each direct-report subtree and the reconciled total.
func (d *Dataset) team(n *PersonNode, f Filter) []ChildRow {
	var rows []ChildRow
	own := d.Aggregate(d.SelfScope(n), f)
	ni := nodeInfo(n)
	state := activityState(own)
	if !n.InTotals {
		state = "excluded"
	}
	rows = append(rows, ChildRow{Kind: "own", Node: &ni, Agg: own, State: state})
	for _, c := range n.Children {
		ci := nodeInfo(c)
		a := d.Aggregate(d.SubtreeScope(c, true), f)
		rows = append(rows, ChildRow{Kind: "report", Node: &ci, Agg: a, State: activityState(a)})
	}
	total := d.Aggregate(d.SubtreeScope(n, true), f)
	rows = append(rows, ChildRow{Kind: "total", Agg: total, State: activityState(total)})
	return rows
}

// MonthView is the detail of one month for a selection.
type MonthView struct {
	Node    NodeInfo   `json:"node"`
	Mode    string     `json:"mode"`
	Month   string     `json:"month"`
	Partial bool       `json:"partial"`
	Team    []ChildRow `json:"team"`
	Repos   []RepoRow  `json:"repos"`
}

// Month builds the month drill-down: own work, direct-report subtrees (or the individual) and the
// reconciled total, plus the month's repository breakdown.
func (d *Dataset) Month(nodeID int64, self bool, month string, base Filter) (*MonthView, error) {
	n, err := d.Node(nodeID)
	if err != nil {
		return nil, err
	}
	t, err := time.Parse("2006-01", month)
	if err != nil {
		return nil, fmt.Errorf("month %q is not YYYY-MM", month)
	}
	mi := d.MonthIndex(t)
	if mi < 0 {
		return nil, fmt.Errorf("month %s is outside the data range", month)
	}
	f := Filter{From: mi, To: mi, Repos: base.Repos}
	if len(n.Children) == 0 {
		self = true
	}
	v := &MonthView{Node: nodeInfo(n), Mode: "subtree", Month: month, Partial: month == d.PartialMonth()}
	scope := d.SubtreeScope(n, true)
	if self {
		v.Mode = "self"
		scope = d.SelfScope(n)
		a := d.Aggregate(scope, f)
		ni := nodeInfo(n)
		v.Team = []ChildRow{{Kind: "own", Node: &ni, Agg: a, State: activityState(a)}}
	} else {
		v.Team = d.team(n, f)
	}
	v.Repos, _ = d.repoRows(scope, f, false)
	return v, nil
}
