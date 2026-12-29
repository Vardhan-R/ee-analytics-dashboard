package sonar

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"ee-analytics/internal/httpx"
)

func TestHistoryJoinsAnalysesWithMeasures(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch r.URL.Path {
		case "/api/project_analyses/search":
			if q.Get("project") != "proj" || q.Get("branch") != "main" {
				t.Errorf("query %v", q)
			}
			page := q.Get("p")
			out := map[string]any{"paging": map[string]any{"pageIndex": 1, "pageSize": 1, "total": 2},
				"analyses": []map[string]any{{"key": "A1", "date": "2026-01-10T08:00:00+0000", "revision": "r1"}}}
			if page == "2" {
				out = map[string]any{"paging": map[string]any{"pageIndex": 2, "pageSize": 1, "total": 2},
					"analyses": []map[string]any{{"key": "A2", "date": "2026-02-10T08:00:00+0100", "revision": "r2"}}}
			}
			json.NewEncoder(w).Encode(out)
		case "/api/measures/search_history":
			json.NewEncoder(w).Encode(map[string]any{"paging": map[string]any{"pageIndex": 1, "pageSize": 1000, "total": 2},
				"measures": []map[string]any{
					{"metric": "coverage", "history": []map[string]any{{"date": "2026-01-10T08:00:00+0000", "value": "41.5"}, {"date": "2026-02-10T08:00:00+0100", "value": "80.0"}}},
					{"metric": "tests", "history": []map[string]any{{"date": "2026-01-10T08:00:00+0000"}, {"date": "2026-02-10T08:00:00+0100", "value": "300"}}},
					{"metric": "test_success_density", "history": []map[string]any{{"date": "2026-02-10T08:00:00+0100", "value": "95.0"}}},
				}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	hc, err := httpx.New(httpx.Options{Name: "sonar", AllowedHosts: []string{u.Host}, AllowInsecureLocal: true,
		Auth: httpx.AuthorizerFunc(func(_ context.Context, r *http.Request) error { r.SetBasicAuth("tok", ""); return nil })})
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(hc, srv.URL+"/")
	if err != nil {
		t.Fatal(err)
	}
	hist, err := c.History(context.Background(), "proj", "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 2 || hist[0].Key != "A1" || hist[1].Key != "A2" || auth == "" {
		t.Fatalf("history: %+v", hist)
	}
	// First analysis: coverage only (unit tests not reported ⇒ nil, never zero). Second: all measures; offsets normalised to UTC.
	if *hist[0].Coverage != 41.5 || hist[0].Tests != nil || hist[0].TestSuccessPct != nil {
		t.Fatalf("first analysis: %+v", hist[0])
	}
	if *hist[1].Coverage != 80 || *hist[1].Tests != 300 || *hist[1].TestSuccessPct != 95 || hist[1].Date.Hour() != 7 {
		t.Fatalf("second analysis: %+v", hist[1])
	}
	if _, err := New(hc, "https://other.example"); err == nil {
		t.Fatal("a host outside the allowlist must be refused")
	}
}
