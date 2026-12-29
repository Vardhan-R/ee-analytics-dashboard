package metrics

import (
	"fmt"
	"sort"
	"time"
)

// Filter restricts a roll-up to a month range (inclusive indices into Dataset.Months) and repositories.
type Filter struct {
	From, To int            // month indices, inclusive
	Repos    map[int64]bool // nil = every repository
}

// FullFilter covers inception to the cutoff month with every repository.
func (d *Dataset) FullFilter() Filter { return Filter{From: 0, To: len(d.Months) - 1} }

// NewFilter parses "YYYY-MM" bounds ("" = open) and repository ids.
func (d *Dataset) NewFilter(from, to string, repos []int64) (Filter, error) {
	f := d.FullFilter()
	parse := func(s string) (int, error) {
		t, err := time.Parse("2006-01", s)
		if err != nil {
			return 0, fmt.Errorf("month %q is not YYYY-MM", s)
		}
		i := d.MonthIndex(t)
		if i < 0 {
			if len(d.Months) > 0 && t.Before(d.Months[0]) {
				return 0, nil
			}
			return len(d.Months) - 1, nil
		}
		return i, nil
	}
	var err error
	if from != "" {
		if f.From, err = parse(from); err != nil {
			return f, err
		}
	}
	if to != "" {
		if f.To, err = parse(to); err != nil {
			return f, err
		}
	}
	if f.From > f.To {
		return f, fmt.Errorf("period start %s is after its end %s", from, to)
	}
	if len(repos) > 0 {
		f.Repos = map[int64]bool{}
		for _, r := range repos {
			if d.repoByID[r] == nil {
				return f, fmt.Errorf("unknown repository id %d", r)
			}
			f.Repos[r] = true
		}
	}
	return f, nil
}

func (f Filter) match(c *Cell) bool {
	return c.Month >= f.From && c.Month <= f.To && (f.Repos == nil || f.Repos[c.Repo])
}

// Scope is a set of actor indices.
type Scope map[int]bool

// SubtreeScope returns the actors of a node's subtree. includeSelf adds the node's own work (always
// excluded for a root that the root inclusion rule keeps out of totals).
func (d *Dataset) SubtreeScope(n *PersonNode, includeSelf bool) Scope {
	s := Scope{}
	var walk func(x *PersonNode)
	walk = func(x *PersonNode) {
		for _, c := range x.Children {
			if c.InTotals {
				s[c.Actor] = true
			}
			walk(c)
		}
	}
	walk(n)
	if includeSelf && n.InTotals {
		s[n.Actor] = true
	}
	return s
}

// SelfScope is the node's own work only.
func (d *Dataset) SelfScope(n *PersonNode) Scope {
	if !n.InTotals {
		return Scope{}
	}
	return Scope{n.Actor: true}
}

// OrgScope is everyone counted in organisation totals.
func (d *Dataset) OrgScope() Scope {
	if d.Root == nil {
		return Scope{}
	}
	return d.SubtreeScope(d.Root, true)
}

// OutsideScope is every actor that is not counted in subtree totals and is not a bot or group.
func (d *Dataset) OutsideScope() Scope {
	s := Scope{}
	for i, a := range d.Actors {
		if a.Class == ClassOutside || a.Class == ClassUnmatched || a.Class == ClassAmbiguous {
			s[i] = true
		}
	}
	return s
}

// Num is a derived value with its denominator; V is nil when the value is not available (never zero).
type Num struct {
	V  *float64 `json:"v"`
	N  int64    `json:"n"`            // denominator / sample size
	NA string   `json:"na,omitempty"` // reason when V is nil
}

func val(v float64, n int64) Num { return Num{V: &v, N: n} }
func na(reason string) Num       { return Num{NA: reason} }

func ratio(num float64, den int64, reason string) Num {
	if den == 0 {
		return na(reason)
	}
	return val(num/float64(den), den)
}

