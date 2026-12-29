package jira

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"ee-analytics/internal/httpx"
)

var ctx = context.Background()

func equal[T any](t *testing.T, what string, got, want T) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s:\n got  %+v\n want %+v", what, got, want)
	}
}

func TestAllowedHosts(t *testing.T) {
	good := []struct {
		site  string
		local bool
		want  string
	}{
		{"https://Example.Atlassian.net/", false, "example.atlassian.net"},
		{" https://example.atlassian.net ", false, "example.atlassian.net"},
		{"https://jira.corp.example:8443/jira/", false, "jira.corp.example:8443"},
		{"http://127.0.0.1:8080", true, "127.0.0.1:8080"},
		{"http://localhost:8080/jira", true, "localhost:8080"},
		{"http://[::1]:8080", true, "[::1]:8080"},
	}
	for _, tc := range good {
		got, err := AllowedHosts(tc.site, tc.local)
		if err != nil {
			t.Errorf("AllowedHosts(%q): %v", tc.site, err)
		}
		equal(t, tc.site, got, []string{tc.want})
	}
	bad := []struct {
		site  string
		local bool
	}{
		{"http://example.atlassian.net", true}, // plain http is for loopback only
		{"http://127.0.0.1:8080", false},
		{"https://user:hunter2-secret@example.atlassian.net", false},
		{"example.atlassian.net", false},
		{"", false},
		{"https://", false},
		{"ftp://example.atlassian.net", false},
		{"mailto:someone@example.atlassian.net", false},
		{"https://exa mple.atlassian.net", false},
		{"https://example.atlassian.net/?os_authType=basic", false},
		{"https://example.atlassian.net/#frag", false},
		{"https://example.atlassian.net/a/../b", false},
		{"https://example.atlassian.net/a%2Fb", false},
	}
	for _, tc := range bad {
		got, err := AllowedHosts(tc.site, tc.local)
		if err == nil {
			t.Errorf("AllowedHosts(%q, %v) = %v, want an error", tc.site, tc.local, got)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("error leaks credentials: %v", err)
		}
	}
}

func TestNewValidates(t *testing.T) {
	hc, err := httpx.New(httpx.Options{AllowedHosts: []string{"example.atlassian.net"}})
	if err != nil {
		t.Fatal(err)
	}
	for name, opts := range map[string]Options{
		"no http client":     {SiteURL: "https://example.atlassian.net"},
		"host not allowed":   {SiteURL: "https://other.atlassian.net", HTTP: hc},
		"plain http":         {SiteURL: "http://example.atlassian.net", HTTP: hc},
		"loopback not local": {SiteURL: "http://127.0.0.1:8080", HTTP: hc},
		"credentials":        {SiteURL: "https://u:p@example.atlassian.net", HTTP: hc},
		"malformed":          {SiteURL: "example", HTTP: hc},
	} {
		if c, err := New(opts); err == nil {
			t.Errorf("%s: New = %+v, want an error", name, c)
		}
	}
	for size, want := range map[int]int{0: 100, -1: 100, 25: 25, 100: 100, 5000: 100} {
		c, err := New(Options{SiteURL: "https://Example.atlassian.net/", HTTP: hc, PageSize: size})
		if err != nil {
			t.Fatal(err)
		}
		if c.pageSize != want || c.base != "https://example.atlassian.net" {
			t.Errorf("PageSize %d: pageSize=%d base=%q, want %d", size, c.pageSize, c.base, want)
		}
	}
}

func TestDetectCloud(t *testing.T) {
	m := newCloudMock(t)
	c := newClient(t, m.srv.URL, 0)

	m.down.Store(true)
	if _, err := c.ServerInfo(ctx); !httpx.IsStatus(err, http.StatusServiceUnavailable) {
		t.Fatalf("ServerInfo while down: %v, want the HTTP 503", err)
	}
	m.down.Store(false) // a failed detection must not be cached

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			info, err := c.ServerInfo(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			equal(t, "server info", *info, ServerInfo{Deployment: Cloud, DeploymentType: "Cloud", Version: "1001.0.0-SNAPSHOT", BaseURL: "https://example.atlassian.net"})
		})
	}
	wg.Wait()
	me, err := c.Myself(ctx)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "myself", *me, Myself{AccountID: "5b10ac8d82e05b22cc7d4ef5", DisplayName: "Mia Krystof", TimeZone: "America/New_York"})
	if n := len(m.to("/rest/api/3/serverInfo")); n != 2 {
		t.Errorf("serverInfo requested %d times, want 2 (one failure, one cached success)", n)
	}
	if n := len(m.all()); n != 3 {
		t.Errorf("%d requests, want 3: %+v", n, m.all())
	}
}

