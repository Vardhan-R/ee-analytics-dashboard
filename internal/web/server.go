// Package web serves the dashboard: a static single-page shell plus read-only JSON and CSV endpoints
// computed from the published metric run. It binds to loopback by default; any shared deployment must
// enable token authentication and sit behind the organisation's approved access layer.
package web

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ee-analytics/internal/config"
	"ee-analytics/internal/metrics"
	"ee-analytics/internal/redact"
	"ee-analytics/internal/storage"
)

//go:embed static
var staticFS embed.FS

// Roles, least to most privileged.
const (
	RoleViewer = "viewer" // organisation / team aggregates above the minimum group size
	RolePeople = "people" // + individual views and qualifying-PR tables
	RoleAdmin  = "admin"  // + outside / unmatched contributor list
)

func rank(role string) int {
	switch role {
	case RoleAdmin:
		return 3
	case RolePeople:
		return 2
	case RoleViewer:
		return 1
	}
	return 0
}

// Server is the dashboard backend.
type Server struct {
	Store *storage.Store
	Cfg   *config.Config
	Log   *slog.Logger

	tokens map[[32]byte]string // sha256(token) → role
	mu     sync.Mutex
	ds     *metrics.Dataset
}

// New prepares the server; with auth_mode "token" every configured token variable must be set.
func New(st *storage.Store, cfg *config.Config, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{Store: st, Cfg: cfg, Log: log, tokens: map[[32]byte]string{}}
	if cfg.Web.AuthMode == "token" {
		for _, t := range cfg.Web.Tokens {
			name := config.EnvName(t.Env)
			v := strings.TrimSpace(os.Getenv(name))
			if len(v) < 16 {
				return nil, fmt.Errorf("web: environment variable %s must hold a token of at least 16 characters (role %s)", name, t.Role)
			}
			redact.Register(v)
			s.tokens[sha256.Sum256([]byte(v))] = t.Role
		}
	}
	return s, nil
}

// dataset returns the published run, reloading when a newer run was published.
func (s *Server) dataset(ctx context.Context) (*metrics.Dataset, error) {
	id, err := metrics.PublishedRunID(ctx, s.Store)
	if err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, metrics.ErrNoPublishedRun
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ds != nil && s.ds.RunID == id {
		return s.ds, nil
	}
	ds, err := metrics.LoadRun(ctx, s.Store, id)
	if err != nil {
		return nil, err
	}
	s.ds = ds
	return ds, nil
}

type ctxKey int

const roleKey ctxKey = 1

func roleOf(r *http.Request) string {
	if v, ok := r.Context().Value(roleKey).(string); ok {
		return v
	}
	return ""
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// authenticate resolves the caller's role, or "" when not authenticated.
func (s *Server) authenticate(r *http.Request) string {
	if s.Cfg.Web.AuthMode == "open" {
		return s.Cfg.Web.LocalRole // operator-approved open access (see config.Web.OpenAccessApproval)
	}
	if s.Cfg.Web.AuthMode == "none" {
		// Unauthenticated mode exists only for a loopback bind; the Host check defeats DNS rebinding.
		if !isLoopbackHost(r.Host) || !isLoopbackHost(r.RemoteAddr) {
			return ""
		}
		return s.Cfg.Web.LocalRole
	}
	token := ""
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		token = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	} else if c, err := r.Cookie("ee_token"); err == nil {
		token = c.Value
	}
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	role := ""
	for k, v := range s.tokens { // constant-time comparison against every configured token
		if subtle.ConstantTimeCompare(k[:], sum[:]) == 1 {
			role = v
		}
	}
	return role
}

func securityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
}