// Agg is the pooled activity of a scope over a filter. All counts are exact sums of facts; distinct
// counts and medians are computed from pooled observations, never from averaged sub-totals.
type Agg struct {
	Commits           int   `json:"commits"`
	CommitPeople      int   `json:"commit_people"`       // distinct people with ≥1 eligible commit
	PersonMonths      int   `json:"person_months"`       // Σ over months of distinct commit-active people
	MonthsWithCommits int   `json:"months_with_commits"` // distinct months
	ActivePeople      int   `json:"active_people"`       // distinct people committing OR reviewing
	Contributors      int   `json:"contributors"`        // distinct people with any activity (commit, PR, review) — disclosure control
	ReviewPeople      int   `json:"review_people"`
	ReposTouched      int   `json:"repos_touched"`
	Added             int64 `json:"added"`
	Removed           int64 `json:"removed"`
	LOCMeasured       int   `json:"loc_measured"` // commits with line statistics
	LOCOversize       int   `json:"loc_oversize"`
	LOCUnavailable    int   `json:"loc_unavailable"`

	Authored           int `json:"prs_authored"`
	Completed          int `json:"prs_completed"`
	Merged             int `json:"prs_merged"`
	ReviewedPRs        int `json:"reviewed_prs"`
	RevisionSum        int `json:"revision_sum"`
	OneRevision        int `json:"one_revision"`
	RevisionIncomplete int `json:"revision_incomplete"`

	Participations int `json:"participations"` // reviewer–PR pairs
	Approvals      int `json:"approvals"`
	Comments       int `json:"comments"`

	QualPRs         int            `json:"qual_prs"`
	QualLOCMeasured int            `json:"qual_loc_measured"`
	QualAdded       int64          `json:"qual_added"`
	QualRemoved     int64          `json:"qual_removed"`
	QualReviewKnown int            `json:"qual_review_known"`
	QualMeanSum     float64        `json:"-"`
	QualMaxSum      int            `json:"-"`
	ScanCompared    int            `json:"scan_compared"`
	ScanNew         map[string]int `json:"scan_new,omitempty"`

	Rates Rates `json:"rates"`

	cycle []int64
}

// Rates are the derived measures of an Agg.
type Rates struct {
	NetPerPM           Num `json:"net_per_pm"`
	AddedPerPM         Num `json:"added_per_pm"`
	RemovedPerPM       Num `json:"removed_per_pm"`
	CommitsPerPM       Num `json:"commits_per_pm"`
	LOCCoveragePct     Num `json:"loc_coverage_pct"`
	RevisionsPerPR     Num `json:"revisions_per_pr"`
	OneRevisionPct     Num `json:"one_revision_pct"`
	CycleMedianSeconds Num `json:"cycle_median_seconds"`
	CompletedPerActive Num `json:"completed_per_active"`
	ReviewsPerActive   Num `json:"reviews_per_active"`
	ApprovalsPerActive Num `json:"approvals_per_active"`
	CommentsPerActive  Num `json:"comments_per_active"`
	AvgIterations      Num `json:"avg_review_iterations"`
	AvgMaxIterations   Num `json:"avg_max_review_iterations"`
	QualLOCCoveragePct Num `json:"qual_loc_coverage_pct"`
}

// CycleSamples returns the pooled cycle durations (seconds).
func (a *Agg) CycleSamples() []int64 { return a.cycle }

type accumulator struct {
	agg          Agg
	committers   map[int]bool
	reviewers    map[int]bool
	active       map[int]bool
	personMonths map[[2]int]bool
	months       map[int]bool
	repos        map[int64]bool
	contributors map[int]bool
}

func newAcc() *accumulator {
	return &accumulator{committers: map[int]bool{}, reviewers: map[int]bool{}, active: map[int]bool{},
		personMonths: map[[2]int]bool{}, months: map[int]bool{}, repos: map[int64]bool{}, contributors: map[int]bool{}}
}

