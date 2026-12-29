package web_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/csv"
	"encoding/json"
	"encoding/pem"
	"io"
	"io/fs"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"ee-analytics/internal/config"
	fx "ee-analytics/internal/fixture"
	"ee-analytics/internal/metrics"
	"ee-analytics/internal/storage"
	"ee-analytics/internal/testdb"
	"ee-analytics/internal/web"
)

const xssName = `<script>alert("x")</script><img src=x onerror=alert(1)>`

var cutoff = time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)

type site struct {
	t   *testing.T
	st  *storage.Store
	cfg *config.Config
	ids map[string]int64
}

// build seeds a synthetic organisation: a director with two teams (6 and 2 people) and hostile display names.
func build(t *testing.T) *site {
	t.Helper()
	st := testdb.New(t)
	ctx := context.Background()
	w := fx.New(ctx, st, cutoff)
	w.Person("evp", "Eve Root", "EVP", "")
	w.Person("dir", "Dana Director", "Director", "evp")
	w.Person("big", "Bea Lead", "Engineering Manager", "dir")
	for _, k := range []string{"b1", "b2", "b3", "b4", "b5"} {
		w.Person(k, "Engineer "+k, "Software Engineer", "big")
	}
	w.Person("big2", "Cy Lead", "Engineering Manager", "dir")
	for _, k := range []string{"c1", "c2", "c3", "c4", "c5"} {
		w.Person(k, "Engineer "+k, "Software Engineer", "big2")
	}
	w.Person("small", "Sol Lead", "Engineering Manager", "dir")
	w.Person("x1", xssName, `=HYPERLINK("http://evil.example","title")`, "small")
	w.Snapshot(cutoff.Add(-24*time.Hour), true)
	w.Repo("alpha", "refs/heads/main")
	w.ContributionBranch("alpha", "refs/heads/main")
	w.CoverAll()
	day := func(d int) time.Time { return time.Date(2026, 2, d, 9, 0, 0, 0, time.UTC) }
	for i, k := range []string{"b1", "b2", "b3", "x1", "dir"} {
		w.Commit(fx.CommitSpec{Repo: "alpha", Label: "c-" + k, Author: k, At: day(2 + i), Files: []storage.FileStat{fx.File("src/a.go", int64(10+i), 30)}})
	}
	for i, k := range []string{"c1", "c2", "c3", "c4", "c5"} {
		w.Commit(fx.CommitSpec{Repo: "alpha", Label: "c-" + k, Author: k, At: day(10 + i), Files: []storage.FileStat{fx.File("src/c.go", 5, 1)}})
	}
	// A month with a single contributor.
	w.Commit(fx.CommitSpec{Repo: "alpha", Label: "march", Author: "c1", At: time.Date(2026, 3, 5, 9, 0, 0, 0, time.UTC), Files: []storage.FileStat{fx.File("src/c.go", 2, 0)}})
	w.PR(fx.PRSpec{Repo: "alpha", Number: 1, Creator: "x1", Status: "completed", Created: day(3), Closed: fx.T(day(4)), Target: "refs/heads/main",
		Strategy: "squash", LOC: &[2]int64{5, 9}, Events: []fx.Ev{{Kind: "thread", By: "b1", At: day(3).Add(time.Hour)}, {Kind: "vote", By: "small", At: day(4).Add(-time.Hour), Vote: 10}}})
	w.Commit(fx.CommitSpec{Repo: "alpha", Label: "out", Author: "Mallory", AuthorEmail: "mallory@elsewhere.test", At: day(8), Files: []storage.FileStat{fx.File("x.go", 1, 0)}})
	w.Project("P1", "ONE", "Initiative One")
	w.Statuses(map[string][2]string{"open": {"Open", "new"}, "closed": {"Closed", "done"}})
	w.Bug(fx.BugSpec{ID: "1", Key: "ONE-1", Project: "P1", Created: day(1), Initial: "open", Modules: []string{}, Labels: []string{},
		Steps: []fx.Step{{After: 2 * fx.Day, To: "closed"}}})
	w.ApproveStatuses("P1", []string{"closed"}, []string{"closed"}, nil, nil)

	cfg := config.Default()
	cfg.Jira.SiteURL = w.Site
	if _, err := (&metrics.Recomputer{Store: st, Cfg: cfg}).Recompute(ctx, cutoff, "test"); err != nil {
		t.Fatal(err)
	}
	s := &site{t: t, st: st, cfg: cfg, ids: map[string]int64{}}
	for _, k := range []string{"evp", "dir", "big", "big2", "small", "b1", "x1"} {
		var id int64
		if err := st.Pool.QueryRow(ctx, `SELECT id FROM person WHERE object_id = $1`, fx.ObjectID(k)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		s.ids[k] = id
	}
	return s
}

// fresh makes the published run look recent (the fixture's own dates are fixed in the past).
func (s *site) fresh() {
	s.t.Helper()
	if _, err := s.st.Pool.Exec(context.Background(), `UPDATE metric_run SET cutoff = now() - interval '1 hour' WHERE status = 'PUBLISHED'`); err != nil {
		s.t.Fatal(err)
	}
}

func (s *site) handler(mut func(*config.Config)) http.Handler {
	s.t.Helper()
	cfg := *s.cfg
	if mut != nil {
		mut(&cfg)
	}
	srv, err := web.New(s.st, &cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		s.t.Fatal(err)
	}
	return srv.Handler()
}

type reply struct {
	code int
	body string
	hdr  http.Header
}

func get(h http.Handler, method, target, token string, mut func(*http.Request)) reply {
	req := httptest.NewRequest(method, "http://127.0.0.1:8787"+target, nil)
	req.RemoteAddr = "127.0.0.1:50000"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if mut != nil {
		mut(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return reply{rec.Code, rec.Body.String(), rec.Header()}
}

func tokenMode(t *testing.T) func(*config.Config) {
	t.Setenv("EE_T_ADMIN", "admin-token-0123456789")
	t.Setenv("EE_T_PEOPLE", "people-token-0123456789")
	t.Setenv("EE_T_VIEWER", "viewer-token-0123456789")
	return func(c *config.Config) {
		c.Web.AuthMode = "token"
		c.Web.Tokens = []config.WebToken{{Env: "EE_T_ADMIN", Role: "admin"}, {Env: "EE_T_PEOPLE", Role: "people"}, {Env: "EE_T_VIEWER", Role: "viewer"}}
	}
}

func TestLoopbackModeAndReadOnlySurface(t *testing.T) {
	s := build(t)
	h := s.handler(nil)
	if r := get(h, "GET", "/api/meta", "", nil); r.code != 200 || !strings.Contains(r.body, `"role":"admin"`) {
		t.Fatalf("local operator: %d %s", r.code, r.body)
	}
	// DNS rebinding / non-loopback clients are refused in unauthenticated mode.
	if r := get(h, "GET", "/api/meta", "", func(q *http.Request) { q.Host = "attacker.example" }); r.code != http.StatusForbidden {
		t.Fatalf("foreign Host header must be refused: %d", r.code)
	}
	if r := get(h, "GET", "/api/meta", "", func(q *http.Request) { q.RemoteAddr = "10.1.2.3:4000" }); r.code != http.StatusForbidden {
		t.Fatalf("non-loopback peer must be refused: %d", r.code)
	}
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		if r := get(h, m, "/api/meta", "", nil); r.code != http.StatusMethodNotAllowed {
			t.Fatalf("%s must be refused (read-only service): %d", m, r.code)
		}
	}
	r := get(h, "GET", "/", "", nil)
	csp := r.hdr.Get("Content-Security-Policy")
	if r.code != 200 || !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe-inline") || r.hdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("security headers: %d %q", r.code, csp)
	}
	if strings.Contains(r.body, "Eve Root") {
		t.Fatal("the HTML shell must not interpolate data")
	}
	// Binding a public address without authentication is rejected by configuration validation.
	bad := config.Default()
	bad.Web.Listen = "0.0.0.0:8787"
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("public bind without auth must be invalid: %v", err)
	}
	s.fresh()
	if h := get(h, "GET", "/healthz", "", nil); h.code != 200 || !strings.Contains(h.body, `"status":"ok"`) {
		t.Fatalf("health: %d %s", h.code, h.body)
	}
}

