package metrics_test

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/config"
	fx "ee-analytics/internal/fixture"
	"ee-analytics/internal/metrics"
	"ee-analytics/internal/storage"
	"ee-analytics/internal/testdb"
)

// The scenario is entirely synthetic (fixture package): one EVP, a manager with two teams, a second
// branch, outside/unmatched/bot contributors, two repositories whose default and contribution refs
// differ, and JIRA/QA/analysis/security/scan data. Cutoff 2026-03-20 12:00 UTC ⇒ March is month-to-date.

func day(month time.Month, d int) time.Time { return time.Date(2026, month, d, 10, 0, 0, 0, time.UTC) }

var cutoff = time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)

type scenario struct {
	st  *storage.Store
	cfg *config.Config
	w   *fx.World
	ctx context.Context
	t   *testing.T
}

func testConfig(site string) *config.Config {
	cfg := config.Default()
	cfg.Jira.SiteURL = site
	cfg.Jira.ModuleFieldIDs = []string{"customfield_mod"}
	cfg.QA.Enabled = true
	cfg.QA.AutomationFieldID = "customfield_auto"
	cfg.QA.InactiveStatusIDs = []string{"st-dropped"}
	cfg.QA.AutomationMap = map[string][]string{"U": {"opt-u"}, "A": {"opt-a"}, "P": {"opt-p"}, "N": {"opt-n"}}
	return cfg
}

