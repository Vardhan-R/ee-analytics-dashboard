package metrics

import (
	"sort"
	"time"
)

// BugMonth is the monthly flow of eligible bugs.
type BugMonth struct {
	Month    string `json:"month"`
	Raised   int    `json:"raised"`
	Resolved int    `json:"resolved"`
}

// BugSummary describes a set of bugs (initiative, mapped team or site) as of the cutoff. Every mean and
// median carries its own denominator; nothing here is attributed to an individual.
type BugSummary struct {
	Raw                int            `json:"raw"` // every bug of the set, deduplicated by stable issue id
	EligibleResolved   int            `json:"eligible_resolved"`
	EligibleUnresolved int            `json:"eligible_unresolved"`
	Excluded           int            `json:"excluded"`
	ExcludedBy         map[string]int `json:"excluded_by,omitempty"`
	Incomplete         int            `json:"incomplete"` // eligible, but duration not trustworthy
	IncompleteBy       map[string]int `json:"incomplete_by,omitempty"`

	ResolvedMeanRunning Num `json:"resolved_mean_running_seconds"` // development-side time, eligible resolved, complete
	OngoingMeanRunning  Num `json:"ongoing_mean_running_seconds"`  // accrued to the cutoff, eligible unresolved, complete
	MedianElapsed       Num `json:"median_elapsed_seconds"`        // creation → resolution, eligible resolutions in the period

	Raised       int `json:"raised"`         // eligible, created in the period
	Resolved     int `json:"resolved"`       // eligible, effective resolution in the period
	OpenAtCutoff int `json:"open_at_cutoff"` // eligible unresolved, including bugs older than the period

	Reopened    int `json:"reopened"`     // distinct eligible bugs with ≥1 terminal→open transition
	ReopenKnown int `json:"reopen_known"` // eligible bugs whose history is complete (denominator)
	QADetected  int `json:"qa_detected"`
	QAKnown     int `json:"qa_known"`

	Monthly []BugMonth `json:"monthly"`
}

func meanSeconds(vals []int64, reason string) Num {
	if len(vals) == 0 {
		return na(reason)
	}
	var sum float64
	for _, v := range vals {
		sum += float64(v)
	}
	return val(sum/float64(len(vals)), int64(len(vals)))
}

// SummariseBugs pools a set of bugs. Flows (raised, resolved, resolved mean, median) follow the filter's
// month range; inventories (open at cutoff, ongoing mean) are as of the cutoff.
func (d *Dataset) SummariseBugs(bugs []*BugFact, f Filter) BugSummary {
	s := BugSummary{ExcludedBy: map[string]int{}, IncompleteBy: map[string]int{}}
	months := make([]BugMonth, 0, f.To-f.From+1)
	for i := f.From; i <= f.To && i < len(d.Months); i++ {
		months = append(months, BugMonth{Month: d.Months[i].Format("2006-01")})
	}
	inRange := func(t time.Time) (int, bool) {
		i := d.MonthIndex(t)
		return i - f.From, i >= f.From && i <= f.To
	}
	var resolvedRunning, ongoingRunning, elapsed []int64
	seen := map[string]bool{}
	for _, b := range bugs {
		k := b.Site + "\x00" + b.ID
		if seen[k] {
			continue // a bug in several overlapping modules counts once
		}
		seen[k] = true
		s.Raw++
		if !b.Eligible {
			s.Excluded++
			s.ExcludedBy[b.Exclusion]++
			continue
		}
		if !b.Complete {
			s.Incomplete++
			s.IncompleteBy[b.IncompleteReason]++
		}
		if i, ok := inRange(b.Created); ok {
			s.Raised++
			months[i].Raised++
		}
		if b.ReopenCount != nil {
			s.ReopenKnown++
			if *b.ReopenCount > 0 {
				s.Reopened++
			}
		}
		if b.QADetected != nil {
			s.QAKnown++
			if *b.QADetected {
				s.QADetected++
			}
		}
		if b.State == BugResolved {
			s.EligibleResolved++
			if b.ResolvedAt == nil {
				continue
			}
			if i, ok := inRange(*b.ResolvedAt); ok {
				s.Resolved++
				months[i].Resolved++
				if b.Complete && b.Elapsed != nil { // an unreliable history gives an unreliable resolution instant
					elapsed = append(elapsed, *b.Elapsed)
				}
				if b.Complete && b.Running != nil {
					resolvedRunning = append(resolvedRunning, *b.Running)
				}
			}
			continue
		}
		s.EligibleUnresolved++
		s.OpenAtCutoff++
		if b.Complete && b.Running != nil {
			ongoingRunning = append(ongoingRunning, *b.Running)
		}
	}
	s.Monthly = months
	s.ResolvedMeanRunning = meanSeconds(resolvedRunning, "no eligible resolved bug with a complete duration in this selection")
	s.OngoingMeanRunning = meanSeconds(ongoingRunning, "no eligible unresolved bug with a complete duration")
	if m, ok := MedianInt64(elapsed); ok {
		s.MedianElapsed = val(m, int64(len(elapsed)))
	} else {
		s.MedianElapsed = na("no eligible resolution with a complete history in this selection")
	}
	return s
}

