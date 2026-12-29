package ado

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"ee-analytics/internal/httpx"
)

const (
	devOrg    = "https://dev.azure.com/contoso"
	legacyOrg = "https://contoso.visualstudio.com"
	project   = "My Project"
	// devAPI is the decoded path prefix of project-scoped calls for devOrg.
	devAPI = "/contoso/My Project/_apis"
	// secret marks every piece of confidential text in the fixtures.
	secret = "CONFIDENTIAL"
)

var ctx = context.Background()

func ptr[T any](v T) *T { return &v }

// call is one request as the client addressed it, before the test transport
// redirected it to the local server.
type call struct {
	Host, Path, RawPath, Accept string
	Query                       url.Values
}

type recorder struct {
	mu    sync.Mutex
	calls []call
}

func (r *recorder) all() []call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]call(nil), r.calls...)
}

// loopback sends every request to the httptest server instead of the Azure
// DevOps host it was addressed to, so no test ever leaves the machine.
type loopback struct {
	target string
	next   http.RoundTripper
	rec    *recorder
}

func (l loopback) RoundTrip(req *http.Request) (*http.Response, error) {
	l.rec.mu.Lock()
	l.rec.calls = append(l.rec.calls, call{
		Host: req.URL.Host, Path: req.URL.Path, RawPath: req.URL.EscapedPath(),
		Accept: req.Header.Get("Accept"), Query: req.URL.Query(),
	})
	l.rec.mu.Unlock()
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host = "http", l.target
	return l.next.RoundTrip(out)
}

// newClient builds a real Client for orgURL whose traffic lands on handler.
func newClient(t *testing.T, orgURL string, pageSize int, handler http.HandlerFunc) (*Client, *recorder) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	hosts, _, err := AllowedHosts(orgURL)
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	hc, err := httpx.New(httpx.Options{
		Name: "ado", AllowedHosts: hosts, RatePerSecond: 1e6, MaxRetries: -1,
		Transport: loopback{target: srv.Listener.Addr().String(), next: srv.Client().Transport, rec: rec},
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{OrganisationURL: orgURL, Project: project, HTTP: hc, PageSize: pageSize})
	if err != nil {
		t.Fatal(err)
	}
	return c, rec
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8; api-version=7.1")
	io.WriteString(w, body)
}