func TestDetectDataCenter(t *testing.T) {
	for _, deploymentType := range []string{"Server", "DataCenter"} {
		m := newDCMock(t, "")
		m.deploymentType = deploymentType
		c := newClient(t, m.srv.URL, 0)
		for range 2 {
			info, err := c.ServerInfo(ctx)
			if err != nil {
				t.Fatal(err)
			}
			equal(t, "server info", *info, ServerInfo{Deployment: DataCenter, DeploymentType: deploymentType, Version: "9.12.4", BaseURL: "https://jira.corp.example"})
		}
		me, err := c.Myself(ctx)
		if err != nil {
			t.Fatal(err)
		}
		equal(t, "myself", *me, Myself{AccountID: "JIRAUSER10100", DisplayName: "Jo Doe", TimeZone: "Europe/Berlin"})
		var paths []string
		for _, call := range m.all() {
			paths = append(paths, call.Path)
		}
		equal(t, "requests", paths, []string{"/rest/api/3/serverInfo", "/rest/api/2/serverInfo", "/rest/api/2/myself"})
	}
}

func TestDataCenterContextPath(t *testing.T) {
	m := newDCMock(t, "/jira")
	m.projects = []any{rawJSON(`{"id":"10000","key":"ZOPD","name":"Operations","projectTypeKey":"software"}`)}
	c := newClient(t, m.srv.URL+"/jira/", 0)
	projects, err := c.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "projects", projects, []Project{{ID: "10000", Key: "ZOPD", Name: "Operations", TypeKey: "software"}})
	if len(m.to("/jira/rest/api/2/project")) != 1 {
		t.Errorf("requests did not stay below the context path: %+v", m.all())
	}
}

func TestListProjects(t *testing.T) {
	var fixtures []any
	var want []Project
	for i := range 5 {
		id, key := strconv.Itoa(10000+i), "P"+strconv.Itoa(i)
		fixtures = append(fixtures, rawJSON(`{"id":"`+id+`","key":"`+key+`","name":"Project `+key+`","projectTypeKey":"software","style":"next-gen","description":"not kept"}`))
		want = append(want, Project{ID: id, Key: key, Name: "Project " + key, TypeKey: "software", Style: "next-gen"})
	}

	cloud := newCloudMock(t)
	cloud.projects = fixtures
	got, err := newClient(t, cloud.srv.URL, 2).ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "cloud projects", got, want)
	var starts []string
	for _, call := range cloud.to("/rest/api/3/project/search") {
		starts = append(starts, call.Query.Get("startAt")+"/"+call.Query.Get("maxResults"))
	}
	equal(t, "cloud paging", starts, []string{"0/2", "2/2", "4/2"})

	// Without a total, isLast alone ends the paging: no extra empty page is requested.
	cloud.noTotal = true
	got, err = newClient(t, cloud.srv.URL, 2).ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "cloud projects without total", got, want)
	if n := len(cloud.to("/rest/api/3/project/search")); n != 6 {
		t.Errorf("%d project search requests in total, want 6 (3 per listing)", n)
	}

	dc := newDCMock(t, "")
	dc.projects = fixtures
	got, err = newClient(t, dc.srv.URL, 2).ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "data center projects", got, want)
	if n := len(dc.to("/rest/api/2/project")); n != 1 {
		t.Errorf("data center: %d project requests, want 1", n)
	}
}

func TestGetProject(t *testing.T) {
	cloud, dc := newCloudMock(t), newDCMock(t, "")
	for name, tc := range map[string]struct {
		c    *Client
		want Project
	}{
		"cloud":       {newClient(t, cloud.srv.URL, 0), Project{ID: "10000", Key: "ZOPD", Name: "Operations", TypeKey: "software", Style: "classic"}},
		"data center": {newClient(t, dc.srv.URL, 0), Project{ID: "10000", Key: "ZOPD", Name: "Operations", TypeKey: "software"}},
	} {
		p, err := tc.c.GetProject(ctx, "ZOPD")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		equal(t, name, *p, tc.want)
		if _, err := tc.c.GetProject(ctx, "NOPE"); !httpx.IsNotFound(err) {
			t.Errorf("%s: missing project: %v, want a 404", name, err)
		}
	}
}

