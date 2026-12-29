package jira

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"ee-analytics/internal/httpx"
)

func idRange(from, to int) []string {
	out := make([]string, 0, to-from+1)
	for i := from; i <= to; i++ {
		out = append(out, strconv.Itoa(i))
	}
	return out
}

func TestCloudIssueChangelogPaging(t *testing.T) {
	m := newCloudMock(t)
	base := time.Date(2025, 3, 24, 17, 0, 0, 0, time.FixedZone("", -4*3600))
	var served []any
	for id := 230; id >= 1; id-- { // newest first; ids 2k-1 and 2k (e.g. 9 and 10) share a timestamp
		created := base.Add(time.Duration((id+1)/2) * time.Minute).Format("2006-01-02T15:04:05.000-0700")
		served = append(served, historyFixture(id, created, cloudAuthor, "["+statusItem+"]"))
	}
	m.changelogs["ZOPD-1"] = served
	c := newClient(t, m.srv.URL, 0)

	cl, err := c.IssueChangelog(ctx, "ZOPD-1")
	if err != nil {
		t.Fatal(err)
	}
	if cl.Truncated {
		t.Error("a fully paged history is flagged as truncated")
	}
	equal(t, "order (by time, then numeric id)", historyIDs(cl), idRange(1, 230))
	equal(t, "first entry", cl.Histories[0], ChangeHistory{
		ID: "1", Created: time.Date(2025, 3, 24, 21, 1, 0, 0, time.UTC), AuthorID: "acc-1",
		Items: []ChangeItem{{Field: "status", FieldID: "status", FieldType: "jira", From: "1", FromString: "Open", To: "10020", ToString: "In Progress"}},
	})
	if !cl.Histories[8].Created.Equal(cl.Histories[9].Created) {
		t.Error("fixture broken: entries 9 and 10 should share a timestamp")
	}

	var pages []string
	for _, call := range m.to("/rest/api/3/issue/ZOPD-1/changelog") {
		pages = append(pages, call.Method+" "+call.Query.Get("startAt")+"/"+call.Query.Get("maxResults"))
	}
	equal(t, "pages", pages, []string{"GET 0/100", "GET 100/100", "GET 200/100"})

	if _, err := c.IssueChangelog(ctx, "ZOPD-404"); !httpx.IsNotFound(err) {
		t.Errorf("missing issue: %v, want a 404", err)
	}
}

func TestChangelogStoppingShortOfTotalIsTruncated(t *testing.T) {
	m := newCloudMock(t)
	m.changelogs["ZOPD-1"] = []any{
		historyFixture(1, "2025-03-24T17:00:00.000-0400", cloudAuthor, "["+statusItem+"]"),
		historyFixture(2, "2025-03-24T17:05:00.000-0400", cloudAuthor, "["+statusItem+"]"),
	}
	m.phantom = 3 // the server claims five entries but only ever returns two
	cl, err := newClient(t, m.srv.URL, 0).IssueChangelog(ctx, "ZOPD-1")
	if err != nil {
		t.Fatal(err)
	}
	if !cl.Truncated || len(cl.Histories) != 2 {
		t.Errorf("truncated=%v with %d entries, want truncated with 2", cl.Truncated, len(cl.Histories))
	}
}

func TestChangeItemMapping(t *testing.T) {
	m := newCloudMock(t)
	m.changelogs["10001"] = []any{historyFixture(77, "2025-03-24T17:58:27.712-0400", "null", `[
		{"field":"status","fieldId":"status","fieldtype":"jira","from":"1","fromString":"Open","to":"10020","toString":"In Progress"},
		{"field":"assignee","fieldId":"assignee","fieldtype":"jira","from":null,"fromString":null,"to":"acc-9","toString":"Ana"},
		{"field":"Key","fieldtype":"jira","from":null,"fromString":"OLD-7","to":null,"toString":"ZOPD-1"},
		{"field":"project","fieldId":"project","fieldtype":"jira","from":"10010","fromString":"Old","to":"10000","toString":"Operations"},
		{"field":"Root cause","fieldId":"customfield_10648","fieldtype":"custom","from":null,"fromString":null,"to":"7","toString":"Config"},
		{"field":"description","fieldId":"description","fieldtype":"jira","from":null,"fromString":"old private text","to":null,"toString":"new private text"},
		{"field":"summary","fieldId":"summary","fieldtype":"jira","from":null,"fromString":"old title","to":null,"toString":"new title"},
		{"field":"Attachment","fieldId":"attachment","fieldtype":"jira","from":null,"fromString":null,"to":"10100","toString":"passwords.txt"},
		{"field":"Comment","fieldtype":"jira","from":null,"fromString":"a deleted comment","to":null,"toString":null}]`)}
	cl, err := newClient(t, m.srv.URL, 0).IssueChangelog(ctx, "10001")
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "histories", cl.Histories, []ChangeHistory{{
		ID: "77", Created: time.Date(2025, 3, 24, 21, 58, 27, 712e6, time.UTC), AuthorID: "", // null author (automation)
		Items: []ChangeItem{
			{Field: "status", FieldID: "status", FieldType: "jira", From: "1", FromString: "Open", To: "10020", ToString: "In Progress"},
			{Field: "assignee", FieldID: "assignee", FieldType: "jira", To: "acc-9", ToString: "Ana"},
			{Field: "Key", FieldType: "jira", FromString: "OLD-7", ToString: "ZOPD-1"},
			{Field: "project", FieldID: "project", FieldType: "jira", From: "10010", FromString: "Old", To: "10000", ToString: "Operations"},
			{Field: "Root cause", FieldID: "customfield_10648", FieldType: "custom", To: "7", ToString: "Config"},
			// Content fields are recorded as changed, without their values.
			{Field: "description", FieldID: "description", FieldType: "jira"},
			{Field: "summary", FieldID: "summary", FieldType: "jira"},
			{Field: "Attachment", FieldID: "attachment", FieldType: "jira"},
			{Field: "Comment", FieldType: "jira"},
		},
	}})
}