func TestUntrustedNamesAreEscapedEverywhere(t *testing.T) {
	s := build(t)
	h := s.handler(nil)
	for _, target := range []string{"/api/tree", "/api/scope?node=" + itoa(s.ids["small"]), "/api/prs?node=0", "/api/outside"} {
		r := get(h, "GET", target, "", nil)
		if r.code != 200 {
			t.Fatalf("%s: %d %s", target, r.code, r.body)
		}
		if strings.Contains(r.body, "<script>") || strings.Contains(r.body, "<img") {
			t.Fatalf("%s returns unescaped markup", target)
		}
		if strings.HasPrefix(target, "/api/tree") && !strings.Contains(r.body, "\\u003cscript\\u003e") {
			t.Fatalf("the hostile name should be present in escaped form: %.600s", r.body)
		}
		if ct := r.hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("%s content type %q", target, ct)
		}
	}
	// The value round-trips intact for the browser, which renders it as text.
	var tree []map[string]any
	if err := json.Unmarshal([]byte(get(h, "GET", "/api/tree", "", nil).body), &tree); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range tree {
		found = found || n["name"] == xssName
	}
	if !found {
		t.Fatal("name was altered instead of escaped")
	}
	// CSV: formula injection is neutralised, negative numbers stay numbers.
	r := get(h, "GET", "/export.csv?view=team&node="+itoa(s.ids["small"]), "", nil)
	if r.code != 200 || !strings.HasPrefix(r.hdr.Get("Content-Type"), "text/csv") {
		t.Fatalf("csv: %d", r.code)
	}
	rows, err := csv.NewReader(strings.NewReader(r.body)).ReadAll()
	if err != nil {
		// the first line is a comment with a different field count
		rd := csv.NewReader(strings.NewReader(r.body))
		rd.FieldsPerRecord = -1
		if rows, err = rd.ReadAll(); err != nil {
			t.Fatal(err)
		}
	}
	var sawFormula, sawNegative bool
	for _, row := range rows {
		for _, c := range row {
			if strings.HasPrefix(c, "=") || strings.HasPrefix(c, "@") || strings.HasPrefix(c, "+") {
				t.Fatalf("formula-leading CSV cell: %q", c)
			}
			sawFormula = sawFormula || strings.HasPrefix(c, "'=HYPERLINK")
			sawNegative = sawNegative || c == "-17"
		}
	}
	if !sawFormula || !sawNegative {
		t.Fatalf("csv neutralisation formula=%v negative=%v\n%s", sawFormula, sawNegative, r.body)
	}
}