func (a *accumulator) add(c *Cell) {
	g := &a.agg
	g.Commits += c.Commits
	g.Added += c.Added
	g.Removed += c.Removed
	g.LOCMeasured += c.LOCMeasured
	g.LOCOversize += c.LOCOversize
	g.LOCUnavailable += c.LOCUnavailable
	g.Authored += c.Authored
	g.Completed += c.Completed
	g.Merged += c.Merged
	g.ReviewedPRs += c.ReviewedPRs
	g.RevisionSum += c.RevisionSum
	g.OneRevision += c.OneRevision
	g.RevisionIncomplete += c.RevisionIncomplete
	g.Participations += c.Participations
	g.Approvals += c.Approvals
	g.Comments += c.Comments
	g.QualPRs += c.QualPRs
	g.QualLOCMeasured += c.QualLOCMeasured
	g.QualAdded += c.QualAdded
	g.QualRemoved += c.QualRemoved
	g.QualReviewKnown += c.QualReviewKnown
	g.QualMeanSum += c.QualMeanSum
	g.QualMaxSum += c.QualMaxSum
	g.ScanCompared += c.ScanCompared
	for sev, n := range c.ScanNew {
		if g.ScanNew == nil {
			g.ScanNew = map[string]int{}
		}
		g.ScanNew[sev] += n
	}
	g.cycle = append(g.cycle, c.Cycle...)
	if c.Commits > 0 || c.Authored > 0 || c.Completed > 0 || c.Participations > 0 {
		a.contributors[c.Actor] = true
	}
	if c.Commits > 0 {
		a.committers[c.Actor] = true
		a.active[c.Actor] = true
		a.personMonths[[2]int{c.Actor, c.Month}] = true
		a.months[c.Month] = true
		a.repos[c.Repo] = true
	}
	if c.Participations > 0 {
		a.reviewers[c.Actor] = true
		a.active[c.Actor] = true
		a.repos[c.Repo] = true
	}
}

func (a *accumulator) finish() *Agg {
	g := &a.agg
	g.CommitPeople, g.ReviewPeople, g.ActivePeople = len(a.committers), len(a.reviewers), len(a.active)
	g.PersonMonths, g.MonthsWithCommits, g.ReposTouched = len(a.personMonths), len(a.months), len(a.repos)
	g.Contributors = len(a.contributors)
	g.computeRates()
	return g
}

func (g *Agg) computeRates() {
	pm := int64(g.PersonMonths)
	const noPM = "no commit-active person-months in this selection"
	r := &g.Rates
	r.CommitsPerPM = ratio(float64(g.Commits), pm, noPM)
	if g.Commits > 0 && g.LOCMeasured == 0 {
		const noLOC = "no commit in this selection has line statistics"
		r.NetPerPM, r.AddedPerPM, r.RemovedPerPM = na(noLOC), na(noLOC), na(noLOC)
	} else {
		r.NetPerPM = ratio(float64(g.Added-g.Removed), pm, noPM)
		r.AddedPerPM = ratio(float64(g.Added), pm, noPM)
		r.RemovedPerPM = ratio(float64(g.Removed), pm, noPM)
	}
	if g.Commits > 0 {
		r.LOCCoveragePct = val(100*float64(g.LOCMeasured)/float64(g.Commits), int64(g.Commits))
	} else {
		r.LOCCoveragePct = na("no eligible commits")
	}
	rp := int64(g.ReviewedPRs)
	const noReviewed = "no completed PR with a reviewed revision"
	r.RevisionsPerPR = ratio(float64(g.RevisionSum), rp, noReviewed)
	if rp == 0 {
		r.OneRevisionPct = na(noReviewed)
	} else {
		r.OneRevisionPct = val(100*float64(g.OneRevision)/float64(rp), rp)
	}
	if m, ok := MedianInt64(g.cycle); ok {
		r.CycleMedianSeconds = val(m, int64(len(g.cycle)))
	} else {
		r.CycleMedianSeconds = na("no completed PRs")
	}
	ap := int64(g.ActivePeople)
	const noActive = "nobody committed or reviewed in this selection"
	r.CompletedPerActive = ratio(float64(g.Completed), ap, noActive)
	r.ReviewsPerActive = ratio(float64(g.Participations), ap, noActive)
	r.ApprovalsPerActive = ratio(float64(g.Approvals), ap, noActive)
	r.CommentsPerActive = ratio(float64(g.Comments), ap, noActive)
	rk := int64(g.QualReviewKnown)
	switch {
	case g.QualPRs == 0:
		r.AvgIterations, r.AvgMaxIterations = na("no qualifying PRs"), na("no qualifying PRs")
	case rk == 0:
		r.AvgIterations, r.AvgMaxIterations = na("review history unavailable"), na("review history unavailable")
	default:
		r.AvgIterations = val(g.QualMeanSum/float64(rk), rk)
		r.AvgMaxIterations = val(float64(g.QualMaxSum)/float64(rk), rk)
	}
	if g.QualPRs > 0 {
		r.QualLOCCoveragePct = val(100*float64(g.QualLOCMeasured)/float64(g.QualPRs), int64(g.QualPRs))
	} else {
		r.QualLOCCoveragePct = na("no qualifying PRs")
	}
}