func TestMetadata(t *testing.T) {
	cloud, dc := newCloudMock(t), newDCMock(t, "")
	for name, tc := range map[string]struct {
		c    *Client
		rec  *recorder
		root string
	}{
		"cloud":       {newClient(t, cloud.srv.URL, 0), &cloud.recorder, "/rest/api/3"},
		"data center": {newClient(t, dc.srv.URL, 0), &dc.recorder, "/rest/api/2"},
	} {
		t.Run(name, func(t *testing.T) {
			statuses, err := tc.c.ListStatuses(ctx)
			if err != nil {
				t.Fatal(err)
			}
			equal(t, "statuses", statuses, []Status{
				{ID: "1", Name: "Open", CategoryKey: "new"},
				{ID: "10020", Name: "In Progress", CategoryKey: "indeterminate", ScopeProjectID: "10050"},
				{ID: "10001", Name: "Done", CategoryKey: "done"},
			})

			perType, err := tc.c.ProjectStatuses(ctx, "ZOPD")
			if err != nil {
				t.Fatal(err)
			}
			equal(t, "project statuses", perType, []IssueTypeStatuses{
				{IssueTypeID: "10001", IssueTypeName: "Bug", Statuses: []Status{{ID: "1", Name: "Open", CategoryKey: "new"}, {ID: "10001", Name: "Done", CategoryKey: "done"}}},
				{IssueTypeID: "10002", IssueTypeName: "Task", Statuses: []Status{}},
			})
			if _, err := tc.c.ProjectStatuses(ctx, "NOPE"); !httpx.IsNotFound(err) {
				t.Errorf("statuses of a missing project: %v, want a 404", err)
			}

			resolutions, err := tc.c.ListResolutions(ctx)
			if err != nil {
				t.Fatal(err)
			}
			equal(t, "resolutions", resolutions, []Resolution{{ID: "10000", Name: "Done"}, {ID: "10001", Name: "Won't Do"}})

			types, err := tc.c.ListIssueTypes(ctx)
			if err != nil {
				t.Fatal(err)
			}
			equal(t, "issue types", types, []IssueType{
				{ID: "10001", Name: "Bug"},
				{ID: "10003", Name: "Sub-task", Subtask: true, ScopeProjectID: "10050"},
			})

			fields, err := tc.c.ListFields(ctx)
			if err != nil {
				t.Fatal(err)
			}
			equal(t, "fields", fields, []Field{
				{ID: "status", Name: "Status", SchemaType: "status"},
				{ID: "customfield_10118", Name: "Teams", Custom: true, SchemaType: "array", SchemaItems: "option", SchemaCustom: "com.atlassian.jira.plugin.system.customfieldtypes:multiselect"},
				{ID: "customfield_10648", Name: "Root cause", Custom: true, SchemaType: "option", SchemaCustom: "com.atlassian.jira.plugin.system.customfieldtypes:select", ScopeProjectID: "10050"},
				{ID: "thumbnail", Name: "Images"},
			})

			for _, path := range []string{"/status", "/project/ZOPD/statuses", "/resolution", "/issuetype", "/field"} {
				if n := len(tc.rec.to(tc.root + path)); n != 1 {
					t.Errorf("%d requests to %s%s, want 1", n, tc.root, path)
				}
			}
		})
	}
}