func itoa(n int64) string { return strings.TrimSpace(strings.ReplaceAll(jsonNum(n), `"`, "")) }

func jsonNum(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestRoleBasedAccessToEmployeeLevelData(t *testing.T) {
	s := build(t)
	h := s.handler(tokenMode(t))
	const admin, people, viewer = "admin-token-0123456789", "people-token-0123456789", "viewer-token-0123456789"

	// No or wrong token.
	if r := get(h, "GET", "/api/meta", "", nil); r.code != http.StatusUnauthorized {
		t.Fatalf("missing token: %d", r.code)
	}
	if r := get(h, "GET", "/api/meta", "wrong-token-0123456789", nil); r.code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", r.code)
	}
	if r := get(h, "GET", "/", "", nil); r.code != http.StatusSeeOther || r.hdr.Get("Location") != "/login" {
		t.Fatalf("browser without session must be sent to the login page: %d", r.code)
	}
	s.fresh()
	if r := get(h, "GET", "/healthz", "", nil); r.code != 200 || strings.Contains(r.body, "Eve") {
		t.Fatalf("health needs no token and exposes no data: %d %s", r.code, r.body)
	}

	dir, big, big2, small, b1 := itoa(s.ids["dir"]), itoa(s.ids["big"]), itoa(s.ids["big2"]), itoa(s.ids["small"]), itoa(s.ids["b1"])
	cases := []struct {
		target, token string
		want          int
	}{
		// viewer: organisation and large-team aggregates only
		{"/api/meta", viewer, 200}, {"/api/tree", viewer, 200}, {"/api/initiatives", viewer, 200}, {"/api/coverage", viewer, 200},
		{"/api/scope?node=0", viewer, 200}, {"/api/scope?node=" + dir, viewer, 200}, {"/api/scope?node=" + big2, viewer, 200},
		// Complementary suppression: the director's own work plus the small team cover fewer than five people, so the
		// smallest large team is withheld too — otherwise "total − visible teams" would expose them.
		{"/api/scope?node=" + big, viewer, 403},
		{"/api/scope?node=" + small, viewer, 403},                            // group below the minimum size
		{"/api/scope?node=" + dir + "&from=2026-03&to=2026-03", viewer, 403}, // a selection produced by a single contributor
		{"/api/month?node=" + dir + "&month=2026-03", viewer, 403},
		{"/api/month?node=" + dir + "&month=2026-02", viewer, 200},
		{"/export.csv?view=monthly&node=" + dir + "&from=2026-03&to=2026-03", viewer, 403},
		{"/api/scope?node=" + dir + "&mode=self", viewer, 403}, // an individual
		{"/api/scope?node=" + b1, viewer, 403},                 // a leaf person
		{"/api/month?node=" + b1 + "&month=2026-02", viewer, 403},
		{"/api/prs?node=0", viewer, 403}, {"/api/pr-detail?actor=p:" + b1, viewer, 403}, {"/api/outside", viewer, 403},
		{"/export.csv?view=prs", viewer, 403}, {"/export.csv?view=outside", viewer, 403},
		{"/export.csv?view=team&node=" + small, viewer, 403}, {"/export.csv?view=team&node=" + dir, viewer, 200},
		// people: individuals and qualifying-PR tables, but not the outside list
		{"/api/scope?node=" + b1, people, 200}, {"/api/scope?node=" + small, people, 200}, {"/api/prs?node=0", people, 200},
		{"/api/pr-detail?actor=p:" + b1, people, 200}, {"/api/outside", people, 403}, {"/api/prs?node=0&membership=outside", people, 403},
		{"/api/pr-detail?actor=u:git:mallory@elsewhere.test", people, 403}, {"/export.csv?view=outside", people, 403},
		// admin: everything
		{"/api/outside", admin, 200}, {"/api/prs?node=0&membership=outside", admin, 200}, {"/export.csv?view=outside", admin, 200},
		{"/export.csv?view=prs&membership=outside", admin, 200}, {"/export.csv?view=prs&membership=outside", people, 403},
		{"/api/pr-detail?actor=u:git:mallory@elsewhere.test", admin, 200},
	}
	for _, c := range cases {
		if r := get(h, "GET", c.target, c.token, nil); r.code != c.want {
			t.Errorf("%s as %s: got %d, want %d (%s)", c.target, c.token[:6], r.code, c.want, strings.TrimSpace(r.body))
		}
	}

	// Within an allowed view, rows that would single out an individual or a small group are withheld from viewers.
	var v struct {
		Team []map[string]any `json:"team"`
	}
	if err := json.Unmarshal([]byte(get(h, "GET", "/api/scope?node="+dir, viewer, nil).body), &v); err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	for _, row := range v.Team {
		name := "total"
		if n, ok := row["node"].(map[string]any); ok {
			name = n["name"].(string) + "/" + row["kind"].(string)
		}
		states[name] = row["state"].(string)
		if row["state"] == "restricted" {
			if _, has := row["commits"]; has {
				t.Fatalf("restricted row still carries metrics: %v", row)
			}
		}
	}
	if states["Dana Director/own"] != "restricted" || states["Sol Lead/report"] != "restricted" || states["Bea Lead/report"] != "restricted" ||
		states["Cy Lead/report"] == "restricted" || states["total"] == "restricted" {
		t.Fatalf("team row redaction (own + small team + one large team withheld, the other large team and the total visible): %+v", states)
	}
	// A month produced by fewer contributors than the minimum is withheld inside an otherwise allowed view.
	var mv struct {
		Monthly []map[string]any `json:"monthly"`
	}
	json.Unmarshal([]byte(get(h, "GET", "/api/scope?node="+dir, viewer, nil).body), &mv)
	sawRestricted := false
	restrictedMonths := 0
	for _, m := range mv.Monthly {
		if m["restricted"] == true {
			restrictedMonths++
		}
		if m["month"] == "2026-03" {
			_, hasCommits := m["commits"]
			sawRestricted = m["restricted"] == true && !hasCommits
		}
	}
	if !sawRestricted {
		t.Fatalf("single-contributor month must be withheld from viewers: %+v", mv.Monthly)
	}
	// The period total stays visible, so the single-contributor month alone could be derived by subtraction: the
	// next-smallest active month (February, the only other one) is withheld with it.
	if restrictedMonths != 2 {
		t.Fatalf("complementary month suppression: %d months withheld, want 2", restrictedMonths)
	}
	// The people role sees the same month in full.
	var pv struct {
		Monthly []map[string]any `json:"monthly"`
	}
	json.Unmarshal([]byte(get(h, "GET", "/api/scope?node="+dir, people, nil).body), &pv)
	for _, m := range pv.Monthly {
		if m["month"] == "2026-03" && (m["restricted"] == true || m["commits"] != float64(1)) {
			t.Fatalf("people role month: %v", m)
		}
	}
	// The same rules apply to the CSV export.
	csvBody := get(h, "GET", "/export.csv?view=team&node="+dir, viewer, nil).body
	if !strings.Contains(csvBody, "restricted") {
		t.Fatalf("csv export must apply the same redaction:\n%s", csvBody)
	}
	// Viewers see the hierarchy for navigation, without per-person activity or small-group rates.
	var tree []map[string]any
	json.Unmarshal([]byte(get(h, "GET", "/api/tree", viewer, nil).body), &tree)
	for _, n := range tree {
		if n["activity"] != "restricted" {
			t.Fatalf("tree activity for viewer: %v", n)
		}
		rate := n["net_per_pm"].(map[string]any)
		switch n["name"] {
		case "Engineer b1", "Bea Lead", "Sol Lead": // an individual, a withheld large team, a small team
			if rate["v"] != nil {
				t.Fatalf("withheld rate exposed to viewer: %v", n)
			}
		case "Cy Lead", "Dana Director":
			if rate["v"] == nil || rate["n"] != float64(0) {
				t.Fatalf("visible group rate must come without its denominator: %v", n)
			}
		}
	}
	// Browser session via the login form.
	form := func(tok string) reply {
		return get(h, "POST", "/login", "", func(q *http.Request) {
			q.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			q.Body = io.NopCloser(strings.NewReader("token=" + tok))
		})
	}
	if r := form("nope-nope-nope-nope"); r.code != http.StatusUnauthorized {
		t.Fatalf("bad login: %d", r.code)
	}
	ok := form(people)
	cookie := ok.hdr.Get("Set-Cookie")
	if ok.code != http.StatusSeeOther || !strings.Contains(cookie, "HttpOnly") || !strings.Contains(cookie, "SameSite=Strict") {
		t.Fatalf("login: %d %q", ok.code, cookie)
	}
	if r := get(h, "GET", "/api/prs?node=0", "", func(q *http.Request) { q.Header.Set("Cookie", strings.Split(cookie, ";")[0]) }); r.code != 200 {
		t.Fatalf("session cookie: %d", r.code)
	}
	// A token variable that is unset or too short is a start-up error, not an open door.
	t.Setenv("EE_T_VIEWER", "short")
	cfg := *s.cfg
	tokenMode(t)(&cfg)
	t.Setenv("EE_T_VIEWER", "short")
	if _, err := web.New(s.st, &cfg, nil); err == nil {
		t.Fatal("weak token accepted")
	}
}

