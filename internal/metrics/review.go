package metrics

import (
	"sort"
	"time"
)

// Version identifies the metric definitions. Bump it whenever a rule in this
// package changes a number; it is stored with every metric run.
const Version = "ee-metrics-1.0.0"

// Revision is one pushed revision (ADO iteration) of a pull request.
type Revision struct {
	ID        int       // iteration id, ascending
	At        time.Time // creation instant
	SourceSHA string
	TargetSHA string
	// ContentSig identifies the PR content of this revision (changed paths + resulting blobs).
	// SigKnown is false when it could not be determined.
	ContentSig string
	SigKnown   bool
}

// Feedback is one piece of human review evidence on a pull request.
type Feedback struct {
	Actor string // stable actor key of the person giving feedback
	At    time.Time
	// Iteration is the revision the feedback was given on according to the thread's creation-time
	// iteration context; 0 when no reliable context exists (general threads, votes).
	Iteration int
	Kind      FeedbackKind
	ThreadID  int64
	NewThread bool // first comment of a human discussion thread (the V1 qualifying-feedback proxy)
	Vote      int  // for votes
}

// FeedbackKind distinguishes comments from votes.
type FeedbackKind int

// Feedback kinds.
const (
	Comment FeedbackKind = iota
	Vote
)

// Epochs maps every revision to its material revision epoch (1-based).
type Epochs struct {
	ByIteration map[int]int
	Count       int
	// LowConfidence is true when at least one boundary was decided by the conservative fallback
	// (source commit changed but content equivalence could not be verified).
	LowConfidence bool
	revs          []Revision
}

