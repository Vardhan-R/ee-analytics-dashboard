package jira

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ee-analytics/internal/httpx"
)

// call is one request seen by a mock.
type call struct {
	Method, Path string
	Query        url.Values
	Body         map[string]any
}

type recorder struct {
	mu    sync.Mutex
	calls []call
}

// record stores the request and leaves its body readable for the handler.
func (r *recorder) record(req *http.Request) {
	c := call{Method: req.Method, Path: req.URL.Path, Query: req.URL.Query()}
	raw, _ := io.ReadAll(req.Body)
	req.Body = io.NopCloser(bytes.NewReader(raw))
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &c.Body)
	}
	r.mu.Lock()
	r.calls = append(r.calls, c)
	r.mu.Unlock()
}

func (r *recorder) all() []call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// to returns the calls to one path (any method).
func (r *recorder) to(path string) []call {
	var out []call
	for _, c := range r.all() {
		if c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func static(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, json.RawMessage(body)) }
}

func intParam(r *http.Request, name string) int {
	n, _ := strconv.Atoi(r.URL.Query().Get(name))
	return n
}

func jsonBody(r *http.Request) map[string]any {
	var m map[string]any
	_ = json.NewDecoder(r.Body).Decode(&m)
	return m
}

// window is a page of all that always encodes as a JSON array.
func window(all []any, start, n int) []any {
	start = min(start, len(all))
	return append([]any{}, all[start:min(start+n, len(all))]...)
}

func notFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, json.RawMessage(`{"errorMessages":["Issue does not exist or you do not have permission to see it."]}`))
}

// registerMeta serves the site metadata endpoints, which are identical on both deployments.
func registerMeta(mux *http.ServeMux, root string) {
	mux.HandleFunc("GET "+root+"/status", static(`[
		{"id":"1","name":"Open","statusCategory":{"id":2,"key":"new"}},
		{"id":"10020","name":"In Progress","statusCategory":{"id":4,"key":"indeterminate"},"scope":{"type":"PROJECT","project":{"id":"10050"}}},
		{"id":"10001","name":"Done","statusCategory":{"id":3,"key":"done"}}]`))
	mux.HandleFunc("GET "+root+"/project/{key}/statuses", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("key") != "ZOPD" {
			notFound(w)
			return
		}
		static(`[
			{"id":"10001","name":"Bug","subtask":false,"statuses":[
				{"id":"1","name":"Open","statusCategory":{"key":"new"}},
				{"id":"10001","name":"Done","statusCategory":{"key":"done"}}]},
			{"id":"10002","name":"Task","subtask":false,"statuses":[]}]`)(w, r)
	})
	mux.HandleFunc("GET "+root+"/resolution", static(`[{"id":"10000","name":"Done"},{"id":"10001","name":"Won't Do"}]`))
	mux.HandleFunc("GET "+root+"/issuetype", static(`[
		{"id":"10001","name":"Bug","subtask":false},
		{"id":"10003","name":"Sub-task","subtask":true,"scope":{"type":"PROJECT","project":{"id":"10050"}}}]`))
	mux.HandleFunc("GET "+root+"/field", static(`[
		{"id":"status","name":"Status","custom":false,"schema":{"type":"status","system":"status"}},
		{"id":"customfield_10118","name":"Teams","custom":true,"schema":{"type":"array","items":"option","custom":"com.atlassian.jira.plugin.system.customfieldtypes:multiselect","customId":10118}},
		{"id":"customfield_10648","name":"Root cause","custom":true,"schema":{"type":"option","custom":"com.atlassian.jira.plugin.system.customfieldtypes:select","customId":10648},"scope":{"type":"PROJECT","project":{"id":"10050"}}},
		{"id":"thumbnail","name":"Images","custom":false}]`))
}

// cloudMock imitates Jira Cloud (REST v3 only; the removed /rest/api/3/search is not served).
type cloudMock struct {
	recorder
	srv *httptest.Server

	down         atomic.Bool      // serverInfo answers 503
	issues       []any            // search results, in order
	tokenPrefix  string           // page tokens are tokenPrefix + offset
	expireTokens bool             // every page token is rejected with HTTP 400
	noIsLast     bool             // search omits isLast: only a missing token ends the paging
	tokenOnLast  bool             // search returns a token even with isLast: true
	changelogs   map[string][]any // per-issue endpoint, keyed by issue id or key
	phantom      int              // entries the per-issue changelog total claims but never delivers
	noTotal      bool             // paged GETs omit total, leaving isLast as the only stop signal
	bulk         map[string][]any // bulkfetch histories, keyed by issue id
	bulkPage     int              // histories per bulkfetch page
	bulkStray    map[string]any   // an issueChangeLogs element nobody asked for, added to every page
	projects     []any
}