func refActive(r ScopeRef, at time.Time) bool {
	return (r.From == nil || !at.Before(*r.From)) && (r.To == nil || at.Before(*r.To))
}

func activeIDs(refs []ScopeRef, at time.Time) map[string]bool {
	m := map[string]bool{}
	for _, r := range refs {
		if refActive(r, at) {
			m[r.ID] = true
		}
	}
	return m
}

// TeamsUnder returns the configured teams whose lead is the node or sits below it. Team quality rolls up
// through the hierarchy by this placement; bugs and test cases are never assigned to the lead as a person.
func (d *Dataset) TeamsUnder(n *PersonNode) []TeamInfo {
	inside := map[int64]bool{n.ID: true}
	var walk func(x *PersonNode)
	walk = func(x *PersonNode) {
		for _, c := range x.Children {
			inside[c.ID] = true
			walk(c)
		}
	}
	walk(n)
	var out []TeamInfo
	for _, t := range d.Context.Teams {
		if t.LeadPersonID != nil && inside[*t.LeadPersonID] {
			out = append(out, t)
		}
	}
	return out
}

// BugsOfTeams returns the distinct bugs mapped to any of the teams (module membership or project, as of
// the cutoff), deduplicated by stable issue id across overlapping modules.
func (d *Dataset) BugsOfTeams(teams []TeamInfo) []*BugFact {
	mods, projects := map[string]bool{}, map[string]bool{}
	for _, t := range teams {
		for id := range activeIDs(t.JiraModules, d.Cutoff) {
			mods[id] = true
		}
		for id := range activeIDs(t.JiraProjects, d.Cutoff) {
			projects[id] = true
		}
	}
	var out []*BugFact
	for i := range d.Bugs {
		b := &d.Bugs[i]
		hit := projects[b.ProjectID]
		for _, m := range b.Modules {
			hit = hit || mods[m]
		}
		if hit {
			out = append(out, b)
		}
	}
	return out
}

// AllBugs returns every bug of the run (site totals, including bugs without a module or module field).
func (d *Dataset) AllBugs() []*BugFact {
	out := make([]*BugFact, len(d.Bugs))
	for i := range d.Bugs {
		out[i] = &d.Bugs[i]
	}
	return out
}

// BugsOfProject returns the bugs currently grouped under a project (current-project grouping policy).
func (d *Dataset) BugsOfProject(projectID string) []*BugFact {
	var out []*BugFact
	for i := range d.Bugs {
		if d.Bugs[i].ProjectID == projectID {
			out = append(out, &d.Bugs[i])
		}
	}
	return out
}

// QAOfTeams summarises the distinct ACTIVE test cases of the teams' QA modules (a case in two mapped
// modules counts once). teams == nil means the whole inventory.
func (d *Dataset) QAOfTeams(teams []TeamInfo, all bool) QASummary {
	mods := map[string]bool{}
	for _, t := range teams {
		for id := range activeIDs(t.QAModules, d.Cutoff) {
			mods[id] = true
		}
	}
	var s QASummary
	for _, t := range d.Tests {
		if !t.Active {
			continue
		}
		hit := all
		for _, m := range t.Modules {
			hit = hit || mods[m]
		}
		if hit {
			s.Add(t.Class)
		}
	}
	return s
}

// QAView is a QA inventory with its derived coverage.
type QAView struct {
	QASummary
	Automated   int `json:"automated"`
	Automatable int `json:"automatable"`
	CoveragePct Num `json:"coverage_pct"`
	Classified  int `json:"classified"`
}