func TestCloudBulkChangelogs(t *testing.T) {
	m := newCloudMock(t)
	m.bulkPage = 3
	t0 := time.Date(2025, 3, 24, 21, 58, 27, 712e6, time.UTC)
	ms := func(minutes int) int64 { return t0.Add(time.Duration(minutes) * time.Minute).UnixMilli() }
	labelsItem := `{"field":"labels","fieldId":"labels","fieldtype":"jira","from":null,"fromString":"","to":null,"toString":"p1"}`
	// Out of order, with 9 and 10 at the same instant; bulkfetch reports created as epoch millis.
	m.bulk["5"] = []any{
		historyFixture(10, ms(1), cloudAuthor, "["+statusItem+"]"),
		historyFixture(9, ms(1), cloudAuthor, "["+statusItem+"]"),
		historyFixture(12, ms(3), cloudAuthor, "["+labelsItem+","+statusItem+"]"),
		historyFixture(11, ms(2), cloudAuthor, "["+labelsItem+"]"),
		historyFixture(8, ms(0), cloudAuthor, "["+statusItem+"]"),
	}
	m.bulk["7"] = []any{
		historyFixture(21, ms(9), cloudAuthor, "["+statusItem+"]"),
		historyFixture(20, ms(8), cloudAuthor, "["+statusItem+"]"),
	}
	m.bulk["1500"] = []any{historyFixture(30, ms(5), cloudAuthor, "["+statusItem+"]")}
	m.bulk["9999"] = []any{historyFixture(40, ms(5), cloudAuthor, "["+statusItem+"]")} // never requested
	c := newClient(t, m.srv.URL, 0)

	ids := append(idRange(1, 2300), "5", "1500") // duplicates are requested once
	out, err := c.BulkChangelogs(ctx, ids, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2300 {
		t.Fatalf("%d entries, want one per requested id (2300)", len(out))
	}
	equal(t, "issue 5 (split over two pages, sorted by time then numeric id)", historyIDs(out["5"]), []string{"8", "9", "10", "11", "12"})
	equal(t, "issue 7 (split over two pages)", historyIDs(out["7"]), []string{"20", "21"})
	equal(t, "issue 1500 (second chunk)", historyIDs(out["1500"]), []string{"30"})
	equal(t, "epoch-millis timestamp", out["5"].Histories[0], ChangeHistory{
		ID: "8", Created: t0, AuthorID: "acc-1",
		Items: []ChangeItem{{Field: "status", FieldID: "status", FieldType: "jira", From: "1", FromString: "Open", To: "10020", ToString: "In Progress"}},
	})
	if loc := out["5"].Histories[0].Created.Location(); loc != time.UTC {
		t.Errorf("epoch timestamp is in %v, want UTC", loc)
	}
	for _, id := range ids {
		cl := out[id]
		if cl == nil || cl.Truncated {
			t.Fatalf("issue %s: %+v, want a non-truncated changelog", id, cl)
		}
		if id != "5" && id != "7" && id != "1500" && len(cl.Histories) != 0 {
			t.Fatalf("issue %s without history has %d entries", id, len(cl.Histories))
		}
	}

	calls := m.to("/rest/api/3/changelog/bulkfetch")
	type request struct {
		first string
		ids   int
		token any
	}
	var got []request
	for _, call := range calls {
		sent := call.Body["issueIdsOrKeys"].([]any)
		got = append(got, request{sent[0].(string), len(sent), call.Body["nextPageToken"]})
		equal(t, "method", call.Method, http.MethodPost)
		equal(t, "maxResults", call.Body["maxResults"], any(1000.0))
		if _, present := call.Body["fieldIds"]; present {
			t.Error("fieldIds sent although none were requested")
		}
	}
	equal(t, "bulkfetch requests (chunks of at most 1000 ids, token paging inside a chunk)", got, []request{
		{"1", 1000, nil}, {"1", 1000, "bulk-3"}, {"1", 1000, "bulk-6"}, {"1001", 1000, nil}, {"2001", 300, nil},
	})

	// With field ids the server filter is requested and the result holds only those fields.
	out, err = c.BulkChangelogs(ctx, []string{"5"}, []string{"status", "assignee"})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "filtered histories", historyIDs(out["5"]), []string{"8", "9", "10", "12"})
	equal(t, "filtered items", out["5"].Histories[3].Items, []ChangeItem{{Field: "status", FieldID: "status", FieldType: "jira", From: "1", FromString: "Open", To: "10020", ToString: "In Progress"}})
	calls = m.to("/rest/api/3/changelog/bulkfetch")
	equal(t, "fieldIds", calls[len(calls)-1].Body["fieldIds"], any([]any{"status", "assignee"}))

	// More field ids than bulkfetch accepts: no server filter, same result.
	many := []string{"status", "f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8", "f9", "f10"}
	out, err = c.BulkChangelogs(ctx, []string{"5"}, many)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "client-side filtered histories", historyIDs(out["5"]), []string{"8", "9", "10", "12"})
	calls = m.to("/rest/api/3/changelog/bulkfetch")
	if _, present := calls[len(calls)-1].Body["fieldIds"]; present {
		t.Error("more than 10 fieldIds were sent to bulkfetch")
	}
}