func newCloudMock(t *testing.T) *cloudMock {
	t.Helper()
	m := &cloudMock{tokenPrefix: "tok-", changelogs: map[string][]any{}, bulk: map[string][]any{}, bulkPage: 1000}
	mux := http.NewServeMux()
	registerMeta(mux, apiV3)
	mux.HandleFunc("GET /rest/api/3/serverInfo", func(w http.ResponseWriter, _ *http.Request) {
		if m.down.Load() {
			writeJSON(w, http.StatusServiceUnavailable, json.RawMessage(`{}`))
			return
		}
		writeJSON(w, http.StatusOK, json.RawMessage(`{"baseUrl":"https://example.atlassian.net","version":"1001.0.0-SNAPSHOT","deploymentType":"Cloud","buildNumber":100280}`))
	})
	mux.HandleFunc("GET /rest/api/3/myself", static(`{"accountId":"5b10ac8d82e05b22cc7d4ef5","displayName":"Mia Krystof","timeZone":"America/New_York","active":true}`))
	mux.HandleFunc("POST /rest/api/3/search/jql", func(w http.ResponseWriter, r *http.Request) {
		body := jsonBody(r)
		if body["jql"] == "bad jql" {
			writeJSON(w, http.StatusBadRequest, json.RawMessage(`{"errorMessages":["Error in the JQL Query"]}`))
			return
		}
		off := 0
		if tok, _ := body["nextPageToken"].(string); tok != "" {
			if m.expireTokens || !strings.HasPrefix(tok, m.tokenPrefix) {
				writeJSON(w, http.StatusBadRequest, json.RawMessage(`{"errorMessages":["The provided next page token is invalid or expired."]}`))
				return
			}
			off, _ = strconv.Atoi(strings.TrimPrefix(tok, m.tokenPrefix))
		}
		n, _ := body["maxResults"].(float64)
		items := window(m.issues, off, int(n))
		last := off+len(items) >= len(m.issues)
		resp := map[string]any{"issues": items}
		if !m.noIsLast {
			resp["isLast"] = last
		}
		if !last || m.tokenOnLast {
			resp["nextPageToken"] = m.tokenPrefix + strconv.Itoa(off+len(items))
		}
		writeJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("POST /rest/api/3/search/approximate-count", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"count": len(m.issues)})
	})
	mux.HandleFunc("GET /rest/api/3/issue/{key}", func(w http.ResponseWriter, r *http.Request) {
		for _, is := range m.issues {
			var probe struct{ ID, Key string }
			if _ = json.Unmarshal(is.(json.RawMessage), &probe); r.PathValue("key") == probe.Key || r.PathValue("key") == probe.ID {
				writeJSON(w, http.StatusOK, is)
				return
			}
		}
		notFound(w)
	})
	mux.HandleFunc("GET /rest/api/3/issue/{key}/changelog", func(w http.ResponseWriter, r *http.Request) {
		all, ok := m.changelogs[r.PathValue("key")]
		if !ok {
			notFound(w)
			return
		}
		writeJSON(w, http.StatusOK, m.page(r, all, len(all)+m.phantom))
	})
	mux.HandleFunc("POST /rest/api/3/changelog/bulkfetch", func(w http.ResponseWriter, r *http.Request) {
		body := jsonBody(r)
		type entry struct {
			id      string
			history any
		}
		var flat []entry // every history of the requested issues, in request order
		for _, id := range body["issueIdsOrKeys"].([]any) {
			for _, h := range m.bulk[id.(string)] {
				flat = append(flat, entry{id.(string), h})
			}
		}
		off := 0
		if tok, _ := body["nextPageToken"].(string); tok != "" {
			off, _ = strconv.Atoi(strings.TrimPrefix(tok, "bulk-"))
		}
		end := min(off+m.bulkPage, len(flat))
		logs := []map[string]any{}
		for _, e := range flat[min(off, end):end] { // issues without history are simply absent
			if n := len(logs); n == 0 || logs[n-1]["issueId"] != e.id {
				logs = append(logs, map[string]any{"issueId": e.id, "changeHistories": []any{}})
			}
			last := logs[len(logs)-1]
			last["changeHistories"] = append(last["changeHistories"].([]any), e.history)
		}
		if m.bulkStray != nil {
			logs = append(logs, m.bulkStray)
		}
		resp := map[string]any{"issueChangeLogs": logs}
		if end < len(flat) {
			resp["nextPageToken"] = "bulk-" + strconv.Itoa(end)
		}
		writeJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("GET /rest/api/3/project/search", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, m.page(r, m.projects, len(m.projects)))
	})
	mux.HandleFunc("GET /rest/api/3/project/{key}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("key") != "ZOPD" {
			notFound(w)
			return
		}
		static(`{"id":"10000","key":"ZOPD","name":"Operations","projectTypeKey":"software","style":"classic","description":"not kept"}`)(w, r)
	})
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.record(r)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		m.srv.Close()
		for _, c := range m.all() {
			switch {
			case c.Path == "/rest/api/3/search":
				t.Errorf("Cloud: the removed %s %s was called", c.Method, c.Path)
			case !strings.HasPrefix(c.Path, apiV3+"/"):
				t.Errorf("Cloud: unexpected request outside REST v3: %s %s", c.Method, c.Path)
			case c.Method != http.MethodGet && !(c.Method == http.MethodPost && slices.Contains(ReadOnlyPOSTPaths(), c.Path)):
				t.Errorf("Cloud: non-read request %s %s", c.Method, c.Path)
			}
		}
	})
	return m
}