func TestNoPublishedRunAndBadRequests(t *testing.T) {
	st := testdb.New(t)
	cfg := config.Default()
	srv, err := web.New(st, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	if r := get(h, "GET", "/api/meta", "", nil); r.code != http.StatusServiceUnavailable || !strings.Contains(r.body, "recompute") {
		t.Fatalf("no metrics yet: %d %s", r.code, r.body)
	}
	if r := get(h, "GET", "/healthz", "", nil); r.code != http.StatusServiceUnavailable {
		t.Fatalf("health without data: %d", r.code)
	}
	s := build(t)
	h = s.handler(nil)
	for _, target := range []string{"/api/scope?node=abc", "/api/scope?node=999999", "/api/scope?from=2026-13", "/api/scope?repos=x",
		"/api/scope?from=2026-03&to=2026-01", "/api/month?node=0&month=nope", "/api/bugs?scope=other", "/export.csv?view=nope", "/api/scope?mode=team"} {
		if r := get(h, "GET", target, "", nil); r.code != http.StatusBadRequest || !strings.Contains(r.body, `"error"`) {
			t.Errorf("%s: %d %s", target, r.code, r.body)
		}
	}
	// A stale run is reported by the health endpoint with a failing status.
	if _, err := s.st.Pool.Exec(context.Background(), `UPDATE metric_run SET cutoff = now() - interval '12 days' WHERE status = 'PUBLISHED'`); err != nil {
		t.Fatal(err)
	}
	if r := get(h, "GET", "/healthz", "", nil); r.code != http.StatusServiceUnavailable || !strings.Contains(r.body, "stale") {
		t.Fatalf("stale data: %d %s", r.code, r.body)
	}
}

// The dashboard scripts build the page with DOM APIs only: no string-to-HTML sink may appear in them.
func TestDashboardScriptsHaveNoHTMLInjectionSinks(t *testing.T) {
	sink := regexp.MustCompile(`innerHTML|outerHTML|insertAdjacentHTML|document\.write|\beval\(|new Function`)
	inline := regexp.MustCompile(`(?i)<script(?:\s[^>]*)?>\s*[^<\s]|\son[a-z]+\s*=|<style|\sstyle\s*=`)
	count := 0
	err := filepath.WalkDir("static", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		switch filepath.Ext(path) {
		case ".js", ".mjs":
			count++
			if m := sink.Find(data); m != nil {
				t.Errorf("%s uses an HTML injection sink: %s", path, m)
			}
		case ".html":
			if m := inline.Find(data); m != nil {
				t.Errorf("%s has inline script/style/handler (blocked by the CSP): %q", path, m)
			}
		}
		return nil
	})
	if err != nil || count == 0 {
		t.Fatalf("static assets: %v (%d scripts)", err, count)
	}
}