// MaterialEpochs groups consecutive revisions into material revision epochs.
//
// A revision starts a new epoch only when the PR content changed relative to the IMMEDIATELY
// preceding revision. Equal content signatures (empty pushes, message-only amends, rebases with
// equivalent content) stay in the same epoch. Comparison is with the previous revision only, so a
// genuine revert to earlier content is still a new epoch. A change of the target commit alone never
// starts an epoch. When equivalence cannot be verified, a changed source commit is treated as
// material and the result is flagged low-confidence (documented conservative fallback).
func MaterialEpochs(revs []Revision) Epochs {
	sorted := append([]Revision(nil), revs...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	e := Epochs{ByIteration: map[int]int{}, revs: sorted}
	for i, r := range sorted {
		if i == 0 {
			e.Count = 1
			e.ByIteration[r.ID] = 1
			continue
		}
		prev := sorted[i-1]
		material := false
		switch {
		case r.SigKnown && prev.SigKnown:
			material = r.ContentSig != prev.ContentSig
		case r.SourceSHA != "" && r.SourceSHA == prev.SourceSHA:
			material = false // target-only change
		default:
			material = true
			e.LowConfidence = true
		}
		if material {
			e.Count++
		}
		e.ByIteration[r.ID] = e.Count
	}
	return e
}

// Attribution says how a piece of feedback was assigned to a revision.
type Attribution int

// Attribution methods.
const (
	ByContext Attribution = iota // thread iteration context
	ByTime                       // publication time → most recent revision at that instant
)

// iterationAt returns the latest revision created at or before t (the first revision if t precedes all),
// and whether the choice was a timestamp tie.
func (e Epochs) iterationAt(t time.Time) (id int, tie bool) {
	if len(e.revs) == 0 {
		return 0, false
	}
	id = e.revs[0].ID
	for _, r := range e.revs {
		if r.At.After(t) {
			break
		}
		id = r.ID
		tie = r.At.Equal(t)
	}
	return id, tie
}

// locate assigns feedback to a revision id.
func (e Epochs) locate(f Feedback, useContext bool) (iteration int, how Attribution, ambiguous bool) {
	if useContext && f.Iteration > 0 {
		if _, ok := e.ByIteration[f.Iteration]; ok {
			return f.Iteration, ByContext, false
		}
	}
	id, tie := e.iterationAt(f.At)
	return id, ByTime, tie
}

// CommenterRounds is R_c for one commenter.
type CommenterRounds struct {
	Actor     string
	Rounds    int
	Threads   int
	ByContext int
	ByTime    int
	Ambiguous bool
}

// ReviewRounds is the per-PR result of the section 8 metric.
type ReviewRounds struct {
	Commenters []CommenterRounds // sorted by actor key
	Sum        int               // Σ R_c
	Max        int               // max R_c (0 when no commenters)
	Epochs     int
}

// Mean is mean(R_c); 0 when nobody commented (history known to be complete).
func (r ReviewRounds) Mean() float64 {
	if len(r.Commenters) == 0 {
		return 0
	}
	return float64(r.Sum) / float64(len(r.Commenters))
}

// ComputeReviewRounds implements the comment-based feedback-cycle metric.
//
// feedback must already be restricted to qualifying evidence: new discussion threads opened by a
// human other than the PR creator (no bots, system events, votes, replies or edits). For every
// commenter the result counts the distinct material revision epochs on which they opened at least
// one thread. Approvals contribute nothing; approvers who never comment are absent.
func ComputeReviewRounds(revs []Revision, feedback []Feedback) ReviewRounds {
	ep := MaterialEpochs(revs)
	type acc struct {
		epochs                     map[int]bool
		threads, byContext, byTime int
		ambiguous                  bool
	}
	per := map[string]*acc{}
	for _, f := range feedback {
		if f.Kind != Comment || !f.NewThread || f.Actor == "" {
			continue
		}
		a := per[f.Actor]
		if a == nil {
			a = &acc{epochs: map[int]bool{}}
			per[f.Actor] = a
		}
		it, how, amb := ep.locate(f, true)
		epoch := ep.ByIteration[it]
		if epoch == 0 {
			epoch = 1 // no iteration data: everything is the initial revision
		}
		a.epochs[epoch] = true
		a.threads++
		if how == ByContext {
			a.byContext++
		} else {
			a.byTime++
		}
		a.ambiguous = a.ambiguous || amb
	}
	out := ReviewRounds{Epochs: ep.Count}
	for actor, a := range per {
		c := CommenterRounds{Actor: actor, Rounds: len(a.epochs), Threads: a.threads, ByContext: a.byContext, ByTime: a.byTime,
			Ambiguous: a.ambiguous || ep.LowConfidence}
		out.Commenters = append(out.Commenters, c)
		out.Sum += c.Rounds
		if c.Rounds > out.Max {
			out.Max = c.Rounds
		}
	}
	sort.Slice(out.Commenters, func(i, j int) bool { return out.Commenters[i].Actor < out.Commenters[j].Actor })
	return out
}

// ReviewedRevisions counts the distinct pushed revisions of a PR that received a non-author human
// comment or vote (section 8.1). Several reviewers on one revision count once. Comments that open a
// thread use the thread's iteration context when present; replies and votes are placed by time.
// assignable is false when feedback exists but cannot be placed on any revision (no revision data).
func ReviewedRevisions(revs []Revision, feedback []Feedback) (count int, assignable bool, byTime int) {
	ep := MaterialEpochs(revs)
	if len(feedback) == 0 {
		return 0, true, 0
	}
	if len(ep.revs) == 0 {
		return 0, false, 0
	}
	seen := map[int]bool{}
	for _, f := range feedback {
		it, how, _ := ep.locate(f, f.Kind == Comment && f.NewThread)
		if how == ByTime {
			byTime++
		}
		seen[it] = true
	}
	return len(seen), true, byTime
}

// Participation is one reviewer's evidence on one PR (section 8.1).
type Participation struct {
	Actor      string
	Comments   int  // authored review comments, replies included
	VoteEvents int  // observed vote events
	Approved   bool // gave an approving vote at least once
}

// ComputeParticipation aggregates comments and votes per reviewer. feedback must exclude the PR
// creator, bots, system messages and deleted comments. approvalMin is the lowest vote counted as an
// approval (5 = "approved with suggestions").
func ComputeParticipation(feedback []Feedback, approvalMin int) []Participation {
	per := map[string]*Participation{}
	for _, f := range feedback {
		if f.Actor == "" {
			continue
		}
		p := per[f.Actor]
		if p == nil {
			p = &Participation{Actor: f.Actor}
			per[f.Actor] = p
		}
		switch f.Kind {
		case Comment:
			p.Comments++
		case Vote:
			p.VoteEvents++
			if f.Vote >= approvalMin {
				p.Approved = true
			}
		}
	}
	out := make([]Participation, 0, len(per))
	for _, p := range per {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Actor < out[j].Actor })
	return out
}
