package metrics

import (
	"fmt"
	"math"
	"testing"
	"time"

	"ee-analytics/internal/config"
)

var t0 = time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC) // a Monday

func at(minutes int) time.Time { return t0.Add(time.Duration(minutes) * time.Minute) }

// seq builds one commenter's history from the specification notation:
// P = material push / initial revision, C = qualifying comment, A = approval.
func seq(actor, s string) ([]Revision, []Feedback) {
	var revs []Revision
	var fb []Feedback
	for i, ch := range s {
		switch ch {
		case 'P':
			id := len(revs) + 1
			revs = append(revs, Revision{ID: id, At: at(i * 10), SourceSHA: fmt.Sprintf("sha%d", id), ContentSig: fmt.Sprintf("sig%d", id), SigKnown: true})
		case 'C':
			fb = append(fb, Feedback{Actor: actor, At: at(i * 10), Kind: Comment, NewThread: true, ThreadID: int64(i)})
		case 'A':
			fb = append(fb, Feedback{Actor: actor, At: at(i * 10), Kind: Vote, Vote: 10})
		}
	}
	return revs, fb
}

func TestSection8Examples(t *testing.T) {
	cases := []struct {
		seq  string
		want int
	}{
		{"PA", 0}, {"PCA", 1}, {"PCPA", 1}, {"PCPCPA", 2}, {"PPPCCCPA", 1}, {"PPCCPPPCCPA", 2}, {"PCCCCA", 1},
	}
	for _, c := range cases {
		revs, fb := seq("r1", c.seq)
		got := ComputeReviewRounds(revs, fb)
		if c.want == 0 {
			if len(got.Commenters) != 0 || got.Mean() != 0 || got.Max != 0 {
				t.Errorf("%s: approver without comments must not be a commenter: %+v", c.seq, got)
			}
			continue
		}
		if len(got.Commenters) != 1 || got.Commenters[0].Rounds != c.want || got.Max != c.want {
			t.Errorf("%s: got %+v, want %d", c.seq, got, c.want)
		}
	}
}

func TestMeanAndMaxAcrossCommenters(t *testing.T) {
	// A has 3, B has 2, C has 1 ⇒ mean 2, max 3; an approver D who never comments is not in C.
	revs, _ := seq("x", "PPP")
	var fb []Feedback
	add := func(actor string, iters ...int) {
		for _, it := range iters {
			fb = append(fb, Feedback{Actor: actor, At: revs[it-1].At.Add(time.Minute), Kind: Comment, NewThread: true, Iteration: it})
		}
	}
	add("A", 1, 2, 3)
	add("B", 1, 3)
	add("C", 2)
	fb = append(fb, Feedback{Actor: "D", At: at(100), Kind: Vote, Vote: 10})
	got := ComputeReviewRounds(revs, fb)
	if len(got.Commenters) != 3 || got.Mean() != 2 || got.Max != 3 || got.Sum != 6 {
		t.Fatalf("got %+v mean %v", got, got.Mean())
	}
}

func TestSameRevisionCommentsRepliesAndOverlap(t *testing.T) {
	revs, _ := seq("x", "PP")
	fb := []Feedback{
		// two reviewers overlap on revision 1; several threads from the same person count once
		{Actor: "A", At: at(1), Kind: Comment, NewThread: true, Iteration: 1},
		{Actor: "A", At: at(2), Kind: Comment, NewThread: true, Iteration: 1},
		{Actor: "B", At: at(3), Kind: Comment, NewThread: true, Iteration: 1},
		// a reply is not a new thread: it must not create a round, even after a push
		{Actor: "B", At: at(15), Kind: Comment, NewThread: false, Iteration: 0},
	}
	got := ComputeReviewRounds(revs, fb)
	if got.Sum != 2 || got.Max != 1 || len(got.Commenters) != 2 {
		t.Fatalf("got %+v", got)
	}
}

func TestDelayedCommentKeepsHistoricalContextAndMissingContextUsesTime(t *testing.T) {
	revs, _ := seq("x", "PPP") // pushed at minute 0, 10, 20
	// Posted after revision 3 exists, but the thread context says revision 1 → stays on revision 1.
	withCtx := []Feedback{
		{Actor: "A", At: at(1), Kind: Comment, NewThread: true, Iteration: 1},
		{Actor: "A", At: at(25), Kind: Comment, NewThread: true, Iteration: 1},
	}
	if got := ComputeReviewRounds(revs, withCtx); got.Commenters[0].Rounds != 1 || got.Commenters[0].ByContext != 2 {
		t.Fatalf("delayed comment with context: %+v", got)
	}
	// Same events without context: the second is attributed by publication time to revision 3.
	noCtx := []Feedback{
		{Actor: "A", At: at(1), Kind: Comment, NewThread: true},
		{Actor: "A", At: at(25), Kind: Comment, NewThread: true},
	}
	got := ComputeReviewRounds(revs, noCtx)
	if got.Commenters[0].Rounds != 2 || got.Commenters[0].ByTime != 2 || got.Commenters[0].ByContext != 0 {
		t.Fatalf("missing context: %+v", got)
	}
	// A reviewer who first comments on a later epoch starts at one.
	late := []Feedback{{Actor: "B", At: at(22), Kind: Comment, NewThread: true}}
	if got := ComputeReviewRounds(revs, late); got.Commenters[0].Rounds != 1 {
		t.Fatalf("late first comment: %+v", got)
	}
	// A context that points to an unknown iteration falls back to time.
	bad := []Feedback{{Actor: "B", At: at(12), Kind: Comment, NewThread: true, Iteration: 99}}
	if got := ComputeReviewRounds(revs, bad); got.Commenters[0].ByTime != 1 {
		t.Fatalf("unknown iteration context: %+v", got)
	}
}