// NewQAView derives the displayed QA measures.
func NewQAView(s QASummary, inventoryKnown bool) QAView {
	v := QAView{QASummary: s, Automated: s.Automated(), Automatable: s.Automatable(), Classified: s.Classified()}
	switch pct, ok := s.CoveragePct(); {
	case !inventoryKnown:
		v.CoveragePct = na("QA inventory not collected for this cutoff")
	case ok:
		v.CoveragePct = val(pct, int64(s.Automatable()))
	default:
		v.CoveragePct = na("no automatable test case (automated + pending = 0)")
	}
	return v
}

// AsOf returns the instant inventories are evaluated at: the end of the filter's last month, capped by the cutoff.
func (d *Dataset) AsOf(f Filter) time.Time {
	if f.To < 0 || f.To >= len(d.Months) {
		return d.Cutoff
	}
	end := d.Months[f.To].AddDate(0, 1, 0)
	if end.After(d.Cutoff) {
		return d.Cutoff
	}
	return end
}

// LatestAnalysis returns the latest analysis of a repository at or before an instant.
func (d *Dataset) LatestAnalysis(repo int64, asOf time.Time) *AnalysisFact {
	var best *AnalysisFact
	for i := range d.Analyses {
		a := &d.Analyses[i]
		if a.RepoID != repo || a.At.After(asOf) {
			continue
		}
		if best == nil || a.At.After(best.At) {
			best = a
		}
	}
	return best
}

// RepoQuality is the analysis picture of one repository.
type RepoQuality struct {
	RepoID     int64      `json:"repo_id"`
	Coverage   Num        `json:"coverage_pct"`
	Tests      Num        `json:"unit_tests"`
	PassPct    Num        `json:"pass_pct"`
	AnalysedAt *time.Time `json:"analysed_at,omitempty"`
}

// RepoQualityAt selects the analysis applicable at an instant and reports each field's availability.
func (d *Dataset) RepoQualityAt(repo int64, asOf time.Time) RepoQuality {
	q := RepoQuality{RepoID: repo}
	a := d.LatestAnalysis(repo, asOf)
	if a == nil {
		const r = "no analysis for this repository at this date"
		q.Coverage, q.Tests, q.PassPct = na(r), na(r), na(r)
		return q
	}
	at := a.At
	q.AnalysedAt = &at
	field := func(v *float64) Num {
		if v == nil {
			return na("measure not reported by the analysis")
		}
		return val(*v, 1)
	}
	q.Coverage, q.PassPct = field(a.Coverage), field(a.PassPct)
	if a.Tests != nil {
		q.Tests = val(float64(*a.Tests), 1)
	} else {
		q.Tests = na("measure not reported by the analysis")
	}
	return q
}

// WeightedQuality is the commit-weighted analysis picture of a scope.
type WeightedQuality struct {
	Coverage       Num        `json:"coverage_pct"` // N = repositories reporting
	PassPct        Num        `json:"pass_pct"`
	Tests          Num        `json:"unit_tests"` // sum over reporting repositories
	ReposReporting int        `json:"repos_reporting"`
	ReposTouched   int        `json:"repos_touched"`
	LatestAnalysis *time.Time `json:"latest_analysis,omitempty"`
	OldestAnalysis *time.Time `json:"oldest_analysis,omitempty"`
}

// WeightedRepoQuality weights each repository's coverage and pass rate by the scope's eligible commits in
// that repository during the period, dividing by the weights of repositories that report the measure.
// Repository analysis coverage is distinct from QA test-case automation coverage.
func (d *Dataset) WeightedRepoQuality(byRepo map[int64]*Agg, asOf time.Time) WeightedQuality {
	var cov, pass []Weighted
	var tests float64
	testRepos := 0
	w := WeightedQuality{}
	ids := make([]int64, 0, len(byRepo))
	for id := range byRepo {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		a := byRepo[id]
		if a.Commits == 0 {
			continue
		}
		w.ReposTouched++
		an := d.LatestAnalysis(id, asOf)
		if an == nil {
			cov = append(cov, Weighted{Weight: float64(a.Commits)})
			continue
		}
		w.ReposReporting++
		at := an.At
		if w.LatestAnalysis == nil || at.After(*w.LatestAnalysis) {
			w.LatestAnalysis = &at
		}
		if w.OldestAnalysis == nil || at.Before(*w.OldestAnalysis) {
			w.OldestAnalysis = &at
		}
		if an.Coverage != nil {
			cov = append(cov, Weighted{Value: *an.Coverage, Weight: float64(a.Commits), Present: true})
		}
		if an.PassPct != nil {
			pass = append(pass, Weighted{Value: *an.PassPct, Weight: float64(a.Commits), Present: true})
		}
		if an.Tests != nil {
			tests += float64(*an.Tests)
			testRepos++
		}
	}
	const none = "no touched repository reports this measure"
	if m, _, n, ok := WeightedMean(cov); ok {
		w.Coverage = val(m, int64(n))
	} else {
		w.Coverage = na(none)
	}
	if m, _, n, ok := WeightedMean(pass); ok {
		w.PassPct = val(m, int64(n))
	} else {
		w.PassPct = na(none)
	}
	if testRepos > 0 {
		w.Tests = val(tests, int64(testRepos))
	} else {
		w.Tests = na(none)
	}
	return w
}

