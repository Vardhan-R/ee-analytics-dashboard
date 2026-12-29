package veracode

import (
	"fmt"
	"strings"
	"testing"
)

func result(findings ...string) []byte {
	return []byte(fmt.Sprintf(`{"scan_id":"11111111-2222-3333-4444-555555555555","scan_status":"SUCCESS","engine_version":20261101,
		"pipeline_scan":"26.11.0-0","modules":["JS files within pkg.zip","b"],"findings":[%s]}`, strings.Join(findings, ",")))
}

func finding(issueID int, sev int, cwe, flawHash string, ordinal int, file string, line int) string {
	return fmt.Sprintf(`{"issue_id":%d,"severity":%d,"cwe_id":"%s","title":"t","display_text":"SECRET TEXT",
		"files":{"source_file":{"file":"%s","line":%d,"function_name":"f"}},
		"flaw_match":{"procedure_hash":"111","prototype_hash":"222","flaw_hash":"%s","flaw_hash_count":3,"flaw_hash_ordinal":%d,
		"cause_hash":"333","cause_hash_count":1,"cause_hash_ordinal":1}}`, issueID, sev, cwe, file, line, flawHash, ordinal)
}

func TestFingerprintIsStableAcrossScansAndIndependentOfLocalIDs(t *testing.T) {
	a, err := Parse(result(finding(1001, 3, "79", "9001", 1, "src/a.js", 10), finding(1002, 4, "89", "9002", 1, "src/b.js", 20)))
	if err != nil {
		t.Fatal(err)
	}
	// Same flaws in a later scan: new scan-local issue ids, moved lines, one severity re-rated.
	b, err := Parse(result(finding(7, 5, "89", "9002", 1, "src/b.js", 44), finding(8, 3, "79", "9001", 1, "src/moved/a.js", 99)))
	if err != nil {
		t.Fatal(err)
	}
	ids := func(r *Result) map[string]int {
		m := map[string]int{}
		for _, f := range r.Findings {
			m[f.Fingerprint] = f.Severity
		}
		return m
	}
	fa, fb := ids(a), ids(b)
	if len(fa) != 2 || len(fb) != 2 {
		t.Fatalf("fingerprints: %v %v", fa, fb)
	}
	for fp := range fa {
		if _, ok := fb[fp]; !ok {
			t.Fatalf("fingerprint %s changed between scans of the same flaw", fp)
		}
	}
	// A different flaw hash, CWE or ordinal is a different finding.
	c, _ := Parse(result(finding(1, 3, "79", "9001", 2, "src/a.js", 10), finding(2, 3, "80", "9001", 1, "src/a.js", 10)))
	for _, f := range c.Findings {
		if _, same := fa[f.Fingerprint]; same {
			t.Fatal("distinct flaws must not share a fingerprint")
		}
	}
	if !a.Complete() || a.ScanID == "" || len(a.Modules) != 2 || a.Modules[0] != "JS files within pkg.zip" || a.EngineVersion != "20261101" {
		t.Fatalf("metadata: %+v", a)
	}
}

func TestDuplicatesMissingIdentityAndBadInput(t *testing.T) {
	// Two identical flaw_match tuples in one scan are numbered, so scans compare as multisets.
	r, err := Parse(result(finding(1, 3, "79", "9001", 1, "a", 1), finding(2, 3, "79", "9001", 1, "a", 2)))
	if err != nil || len(r.Findings) != 2 || r.Findings[0].Fingerprint != r.Findings[1].Fingerprint || r.Findings[0].Ordinal == r.Findings[1].Ordinal {
		t.Fatalf("duplicates: %+v %v", r, err)
	}
	// Without flaw_match data there is no cross-scan identity: the fingerprint stays empty (comparison ⇒ N/A).
	r, err = Parse([]byte(`{"scan_id":"x","scan_status":"SUCCESS","findings":[{"issue_id":1,"severity":4,"cwe_id":"79"}]}`))
	if err != nil || r.Findings[0].Fingerprint != "" {
		t.Fatalf("missing flaw_match: %+v %v", r, err)
	}
	// A scan that did not complete is reported as such regardless of how many findings it lists.
	r, _ = Parse([]byte(`{"scan_id":"x","scan_status":"FAILURE","findings":[]}`))
	if r.Complete() {
		t.Fatal("failed scan reported complete")
	}
	for _, bad := range []string{`not json`, `{"something":"else"}`, `[]`} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
	if ConfigSig("sast", []string{"b", "a"}, "all") != ConfigSig("sast", []string{"a", "b"}, "all") ||
		ConfigSig("sast", []string{"a"}, "all") == ConfigSig("sast", []string{"a"}, "policy") {
		t.Fatal("comparability signature")
	}
}
