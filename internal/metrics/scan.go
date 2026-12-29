package metrics

import (
	"sort"
	"strconv"
	"time"
)

// ScanFinding is one finding of a CI scan, identified by a cross-scan fingerprint.
type ScanFinding struct {
	Fingerprint string
	Ordinal     int
	Severity    int
	NativeNew   *bool // set when the scan itself ran a native baseline comparison
}

// Scan is the persisted evidence of one CI scan run.
type Scan struct {
	ID          int64
	BuildID     int64
	PRNumber    int64
	ScannedSHA  string   // commit that was built and scanned
	ParentSHAs  []string // parents of ScannedSHA; [target, source head] for a proposed-merge build
	Complete    bool     // the scan itself completed (independent of the policy gate / build result)
	EvidenceOK  bool     // findings artifact available and parsed
	ConfigSig   string   // scan type + modules + rule/filter signature
	FinishedAt  time.Time
	Findings    []ScanFinding
	BaselineSHA string // commit the native baseline artifact is traceable to ("" = none)
}

// PRForScan is the pull-request side of a comparison.
type PRForScan struct {
	Number          int64
	ClosedAt        time.Time
	FinalSourceSHA  string // last source revision of the PR
	TargetSHA       string // target commit recorded with the last merge attempt
	TargetIsAncestr bool   // target commit is already an ancestor of the final source head
}

// ScanComparison is the outcome for one PR.
type ScanComparison struct {
	Compared      bool
	Reason        string // why not compared
	Method        string // "native_baseline" | "fingerprint"
	PRScan        *Scan
	Baseline      *Scan
	BaselineSHA   string
	NewTotal      int
	NewBySeverity map[int]int
}

// Reasons a comparison is not available.
const (
	NAReasonNoScan        = "no completed scan of this PR available at completion"
	NAReasonStaleRevision = "latest completed scan covers an earlier PR revision, not the final one"
	NAReasonNoArtifact    = "scan result artifact missing or unreadable (totals alone are not comparable)"
	NAReasonNoBaseline    = "no completed scan of the exact target commit"
	NAReasonNotAncestor   = "source-head scan: target commit is not an ancestor of the scanned head"
	NAReasonIncomparable  = "PR and baseline scans are not comparable (different scan type, modules or rules)"
	NAReasonAmbiguous     = "finding identities are ambiguous (duplicate fingerprints)"
)

func latest(scans []*Scan) *Scan {
	sort.SliceStable(scans, func(i, j int) bool {
		if !scans[i].FinishedAt.Equal(scans[j].FinishedAt) {
			return scans[i].FinishedAt.After(scans[j].FinishedAt)
		}
		return scans[i].BuildID > scans[j].BuildID
	})
	if len(scans) == 0 {
		return nil
	}
	return scans[0]
}

func findingKeys(s *Scan) (map[string]ScanFinding, bool) {
	out := make(map[string]ScanFinding, len(s.Findings))
	for _, f := range s.Findings {
		k := f.Fingerprint + "#" + strconv.Itoa(f.Ordinal)
		if _, dup := out[k]; dup || f.Fingerprint == "" {
			return nil, false
		}
		out[k] = f
	}
	return out, true
}

// ComparePRScan measures the findings first detected on a PR relative to its target baseline.
//
// Scan pair: the latest completed scan of the PR's FINAL source revision available at completion.
// A proposed-merge build (parents = [target, source head]) is preferred and compared with a scan of
// that exact target commit; a source-head build is used only when the target commit is already an
// ancestor of the head. A later branch tip, or a scan of an earlier PR revision, never stands in.
//
// Matching: a native baseline comparison is used when its baseline is traceable to the required
// target commit; otherwise complete finding sets are compared by fingerprint. Identity is matched
// before grouping by the PR-scan severity, so a severity change on an existing finding is not new.
// The comparison is read-only evidence about a PR: it never opens or closes branch findings.
func ComparePRScan(pr PRForScan, repoScans []*Scan) ScanComparison {
	var prScans, finals []*Scan
	for _, s := range repoScans {
		if s.PRNumber != pr.Number || !s.Complete {
			continue
		}
		if !pr.ClosedAt.IsZero() && s.FinishedAt.After(pr.ClosedAt) {
			continue // not available at completion
		}
		prScans = append(prScans, s)
		isMergeOfFinal := len(s.ParentSHAs) == 2 && s.ParentSHAs[1] == pr.FinalSourceSHA
		isHeadOfFinal := len(s.ParentSHAs) != 2 && s.ScannedSHA == pr.FinalSourceSHA
		if pr.FinalSourceSHA != "" && (isMergeOfFinal || isHeadOfFinal) {
			finals = append(finals, s)
		}
	}
	if len(prScans) == 0 {
		return ScanComparison{Reason: NAReasonNoScan}
	}
	if len(finals) == 0 {
		return ScanComparison{Reason: NAReasonStaleRevision, PRScan: latest(prScans)}
	}
	// Prefer proposed-merge builds over source-head builds, then the latest.
	var merges []*Scan
	for _, s := range finals {
		if len(s.ParentSHAs) == 2 {
			merges = append(merges, s)
		}
	}
	prScan := latest(merges)
	if prScan == nil {
		prScan = latest(finals)
	}
	cmp := ScanComparison{PRScan: prScan}
	if !prScan.EvidenceOK {
		cmp.Reason = NAReasonNoArtifact
		return cmp
	}
	var targetSHA string
	if len(prScan.ParentSHAs) == 2 {
		targetSHA = prScan.ParentSHAs[0]
	} else {
		if !pr.TargetIsAncestr || pr.TargetSHA == "" {
			cmp.Reason = NAReasonNotAncestor
			return cmp
		}
		targetSHA = pr.TargetSHA
	}
	cmp.BaselineSHA = targetSHA

	// 1. Native baseline traceable to exactly that commit.
	if prScan.BaselineSHA != "" && prScan.BaselineSHA == targetSHA {
		native := true
		by := map[int]int{}
		total := 0
		for _, f := range prScan.Findings {
			if f.NativeNew == nil {
				native = false
				break
			}
			if *f.NativeNew {
				by[f.Severity]++
				total++
			}
		}
		if native {
			cmp.Compared, cmp.Method, cmp.NewTotal, cmp.NewBySeverity = true, "native_baseline", total, by
			return cmp
		}
	}

	// 2. Fingerprint comparison against a complete scan of the exact target commit.
	var bases []*Scan
	for _, s := range repoScans {
		if s.Complete && s.EvidenceOK && s.ScannedSHA == targetSHA && s.ID != prScan.ID {
			bases = append(bases, s)
		}
	}
	base := latest(bases)
	if base == nil {
		cmp.Reason = NAReasonNoBaseline
		return cmp
	}
	cmp.Baseline = base
	if prScan.ConfigSig != base.ConfigSig {
		cmp.Reason = NAReasonIncomparable
		return cmp
	}
	prKeys, ok1 := findingKeys(prScan)
	baseKeys, ok2 := findingKeys(base)
	if !ok1 || !ok2 {
		cmp.Reason = NAReasonAmbiguous
		return cmp
	}
	by := map[int]int{}
	total := 0
	for k, f := range prKeys {
		if _, present := baseKeys[k]; !present {
			by[f.Severity]++
			total++
		}
	}
	cmp.Compared, cmp.Method, cmp.NewTotal, cmp.NewBySeverity = true, "fingerprint", total, by
	return cmp
}