func TestBulkChangelogDropsRepeatedAndStrayEntries(t *testing.T) {
	m := newCloudMock(t)
	m.bulkPage = 2
	first := historyFixture(1, int64(1742853507712), cloudAuthor, "["+statusItem+"]")
	m.bulk["5"] = []any{first, historyFixture(2, int64(1742853567712), cloudAuthor, "["+statusItem+"]"), first} // repeated on page 2
	m.bulkStray = map[string]any{"issueId": "9999", "changeHistories": []any{first}}
	out, err := newClient(t, m.srv.URL, 0).BulkChangelogs(ctx, []string{"5", "6"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "entries", historyIDs(out["5"]), []string{"1", "2"})
	if len(out) != 2 || out["6"] == nil || out["9999"] != nil {
		t.Errorf("result holds %d issues, want exactly the two requested: %v", len(out), out)
	}
}

func TestBulkChangelogsInput(t *testing.T) {
	m := newCloudMock(t)
	c := newClient(t, m.srv.URL, 0)
	out, err := c.BulkChangelogs(ctx, nil, nil)
	if err != nil || out == nil || len(out) != 0 {
		t.Errorf("no ids: %v, %v; want an empty map", out, err)
	}
	for _, bad := range []string{"ZOPD-1", "", "007", "-5", "1e3", " 12"} { // bulkfetch answers by numeric id only
		if _, err := c.BulkChangelogs(ctx, []string{"10001", bad}, nil); err == nil {
			t.Errorf("id %q accepted", bad)
		}
	}
	if calls := m.all(); len(calls) != 0 {
		t.Errorf("requests made: %+v", calls)
	}
}

// dcHistories are Data Center entries: ids 1..n oldest first, users by key, items without fieldId.
func dcHistories(n int) []any {
	base := time.Date(2025, 3, 24, 9, 0, 0, 0, time.FixedZone("", 3600))
	out := make([]any, n)
	for i := range out {
		created := base.Add(time.Duration(i) * time.Minute).Format("2006-01-02T15:04:05.000-0700")
		items := `[{"field":"status","fieldtype":"jira","from":"1","fromString":"Open","to":"3","toString":"In Progress"}]`
		if i%2 == 1 {
			items = `[{"field":"assignee","fieldtype":"jira","from":null,"fromString":null,"to":"JIRAUSER10200","toString":"Ana"}]`
		}
		out[i] = historyFixture(i+1, created, `{"key":"JIRAUSER10100","name":"jdoe"}`, items)
	}
	return out
}

func TestDataCenterChangelogExpandFallback(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed, 0} {
		m := newDCMock(t, "")
		m.pagedChangelog = status
		m.changelogs["ZOPD-1"], m.changelogs["ZOPD-2"] = dcHistories(150), dcHistories(3)
		c := newClient(t, m.srv.URL, 0)

		// A missing issue fails without concluding anything about the endpoint.
		if _, err := c.IssueChangelog(ctx, "ZOPD-404"); !httpx.IsNotFound(err) {
			t.Fatalf("status %d: missing issue: %v, want a 404", status, err)
		}
		if c.noPagedChangelog.Load() {
			t.Fatalf("status %d: a missing issue disabled the paged endpoint", status)
		}

		cl, err := c.IssueChangelog(ctx, "ZOPD-1")
		if err != nil {
			t.Fatalf("status %d: %v", status, err)
		}
		if !cl.Truncated {
			t.Errorf("status %d: 100 of 150 entries returned but Truncated is false", status)
		}
		equal(t, "the entries that exist", historyIDs(cl), idRange(51, 150))
		equal(t, "entry", cl.Histories[0], ChangeHistory{
			ID: "51", Created: time.Date(2025, 3, 24, 8, 50, 0, 0, time.UTC), AuthorID: "JIRAUSER10100",
			Items: []ChangeItem{{Field: "status", FieldType: "jira", From: "1", FromString: "Open", To: "3", ToString: "In Progress"}},
		})
		expand := m.to("/rest/api/2/issue/ZOPD-1")
		if len(expand) != 1 || expand[0].Query.Get("expand") != "changelog" || expand[0].Query.Get("fields") != "none" {
			t.Errorf("status %d: expand requests: %+v", status, expand)
		}
		if n := len(m.to("/rest/api/2/issue/ZOPD-1/changelog")); n != 1 {
			t.Errorf("status %d: %d paged attempts, want 1", status, n)
		}

		// The short history is complete, and the missing endpoint is not probed again.
		cl, err = c.IssueChangelog(ctx, "ZOPD-2")
		if err != nil {
			t.Fatalf("status %d: %v", status, err)
		}
		if cl.Truncated || len(cl.Histories) != 3 {
			t.Errorf("status %d: truncated=%v with %d entries, want complete with 3", status, cl.Truncated, len(cl.Histories))
		}
		if n := len(m.to("/rest/api/2/issue/ZOPD-2/changelog")); n != 0 {
			t.Errorf("status %d: the missing paged endpoint was probed again (%d times)", status, n)
		}
	}
}