func TestNoOpUpdatesAmendsTargetOnlyAndGenuineRevert(t *testing.T) {
	rev := func(id int, sha, sig string) Revision {
		return Revision{ID: id, At: at(id * 10), SourceSHA: sha, ContentSig: sig, SigKnown: true}
	}
	comment := func(m int) Feedback { return Feedback{Actor: "A", At: at(m), Kind: Comment, NewThread: true} }

	// Message-only amend / equivalent rebase: new SHA, same content ⇒ same epoch.
	revs := []Revision{rev(1, "s1", "X"), rev(2, "s2", "X"), rev(3, "s3", "X")}
	if ep := MaterialEpochs(revs); ep.Count != 1 || ep.LowConfidence {
		t.Fatalf("no-op updates created epochs: %+v", ep)
	}
	if got := ComputeReviewRounds(revs, []Feedback{comment(11), comment(21), comment(31)}); got.Commenters[0].Rounds != 1 {
		t.Fatalf("comments across no-op pushes must be one round: %+v", got)
	}

	// Multiple real pushes without intervening feedback do not raise the count by themselves.
	revs = []Revision{rev(1, "s1", "X"), rev(2, "s2", "Y"), rev(3, "s3", "Z")}
	if got := ComputeReviewRounds(revs, []Feedback{comment(11), comment(35)}); got.Commenters[0].Rounds != 2 || got.Epochs != 3 {
		t.Fatalf("got %+v", got)
	}

	// Genuine revert: X → Y → X. The third revision equals the first but is a real intervening update.
	revs = []Revision{rev(1, "s1", "X"), rev(2, "s2", "Y"), rev(3, "s3", "X")}
	if ep := MaterialEpochs(revs); ep.Count != 3 {
		t.Fatalf("revert must be a new epoch (no global de-duplication): %+v", ep)
	}
	if got := ComputeReviewRounds(revs, []Feedback{comment(11), comment(21), comment(31)}); got.Commenters[0].Rounds != 3 {
		t.Fatalf("revert rounds: %+v", got)
	}

	// Target-only change: same source commit, signature unknown ⇒ not a new epoch.
	revs = []Revision{
		{ID: 1, At: at(10), SourceSHA: "s1", TargetSHA: "t1"},
		{ID: 2, At: at(20), SourceSHA: "s1", TargetSHA: "t2"},
	}
	if ep := MaterialEpochs(revs); ep.Count != 1 || ep.LowConfidence {
		t.Fatalf("target-only change created an epoch: %+v", ep)
	}

	// Unknown equivalence with a changed source commit: conservative fallback = material, flagged.
	revs = []Revision{{ID: 1, At: at(10), SourceSHA: "s1"}, {ID: 2, At: at(20), SourceSHA: "s2"}}
	ep := MaterialEpochs(revs)
	if ep.Count != 2 || !ep.LowConfidence {
		t.Fatalf("fallback: %+v", ep)
	}
	if got := ComputeReviewRounds(revs, []Feedback{comment(11), comment(21)}); !got.Commenters[0].Ambiguous {
		t.Fatal("fallback must be surfaced as ambiguous provenance")
	}
}

func TestReviewedRevisionsVersusCommentRounds(t *testing.T) {
	revs, _ := seq("x", "PPP") // minutes 0, 10, 20
	// A single vote on one known revision: one reviewed revision, zero comment-based rounds.
	vote := []Feedback{{Actor: "A", At: at(12), Kind: Vote, Vote: 10}}
	n, ok, _ := ReviewedRevisions(revs, vote)
	if n != 1 || !ok {
		t.Fatalf("vote-only: n=%d ok=%v", n, ok)
	}
	if rr := ComputeReviewRounds(revs, vote); len(rr.Commenters) != 0 {
		t.Fatalf("vote must not create comment rounds: %+v", rr)
	}
	// Multiple reviewers on one revision count once; an unreviewed push (revision 3) is not counted.
	fb := []Feedback{
		{Actor: "A", At: at(2), Kind: Comment, NewThread: true, Iteration: 1},
		{Actor: "B", At: at(3), Kind: Vote, Vote: -5},
		{Actor: "C", At: at(12), Kind: Comment, NewThread: false}, // reply, placed by time on revision 2
	}
	n, ok, byTime := ReviewedRevisions(revs, fb)
	if n != 2 || !ok || byTime != 2 {
		t.Fatalf("n=%d ok=%v byTime=%d", n, ok, byTime)
	}
	// No feedback at all: zero reviewed revisions, known.
	if n, ok, _ := ReviewedRevisions(revs, nil); n != 0 || !ok {
		t.Fatal("no feedback")
	}
	// Feedback but no revision data: unassignable.
	if _, ok, _ := ReviewedRevisions(nil, vote); ok {
		t.Fatal("feedback without revisions must be unassignable")
	}
	p := ComputeParticipation(append(fb, Feedback{Actor: "B", At: at(30), Kind: Vote, Vote: 10}, Feedback{Actor: "A", At: at(31), Kind: Comment}), 5)
	want := map[string]Participation{
		"A": {Actor: "A", Comments: 2}, "B": {Actor: "B", VoteEvents: 2, Approved: true}, "C": {Actor: "C", Comments: 1},
	}
	if len(p) != 3 {
		t.Fatalf("participation %+v", p)
	}
	for _, x := range p {
		if x != want[x.Actor] {
			t.Fatalf("participation %+v, want %+v", x, want[x.Actor])
		}
	}
}

