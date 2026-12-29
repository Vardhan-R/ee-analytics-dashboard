package app_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"ee-analytics/internal/app"
	"ee-analytics/internal/collect"
	"ee-analytics/internal/orchestrator"
)

func veracodeResult(status string, findings ...[3]string) []byte {
	var items []string
	for i, f := range findings { // flaw hash, severity, cwe
		items = append(items, fmt.Sprintf(`{"issue_id":%d,"severity":%s,"cwe_id":"%s","title":"CONFIDENTIAL FINDING TITLE",
			"files":{"source_file":{"file":"src/secret/path.js","line":%d}},
			"flaw_match":{"procedure_hash":"1","prototype_hash":"2","flaw_hash":"%s","flaw_hash_count":1,"flaw_hash_ordinal":1,"cause_hash":"3","cause_hash_count":1,"cause_hash_ordinal":1}}`,
			1000+i, f[1], f[2], 10+i, f[0]))
	}
	return []byte(fmt.Sprintf(`{"scan_id":"scan-%d","scan_status":"%s","pipeline_scan":"26.11.0-0","modules":["JS files within pkg.zip"],"findings":[%s]}`,
		len(findings), status, strings.Join(items, ",")))
}

// Veracode evidence is read from existing pipeline runs: a completed scan is recognised even when the policy
// gate failed the build, new findings are those absent from a scan of the EXACT target commit, and anything
// less is N/A with its reason.
func TestVeracodeEvidenceFromPipelines(t *testing.T) {
	w := newWorld(t)
	c2, f2, m1 := w.sha["c2"], w.sha["f2"], w.sha["m1"]
	pm1, pm2 := guidSHA("pm1"), guidSHA("pm2")
	w.ado.commits[pm1] = []string{c2, f2}                 // proposed merge of PR 1: [target, source head]
	w.ado.commits[pm2] = []string{m1, guidSHA("pr2-src")} // proposed merge of PR 2
	w.ado.commits[c2] = []string{w.sha["c1"]}             // CI build of the target commit itself
	a, b, c := [3]string{"hash-a", "4", "79"}, [3]string{"hash-b", "3", "89"}, [3]string{"hash-c", "5", "78"}
	bSev5 := [3]string{"hash-b", "5", "89"}
	def := "fixture.svc.Veracode_Validation"
	w.ado.builds[w.svc.ID] = []mBuild{
		{ID: 1, Def: def, Reason: "individualCI", Result: "succeeded", Branch: "refs/heads/main", Version: c2, Finish: at(1, 9, 9),
			Files: map[string][]byte{"results.json": veracodeResult("SUCCESS", a, b), "filtered_results.json": veracodeResult("SUCCESS", a)}},
		// Earlier revision of PR 1 (source f1): must not stand in for the final revision.
		{ID: 2, Def: def, Reason: "pullRequest", Result: "succeeded", Branch: "refs/pull/1/merge", Version: guidSHA("pm1-old"), PR: 1,
			Finish: at(1, 10, 12), Files: map[string][]byte{"results.json": veracodeResult("SUCCESS", a, b)}},
		// Final revision of PR 1: scan completed and reported findings, then the policy gate failed the build.
		{ID: 3, Def: def, Reason: "pullRequest", Result: "failed", Branch: "refs/pull/1/merge", Version: pm1, PR: 1, Finish: at(1, 11, 12),
			Files: map[string][]byte{"results.json": veracodeResult("SUCCESS", bSev5, c), "filtered_results.json": veracodeResult("SUCCESS", bSev5, c)}},
		// PR 2: scanned, but nobody scanned its exact target commit.
		{ID: 4, Def: def, Reason: "pullRequest", Result: "succeeded", Branch: "refs/pull/2/merge", Version: pm2, PR: 2, Finish: at(2, 2, 12),
			Files: map[string][]byte{"results.json": veracodeResult("SUCCESS", a, b)}},
		{ID: 5, Def: def, Reason: "pullRequest", Result: "canceled", Branch: "refs/pull/2/merge", Version: pm2, PR: 2, Finish: at(2, 2, 13)}, // no artifact
		{ID: 6, Def: def, Reason: "pullRequest", Result: "failed", Branch: "refs/pull/2/merge", Version: pm2, PR: 2, Finish: at(2, 2, 14),
			Files: map[string][]byte{"results.json": veracodeResult("FAILURE")}}, // the scan itself did not complete
		{ID: 7, Def: "fixture.svc.lint", Reason: "pullRequest", Result: "succeeded", Branch: "refs/pull/2/merge", Version: pm2, PR: 2, Finish: at(2, 2, 15)},
	}
	w.ado.commits[guidSHA("pm1-old")] = []string{c2, w.sha["f1"]}
	w.cfg.Security.VeracodeCI.LookbackDays = 90

	sum := w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, Cutoff: t0, Sources: []string{collect.SrcADO, collect.SrcGraph}})
	if sum.Status != orchestrator.StatusCompleted {
		t.Fatalf("%+v", sum)
	}
	if n := w.count(`SELECT count(*) FROM ci_scan`); n != 6 {
		t.Fatalf("scan runs stored: %d, want 6 (the lint pipeline is not a scan)", n)
	}
	status := map[string]int{}
	rows, _ := w.st.Pool.Query(w.ctx, `SELECT evidence_status, count(*) FROM ci_scan GROUP BY 1`)
	for rows.Next() {
		var s string
		var n int
		rows.Scan(&s, &n)
		status[s] = n
	}
	rows.Close()
	if status["OK"] != 4 || status["NO_ARTIFACT"] != 1 || status["INCOMPLETE_SCAN"] != 1 {
		t.Fatalf("evidence statuses: %+v", status)
	}
	// Completion comes from the scan result; the failed policy gate is stored separately.
	if n := w.count(`SELECT count(*) FROM ci_scan WHERE build_id = 3 AND scan_complete AND build_result = 'failed' AND policy_filtered_count = 2`); n != 1 {
		t.Fatal("a completed scan behind a failed policy gate must count as completed")
	}
	// Only identities are retained: no file paths, titles or line numbers.
	for _, tbl := range []string{"ci_scan", "ci_scan_finding"} {
		if n := w.count(`SELECT count(*) FROM ` + tbl + ` t WHERE t::text LIKE '%CONFIDENTIAL%' OR t::text LIKE '%secret/path%'`); n != 0 {
			t.Fatalf("finding content leaked into %s", tbl)
		}
	}
	d := w.dataset()
	var pr1, pr2 *struct {
		status, reason string
		total          int
		bySev          map[string]int
	}
	for _, p := range d.PRs {
		if p.RepoID != d.Context.Repos[0].ID && d.Repo(p.RepoID).Name != "svc" {
			continue
		}
		if d.Repo(p.RepoID).Name != "svc" || p.Scan == nil {
			continue
		}
		rec := &struct {
			status, reason string
			total          int
			bySev          map[string]int
		}{status: p.Scan.Status, reason: p.Scan.Reason, bySev: p.Scan.NewBySeverity}
		if p.Scan.NewTotal != nil {
			rec.total = *p.Scan.NewTotal
		}
		switch p.Number {
		case 1:
			pr1 = rec
		case 2:
			pr2 = rec
		}
	}
	// Target scan has A and B; the final PR scan has B (re-rated to severity 5) and C ⇒ exactly one new finding, C.
	if pr1 == nil || pr1.status != "COMPARED" || pr1.total != 1 || pr1.bySev["very_high"] != 1 || len(pr1.bySev) != 1 {
		t.Fatalf("PR 1 comparison: %+v", pr1)
	}
	if pr2 == nil || pr2.status != "NA" || !strings.Contains(pr2.reason, "exact target commit") {
		t.Fatalf("PR 2 comparison: %+v", pr2)
	}
	iv := d.Initiatives(d.FullFilter())
	if iv.ScanTotal.Compared != 1 || iv.ScanTotal.QualPRs != 4 || iv.ScanTotal.New["very_high"] != 1 {
		t.Fatalf("scan coverage: %+v", iv.ScanTotal)
	}
	// A second run reads no artifact again for builds whose evidence is already stored.
	reads := w.ado.calls["artifact-file"]
	from, to := t0.Add(-80*24*time.Hour), t0
	if s2 := w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, From: &from, To: &to, Cutoff: t0, Sources: []string{collect.SrcADO}}); s2.Status != orchestrator.StatusCompleted {
		t.Fatalf("%+v", s2)
	}
	if got := w.ado.calls["artifact-file"] - reads; got > 1 { // only the incomplete scan is looked at again
		t.Fatalf("stored scan evidence was downloaded again (%d file reads)", got)
	}
	if n := w.count(`SELECT count(*) FROM ci_scan`); n != 6 {
		t.Fatalf("scan rows after a repeat: %d", n)
	}
}

