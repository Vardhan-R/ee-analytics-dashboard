package metrics

import (
	"sort"
	"time"
)

// Branch inference statuses.
const (
	InferOK          = "OK"
	InferTie         = "TIE"
	InferSmallSample = "SMALL_SAMPLE"
	InferEmpty       = "EMPTY"
)

// BranchCount is one target ref and its number of completed PRs.
type BranchCount struct {
	Ref   string `json:"ref"`
	Count int    `json:"count"`
}

// Inference is the result of contribution-branch inference for one repository.
type Inference struct {
	Status       string
	Ref          string // "" when EMPTY
	Sample       int
	Distribution []BranchCount // count desc, then full ref name asc
	Note         string
}

// InferContributionBranch picks the most frequent target of ALL completed pull requests of a
// repository (every author, not only the current subtree). Full ref names are compared.
//
// Deterministic tie handling: among equally frequent targets the configured default ref wins when it
// is one of them (supporting evidence only), otherwise the lexicographically smallest ref. Ties and
// small samples are still applied but flagged for operator review; an empty repository yields no
// branch and needs manual configuration.
func InferContributionBranch(counts map[string]int, smallSample int, defaultRef string) Inference {
	inf := Inference{}
	for ref, n := range counts {
		if n <= 0 || ref == "" {
			continue
		}
		inf.Distribution = append(inf.Distribution, BranchCount{Ref: ref, Count: n})
		inf.Sample += n
	}
	sort.Slice(inf.Distribution, func(i, j int) bool {
		a, b := inf.Distribution[i], inf.Distribution[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.Ref < b.Ref
	})
	if inf.Sample == 0 {
		inf.Status = InferEmpty
		inf.Note = "no completed pull requests; configure the contribution branch manually"
		return inf
	}
	top := inf.Distribution[0]
	inf.Ref = top.Ref
	tied := []string{top.Ref}
	for _, d := range inf.Distribution[1:] {
		if d.Count == top.Count {
			tied = append(tied, d.Ref)
		}
	}
	switch {
	case len(tied) > 1:
		inf.Status = InferTie
		for _, r := range tied {
			if r == defaultRef {
				inf.Ref = r
				break
			}
		}
		inf.Note = "tie between most frequent targets; review and override if wrong"
	case inf.Sample < smallSample:
		inf.Status = InferSmallSample
		inf.Note = "few completed pull requests; review and override if wrong"
	default:
		inf.Status = InferOK
	}
	return inf
}

// BranchConfig is one effective-dated contribution branch setting.
type BranchConfig struct {
	Ref           string
	EffectiveFrom time.Time  // inclusive; zero value = since inception
	EffectiveTo   *time.Time // exclusive; nil = open
}

// ContributionRefAt returns the contribution branch applicable at an instant (the PR completion time).
// With overlapping settings the one that started most recently wins.
func ContributionRefAt(cfgs []BranchConfig, at time.Time) (string, bool) {
	best := -1
	for i, c := range cfgs {
		if !c.EffectiveFrom.IsZero() && at.Before(c.EffectiveFrom) {
			continue
		}
		if c.EffectiveTo != nil && !at.Before(*c.EffectiveTo) {
			continue
		}
		if best < 0 || c.EffectiveFrom.After(cfgs[best].EffectiveFrom) {
			best = i
		}
	}
	if best < 0 {
		return "", false
	}
	return cfgs[best].Ref, true
}