func build(t *testing.T) *scenario {
	t.Helper()
	st := testdb.New(t)
	ctx := context.Background()
	w := fx.New(ctx, st, cutoff.Add(time.Hour))
	s := &scenario{st: st, cfg: testConfig(w.Site), w: w, ctx: ctx, t: t}

	// ---- organisation
	w.Person("evp", "Eve Root", "Executive Vice President", "")
	w.Person("mgr", "Morgan Manager", "Director of Engineering", "evp")
	w.Person("lead1", "Lee One", "Engineering Manager", "mgr")
	w.Person("a1", "Alice Able", "Software Engineer", "lead1")
	w.Person("a2", "Arun Two", "Software Engineer", "lead1")
	w.Person("lead2", "Lena Two", "Engineering Manager", "mgr")
	w.Person("b1", "Bo One", "Software Engineer", "lead2")
	w.Person("rv", "Rita Viewer", "QA Engineer", "lead2")
	w.Person("pm", "Pat Manager", "Product Manager", "lead2")
	w.Person("pmr", "Priya Raiser", "Product Manager", "lead2")
	w.Person("s1", "Sam One", "Software Engineer", "lead2")
	w.Person("s2", "Sam Two", "Software Engineer", "lead2")
	w.SetMail("s1", "shared@example.test")
	w.SetMail("s2", "shared@example.test")
	w.Person("other", "Olga Other", "Director of Platform", "evp")
	w.Person("o1", "Omar One", "Software Engineer", "other")
	w.Snapshot(day(1, 1), true)

	// ---- repositories: alpha (default = contribution = main), beta (default main, contribution develop)
	for _, r := range []string{"alpha", "beta", "gamma", "delta", "epsilon"} {
		w.Repo(r, "refs/heads/main")
	}
	w.Repo("hollow", "") // empty repository
	w.ContributionBranch("alpha", "refs/heads/main")
	w.ContributionBranch("beta", "refs/heads/develop")
	w.CoverAll()

	// ---- commits on the integration branch (the contribution branch; for alpha it is also the default ref)
	c := func(repo, label, author string, at time.Time, files ...storage.FileStat) {
		w.Commit(fx.CommitSpec{Repo: repo, Label: label, Author: author, At: at, Files: files})
	}
	c("alpha", "mgr-1", "mgr", day(1, 6), fx.File("svc/a.go", 10, 2))
	c("alpha", "a1-1", "a1", day(1, 7), fx.File("src/a.go", 100, 20), fx.File("package-lock.json", 4000, 3900), fx.Binary("logo.png"))
	c("alpha", "a1-2", "a1", day(1, 9), fx.File("src/b.go", 50, 10))
	c("alpha", "a1-3", "a1", day(2, 3), fx.File("src/b.go", 5, 40)) // negative net
	w.Commit(fx.CommitSpec{Repo: "alpha", Label: "m1", Author: "a1", At: day(1, 12), Merge: true, Files: []storage.FileStat{fx.File("src/x.go", 120, 30)}})
	// beta integrates into develop: commits are measured there; a commit only on its default ref is not counted.
	w.Commit(fx.CommitSpec{Repo: "beta", Label: "a2-1", Author: "a2", At: day(2, 10), Ref: "refs/heads/develop", Files: []storage.FileStat{fx.File("lib/c.go", 30, 0)}})
	w.Commit(fx.CommitSpec{Repo: "beta", Label: "a2-release-only", Author: "a2", At: day(2, 11), Ref: "refs/heads/main", Files: []storage.FileStat{fx.File("lib/r.go", 999, 0)}})
	// merge commit of PR 3 on beta's integration branch (a merge commit: not part of commit volume or LOC)
	w.Commit(fx.CommitSpec{Repo: "beta", Label: "b3-merge", Author: "b1", At: day(2, 6), Ref: "refs/heads/develop", Merge: true})
	c("alpha", "a2-big", "a2", day(3, 3), fx.File("data/seed.sql", 30001, 20000))   // above the 50,000 threshold
	c("alpha", "a2-edge", "a2", day(3, 4), fx.File("data/seed2.sql", 30000, 20000)) // exactly at the threshold
	c("alpha", "b1-1", "b1", day(3, 5), fx.File("src/d.go", 7, 7))                  // offsetting additions and deletions
	w.Commit(fx.CommitSpec{Repo: "alpha", Label: "b1-nostat", Author: "b1", At: day(1, 20), NoStat: true})
	c("alpha", "ext-1", "ext", day(1, 8), fx.File("src/e.go", 1000, 0)) // verified outside (ADO link below)
	w.Commit(fx.CommitSpec{Repo: "alpha", Label: "bot-1", Author: "build", At: day(1, 8), Files: []storage.FileStat{fx.File("ci.yml", 3, 3)}})
	w.Commit(fx.CommitSpec{Repo: "alpha", Label: "amb-1", Author: "Sam", AuthorEmail: "shared@example.test", At: day(2, 2), Files: []storage.FileStat{fx.File("src/s.go", 9, 1)}})
	// Same display name as a1 but a different, unknown address: must never be merged into a1.
	w.Commit(fx.CommitSpec{Repo: "alpha", Label: "namesake", Author: "Alice Able", AuthorEmail: "alice@other.test", At: day(1, 15), Files: []storage.FileStat{fx.File("src/n.go", 77, 0)}})
	c("alpha", "evp-1", "evp", day(1, 5), fx.File("README.md", 3, 0)) // the root's own work
	c("gamma", "o1-g", "o1", day(1, 10), fx.File("g.go", 200, 0))
	for i, l := range []string{"o1-d1", "o1-d2", "o1-d3"} {
		c("delta", l, "o1", day(1, 11+i), fx.File("d.go", 10, 1))
	}
	c("epsilon", "o1-e", "o1", day(1, 20), fx.File("e.go", 1, 1))

	// ---- pull requests
	w.ADO("ext", fx.Outside)
	w.PR(fx.PRSpec{Repo: "alpha", Number: 1, Creator: "a1", Status: "completed", Created: day(1, 10), Closed: fx.T(day(1, 12)), Target: "refs/heads/main",
		Strategy: "noFastForward", MergeLabel: "m1", LOC: &[2]int64{120, 30},
		Revs: []fx.Rev{{At: day(1, 10), Sig: "v1"}, {At: day(1, 11), Sig: "v2"}},
		Events: []fx.Ev{
			{Kind: "system", At: day(1, 10)},
			{Kind: "thread", By: "a2", At: day(1, 10).Add(time.Hour), Iter: 1},
			{Kind: "reply", By: "a1", At: day(1, 10).Add(2 * time.Hour)}, // author reply: not feedback
			{Kind: "thread", By: "a2", At: day(1, 11).Add(time.Hour), Iter: 2},
			{Kind: "thread", By: "build", ByKind: fx.Bot, At: day(1, 11).Add(2 * time.Hour)}, // bot comment
			{Kind: "vote", By: "lead1", At: day(1, 12).Add(-2 * time.Hour), Vote: 10},
			{Kind: "vote", By: "rv", At: day(1, 12).Add(-time.Hour), Vote: 10},
		}})
	// Opened in January, completed in February; vote-only feedback; merge commit not on the default ref.
	w.PR(fx.PRSpec{Repo: "alpha", Number: 2, Creator: "a1", Status: "completed", Created: day(1, 28), Closed: fx.T(day(2, 3)), Target: "refs/heads/main",
		Strategy: "squash", LOC: &[2]int64{10, 0}, Events: []fx.Ev{{Kind: "vote", By: "rv", At: day(2, 1), Vote: 10}}})
	// Contribution branch differs from the default ref; no review at all; LOC unavailable.
	w.PR(fx.PRSpec{Repo: "beta", Number: 3, Creator: "b1", Status: "completed", Created: day(2, 5), Closed: fx.T(day(2, 6)), Target: "refs/heads/develop",
		Strategy: "squash", LOCStatus: "UNAVAILABLE", MergeLabel: "b3-merge"})
	// Targets the default ref of beta, which is not its contribution branch.
	w.PR(fx.PRSpec{Repo: "beta", Number: 4, Creator: "b1", Status: "completed", Created: day(2, 18), Closed: fx.T(day(2, 20)), Target: "refs/heads/main",
		Strategy: "noFastForward", LOC: &[2]int64{40, 4}, Events: []fx.Ev{{Kind: "thread", By: "mgr", At: day(2, 19)}}})
	w.PR(fx.PRSpec{Repo: "alpha", Number: 5, Creator: "pmr", Status: "active", Created: day(3, 2), Target: "refs/heads/main"})
	w.PR(fx.PRSpec{Repo: "alpha", Number: 6, Creator: "ext", CreatorKind: fx.Outside, Status: "completed", Created: day(1, 19), Closed: fx.T(day(1, 20)),
		Target: "refs/heads/main", Strategy: "squash", LOC: &[2]int64{900, 0}, Events: []fx.Ev{{Kind: "thread", By: "a1", At: day(1, 19).Add(time.Hour)}}})
	// Standing approval without an observable vote event (missing vote history).
	w.PR(fx.PRSpec{Repo: "alpha", Number: 7, Creator: "a2", Status: "completed", Created: day(3, 8), Closed: fx.T(day(3, 10)), Target: "refs/heads/main",
		Strategy: "squash", LOC: &[2]int64{5, 5}, Reviewers: map[string]int{"lead1": 10}})
	// Review history could not be fetched.
	w.PR(fx.PRSpec{Repo: "alpha", Number: 8, Creator: "a2", Status: "completed", Created: day(3, 11), Closed: fx.T(day(3, 12)), Target: "refs/heads/main",
		Strategy: "squash", LOC: &[2]int64{1, 0}, NoDetail: true})

	// ---- JIRA
	w.Project("P1", "ONE", "Initiative One")
	w.Project("P2", "TWO", "Initiative Two")
	w.Statuses(map[string][2]string{"open": {"Open", "new"}, "prog": {"In Progress", "indeterminate"}, "qa": {"QA Review", "indeterminate"},
		"closed": {"Closed", "done"}, "dup": {"Duplicate", "done"}})
	w.Modules("customfield_mod", map[string]string{"M1": "MODULE-ONE", "M2": "MODULE-TWO", "M9": "UNMAPPED"})
	w.Bug(fx.BugSpec{ID: "1", Key: "ONE-1", Project: "P1", Created: day(1, 5), Initial: "open", Modules: []string{"M1"}, Labels: []string{"FoundByAutomation"},
		Steps: []fx.Step{{After: 2 * fx.Day, To: "prog"}, {After: 3 * fx.Day, To: "qa"}, {After: 4 * fx.Day, To: "open"}, {After: 2 * fx.Day, To: "closed"}}})
	w.Bug(fx.BugSpec{ID: "2", Key: "ONE-2", Project: "P1", Created: day(2, 1), Initial: "open", Modules: []string{"M1", "M2"}, Labels: []string{"foundByAutomation"},
		Steps: []fx.Step{{After: fx.Day, To: "closed"}, {After: 5 * fx.Day, To: "open"}}})
	w.Bug(fx.BugSpec{ID: "3", Key: "ONE-3", Project: "P1", Created: day(2, 10), Initial: "open", Modules: []string{"M2"}, Labels: []string{},
		Steps: []fx.Step{{After: 2 * fx.Day, To: "dup"}}})
	w.Bug(fx.BugSpec{ID: "4", Key: "ONE-4", Project: "P1", Created: day(3, 1), Initial: "open", Modules: []string{}, Labels: []string{}})
	w.Bug(fx.BugSpec{ID: "5", Key: "ONE-5", Project: "P1", Created: time.Date(2025, 12, 1, 9, 0, 0, 0, time.UTC), Initial: "open", NoModuleField: true, Labels: []string{}})
	w.Bug(fx.BugSpec{ID: "6", Key: "ONE-6", Project: "P1", Created: day(1, 20), Initial: "open", Modules: []string{"M1"}, Labels: []string{}, Resolution: "R-DUP",
		Steps: []fx.Step{{After: fx.Day, To: "closed"}}})
	w.Bug(fx.BugSpec{ID: "7", Key: "ONE-7", Project: "P1", Created: day(2, 15), Initial: "closed", Modules: []string{"M1"}, History: "TRUNCATED"}) // labels unknown
	w.Bug(fx.BugSpec{ID: "8", Key: "TWO-1", Project: "P2", Created: day(3, 5), Initial: "open", Modules: []string{"M1"}, Labels: []string{}})
	w.Bug(fx.BugSpec{ID: "9", Key: "ONE-9", Project: "P1", Created: day(2, 2), Initial: "open", Type: "Story", Modules: []string{"M1"}, Labels: []string{}})
	w.ApproveStatuses("P1", []string{"qa", "closed", "dup"}, []string{"closed", "dup"}, []string{"dup"}, []string{"R-DUP"})
	w.Team("T1", "Team One", "lead1", []string{"M1"}, []string{"M1"})
	w.Team("T2", "Team Two", "lead2", []string{"M2"}, []string{"M2"})

	// ---- QA inventory: 2 UI, 1 API, 3 pending, 1 infeasible, 1 unset in M1 (one of them also in M2)
	obs := day(3, 1)
	w.Test("t1", []string{"M1", "M2"}, "opt-u", "st-todo", obs)
	w.Test("t2", []string{"M1"}, "opt-u", "st-todo", obs)
	w.Test("t3", []string{"M1"}, "opt-a", "st-todo", obs)
	for _, id := range []string{"t4", "t5", "t6"} {
		w.Test(id, []string{"M1"}, "opt-p", "st-todo", obs)
	}
	w.Test("t7", []string{"M1"}, "opt-n", "st-todo", obs)
	w.Test("t8", []string{"M1"}, "", "st-todo", obs)
	w.Test("t9", []string{"M9"}, "opt-p", "st-todo", obs)                       // unmapped module
	w.Test("t10", []string{"M1"}, "opt-u", "st-dropped", obs)                   // inactive
	w.Test("t11", []string{"M1"}, "opt-u", "st-todo", cutoff.Add(48*time.Hour)) // first observed after the cutoff

	// ---- repository analyses
	w.Analysis("gamma", "g-1", day(1, 10), fx.F64(40), fx.I64(100), fx.F64(90))
	w.Analysis("delta", "d-1", day(1, 15), fx.F64(60), nil, fx.F64(100))
	w.Analysis("delta", "d-2", day(3, 1), fx.F64(80), fx.I64(300), fx.F64(95))
	w.Analysis("delta", "d-3", cutoff.Add(5*fx.Day), fx.F64(99), fx.I64(999), fx.F64(99)) // after the cutoff

	// ---- security feed: SAST and dependency categories only (no secret scanning feed)
	gamma := w.RepoID("gamma")
	w.Findings("sec-feed", []string{"sast", "dependency"}, day(3, 15),
		storage.Finding{FindingID: "F1", RepoID: &gamma, Category: "sast", Severity: "critical", Status: "open", DetectedAt: fx.T(day(1, 5))},
		storage.Finding{FindingID: "F2", RepoID: &gamma, Category: "sast", Severity: "high", Status: "fixed", DetectedAt: fx.T(day(1, 10)), FixedAt: fx.T(day(2, 9))},
		storage.Finding{FindingID: "F3", RepoID: &gamma, Category: "sast", Severity: "medium", Status: "open", DetectedAt: fx.T(day(1, 6))},
		storage.Finding{FindingID: "F4", RepoID: &gamma, Category: "dependency", Severity: "high", Status: "open", DetectedAt: fx.T(day(2, 1))},
		storage.Finding{FindingID: "F5", RepoID: &gamma, Category: "sast", Severity: "high", Status: "fixed", DetectedAt: fx.T(day(2, 2)), FixedAt: fx.T(cutoff.Add(5 * fx.Day))})

	// ---- CI scans for PR 1 of alpha: target has A and B, the PR merge build has B and C
	alpha := w.RepoID("alpha")
	target, source := fx.SHA("alpha/pr1-target"), fx.SHA("alpha/pr1-source")
	n2 := 2
	w.Scan(storage.CIScan{RepoID: alpha, BuildID: 100, DefinitionID: 1, Reason: "individualCI", ScannedSHA: target, ScanComplete: true, ScanStatus: "SUCCESS",
		ConfigSig: "cfg", FinishedAt: fx.T(day(1, 9)), ArtifactHash: "h-target", FindingCount: &n2,
		Findings: []storage.CIScanFinding{{Fingerprint: "A", Severity: 4}, {Fingerprint: "B", Severity: 3}}})
	w.Scan(storage.CIScan{RepoID: alpha, BuildID: 200, DefinitionID: 1, Reason: "pullRequest", PRNumber: 1, ScannedSHA: fx.SHA("alpha/pr1-proposed-merge"),
		ParentSHAs: []string{target, source}, ScanComplete: true, ScanStatus: "SUCCESS", BuildResult: "failed", // policy gate failed, scan completed
		ConfigSig: "cfg", FinishedAt: fx.T(day(1, 11).Add(6 * time.Hour)), ArtifactHash: "h-pr", FindingCount: &n2,
		Findings: []storage.CIScanFinding{{Fingerprint: "B", Severity: 5}, {Fingerprint: "C", Severity: 5}}})
	return s
}