// Aggregate pools every cell of a scope under a filter.
func (d *Dataset) Aggregate(s Scope, f Filter) *Agg {
	a := newAcc()
	for i := range d.Cells {
		c := &d.Cells[i]
		if s[c.Actor] && f.match(c) {
			a.add(c)
		}
	}
	return a.finish()
}

// Contributors counts the distinct people of a scope with any activity inside the filter, optionally restricted to
// a set of months (absolute indices) and/or repositories. It backs disclosure control: a set of withheld cells is
// only safe when, taken together, it was produced by enough different people.
func (d *Dataset) Contributors(s Scope, f Filter, months map[int]bool, repos map[int64]bool) int {
	seen := map[int]bool{}
	for i := range d.Cells {
		c := &d.Cells[i]
		if !s[c.Actor] || !f.match(c) || (months != nil && !months[c.Month]) || (repos != nil && !repos[c.Repo]) {
			continue
		}
		if c.Commits > 0 || c.Authored > 0 || c.Completed > 0 || c.Participations > 0 {
			seen[c.Actor] = true
		}
	}
	return len(seen)
}

// AggregateByMonth returns one Agg per month of the filter range (index-aligned with Months[f.From:f.To+1]).
func (d *Dataset) AggregateByMonth(s Scope, f Filter) []*Agg {
	accs := make([]*accumulator, f.To-f.From+1)
	for i := range accs {
		accs[i] = newAcc()
	}
	for i := range d.Cells {
		c := &d.Cells[i]
		if s[c.Actor] && f.match(c) {
			accs[c.Month-f.From].add(c)
		}
	}
	out := make([]*Agg, len(accs))
	for i, a := range accs {
		out[i] = a.finish()
	}
	return out
}

// AggregateByRepo returns one Agg per repository with any cell in the selection.
func (d *Dataset) AggregateByRepo(s Scope, f Filter) map[int64]*Agg {
	accs := map[int64]*accumulator{}
	for i := range d.Cells {
		c := &d.Cells[i]
		if s[c.Actor] && f.match(c) {
			a := accs[c.Repo]
			if a == nil {
				a = newAcc()
				accs[c.Repo] = a
			}
			a.add(c)
		}
	}
	out := make(map[int64]*Agg, len(accs))
	for k, a := range accs {
		out[k] = a.finish()
	}
	return out
}

// AggregateByActor returns one Agg per actor of the scope that has any cell in the selection.
func (d *Dataset) AggregateByActor(s Scope, f Filter) map[int]*Agg {
	accs := map[int]*accumulator{}
	for i := range d.Cells {
		c := &d.Cells[i]
		if s[c.Actor] && f.match(c) {
			a := accs[c.Actor]
			if a == nil {
				a = newAcc()
				accs[c.Actor] = a
			}
			a.add(c)
		}
	}
	out := make(map[int]*Agg, len(accs))
	for k, a := range accs {
		out[k] = a.finish()
	}
	return out
}

// CompareRow is one line of the comparison table.
type CompareRow struct {
	Group    string `json:"group"`
	Key      string `json:"key"`
	Label    string `json:"label"`
	Unit     string `json:"unit"`
	Kind     string `json:"kind"` // "rate" (comparable) | "count" (absolute; no baseline difference)
	Selected Num    `json:"selected"`
	Org      Num    `json:"org"`
	DiffPct  Num    `json:"diff_pct"`
}

func diff(sel, org Num) Num {
	if sel.V == nil {
		return na("selected value not available")
	}
	if org.V == nil {
		return na("organisation baseline not available")
	}
	if d, ok := RelativeDiffPct(*sel.V, *org.V, true); ok {
		return val(d, org.N)
	}
	return na("organisation baseline is zero")
}

func count(n int) Num { return val(float64(n), int64(n)) }