// ---------------------------------------------------------------- bug timer

func day(n float64) time.Duration { return time.Duration(n * 24 * float64(time.Hour)) }

var bugCfg = StatusConfig{
	Version: 1, Approved: true,
	Pausing:            map[string]bool{"qa": true, "ready": true, "resolved": true, "closed": true, "dup": true},
	Terminal:           map[string]bool{"resolved": true, "closed": true, "dup": true},
	ExcludedStatus:     map[string]bool{"dup": true},
	ExcludedResolution: map[string]bool{"R-DUP": true, "R-WONTFIX": true},
	Known: map[string]bool{"open": true, "prog": true, "qa": true, "ready": true, "reopened": true, "resolved": true, "closed": true, "dup": true,
		"assigned": true},
}

func chain(created time.Time, steps ...any) []StatusChange {
	// steps: from, days, to, days, to ... (duration spent in the preceding status)
	var out []StatusChange
	cur := steps[0].(string)
	at := created
	for i := 1; i+1 < len(steps); i += 2 {
		at = at.Add(day(steps[i].(float64)))
		to := steps[i+1].(string)
		out = append(out, StatusChange{At: at, ChangelogID: fmt.Sprint(1000 + i), From: cur, To: to})
		cur = to
	}
	return out
}

func TestBugSevenOfElevenDays(t *testing.T) {
	created := t0
	// 2d Open + 3d In Progress + 4d QA Review + 2d Reopened + Closed
	ch := chain(created, "open", 2.0, "prog", 3.0, "qa", 4.0, "reopened", 2.0, "closed")
	cutoff := created.Add(day(40)) // long after closing: resolved durations must not keep growing
	r, err := ComputeBug(BugInput{Created: created, CurrentStatus: "closed", Changes: ch, HistoryComplete: true}, bugCfg, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != BugResolved || !r.Complete || !r.Eligible {
		t.Fatalf("%+v", r)
	}
	if r.Running != day(7) || r.Elapsed != day(11) {
		t.Fatalf("running %v elapsed %v, want 7d / 11d", r.Running, r.Elapsed)
	}
	if r.ReopenCount != 0 {
		t.Fatalf("QA Review → Reopened is not a terminal reopen: %d", r.ReopenCount)
	}
	// The span 2026-03-02 .. 2026-03-13 contains a weekend: calendar time is counted in full.
	if created.Weekday() != time.Monday {
		t.Fatal("fixture must start on a Monday")
	}
}

func TestBugTimerBehaviours(t *testing.T) {
	created := t0
	cutoff := created.Add(day(30))

	// Creation before assignment: pre-assignment time counts (status "open" is running).
	r, _ := ComputeBug(BugInput{Created: created, CurrentStatus: "prog", HistoryComplete: true,
		Changes: chain(created, "open", 5.0, "assigned", 1.0, "prog")}, bugCfg, cutoff)
	if r.State != BugOngoing || r.Running != day(30) || r.Elapsed != day(30) {
		t.Fatalf("ongoing: %+v", r)
	}

	// Initial status is taken from the first transition, not assumed to be Open.
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "prog", HistoryComplete: true,
		Changes: chain(created, "qa", 3.0, "prog")}, bugCfg, cutoff)
	if r.Running != day(27) {
		t.Fatalf("initial status reconstruction: running %v, want 27d (3d paused at start)", r.Running)
	}

	// No transitions at all: the current status has held since creation.
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "qa", HistoryComplete: true}, bugCfg, cutoff)
	if r.Running != 0 || r.State != BugOngoing || !r.Complete {
		t.Fatalf("no-history bug: %+v", r)
	}

	// Multiple reopens: one ticket, running intervals summed, moves between populations.
	ch := chain(created, "open", 2.0, "resolved", 3.0, "reopened", 1.0, "closed", 4.0, "reopened", 2.0, "resolved")
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "resolved", Changes: ch, HistoryComplete: true}, bugCfg, cutoff)
	if r.ReopenCount != 2 || r.Running != day(5) || r.Elapsed != day(12) || r.State != BugResolved {
		t.Fatalf("multiple reopens: %+v", r)
	}
	// Same ticket evaluated while it was reopened (cutoff inside the second reopen): ongoing.
	mid := created.Add(day(11))
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "resolved", Changes: ch, HistoryComplete: true}, bugCfg, mid)
	if r.State != BugOngoing || r.Running != day(4) || r.ReopenCount != 2 || r.ResolvedAt != nil {
		t.Fatalf("as-of inside a reopen: %+v", r)
	}

	// Ongoing bug in a pausing status: timer stops at the pause, not at the cutoff.
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "qa", HistoryComplete: true,
		Changes: chain(created, "open", 6.0, "qa")}, bugCfg, cutoff)
	if r.Running != day(6) || r.Elapsed != day(30) || r.State != BugOngoing {
		t.Fatalf("paused ongoing: %+v", r)
	}

	// Excluded resolution and excluded local status; a stale resolution on a reopened bug is ignored.
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "closed", HistoryComplete: true, ResolutionID: "R-DUP",
		Changes: chain(created, "open", 1.0, "closed")}, bugCfg, cutoff)
	if r.Eligible || r.Exclusion != "resolution:R-DUP" {
		t.Fatalf("excluded resolution: %+v", r)
	}
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "dup", HistoryComplete: true,
		Changes: chain(created, "open", 1.0, "dup")}, bugCfg, cutoff)
	if r.Eligible || r.Exclusion != "status:dup" {
		t.Fatalf("excluded status: %+v", r)
	}
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "reopened", HistoryComplete: true, ResolutionID: "R-DUP",
		Changes: chain(created, "open", 1.0, "closed", 1.0, "reopened")}, bugCfg, cutoff)
	if !r.Eligible || r.State != BugOngoing || r.ReopenCount != 1 {
		t.Fatalf("stale resolution on reopened bug: %+v", r)
	}

	// Unknown status ⇒ incomplete (counted, not averaged).
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "mystery", HistoryComplete: true,
		Changes: chain(created, "open", 1.0, "mystery")}, bugCfg, cutoff)
	if r.Complete || r.IncompleteReason != "unclassified status mystery" {
		t.Fatalf("unknown status: %+v", r)
	}
	// Unapproved mapping ⇒ incomplete.
	un := bugCfg
	un.Approved = false
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "open", HistoryComplete: true}, un, cutoff)
	if r.Complete || r.IncompleteReason != "status mapping not approved" {
		t.Fatalf("unapproved: %+v", r)
	}
	// Malformed history: gap between transitions, final status mismatch, transition before creation, truncated.
	gap := []StatusChange{
		{At: created.Add(day(1)), ChangelogID: "1", From: "open", To: "prog"},
		{At: created.Add(day(2)), ChangelogID: "2", From: "qa", To: "closed"},
	}
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "closed", Changes: gap, HistoryComplete: true}, bugCfg, cutoff)
	if r.Complete {
		t.Fatalf("history gap must be incomplete: %+v", r)
	}
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "qa", HistoryComplete: true,
		Changes: chain(created, "open", 1.0, "prog")}, bugCfg, cutoff)
	if r.Complete {
		t.Fatal("final status mismatch must be incomplete")
	}
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "prog", HistoryComplete: true,
		Changes: []StatusChange{{At: created.Add(-time.Hour), ChangelogID: "1", From: "open", To: "prog"}}}, bugCfg, cutoff)
	if r.Complete {
		t.Fatal("transition before creation must be incomplete")
	}
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "open", HistoryComplete: false}, bugCfg, cutoff)
	if r.Complete {
		t.Fatal("truncated history must be incomplete")
	}

	// Equal timestamps are ordered deterministically by changelog id (numeric), then item sequence.
	same := created.Add(day(2))
	eq := []StatusChange{
		{At: same, ChangelogID: "10", From: "prog", To: "closed"},
		{At: same, ChangelogID: "9", From: "open", To: "prog"},
	}
	r, _ = ComputeBug(BugInput{Created: created, CurrentStatus: "closed", Changes: eq, HistoryComplete: true}, bugCfg, cutoff)
	if !r.Complete || r.Running != day(2) || r.State != BugResolved {
		t.Fatalf("equal timestamps: %+v", r)
	}

	// Created after the cutoff: not part of the run.
	if _, err := ComputeBug(BugInput{Created: cutoff.Add(time.Second), CurrentStatus: "open", HistoryComplete: true}, bugCfg, cutoff); err != ErrAfterCutoff {
		t.Fatalf("want ErrAfterCutoff, got %v", err)
	}
}