func (s *scenario) recompute() *metrics.Dataset {
	s.t.Helper()
	r := &metrics.Recomputer{Store: s.st, Cfg: s.cfg}
	if _, err := r.Recompute(s.ctx, cutoff, "test"); err != nil {
		s.t.Fatal(err)
	}
	d, err := metrics.LoadPublished(s.ctx, s.st)
	if err != nil {
		s.t.Fatal(err)
	}
	return d
}

func (s *scenario) person(d *metrics.Dataset, key string) *metrics.PersonNode {
	s.t.Helper()
	var id int64
	if err := s.st.Pool.QueryRow(s.ctx, `SELECT id FROM person WHERE object_id = $1`, fx.ObjectID(key)).Scan(&id); err != nil {
		s.t.Fatalf("person %s: %v", key, err)
	}
	n := d.People[id]
	if n == nil {
		s.t.Fatalf("person %s not in the snapshot", key)
	}
	return n
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func num(t *testing.T, label string, n metrics.Num, want float64, wantN int64) {
	t.Helper()
	if n.V == nil {
		t.Fatalf("%s: N/A (%s), want %v", label, n.NA, want)
	}
	if !near(*n.V, want) || n.N != wantN {
		t.Fatalf("%s: got %v (n=%d), want %v (n=%d)", label, *n.V, n.N, want, wantN)
	}
}

func isNA(t *testing.T, label string, n metrics.Num, reasonPart string) {
	t.Helper()
	if n.V != nil {
		t.Fatalf("%s: got %v, want N/A", label, *n.V)
	}
	if !strings.Contains(n.NA, reasonPart) {
		t.Fatalf("%s: N/A reason %q does not mention %q", label, n.NA, reasonPart)
	}
}

func group(gs []metrics.GroupState, key string) metrics.GroupState {
	for _, g := range gs {
		if g.Key == key {
			return g
		}
	}
	return metrics.GroupState{}
}

func TestSubtreeRollupReconciles(t *testing.T) {
	s := build(t)
	d := s.recompute()
	full := d.FullFilter()
	mgr := s.person(d, "mgr")
	v, err := d.Scope(mgr.ID, false, full)
	if err != nil {
		t.Fatal(err)
	}
	a := v.Summary
	// Commit volume is independent of LOC exclusions: merge, bot, outside, ambiguous and namesake commits are not in the subtree.
	if a.Commits != 9 || a.CommitPeople != 4 || a.PersonMonths != 7 || a.MonthsWithCommits != 3 {
		t.Fatalf("commits=%d people=%d person-months=%d months=%d", a.Commits, a.CommitPeople, a.PersonMonths, a.MonthsWithCommits)
	}
	if a.LOCMeasured != 7 || a.LOCOversize != 1 || a.LOCUnavailable != 1 {
		t.Fatalf("line-stat coverage measured=%d oversize=%d unavailable=%d", a.LOCMeasured, a.LOCOversize, a.LOCUnavailable)
	}
	if a.Added != 30202 || a.Removed != 20079 {
		t.Fatalf("filtered LOC +%d −%d, want +30202 −20079 (lockfile and binary excluded, 50,001-line commit excluded, 50,000-line commit kept)", a.Added, a.Removed)
	}
	num(t, "net per person-month", a.Rates.NetPerPM, float64(30202-20079)/7, 7)
	num(t, "LOC coverage", a.Rates.LOCCoveragePct, 100*7.0/9, 9)
	// Completed / merged / cycle only count PRs approved by someone other than their creator: 3 of the 6.
	if a.Authored != 7 || a.Completed != 3 || a.Merged != 1 {
		t.Fatalf("authored=%d completed=%d merged=%d", a.Authored, a.Completed, a.Merged)
	}
	// Pooled median over the three completed PRs with an independent approval.
	num(t, "median cycle", a.Rates.CycleMedianSeconds, 2*86400, 3)
	if a.ReviewedPRs != 3 || a.RevisionSum != 4 || a.OneRevision != 2 || a.RevisionIncomplete != 2 {
		t.Fatalf("reviewed=%d revisions=%d one=%d incomplete=%d", a.ReviewedPRs, a.RevisionSum, a.OneRevision, a.RevisionIncomplete)
	}
	num(t, "revisions per reviewed PR", a.Rates.RevisionsPerPR, 4.0/3, 3)
	num(t, "one-revision share", a.Rates.OneRevisionPct, 200.0/3, 3)
	// Participation counts reviewer–PR pairs, not PRs.
	if a.Participations != 7 || a.Approvals != 4 || a.Comments != 4 || a.ReviewPeople != 5 {
		t.Fatalf("participations=%d approvals=%d comments=%d reviewers=%d", a.Participations, a.Approvals, a.Comments, a.ReviewPeople)
	}
	// Review-only people are in the "active" denominator; the PM who only raised a PR is not.
	if a.ActivePeople != 6 {
		t.Fatalf("active people %d, want 6", a.ActivePeople)
	}
	num(t, "completed per active", a.Rates.CompletedPerActive, 0.5, 6) // 3 counted completed PRs over 6 active people
	if a.ReposTouched != 2 {
		t.Fatalf("repos touched %d", a.ReposTouched)
	}
	// Qualifying PRs: equal PR weighting; PR 8 has unknown history, PR 3 unknown LOC.
	if a.QualPRs != 5 || a.QualLOCMeasured != 4 || a.QualAdded != 136 || a.QualRemoved != 35 || a.QualReviewKnown != 4 {
		t.Fatalf("qualifying %d measured %d +%d −%d known %d", a.QualPRs, a.QualLOCMeasured, a.QualAdded, a.QualRemoved, a.QualReviewKnown)
	}
	num(t, "average review iterations", a.Rates.AvgIterations, 0.5, 4)
	num(t, "average maximum review iterations", a.Rates.AvgMaxIterations, 0.5, 4)
	if v.Headcount != mgr.Descendants || mgr.Descendants != 10 {
		t.Fatalf("headcount %d (descendants %d), want 10", v.Headcount, mgr.Descendants)
	}

	// Manager's own work + direct-report subtrees = total, for every additive measure.
	var own, reports, total *metrics.Agg
	sum := metrics.Agg{}
	for _, row := range v.Team {
		switch row.Kind {
		case "own":
			own = row.Agg
		case "total":
			total = row.Agg
		default:
			reports = row.Agg
		}
		if row.Kind != "total" {
			sum.Commits += row.Commits
			sum.Added += row.Added
			sum.Removed += row.Removed
			sum.Completed += row.Completed
			sum.Participations += row.Participations
			sum.PersonMonths += row.PersonMonths
			sum.QualPRs += row.QualPRs
		}
	}
	if own == nil || reports == nil || total == nil || len(v.Team) != 4 {
		t.Fatalf("team rows: %d", len(v.Team))
	}
	if own.Commits != 1 || own.Participations != 1 {
		t.Fatalf("manager's own work: %+v", own)
	}
	if sum.Commits != total.Commits || sum.Added != total.Added || sum.Removed != total.Removed || sum.Completed != total.Completed ||
		sum.Participations != total.Participations || sum.PersonMonths != total.PersonMonths || sum.QualPRs != total.QualPRs || total.Commits != a.Commits {
		t.Fatalf("roll-up does not reconcile: parts %+v total %+v", sum, total)
	}

	// Month and repository drill-downs sum to the period totals.
	mc, mp := 0, 0
	for _, m := range v.Monthly {
		mc += m.Commits
		mp += m.CommitPeople
	}
	if mc != 9 || mp != 7 {
		t.Fatalf("monthly commits %d, monthly committing people %d (person-months), want 9 / 7", mc, mp)
	}
	if last := v.Monthly[len(v.Monthly)-1]; last.Month != "2026-03" || !last.Partial || v.Period.PartialMonth != "2026-03" {
		t.Fatalf("partial month not labelled: %+v / %+v", last, v.Period)
	}
	rc := 0
	share := 0.0
	for _, r := range v.Repos {
		rc += r.Commits
		share += *r.ChurnSharePct.V
	}
	// LOC concentration: alpha carries 50,251 of the 50,281 measured changed lines of this selection.
	if !near(share, 100) || !near(*v.Repos[0].ChurnSharePct.V, 100*50251.0/50281.0) {
		t.Fatalf("churn shares: %+v (sum %v)", v.Repos[0].ChurnSharePct, share)
	}
	if rc != 9 || len(v.Repos) != 2 || v.Repos[0].Name != "alpha" || v.Repos[0].Commits != 8 || v.Repos[0].People != 6 {
		t.Fatalf("repo drill: %+v", v.Repos)
	}
	jan, err := d.Month(mgr.ID, false, "2026-01", full)
	if err != nil {
		t.Fatal(err)
	}
	if jt := jan.Team[len(jan.Team)-1]; jt.Commits != 4 || jt.CommitPeople != 3 || jt.Participations != 5 {
		t.Fatalf("January drill: %+v", jt.Agg)
	}
	// A late vote on a PR opened in January counts in January (opening month), while the PR completes in February.
	feb, _ := d.Month(mgr.ID, false, "2026-02", full)
	// Of the three PRs completed in February, one was approved by someone other than its creator.
	if ft := feb.Team[len(feb.Team)-1]; ft.Completed != 1 || ft.Participations != 1 {
		t.Fatalf("February drill: completed=%d participations=%d", ft.Completed, ft.Participations)
	}

	// Organisation baseline = whole in-scope subtree (root excluded by default) under the same filter.
	if v.Org.Commits != 14 || v.OrgHeadcount != 13 {
		t.Fatalf("org baseline commits=%d headcount=%d", v.Org.Commits, v.OrgHeadcount)
	}
	for _, row := range v.Compare {
		if row.Key == "commits" && (row.Kind != "count" || row.DiffPct.V != nil) {
			t.Fatalf("absolute counts must stay counts: %+v", row)
		}
		if row.Key == "net_per_pm" {
			want := 100 * (*row.Selected.V - *row.Org.V) / *row.Org.V
			if row.DiffPct.V == nil || !near(*row.DiffPct.V, want) {
				t.Fatalf("relative difference: %+v", row)
			}
		}
	}
	// Zero/unavailable baseline ⇒ N/A, never infinity: nobody in the organisation committed to beta in January.
	f, err := d.NewFilter("2026-01", "2026-01", []int64{s.w.RepoID("beta")})
	if err != nil {
		t.Fatal(err)
	}
	z, _ := d.Scope(mgr.ID, false, f)
	for _, row := range z.Compare {
		if row.Key == "net_per_pm" && (row.DiffPct.V != nil || row.Org.V != nil) {
			t.Fatalf("empty baseline must be N/A: %+v", row)
		}
	}
}

func TestOutsideUnmatchedBotAndRootHandling(t *testing.T) {
	s := build(t)
	d := s.recompute()
	full := d.FullFilter()
	classes := map[string]string{}
	rows := d.Outside(full)
	for _, r := range rows {
		classes[r.Label] = r.Class
	}
	var ext, namesake, amb, root bool
	for _, r := range rows {
		switch {
		case strings.Contains(r.Label, "ext"):
			ext = ext || r.Class == metrics.ClassOutside
		case strings.Contains(r.Label, "alice@other.test"):
			namesake = r.Class == metrics.ClassUnmatched && r.Commits == 1
		case strings.Contains(r.Label, "shared@example.test"):
			amb = r.Class == metrics.ClassAmbiguous
		case strings.Contains(r.Method, "root"):
			root = r.Commits == 1
		}
	}
	if !ext || !namesake || !amb || !root {
		t.Fatalf("outside list ext=%v namesake=%v ambiguous=%v root=%v: %v", ext, namesake, amb, root, classes)
	}
	// The namesake's lines are not in Alice's totals: identities are never merged on display names.
	a1, _ := d.Scope(s.person(d, "a1").ID, true, full)
	if a1.Summary.Commits != 3 || a1.Summary.Added != 155 {
		t.Fatalf("a1: %+v", a1.Summary)
	}
	// The verified-outside contributor's git e-mail is linked through the resolved ADO identity and counted once.
	for _, r := range rows {
		// Its PR has no approval by anyone else, so it is authored but not counted as completed.
		if r.Class == metrics.ClassOutside && strings.HasPrefix(r.ActorKey, "e:") && (r.Commits != 1 || r.Authored != 1 || r.Completed != 0) {
			t.Fatalf("outside actor must pool git and ADO activity: %+v", r)
		}
	}
	// Root inclusion rule: excluded by default, included when configured; the config hash records the change.
	rootNode := s.person(d, "evp")
	if rootNode.InTotals || d.IncludeRoot {
		t.Fatal("root must be excluded from totals by default")
	}
	before, hashBefore := d.Aggregate(d.OrgScope(), full).Commits, d.ConfigHash
	s.cfg.Organisation.IncludeRoot = true
	d2 := s.recompute()
	if got := d2.Aggregate(d2.OrgScope(), d2.FullFilter()).Commits; got != before+1 {
		t.Fatalf("include_root: org commits %d, want %d", got, before+1)
	}
	if d2.ConfigHash == hashBefore || d2.Version != metrics.Version {
		t.Fatal("metric run must record version and the changed configuration")
	}
}

func TestPersonalMetricGroups(t *testing.T) {
	s := build(t)
	d := s.recompute()
	full := d.FullFilter()

	// Product manager with no ADO activity and complete coverage: every group disappears.
	pm, _ := d.Scope(s.person(d, "pm").ID, true, full)
	for _, g := range pm.Groups {
		if g.State != "hidden" {
			t.Fatalf("PM without activity: group %s is %s (%s)", g.Key, g.State, g.Reason)
		}
	}
	// QA engineer who only reviews: only the review group shows.
	rv, _ := d.Scope(s.person(d, "rv").ID, true, full)
	if group(rv.Groups, "reviews").State != "visible" || group(rv.Groups, "commits").State != "hidden" || group(rv.Groups, "prs").State != "hidden" {
		t.Fatalf("review-only QA engineer: %+v", rv.Groups)
	}
	if rv.Summary.Participations != 2 || rv.Summary.Approvals != 2 || rv.Summary.Commits != 0 {
		t.Fatalf("rv summary: %+v", rv.Summary)
	}
	// Product manager who raised a PR: the authored-PR group shows, with its internal zero (none completed).
	pmr, _ := d.Scope(s.person(d, "pmr").ID, true, full)
	if group(pmr.Groups, "prs").State != "visible" || pmr.Summary.Authored != 1 || pmr.Summary.Completed != 0 || group(pmr.Groups, "commits").State != "hidden" {
		t.Fatalf("PM who raised a PR: %+v %+v", pmr.Groups, pmr.Summary)
	}
	// Offsetting additions and deletions are activity: the group stays, net is a meaningful zero.
	b1 := s.person(d, "b1")
	mar, _ := d.NewFilter("2026-03", "2026-03", nil)
	bv, _ := d.Scope(b1.ID, true, mar)
	if group(bv.Groups, "commits").State != "visible" || bv.Summary.Added-bv.Summary.Removed != 0 || bv.Summary.Commits != 1 {
		t.Fatalf("offsetting commit: %+v %+v", bv.Groups, bv.Summary)
	}
	// Changing the date filter re-evaluates visibility: b1 has no commits in February, PRs yes.
	feb, _ := d.NewFilter("2026-02", "2026-02", nil)
	bf, _ := d.Scope(b1.ID, true, feb)
	if group(bf.Groups, "commits").State != "hidden" || group(bf.Groups, "prs").State != "visible" {
		t.Fatalf("b1 in February: %+v", bf.Groups)
	}
	// Unresolved identity: an ambiguous address may be either Sam ⇒ their empty groups are unknown, not hidden.
	for _, key := range []string{"s1", "s2"} {
		sv, _ := d.Scope(s.person(d, key).ID, true, full)
		for _, g := range sv.Groups {
			if g.State != "unknown" || g.Coverage != "partial" || !strings.Contains(g.Reason, "ambiguous") {
				t.Fatalf("%s group %s: %+v", key, g.Key, g)
			}
		}
	}
	// Incomplete source coverage: a failed commit stream in one repository makes an empty commit group unknown …
	s.w.Coverage("beta", "commits", "FAILED", "clone failed", 0)
	d = s.recompute()
	pm, _ = d.Scope(s.person(d, "pm").ID, true, d.FullFilter())
	if g := group(pm.Groups, "commits"); g.State != "unknown" || !strings.Contains(g.Reason, "beta") {
		t.Fatalf("partial coverage must not hide a group: %+v", g)
	}
	if group(pm.Groups, "prs").State != "hidden" {
		t.Fatal("groups are evaluated independently")
	}
	// … and restricting the repository filter to covered repositories verifies inactivity again.
	onlyAlpha, _ := d.NewFilter("", "", []int64{s.w.RepoID("alpha")})
	pm, _ = d.Scope(s.person(d, "pm").ID, true, onlyAlpha)
	if group(pm.Groups, "commits").State != "hidden" {
		t.Fatalf("repo filter must re-evaluate visibility: %+v", pm.Groups)
	}
	// Review history gaps make an empty review group unknown, but do not affect commits.
	s.w.Coverage("alpha", "pull-requests", "OK", "1 pull requests without retrievable review history", 1)
	d = s.recompute()
	pm, _ = d.Scope(s.person(d, "pm").ID, true, onlyAlpha)
	if group(pm.Groups, "reviews").State != "unknown" || group(pm.Groups, "prs").State != "hidden" {
		t.Fatalf("review gaps: %+v", pm.Groups)
	}

	// Suppression is presentation only: everyone stays in the roster and headcount; subtree totals are unchanged.
	tree := d.Tree(d.FullFilter())
	if len(tree) != 14 {
		t.Fatalf("roster has %d people, want all 14", len(tree))
	}
	lead2, _ := d.Scope(s.person(d, "lead2").ID, false, d.FullFilter())
	if lead2.Headcount != 6 || lead2.Summary.Commits != 2 || lead2.Summary.Participations != 2 {
		t.Fatalf("lead2 subtree: headcount=%d %+v", lead2.Headcount, lead2.Summary)
	}
	// A manager with no personal activity still has a subtree view.
	l2self, _ := d.Scope(s.person(d, "lead2").ID, true, d.FullFilter())
	if l2self.Summary.Commits != 0 || l2self.Mode != "self" {
		t.Fatalf("lead2 self: %+v", l2self.Summary)
	}
}

func TestReviewDefinitionsAndPRContributions(t *testing.T) {
	s := build(t)
	d := s.recompute()
	full := d.FullFilter()
	mgr := s.person(d, "mgr")
	v, err := d.PRContributions(mgr.ID, full, false)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]metrics.PRContribRow{}
	for _, r := range v.Rows {
		rows[r.Name] = r
	}
	a1 := rows["Alice Able"]
	if a1.QualPRs != 2 || a1.Added != 130 || a1.Removed != 30 || a1.Net != 100 || a1.LOCMeasured != 2 {
		t.Fatalf("a1 contributions: %+v", a1)
	}
	num(t, "a1 avg iterations", a1.AvgIterations, 1, 2)       // (2 + 0) / 2, equal PR weighting
	num(t, "a1 avg max iterations", a1.AvgMaxIteration, 1, 2) // (2 + 0) / 2
	b1 := rows["Bo One"]
	if b1.QualPRs != 1 || b1.LOCMeasured != 0 || b1.Added != 0 {
		t.Fatalf("b1: only the develop PR qualifies and its LOC is unknown (not zero): %+v", b1)
	}
	num(t, "b1 avg iterations (zero comments, history fetched)", b1.AvgIterations, 0, 1)
	a2 := rows["Arun Two"]
	if a2.QualPRs != 2 || a2.ReviewKnown != 1 {
		t.Fatalf("a2: %+v", a2)
	}
	if _, ok := rows["Priya Raiser"]; ok {
		t.Fatal("an active (not completed) PR is not a qualifying PR")
	}
	// The outside contributor is kept out of the default table and available in the authorised view.
	if _, ok := rows["ext"]; ok {
		t.Fatal("outside contributor in subtree table")
	}
	out, _ := d.PRContributions(mgr.ID, full, true)
	if len(out.Rows) != 1 || out.Rows[0].QualPRs != 1 || out.Rows[0].Class != metrics.ClassOutside {
		t.Fatalf("outside table: %+v", out.Rows)
	}

	// Drill-down to feedback evidence.
	det, err := d.PRDetails(a1.ActorKey, full)
	if err != nil || len(det) != 2 {
		t.Fatalf("details: %v %d", err, len(det))
	}
	var pr1, pr2 metrics.PRDetailRow
	for _, r := range det {
		if r.Number == 1 {
			pr1 = r
		} else {
			pr2 = r
		}
	}
	// PR 1: two comment rounds by one commenter (author reply, bot thread and votes excluded).
	if *pr1.Commenters != 1 || *pr1.Max != 2 || len(pr1.Rounds) != 1 || pr1.Rounds[0].Rounds != 2 || pr1.Rounds[0].ByContext != 2 || pr1.Rounds[0].Name != "Arun Two" {
		t.Fatalf("PR 1 rounds: %+v", pr1)
	}
	num(t, "PR 1 mean", pr1.Mean, 2, 1)
	// PR 2: vote-only ⇒ zero comment rounds (measured zero) but one reviewed revision.
	if *pr2.Commenters != 0 || *pr2.Max != 0 || pr2.Mean.V == nil || *pr2.Mean.V != 0 {
		t.Fatalf("PR 2 rounds: %+v", pr2)
	}
	var revs, merged int
	var evidence string
	betaEvidence := map[int64]string{}
	for _, p := range d.PRs {
		if p.RepoID == s.w.RepoID("alpha") && p.Number == 2 {
			revs = *p.ReviewedRevisions
			evidence = p.MergeEvidence
		}
		if p.RepoID == s.w.RepoID("beta") {
			betaEvidence[p.Number] = p.MergeEvidence
		}
		if p.Merged {
			merged++
		}
	}
	if revs != 1 {
		t.Fatalf("vote-only PR: reviewed revisions %d, want 1", revs)
	}
	if merged != 2 || !strings.Contains(evidence, "unverified") {
		t.Fatalf("completed and merged are distinct evidence: merged=%d evidence=%q", merged, evidence)
	}
	// "Merged" means integrated into the contribution branch: PR 3 (into develop, merge commit on develop) is merged;
	// PR 4 targets beta's default ref, which is not where beta integrates.
	if betaEvidence[3] != "merge_commit_on_integration_branch (time = completion)" || betaEvidence[4] != "target_is_not_integration_branch" {
		t.Fatalf("integration-branch merge evidence: PR 3 %q, PR 4 %q", betaEvidence[3], betaEvidence[4])
	}
	// History unavailable is unknown, never zero.
	a2det, _ := d.PRDetails(a2.ActorKey, full)
	for _, r := range a2det {
		if r.Number == 8 && (r.ReviewStatus != "UNAVAILABLE" || r.Mean.V != nil || r.Commenters != nil) {
			t.Fatalf("PR 8 must be unknown: %+v", r)
		}
		if r.Number == 7 && (r.ReviewStatus != "COMPLETE" || *r.Commenters != 0) {
			t.Fatalf("PR 7: %+v", r)
		}
	}
	// The Veracode comparison of PR 1: one new finding (C), although both scans report two findings; the
	// existing finding B changed severity and is not new; the failed policy gate did not hide the completed scan.
	if pr1.Scan == nil || pr1.Scan.Status != "COMPARED" || *pr1.Scan.NewTotal != 1 || pr1.Scan.NewBySeverity["very_high"] != 1 || pr1.Scan.Method != "fingerprint" {
		t.Fatalf("PR 1 scan: %+v", pr1.Scan)
	}
	if pr2.Scan == nil || pr2.Scan.Status != "NA" || pr2.Scan.Reason == "" {
		t.Fatalf("PR 2 scan must be N/A with a reason: %+v", pr2.Scan)
	}
	iv := d.Initiatives(full)
	if iv.ScanTotal.QualPRs != 5 || iv.ScanTotal.Compared != 1 || iv.ScanTotal.New["very_high"] != 1 {
		t.Fatalf("scan coverage: %+v", iv.ScanTotal)
	}
	// A PR comparison never opens or closes branch findings.
	var open int
	if err := s.st.Pool.QueryRow(s.ctx, `SELECT count(*) FROM security_finding WHERE status = 'open'`).Scan(&open); err != nil || open != 3 {
		t.Fatalf("lifecycle findings changed by a PR comparison: open=%d err=%v", open, err)
	}
}