// page is the startAt-paged envelope of Cloud GET endpoints.
func (m *cloudMock) page(r *http.Request, all []any, total int) map[string]any {
	start, n := intParam(r, "startAt"), intParam(r, "maxResults")
	values := window(all, start, n)
	out := map[string]any{"startAt": start, "maxResults": n, "total": total, "isLast": start+len(values) >= total, "values": values}
	if m.noTotal {
		delete(out, "total")
	}
	return out
}

// dcMock imitates Jira Data Center / Server (REST v2 only, optionally below a context path).
type dcMock struct {
	recorder
	srv *httptest.Server

	deploymentType string           // "Server" or "DataCenter"
	issues         []any            // search results, in order
	changelogs     map[string][]any // keyed by issue id or key
	pagedChangelog int              // status of GET /issue/{id}/changelog: 200 (newer DC), 404, 405, or 0 for a 200 with a foreign body
	expandCap      int              // histories returned by ?expand=changelog
	projects       []any
}

func newDCMock(t *testing.T, contextPath string) *dcMock {
	t.Helper()
	m := &dcMock{deploymentType: "DataCenter", changelogs: map[string][]any{}, pagedChangelog: http.StatusNotFound, expandCap: 100}
	mux := http.NewServeMux()
	registerMeta(mux, apiV2)
	mux.HandleFunc("GET /rest/api/2/serverInfo", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"baseUrl": "https://jira.corp.example", "version": "9.12.4", "deploymentType": m.deploymentType})
	})
	mux.HandleFunc("GET /rest/api/2/myself", static(`{"key":"JIRAUSER10100","name":"jdoe","displayName":"Jo Doe","timeZone":"Europe/Berlin"}`))
	mux.HandleFunc("GET /rest/api/2/search", func(w http.ResponseWriter, r *http.Request) {
		start, n := intParam(r, "startAt"), intParam(r, "maxResults")
		if r.URL.Query().Get("jql") == "project = EMPTY" {
			writeJSON(w, http.StatusOK, map[string]any{"startAt": start, "maxResults": n, "total": 0, "issues": []any{}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"startAt": start, "maxResults": n, "total": len(m.issues), "issues": window(m.issues, start, n)})
	})
	mux.HandleFunc("GET /rest/api/2/issue/{key}/changelog", func(w http.ResponseWriter, r *http.Request) {
		if m.pagedChangelog == 0 {
			writeJSON(w, http.StatusOK, json.RawMessage(`{"message":"not the paged changelog you expected"}`))
			return
		}
		if m.pagedChangelog != http.StatusOK {
			w.WriteHeader(m.pagedChangelog)
			return
		}
		all, ok := m.changelogs[r.PathValue("key")]
		if !ok {
			notFound(w)
			return
		}
		start, n := intParam(r, "startAt"), intParam(r, "maxResults")
		writeJSON(w, http.StatusOK, map[string]any{"startAt": start, "maxResults": n, "total": len(all), "values": window(all, start, n)}) // no isLast
	})
	mux.HandleFunc("GET /rest/api/2/issue/{key}", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("expand") != "changelog" {
			for _, is := range m.issues {
				var probe struct{ ID, Key string }
				if _ = json.Unmarshal(is.(json.RawMessage), &probe); r.PathValue("key") == probe.Key || r.PathValue("key") == probe.ID {
					writeJSON(w, http.StatusOK, is)
					return
				}
			}
			notFound(w)
			return
		}
		all, ok := m.changelogs[r.PathValue("key")]
		if !ok {
			notFound(w)
			return
		}
		// A server that embeds at most expandCap entries (here: the newest ones).
		newest := all[max(0, len(all)-m.expandCap):]
		writeJSON(w, http.StatusOK, map[string]any{"id": "1", "key": r.PathValue("key"), "changelog": map[string]any{
			"startAt": 0, "maxResults": len(newest), "total": len(all), "histories": append([]any{}, newest...),
		}})
	})
	mux.HandleFunc("GET /rest/api/2/project", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, append([]any{}, m.projects...))
	})
	mux.HandleFunc("GET /rest/api/2/project/{key}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("key") != "ZOPD" {
			notFound(w)
			return
		}
		static(`{"id":"10000","key":"ZOPD","name":"Operations","projectTypeKey":"software"}`)(w, r)
	})
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.record(r)
		http.StripPrefix(contextPath, mux).ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		m.srv.Close()
		for _, c := range m.all() {
			path := strings.TrimPrefix(c.Path, contextPath)
			switch {
			case c.Method != http.MethodGet:
				t.Errorf("Data Center: non-GET request %s %s", c.Method, c.Path)
			case !strings.HasPrefix(path, apiV2+"/") && path != apiV3+"/serverInfo":
				t.Errorf("Data Center: unexpected request %s %s", c.Method, c.Path)
			}
		}
	})
	return m
}

