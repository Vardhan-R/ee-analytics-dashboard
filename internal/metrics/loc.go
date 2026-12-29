package metrics

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"ee-analytics/internal/config"
)

// FileLines is one file of a diff.
type FileLines struct {
	Path    string
	Added   int64
	Removed int64
	Binary  bool
}

// Exclusion reasons for filtered commit LOC.
const (
	ExclBinary    = "binary"
	ExclLockfile  = "lockfile"
	ExclMinified  = "minified"
	ExclGenerated = "generated"
	ExclVendored  = "vendored"
)

// ExclusionTotal aggregates what a reason removed from a commit.
type ExclusionTotal struct {
	Files   int   `json:"files"`
	Added   int64 `json:"added"`
	Removed int64 `json:"removed"`
}

// CommitLOC is the filtered LOC of one commit.
type CommitLOC struct {
	RawAdded, RawRemoved int64 // text lines before path exclusions (threshold basis)
	Added, Removed       int64 // after exclusions; meaningful only when !Oversize
	Oversize             bool  // RawAdded+RawRemoved > threshold: the entire commit is excluded from LOC
	Exclusions           map[string]ExclusionTotal
}

// LOCPolicy is the compiled, versioned commit LOC filter.
type LOCPolicy struct {
	Version   string
	Threshold int64
	lockfiles map[string]bool
	minified  []*regexp.Regexp
	generated []*regexp.Regexp
	vendored  []*regexp.Regexp
}

// NewLOCPolicy compiles the configured policy.
func NewLOCPolicy(c config.CommitLOC) (*LOCPolicy, error) {
	p := &LOCPolicy{Version: c.Version, Threshold: c.OversizeThreshold, lockfiles: map[string]bool{}}
	for _, n := range c.LockfileNames {
		p.lockfiles[strings.ToLower(n)] = true
	}
	compile := func(pats []string) ([]*regexp.Regexp, error) {
		var out []*regexp.Regexp
		for _, s := range pats {
			re, err := regexp.Compile(s)
			if err != nil {
				return nil, fmt.Errorf("commit LOC policy: %q: %w", s, err)
			}
			out = append(out, re)
		}
		return out, nil
	}
	var err error
	if p.minified, err = compile(c.MinifiedPatterns); err != nil {
		return nil, err
	}
	if p.generated, err = compile(c.GeneratedPatterns); err != nil {
		return nil, err
	}
	if p.vendored, err = compile(c.VendoredPatterns); err != nil {
		return nil, err
	}
	return p, nil
}

func matchAny(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// Classify returns the exclusion reason for a path, or "" when the file counts.
// Order: vendored folders, lockfiles, minified, generated.
func (p *LOCPolicy) Classify(filePath string) string {
	clean := strings.TrimPrefix(path.Clean("/"+filePath), "/")
	switch {
	case matchAny(p.vendored, clean):
		return ExclVendored
	case p.lockfiles[strings.ToLower(path.Base(clean))]:
		return ExclLockfile
	case matchAny(p.minified, clean):
		return ExclMinified
	case matchAny(p.generated, clean):
		return ExclGenerated
	}
	return ""
}

// Filter applies the policy to one commit's file statistics.
//
// The oversize threshold is evaluated on added plus removed TEXT lines before any path exclusion; a
// commit strictly above the threshold is excluded from LOC entirely (it still counts as a commit).
func (p *LOCPolicy) Filter(files []FileLines) CommitLOC {
	out := CommitLOC{Exclusions: map[string]ExclusionTotal{}}
	bump := func(reason string, f FileLines) {
		t := out.Exclusions[reason]
		t.Files++
		t.Added += f.Added
		t.Removed += f.Removed
		out.Exclusions[reason] = t
	}
	for _, f := range files {
		if f.Binary {
			bump(ExclBinary, FileLines{})
			continue
		}
		out.RawAdded += f.Added
		out.RawRemoved += f.Removed
		if reason := p.Classify(f.Path); reason != "" {
			bump(reason, f)
			continue
		}
		out.Added += f.Added
		out.Removed += f.Removed
	}
	if out.RawAdded+out.RawRemoved > p.Threshold {
		out.Oversize = true
		out.Added, out.Removed = 0, 0
	}
	return out
}

// PRDiffPlan describes which trees to compare for the integrated change of a completed PR.
type PRDiffPlan struct {
	Base, Head string
	Method     string
	// Check names the relationship that must hold before measuring:
	// "first-parent" (Base is the first parent of Head) or "ancestor" (Base is an ancestor of Head).
	Check string
}

// PlanPRDiff chooses the integrated before/after commits for a completed pull request from its merge
// metadata. It returns ok=false with a reason when the data does not identify them unambiguously.
func PlanPRDiff(strategy, lastMergeTarget, lastMergeCommit string) (PRDiffPlan, string, bool) {
	if lastMergeCommit == "" || lastMergeTarget == "" {
		return PRDiffPlan{}, "merge commit or target commit not recorded", false
	}
	if lastMergeCommit == lastMergeTarget {
		return PRDiffPlan{}, "merge commit equals target commit (nothing integrated)", false
	}
	switch strategy {
	case "noFastForward", "rebaseMerge", "":
		// "" = strategy not recorded (older PRs): a merge commit whose first parent is the target is the default.
		return PRDiffPlan{Base: lastMergeTarget, Head: lastMergeCommit, Method: "merge-commit:first-parent", Check: "first-parent"}, "", true
	case "squash":
		return PRDiffPlan{Base: lastMergeTarget, Head: lastMergeCommit, Method: "squash:parent", Check: "first-parent"}, "", true
	case "rebase":
		return PRDiffPlan{Base: lastMergeTarget, Head: lastMergeCommit, Method: "rebase:ancestor", Check: "ancestor"}, "", true
	}
	return PRDiffPlan{}, "unsupported merge strategy " + strategy, false
}