func TestDataCenterPagedChangelog(t *testing.T) {
	m := newDCMock(t, "")
	m.pagedChangelog = http.StatusOK
	m.changelogs["ZOPD-1"] = dcHistories(150)
	cl, err := newClient(t, m.srv.URL, 0).IssueChangelog(ctx, "ZOPD-1")
	if err != nil {
		t.Fatal(err)
	}
	if cl.Truncated {
		t.Error("a fully paged history is flagged as truncated")
	}
	equal(t, "entries", historyIDs(cl), idRange(1, 150))
	var pages []string
	for _, call := range m.to("/rest/api/2/issue/ZOPD-1/changelog") {
		pages = append(pages, call.Query.Get("startAt")+"/"+call.Query.Get("maxResults"))
	}
	equal(t, "pages (stopping on total, the response has no isLast)", pages, []string{"0/100", "100/100"})
	if n := len(m.to("/rest/api/2/issue/ZOPD-1")); n != 0 {
		t.Errorf("%d expand requests although paging works", n)
	}
}

func TestDataCenterBulkChangelogs(t *testing.T) {
	m := newDCMock(t, "")
	ids := idRange(101, 112)
	for _, id := range ids {
		m.changelogs[id] = []any{}
	}
	m.changelogs["103"], m.changelogs["107"] = dcHistories(4), dcHistories(150)
	c := newClient(t, m.srv.URL, 0)

	out, err := c.BulkChangelogs(ctx, append(ids, "103"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != len(ids) {
		t.Fatalf("%d entries, want %d", len(out), len(ids))
	}
	for _, id := range ids {
		cl := out[id]
		if cl == nil {
			t.Fatalf("issue %s has no entry", id)
		}
		wantLen, wantTruncated := map[string]int{"103": 4, "107": 100}[id], id == "107"
		if len(cl.Histories) != wantLen || cl.Truncated != wantTruncated {
			t.Errorf("issue %s: %d entries, truncated=%v; want %d, %v", id, len(cl.Histories), cl.Truncated, wantLen, wantTruncated)
		}
		if n := len(m.to("/rest/api/2/issue/" + id)); n != 1 {
			t.Errorf("issue %s fetched %d times, want 1", id, n)
		}
	}

	// Data Center has no server-side field filter and its items carry no fieldId.
	out, err = c.BulkChangelogs(ctx, []string{"103"}, []string{"status"})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "filtered histories", historyIDs(out["103"]), []string{"1", "3"})
	equal(t, "filtered items", out["103"].Histories[1].Items, []ChangeItem{{Field: "status", FieldType: "jira", From: "1", FromString: "Open", To: "3", ToString: "In Progress"}})

	if out, err := c.BulkChangelogs(ctx, []string{"101", "999", "102"}, nil); !httpx.IsNotFound(err) || out != nil {
		t.Errorf("unknown issue: %v, %v; want nil and a 404", out, err)
	}
}