func TestBugMeasuresByInitiativeTeamAndSite(t *testing.T) {
	s := build(t)
	d := s.recompute()
	full := d.FullFilter()
	if d.Months[0].Format("2006-01") != "2025-12" {
		t.Fatalf("month axis must start at the oldest fact (older open bug): %s", d.Months[0])
	}
	iv := d.Initiatives(full)
	site := iv.Site
	if site.Raw != 8 || site.Excluded != 2 || site.EligibleResolved != 2 || site.EligibleUnresolved != 4 || site.Incomplete != 2 {
		t.Fatalf("site: %+v", site)
	}
	if site.ExcludedBy["status:dup"] != 1 || site.ExcludedBy["resolution:R-DUP"] != 1 {
		t.Fatalf("exclusions: %+v", site.ExcludedBy)
	}
	// 7 days measured development-side time, 11 days elapsed; denominators shown.
	num(t, "resolved mean running", site.ResolvedMeanRunning, 7*86400, 1)
	if site.OngoingMeanRunning.N != 3 {
		t.Fatalf("ongoing mean denominator %d, want 3", site.OngoingMeanRunning.N)
	}
	// Median elapsed uses resolutions with a complete history only: bug 7 (truncated history) has no trustworthy
	// resolution instant, so the median is bug 1's 11 days with a denominator of one.
	num(t, "median elapsed", site.MedianElapsed, 11*86400, 1)
	if site.Raised != 6 || site.Resolved != 2 || site.OpenAtCutoff != 4 {
		t.Fatalf("flow: raised=%d resolved=%d open=%d", site.Raised, site.Resolved, site.OpenAtCutoff)
	}
	// Reopened and QA-detected use known-field denominators (truncated history / unknown labels are excluded).
	if site.Reopened != 1 || site.ReopenKnown != 5 || site.QADetected != 2 || site.QAKnown != 5 {
		t.Fatalf("reopen %d/%d qa %d/%d", site.Reopened, site.ReopenKnown, site.QADetected, site.QAKnown)
	}
	// A reopened ticket is one ticket: bug 2 is in the ongoing population.
	rows, total, err := d.BugList("project:P1", 0)
	if err != nil || total != 7 {
		t.Fatalf("bug list: %v total=%d", err, total)
	}
	for _, r := range rows {
		if r.Key == "ONE-2" && (r.State != "ONGOING" || *r.Reopens != 1) {
			t.Fatalf("reopened bug: %+v", r)
		}
		if r.Key == "ONE-1" && (*r.RunningSeconds != 7*86400 || *r.ElapsedSeconds != 11*86400) {
			t.Fatalf("7d/11d example: %+v", r)
		}
		if r.Key == "ONE-9" {
			t.Fatal("a non-bug must not be counted")
		}
	}
	// Monthly flow with a period filter: the older open bug is not "raised" in the period but is still open at the cutoff.
	q1, _ := d.NewFilter("2026-01", "2026-03", nil)
	p := d.Initiatives(q1).Site
	if p.Raised != 5 || p.OpenAtCutoff != 4 || len(p.Monthly) != 3 || p.Monthly[0].Raised != 1 || p.Monthly[0].Resolved != 1 {
		t.Fatalf("period flow: %+v", p)
	}
	// Projects: ticket prefix as initiative label; an unapproved mapping leaves durations incomplete and means N/A.
	byKey := map[string]metrics.InitiativeRow{}
	for _, r := range iv.Projects {
		byKey[r.Key] = r
	}
	if one := byKey["ONE"]; one.Summary.Raw != 7 || one.ConfigState != "APPROVED" {
		t.Fatalf("ONE: %+v", one)
	}
	two := byKey["TWO"]
	if two.Summary.Raw != 1 || two.Summary.Incomplete != 1 || two.ConfigState == "APPROVED" || two.Summary.IncompleteBy["status mapping not approved"] != 1 {
		t.Fatalf("TWO: %+v", two)
	}
	isNA(t, "no eligible observation", two.Summary.ResolvedMeanRunning, "no eligible resolved bug")
	isNA(t, "ongoing mean with incomplete data", two.Summary.OngoingMeanRunning, "no eligible unresolved bug")

	// Teams: a bug in two mapped modules is in both teams but counted once at their common ancestor.
	teams := map[string]metrics.TeamQualityRow{}
	for _, tr := range iv.Teams {
		teams[tr.Key] = tr
	}
	if teams["T1"].Bugs.Raw != 5 || teams["T2"].Bugs.Raw != 2 || teams["T1"].Lead != "Lee One" || teams["T1"].Modules[0] != "MODULE-ONE" {
		t.Fatalf("teams: T1=%+v T2=%+v", teams["T1"].Bugs, teams["T2"].Bugs)
	}
	mgr, _ := d.Scope(s.person(d, "mgr").ID, false, full)
	if !mgr.Quality.Available || mgr.Quality.Bugs.Raw != 6 || len(mgr.Quality.Teams) != 2 {
		t.Fatalf("ancestor roll-up must deduplicate: %+v", mgr.Quality.Bugs)
	}
	lead1, _ := d.Scope(s.person(d, "lead1").ID, false, full)
	if lead1.Quality.Bugs.Raw != 5 {
		t.Fatalf("lead1 team bugs: %+v", lead1.Quality.Bugs)
	}
	// Bugs are never assigned to the lead as a person, nor to any individual.
	self, _ := d.Scope(s.person(d, "lead1").ID, true, full)
	if self.Quality.Available || self.Quality.Reason == "" {
		t.Fatalf("personal view must not carry quality measures: %+v", self.Quality)
	}
	for _, row := range self.Compare {
		if row.Group == "Quality" || row.Group == "Security" {
			t.Fatalf("personal comparison must not list quality or security rows: %+v", row)
		}
	}
	// Organisation scope includes unmapped bugs (no module, no module field).
	root, _ := d.Scope(0, false, full)
	if root.Quality.Bugs.Raw != 8 {
		t.Fatalf("site total at the root: %+v", root.Quality.Bugs)
	}
	// A subtree without a mapped team reports N/A with the reason instead of zero.
	other, _ := d.Scope(s.person(d, "other").ID, false, full)
	if other.Quality.Available || !strings.Contains(other.Quality.Reason, "no team scope") {
		t.Fatalf("unmapped subtree: %+v", other.Quality)
	}

	// No individual JIRA metric exists: the derived bug facts carry no person, identity or assignee column.
	var cols int
	if err := s.st.Pool.QueryRow(s.ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'm_bug'
		AND (column_name LIKE '%person%' OR column_name LIKE '%identity%' OR column_name LIKE '%assignee%' OR column_name LIKE '%actor%')`).Scan(&cols); err != nil || cols != 0 {
		t.Fatalf("m_bug must not attribute bugs to individuals (columns=%d err=%v)", cols, err)
	}

	// A module change moves the bug between teams while it stays in the site total; a key change is the same bug.
	s.w.Bug(fx.BugSpec{ID: "1", Key: "ONE-1", Project: "P1", Created: day(1, 5), Initial: "open", Modules: []string{"M2"}, Labels: []string{"FoundByAutomation"},
		Updated: cutoff.Add(-time.Hour),
		Steps:   []fx.Step{{After: 2 * fx.Day, To: "prog"}, {After: 3 * fx.Day, To: "qa"}, {After: 4 * fx.Day, To: "open"}, {After: 2 * fx.Day, To: "closed"}}})
	s.w.Bug(fx.BugSpec{ID: "4", Key: "MOVED-4", Project: "P1", Created: day(3, 1), Initial: "open", Modules: []string{}, Labels: []string{}, Updated: cutoff.Add(-time.Hour)})
	d = s.recompute()
	iv = d.Initiatives(d.FullFilter())
	teams = map[string]metrics.TeamQualityRow{}
	for _, tr := range iv.Teams {
		teams[tr.Key] = tr
	}
	if teams["T1"].Bugs.Raw != 4 || teams["T2"].Bugs.Raw != 3 || iv.Site.Raw != 8 {
		t.Fatalf("after module/key change: T1=%d T2=%d site=%d", teams["T1"].Bugs.Raw, teams["T2"].Bugs.Raw, iv.Site.Raw)
	}
	var keys int
	if err := s.st.Pool.QueryRow(s.ctx, `SELECT count(*) FROM jira_issue_key WHERE issue_id = '4'`).Scan(&keys); err != nil || keys != 2 {
		t.Fatalf("historical keys retained: %d %v", keys, err)
	}
}

func TestQAAnalysesAndSecurity(t *testing.T) {
	s := build(t)
	d := s.recompute()
	full := d.FullFilter()
	iv := d.Initiatives(full)
	teams := map[string]metrics.TeamQualityRow{}
	for _, tr := range iv.Teams {
		teams[tr.Key] = tr
	}
	// 2 UI, 1 API, 3 pending, 1 infeasible, 1 unset ⇒ 8 active cases, 50 % automation coverage.
	q := teams["T1"].QA
	if q.Active != 8 || q.UI != 2 || q.API != 1 || q.Pending != 3 || q.NotFeasible != 1 || q.Unset != 1 || q.Automated != 3 || q.Automatable != 6 || q.Classified != 7 {
		t.Fatalf("T1 QA: %+v", q)
	}
	num(t, "automation coverage", q.CoveragePct, 50, 6)
	if teams["T2"].QA.Active != 1 {
		t.Fatalf("T2 QA: %+v", teams["T2"].QA)
	}
	// A case in two mapped modules counts once at the ancestor; inactive and not-yet-observed cases are not counted.
	mgr, _ := d.Scope(s.person(d, "mgr").ID, false, full)
	if mgr.Quality.QA.Active != 8 {
		t.Fatalf("ancestor QA must deduplicate: %+v", mgr.Quality.QA)
	}
	if iv.QAAll.Active != 9 || iv.QAAll.Pending != 4 {
		t.Fatalf("whole inventory: %+v", iv.QAAll)
	}

	// Weighted repository coverage: 1 commit at 40 % and 3 commits at 80 % ⇒ 70 %; the repository without an
	// analysis is outside the denominator and visible as "2 of 3 reporting".
	other, _ := d.Scope(s.person(d, "other").ID, false, full)
	an := other.Quality.Analyses
	num(t, "weighted coverage", an.Coverage, 70, 2)
	if an.ReposReporting != 2 || an.ReposTouched != 3 {
		t.Fatalf("reporting %d / touched %d", an.ReposReporting, an.ReposTouched)
	}
	num(t, "weighted pass rate", an.PassPct, (90*1+95*3)/4.0, 2)
	num(t, "unit tests", an.Tests, 400, 2)
	if an.LatestAnalysis == nil || !an.LatestAnalysis.Equal(day(3, 1)) {
		t.Fatalf("analysis date: %v (an analysis after the cutoff must not be used)", an.LatestAnalysis)
	}
	// As-of selection: with the period ending in February the January analysis of delta applies (60 %),
	// and its missing unit-test count is reported as unavailable for that repository.
	janFeb, _ := d.NewFilter("2026-01", "2026-02", nil)
	early, _ := d.Scope(s.person(d, "other").ID, false, janFeb)
	num(t, "as-of weighted coverage", early.Quality.Analyses.Coverage, (40*1+60*3)/4.0, 2)
	num(t, "as-of unit tests", early.Quality.Analyses.Tests, 100, 1)
	for _, r := range early.Repos {
		switch r.Name {
		case "delta":
			isNA(t, "delta tests as of February", r.Quality.Tests, "not reported")
		case "epsilon":
			isNA(t, "epsilon coverage", r.Quality.Coverage, "no analysis")
		}
	}

	// Security: missing feed (N/A with the source) versus measured values, as of the cutoff.
	sec := iv.Security
	num(t, "open critical+high", sec.OpenCriticalHigh, 2, 2) // F1 open, F5 fixed only after the cutoff
	num(t, "open dependency alerts", sec.OpenDependency, 1, 1)
	isNA(t, "secrets without a secret-scanning feed", sec.SecretsExposed, "no approved feed covers secret")
	num(t, "mean time to fix", sec.MeanTimeToFix, 30*86400, 1) // only F2 was fixed inside the period
	// A scope whose repositories have no findings reports a measured zero, not N/A.
	alphaOnly, _ := d.NewFilter("", "", []int64{s.w.RepoID("alpha")})
	zero := d.Initiatives(alphaOnly).Security
	num(t, "measured zero", zero.OpenCriticalHigh, 0, 0)
	isNA(t, "no fix in scope", zero.MeanTimeToFix, "no finding")
	// Earlier cutoff of the view: in January F2 was still open and nothing had been fixed.
	jan, _ := d.NewFilter("2026-01", "2026-01", nil)
	js := d.Initiatives(jan).Security
	num(t, "open critical+high at end of January", js.OpenCriticalHigh, 2, 2)
	isNA(t, "fix durations before any fix", js.MeanTimeToFix, "no finding")
}

func TestRecomputeIsDeterministicOfflineAndVersioned(t *testing.T) {
	s := build(t)
	d1 := s.recompute()
	d2 := s.recompute()
	if d1.RunID == d2.RunID {
		t.Fatal("each recompute is a new metric run")
	}
	if d1.Digest == "" || d1.Digest != d2.Digest {
		t.Fatalf("identical inputs must give identical metrics:\n%s\n%s", d1.Digest, d2.Digest)
	}
	var published, superseded int
	if err := s.st.Pool.QueryRow(s.ctx, `SELECT count(*) FILTER (WHERE status = 'PUBLISHED'), count(*) FILTER (WHERE status = 'SUPERSEDED') FROM metric_run`).
		Scan(&published, &superseded); err != nil || published != 1 || superseded != 1 {
		t.Fatalf("exactly one published run: published=%d superseded=%d err=%v", published, superseded, err)
	}
	if d2.Version != metrics.Version || d2.ConfigHash != s.cfg.MetricsHash() || !d2.Cutoff.Equal(cutoff) {
		t.Fatalf("provenance: %s %s %s", d2.Version, d2.ConfigHash, d2.Cutoff)
	}
	// An earlier explicit cutoff recomputes history from retained data: February work has not happened yet.
	r := &metrics.Recomputer{Store: s.st, Cfg: s.cfg}
	if _, err := r.Recompute(s.ctx, time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), "test"); err != nil {
		t.Fatal(err)
	}
	early, err := metrics.LoadPublished(s.ctx, s.st)
	if err != nil {
		t.Fatal(err)
	}
	a := early.Aggregate(early.OrgScope(), early.FullFilter())
	if a.Commits != 9 || a.Completed != 1 || early.PartialMonth() != "" || early.Months[len(early.Months)-1].Format("2006-01") != "2026-01" {
		t.Fatalf("as of 2026-02-01: commits=%d completed=%d months=%v", a.Commits, a.Completed, early.Months)
	}
	if early.Digest == d2.Digest {
		t.Fatal("a different cutoff must change the result")
	}
	// PR 2 was open at that cutoff (it closed on 3 February).
	for _, p := range early.PRs {
		if p.Number == 2 && p.RepoID == s.w.RepoID("alpha") && (p.Completed || p.Status != "active") {
			t.Fatalf("PR closed after the cutoff must be open as of the cutoff: %+v", p)
		}
	}
	// Bounded history of runs.
	for i := 0; i < 8; i++ {
		s.recompute()
	}
	var runs int
	if err := s.st.Pool.QueryRow(s.ctx, `SELECT count(*) FROM metric_run`).Scan(&runs); err != nil || runs > s.cfg.Metrics.KeepPublishedRuns+1 {
		t.Fatalf("old runs must be pruned: %d", runs)
	}
}

func TestBranchOverrideAndMembershipChange(t *testing.T) {
	s := build(t)
	d := s.recompute()
	full := d.FullFilter()
	b1 := s.person(d, "b1")
	before, _ := d.Scope(b1.ID, true, full)
	if before.Summary.QualPRs != 1 {
		t.Fatalf("b1 qualifying before override: %d", before.Summary.QualPRs)
	}
	// Manual, effective-dated override: from 15 February the contribution branch of beta is main.
	from := day(2, 15)
	if err := s.st.Tx(s.ctx, func(tx pgx.Tx) error {
		return storage.SetContributionBranch(s.ctx, tx, s.w.RepoID("beta"), "refs/heads/main", &from, "release train moved", "operator")
	}); err != nil {
		t.Fatal(err)
	}
	// Nothing changes until an explicit recompute.
	still, _ := metrics.LoadPublished(s.ctx, s.st)
	if v, _ := still.Scope(b1.ID, true, full); v.Summary.QualPRs != 1 {
		t.Fatal("override must not silently change published metrics")
	}
	d = s.recompute()
	after, _ := d.Scope(b1.ID, true, d.FullFilter())
	// PR 3 (develop, completed 6 Feb) still qualifies under the old rule; PR 4 (main, completed 20 Feb) now qualifies too.
	if after.Summary.QualPRs != 2 || after.Summary.QualAdded != 40 {
		t.Fatalf("after override: %+v", after.Summary)
	}
	var audits int
	if err := s.st.Pool.QueryRow(s.ctx, `SELECT count(*) FROM audit_log WHERE action = 'contribution_branch.set'`).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("override must be audited: %d %v", audits, err)
	}
	for _, br := range d.Branches() {
		if br.Name == "beta" && (len(br.Contribution) != 2 || br.Contribution[1].Origin != "manual" || br.DefaultRef != "refs/heads/main") {
			t.Fatalf("branch inspection: %+v", br)
		}
	}

	// Membership change: a1 moves to lead2 and pm leaves; a later snapshot is used by a later cutoff only.
	s.w.MovePerson("a1", "lead2")
	s.w.RemovePerson("pm")
	s.w.Snapshot(cutoff.Add(-time.Hour), true)
	d = s.recompute()
	l1, _ := d.Scope(s.person(d, "lead1").ID, false, d.FullFilter())
	l2, _ := d.Scope(s.person(d, "lead2").ID, false, d.FullFilter())
	// Historical contributions follow current membership (they may precede joining the subtree).
	if l1.Summary.Commits != 3 || l2.Summary.Commits != 5 || l2.Headcount != 6 {
		t.Fatalf("after move: lead1=%d lead2=%d headcount=%d", l1.Summary.Commits, l2.Summary.Commits, l2.Headcount)
	}
	if len(d.Tree(d.FullFilter())) != 13 {
		t.Fatalf("roster after a departure: %d", len(d.Tree(d.FullFilter())))
	}
	// The former member's records are retained in the source layer.
	var kept int
	if err := s.st.Pool.QueryRow(s.ctx, `SELECT count(*) FROM person WHERE object_id = $1`, fx.ObjectID("pm")).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("former employee record: %d %v", kept, err)
	}
}