// SecuritySummary is the lifecycle-findings picture of a set of repositories at an instant.
type SecuritySummary struct {
	OpenCriticalHigh Num        `json:"open_critical_high"` // distinct open SAST findings, critical or high
	OpenDependency   Num        `json:"open_dependency"`    // distinct open dependency alerts
	SecretsExposed   Num        `json:"secrets_exposed"`    // distinct secret detections open at the instant
	MeanTimeToFix    Num        `json:"mean_time_to_fix_seconds"`
	AsOf             time.Time  `json:"as_of"`
	Feeds            []FeedInfo `json:"feeds"`
}

func (d *Dataset) feedCovers(category string) (bool, *time.Time) {
	var latest *time.Time
	ok := false
	for _, f := range d.Context.Feeds {
		for _, c := range f.Categories {
			if c == category {
				ok = true
				at := f.ObservedAt
				if latest == nil || at.After(*latest) {
					latest = &at
				}
			}
		}
	}
	return ok, latest
}

// SummariseSecurity counts distinct findings open at asOf and averages detection→fix durations of findings
// fixed inside the filter period with known dates. A category no approved feed covers is N/A (source
// missing), which is different from a measured zero. repos == nil selects every finding.
func (d *Dataset) SummariseSecurity(repos map[int64]bool, f Filter) SecuritySummary {
	asOf := d.AsOf(f)
	s := SecuritySummary{AsOf: asOf, Feeds: d.Context.Feeds}
	var from time.Time
	if f.From >= 0 && f.From < len(d.Months) {
		from = d.Months[f.From]
	}
	openAt := func(x *FindingFact) bool {
		if x.Detected != nil && x.Detected.After(asOf) {
			return false
		}
		if x.Fixed != nil {
			return x.Fixed.After(asOf)
		}
		return x.Status == "open"
	}
	var critHigh, dep, secrets int
	var fixes []int64
	for i := range d.Findings {
		x := &d.Findings[i]
		if repos != nil && (x.RepoID == nil || !repos[*x.RepoID]) {
			continue
		}
		if openAt(x) {
			switch x.Category {
			case "sast":
				if x.Severity == "critical" || x.Severity == "high" {
					critHigh++
				}
			case "dependency":
				dep++
			case "secret":
				secrets++
			}
		}
		if x.Category != "secret" && x.Fixed != nil && x.Detected != nil && !x.Fixed.Before(from) && !x.Fixed.After(asOf) && !x.Fixed.Before(*x.Detected) {
			fixes = append(fixes, int64(x.Fixed.Sub(*x.Detected)/time.Second))
		}
	}
	missing := func(cat string) Num { return na("no approved feed covers " + cat + " findings") }
	sast, _ := d.feedCovers("sast")
	depOK, _ := d.feedCovers("dependency")
	secOK, _ := d.feedCovers("secret")
	if sast {
		s.OpenCriticalHigh = val(float64(critHigh), int64(critHigh))
	} else {
		s.OpenCriticalHigh = missing("vulnerability (SAST)")
	}
	if depOK {
		s.OpenDependency = val(float64(dep), int64(dep))
	} else {
		s.OpenDependency = missing("dependency")
	}
	if secOK {
		s.SecretsExposed = val(float64(secrets), int64(secrets))
	} else {
		s.SecretsExposed = missing("secret")
	}
	switch {
	case !sast && !depOK:
		s.MeanTimeToFix = missing("vulnerability")
	case len(fixes) == 0:
		s.MeanTimeToFix = na("no finding with known detection and fix dates was fixed in this period")
	default:
		s.MeanTimeToFix = meanSeconds(fixes, "")
	}
	return s
}
