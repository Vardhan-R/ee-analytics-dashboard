package jira

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"ee-analytics/internal/httpx"
)

var wantFields = []string{
	"project", "issuetype", "status", "resolution", "resolutiondate", "created", "updated", "priority", "labels", "assignee",
	"customfield_10118", "customfield_10648",
}

var customFields = []string{"customfield_10118", "customfield_10648"}

func TestCloudSearchPagesByToken(t *testing.T) {
	m := newCloudMock(t)
	m.issues = issueFixtures(5)
	c := newClient(t, m.srv.URL, 2)

	var pages [][]string
	err := c.Search(ctx, SearchRequest{JQL: "project = ZOPD ORDER BY updated", CustomFields: customFields}, func(page []Issue) error {
		pages = append(pages, keysOf(page))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "pages", pages, [][]string{{"ZOPD-1", "ZOPD-2"}, {"ZOPD-3", "ZOPD-4"}, {"ZOPD-5"}})

	calls := m.to("/rest/api/3/search/jql")
	if len(calls) != 3 {
		t.Fatalf("%d search requests, want 3", len(calls))
	}
	for i, wantToken := range []any{nil, "tok-2", "tok-4"} {
		body := calls[i].Body
		equal(t, "method", calls[i].Method, http.MethodPost)
		equal(t, "nextPageToken of page "+strconv.Itoa(i), body["nextPageToken"], wantToken)
		equal(t, "jql", body["jql"], any("project = ZOPD ORDER BY updated"))
		equal(t, "maxResults", body["maxResults"], any(2.0))
		var fields []string
		for _, f := range body["fields"].([]any) {
			fields = append(fields, f.(string))
		}
		equal(t, "fields", fields, wantFields)
		for _, banned := range []string{"summary", "description", "comment", "attachment", "*all", "*navigable"} {
			if slices.Contains(fields, banned) {
				t.Errorf("page %d requests the content field %q", i, banned)
			}
		}
		for key := range body {
			if !slices.Contains([]string{"jql", "maxResults", "fields", "nextPageToken"}, key) {
				t.Errorf("unexpected body member %q", key)
			}
		}
	}
}

// Either signal ends a Cloud search: isLast (even when a token is still attached) or the
// absence of a token (even without isLast).
func TestCloudSearchStopSignals(t *testing.T) {
	for name, set := range map[string]func(*cloudMock){
		"isLast with a token":   func(m *cloudMock) { m.tokenOnLast = true },
		"no token, no isLast":   func(m *cloudMock) { m.noIsLast = true },
		"both signals together": func(*cloudMock) {},
	} {
		m := newCloudMock(t)
		m.issues = issueFixtures(5)
		set(m)
		var keys []string
		err := newClient(t, m.srv.URL, 2).Search(ctx, SearchRequest{JQL: "project = ZOPD"}, func(page []Issue) error {
			keys = append(keys, keysOf(page)...)
			return nil
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		equal(t, name+": keys", keys, []string{"ZOPD-1", "ZOPD-2", "ZOPD-3", "ZOPD-4", "ZOPD-5"})
		if n := len(m.to("/rest/api/3/search/jql")); n != 3 {
			t.Errorf("%s: %d search requests, want 3", name, n)
		}
	}
}

func TestCloudSearchCursorExpired(t *testing.T) {
	m := newCloudMock(t)
	m.issues = issueFixtures(5)
	m.expireTokens = true
	c := newClient(t, m.srv.URL, 2)

	pages := 0
	err := c.Search(ctx, SearchRequest{JQL: "project = ZOPD"}, func([]Issue) error { pages++; return nil })
	if !errors.Is(err, ErrCursorExpired) {
		t.Fatalf("err = %v, want ErrCursorExpired", err)
	}
	if !httpx.IsStatus(err, http.StatusBadRequest) {
		t.Errorf("the HTTP 400 is no longer reachable through the error chain: %v", err)
	}
	if pages != 1 {
		t.Errorf("%d pages delivered before the expiry, want 1", pages)
	}

	// A 400 on the first page is a bad query, not an expired cursor.
	err = c.Search(ctx, SearchRequest{JQL: "bad jql"}, func([]Issue) error { pages++; return nil })
	if err == nil || errors.Is(err, ErrCursorExpired) || !httpx.IsStatus(err, http.StatusBadRequest) {
		t.Errorf("bad JQL: err = %v, want a plain HTTP 400", err)
	}
}

func TestSearchStopsOnCallbackError(t *testing.T) {
	cloud, dc := newCloudMock(t), newDCMock(t, "")
	cloud.issues, dc.issues = issueFixtures(5), issueFixtures(5)
	stop := errors.New("stop")
	for name, tc := range map[string]struct {
		c     *Client
		calls func() int
	}{
		"cloud":       {newClient(t, cloud.srv.URL, 2), func() int { return len(cloud.to("/rest/api/3/search/jql")) }},
		"data center": {newClient(t, dc.srv.URL, 2), func() int { return len(dc.to("/rest/api/2/search")) }},
	} {
		if err := tc.c.Search(ctx, SearchRequest{JQL: "project = ZOPD"}, func([]Issue) error { return stop }); !errors.Is(err, stop) {
			t.Errorf("%s: err = %v, want the callback error", name, err)
		}
		if n := tc.calls(); n != 1 {
			t.Errorf("%s: %d search requests after the callback failed, want 1", name, n)
		}
	}
}

func TestOnlyCustomFieldsCanBeAdded(t *testing.T) {
	m := newCloudMock(t)
	c := newClient(t, m.srv.URL, 0)
	for _, f := range []string{"summary", "description", "comment", "attachment", "*all", "*navigable", "customfield_", "customfield_1,summary", ""} {
		err := c.Search(ctx, SearchRequest{JQL: "project = ZOPD", CustomFields: []string{f}}, func([]Issue) error { return nil })
		if err == nil {
			t.Errorf("Search accepted the field %q", f)
		}
		if _, err := c.GetIssue(ctx, "ZOPD-1", []string{f}); err == nil {
			t.Errorf("GetIssue accepted the field %q", f)
		}
	}
	if err := c.Search(ctx, SearchRequest{JQL: "project = ZOPD"}, nil); err == nil {
		t.Error("Search accepted a nil callback")
	}
	if calls := m.all(); len(calls) != 0 {
		t.Errorf("rejected requests reached the server: %+v", calls)
	}
}

func TestDataCenterSearchPagesByStartAt(t *testing.T) {
	m := newDCMock(t, "")
	m.issues = issueFixtures(5)
	c := newClient(t, m.srv.URL, 2)

	var pages [][]string
	err := c.Search(ctx, SearchRequest{JQL: "project = ZOPD ORDER BY key", CustomFields: customFields}, func(page []Issue) error {
		pages = append(pages, keysOf(page))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "pages", pages, [][]string{{"ZOPD-1", "ZOPD-2"}, {"ZOPD-3", "ZOPD-4"}, {"ZOPD-5"}})

	calls := m.to("/rest/api/2/search")
	if len(calls) != 3 {
		t.Fatalf("%d search requests, want 3 (total reached, no extra empty page)", len(calls))
	}
	for i, call := range calls {
		equal(t, "method", call.Method, http.MethodGet)
		equal(t, "startAt", call.Query.Get("startAt"), strconv.Itoa(2*i))
		equal(t, "maxResults", call.Query.Get("maxResults"), "2")
		equal(t, "jql", call.Query.Get("jql"), "project = ZOPD ORDER BY key")
		equal(t, "fields", call.Query.Get("fields"), strings.Join(wantFields, ","))
	}

	err = c.Search(ctx, SearchRequest{JQL: "project = EMPTY"}, func([]Issue) error {
		t.Error("callback invoked for a search without matches")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The legacy /rest/api/3/search no longer exists on Cloud: search and count use only the
// token-paged and approximate-count endpoints.
func TestCloudNeverCallsRemovedSearch(t *testing.T) {
	m := newCloudMock(t)
	m.issues = issueFixtures(3)
	c := newClient(t, m.srv.URL, 2)
	if err := c.Search(ctx, SearchRequest{JQL: "project = ZOPD"}, func([]Issue) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Count(ctx, "project = ZOPD"); err != nil {
		t.Fatal(err)
	}
	var seen []string
	for _, call := range m.all() {
		seen = append(seen, call.Method+" "+call.Path)
	}
	equal(t, "requests", seen, []string{
		"GET /rest/api/3/serverInfo", "POST /rest/api/3/search/jql", "POST /rest/api/3/search/jql", "POST /rest/api/3/search/approximate-count",
	})
	if n := len(m.to("/rest/api/3/search")); n != 0 {
		t.Errorf("the removed /rest/api/3/search was called %d times", n)
	}
}

func TestCount(t *testing.T) {
	cloud := newCloudMock(t)
	cloud.issues = issueFixtures(7)
	n, err := newClient(t, cloud.srv.URL, 0).Count(ctx, "project = ZOPD")
	if err != nil || n != 7 {
		t.Fatalf("cloud count = %d, %v; want 7", n, err)
	}
	calls := cloud.to("/rest/api/3/search/approximate-count")
	if len(calls) != 1 || calls[0].Method != http.MethodPost {
		t.Fatalf("cloud count requests: %+v", calls)
	}
	equal(t, "cloud count body", calls[0].Body, map[string]any{"jql": "project = ZOPD"})

	dc := newDCMock(t, "")
	dc.issues = issueFixtures(7)
	n, err = newClient(t, dc.srv.URL, 0).Count(ctx, "project = ZOPD")
	if err != nil || n != 7 {
		t.Fatalf("data center count = %d, %v; want 7", n, err)
	}
	calls = dc.to("/rest/api/2/search")
	if len(calls) != 1 {
		t.Fatalf("data center count requests: %+v", calls)
	}
	equal(t, "data center maxResults", calls[0].Query.Get("maxResults"), "0")
	equal(t, "data center jql", calls[0].Query.Get("jql"), "project = ZOPD")
}

func TestParseTime(t *testing.T) {
	want := time.Date(2025, 3, 24, 21, 58, 27, 712e6, time.UTC)
	for _, in := range []string{
		"2025-03-24T17:58:27.712-0400",
		"2025-03-24T17:58:27.712-04:00",
		"2025-03-24T21:58:27.712Z",
		"2025-03-25T03:28:27.712+0530",
		"2025-03-24T21:58:27.712+00:00",
		strconv.FormatInt(want.UnixMilli(), 10),
	} {
		got, err := parseTime(in)
		if err != nil {
			t.Errorf("parseTime(%q): %v", in, err)
			continue
		}
		if !got.Equal(want) || got.Location() != time.UTC {
			t.Errorf("parseTime(%q) = %v (%v), want %v in UTC", in, got, got.Location(), want)
		}
	}
	if got, err := parseTime("2025-03-24T17:58:27-0400"); err != nil || !got.Equal(want.Truncate(time.Second)) {
		t.Errorf("without fraction: %v, %v", got, err)
	}
	for _, in := range []string{"", "yesterday", "2025-03-24", "2025-03-24 17:58", "2025-03-24T17:58:27.712"} {
		if got, err := parseTime(in); err == nil {
			t.Errorf("parseTime(%q) = %v, want an error", in, got)
		}
	}

	// The JSON forms: string, epoch-milliseconds number, null.
	var v struct{ A, B, C, D jtime }
	doc := `{"A":"2025-03-24T17:58:27.712-0400","B":` + strconv.FormatInt(want.UnixMilli(), 10) + `,"C":null,"D":""}`
	if err := json.Unmarshal([]byte(doc), &v); err != nil {
		t.Fatal(err)
	}
	if !v.A.Equal(want) || !v.B.Equal(want) || v.B.Location() != time.UTC || !v.C.IsZero() || !v.D.IsZero() {
		t.Errorf("decoded %+v", v)
	}
	if err := json.Unmarshal([]byte(`{"A":"not a time"}`), &v); err == nil {
		t.Error("a malformed timestamp decoded without error")
	}
	if err := json.Unmarshal([]byte(`{"A":{"iso8601":"2025-03-24T17:58:27.712-0400"}}`), &v); err == nil {
		t.Error("an object decoded as a timestamp")
	}
}

func TestIssueFieldMapping(t *testing.T) {
	full := rawJSON(`{"id":"10001","key":"ZOPD-1","self":"https://example.atlassian.net/rest/api/3/issue/10001","fields":{
		"summary":"must never be stored","description":{"type":"doc"},"customfield_99999":"not requested",
		"project":{"id":"10000","key":"ZOPD","name":"Operations"},
		"issuetype":{"id":"10001","name":"Bug","subtask":false},
		"status":{"id":"10001","name":"Done","statusCategory":{"id":3,"key":"done","name":"Done"}},
		"resolution":{"id":"10000","name":"Fixed"},
		"resolutiondate":"2025-03-25T10:00:00.000-0400",
		"created":"2025-03-24T17:58:27.712-0400",
		"updated":"2025-03-25T14:00:00.000Z",
		"priority":{"id":"2","name":"High"},
		"labels":["backend","p1"],
		"assignee":{"accountId":"acc-7","displayName":"not kept"},
		"customfield_10118":[{"id":"1","value":"Payments"},{"id":"2","value":"Search"}],
		"customfield_10648":{"id":"7","value":"Config"}}}`)
	sparse := rawJSON(`{"id":"10002","key":"ZOPD-2","fields":{
		"project":{"id":"10000","key":"ZOPD"},"issuetype":{"id":"10002","name":"Task"},
		"status":{"id":"1","name":"Open","statusCategory":{"key":"new"}},
		"resolution":null,"resolutiondate":null,
		"created":"2025-03-24T17:58:27.712-04:00","updated":"2025-03-24T17:58:27.712-04:00",
		"priority":null,"labels":[],"assignee":null,
		"customfield_10118":null}}`)
	// Data Center: users are identified by key (or name), ids may be numbers.
	dcIssue := rawJSON(`{"id":10003,"key":"ZOPD-3","fields":{
		"project":{"id":"10000","key":"ZOPD"},"issuetype":{"id":"10002","name":"Task"},
		"status":{"id":"3","name":"In Progress","statusCategory":{"key":"indeterminate"}},
		"created":"2025-03-24T22:58:27.712+0100","updated":"2025-03-24T22:58:27.712+0100",
		"assignee":{"key":"JIRAUSER10100","name":"jdoe"}}}`)
	dcLegacyUser := rawJSON(`{"id":"10004","key":"ZOPD-4","fields":{"assignee":{"name":"jdoe"}}}`)

	created := time.Date(2025, 3, 24, 21, 58, 27, 712e6, time.UTC)
	resolved := time.Date(2025, 3, 25, 14, 0, 0, 0, time.UTC)
	want := []Issue{
		{
			ID: "10001", Key: "ZOPD-1", ProjectID: "10000", ProjectKey: "ZOPD", IssueTypeID: "10001", IssueTypeName: "Bug",
			StatusID: "10001", StatusName: "Done", StatusCategory: "done", ResolutionID: "10000", ResolutionName: "Fixed",
			ResolutionDate: &resolved, Created: created, Updated: resolved, PriorityID: "2", PriorityName: "High",
			Labels: []string{"backend", "p1"}, AssigneeID: "acc-7",
			Custom: map[string]json.RawMessage{
				"customfield_10118": json.RawMessage(`[{"id":"1","value":"Payments"},{"id":"2","value":"Search"}]`),
				"customfield_10648": json.RawMessage(`{"id":"7","value":"Config"}`),
			},
		},
		{
			ID: "10002", Key: "ZOPD-2", ProjectID: "10000", ProjectKey: "ZOPD", IssueTypeID: "10002", IssueTypeName: "Task",
			StatusID: "1", StatusName: "Open", StatusCategory: "new", Created: created, Updated: created, Labels: []string{},
			Custom: map[string]json.RawMessage{"customfield_10118": json.RawMessage(`null`)}, // null kept, absent field has no entry
		},
		{
			ID: "10003", Key: "ZOPD-3", ProjectID: "10000", ProjectKey: "ZOPD", IssueTypeID: "10002", IssueTypeName: "Task",
			StatusID: "3", StatusName: "In Progress", StatusCategory: "indeterminate", Created: created, Updated: created,
			AssigneeID: "JIRAUSER10100",
		},
		{ID: "10004", Key: "ZOPD-4", AssigneeID: "jdoe"},
	}

	cloud, dc := newCloudMock(t), newDCMock(t, "")
	cloud.issues = []any{full, sparse, dcIssue, dcLegacyUser}
	dc.issues = cloud.issues
	for name, c := range map[string]*Client{"cloud": newClient(t, cloud.srv.URL, 0), "data center": newClient(t, dc.srv.URL, 0)} {
		var got []Issue
		err := c.Search(ctx, SearchRequest{JQL: "project = ZOPD", CustomFields: customFields}, func(page []Issue) error {
			got = append(got, page...)
			return nil
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		equal(t, name+" issues", got, want)
		if _, present := got[1].Custom["customfield_10648"]; present {
			t.Errorf("%s: a custom field absent from the response got a map entry", name)
		}
		if got[0].Created.Location() != time.UTC || got[0].ResolutionDate.Location() != time.UTC {
			t.Errorf("%s: timestamps are not in UTC", name)
		}
		if got[1].ResolutionDate != nil {
			t.Errorf("%s: null resolutiondate became %v", name, got[1].ResolutionDate)
		}
	}
}

func TestIssueWithMalformedFieldFails(t *testing.T) {
	m := newCloudMock(t)
	m.issues = []any{rawJSON(`{"id":"10001","key":"ZOPD-1","fields":{"created":"last tuesday"}}`)}
	err := newClient(t, m.srv.URL, 0).Search(ctx, SearchRequest{JQL: "project = ZOPD"}, func([]Issue) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "ZOPD-1") || !strings.Contains(err.Error(), "created") {
		t.Errorf("err = %v, want one naming the issue and the field", err)
	}
}

func TestGetIssue(t *testing.T) {
	cloud, dc := newCloudMock(t), newDCMock(t, "")
	cloud.issues, dc.issues = issueFixtures(3), issueFixtures(3)
	for name, tc := range map[string]struct {
		c    *Client
		rec  *recorder
		path string
	}{
		"cloud":       {newClient(t, cloud.srv.URL, 0), &cloud.recorder, "/rest/api/3/issue/ZOPD-2"},
		"data center": {newClient(t, dc.srv.URL, 0), &dc.recorder, "/rest/api/2/issue/ZOPD-2"},
	} {
		is, err := tc.c.GetIssue(ctx, "ZOPD-2", customFields)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if is.ID != "10002" || is.Key != "ZOPD-2" || is.StatusCategory != "indeterminate" || is.PriorityName != "Medium" || is.Custom != nil {
			t.Errorf("%s: issue = %+v", name, is)
		}
		calls := tc.rec.to(tc.path)
		if len(calls) != 1 {
			t.Fatalf("%s: requests: %+v", name, tc.rec.all())
		}
		equal(t, name+" fields", calls[0].Query.Get("fields"), strings.Join(wantFields, ","))
		if _, err := tc.c.GetIssue(ctx, "ZOPD-999", nil); !httpx.IsNotFound(err) {
			t.Errorf("%s: missing issue: %v, want a 404", name, err)
		}
	}
}