// Scan evidence comes from the pipeline API alone: a repository whose clone cannot be fetched still gets its
// scans collected, and its commit coverage says the clone failed.
func TestScanEvidenceDoesNotDependOnTheClone(t *testing.T) {
	w := newWorld(t)
	c2 := w.sha["c2"]
	w.ado.commits[c2] = []string{w.sha["c1"]}
	w.ado.builds[w.svc.ID] = []mBuild{{ID: 1, Def: "fixture.svc.Veracode_Validation", Reason: "individualCI", Result: "succeeded",
		Branch: "refs/heads/main", Version: c2, Finish: at(1, 9, 9),
		Files: map[string][]byte{"results.json": veracodeResult("SUCCESS", [3]string{"hash-a", "4", "79"})}}}
	w.cfg.Security.VeracodeCI.LookbackDays = 90
	w.svc.Remote = t.TempDir() + "/no-such-repository" // the clone can never be fetched

	sum := w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, Cutoff: t0, Sources: []string{collect.SrcADO, collect.SrcGraph}})
	if sum.Status != orchestrator.StatusPartial {
		t.Fatalf("%+v", sum)
	}
	if n := w.count(`SELECT count(*) FROM work_unit WHERE kind = 'git.sync' AND scope_key = $1 AND status = 'FAILED'`, w.svc.ID); n != 1 {
		t.Fatal("the fixture did not make the clone fail")
	}
	if n := w.count(`SELECT count(*) FROM ci_scan WHERE evidence_status = 'OK'`); n != 1 {
		t.Fatalf("scans collected while the clone fails: %d, want 1", n)
	}
	cov := func(stream string) string {
		t.Helper()
		var status string
		if err := w.st.Pool.QueryRow(w.ctx, `SELECT status FROM coverage WHERE source = 'ado' AND scope_key = $1 AND stream = $2`,
			"repo:"+w.svc.ID, stream).Scan(&status); err != nil {
			t.Fatal(err)
		}
		return status
	}
	if s := cov(collect.StreamScans); s != "OK" {
		t.Fatalf("scan coverage: %s", s)
	}
	if s := cov(collect.StreamGit); s != "FAILED" {
		t.Fatalf("commit coverage of a repository whose clone fails: %s, want FAILED", s)
	}
	// The pull-request stream is not held back by the clone either.
	if cp := w.checkpoint("ado", "repo:"+w.svc.ID, collect.StreamPRs); cp == nil || !cp.HighWater.Equal(t0) {
		t.Fatalf("PR checkpoint: %+v", cp)
	}
}