// CompareActivity builds the Delivery/Velocity, Collaboration and Activity groups of the comparison
// table: the selected scope next to the whole in-scope organisation under the same filter and policy.
// Absolute counts stay counts: no relative difference is computed for them.
func CompareActivity(sel, org *Agg, selHead, orgHead int) []CompareRow {
	rate := func(group, key, label, unit string, s, o Num) CompareRow {
		return CompareRow{Group: group, Key: key, Label: label, Unit: unit, Kind: "rate", Selected: s, Org: o, DiffPct: diff(s, o)}
	}
	cnt := func(group, key, label, unit string, s, o int) CompareRow {
		return CompareRow{Group: group, Key: key, Label: label, Unit: unit, Kind: "count", Selected: count(s), Org: count(o),
			DiffPct: na("absolute count (not a comparable rate)")}
	}
	return []CompareRow{
		rate("Delivery / Velocity", "net_per_pm", "Net commit LOC per active person-month", "lines", sel.Rates.NetPerPM, org.Rates.NetPerPM),
		rate("Delivery / Velocity", "added_per_pm", "Commit LOC added per active person-month", "lines", sel.Rates.AddedPerPM, org.Rates.AddedPerPM),
		rate("Delivery / Velocity", "removed_per_pm", "Commit LOC removed per active person-month", "lines", sel.Rates.RemovedPerPM, org.Rates.RemovedPerPM),
		rate("Delivery / Velocity", "commits_per_pm", "Commits per active person-month", "commits", sel.Rates.CommitsPerPM, org.Rates.CommitsPerPM),
		rate("Delivery / Velocity", "completed_per_active", "PRs completed per active person", "PRs", sel.Rates.CompletedPerActive, org.Rates.CompletedPerActive),
		rate("Delivery / Velocity", "cycle_median_seconds", "Median PR cycle time", "duration", sel.Rates.CycleMedianSeconds, org.Rates.CycleMedianSeconds),
		rate("Collaboration", "revisions_per_pr", "Revisions per reviewed PR", "revisions", sel.Rates.RevisionsPerPR, org.Rates.RevisionsPerPR),
		rate("Collaboration", "one_revision_pct", "Reviewed PRs with one revision", "%", sel.Rates.OneRevisionPct, org.Rates.OneRevisionPct),
		rate("Collaboration", "reviews_per_active", "Review participations per active person", "reviewer–PR", sel.Rates.ReviewsPerActive, org.Rates.ReviewsPerActive),
		rate("Collaboration", "approvals_per_active", "Approvals given per active person", "approvals", sel.Rates.ApprovalsPerActive, org.Rates.ApprovalsPerActive),
		rate("Collaboration", "comments_per_active", "Review comments per active person", "comments", sel.Rates.CommentsPerActive, org.Rates.CommentsPerActive),
		rate("Collaboration", "avg_review_iterations", "Average review iterations (qualifying PRs)", "rounds", sel.Rates.AvgIterations, org.Rates.AvgIterations),
		rate("Collaboration", "avg_max_review_iterations", "Average maximum review iterations (qualifying PRs)", "rounds", sel.Rates.AvgMaxIterations, org.Rates.AvgMaxIterations),
		cnt("Activity", "headcount", "Headcount (descendants)", "people", selHead, orgHead),
		cnt("Activity", "commit_people", "People committing", "people", sel.CommitPeople, org.CommitPeople),
		cnt("Activity", "active_people", "People committing or reviewing", "people", sel.ActivePeople, org.ActivePeople),
		cnt("Activity", "repos_touched", "Repositories touched", "repositories", sel.ReposTouched, org.ReposTouched),
		cnt("Activity", "months_with_commits", "Months with commits", "months", sel.MonthsWithCommits, org.MonthsWithCommits),
		cnt("Activity", "commits", "Commits", "commits", sel.Commits, org.Commits),
		cnt("Activity", "prs_completed", "PRs completed", "PRs", sel.Completed, org.Completed),
		cnt("Activity", "prs_merged", "PRs merged into the contribution branch", "PRs", sel.Merged, org.Merged),
		cnt("Activity", "participations", "Review participations", "reviewer–PR", sel.Participations, org.Participations),
	}
}

// SortedRepoIDs returns repository ids of a per-repo map, most commits first, then name.
func (d *Dataset) SortedRepoIDs(by map[int64]*Agg) []int64 {
	ids := make([]int64, 0, len(by))
	for id := range by {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := by[ids[i]], by[ids[j]]
		if a.Commits != b.Commits {
			return a.Commits > b.Commits
		}
		ra, rb := d.repoByID[ids[i]], d.repoByID[ids[j]]
		if ra != nil && rb != nil && ra.Name != rb.Name {
			return ra.Name < rb.Name
		}
		return ids[i] < ids[j]
	})
	return ids
}
