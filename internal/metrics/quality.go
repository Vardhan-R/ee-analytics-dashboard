package metrics

import (
	"sort"
)

// Test automation classes.
const (
	ClassUI       = "U" // UI automated
	ClassAPI      = "A" // API automated
	ClassPending  = "P" // pending automation
	ClassNotFeas  = "N" // not feasible
	ClassUnset    = "UNSET"
	ClassUnmapped = "UNMAPPED" // a value exists but is not in the configured mapping
)

// ClassifyAutomation maps a raw automation option id to a class using the configured mapping
// (class → option ids). An empty option is UNSET; an unknown option is UNMAPPED.
func ClassifyAutomation(optionID string, mapping map[string][]string) string {
	if optionID == "" {
		return ClassUnset
	}
	for _, class := range []string{ClassUI, ClassAPI, ClassPending, ClassNotFeas} {
		for _, id := range mapping[class] {
			if id == optionID {
				return class
			}
		}
	}
	return ClassUnmapped
}

// QASummary is an inventory of distinct active test cases.
type QASummary struct {
	Active      int `json:"active"`
	UI          int `json:"ui"`
	API         int `json:"api"`
	Pending     int `json:"pending"`
	NotFeasible int `json:"not_feasible"`
	Unset       int `json:"unset"`
	Unmapped    int `json:"unmapped"`
}

// Add counts one active case.
func (s *QASummary) Add(class string) {
	s.Active++
	switch class {
	case ClassUI:
		s.UI++
	case ClassAPI:
		s.API++
	case ClassPending:
		s.Pending++
	case ClassNotFeas:
		s.NotFeasible++
	case ClassUnset:
		s.Unset++
	default:
		s.Unmapped++
	}
}

// Automated = UI + API.
func (s QASummary) Automated() int { return s.UI + s.API }

// Automatable = automated + pending.
func (s QASummary) Automatable() int { return s.Automated() + s.Pending }

// CoveragePct is 100 × automated / automatable; ok=false when nothing is automatable.
func (s QASummary) CoveragePct() (pct float64, ok bool) {
	if s.Automatable() == 0 {
		return 0, false
	}
	return 100 * float64(s.Automated()) / float64(s.Automatable()), true
}

// Classified is the number of active cases with a recognised class (classification coverage numerator).
func (s QASummary) Classified() int { return s.Active - s.Unset - s.Unmapped }

// Weighted is one weighted observation; Present is false when the measure is missing.
type Weighted struct {
	Value   float64
	Weight  float64
	Present bool
}

// WeightedMean returns Σ(w·v)/Σw over observations that have the measure. Observations without the
// measure, and non-positive weights, do not enter the denominator. ok=false when the denominator is zero.
func WeightedMean(obs []Weighted) (mean float64, weight float64, n int, ok bool) {
	var sum float64
	for _, o := range obs {
		if !o.Present || o.Weight <= 0 {
			continue
		}
		sum += o.Value * o.Weight
		weight += o.Weight
		n++
	}
	if weight == 0 {
		return 0, 0, 0, false
	}
	return sum / weight, weight, n, true
}

// MedianInt64 is the median of pooled observations (mean of the two middle values for even counts).
func MedianInt64(values []int64) (median float64, ok bool) {
	n := len(values)
	if n == 0 {
		return 0, false
	}
	s := append([]int64(nil), values...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	if n%2 == 1 {
		return float64(s[n/2]), true
	}
	return (float64(s[n/2-1]) + float64(s[n/2])) / 2, true
}

// Ratio returns num/den; ok=false for an empty denominator (rendered as N/A, never as zero).
func Ratio(num, den float64) (float64, bool) {
	if den == 0 {
		return 0, false
	}
	return num / den, true
}

// RelativeDiffPct is 100 × (selected − baseline) / baseline; ok=false for an unavailable or zero baseline.
func RelativeDiffPct(selected, baseline float64, baselineOK bool) (float64, bool) {
	if !baselineOK || baseline == 0 {
		return 0, false
	}
	return 100 * (selected - baseline) / baseline, true
}
