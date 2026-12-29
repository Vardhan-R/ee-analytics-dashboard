package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ee-analytics/internal/httpx"
)

const testToken = "graph-test-bearer-token-0001"

// fakeGraph is an in-memory Microsoft Graph: /v1.0/users/{id-or-UPN} and
// /v1.0/users/{id}/directReports with $top paging and absolute next links.
type fakeGraph struct {
	srv *httptest.Server

	mu       sync.Mutex
	objects  map[string]map[string]any // object id → JSON object
	reports  map[string][]string       // manager id → ids in server order
	status   map[string]int            // path below /v1.0/users/ (e.g. "x/directReports") → forced status
	nextLink map[string]string         // manager id → next link forced onto the first page
	paths    []string                  // escaped path of every request received
	jitter   atomic.Bool               // vary response latency to shuffle completion order
	seq      atomic.Int64
}

func newFakeGraph(t *testing.T) *fakeGraph {
	t.Helper()
	f := &fakeGraph{
		objects: map[string]map[string]any{}, reports: map[string][]string{},
		status: map[string]int{}, nextLink: map[string]string{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// user adds a user and appends it to the direct reports of manager ("" for none).
func (f *fakeGraph) user(id, manager string) {
	f.object(manager, map[string]any{
		"@odata.type": "#microsoft.graph.user", "id": id, "displayName": "Person " + id, "jobTitle": nil,
		"mail": id + "@example.com", "userPrincipalName": id + "@example.com", "accountEnabled": true, "userType": "Member",
	})
}

func (f *fakeGraph) object(manager string, obj map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := obj["id"].(string)
	f.objects[id] = obj
	if manager != "" {
		f.reports[manager] = append(f.reports[manager], id)
	}
}

// edge lists an existing object under one more manager.
func (f *fakeGraph) edge(manager, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports[manager] = append(f.reports[manager], id)
}

// move re-parents a user, as a reorganisation between two scrapes would.
func (f *fakeGraph) move(id, from, to string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kept := f.reports[from][:0:0]
	for _, r := range f.reports[from] {
		if r != id {
			kept = append(kept, r)
		}
	}
	f.reports[from], f.reports[to] = kept, append(f.reports[to], id)
}

func (f *fakeGraph) set(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }

func (f *fakeGraph) requests() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.paths) }

func (f *fakeGraph) path(i int) string { f.mu.Lock(); defer f.mu.Unlock(); return f.paths[i] }

func (f *fakeGraph) serve(w http.ResponseWriter, r *http.Request) {
	if f.jitter.Load() {
		time.Sleep(time.Duration(f.seq.Add(1)*7919%5) * 300 * time.Microsecond)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = append(f.paths, r.URL.EscapedPath())
	fail := func(status int, code string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":{"code":%q,"message":"synthetic failure","innerError":{"request-id":"r-1"}}}`, code)
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/v1.0/users/")
	switch {
	case r.Method != http.MethodGet:
		fail(http.StatusMethodNotAllowed, "Request_BadRequest")
		return
	case r.Header.Get("Authorization") != "Bearer "+testToken:
		fail(http.StatusUnauthorized, "InvalidAuthenticationToken")
		return
	case !ok:
		fail(http.StatusBadRequest, "BadRequest")
		return
	}
	id, tail, _ := strings.Cut(rest, "/")
	obj := f.objects[id]
	for _, o := range f.objects { // a user is also addressable by UPN
		if upn, _ := o["userPrincipalName"].(string); upn != "" && strings.EqualFold(upn, id) {
			obj = o
		}
	}
	q := r.URL.Query()
	var body any
	switch {
	case f.status[rest] != 0:
		fail(f.status[rest], map[int]string{401: "InvalidAuthenticationToken", 403: "Authorization_RequestDenied", 404: "Request_ResourceNotFound"}[f.status[rest]])
		return
	case obj == nil:
		fail(http.StatusNotFound, "Request_ResourceNotFound")
		return
	case q.Get("$select") != userSelect:
		fail(http.StatusBadRequest, "MissingSelect")
		return
	case tail == "":
		body = obj
	case tail == "directReports":
		top, _ := strconv.Atoi(q.Get("$top"))
		skip, _ := strconv.Atoi(q.Get("$skiptoken"))
		ids := f.reports[id]
		if top <= 0 || skip > len(ids) {
			fail(http.StatusBadRequest, "BadPaging")
			return
		}
		end := min(skip+top, len(ids))
		value := []any{}
		for _, rid := range ids[skip:end] {
			value = append(value, f.objects[rid])
		}
		page := map[string]any{"@odata.context": "https://graph.microsoft.com/v1.0/$metadata#directoryObjects", "value": value}
		if end < len(ids) {
			page["@odata.nextLink"] = fmt.Sprintf("%s%s?$select=%s&$top=%d&$skiptoken=%d", f.srv.URL, r.URL.EscapedPath(), userSelect, top, end)
		}
		if forced := f.nextLink[id]; forced != "" && skip == 0 {
			page["@odata.nextLink"] = forced
		}
		body = page
	default:
		fail(http.StatusBadRequest, "BadRequest")
		return
	}
	w.Header().Set("Content-Type", "application/json;odata.metadata=minimal")
	json.NewEncoder(w).Encode(body)
}

// client builds a Graph client whose allowlist is exactly the fake's origin.
func (f *fakeGraph) client(t *testing.T, pageSize int) *Client {
	t.Helper()
	base := f.srv.URL + "/v1.0"
	hosts, err := AllowedHosts(base)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := httpx.New(httpx.Options{
		Name: "graph", AllowedHosts: hosts, AllowInsecureLocal: true, RatePerSecond: 1e6, MaxConcurrent: 8, MaxRetries: -1,
		Auth: httpx.AuthorizerFunc(func(_ context.Context, r *http.Request) error {
			r.Header.Set("Authorization", "Bearer "+testToken)
			return nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{HTTP: hc, BaseURL: base + "/", PageSize: pageSize})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAllowedHostsAndNew(t *testing.T) {
	for base, want := range map[string]string{
		"":                                      "graph.microsoft.com",
		"https://graph.microsoft.com/v1.0":      "graph.microsoft.com",
		"https://Graph.Microsoft.com:443/beta/": "graph.microsoft.com",
		"https://graph.microsoft.us/v1.0":       "graph.microsoft.us",
		"http://127.0.0.1:8081/v1.0":            "127.0.0.1:8081",
	} {
		got, err := AllowedHosts(base)
		if err != nil || !reflect.DeepEqual(got, []string{want}) {
			t.Errorf("AllowedHosts(%q) = %v, %v; want [%s]", base, got, err, want)
		}
	}
	for _, bad := range []string{"graph.microsoft.com/v1.0", "ftp://graph.microsoft.com", "https://user:pw@graph.microsoft.com/v1.0", "https://graph.microsoft.com/v1.0?x=1", "://"} {
		if got, err := AllowedHosts(bad); err == nil {
			t.Errorf("AllowedHosts(%q) = %v, want an error", bad, got)
		}
	}

	hc, err := httpx.New(httpx.Options{AllowedHosts: []string{"graph.microsoft.com"}})
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{HTTP: hc})
	if err != nil || c.base != "https://graph.microsoft.com/v1.0" || c.top != 999 {
		t.Fatalf("defaults: %+v, %v", c, err)
	}
	if _, err := New(Options{}); err == nil {
		t.Fatal("a nil HTTP client must be rejected")
	}
	if _, err := New(Options{HTTP: hc, BaseURL: "https://graph.example.net/v1.0"}); err == nil {
		t.Fatal("a base URL outside the client's allowlist must be rejected at construction")
	}
}

func TestGetUserByUPN(t *testing.T) {
	f := newFakeGraph(t)
	f.object("", map[string]any{
		"@odata.context": "https://graph.microsoft.com/v1.0/$metadata#users(id,displayName)/$entity",
		"id":             "11111111-1111-1111-1111-111111111111", "displayName": "Example Person", "jobTitle": "Executive Vice President",
		"mail": nil, "userPrincipalName": "first.o'last@example.com", "accountEnabled": false, "userType": "Member",
	})
	c := f.client(t, 0)
	u, err := c.GetUser(context.Background(), " first.o'last@example.com ")
	if err != nil {
		t.Fatal(err)
	}
	disabled := false
	want := &User{
		ID: "11111111-1111-1111-1111-111111111111", DisplayName: "Example Person", JobTitle: "Executive Vice President",
		UPN: "first.o'last@example.com", UserType: "Member", AccountEnabled: &disabled,
	}
	if !reflect.DeepEqual(u, want) {
		t.Fatalf("user = %+v", u)
	}
	// One path segment on the wire: '@' is a legal path character, the quote is percent-encoded.
	if got := f.path(0); got != "/v1.0/users/first.o%27last@example.com" {
		t.Fatalf("request path = %q", got)
	}

	// By object id; accountEnabled absent stays nil.
	f.object("", map[string]any{"id": "22222222-2222-2222-2222-222222222222", "userPrincipalName": "second@example.com"})
	u, err = c.GetUser(context.Background(), "22222222-2222-2222-2222-222222222222")
	if err != nil || u.UPN != "second@example.com" || u.AccountEnabled != nil {
		t.Fatalf("user = %+v, %v", u, err)
	}
}

func TestGetUserErrors(t *testing.T) {
	f := newFakeGraph(t)
	f.set(func() { f.status["locked@example.com"] = http.StatusForbidden })
	c := f.client(t, 0)

	_, err := c.GetUser(context.Background(), "nobody@example.com")
	if !errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden) || !httpx.IsNotFound(err) {
		t.Fatalf("404: got %v", err)
	}
	_, err = c.GetUser(context.Background(), "locked@example.com")
	if !errors.Is(err, ErrForbidden) || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "Authorization_RequestDenied") {
		t.Fatalf("403: got %v", err)
	}

	// Identifiers that would change the request path never reach the network.
	before := f.requests()
	for _, bad := range []string{"", "  ", "a/b", "../users", "x?$expand=manager", "guest#EXT#@example.com", "..", ".", `a\b`, "a\nb"} {
		if _, err := c.GetUser(context.Background(), bad); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("GetUser(%q): want a validation error, got %v", bad, err)
		}
		if err := c.DirectReports(context.Background(), bad, func([]DirectReport) error { return nil }); err == nil {
			t.Errorf("DirectReports(%q): want a validation error", bad)
		}
	}
	if f.requests() != before {
		t.Fatalf("invalid identifiers caused %d request(s)", f.requests()-before)
	}
}

// A 401 (expired or invalid token) is not "insufficient privileges".
func TestUnauthorizedIsNotForbidden(t *testing.T) {
	f := newFakeGraph(t)
	f.user("root", "")
	hosts, _ := AllowedHosts(f.srv.URL)
	hc, err := httpx.New(httpx.Options{Name: "graph", AllowedHosts: hosts, AllowInsecureLocal: true, RatePerSecond: 1e6, MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{HTTP: hc, BaseURL: f.srv.URL + "/v1.0"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.GetUser(context.Background(), "root")
	if err == nil || errors.Is(err, ErrForbidden) || errors.Is(err, ErrNotFound) || !httpx.IsAuth(err) {
		t.Fatalf("401: got %v", err)
	}
}

func TestDirectReportsPaging(t *testing.T) {
	f := newFakeGraph(t)
	f.user("mgr", "")
	for _, id := range []string{"r1", "r2", "r3", "r4"} {
		f.user(id, "mgr")
	}
	f.object("mgr", map[string]any{"@odata.type": "#microsoft.graph.orgContact", "id": "contact-1", "displayName": "External Contact", "mail": "contact@example.net"})
	f.set(func() { delete(f.objects["r2"], "accountEnabled"); f.objects["r3"]["accountEnabled"] = false })
	c := f.client(t, 2)

	var pages [][]DirectReport
	err := c.DirectReports(context.Background(), "mgr", func(page []DirectReport) error {
		pages = append(pages, page)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 3 || len(pages[0]) != 2 || len(pages[1]) != 2 || len(pages[2]) != 1 {
		t.Fatalf("want pages of 2+2+1, got %d pages: %+v", len(pages), pages)
	}
	var ids []string
	for _, p := range pages {
		for _, r := range p {
			ids = append(ids, r.ID)
		}
	}
	if got := strings.Join(ids, ","); got != "r1,r2,r3,r4,contact-1" {
		t.Fatalf("server order not preserved: %s", got)
	}
	r1, r2, r3, contact := pages[0][0], pages[0][1], pages[1][0], pages[2][0]
	if r1.ODataType != "#microsoft.graph.user" || r1.UPN != "r1@example.com" || r1.Mail != "r1@example.com" || r1.JobTitle != "" ||
		r1.UserType != "Member" || r1.AccountEnabled == nil || !*r1.AccountEnabled {
		t.Fatalf("r1 = %+v", r1)
	}
	if r2.AccountEnabled != nil || r3.AccountEnabled == nil || *r3.AccountEnabled {
		t.Fatalf("accountEnabled: r2=%v r3=%v", r2.AccountEnabled, r3.AccountEnabled)
	}
	if contact.ODataType != "#microsoft.graph.orgContact" || contact.ID != "contact-1" || contact.UPN != "" {
		t.Fatalf("contact = %+v", contact)
	}
	if n := f.requests(); n != 3 {
		t.Fatalf("want 3 page requests, got %d", n)
	}

	// An error from the callback stops the paging.
	stop := errors.New("stop")
	calls := 0
	if err := c.DirectReports(context.Background(), "mgr", func([]DirectReport) error { calls++; return stop }); !errors.Is(err, stop) || calls != 1 {
		t.Fatalf("callback error: %v after %d calls", err, calls)
	}
	// No reports: no page is delivered.
	if err := c.DirectReports(context.Background(), "r1", func([]DirectReport) error { t.Error("unexpected page"); return nil }); err != nil {
		t.Fatal(err)
	}
	// 403 and 404 are classified.
	f.set(func() {
		f.status["r2/directReports"], f.status["r3/directReports"] = http.StatusForbidden, http.StatusNotFound
	})
	if err := c.DirectReports(context.Background(), "r2", func([]DirectReport) error { return nil }); !errors.Is(err, ErrForbidden) {
		t.Fatalf("403: got %v", err)
	}
	if err := c.DirectReports(context.Background(), "r3", func([]DirectReport) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Fatalf("404: got %v", err)
	}
}

func TestDirectReportsRefusesForeignNextLink(t *testing.T) {
	var foreignHits atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"value":[{"@odata.type":"#microsoft.graph.user","id":"injected"}]}`))
	}))
	defer foreign.Close()

	for _, link := range []string{
		foreign.URL + "/v1.0/users/mgr/directReports?$skiptoken=1", // same loopback address, different port
		"https://graph.example.net/v1.0/users/mgr/directReports?$skiptoken=1",
		"https://attacker@" + "graph.example.net/v1.0/users/mgr/directReports",
		"/v1.0/users/mgr/directReports?$skiptoken=1", // relative: no origin to trust
	} {
		f := newFakeGraph(t)
		f.user("mgr", "")
		f.user("r1", "mgr")
		f.set(func() { f.nextLink["mgr"] = link })
		c := f.client(t, 5)
		var got []string
		err := c.DirectReports(context.Background(), "mgr", func(page []DirectReport) error {
			for _, r := range page {
				got = append(got, r.ID)
			}
			return nil
		})
		if !errors.Is(err, httpx.ErrHostNotAllowed) {
			t.Fatalf("%s: want ErrHostNotAllowed, got %v", link, err)
		}
		if strings.Join(got, ",") != "r1" {
			t.Fatalf("%s: only the genuine first page may be delivered, got %v", link, got)
		}
		if f.requests() != 1 {
			t.Fatalf("%s: want exactly one request to the genuine server, got %d", link, f.requests())
		}
	}
	if n := foreignHits.Load(); n != 0 {
		t.Fatalf("%d request(s) reached the foreign server", n)
	}
}

func TestDirectReportsDetectsPagingLoop(t *testing.T) {
	f := newFakeGraph(t)
	f.user("mgr", "")
	f.user("r1", "mgr")
	c := f.client(t, 5)
	// The first page points at a second URL which, having skiptoken 0, points at itself again.
	f.set(func() {
		f.nextLink["mgr"] = f.srv.URL + "/v1.0/users/mgr/directReports?$select=" + userSelect + "&$top=5&$skiptoken=0"
	})
	err := c.DirectReports(context.Background(), "mgr", func([]DirectReport) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "paging loop") {
		t.Fatalf("want a paging-loop error, got %v", err)
	}
	if n := f.requests(); n != 2 {
		t.Fatalf("want the loop cut after 2 requests, got %d", n)
	}
}
