package metrics

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// StatusChange is one status transition from the issue changelog.
type StatusChange struct {
	At          time.Time
	ChangelogID string // source ordering tiebreak (numeric when possible)
	Seq         int
	From, To    string // stable status ids
}

// StatusConfig is the approved classification of one project's workflow.
type StatusConfig struct {
	Version            int
	Approved           bool
	Pausing            map[string]bool // timer does not run in these statuses
	Terminal           map[string]bool // resolved/closed statuses
	ExcludedStatus     map[string]bool // local equivalents of Duplicate / Cancelled / Won't Fix / Not a Bug
	ExcludedResolution map[string]bool
	Known              map[string]bool // every status id the operator has seen when approving
	// KnownResolutions lists the resolution ids that existed when the mapping was approved; nil disables the check.
	KnownResolutions map[string]bool
}

// Validate rejects contradictory configuration: a terminal status in which the timer keeps running
// would let resolved durations grow without bound.
func (c StatusConfig) Validate() error {
	var bad []string
	for id := range c.Terminal {
		if !c.Pausing[id] {
			bad = append(bad, id)
		}
	}
	for id := range c.ExcludedStatus {
		if !c.Terminal[id] {
			bad = append(bad, id+" (excluded but not terminal)")
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("contradictory status configuration: terminal statuses must also be timer-pausing and excluded statuses must be terminal: %s",
			strings.Join(bad, ", "))
	}
	return nil
}

// BugInput is everything needed to time one bug.
type BugInput struct {
	Created         time.Time
	CurrentStatus   string // status at observation time
	Changes         []StatusChange
	HistoryComplete bool   // false when the changelog was truncated or never fetched
	ResolutionID    string // resolution as of the cutoff ("" = none)
}

// Bug states.
const (
	BugResolved = "RESOLVED"
	BugOngoing  = "ONGOING"
)

// BugResult is the timing of one bug as of a cutoff.
type BugResult struct {
	State            string
	StatusAtCutoff   string
	ResolvedAt       *time.Time // start of the current terminal streak
	Eligible         bool       // not excluded by resolution/status
	Exclusion        string
	Complete         bool // duration fields are trustworthy
	IncompleteReason string
	Running          time.Duration // sum of intervals in non-pausing statuses
	Elapsed          time.Duration // creation → resolution, or creation → cutoff when ongoing
	ReopenCount      int           // terminal → non-terminal transitions (valid only when Complete)
}

// ErrAfterCutoff is returned for a bug created after the reporting cutoff.
var ErrAfterCutoff = errors.New("metrics: bug created after cutoff")

func changelogLess(a, b StatusChange) bool {
	if !a.At.Equal(b.At) {
		return a.At.Before(b.At)
	}
	ai, aerr := strconv.ParseInt(a.ChangelogID, 10, 64)
	bi, berr := strconv.ParseInt(b.ChangelogID, 10, 64)
	if aerr == nil && berr == nil && ai != bi {
		return ai < bi
	}
	if a.ChangelogID != b.ChangelogID {
		return a.ChangelogID < b.ChangelogID
	}
	return a.Seq < b.Seq
}

// ComputeBug reconstructs the status timeline of a bug and measures development-side time.
//
// The timer starts at creation, runs in every non-pausing status (weekends, holidays and
// pre-assignment time included), pauses in pausing statuses and resumes whenever the bug returns to
// a running status. The initial status is the `from` of the first transition (never assumed to be
// "Open"); with no transitions it is the current status. The final interval ends at the cutoff.
// Inconsistent histories (a transition whose `from` does not match the preceding status, a final
// status that differs from the current one, transitions before creation), unknown statuses and an
// unapproved mapping make the result incomplete: it is counted, but excluded from every mean.
func ComputeBug(in BugInput, cfg StatusConfig, cutoff time.Time) (BugResult, error) {
	if in.Created.After(cutoff) {
		return BugResult{}, ErrAfterCutoff
	}
	changes := append([]StatusChange(nil), in.Changes...)
	sort.SliceStable(changes, func(i, j int) bool { return changelogLess(changes[i], changes[j]) })

	res := BugResult{Complete: true, Eligible: true}
	incomplete := func(reason string) {
		if res.Complete {
			res.Complete = false
			res.IncompleteReason = reason
		}
	}
	if !cfg.Approved {
		incomplete("status mapping not approved")
	}
	if !in.HistoryComplete {
		incomplete("status history unavailable or truncated")
	}
	known := func(id string) {
		if id == "" {
			incomplete("empty status id in history")
			return
		}
		if cfg.Approved && !cfg.Known[id] {
			incomplete("unclassified status " + id)
		}
	}

	status := in.CurrentStatus
	if len(changes) > 0 {
		status = changes[0].From
	}
	known(status)
	at := in.Created
	var resolvedAt *time.Time
	if cfg.Terminal[status] {
		t := in.Created
		resolvedAt = &t
	}
	var running time.Duration
	// Replay the whole history for the consistency check; accumulate time only up to the cutoff.
	statusAtCutoff, cutoffTaken := status, false
	for _, ch := range changes {
		if ch.At.Before(in.Created) {
			incomplete("transition precedes creation")
		}
		if ch.From != status {
			incomplete(fmt.Sprintf("history gap: transition from %s while status was %s", ch.From, status))
		}
		known(ch.To)
		if !cutoffTaken && ch.At.After(cutoff) {
			statusAtCutoff, cutoffTaken = status, true
		}
		if !cutoffTaken {
			if seg := ch.At.Sub(at); seg > 0 && !cfg.Pausing[status] {
				running += seg
			}
			wasTerminal, isTerminal := cfg.Terminal[status], cfg.Terminal[ch.To]
			switch {
			case wasTerminal && !isTerminal:
				res.ReopenCount++
				resolvedAt = nil
			case !wasTerminal && isTerminal:
				t := ch.At
				resolvedAt = &t
			}
			if ch.At.After(at) {
				at = ch.At
			}
		}
		status = ch.To
	}
	if !cutoffTaken {
		statusAtCutoff = status
	}
	if len(changes) > 0 && in.CurrentStatus != "" && status != in.CurrentStatus {
		incomplete(fmt.Sprintf("history gap: last transition ends in %s but current status is %s", status, in.CurrentStatus))
	}
	known(in.CurrentStatus)
	if seg := cutoff.Sub(at); seg > 0 && !cfg.Pausing[statusAtCutoff] {
		running += seg
	}

	res.StatusAtCutoff = statusAtCutoff
	res.Running = running
	if cfg.Terminal[statusAtCutoff] {
		res.State = BugResolved
		res.ResolvedAt = resolvedAt
		if resolvedAt != nil {
			res.Elapsed = resolvedAt.Sub(in.Created)
		}
		if id := in.ResolutionID; id != "" && cfg.Approved && cfg.KnownResolutions != nil && !cfg.KnownResolutions[id] && !cfg.ExcludedResolution[id] {
			incomplete("unclassified resolution " + id) // it may belong to the excluded set: needs the operator
		}
		switch {
		case cfg.ExcludedStatus[statusAtCutoff]:
			res.Eligible, res.Exclusion = false, "status:"+statusAtCutoff
		case in.ResolutionID != "" && cfg.ExcludedResolution[in.ResolutionID]:
			// A stale resolution left on a reopened bug is ignored because the bug is not terminal.
			res.Eligible, res.Exclusion = false, "resolution:"+in.ResolutionID
		}
	} else {
		res.State = BugOngoing
		res.Elapsed = cutoff.Sub(in.Created)
	}
	if res.Elapsed < 0 {
		res.Elapsed = 0
	}
	return res, nil
}

// FieldChange is a generic single-valued field transition (resolution, project, …).
type FieldChange struct {
	At          time.Time
	ChangelogID string
	Seq         int
	From, To    string
}

// ValueAsOf replays single-valued field changes and returns the value at the cutoff, given the
// current value. With no changes the current value is returned.
func ValueAsOf(current string, changes []FieldChange, cutoff time.Time) string {
	if len(changes) == 0 {
		return current
	}
	sorted := append([]FieldChange(nil), changes...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return changelogLess(StatusChange{At: sorted[i].At, ChangelogID: sorted[i].ChangelogID, Seq: sorted[i].Seq},
			StatusChange{At: sorted[j].At, ChangelogID: sorted[j].ChangelogID, Seq: sorted[j].Seq})
	})
	v := sorted[0].From
	for _, c := range sorted {
		if c.At.After(cutoff) {
			return v
		}
		v = c.To
	}
	return v
}

// SetChange is a change of a multi-valued field expressed as full before/after sets.
type SetChange struct {
	At          time.Time
	ChangelogID string
	Seq         int
	From, To    []string
}

// SetAsOf is ValueAsOf for multi-valued fields (labels, modules).
func SetAsOf(current []string, changes []SetChange, cutoff time.Time) []string {
	if len(changes) == 0 {
		return current
	}
	sorted := append([]SetChange(nil), changes...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return changelogLess(StatusChange{At: sorted[i].At, ChangelogID: sorted[i].ChangelogID, Seq: sorted[i].Seq},
			StatusChange{At: sorted[j].At, ChangelogID: sorted[j].ChangelogID, Seq: sorted[j].Seq})
	})
	v := sorted[0].From
	for _, c := range sorted {
		if c.At.After(cutoff) {
			return v
		}
		v = c.To
	}
	return v
}