// serve answers the given decoded paths with fixed JSON and 404s everything else.
func serve(routes map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, ok := routes[r.URL.Path]
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"TF401019: not found","typeKey":"GitRepositoryNotFoundException"}`)
			return
		}
		writeJSON(w, body)
	}
}

// assertNoSecret fails if confidential fixture text survived decoding anywhere in v.
func assertNoSecret(t *testing.T, fixture string, v any) {
	t.Helper()
	if !strings.Contains(fixture, secret) {
		t.Fatal("fixture carries no confidential marker; the leak check would prove nothing")
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), secret) {
		t.Errorf("confidential text leaked into %T: %s", v, b)
	}
}

func assertEqual[T any](t *testing.T, what string, got, want T) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s:\n got  %+v\n want %+v", what, got, want)
	}
}

func TestAllowedHosts(t *testing.T) {
	dev := []string{"dev.azure.com", "vssps.dev.azure.com"}
	legacy := []string{"contoso.visualstudio.com", "contoso.vssps.visualstudio.com"}
	ok := []struct {
		in    string
		hosts []string
	}{
		{"https://dev.azure.com/contoso", dev},
		{"https://dev.azure.com/Contoso/", dev},
		{" https://DEV.AZURE.COM/contoso/DefaultCollection ", dev},
		{"https://contoso.visualstudio.com", legacy},
		{"https://Contoso.VisualStudio.com/", legacy},
		{"https://contoso.visualstudio.com/DefaultCollection/", legacy},
	}
	for _, tc := range ok {
		hosts, org, err := AllowedHosts(tc.in)
		if err != nil || org != "contoso" || !reflect.DeepEqual(hosts, tc.hosts) {
			t.Errorf("AllowedHosts(%q) = %v, %q, %v; want %v, contoso", tc.in, hosts, org, err, tc.hosts)
		}
	}
	rejected := []string{
		"",
		"dev.azure.com/contoso",
		"http://dev.azure.com/contoso",
		"http://contoso.visualstudio.com",
		"https://dev.azure.com",
		"https://dev.azure.com/",
		"https://dev.azure.com/contoso/Project",
		"https://dev.azure.com/contoso?x=1",
		"https://dev.azure.com/contoso#frag",
		"https://dev.azure.com:8443/contoso",
		"https://contoso@dev.azure.com/contoso",
		"https://user:s3cr3t-pat@dev.azure.com/contoso",
		"https://dev.azure.com/bad%2Forg",
		"https://dev.azure.com/-contoso",
		"https://dev.azure.com.evil.example/contoso",
		"https://evil.example/dev.azure.com/contoso",
		"https://visualstudio.com",
		"https://contoso.vssps.visualstudio.com",
		"https://contoso.visualstudio.com.evil.example",
		"https://contoso.visualstudio.com/Project",
		"https://github.com/contoso",
		"https://dev.azure.com/con toso",
		"://nonsense",
	}
	for _, in := range rejected {
		hosts, org, err := AllowedHosts(in)
		if err == nil || hosts != nil || org != "" {
			t.Errorf("AllowedHosts(%q) = %v, %q, %v; want an error", in, hosts, org, err)
		}
		if err != nil && strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("AllowedHosts(%q) leaked the credential: %v", in, err)
		}
	}
}

func TestParseRepoURL(t *testing.T) {
	ok := []struct{ in, org, project, repo string }{
		{"https://contoso.visualstudio.com/Proj/_git/svc", legacyOrg, "Proj", "svc"},
		{"https://contoso.visualstudio.com/DefaultCollection/Proj/_git/svc", legacyOrg, "Proj", "svc"},
		{"https://Contoso.VisualStudio.com/My%20Project/_git/my.repo/", legacyOrg, "My Project", "my.repo"},
		{"https://dev.azure.com/contoso/Proj/_git/svc", devOrg, "Proj", "svc"},
		{"https://dev.azure.com/Contoso/DefaultCollection/Proj/_git/svc", devOrg, "Proj", "svc"},
		{"https://dev.azure.com/contoso/My%20Project/_git/svc/pullrequest/42?_a=files&path=/x#top", devOrg, "My Project", "svc"},
		{"https://dev.azure.com/contoso/Proj/_git/svc?version=GBmain", devOrg, "Proj", "svc"},
	}
	for _, tc := range ok {
		org, proj, repo, err := ParseRepoURL(tc.in)
		if err != nil || org != tc.org || proj != tc.project || repo != tc.repo {
			t.Errorf("ParseRepoURL(%q) = %q, %q, %q, %v; want %q, %q, %q", tc.in, org, proj, repo, err, tc.org, tc.project, tc.repo)
		}
	}
	rejected := []string{
		"",
		"https://contoso@dev.azure.com/contoso/Proj/_git/svc", // the clone URL form carries a user name
		"https://user:s3cr3t-pat@contoso.visualstudio.com/Proj/_git/svc",
		"http://dev.azure.com/contoso/Proj/_git/svc",
		"git@ssh.dev.azure.com:v3/contoso/Proj/svc",
		"https://dev.azure.com/contoso/Proj",
		"https://dev.azure.com/contoso/Proj/_git",
		"https://dev.azure.com/contoso/Proj/_git/",
		"https://dev.azure.com/contoso/Proj/_git/..",
		"https://dev.azure.com/contoso/_git/svc", // project-less short form is not accepted
		"https://dev.azure.com/contoso/Proj/_build/svc",
		"https://dev.azure.com/contoso/a%2Fb/_git/svc",
		"https://dev.azure.com/contoso/Proj/_git/a%2Fb",
		"https://dev.azure.com/contoso/_apis/_git/svc",
		"https://github.com/contoso/Proj/_git/svc",
		"https://dev.azure.com.evil.example/contoso/Proj/_git/svc",
	}
	for _, in := range rejected {
		org, proj, repo, err := ParseRepoURL(in)
		if err == nil || org+proj+repo != "" {
			t.Errorf("ParseRepoURL(%q) = %q, %q, %q, %v; want an error", in, org, proj, repo, err)
		}
		if err != nil && strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("ParseRepoURL(%q) leaked the credential: %v", in, err)
		}
	}
}

func TestNew(t *testing.T) {
	hc := func(hosts ...string) *httpx.Client {
		c, err := httpx.New(httpx.Options{AllowedHosts: hosts})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	full := hc("dev.azure.com", "vssps.dev.azure.com")

	for _, tc := range []struct{ pageSize, want int }{{0, 100}, {-3, 100}, {250, 250}, {1000, 1000}, {5000, 1000}} {
		c, err := New(Options{OrganisationURL: "https://dev.azure.com/Contoso/", Project: project, HTTP: full, PageSize: tc.pageSize})
		if err != nil {
			t.Fatalf("New(PageSize %d): %v", tc.pageSize, err)
		}
		if c.pageSize != tc.want || c.Organisation() != "contoso" {
			t.Errorf("New(PageSize %d): page size %d, organisation %q; want %d, contoso", tc.pageSize, c.pageSize, c.Organisation(), tc.want)
		}
		assertEqual(t, "project URL", c.projectURL, "https://dev.azure.com/contoso/My%20Project")
		assertEqual(t, "identity URL", c.identityURL, "https://vssps.dev.azure.com/contoso")
	}

	bad := map[string]Options{
		"no HTTP client":            {OrganisationURL: devOrg, Project: project},
		"plain http":                {OrganisationURL: "http://dev.azure.com/contoso", Project: project, HTTP: full},
		"unknown host":              {OrganisationURL: "https://example.com/contoso", Project: project, HTTP: full},
		"empty project":             {OrganisationURL: devOrg, HTTP: full},
		"project with slash":        {OrganisationURL: devOrg, Project: "a/b", HTTP: full},
		"dot-dot project":           {OrganisationURL: devOrg, Project: "..", HTTP: full},
		"reserved route as project": {OrganisationURL: devOrg, Project: "_apis", HTTP: full},
		"API host not allowed":      {OrganisationURL: legacyOrg, Project: project, HTTP: full},
		"identity host not allowed": {OrganisationURL: devOrg, Project: project, HTTP: hc("dev.azure.com")},
	}
	for name, opts := range bad {
		if c, err := New(opts); err == nil || c != nil {
			t.Errorf("%s: New = %v, %v; want an error", name, c, err)
		}
	}
}

func TestCheckAuth(t *testing.T) {
	const me = `{"authenticatedUser":{"id":"11111111-1111-1111-1111-111111111111","providerDisplayName":"Alice Example"},"instanceId":"x"}`
	for _, tc := range []struct{ org, host, path string }{
		{devOrg, "dev.azure.com", "/contoso/_apis/connectionData"},
		{legacyOrg, "contoso.visualstudio.com", "/_apis/connectionData"},
	} {
		c, rec := newClient(t, tc.org, 0, serve(map[string]string{tc.path: me}))
		id, name, err := c.CheckAuth(ctx)
		if err != nil || id != "11111111-1111-1111-1111-111111111111" || name != "Alice Example" {
			t.Errorf("%s: CheckAuth = %q, %q, %v", tc.org, id, name, err)
		}
		assertEqual(t, "calls", rec.all(), []call{{Host: tc.host, Path: tc.path, RawPath: tc.path, Accept: "application/json", Query: url.Values{}}})
	}

	failures := map[string]http.HandlerFunc{
		"anonymous identity": func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"authenticatedUser":{"id":"AAAAAAAA-aaaa-aaaa-aaaa-aaaaaaaaaaaa","providerDisplayName":"Anonymous"}}`)
		},
		"no identity": func(w http.ResponseWriter, r *http.Request) { writeJSON(w, `{}`) },
		"401":         func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
		"403":         func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) },
	}
	for name, h := range failures {
		c, _ := newClient(t, devOrg, 0, h)
		id, display, err := c.CheckAuth(ctx)
		if !httpx.IsAuth(err) || id != "" || display != "" {
			t.Errorf("%s: CheckAuth = %q, %q, %v; want an error matching httpx.IsAuth", name, id, display, err)
		}
	}

	// An expired token is answered with a 2xx HTML sign-in page.
	c, _ := newClient(t, devOrg, 0, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNonAuthoritativeInfo)
		io.WriteString(w, "<html>Sign in</html>")
	})
	if _, _, err := c.CheckAuth(ctx); err == nil {
		t.Error("sign-in page: CheckAuth succeeded")
	}
}

