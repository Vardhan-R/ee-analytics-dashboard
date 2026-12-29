// Package veracode parses Veracode Pipeline Scan result files published as CI artifacts.
//
// Only what the comparison needs is kept: scan identity and status, the analysed modules and, per
// finding, a cross-scan fingerprint, severity and CWE. Source file names, line numbers, function
// names and descriptions are deliberately dropped.
package veracode

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Source is the source label stored with scan evidence.
const Source = "veracode-pipeline-scan"

// Finding is one finding reduced to its identity.
type Finding struct {
	Fingerprint string // "" when the result carries no flaw_match data (identity unknown)
	Ordinal     int    // distinguishes repeated identical fingerprints inside one scan
	Severity    int
	CWE         string
}

// Result is a parsed results.json / filtered_results.json.
type Result struct {
	ScanID        string
	ScanStatus    string
	EngineVersion string
	ToolVersion   string
	Modules       []string
	Findings      []Finding
}

// Complete reports whether the scan itself completed, independent of any policy gate on the build.
func (r *Result) Complete() bool { return strings.EqualFold(r.ScanStatus, "SUCCESS") }

type rawResult struct {
	ScanID        string          `json:"scan_id"`
	ScanStatus    string          `json:"scan_status"`
	EngineVersion json.RawMessage `json:"engine_version"`
	PipelineScan  string          `json:"pipeline_scan"`
	Modules       []string        `json:"modules"`
	Findings      []struct {
		Severity  int             `json:"severity"`
		CWE       json.RawMessage `json:"cwe_id"`
		FlawMatch *struct {
			ProcedureHash    json.RawMessage `json:"procedure_hash"`
			PrototypeHash    json.RawMessage `json:"prototype_hash"`
			FlawHash         json.RawMessage `json:"flaw_hash"`
			FlawHashOrdinal  json.RawMessage `json:"flaw_hash_ordinal"`
			CauseHash        json.RawMessage `json:"cause_hash"`
			CauseHashOrdinal json.RawMessage `json:"cause_hash_ordinal"`
		} `json:"flaw_match"`
	} `json:"findings"`
}

func scalar(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	return strings.Trim(s, `"`)
}

// Parse decodes a pipeline-scan result. The fingerprint is the hash of the CWE and the flaw_match
// tuple (procedure, prototype, flaw hash + ordinal, cause hash + ordinal) — the data Veracode's own
// baseline comparison matches on. Scan-local issue ids, file names and line numbers are never part
// of the identity. The *_count fields are excluded because they change when an unrelated duplicate
// appears.
func Parse(data []byte) (*Result, error) {
	var raw rawResult
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("veracode: result is not valid JSON: %w", err)
	}
	if raw.ScanStatus == "" && raw.ScanID == "" {
		return nil, fmt.Errorf("veracode: not a pipeline-scan result (no scan_id / scan_status)")
	}
	res := &Result{ScanID: raw.ScanID, ScanStatus: raw.ScanStatus, EngineVersion: scalar(raw.EngineVersion),
		ToolVersion: raw.PipelineScan, Modules: append([]string(nil), raw.Modules...)}
	sort.Strings(res.Modules)
	for _, f := range raw.Findings {
		out := Finding{Severity: f.Severity, CWE: scalar(f.CWE)}
		if m := f.FlawMatch; m != nil && scalar(m.FlawHash) != "" {
			parts := []string{out.CWE, scalar(m.ProcedureHash), scalar(m.PrototypeHash), scalar(m.FlawHash), scalar(m.FlawHashOrdinal),
				scalar(m.CauseHash), scalar(m.CauseHashOrdinal)}
			sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
			out.Fingerprint = hex.EncodeToString(sum[:16])
		}
		res.Findings = append(res.Findings, out)
	}
	// Stable order, then number identical fingerprints so that repeated findings compare as a multiset.
	sort.SliceStable(res.Findings, func(i, j int) bool {
		a, b := res.Findings[i], res.Findings[j]
		if a.Fingerprint != b.Fingerprint {
			return a.Fingerprint < b.Fingerprint
		}
		return a.Severity > b.Severity
	})
	for i := range res.Findings {
		if i > 0 && res.Findings[i].Fingerprint != "" && res.Findings[i].Fingerprint == res.Findings[i-1].Fingerprint {
			res.Findings[i].Ordinal = res.Findings[i-1].Ordinal + 1
		}
	}
	return res, nil
}

// ConfigSig summarises what must match for two scans to be comparable: scan type, analysed modules
// and the measured subset (all findings vs. a policy-filtered list).
func ConfigSig(scanType string, modules []string, subset string) string {
	m := append([]string(nil), modules...)
	sort.Strings(m)
	sum := sha256.Sum256([]byte(scanType + "\x00" + strings.Join(m, "\x00") + "\x00" + subset))
	return hex.EncodeToString(sum[:8])
}