// Switching Veracode CI evidence off before resuming a run skips the scan units that run had already planned:
// no pipeline request is made and the scope is reported UNAVAILABLE (not "no scans").
func TestDisablingScansBeforeResumeSkipsPlannedScanUnits(t *testing.T) {
	w := newWorld(t)
	w.ado.failBuilds = true
	sum := w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, Cutoff: t0, Sources: []string{collect.SrcADO, collect.SrcGraph}})
	if sum.Status != orchestrator.StatusPartial {
		t.Fatalf("first attempt: %+v", sum)
	}
	if n := w.count(`SELECT count(*) FROM work_unit WHERE kind = 'ado.ci_scans' AND status = 'FAILED'`); n == 0 {
		t.Fatal("the fixture did not leave scan units unfinished")
	}
	w.ado.failBuilds = false
	w.cfg.Security.VeracodeCI.Enabled = false
	before := w.ado.calls["builds"]
	sum = w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, Resume: true})
	if sum.Status != orchestrator.StatusCompleted || !sum.Run.Cutoff.Equal(t0) {
		t.Fatalf("resume: %+v", sum)
	}
	if w.ado.calls["builds"] != before {
		t.Fatalf("disabled scan units still called the pipeline API: %d requests", w.ado.calls["builds"]-before)
	}
	if n := w.count(`SELECT count(*) FROM coverage WHERE stream = $1 AND status = 'UNAVAILABLE' AND detail LIKE '%disabled%'`, collect.StreamScans); n == 0 {
		t.Fatal("skipped scan scopes must be reported as unavailable")
	}
	if n := w.count(`SELECT count(*) FROM ci_scan`); n != 0 {
		t.Fatalf("scans stored while disabled: %d", n)
	}
}