// newClient builds a Client for a mock the way production wiring does: allowlist and POST
// whitelist come from this package, pacing and retries are switched off.
func newClient(t *testing.T, siteURL string, pageSize int) *Client {
	t.Helper()
	hosts, err := AllowedHosts(siteURL, true)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := httpx.New(httpx.Options{
		Name: "jira", AllowedHosts: hosts, AllowInsecureLocal: true, ReadOnlyPOSTPaths: ReadOnlyPOSTPaths(),
		RatePerSecond: 1e6, MaxConcurrent: 8, MaxRetries: -1, Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	hc.SetSleepForTest(func(ctx context.Context, _ time.Duration) error { return ctx.Err() })
	c, err := New(Options{SiteURL: siteURL, HTTP: hc, PageSize: pageSize})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func rawJSON(s string) json.RawMessage { return json.RawMessage(s) }

// issueFixture is a minimal, fully populated issue as both deployments return it.
func issueFixture(id int, key string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"id":"%d","key":%q,"fields":{
		"project":{"id":"10000","key":"ZOPD"},"issuetype":{"id":"10001","name":"Bug"},
		"status":{"id":"10020","name":"In Progress","statusCategory":{"id":4,"key":"indeterminate"}},
		"resolution":null,"resolutiondate":null,
		"created":"2025-03-24T17:58:27.712-0400","updated":"2025-03-25T09:00:00.000-0400",
		"priority":{"id":"3","name":"Medium"},"labels":[],"assignee":null}}`, id, key))
}

func issueFixtures(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = issueFixture(10001+i, "ZOPD-"+strconv.Itoa(i+1))
	}
	return out
}

// historyFixture builds one changelog entry; created is a string (per-issue endpoints) or an
// epoch-milliseconds number (bulkfetch), items is the raw JSON array.
func historyFixture(id int, created any, author, items string) json.RawMessage {
	ts, _ := json.Marshal(created)
	return json.RawMessage(fmt.Sprintf(`{"id":"%d","created":%s,"author":%s,"items":%s}`, id, ts, author, items))
}

const (
	cloudAuthor = `{"accountId":"acc-1","displayName":"not kept"}`
	statusItem  = `{"field":"status","fieldId":"status","fieldtype":"jira","from":"1","fromString":"Open","to":"10020","toString":"In Progress"}`
)

func keysOf(page []Issue) []string {
	out := make([]string, len(page))
	for i, is := range page {
		out[i] = is.Key
	}
	return out
}

func historyIDs(cl *Changelog) []string {
	out := make([]string, len(cl.Histories))
	for i, h := range cl.Histories {
		out[i] = h.ID
	}
	return out
}