// A resolution that did not exist when the mapping was approved may belong to the excluded set: the bug is
// counted but its duration is incomplete until the operator re-approves.
func TestUnknownResolutionIsFlagged(t *testing.T) {
	created := t0
	cfg := bugCfg
	cfg.KnownResolutions = map[string]bool{"R-DONE": true, "R-DUP": true, "R-WONTFIX": true}
	in := BugInput{Created: created, CurrentStatus: "closed", HistoryComplete: true, ResolutionID: "R-NEW", Changes: chain(created, "open", 1.0, "closed")}
	r, _ := ComputeBug(in, cfg, created.Add(day(10)))
	if r.Complete || r.IncompleteReason != "unclassified resolution R-NEW" || !r.Eligible || r.State != BugResolved {
		t.Fatalf("unknown resolution: %+v", r)
	}
	in.ResolutionID = "R-DONE"
	if r, _ := ComputeBug(in, cfg, created.Add(day(10))); !r.Complete {
		t.Fatalf("known resolution: %+v", r)
	}
	// A stale unknown resolution on a bug that is not terminal is irrelevant.
	open := BugInput{Created: created, CurrentStatus: "open", HistoryComplete: true, ResolutionID: "R-NEW"}
	if r, _ := ComputeBug(open, cfg, created.Add(day(10))); !r.Complete {
		t.Fatalf("stale resolution on an open bug: %+v", r)
	}
}