// The client offers no way to write: its method set is a fixed list of reads, it exposes no
// transport, and the httpx policy it is wired with refuses every write-like request.
func TestClientIsReadOnly(t *testing.T) {
	typ := reflect.TypeFor[*Client]()
	var methods []string
	for i := range typ.NumMethod() {
		methods = append(methods, typ.Method(i).Name)
	}
	equal(t, "exported methods of *Client (extend this list only with reads)", methods, []string{
		"BulkChangelogs", "Count", "GetIssue", "GetProject", "IssueChangelog", "ListFields", "ListIssueTypes",
		"ListProjects", "ListResolutions", "ListStatuses", "Myself", "ProjectStatuses", "Search", "ServerInfo",
	})
	mutating := regexp.MustCompile(`^(Create|Update|Delete|Remove|Set|Put|Post|Patch|Add|Edit|Assign|Transition|Move|Write|Save|Archive|Do|Send)`)
	for _, name := range methods {
		if mutating.MatchString(name) {
			t.Errorf("method %s looks like a write or a raw request", name)
		}
	}
	for i := range typ.Elem().NumField() {
		if f := typ.Elem().Field(i); f.IsExported() {
			t.Errorf("Client exposes field %s", f.Name)
		}
	}
	equal(t, "read-only POST paths", ReadOnlyPOSTPaths(), []string{
		"/rest/api/3/search/jql", "/rest/api/3/search/approximate-count", "/rest/api/3/changelog/bulkfetch",
	})

	m := newCloudMock(t)
	c := newClient(t, m.srv.URL, 0)
	for _, w := range []struct{ method, path string }{
		{http.MethodPost, "/rest/api/3/issue"},
		{http.MethodPost, "/rest/api/3/issue/bulk"},
		{http.MethodPost, "/rest/api/3/issue/ZOPD-1/comment"},
		{http.MethodPost, "/rest/api/3/issue/ZOPD-1/transitions"},
		{http.MethodPost, "/rest/api/3/search"},
		{http.MethodPost, "/rest/api/2/search"},
		{http.MethodPut, "/rest/api/3/issue/ZOPD-1"},
		{http.MethodPut, "/rest/api/3/search/jql"},
		{http.MethodPatch, "/rest/api/3/issue/ZOPD-1"},
		{http.MethodDelete, "/rest/api/3/issue/ZOPD-1"},
	} {
		_, err := c.http.Do(ctx, httpx.Request{Method: w.method, URL: m.srv.URL + w.path, Body: []byte(`{}`)})
		if !errors.Is(err, httpx.ErrMethodNotAllowed) {
			t.Errorf("%s %s: %v, want ErrMethodNotAllowed", w.method, w.path, err)
		}
	}
	if calls := m.all(); len(calls) != 0 {
		t.Errorf("write-like requests reached the server: %+v", calls)
	}
}

// Ids, keys and page tokens come from remote data; none of them may reshape a request URL.
func TestRemoteDataCannotAlterPath(t *testing.T) {
	m := newCloudMock(t)
	c := newClient(t, m.srv.URL, 1)
	for _, bad := range []string{
		"", ".", "..", "../../x", "A/B", "ZOPD-1/../../../admin", "X?expand=all", "X#frag", "%2e%2e", "ZOPD-1%2Fcomment",
		"a b", "a\nb", `a\b`, "ZOPD-1;x=1", "évil-1", "ZOPD-1@evil.example", strings.Repeat("A", 300),
	} {
		if _, err := c.IssueChangelog(ctx, bad); err == nil {
			t.Errorf("IssueChangelog(%q) accepted", bad)
		}
		if _, err := c.GetIssue(ctx, bad, nil); err == nil {
			t.Errorf("GetIssue(%q) accepted", bad)
		}
		if _, err := c.GetProject(ctx, bad); err == nil {
			t.Errorf("GetProject(%q) accepted", bad)
		}
		if _, err := c.ProjectStatuses(ctx, bad); err == nil {
			t.Errorf("ProjectStatuses(%q) accepted", bad)
		}
		if _, err := c.BulkChangelogs(ctx, []string{"10001", bad}, nil); err == nil {
			t.Errorf("BulkChangelogs(%q) accepted", bad)
		}
	}
	if calls := m.all(); len(calls) != 0 {
		t.Fatalf("invalid ids caused requests: %+v", calls)
	}

	m.tokenPrefix = "../../../admin?x=1&y=#/@evil.example/"
	m.issues = issueFixtures(3)
	var keys []string
	err := c.Search(ctx, SearchRequest{JQL: "project = ZOPD"}, func(page []Issue) error {
		keys = append(keys, keysOf(page)...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "keys", keys, []string{"ZOPD-1", "ZOPD-2", "ZOPD-3"})
	searches := m.to("/rest/api/3/search/jql")
	if len(searches) != 3 || len(m.all()) != 4 { // + serverInfo
		t.Fatalf("requests: %+v", m.all())
	}
	equal(t, "token travels in the body only", searches[2].Body["nextPageToken"], any(m.tokenPrefix+"2"))
	for _, call := range searches {
		if len(call.Query) != 0 {
			t.Errorf("search request carries a query string: %v", call.Query)
		}
	}
}
