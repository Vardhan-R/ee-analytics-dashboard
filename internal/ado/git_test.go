package ado

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

var (
	alice = IdentityRef{ID: "11111111-1111-1111-1111-111111111111", DisplayName: "Alice Example", UniqueName: "alice@example.com"}
	bob   = IdentityRef{ID: "22222222-2222-2222-2222-222222222222", DisplayName: "Bob Example", UniqueName: "bob@example.com"}
	carol = IdentityRef{ID: "44444444-4444-4444-4444-444444444444", DisplayName: "Carol Example", UniqueName: "carol@example.com"}

	// fill expands the shorthand used by the JSON fixtures below.
	fill = strings.NewReplacer(
		"@ALICE", `{"displayName":"Alice Example","url":"https://x/1","id":"11111111-1111-1111-1111-111111111111","uniqueName":"alice@example.com","imageUrl":"https://x/i1"}`,
		"@BOB", `{"displayName":"Bob Example","id":"22222222-2222-2222-2222-222222222222","uniqueName":"bob@example.com"}`,
		"@CAROL", `{"displayName":"Carol Example","id":"44444444-4444-4444-4444-444444444444","uniqueName":"carol@example.com"}`,
		"@THREAD_DATES", `"publishedDate":"2026-11-25T10:00:00.1234567Z","lastUpdatedDate":"2026-11-25T10:00:01Z"`,
		"@COMMENT_DATES", `"publishedDate":"2026-11-25T10:00:00.1234567Z","lastUpdatedDate":"2026-11-25T10:00:01Z","lastContentUpdatedDate":"2026-11-25T10:00:02Z"`,
	)
	published      = time.Date(2026, 11, 25, 10, 0, 0, 123456700, time.UTC)
	updated        = time.Date(2026, 11, 25, 10, 0, 1, 0, time.UTC)
	contentUpdated = time.Date(2026, 11, 25, 10, 0, 2, 0, time.UTC)
)

func TestListRepositories(t *testing.T) {
	const body = `{"count":2,"value":[
	  {"id":"r1","name":"svc","url":"https://x","project":{"id":"p1","name":"My Project","state":"wellFormed"},
	   "defaultBranch":"refs/heads/main","size":123456,"remoteUrl":"https://contoso.visualstudio.com/My%20Project/_git/svc",
	   "sshUrl":"contoso@vs-ssh.visualstudio.com:v3/contoso/My%20Project/svc","webUrl":"https://contoso.visualstudio.com/My%20Project/_git/svc",
	   "isDisabled":false,"isInMaintenance":false},
	  {"id":"r2","name":"empty","project":{"id":"p1","name":"My Project"},"size":0,
	   "remoteUrl":"https://contoso.visualstudio.com/My%20Project/_git/empty","webUrl":"https://contoso.visualstudio.com/My%20Project/_git/empty",
	   "isDisabled":true,"isInMaintenance":true}]}`
	const path = "/My Project/_apis/git/repositories"
	c, rec := newClient(t, legacyOrg, 0, serve(map[string]string{path: body}))
	got, err := c.ListRepositories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "repositories", got, []Repository{
		{ID: "r1", Name: "svc", ProjectID: "p1", ProjectName: "My Project", DefaultBranch: "refs/heads/main", Size: 123456,
			WebURL: "https://contoso.visualstudio.com/My%20Project/_git/svc", RemoteURL: "https://contoso.visualstudio.com/My%20Project/_git/svc"},
		{ID: "r2", Name: "empty", ProjectID: "p1", ProjectName: "My Project", IsDisabled: true, IsInMaintenance: true,
			WebURL: "https://contoso.visualstudio.com/My%20Project/_git/empty", RemoteURL: "https://contoso.visualstudio.com/My%20Project/_git/empty"},
	})
	assertEqual(t, "calls", rec.all(), []call{{
		Host: "contoso.visualstudio.com", Path: path, RawPath: "/My%20Project/_apis/git/repositories",
		Accept: "application/json", Query: url.Values{"api-version": {"7.1"}},
	}})

	c, _ = newClient(t, devOrg, 0, serve(map[string]string{devAPI + "/git/repositories": `{"count":0,"value":[]}`}))
	if got, err := c.ListRepositories(ctx); err != nil || got == nil || len(got) != 0 {
		t.Errorf("empty project: %#v, %v; want an empty non-nil slice", got, err)
	}
}