// Freshness is judged on live scopes only: a checkpoint of a scope that is no longer collected can never be
// refreshed, so it must not keep the health endpoint failing forever.
func TestHealthIgnoresRetiredCheckpoints(t *testing.T) {
	s := build(t)
	h := s.handler(nil)
	exec := func(q string) {
		t.Helper()
		if _, err := s.st.Pool.Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO checkpoint (source, scope_key, stream, high_water, backfill_cutoff) VALUES
		('ado', 'repo:live', 'pull_requests', now() - interval '1 day', now() - interval '30 days'),
		('ado', 'repo:gone', 'pull_requests', now() - interval '40 days', now() - interval '60 days')`)
	if r := get(h, "GET", "/healthz", "", nil); r.code != http.StatusServiceUnavailable || !strings.Contains(r.body, "stale") {
		t.Fatalf("a live scope that is 40 days behind must fail the health check: %d %s", r.code, r.body)
	}
	exec(`UPDATE checkpoint SET retired_at = now(), retired_reason = 'repository is no longer collected' WHERE scope_key = 'repo:gone'`)
	if r := get(h, "GET", "/healthz", "", nil); r.code != http.StatusOK || !strings.Contains(r.body, `"status":"ok"`) {
		t.Fatalf("a retired scope must not make the data stale: %d %s", r.code, r.body)
	}
}

// Open mode serves everyone with the local role, from any address, without a login page.
func TestOpenModeServesRemoteCallersWithoutLogin(t *testing.T) {
	s := build(t)
	h := s.handler(func(c *config.Config) {
		c.Web.AuthMode, c.Web.Listen, c.Web.OpenAccessApproval = "open", "0.0.0.0:8787", "test"
	})
	remote := func(q *http.Request) { q.RemoteAddr, q.Host = "10.1.2.3:4000", "10.226.22.73:8787" }
	if r := get(h, "GET", "/api/meta", "", remote); r.code != 200 || !strings.Contains(r.body, `"role":"admin"`) {
		t.Fatalf("remote caller in open mode: %d %s", r.code, r.body)
	}
	if r := get(h, "GET", "/api/outside", "", remote); r.code != 200 {
		t.Fatalf("admin views in open mode: %d", r.code)
	}
	if r := get(h, "GET", "/login", "", remote); r.code != http.StatusSeeOther || r.hdr.Get("Location") != "/" {
		t.Fatalf("no login page in open mode: %d %v", r.code, r.hdr)
	}
	if r := get(h, "POST", "/api/meta", "", remote); r.code != http.StatusMethodNotAllowed {
		t.Fatalf("open mode stays read-only: %d", r.code)
	}
}

// With a certificate configured the dashboard speaks HTTPS (TLS 1.2+) and nothing else.
func TestServeOnUsesTLSWhenConfigured(t *testing.T) {
	s := build(t)
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := *s.cfg
	cfg.Web.AuthMode, cfg.Web.OpenAccessApproval, cfg.Web.TLSCertFile, cfg.Web.TLSKeyFile = "open", "test", certFile, keyFile
	srv, err := web.New(s.st, &cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.ServeOn(ctx, ln) }()
	pool := x509.NewCertPool()
	pool.AddCert(func() *x509.Certificate { c, _ := x509.ParseCertificate(der); return c }())
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	resp, err := client.Get("https://" + ln.Addr().String() + "/api/meta")
	if err != nil {
		t.Fatalf("HTTPS request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.TLS == nil || resp.TLS.Version < tls.VersionTLS12 {
		t.Fatalf("HTTPS response: %d tls=%v", resp.StatusCode, resp.TLS)
	}
	if plain, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + ln.Addr().String() + "/healthz"); err == nil {
		plain.Body.Close()
		if plain.StatusCode == 200 {
			t.Fatal("plain HTTP must not be served when TLS is configured")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}