func TestContradictoryStatusConfigIsRejected(t *testing.T) {
	bad := StatusConfig{Terminal: map[string]bool{"closed": true}, Pausing: map[string]bool{"qa": true}}
	if err := bad.Validate(); err == nil {
		t.Fatal("terminal status that is not pausing must be rejected")
	}
	bad2 := StatusConfig{Terminal: map[string]bool{"closed": true}, Pausing: map[string]bool{"closed": true}, ExcludedStatus: map[string]bool{"dup": true}}
	if err := bad2.Validate(); err == nil {
		t.Fatal("excluded status that is not terminal must be rejected")
	}
	if err := bugCfg.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValueAsOf(t *testing.T) {
	ch := []FieldChange{
		{At: at(10), ChangelogID: "1", From: "", To: "R-DUP"},
		{At: at(20), ChangelogID: "2", From: "R-DUP", To: ""},
	}
	for _, c := range []struct {
		m    int
		want string
	}{{5, ""}, {10, "R-DUP"}, {15, "R-DUP"}, {25, ""}} {
		if got := ValueAsOf("", ch, at(c.m)); got != c.want {
			t.Errorf("as of %d: %q want %q", c.m, got, c.want)
		}
	}
	if ValueAsOf("X", nil, at(1)) != "X" {
		t.Fatal("no changes keeps current value")
	}
}

// ---------------------------------------------------------------- branch inference

func TestBranchInference(t *testing.T) {
	// Stacked PRs target feature branches, promotion PRs target release/main; development dominates.
	counts := map[string]int{
		"refs/heads/development": 120, "refs/heads/main": 14, "refs/heads/release/1.2": 9,
		"refs/heads/feature/stack-a": 3, "refs/heads/feature/stack-b": 2,
	}
	inf := InferContributionBranch(counts, 5, "refs/heads/main")
	if inf.Status != InferOK || inf.Ref != "refs/heads/development" || inf.Sample != 148 || inf.Distribution[0].Count != 120 {
		t.Fatalf("%+v", inf)
	}
	// The default ref is supporting evidence only: it does not override the majority.
	if inf.Ref == "refs/heads/main" {
		t.Fatal("default ref must not define the contribution branch")
	}
	// Tie: default ref wins if tied, otherwise the lexicographically smallest full ref; flagged.
	tie := InferContributionBranch(map[string]int{"refs/heads/b": 10, "refs/heads/a": 10, "refs/heads/c": 1}, 5, "refs/heads/b")
	if tie.Status != InferTie || tie.Ref != "refs/heads/b" {
		t.Fatalf("tie with default: %+v", tie)
	}
	tie = InferContributionBranch(map[string]int{"refs/heads/b": 10, "refs/heads/a": 10}, 5, "refs/heads/zzz")
	if tie.Status != InferTie || tie.Ref != "refs/heads/a" {
		t.Fatalf("tie without default: %+v", tie)
	}
	for i := 0; i < 20; i++ { // deterministic regardless of map iteration order
		again := InferContributionBranch(map[string]int{"refs/heads/b": 10, "refs/heads/a": 10}, 5, "")
		if again.Ref != "refs/heads/a" || again.Distribution[0].Ref != "refs/heads/a" {
			t.Fatal("non-deterministic tie handling")
		}
	}
	small := InferContributionBranch(map[string]int{"refs/heads/main": 2, "refs/heads/dev": 1}, 5, "")
	if small.Status != InferSmallSample || small.Ref != "refs/heads/main" {
		t.Fatalf("small sample: %+v", small)
	}
	empty := InferContributionBranch(map[string]int{}, 5, "refs/heads/main")
	if empty.Status != InferEmpty || empty.Ref != "" {
		t.Fatalf("empty repo: %+v", empty)
	}
}

func TestContributionRefAtEffectiveDates(t *testing.T) {
	switchAt := at(1000)
	cfgs := []BranchConfig{
		{Ref: "refs/heads/development", EffectiveTo: &switchAt},
		{Ref: "refs/heads/main", EffectiveFrom: switchAt},
	}
	if r, ok := ContributionRefAt(cfgs, at(999)); !ok || r != "refs/heads/development" {
		t.Fatalf("before switch: %s %v", r, ok)
	}
	if r, ok := ContributionRefAt(cfgs, switchAt); !ok || r != "refs/heads/main" {
		t.Fatalf("at switch: %s %v", r, ok)
	}
	if _, ok := ContributionRefAt(nil, at(1)); ok {
		t.Fatal("no config must report not configured")
	}
	// Manual override layered on an inferred open-ended setting: the most recent start wins.
	over := []BranchConfig{{Ref: "refs/heads/development"}, {Ref: "refs/heads/release", EffectiveFrom: at(500)}}
	if r, _ := ContributionRefAt(over, at(600)); r != "refs/heads/release" {
		t.Fatalf("override: %s", r)
	}
	if r, _ := ContributionRefAt(over, at(100)); r != "refs/heads/development" {
		t.Fatalf("before override: %s", r)
	}
}

// ---------------------------------------------------------------- LOC policy

func TestCommitLOCPolicy(t *testing.T) {
	p, err := NewLOCPolicy(config.Default().Metrics.CommitLOC)
	if err != nil {
		t.Fatal(err)
	}
	classes := map[string]string{
		"src/app/main.go":             "",
		"README.md":                   "",
		"package-lock.json":           ExclLockfile,
		"web/yarn.lock":               ExclLockfile,
		"go.sum":                      ExclLockfile,
		"static/app.min.js":           ExclMinified,
		"public/vendor.bundle.js":     ExclMinified,
		"vendor/github.com/x/y/z.go":  ExclVendored,
		"ui/node_modules/a/index.js":  ExclVendored,
		"api/v1/service.pb.go":        ExclGenerated,
		"dist/index.js":               ExclGenerated,
		"src/__generated__/schema.ts": ExclGenerated,
		"src/distribution/plan.go":    "", // "dist" only as a whole path segment
		"docs/build-notes.md":         "",
	}
	for path, want := range classes {
		if got := p.Classify(path); got != want {
			t.Errorf("Classify(%q) = %q, want %q", path, got, want)
		}
	}
	got := p.Filter([]FileLines{
		{Path: "src/a.go", Added: 10, Removed: 30}, // negative net survives
		{Path: "package-lock.json", Added: 4000, Removed: 3900},
		{Path: "logo.png", Binary: true},
		{Path: "vendor/x.go", Added: 500},
	})
	if got.Oversize || got.Added != 10 || got.Removed != 30 || got.RawAdded != 4510 || got.RawRemoved != 3930 {
		t.Fatalf("filter: %+v", got)
	}
	if got.Exclusions[ExclLockfile] != (ExclusionTotal{Files: 1, Added: 4000, Removed: 3900}) ||
		got.Exclusions[ExclBinary].Files != 1 || got.Exclusions[ExclVendored].Added != 500 {
		t.Fatalf("exclusion reasons: %+v", got.Exclusions)
	}
	// Threshold: added + removed text lines BEFORE path exclusions; exactly 50,000 stays, 50,001 goes.
	atLimit := p.Filter([]FileLines{{Path: "a.go", Added: 30000, Removed: 20000}})
	if atLimit.Oversize || atLimit.Added != 30000 {
		t.Fatalf("at threshold must be kept: %+v", atLimit)
	}
	above := p.Filter([]FileLines{{Path: "a.go", Added: 30001, Removed: 20000}})
	if !above.Oversize || above.Added != 0 || above.Removed != 0 {
		t.Fatalf("above threshold must be excluded entirely: %+v", above)
	}
	// Excluded paths still count towards the threshold; binaries do not.
	mixed := p.Filter([]FileLines{{Path: "a.go", Added: 10}, {Path: "yarn.lock", Added: 49995}, {Path: "x.bin", Binary: true}})
	if !mixed.Oversize {
		t.Fatalf("threshold must be evaluated before path exclusions: %+v", mixed)
	}
}

func TestPlanPRDiff(t *testing.T) {
	for _, c := range []struct {
		strategy, method, check string
		ok                      bool
	}{
		{"noFastForward", "merge-commit:first-parent", "first-parent", true},
		{"squash", "squash:parent", "first-parent", true},
		{"rebase", "rebase:ancestor", "ancestor", true},
		{"rebaseMerge", "merge-commit:first-parent", "first-parent", true},
		{"octopus", "", "", false},
	} {
		plan, reason, ok := PlanPRDiff(c.strategy, "T", "M")
		if ok != c.ok || plan.Method != c.method || plan.Check != c.check || (ok && (plan.Base != "T" || plan.Head != "M")) {
			t.Errorf("%s: %+v %q %v", c.strategy, plan, reason, ok)
		}
	}
	if _, _, ok := PlanPRDiff("squash", "", "M"); ok {
		t.Fatal("missing target commit must be unavailable")
	}
	if _, _, ok := PlanPRDiff("squash", "X", "X"); ok {
		t.Fatal("identical commits must be unavailable")
	}
}

// ---------------------------------------------------------------- Veracode comparison

func fnd(fp string, sev int) ScanFinding { return ScanFinding{Fingerprint: fp, Severity: sev} }

func TestComparePRScan(t *testing.T) {
	closed := at(1000)
	pr := PRForScan{Number: 7, ClosedAt: closed, FinalSourceSHA: "S2", TargetSHA: "T"}
	target := &Scan{ID: 1, BuildID: 100, ScannedSHA: "T", Complete: true, EvidenceOK: true, ConfigSig: "sig", FinishedAt: at(100),
		Findings: []ScanFinding{fnd("A", 4), fnd("B", 3)}}
	prScan := &Scan{ID: 2, BuildID: 200, PRNumber: 7, ScannedSHA: "M2", ParentSHAs: []string{"T", "S2"}, Complete: true, EvidenceOK: true,
		ConfigSig: "sig", FinishedAt: at(900), Findings: []ScanFinding{fnd("B", 3), fnd("C", 5)}}

	// Target has A and B, PR has B and C: one new finding (C) although both totals are two.
	got := ComparePRScan(pr, []*Scan{target, prScan})
	if !got.Compared || got.Method != "fingerprint" || got.NewTotal != 1 || got.NewBySeverity[5] != 1 || len(got.NewBySeverity) != 1 {
		t.Fatalf("A,B vs B,C: %+v", got)
	}
	if got.BaselineSHA != "T" || got.PRScan.ID != 2 || got.Baseline.ID != 1 {
		t.Fatalf("evidence: %+v", got)
	}

	// Changing B's severity on the PR scan must not add a finding (identity matched before grouping).
	sev := *prScan
	sev.Findings = []ScanFinding{fnd("B", 5), fnd("C", 5)}
	if got := ComparePRScan(pr, []*Scan{target, &sev}); got.NewTotal != 1 || got.NewBySeverity[5] != 1 {
		t.Fatalf("severity change: %+v", got)
	}

	// Re-running the same scan: still one comparison, same result (latest run is used).
	rerun := *prScan
	rerun.ID, rerun.BuildID, rerun.FinishedAt = 3, 201, at(950)
	got = ComparePRScan(pr, []*Scan{target, prScan, &rerun})
	if got.NewTotal != 1 || got.PRScan.ID != 3 {
		t.Fatalf("rerun: %+v", got)
	}

	// A completed scan whose policy gate failed the build is still a completed scan (Complete=true is
	// taken from the scan result, not the build result) — covered by passing Complete=true here; an
	// incomplete scan is ignored.
	incomplete := *prScan
	incomplete.Complete = false
	if got := ComparePRScan(pr, []*Scan{target, &incomplete}); got.Compared || got.Reason != NAReasonNoScan {
		t.Fatalf("incomplete scan: %+v", got)
	}

	// Identical pair: a valid comparison with zero new findings is a measured zero, not N/A.
	same := *prScan
	same.Findings = []ScanFinding{fnd("A", 4), fnd("B", 3)}
	if got := ComparePRScan(pr, []*Scan{target, &same}); !got.Compared || got.NewTotal != 0 {
		t.Fatalf("identical pair: %+v", got)
	}

	// Stale PR revision: the only scan is of an earlier source revision.
	stale := *prScan
	stale.ParentSHAs = []string{"T", "S1"}
	if got := ComparePRScan(pr, []*Scan{target, &stale}); got.Compared || got.Reason != NAReasonStaleRevision {
		t.Fatalf("stale revision: %+v", got)
	}

	// Unrelated baseline: a scan of a later branch tip cannot stand in for the exact target commit.
	later := *target
	later.ScannedSHA = "T-later"
	if got := ComparePRScan(pr, []*Scan{&later, prScan}); got.Compared || got.Reason != NAReasonNoBaseline {
		t.Fatalf("unrelated baseline: %+v", got)
	}

	// Missing artifact on the PR scan (only totals known) ⇒ N/A with reason.
	noArt := *prScan
	noArt.EvidenceOK, noArt.Findings = false, nil
	if got := ComparePRScan(pr, []*Scan{target, &noArt}); got.Compared || got.Reason != NAReasonNoArtifact {
		t.Fatalf("missing artifact: %+v", got)
	}

	// Scan finished after the PR completed: not available at completion.
	lateScan := *prScan
	lateScan.FinishedAt = closed.Add(time.Minute)
	if got := ComparePRScan(pr, []*Scan{target, &lateScan}); got.Compared || got.Reason != NAReasonNoScan {
		t.Fatalf("scan after completion: %+v", got)
	}

	// Different modules/rules ⇒ not comparable.
	other := *target
	other.ConfigSig = "other"
	if got := ComparePRScan(pr, []*Scan{&other, prScan}); got.Compared || got.Reason != NAReasonIncomparable {
		t.Fatalf("incomparable: %+v", got)
	}

	// Duplicate fingerprints without distinguishing ordinals ⇒ ambiguous ⇒ N/A.
	amb := *prScan
	amb.Findings = []ScanFinding{fnd("B", 3), fnd("B", 3)}
	if got := ComparePRScan(pr, []*Scan{target, &amb}); got.Compared || got.Reason != NAReasonAmbiguous {
		t.Fatalf("ambiguous: %+v", got)
	}

	// Source-head build: usable only when the target commit is an ancestor of the head.
	head := &Scan{ID: 9, BuildID: 300, PRNumber: 7, ScannedSHA: "S2", Complete: true, EvidenceOK: true, ConfigSig: "sig",
		FinishedAt: at(800), Findings: []ScanFinding{fnd("B", 3), fnd("C", 5)}}
	if got := ComparePRScan(pr, []*Scan{target, head}); got.Compared || got.Reason != NAReasonNotAncestor {
		t.Fatalf("source-head without ancestry: %+v", got)
	}
	anc := pr
	anc.TargetIsAncestr = true
	if got := ComparePRScan(anc, []*Scan{target, head}); !got.Compared || got.NewTotal != 1 {
		t.Fatalf("source-head with ancestry: %+v", got)
	}
	// A proposed-merge build is preferred over a source-head build of the same revision.
	if got := ComparePRScan(anc, []*Scan{target, head, prScan}); got.PRScan.ID != 2 {
		t.Fatalf("merge build must be preferred: %+v", got.PRScan)
	}

	// Native baseline traceable to the exact target commit is preferred and needs no second scan.
	yes, no := true, false
	native := &Scan{ID: 10, BuildID: 400, PRNumber: 7, ScannedSHA: "M2", ParentSHAs: []string{"T", "S2"}, Complete: true, EvidenceOK: true,
		ConfigSig: "sig", FinishedAt: at(990), BaselineSHA: "T",
		Findings: []ScanFinding{{Fingerprint: "B", Severity: 3, NativeNew: &no}, {Fingerprint: "C", Severity: 5, NativeNew: &yes}}}
	got = ComparePRScan(pr, []*Scan{native})
	if !got.Compared || got.Method != "native_baseline" || got.NewTotal != 1 || got.NewBySeverity[5] != 1 {
		t.Fatalf("native baseline: %+v", got)
	}
	// A native baseline traced to a different commit is not trusted.
	wrong := *native
	wrong.BaselineSHA = "T-old"
	if got := ComparePRScan(pr, []*Scan{&wrong}); got.Compared || got.Reason != NAReasonNoBaseline {
		t.Fatalf("untraceable native baseline: %+v", got)
	}
}

// ---------------------------------------------------------------- QA, weighting, statistics

func TestQAAutomationClassesAndCoverage(t *testing.T) {
	mapping := map[string][]string{"U": {"10937"}, "A": {"10940"}, "P": {"10938"}, "N": {"10939"}}
	var s QASummary
	// 2 UI, 1 API, 3 pending, 1 infeasible, 1 unset
	for _, opt := range []string{"10937", "10937", "10940", "10938", "10938", "10938", "10939", ""} {
		s.Add(ClassifyAutomation(opt, mapping))
	}
	if s.Active != 8 || s.UI != 2 || s.API != 1 || s.Pending != 3 || s.NotFeasible != 1 || s.Unset != 1 {
		t.Fatalf("%+v", s)
	}
	if s.Automated() != 3 || s.Automatable() != 6 {
		t.Fatalf("automated %d automatable %d", s.Automated(), s.Automatable())
	}
	if pct, ok := s.CoveragePct(); !ok || pct != 50 {
		t.Fatalf("coverage %v %v, want 50%%", pct, ok)
	}
	if s.Classified() != 7 {
		t.Fatalf("classified %d, want 7 of 8", s.Classified())
	}
	if ClassifyAutomation("99999", mapping) != ClassUnmapped {
		t.Fatal("unknown option must be UNMAPPED")
	}
	var empty QASummary
	if _, ok := empty.CoveragePct(); ok {
		t.Fatal("no automatable cases ⇒ N/A")
	}
}

func TestWeightedCoverage(t *testing.T) {
	// Two repos with 1 and 3 team commits and coverage 40% and 80% ⇒ 70%.
	mean, w, n, ok := WeightedMean([]Weighted{{Value: 40, Weight: 1, Present: true}, {Value: 80, Weight: 3, Present: true}})
	if !ok || math.Abs(mean-70) > 1e-9 || w != 4 || n != 2 {
		t.Fatalf("mean %v w %v n %d ok %v", mean, w, n, ok)
	}
	// A repo without analysis does not enter the denominator.
	mean, w, n, ok = WeightedMean([]Weighted{{Value: 40, Weight: 1, Present: true}, {Value: 80, Weight: 3, Present: true}, {Weight: 10}})
	if !ok || math.Abs(mean-70) > 1e-9 || w != 4 || n != 2 {
		t.Fatalf("with missing analysis: mean %v w %v n %d", mean, w, n)
	}
	if _, _, _, ok := WeightedMean([]Weighted{{Weight: 5}}); ok {
		t.Fatal("no repo reporting ⇒ N/A")
	}
}

func TestMedianRatioAndRelativeDiff(t *testing.T) {
	if m, ok := MedianInt64([]int64{5, 1, 9}); !ok || m != 5 {
		t.Fatalf("odd median %v", m)
	}
	if m, ok := MedianInt64([]int64{4, 1, 9, 6}); !ok || m != 5 {
		t.Fatalf("even median %v", m)
	}
	if _, ok := MedianInt64(nil); ok {
		t.Fatal("empty median ⇒ N/A")
	}
	if _, ok := Ratio(3, 0); ok {
		t.Fatal("empty denominator ⇒ N/A")
	}
	if d, ok := RelativeDiffPct(12, 10, true); !ok || math.Abs(d-20) > 1e-9 {
		t.Fatalf("relative diff %v", d)
	}
	if d, ok := RelativeDiffPct(-5, 10, true); !ok || math.Abs(d+150) > 1e-9 {
		t.Fatalf("negative selected value: %v", d)
	}
	if _, ok := RelativeDiffPct(12, 0, true); ok {
		t.Fatal("zero baseline ⇒ N/A")
	}
	if _, ok := RelativeDiffPct(12, 10, false); ok {
		t.Fatal("unavailable baseline ⇒ N/A")
	}
}