type apiError struct {
	Error  string `json:"error"`
	Status int    `json:"status"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w) // escapes <, > and & so names can never break out of a script context
	_ = enc.Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, apiError{Error: redact.String(msg), Status: status})
}

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(staticFS, "static")
	// Development aid only: serve the dashboard assets from disk instead of the embedded copy.
	if dir := os.Getenv("EE_WEB_STATIC_DIR"); dir != "" {
		sub = os.DirFS(dir)
		s.Log.Warn("serving dashboard assets from disk (development mode)", "dir", dir)
	}
	files := http.FileServer(http.FS(sub))
	mux.Handle("/static/", http.StripPrefix("/static/", files))
	mux.HandleFunc("/healthz", s.health)
	mux.HandleFunc("/login", s.login)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/minimal":
			serveFile(w, r, sub, "minimal.html") // landing page: the minimal view
		case "/classic", "/classic/", "/index.html":
			serveFile(w, r, sub, "index.html") // the detailed dashboard
		case "/methodology":
			serveFile(w, r, sub, "methodology.html")
		default:
			http.NotFound(w, r)
		}
	})
	api := func(path, minRole string, h func(*http.Request, *metrics.Dataset) (any, error)) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if rank(roleOf(r)) < rank(minRole) {
				fail(w, http.StatusForbidden, "this view needs the "+minRole+" role")
				return
			}
			ds, err := s.dataset(r.Context())
			if err != nil {
				if errors.Is(err, metrics.ErrNoPublishedRun) {
					fail(w, http.StatusServiceUnavailable, err.Error())
					return
				}
				s.Log.Error("dataset load failed", "error", err)
				fail(w, http.StatusInternalServerError, "could not load the published metrics")
				return
			}
			out, err := h(r, ds)
			if err != nil {
				var fe *forbidden
				if errors.As(err, &fe) {
					fail(w, http.StatusForbidden, fe.msg)
					return
				}
				fail(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, out)
		})
	}
	api("/api/meta", RoleViewer, s.apiMeta)
	api("/api/tree", RoleViewer, s.apiTree)
	api("/api/scope", RoleViewer, s.apiScope)
	api("/api/month", RoleViewer, s.apiMonth)
	api("/api/initiatives", RoleViewer, s.apiInitiatives)
	api("/api/bugs", RoleViewer, s.apiBugs)
	api("/api/coverage", RoleViewer, s.apiCoverage)
	api("/api/branches", RoleViewer, s.apiBranches)
	api("/api/prs", RolePeople, s.apiPRs)
	api("/api/pr-detail", RolePeople, s.apiPRDetail)
	api("/api/outside", RoleAdmin, s.apiOutside)
	mux.HandleFunc("/export.csv", s.exportCSV)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		securityHeaders(w)
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !(r.Method == http.MethodPost && r.URL.Path == "/login") {
			w.Header().Set("Allow", "GET, HEAD")
			fail(w, http.StatusMethodNotAllowed, "read-only service")
			return
		}
		if r.URL.Path == "/healthz" || r.URL.Path == "/login" {
			mux.ServeHTTP(w, r)
			return
		}
		role := s.authenticate(r)
		if role == "" {
			if s.Cfg.Web.AuthMode == "none" {
				fail(w, http.StatusForbidden, "unauthenticated mode only serves loopback requests")
				return
			}
			if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/export.csv" {
				w.Header().Set("WWW-Authenticate", `Bearer realm="engineering-analytics"`)
				fail(w, http.StatusUnauthorized, "authentication required")
				return
			}
			if !strings.HasPrefix(r.URL.Path, "/static/") {
				http.Redirect(w, r, "/login", http.StatusSeeOther)
				return
			}
		}
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), roleKey, role)))
	})
}

func serveFile(w http.ResponseWriter, r *http.Request, fsys fs.FS, name string) {
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

const loginPage = `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sign in · Engineering activity analytics</title><script src="/static/theme.js"></script><link rel="stylesheet" href="/static/app.css"><link rel="stylesheet" href="/static/theme.css"></head>
<body class="login"><main><h1>Engineering activity analytics</h1>
<form method="post" action="/login"><label for="token">Access token</label>
<input id="token" name="token" type="password" autocomplete="off" required>
<button type="submit">Sign in</button></form><p class="muted">%s</p></main></body></html>`

// login exchanges a token for an HttpOnly cookie (token mode only).
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Web.AuthMode != "token" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		fmt.Fprintf(w, loginPage, "")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	token := strings.TrimSpace(r.FormValue("token"))
	sum := sha256.Sum256([]byte(token))
	ok := false
	for k := range s.tokens {
		if subtle.ConstantTimeCompare(k[:], sum[:]) == 1 {
			ok = true
		}
	}
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, loginPage, "That token is not valid.")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "ee_token", Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"), MaxAge: 8 * 3600})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// health reports freshness without exposing any metric. A missing or stale run answers 503.
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	type health struct {
		Status      string     `json:"status"`
		RunID       int64      `json:"metric_run,omitempty"`
		Cutoff      *time.Time `json:"cutoff,omitempty"`
		AgeHours    float64    `json:"age_hours,omitempty"`
		Detail      string     `json:"detail,omitempty"`
		Published   *time.Time `json:"published_at,omitempty"`
		DataThrough *time.Time `json:"data_through,omitempty"` // oldest successful incremental cutoff across scopes
	}
	var id int64
	var cutoff, published time.Time
	err := s.Store.Pool.QueryRow(r.Context(), `SELECT id, cutoff, published_at FROM metric_run WHERE status = 'PUBLISHED'`).Scan(&id, &cutoff, &published)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, health{Status: "no-data", Detail: "no published metric run"})
		return
	}
	// Freshness is judged on the sources: the OLDEST incremental checkpoint (the last successful cutoff of the scope
	// that is furthest behind). Recomputing metrics or repairing an old window does not make stale data fresh.
	// Checkpoints of retired scopes (repository deleted, disabled or excluded; search no longer configured) are left
	// out: nothing will ever refresh them. Without any live checkpoint (demo data, first probe) the metric cutoff is used.
	through := cutoff
	var oldest *time.Time
	if err := s.Store.Pool.QueryRow(r.Context(), `SELECT min(high_water) FROM checkpoint WHERE retired_at IS NULL`).Scan(&oldest); err == nil && oldest != nil {
		through = *oldest
	}
	through = through.UTC()
	cutoff = cutoff.UTC()
	age := time.Since(through).Hours()
	h := health{Status: "ok", RunID: id, Cutoff: &cutoff, Published: &published, DataThrough: &through, AgeHours: float64(int(age*10)) / 10}
	status := http.StatusOK
	// Weekly schedule: more than nine days without a successful refresh of some scope means a sync was missed.
	if age > 9*24 {
		h.Status, h.Detail = "stale", "at least one source scope has not been refreshed within the weekly schedule"
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, h)
}

type forbidden struct{ msg string }

func (f *forbidden) Error() string { return f.msg }

func deny(msg string) error { return &forbidden{msg: msg} }

func (s *Server) minGroup() int {
	if s.Cfg.Web.MinGroupSize > 0 {
		return s.Cfg.Web.MinGroupSize
	}
	return 5
}

func parseFilter(r *http.Request, ds *metrics.Dataset) (metrics.Filter, error) {
	q := r.URL.Query()
	var repos []int64
	for _, part := range strings.Split(q.Get("repos"), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return metrics.Filter{}, fmt.Errorf("repos must be a comma-separated list of repository ids")
		}
		repos = append(repos, id)
	}
	return ds.NewFilter(q.Get("from"), q.Get("to"), repos)
}

func parseNode(r *http.Request) (int64, bool, error) {
	q := r.URL.Query()
	var id int64
	if v := q.Get("node"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return 0, false, fmt.Errorf("node must be a person id")
		}
		id = n
	}
	mode := q.Get("mode")
	if mode != "" && mode != "self" && mode != "subtree" {
		return 0, false, fmt.Errorf("mode must be self or subtree")
	}
	return id, mode == "self", nil
}

type metaResponse struct {
	metrics.MetaView
	Role         string `json:"role"`
	MinGroupSize int    `json:"min_group_size"`
	AuthMode     string `json:"auth_mode"`
}

func (s *Server) apiMeta(r *http.Request, ds *metrics.Dataset) (any, error) {
	return metaResponse{MetaView: ds.Meta(), Role: roleOf(r), MinGroupSize: s.minGroup(), AuthMode: s.Cfg.Web.AuthMode}, nil
}

func (s *Server) apiTree(r *http.Request, ds *metrics.Dataset) (any, error) {
	f, err := parseFilter(r, ds)
	if err != nil {
		return nil, err
	}
	tree := ds.Tree(f)
	if rank(roleOf(r)) < rank(RolePeople) {
		// Names and titles form the navigation tree; per-person and small-group rates are employee-level data. For the
		// groups a viewer may open, the rate is shown without its denominator so that totals cannot be reconstructed.
		for i := range tree {
			if n := ds.People[tree[i].ID]; n == nil || !s.viewerMay(ds, n) {
				tree[i].NetPerPM = metrics.Num{NA: "restricted: needs the people role"}
			} else {
				tree[i].NetPerPM.N = 0
			}
			tree[i].Activity = "restricted"
		}
	}
	return tree, nil
}

// groupSize is the number of people whose work a subtree aggregate covers.
func groupSize(n *metrics.PersonNode) int {
	if n.InTotals {
		return n.Descendants + 1
	}
	return n.Descendants
}

// withheldReports returns the direct reports of a manager whose subtree aggregates the viewer role must not see:
// groups below the minimum size and — complementary suppression — as many of the smallest remaining groups as it
// takes for the withheld rows (including the manager's own work) to cover at least the minimum number of people.
// Without it a viewer could subtract the visible rows from the total and obtain an individual's numbers.
func (s *Server) withheldReports(p *metrics.PersonNode) map[int64]bool {
	limit := s.minGroup()
	withheld := map[int64]bool{}
	people := 0
	if p.InTotals {
		people = 1 // the manager's own work is always withheld
	}
	type kid struct {
		id   int64
		size int
	}
	var visible []kid
	for _, c := range p.Children {
		if size := groupSize(c); size < limit {
			withheld[c.ID] = true
			people += size
		} else {
			visible = append(visible, kid{c.ID, size})
		}
	}
	sort.Slice(visible, func(i, j int) bool {
		if visible[i].size != visible[j].size {
			return visible[i].size < visible[j].size
		}
		return visible[i].id < visible[j].id
	})
	for people > 0 && people < limit && len(visible) > 0 {
		withheld[visible[0].id] = true
		people += visible[0].size
		visible = visible[1:]
	}
	return withheld
}

// viewerMay reports whether the viewer role may see the subtree aggregate of a node.
func (s *Server) viewerMay(ds *metrics.Dataset, n *metrics.PersonNode) bool {
	if len(n.Children) == 0 || groupSize(n) < s.minGroup() {
		return false
	}
	if n.ManagerID != nil {
		if m := ds.People[*n.ManagerID]; m != nil && s.withheldReports(m)[n.ID] {
			return false
		}
	}
	return true
}

// tooFew reports an aggregate produced by so few people that it would describe individuals.
func (s *Server) tooFew(a *metrics.Agg) bool {
	return a != nil && a.Contributors > 0 && a.Contributors < s.minGroup()
}

// guardScope applies the employee-level access rules to a selection.
func (s *Server) guardScope(r *http.Request, ds *metrics.Dataset, node int64, self bool) error {
	if rank(roleOf(r)) >= rank(RolePeople) {
		return nil
	}
	n, err := ds.Node(node)
	if err != nil {
		return err
	}
	if self || len(n.Children) == 0 {
		return deny("individual views need the people role")
	}
	if groupSize(n) < s.minGroup() {
		return deny(fmt.Sprintf("groups smaller than %d people need the people role", s.minGroup()))
	}
	if !s.viewerMay(ds, n) {
		return deny("this group is withheld so that smaller groups cannot be derived by subtraction; it needs the people role")
	}
	return nil
}

// redactTeam hides rows that would single out an individual or a small group for the viewer role.
func (s *Server) redactTeam(r *http.Request, ds *metrics.Dataset, parent int64, rows []metrics.ChildRow) {
	if rank(roleOf(r)) >= rank(RolePeople) {
		return
	}
	p, err := ds.Node(parent)
	if err != nil {
		return
	}
	withheld := s.withheldReports(p)
	for i := range rows {
		row := &rows[i]
		switch {
		case row.Kind == "total":
			continue
		case row.Kind == "own" && !p.InTotals:
			continue // the excluded root has no own row to protect
		case row.Kind == "own" || row.Node == nil || withheld[row.Node.ID] || s.tooFew(row.Agg):
			row.Agg = nil
			row.State = "restricted"
		}
	}
}

// redactScope applies the viewer rules inside an allowed selection: months, repositories and team rows produced
// by fewer contributors than the minimum group size are withheld, and so is the whole selection when its total is.
func (s *Server) redactScope(r *http.Request, ds *metrics.Dataset, v *metrics.ScopeView, f metrics.Filter) error {
	if rank(roleOf(r)) >= rank(RolePeople) {
		return nil
	}
	if s.tooFew(v.Summary) {
		return deny(fmt.Sprintf("fewer than %d people contributed to this selection; it needs the people role", s.minGroup()))
	}
	n, err := ds.Node(v.Node.ID)
	if err != nil {
		return err
	}
	scope := ds.SubtreeScope(n, true)
	// Months: withhold every month produced by too few people and, because the period total stays visible, widen the
	// withheld set until the months in it were TOGETHER produced by enough different people (otherwise
	// "total − visible months" would describe individuals).
	withheld := map[int]bool{}
	for i := range v.Monthly {
		if s.tooFew(v.Monthly[i].Agg) {
			withheld[i] = true
		}
	}
	for len(withheld) > 0 {
		abs := map[int]bool{}
		for i := range withheld {
			abs[f.From+i] = true
		}
		if c := ds.Contributors(scope, f, abs, nil); c == 0 || c >= s.minGroup() {
			break
		}
		next := -1
		for i := range v.Monthly {
			if m := v.Monthly[i]; !withheld[i] && m.Agg != nil && m.Contributors > 0 && (next < 0 || m.Contributors < v.Monthly[next].Contributors) {
				next = i
			}
		}
		if next < 0 {
			break
		}
		withheld[next] = true
	}
	for i := range withheld {
		v.Monthly[i].Agg, v.Monthly[i].Restricted = nil, true
	}
	s.redactRepos(ds, scope, f, v.Repos)
	s.redactTeam(r, ds, v.Node.ID, v.Team)
	return nil
}

// redactRepos withholds repository rows the same way: rows produced by too few people, widened until the withheld
// rows together were produced by enough different people.
func (s *Server) redactRepos(ds *metrics.Dataset, scope metrics.Scope, f metrics.Filter, rows []metrics.RepoRow) {
	withheld := map[int]bool{}
	for i := range rows {
		if c := rows[i].Contributors; c > 0 && c < s.minGroup() {
			withheld[i] = true
		}
	}
	for len(withheld) > 0 {
		ids := map[int64]bool{}
		for i := range withheld {
			ids[rows[i].RepoID] = true
		}
		if c := ds.Contributors(scope, f, nil, ids); c == 0 || c >= s.minGroup() {
			break
		}
		next := -1
		for i := range rows {
			if !withheld[i] && rows[i].Contributors > 0 && (next < 0 || rows[i].Contributors < rows[next].Contributors) {
				next = i
			}
		}
		if next < 0 {
			break
		}
		withheld[next] = true
	}
	for i := range withheld {
		rows[i] = metrics.RepoRow{RepoID: rows[i].RepoID, Name: rows[i].Name, Restricted: true, Quality: rows[i].Quality,
			DefaultRef: rows[i].DefaultRef, ContribRef: rows[i].ContribRef, Inference: rows[i].Inference,
			ChurnSharePct: metrics.Num{NA: "restricted"}, LOCCoverage: metrics.Num{NA: "restricted"}}
	}
}

func (s *Server) apiScope(r *http.Request, ds *metrics.Dataset) (any, error) {
	node, self, err := parseNode(r)
	if err != nil {
		return nil, err
	}
	if err := s.guardScope(r, ds, node, self); err != nil {
		return nil, err
	}
	f, err := parseFilter(r, ds)
	if err != nil {
		return nil, err
	}
	v, err := ds.Scope(node, self, f)
	if err != nil {
		return nil, err
	}
	if err := s.redactScope(r, ds, v, f); err != nil {
		return nil, err
	}
	return v, nil
}

func (s *Server) apiMonth(r *http.Request, ds *metrics.Dataset) (any, error) {
	node, self, err := parseNode(r)
	if err != nil {
		return nil, err
	}
	if err := s.guardScope(r, ds, node, self); err != nil {
		return nil, err
	}
	f, err := parseFilter(r, ds)
	if err != nil {
		return nil, err
	}
	v, err := ds.Month(node, self, r.URL.Query().Get("month"), f)
	if err != nil {
		return nil, err
	}
	if rank(roleOf(r)) < rank(RolePeople) {
		for _, row := range v.Team {
			if row.Kind == "total" && s.tooFew(row.Agg) {
				return nil, deny(fmt.Sprintf("fewer than %d people contributed in this month; it needs the people role", s.minGroup()))
			}
		}
		if n, nerr := ds.Node(v.Node.ID); nerr == nil {
			if mf, ferr := ds.NewFilter(v.Month, v.Month, nil); ferr == nil {
				mf.Repos = f.Repos
				s.redactRepos(ds, ds.SubtreeScope(n, true), mf, v.Repos)
			}
		}
	}
	s.redactTeam(r, ds, v.Node.ID, v.Team)
	return v, nil
}

func (s *Server) apiInitiatives(r *http.Request, ds *metrics.Dataset) (any, error) {
	f, err := parseFilter(r, ds)
	if err != nil {
		return nil, err
	}
	return ds.Initiatives(f), nil
}

func (s *Server) apiBugs(r *http.Request, ds *metrics.Dataset) (any, error) {
	limit := 500
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 5000 {
			return nil, fmt.Errorf("limit must be between 1 and 5000")
		}
		limit = n
	}
	rows, total, err := ds.BugList(r.URL.Query().Get("scope"), limit)
	if err != nil {
		return nil, err
	}
	return map[string]any{"rows": rows, "total": total, "limit": limit}, nil
}

func (s *Server) apiCoverage(r *http.Request, ds *metrics.Dataset) (any, error) {
	return ds.Coverage(r.URL.Query().Get("all") == "1"), nil
}

func (s *Server) apiBranches(r *http.Request, ds *metrics.Dataset) (any, error) {
	return ds.Branches(), nil
}

func (s *Server) apiPRs(r *http.Request, ds *metrics.Dataset) (any, error) {
	node, _, err := parseNode(r)
	if err != nil {
		return nil, err
	}
	f, err := parseFilter(r, ds)
	if err != nil {
		return nil, err
	}
	outside := r.URL.Query().Get("membership") == "outside"
	if outside && rank(roleOf(r)) < rank(RoleAdmin) {
		return nil, deny("the outside / unmatched contributor view needs the admin role")
	}
	return ds.PRContributions(node, f, outside)
}

func (s *Server) apiPRDetail(r *http.Request, ds *metrics.Dataset) (any, error) {
	f, err := parseFilter(r, ds)
	if err != nil {
		return nil, err
	}
	actor := r.URL.Query().Get("actor")
	if !strings.HasPrefix(actor, "p:") && rank(roleOf(r)) < rank(RoleAdmin) {
		return nil, deny("details of outside / unmatched contributors need the admin role")
	}
	rows, err := ds.PRDetails(actor, f)
	if err != nil {
		return nil, err
	}
	return map[string]any{"rows": rows, "basis": metrics.PRBasis}, nil
}

func (s *Server) apiOutside(r *http.Request, ds *metrics.Dataset) (any, error) {
	f, err := parseFilter(r, ds)
	if err != nil {
		return nil, err
	}
	return ds.Outside(f), nil
}

// Serve listens on the configured address until ctx is cancelled.
func (s *Server) Serve(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.Cfg.Web.Listen)
	if err != nil {
		return fmt.Errorf("web: listen on %s: %w", s.Cfg.Web.Listen, err)
	}
	return s.ServeOn(ctx, ln)
}

// ServeOn serves on an existing listener (HTTPS when web.tls_cert_file/tls_key_file are set) until ctx ends.
func (s *Server) ServeOn(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 120 * time.Second, IdleTimeout: 120 * time.Second, MaxHeaderBytes: 64 << 10}
	scheme := "http"
	if s.Cfg.Web.TLSCertFile != "" {
		cert, err := tls.LoadX509KeyPair(s.Cfg.Web.TLSCertFile, s.Cfg.Web.TLSKeyFile)
		if err != nil {
			_ = ln.Close()
			return fmt.Errorf("web: load TLS certificate: %w", err)
		}
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
		ln = tls.NewListener(ln, srv.TLSConfig)
		scheme = "https"
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	s.Log.Info("dashboard listening", "address", scheme+"://"+ln.Addr().String(), "auth", s.Cfg.Web.AuthMode)
	if s.Cfg.Web.AuthMode == "open" {
		s.Log.Warn("dashboard is OPEN: no authentication; everyone who can reach it sees everything",
			"role", s.Cfg.Web.LocalRole, "address", ln.Addr().String(), "approval", s.Cfg.Web.OpenAccessApproval)
	}
	select {
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