// prPages serves pull requests in $top/$skip windows the way the service does.
func prPages(ids ...int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		top, _ := strconv.Atoi(r.URL.Query().Get("$top"))
		skip, _ := strconv.Atoi(r.URL.Query().Get("$skip"))
		page := ids[min(skip, len(ids)):min(skip+top, len(ids))]
		items := make([]string, len(page))
		for i, id := range page {
			items[i] = fmt.Sprintf(`{"pullRequestId":%d,"status":"completed"}`, id)
		}
		writeJSON(w, fmt.Sprintf(`{"count":%d,"value":[%s]}`, len(page), strings.Join(items, ",")))
	}
}

// listPRIDs runs ListPullRequests and returns the IDs page by page.
func listPRIDs(c *Client, q PRQuery) (pages [][]int64, err error) {
	err = c.ListPullRequests(ctx, "repo-1", q, func(page []PullRequest) error {
		ids := make([]int64, len(page))
		for i, pr := range page {
			ids[i] = pr.ID
		}
		pages = append(pages, ids)
		return nil
	})
	return pages, err
}

func TestListPullRequestsPaging(t *testing.T) {
	const path = devAPI + "/git/repositories/repo-1/pullrequests"
	prCall := func(q url.Values) call {
		q.Set("api-version", "7.1")
		return call{Host: "dev.azure.com", Path: path, RawPath: "/contoso/My%20Project/_apis/git/repositories/repo-1/pullrequests", Accept: "application/json", Query: q}
	}

	t.Run("three pages with a short last page and a time window", func(t *testing.T) {
		c, rec := newClient(t, devOrg, 2, prPages(11, 12, 13, 14, 15))
		from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
		to := time.Date(2026, 11, 25, 15, 5, 35, 0, time.FixedZone("IST", 5*3600+1800))
		pages, err := listPRIDs(c, PRQuery{Status: "completed", TimeRangeType: "closed", MinTime: &from, MaxTime: &to, TargetRefName: "refs/heads/main"})
		if err != nil {
			t.Fatal(err)
		}
		assertEqual(t, "pages", pages, [][]int64{{11, 12}, {13, 14}, {15}})
		var want []call
		for _, skip := range []string{"0", "2", "4"} {
			want = append(want, prCall(url.Values{
				"searchCriteria.status":             {"completed"},
				"searchCriteria.queryTimeRangeType": {"closed"},
				"searchCriteria.minTime":            {"2026-11-01T00:00:00Z"},
				"searchCriteria.maxTime":            {"2026-11-25T09:35:35Z"},
				"searchCriteria.targetRefName":      {"refs/heads/main"},
				"$top":                              {"2"},
				"$skip":                             {skip},
			}))
		}
		assertEqual(t, "calls", rec.all(), want)
	})

	t.Run("a full last page needs one more request, which is not reported", func(t *testing.T) {
		c, rec := newClient(t, devOrg, 2, prPages(1, 2, 3, 4))
		pages, err := listPRIDs(c, PRQuery{Status: "active", TimeRangeType: "created"})
		if err != nil {
			t.Fatal(err)
		}
		assertEqual(t, "pages", pages, [][]int64{{1, 2}, {3, 4}})
		calls := rec.all()
		if len(calls) != 3 {
			t.Fatalf("got %d requests, want 3", len(calls))
		}
		assertEqual(t, "last call", calls[2], prCall(url.Values{
			"searchCriteria.status": {"active"}, "searchCriteria.queryTimeRangeType": {"created"}, "$top": {"2"}, "$skip": {"4"},
		}))
	})

	t.Run("defaults", func(t *testing.T) {
		c, rec := newClient(t, devOrg, 0, prPages())
		pages, err := listPRIDs(c, PRQuery{})
		if err != nil || pages != nil {
			t.Fatalf("got %v, %v; want no pages", pages, err)
		}
		assertEqual(t, "calls", rec.all(), []call{prCall(url.Values{"searchCriteria.status": {"all"}, "$top": {"100"}, "$skip": {"0"}})})
	})

	t.Run("fractional window edges round outwards", func(t *testing.T) {
		c, rec := newClient(t, devOrg, 0, prPages())
		edge := time.Date(2026, 11, 25, 9, 35, 35, 843067300, time.UTC)
		if _, err := listPRIDs(c, PRQuery{TimeRangeType: "created", MinTime: &edge, MaxTime: &edge}); err != nil {
			t.Fatal(err)
		}
		q := rec.all()[0].Query
		assertEqual(t, "minTime", q.Get("searchCriteria.minTime"), "2026-11-25T09:35:35Z")
		assertEqual(t, "maxTime", q.Get("searchCriteria.maxTime"), "2026-11-25T09:35:36Z")
	})

	t.Run("callback error stops paging and is returned as is", func(t *testing.T) {
		c, rec := newClient(t, devOrg, 2, prPages(1, 2, 3, 4, 5))
		stop := errors.New("stop")
		err := c.ListPullRequests(ctx, "repo-1", PRQuery{}, func([]PullRequest) error { return stop })
		if err != stop {
			t.Errorf("got %v, want the callback error itself", err)
		}
		if n := len(rec.all()); n != 1 {
			t.Errorf("got %d requests, want 1", n)
		}
	})

	t.Run("a server that ignores $skip does not loop forever", func(t *testing.T) {
		c, rec := newClient(t, devOrg, 2, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"count":2,"value":[{"pullRequestId":1},{"pullRequestId":2}]}`)
		})
		pages, err := listPRIDs(c, PRQuery{})
		if err == nil || len(pages) != 1 || len(rec.all()) != 2 {
			t.Errorf("got %v after %d requests, error %v; want one page then an error", pages, len(rec.all()), err)
		}
	})

	t.Run("invalid queries are refused before any request", func(t *testing.T) {
		c, rec := newClient(t, devOrg, 0, prPages(1))
		now := time.Now()
		for name, q := range map[string]PRQuery{
			"MinTime without range type": {MinTime: &now},
			"MaxTime without range type": {MaxTime: &now},
			"unknown range type":         {TimeRangeType: "updated", MinTime: &now},
			"unknown status":             {Status: "merged"},
		} {
			if _, err := listPRIDs(c, q); err == nil {
				t.Errorf("%s: accepted", name)
			}
		}
		if n := len(rec.all()); n != 0 {
			t.Errorf("got %d requests, want none", n)
		}
	})
}

const prFixture = `{
  "repository":{"id":"repo-guid-1","name":"svc","project":{"id":"p1","name":"My Project"}},
  "pullRequestId":4711,"codeReviewId":4711,"status":"completed",
  "createdBy":{"displayName":"Alice Example","id":"11111111-1111-1111-1111-111111111111","uniqueName":"alice@example.com","descriptor":"aad.QWxpY2U","imageUrl":"https://x/i1"},
  "creationDate":"2026-11-25T09:35:35.8430673Z","closedDate":"2026-11-26T10:00:00.12Z",
  "title":"CONFIDENTIAL title","description":"CONFIDENTIAL description",
  "sourceRefName":"refs/heads/feature/x","targetRefName":"refs/heads/main","mergeStatus":"succeeded","isDraft":false,
  "mergeId":"5f2d7d43-0000-0000-0000-000000000000",
  "lastMergeSourceCommit":{"commitId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","url":"https://x/a"},
  "lastMergeTargetCommit":{"commitId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","url":"https://x/b"},
  "lastMergeCommit":{"commitId":"cccccccccccccccccccccccccccccccccccccccc","url":"https://x/c"},
  "reviewers":[
    {"reviewerUrl":"https://x/r","vote":10,"hasDeclined":false,"isRequired":true,"isFlagged":false,
     "displayName":"Bob Example","id":"22222222-2222-2222-2222-222222222222","uniqueName":"bob@example.com"},
    {"vote":-5,"hasDeclined":true,"isContainer":true,"displayName":"[My Project]\\Reviewers",
     "id":"33333333-3333-3333-3333-333333333333","uniqueName":"vstfs:///Classification/TeamProject/p1\\Reviewers"}],
  "completionOptions":{"mergeCommitMessage":"CONFIDENTIAL merge message","mergeStrategy":"squash","deleteSourceBranch":true},
  "supportsIterations":true%s}`

var wantPR = PullRequest{
	ID: 4711, RepositoryID: "repo-guid-1", Status: "completed",
	CreatedBy:     IdentityRef{ID: alice.ID, DisplayName: alice.DisplayName, UniqueName: alice.UniqueName, Descriptor: "aad.QWxpY2U"},
	CreationDate:  time.Date(2026, 11, 25, 9, 35, 35, 843067300, time.UTC),
	ClosedDate:    ptr(time.Date(2026, 11, 26, 10, 0, 0, 120000000, time.UTC)),
	SourceRefName: "refs/heads/feature/x", TargetRefName: "refs/heads/main", MergeStatus: "succeeded", MergeStrategy: "squash",
	LastMergeSourceCommit: strings.Repeat("a", 40), LastMergeTargetCommit: strings.Repeat("b", 40), LastMergeCommit: strings.Repeat("c", 40),
	Reviewers: []Reviewer{
		{IdentityRef: bob, Vote: 10, IsRequired: true},
		{IdentityRef: IdentityRef{ID: "33333333-3333-3333-3333-333333333333", DisplayName: `[My Project]\Reviewers`,
			UniqueName: `vstfs:///Classification/TeamProject/p1\Reviewers`, IsContainer: true}, Vote: -5, HasDeclined: true},
	},
	SupportsIterations: true,
}

func TestPullRequestDecoding(t *testing.T) {
	const open = `{"repository":{"id":"repo-guid-1"},"pullRequestId":4712,"status":"active","isDraft":true,"createdBy":@BOB,
	  "creationDate":"2026-11-27T08:00:00Z","title":"CONFIDENTIAL wip","sourceRefName":"refs/heads/wip","targetRefName":"refs/heads/main",
	  "mergeStatus":"conflicts","reviewers":[],"supportsIterations":true}`
	list := `{"count":2,"value":[` + fmt.Sprintf(prFixture, "") + `,` + fill.Replace(open) + `]}`
	single := fmt.Sprintf(prFixture, `,"closedBy":`+fill.Replace("@CAROL"))
	c, _ := newClient(t, devOrg, 0, serve(map[string]string{
		devAPI + "/git/repositories/repo-guid-1/pullrequests":      list,
		devAPI + "/git/repositories/repo-guid-1/pullrequests/4711": single,
	}))

	var got []PullRequest
	err := c.ListPullRequests(ctx, "repo-guid-1", PRQuery{}, func(page []PullRequest) error {
		got = append(got, page...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "listed pull requests", got, []PullRequest{wantPR, {
		ID: 4712, RepositoryID: "repo-guid-1", Status: "active", IsDraft: true, CreatedBy: bob,
		CreationDate:  time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC),
		SourceRefName: "refs/heads/wip", TargetRefName: "refs/heads/main", MergeStatus: "conflicts",
		Reviewers: []Reviewer{}, SupportsIterations: true,
	}})
	assertNoSecret(t, list, got)

	pr, err := c.GetPullRequest(ctx, "repo-guid-1", 4711)
	if err != nil {
		t.Fatal(err)
	}
	want := wantPR
	want.ClosedBy = &carol
	assertEqual(t, "single pull request", *pr, want)
	assertNoSecret(t, single, pr)
}

func TestListIterations(t *testing.T) {
	body := fill.Replace(`{"count":2,"value":[
	  {"id":1,"description":"CONFIDENTIAL first push","author":@ALICE,"createdDate":"2026-11-25T09:35:36.1234567Z","updatedDate":"2026-11-25T09:35:36.1234567Z",
	   "sourceRefCommit":{"commitId":"s1"},"targetRefCommit":{"commitId":"t1"},"commonRefCommit":{"commitId":"c1"},"hasMoreCommits":false,"reason":"create"},
	  {"id":2,"author":@BOB,"createdDate":"2026-11-25T11:00:00Z","updatedDate":"2026-11-25T11:00:01Z",
	   "sourceRefCommit":{"commitId":"s2"},"targetRefCommit":{"commitId":"t2"},"commonRefCommit":{"commitId":"c2"},"hasMoreCommits":true,"reason":"forcePush"}]}`)
	const path = devAPI + "/git/repositories/repo-1/pullRequests/4711/iterations"
	c, rec := newClient(t, devOrg, 0, serve(map[string]string{path: body}))
	got, err := c.ListIterations(ctx, "repo-1", 4711)
	if err != nil {
		t.Fatal(err)
	}
	first := time.Date(2026, 11, 25, 9, 35, 36, 123456700, time.UTC)
	assertEqual(t, "iterations", got, []Iteration{
		{ID: 1, CreatedDate: first, UpdatedDate: first, Reason: "create", SourceCommit: "s1", TargetCommit: "t1", CommonCommit: "c1", Author: alice},
		{ID: 2, CreatedDate: time.Date(2026, 11, 25, 11, 0, 0, 0, time.UTC), UpdatedDate: time.Date(2026, 11, 25, 11, 0, 1, 0, time.UTC),
			Reason: "forcePush", SourceCommit: "s2", TargetCommit: "t2", CommonCommit: "c2", Author: bob, HasMoreCommits: true},
	})
	assertNoSecret(t, body, got)
	assertEqual(t, "query", rec.all()[0].Query, url.Values{"api-version": {"7.1"}})
}

func TestListIterationChangesPaging(t *testing.T) {
	const path = devAPI + "/git/repositories/repo-1/pullRequests/4711/iterations/3/changes"
	pages := map[string]string{
		"0": `{"changeEntries":[
		  {"changeTrackingId":1,"changeId":1,"item":{"objectId":"o1","originalObjectId":"p1","path":"/src/a.go"},"changeType":"edit"},
		  {"changeTrackingId":2,"changeId":2,"item":{"objectId":"o2","path":"/src/new.go"},"changeType":"add"}],"nextSkip":2,"nextTop":2}`,
		"2": `{"changeEntries":[
		  {"changeTrackingId":3,"changeId":3,"item":{"objectId":"o3","originalObjectId":"p3","path":"/src/renamed.go"},"originalPath":"/src/old.go","changeType":"edit, rename"},
		  {"changeTrackingId":4,"changeId":4,"item":{"originalObjectId":"p4","path":"/src/gone.go"},"changeType":"delete"}],"nextSkip":4,"nextTop":3}`,
		"4": `{"changeEntries":[{"changeTrackingId":5,"changeId":5,"item":{"objectId":"o5","path":"/README.md"},"changeType":"add"}]}`,
	}
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		writeJSON(w, pages[r.URL.Query().Get("$skip")])
	}
	want := []IterationChange{
		{ChangeTrackingID: 1, ChangeType: "edit", Path: "/src/a.go", ObjectID: "o1", OriginalObjectID: "p1"},
		{ChangeTrackingID: 2, ChangeType: "add", Path: "/src/new.go", ObjectID: "o2"},
		{ChangeTrackingID: 3, ChangeType: "edit, rename", Path: "/src/renamed.go", OriginalPath: "/src/old.go", ObjectID: "o3", OriginalObjectID: "p3"},
		{ChangeTrackingID: 4, ChangeType: "delete", Path: "/src/gone.go", OriginalObjectID: "p4"},
		{ChangeTrackingID: 5, ChangeType: "add", Path: "/README.md", ObjectID: "o5"},
	}
	queries := func(rec *recorder) (qs []url.Values) {
		for _, c := range rec.all() {
			qs = append(qs, c.Query)
		}
		return qs
	}

	c, rec := newClient(t, devOrg, 2, handler)
	got, err := c.ListIterationChanges(ctx, "repo-1", 4711, 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "changes against iteration 1", got, want)
	assertEqual(t, "queries", queries(rec), []url.Values{
		{"api-version": {"7.1"}, "$compareTo": {"1"}, "$top": {"2"}, "$skip": {"0"}},
		{"api-version": {"7.1"}, "$compareTo": {"1"}, "$top": {"2"}, "$skip": {"2"}},
		{"api-version": {"7.1"}, "$compareTo": {"1"}, "$top": {"3"}, "$skip": {"4"}}, // the server's nextTop is honoured
	})

	c, rec = newClient(t, devOrg, 2, handler)
	if got, err = c.ListIterationChanges(ctx, "repo-1", 4711, 3, 0); err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "full change list", got, want)
	assertEqual(t, "first query without $compareTo", queries(rec)[0], url.Values{"api-version": {"7.1"}, "$top": {"2"}, "$skip": {"0"}})

	for name, body := range map[string]string{
		"explicit zeros end the walk": `{"changeEntries":[],"nextSkip":0,"nextTop":0}`,
		"no changes at all":           `{}`,
	} {
		c, rec = newClient(t, devOrg, 2, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, body) })
		if got, err = c.ListIterationChanges(ctx, "repo-1", 4711, 3, 0); err != nil || got == nil || len(got) != 0 || len(rec.all()) != 1 {
			t.Errorf("%s: %#v, %v after %d requests; want an empty non-nil slice after 1", name, got, err, len(rec.all()))
		}
	}

	c, rec = newClient(t, devOrg, 2, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"changeEntries":[{"changeTrackingId":1,"item":{"path":"/a"},"changeType":"edit"}],"nextSkip":2,"nextTop":2}`)
	})
	if got, err = c.ListIterationChanges(ctx, "repo-1", 4711, 3, 0); err == nil || got != nil || len(rec.all()) != 2 {
		t.Errorf("stuck nextSkip: %v, %v after %d requests; want an error after 2", got, err, len(rec.all()))
	}
}

const threadsFixture = `{"count":8,"value":[
  {"id":101,@THREAD_DATES,"isDeleted":false,"threadContext":null,"pullRequestThreadContext":null,
   "comments":[{"id":1,"parentCommentId":0,"author":@BOB,"content":"CONFIDENTIAL Bob Example voted 10",@COMMENT_DATES,"commentType":"system"}],
   "properties":{"CodeReviewThreadType":{"$type":"System.String","$value":"VoteUpdate"},
     "CodeReviewVoteResult":{"$type":"System.String","$value":"10"},
     "CodeReviewVotedByInitiatorIdentity":{"$type":"System.String","$value":"1"},
     "CodeReviewVotedByIdentity":{"$type":"System.String","$value":"2"}},
   "identities":{"1":@CAROL,"2":@BOB}},

  {"id":102,@THREAD_DATES,"comments":[{"id":1,"author":@ALICE,"content":"CONFIDENTIAL voted -5",@COMMENT_DATES,"commentType":"system"}],
   "properties":{"CodeReviewThreadType":{"$type":"System.String","$value":"VoteUpdate"},
     "CodeReviewVoteResult":{"$type":"System.Int32","$value":-5},
     "CodeReviewVotedByIdentity":{"$type":"System.Int32","$value":1}},
   "identities":{"1":@ALICE}},

  {"id":103,@THREAD_DATES,"comments":[],
   "properties":{"CodeReviewThreadType":{"$type":"System.String","$value":"VoteUpdate"},
     "CodeReviewVoteResult":{"$type":"System.String","$value":"0"},
     "CodeReviewVotedByInitiatorIdentity":{"$type":"System.String","$value":"1"}},
   "identities":{"1":@CAROL}},

  {"id":104,@THREAD_DATES,"comments":[{"id":1,"author":@ALICE,"content":"CONFIDENTIAL pushed 2 commits",@COMMENT_DATES,"commentType":"system"}],
   "properties":{"CodeReviewThreadType":{"$type":"System.String","$value":"RefUpdate"},
     "CodeReviewRefName":{"$type":"System.String","$value":"refs/heads/feature/x"},
     "CodeReviewRefNewCommitsCount":{"$type":"System.Int32","$value":2},
     "CodeReviewRefNewHeadCommit":{"$type":"System.String","$value":"dddddddddddddddddddddddddddddddddddddddd"},
     "CodeReviewRefUpdatedByIdentity":{"$type":"System.String","$value":"1"}},
   "identities":{"1":@ALICE}},

  {"id":105,@THREAD_DATES,"isDeleted":false,"status":"active",
   "comments":[
     {"id":1,"parentCommentId":0,"author":@BOB,"content":"CONFIDENTIAL héllo ✓",@COMMENT_DATES,"commentType":"text","usersLiked":[]},
     {"id":2,"parentCommentId":1,"author":@ALICE,"content":"CONFIDENTIAL a\nbé",@COMMENT_DATES,"commentType":"text"},
     {"id":3,"parentCommentId":1,"author":@BOB,@COMMENT_DATES,"isDeleted":true,"commentType":"text"},
     {"id":4,"parentCommentId":0,"author":@ALICE,"content":"CONFIDENTIAL suggestion",@COMMENT_DATES,"commentType":"codeChange"},
     {"id":5,"parentCommentId":4,"author":@ALICE,"content":null,"commentType":"unknown"},
     {"id":6,"author":@ALICE,"content":"CONFIDENTIAL untyped"}],
   "threadContext":{"filePath":"/src/CONFIDENTIAL.go","rightFileStart":{"line":10,"offset":1},"rightFileEnd":{"line":12,"offset":5}},
   "pullRequestThreadContext":{"iterationContext":{"firstComparingIteration":1,"secondComparingIteration":3},"changeTrackingId":7,
     "trackingCriteria":{"firstComparingIteration":1,"secondComparingIteration":2,"origFilePath":"/src/CONFIDENTIAL.go"}},
   "properties":{"Microsoft.TeamFoundation.Discussion.SupportsMarkdown":{"$type":"System.Int32","$value":1},
     "Microsoft.TeamFoundation.Discussion.UniqueID":{"$type":"System.String","$value":"CONFIDENTIAL-unique-id"}},
   "identities":null},

  {"id":106,@THREAD_DATES,"status":"fixed","comments":[{"id":1,"author":@BOB,"content":"CONFIDENTIAL",@COMMENT_DATES,"commentType":"text"}],
   "threadContext":{"filePath":"/src/CONFIDENTIAL.go"},
   "pullRequestThreadContext":{"iterationContext":{"firstComparingIteration":2,"secondComparingIteration":2},"changeTrackingId":0},
   "properties":{}},

  {"id":107,@THREAD_DATES,"comments":[{"id":1,"author":@CAROL,"content":"CONFIDENTIAL general remark",@COMMENT_DATES,"commentType":"text"}],
   "threadContext":null,"pullRequestThreadContext":null,"properties":null},

  {"id":108,@THREAD_DATES,"isDeleted":true,"status":"closed","comments":[]}]}`

func TestListThreads(t *testing.T) {
	body := fill.Replace(threadsFixture)
	const path = devAPI + "/git/repositories/repo-1/pullRequests/4711/threads"
	c, rec := newClient(t, devOrg, 0, serve(map[string]string{path: body}))
	got, err := c.ListThreads(ctx, "repo-1", 4711)
	if err != nil {
		t.Fatal(err)
	}
	comment := func(id, parent int, author IdentityRef, typ string, length int) Comment {
		return Comment{ID: id, ParentID: parent, Author: author, Type: typ, ContentLength: length,
			PublishedDate: published, LastUpdatedDate: updated, LastContentUpdatedDate: contentUpdated}
	}
	thread := func(th Thread) Thread {
		th.PublishedDate, th.LastUpdatedDate = published, updated
		return th
	}
	deleted := comment(3, 1, bob, "text", 0)
	deleted.IsDeleted = true
	want := []Thread{
		thread(Thread{ID: 101, ThreadType: "VoteUpdate", VoteResult: ptr(10), VotedBy: &bob,
			Comments: []Comment{comment(1, 0, bob, "system", len("CONFIDENTIAL Bob Example voted 10"))}}),
		thread(Thread{ID: 102, ThreadType: "VoteUpdate", VoteResult: ptr(-5), VotedBy: &alice,
			Comments: []Comment{comment(1, 0, alice, "system", len("CONFIDENTIAL voted -5"))}}),
		thread(Thread{ID: 103, ThreadType: "VoteUpdate", VoteResult: ptr(0), VotedBy: &carol, Comments: []Comment{}}),
		thread(Thread{ID: 104, ThreadType: "RefUpdate", RefNewHeadCommit: strings.Repeat("d", 40), RefUpdatedBy: &alice,
			Comments: []Comment{comment(1, 0, alice, "system", len("CONFIDENTIAL pushed 2 commits"))}}),
		thread(Thread{ID: 105, Status: "active", HasFileContext: true,
			IterFirst: ptr(1), IterSecond: ptr(3), OrigIterFirst: ptr(1), OrigIterSecond: ptr(2), ChangeTrackingID: ptr(7),
			Comments: []Comment{
				comment(1, 0, bob, "text", len("CONFIDENTIAL héllo ✓")), // bytes, not runes
				comment(2, 1, alice, "text", len("CONFIDENTIAL a\nbé")), // JSON escapes are decoded before counting
				deleted,
				comment(4, 0, alice, "codeChange", len("CONFIDENTIAL suggestion")),
				{ID: 5, ParentID: 4, Author: alice},
				{ID: 6, Author: alice, ContentLength: len("CONFIDENTIAL untyped")},
			}}),
		thread(Thread{ID: 106, Status: "fixed", HasFileContext: true, IterFirst: ptr(2), IterSecond: ptr(2), ChangeTrackingID: ptr(0),
			Comments: []Comment{comment(1, 0, bob, "text", len("CONFIDENTIAL"))}}),
		thread(Thread{ID: 107, Comments: []Comment{comment(1, 0, carol, "text", len("CONFIDENTIAL general remark"))}}),
		thread(Thread{ID: 108, IsDeleted: true, Status: "closed", Comments: []Comment{}}),
	}
	if len(got) != len(want) {
		t.Fatalf("got %d threads, want %d", len(got), len(want))
	}
	for i := range want {
		assertEqual(t, fmt.Sprintf("thread %d", want[i].ID), got[i], want[i])
	}
	if n := got[4].Comments[0].ContentLength; n != 23 {
		t.Errorf("multi-byte comment length = %d, want 23 bytes", n)
	}
	assertNoSecret(t, body, got)
	assertEqual(t, "query", rec.all()[0].Query, url.Values{"api-version": {"7.1"}})
}

func TestGetCommit(t *testing.T) {
	sha := strings.Repeat("ab", 20)
	body := `{"treeId":"tree1","commitId":"` + sha + `","author":{"name":"Alice Example","email":"alice@example.com","date":"2026-11-24T18:00:00Z"},
	  "committer":{"name":"Bob Example","email":"bob@example.com","date":"2026-11-25T09:00:00.5Z"},
	  "comment":"CONFIDENTIAL commit message","parents":["p1","p2"],"url":"https://x","push":{"pushId":1,"date":"2026-11-25T09:00:01Z"}}`
	const path = devAPI + "/git/repositories/repo-1/commits/"
	c, rec := newClient(t, devOrg, 0, serve(map[string]string{path + sha: body}))
	got, err := c.GetCommit(ctx, "repo-1", sha)
	if err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "commit", *got, Commit{
		ID: sha, TreeID: "tree1", Parents: []string{"p1", "p2"},
		AuthorName: "Alice Example", AuthorEmail: "alice@example.com", AuthorDate: time.Date(2026, 11, 24, 18, 0, 0, 0, time.UTC),
		CommitterName: "Bob Example", CommitterEmail: "bob@example.com", CommitterDate: time.Date(2026, 11, 25, 9, 0, 0, 500000000, time.UTC),
	})
	assertNoSecret(t, body, got)
	assertEqual(t, "calls", rec.all(), []call{{
		Host: "dev.azure.com", Path: path + sha, RawPath: "/contoso/My%20Project/_apis/git/repositories/repo-1/commits/" + sha,
		Accept: "application/json", Query: url.Values{"api-version": {"7.1"}},
	}})
}
