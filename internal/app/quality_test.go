package app_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"ee-analytics/internal/app"
	"ee-analytics/internal/collect"
	"ee-analytics/internal/config"
	"ee-analytics/internal/httpx"
	"ee-analytics/internal/orchestrator"
	"ee-analytics/internal/sonar"
	"ee-analytics/internal/veracode"
)

// SonarQube analyses and an approved security feed are separate sources with their own units and freshness.
func TestSonarAndSecurityFeedSources(t *testing.T) {
	w := newWorld(t)
	sonarSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/project_analyses/search":
			json.NewEncoder(rw).Encode(map[string]any{"paging": map[string]any{"pageIndex": 1, "pageSize": 500, "total": 2},
				"analyses": []map[string]any{{"key": "AN-1", "date": "2026-01-15T08:00:00+0000"}, {"key": "AN-2", "date": "2026-02-20T08:00:00+0000"}}})
		case "/api/measures/search_history":
			json.NewEncoder(rw).Encode(map[string]any{"paging": map[string]any{"pageIndex": 1, "pageSize": 1000, "total": 2},
				"measures": []map[string]any{
					{"metric": "coverage", "history": []map[string]any{{"date": "2026-01-15T08:00:00+0000", "value": "55.5"}, {"date": "2026-02-20T08:00:00+0000", "value": "61.0"}}},
					{"metric": "tests", "history": []map[string]any{{"date": "2026-02-20T08:00:00+0000", "value": "420"}}},
					{"metric": "test_success_density", "history": []map[string]any{{"date": "2026-02-20T08:00:00+0000", "value": "99.5"}}}}})
		default:
			http.NotFound(rw, r)
		}
	}))
	defer sonarSrv.Close()
	su, _ := url.Parse(sonarSrv.URL)
	hc := fastHTTP(t, "sonar", []string{su.Host}, func(o *httpx.Options) { o.AllowInsecureLocal = true })
	sc, err := sonar.New(hc, sonarSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	feed, err := filepath.Abs(filepath.Join("..", "..", "testdata", "security-feed.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	w.cfg.Sonar = config.Sonar{Enabled: true, BaseURL: sonarSrv.URL, AllowInsecure: true, Projects: []config.SonarProject{{ProjectKey: "fixture.svc", Repository: "svc"}}}
	w.cfg.Security.Feeds = []config.SecurityFeed{{Source: "example-feed", Path: feed, Categories: []string{"sast", "dependency", "secret"}}}
	w.deps.Sonar = sc
	delete(w.deps.Unavailable, collect.SrcSonar)
	delete(w.deps.Unavailable, collect.SrcSecurity)

	// The quality sources reference repositories, so discovery runs first; then they can run on their own.
	if s := w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, Cutoff: t0, Sources: []string{collect.SrcGraph, collect.SrcADO}}); s.Status != orchestrator.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	sum := w.run(app.RunOptions{Mode: orchestrator.ModeSync, Cutoff: t1, Sources: []string{collect.SrcSonar, collect.SrcSecurity}})
	if sum.Status != orchestrator.StatusCompleted {
		t.Fatalf("%+v", sum)
	}
	if n := w.count(`SELECT count(*) FROM sonar_analysis`); n != 2 {
		t.Fatalf("analyses: %d", n)
	}
	if n := w.count(`SELECT count(*) FROM security_finding`); n != 4 {
		t.Fatalf("findings: %d", n)
	}
	// Secret detections keep metadata only: the matched value and line are dropped.
	if n := w.count(`SELECT count(*) FROM security_finding WHERE metadata::text LIKE '%NEVER-BE-STORED%' OR metadata ? 'line'`); n != 0 {
		t.Fatal("secret content stored")
	}
	if n := w.count(`SELECT count(*) FROM security_finding WHERE category = 'secret' AND metadata ? 'rule'`); n != 1 {
		t.Fatal("secret finding metadata (rule) should be kept")
	}
	d := w.dataset()
	v, err := d.Scope(0, false, d.FullFilter())
	if err != nil {
		t.Fatal(err)
	}
	an := v.Quality.Analyses
	// Only svc has an analysis; ui has no commits ⇒ 1 repository touched, 1 reporting; the latest analysis before the cutoff applies.
	if an.Coverage.V == nil || *an.Coverage.V != 61 || an.ReposReporting != 1 || an.ReposTouched != 1 || *an.Tests.V != 420 || *an.PassPct.V != 99.5 {
		t.Fatalf("analyses roll-up: %+v", an)
	}
	sec := v.Quality.Security
	if *sec.OpenCriticalHigh.V != 1 || *sec.OpenDependency.V != 1 || *sec.SecretsExposed.V != 1 || *sec.MeanTimeToFix.V != 10*86400 {
		t.Fatalf("security roll-up: %+v", sec)
	}
	cov := map[string]string{}
	for _, c := range d.Context.Coverage {
		if c.Source == collect.SrcSonar || c.Source == collect.SrcSecurity {
			cov[c.Source+"/"+c.Stream] = c.Status
		}
	}
	if cov["sonar/analyses"] != "OK" || cov["security/findings"] != "OK" {
		t.Fatalf("source coverage: %+v", cov)
	}
	// A feed declaring a category it does not cover, or an unknown repository, is rejected instead of guessed.
	w.cfg.Security.Feeds[0].Categories = []string{"sast"}
	bad := w.run(app.RunOptions{Mode: orchestrator.ModeSync, Cutoff: t2, Sources: []string{collect.SrcSecurity}})
	if bad.Status == orchestrator.StatusCompleted || len(bad.Failures) != 1 {
		t.Fatalf("mis-declared feed must fail: %+v", bad)
	}
	if n := w.count(`SELECT count(*) FROM security_finding`); n != 4 {
		t.Fatalf("a rejected feed must not change stored findings: %d", n)
	}
}

// The documented sample result file parses and yields a fingerprint.
func TestVeracodeSampleFileParses(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "veracode-results.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := veracode.Parse(data)
	if err != nil || !res.Complete() || len(res.Findings) != 1 || res.Findings[0].Fingerprint == "" || res.Findings[0].Severity != 3 {
		t.Fatalf("%+v %v", res, err)
	}
}