// Repository IDs, SHAs and numeric IDs come from remote data: they must never
// change the host or the shape of the path.
func TestRemoteValuesCannotReshapeURL(t *testing.T) {
	c, rec := newClient(t, devOrg, 0, serve(nil))
	noop := func([]PullRequest) error { return nil }
	rejected := map[string]func() error{
		"empty repo":         func() error { _, err := c.ListIterations(ctx, "", 1); return err },
		"dot repo":           func() error { _, err := c.ListThreads(ctx, ".", 1); return err },
		"dot-dot repo":       func() error { _, err := c.GetPullRequest(ctx, "..", 1); return err },
		"repo with slash":    func() error { return c.ListPullRequests(ctx, "../../_apis/x", PRQuery{}, noop) },
		"repo with backsl.":  func() error { return c.ListPullRequests(ctx, `a\b`, PRQuery{}, noop) },
		"repo with newline":  func() error { _, err := c.GetCommit(ctx, "a\nb", strings.Repeat("a", 40)); return err },
		"sha traversal":      func() error { _, err := c.GetCommit(ctx, "repo", "../../x"); return err },
		"sha not hex":        func() error { _, err := c.GetCommit(ctx, "repo", "HEAD?x=1"); return err },
		"empty sha":          func() error { _, err := c.GetCommit(ctx, "repo", ""); return err },
		"zero PR":            func() error { _, err := c.GetPullRequest(ctx, "repo", 0); return err },
		"negative PR":        func() error { _, err := c.ListThreads(ctx, "repo", -7); return err },
		"zero iteration":     func() error { _, err := c.ListIterationChanges(ctx, "repo", 1, 0, 0); return err },
		"negative compareTo": func() error { _, err := c.ListIterationChanges(ctx, "repo", 1, 2, -1); return err },
		"zero definition":    func() error { _, err := c.GetBuildDefinition(ctx, 0); return err },
		"zero build":         func() error { _, err := c.ListArtifacts(ctx, 0); return err },
		"negative build":     func() error { _, err := c.GetTimeline(ctx, -1); return err },
		"zero container":     func() error { _, err := c.ListContainerItems(ctx, 0, "drop"); return err },
		"negative container": func() error { _, err := c.GetContainerFile(ctx, -1, "drop/a", 10); return err },
	}
	for name, do := range rejected {
		if err := do(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if calls := rec.all(); len(calls) != 0 {
		t.Fatalf("rejected values still produced requests: %+v", calls)
	}

	// Characters that are legal in a name are escaped, so they stay one segment.
	seen := make(chan string, 1)
	c, rec = newClient(t, devOrg, 0, func(w http.ResponseWriter, r *http.Request) {
		seen <- r.URL.Path
		writeJSON(w, `{"count":0,"value":[]}`)
	})
	if _, err := c.ListIterations(ctx, "we?ird#repo @evil.example%2F..", 9); err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "path seen by the server", <-seen, devAPI+"/git/repositories/we?ird#repo @evil.example%2F../pullRequests/9/iterations")
	assertEqual(t, "calls", rec.all(), []call{{
		Host:    "dev.azure.com",
		Path:    devAPI + "/git/repositories/we?ird#repo @evil.example%2F../pullRequests/9/iterations",
		RawPath: "/contoso/My%20Project/_apis/git/repositories/we%3Fird%23repo%20@evil.example%252F../pullRequests/9/iterations",
		Accept:  "application/json",
		Query:   url.Values{"api-version": {"7.1"}},
	}})
}

func TestNotFoundIsRecognisable(t *testing.T) {
	c, _ := newClient(t, devOrg, 0, serve(nil))
	sha := strings.Repeat("ab", 20)
	calls := map[string]func() error{
		"ListRepositories": func() error { _, err := c.ListRepositories(ctx); return err },
		"ListPullRequests": func() error {
			return c.ListPullRequests(ctx, "gone", PRQuery{}, func([]PullRequest) error { return nil })
		},
		"GetPullRequest":       func() error { _, err := c.GetPullRequest(ctx, "repo", 1); return err },
		"ListIterations":       func() error { _, err := c.ListIterations(ctx, "repo", 1); return err },
		"ListIterationChanges": func() error { _, err := c.ListIterationChanges(ctx, "repo", 1, 1, 0); return err },
		"ListThreads":          func() error { _, err := c.ListThreads(ctx, "repo", 1); return err },
		"GetCommit":            func() error { _, err := c.GetCommit(ctx, "repo", sha); return err },
		"ResolveIdentities":    func() error { _, err := c.ResolveIdentities(ctx, []string{anonymousID}); return err },
		"ListBuildDefinitions": func() error { return c.ListBuildDefinitions(ctx, func([]BuildDefinition) error { return nil }) },
		"GetBuildDefinition":   func() error { _, err := c.GetBuildDefinition(ctx, 1); return err },
		"ListBuilds":           func() error { return c.ListBuilds(ctx, BuildQuery{}, func([]Build) error { return nil }) },
		"ListArtifacts":        func() error { _, err := c.ListArtifacts(ctx, 1); return err },
		"ListContainerItems":   func() error { _, err := c.ListContainerItems(ctx, 1, "drop"); return err },
		"GetContainerFile":     func() error { _, err := c.GetContainerFile(ctx, 1, "drop/a", 10); return err },
		"GetTimeline":          func() error { _, err := c.GetTimeline(ctx, 1); return err },
		"CheckAuth":            func() error { _, _, err := c.CheckAuth(ctx); return err },
	}
	for name, do := range calls {
		err := do()
		if !httpx.IsNotFound(err) {
			t.Errorf("%s: httpx.IsNotFound(%v) = false", name, err)
		} else if !strings.HasPrefix(err.Error(), "ado: ") {
			t.Errorf("%s: error lacks package context: %v", name, err)
		}
	}
}

func TestTimestamps(t *testing.T) {
	ok := map[string]time.Time{
		`"2026-11-25T09:35:35.8430673Z"`:      time.Date(2026, 11, 25, 9, 35, 35, 843067300, time.UTC), // seven digits, as sent
		`"2026-11-25T09:35:35Z"`:              time.Date(2026, 11, 25, 9, 35, 35, 0, time.UTC),
		`"2026-11-25T09:35:35.84Z"`:           time.Date(2026, 11, 25, 9, 35, 35, 840000000, time.UTC),
		`"2026-11-25T09:35:35.123456789Z"`:    time.Date(2026, 11, 25, 9, 35, 35, 123456789, time.UTC),
		`"2026-11-25T15:05:35.8430673+05:30"`: time.Date(2026, 11, 25, 9, 35, 35, 843067300, time.UTC),
		`"2026-11-25T09:35:35.843"`:           time.Date(2026, 11, 25, 9, 35, 35, 843000000, time.UTC), // no zone: UTC
		`"2026-11-25T09:35:35"`:               time.Date(2026, 11, 25, 9, 35, 35, 0, time.UTC),
		`"0001-01-01T00:00:00"`:               {},
		`"0001-01-01T00:00:00Z"`:              {},
		`""`:                                  {},
		`null`:                                {},
	}
	for in, want := range ok {
		var got timestamp
		if err := json.Unmarshal([]byte(in), &got); err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if !got.Equal(want) || got.Location() != time.UTC {
			t.Errorf("%s: got %v, want %v in UTC", in, got.Time, want)
		}
		if (got.ptr() == nil) != want.IsZero() {
			t.Errorf("%s: ptr() = %v", in, got.ptr())
		}
	}
	for _, in := range []string{`"yesterday"`, `"2026-11-25"`, `"25/11/2026 09:35"`, `1764063335`, `{}`} {
		var got timestamp
		if err := json.Unmarshal([]byte(in), &got); err == nil {
			t.Errorf("%s: accepted as %v", in, got.Time)
		}
	}
}

func TestWindowBoundsRoundOutwards(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	whole := time.Date(2026, 11, 25, 15, 5, 35, 0, ist)
	frac := whole.Add(250 * time.Millisecond)
	assertEqual(t, "lower, whole second", lowerBound(whole), "2026-11-25T09:35:35Z")
	assertEqual(t, "upper, whole second", upperBound(whole), "2026-11-25T09:35:35Z")
	assertEqual(t, "lower, fraction", lowerBound(frac), "2026-11-25T09:35:35Z")
	assertEqual(t, "upper, fraction", upperBound(frac), "2026-11-25T09:35:36Z")
}

func TestScalar(t *testing.T) {
	cases := map[string]string{
		`{"$type":"System.String","$value":"VoteUpdate"}`: "VoteUpdate",
		`{"$type":"System.String","$value":"-10"}`:        "-10",
		`{"$type":"System.Int32","$value":-10}`:           "-10",
		`{"$type":"System.Boolean","$value":true}`:        "true",
		`{"$type":"System.String","$value":null}`:         "",
		`{"$type":"System.String"}`:                       "",
		`{"$value":{"nested":1}}`:                         "",
		`"bare \"string\""`:                               `bare "string"`,
		`42`:                                              "42",
		`null`:                                            "",
		`[1,2]`:                                           "",
	}
	for in, want := range cases {
		var got scalar
		if err := json.Unmarshal([]byte(in), &got); err != nil || string(got) != want {
			t.Errorf("%s: got %q, %v; want %q", in, got, err, want)
		}
	}
	if n, ok := scalar(" -5 ").int(); !ok || n != -5 {
		t.Errorf(`scalar(" -5 ").int() = %d, %v`, n, ok)
	}
	if _, ok := scalar("ten").int(); ok {
		t.Error(`scalar("ten").int() succeeded`)
	}
}

// The confidentiality rule is structural: there is nowhere to put the text.
func TestNoFieldsForConfidentialText(t *testing.T) {
	banned := []string{"title", "description", "content", "message", "comment", "filepath", "lines", "linecount", "addition", "deletion"}
	types := []reflect.Type{
		reflect.TypeFor[Repository](), reflect.TypeFor[IdentityRef](), reflect.TypeFor[Reviewer](), reflect.TypeFor[PullRequest](),
		reflect.TypeFor[Iteration](), reflect.TypeFor[IterationChange](), reflect.TypeFor[Comment](), reflect.TypeFor[Thread](),
		reflect.TypeFor[Commit](), reflect.TypeFor[Identity](), reflect.TypeFor[BuildDefinition](), reflect.TypeFor[Build](),
		reflect.TypeFor[Artifact](), reflect.TypeFor[ContainerItem](), reflect.TypeFor[TimelineRecord](),
		reflect.TypeFor[wirePR](), reflect.TypeFor[wireIteration](), reflect.TypeFor[wireBuild](),
	}
	allowed := map[string]bool{
		"Comment.ContentLength": true, "Comment.LastContentUpdatedDate": true, // length and time of the text, not the text
		"Thread.Comments": true,
	}
	for _, typ := range types {
		for f := range typ.Fields() {
			name := strings.ToLower(f.Name)
			for _, b := range banned {
				if strings.Contains(name, b) && !allowed[typ.Name()+"."+f.Name] {
					t.Errorf("%s.%s looks like a field for confidential or line-count data", typ.Name(), f.Name)
				}
			}
		}
	}
}
