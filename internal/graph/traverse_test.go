package graph

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"ee-analytics/internal/httpx"
)

// cleanTree builds a three-level organisation without irregularities:
//
//	root ─┬─ a ─┬─ a1 ─┬─ a1a
//	      │     │      └─ a1b
//	      │     ├─ a2
//	      │     └─ a3
//	      ├─ b ─── b1 ─── b1a
//	      └─ c
//
// Users are registered out of id order so that sorting is the code's doing.
func cleanTree(t *testing.T) *fakeGraph {
	f := newFakeGraph(t)
	f.user("root", "")
	for _, e := range [][2]string{
		{"c", "root"}, {"a", "root"}, {"b", "root"},
		{"a3", "a"}, {"a1", "a"}, {"a2", "a"}, {"b1", "b"},
		{"a1b", "a1"}, {"a1a", "a1"}, {"b1a", "b1"},
	} {
		f.user(e[0], e[1])
	}
	return f
}

// messyTree adds every irregularity the traversal must survive:
//
//	a1  also lists root        cycle (report → root)
//	b1a lists b                cycle (report → ancestor)
//	b   also lists a2          duplicate edge (a2 stays under a)
//	c   lists an orgContact    non-user object
//	a3  directReports → 403    unreadable subtree
func messyTree(t *testing.T) *fakeGraph {
	f := cleanTree(t)
	f.edge("a1", "root")
	f.edge("b1a", "b")
	f.edge("b", "a2")
	f.object("c", map[string]any{"@odata.type": "#microsoft.graph.orgContact", "id": "contact-1", "displayName": "External Contact"})
	f.set(func() { f.status["a3/directReports"] = http.StatusForbidden })
	return f
}

// shape renders nodes as "depth manager>id" for readable comparisons.
func shape(h *Hierarchy) []string {
	out := make([]string, len(h.Nodes))
	for i, n := range h.Nodes {
		out[i] = fmt.Sprintf("%d %s>%s", n.Depth, n.ManagerID, n.User.ID)
	}
	return out
}

var cleanShape = []string{
	"1 root>a", "1 root>b", "1 root>c",
	"2 a>a1", "2 a>a2", "2 a>a3", "2 b>b1",
	"3 a1>a1a", "3 a1>a1b", "3 b1>b1a",
}

func TestTraverseCleanTree(t *testing.T) {
	f := cleanTree(t)
	f.set(func() { f.objects["a"]["accountEnabled"] = false }) // an inactive manager is still walked through
	h, err := f.client(t, 2).Traverse(context.Background(), "ROOT@example.com", TraverseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(shape(h), cleanShape) {
		t.Fatalf("nodes = %q", shape(h))
	}
	if !h.Complete || len(h.Anomalies) != 0 {
		t.Fatalf("complete=%v anomalies=%+v", h.Complete, h.Anomalies)
	}
	if h.Root.ID != "root" || h.Root.UPN != "root@example.com" {
		t.Fatalf("root = %+v", h.Root)
	}
	a := h.Nodes[0].User
	if a.ID != "a" || a.UPN != "a@example.com" || a.UserType != "Member" || a.AccountEnabled == nil || *a.AccountEnabled {
		t.Fatalf("node a = %+v", a)
	}
	// root lookup + root (3 reports, 2 pages) + a (2 pages) + a1, a2, a3, b, b1, c, a1a, a1b, b1a (1 page each)
	if h.Requests != 14 || f.requests() != 14 {
		t.Fatalf("requests: reported %d, served %d, want 14", h.Requests, f.requests())
	}
}

func TestTraverseMessyTree(t *testing.T) {
	f := messyTree(t)
	h, err := f.client(t, 2).Traverse(context.Background(), "root", TraverseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Same people as the clean tree: every irregular edge is reported, none adds or moves a node.
	if !reflect.DeepEqual(shape(h), cleanShape) {
		t.Fatalf("nodes = %q", shape(h))
	}
	wantAnomalies := []Anomaly{
		{Kind: "duplicate_edge", SubjectID: "a2", ManagerID: "b", Detail: "kept under manager a"},
		{Kind: "non_user", SubjectID: "contact-1", ManagerID: "c", Detail: "#microsoft.graph.orgContact"},
		{Kind: "cycle", SubjectID: "root", ManagerID: "a1", Detail: "edge back to the root or an ancestor; not followed"},
		{Kind: "permission_denied", SubjectID: "a3", ManagerID: "a", Detail: "directReports: HTTP 403 Authorization_RequestDenied"},
		{Kind: "cycle", SubjectID: "b", ManagerID: "b1a", Detail: "edge back to the root or an ancestor; not followed"},
	}
	if !reflect.DeepEqual(h.Anomalies, wantAnomalies) {
		t.Fatalf("anomalies = %+v", h.Anomalies)
	}
	if h.Complete {
		t.Fatal("a 403 subtree must clear Complete")
	}
	seen := map[string]bool{}
	for _, n := range h.Nodes {
		if n.User.ID == h.Root.ID || n.User.ID == "contact-1" {
			t.Fatalf("%q must not be a node", n.User.ID)
		}
		if seen[n.User.ID] {
			t.Fatalf("%q appears twice", n.User.ID)
		}
		seen[n.User.ID] = true
	}
	if !slices.IsSortedFunc(h.Nodes, func(x, y Node) int {
		return strings.Compare(fmt.Sprintf("%04d|%s|%s", x.Depth, x.ManagerID, x.User.ID), fmt.Sprintf("%04d|%s|%s", y.Depth, y.ManagerID, y.User.ID))
	}) {
		t.Fatalf("nodes are not ordered by depth, manager id, user id: %q", shape(h))
	}
	// The clean tree's 14 requests plus one more page for a1's third entry.
	if h.Requests != 15 || f.requests() != 15 {
		t.Fatalf("requests: reported %d, served %d, want 15", h.Requests, f.requests())
	}
}

func TestTraverseIsDeterministic(t *testing.T) {
	f := messyTree(t)
	f.set(func() { f.status["b1a/directReports"] = http.StatusNotFound })
	f.jitter.Store(true)
	c := f.client(t, 1) // one entry per page: the most requests, the most interleavings
	want, err := c.Traverse(context.Background(), "root", TraverseOptions{MaxConcurrent: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(want.Nodes) != len(cleanShape) || len(want.Anomalies) != 5 {
		t.Fatalf("unexpected baseline: %q %+v", shape(want), want.Anomalies)
	}
	for i := range 20 {
		got, err := c.Traverse(context.Background(), "root", TraverseOptions{MaxConcurrent: 8})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("run %d differs:\n got %q %+v\nwant %q %+v", i, shape(got), got.Anomalies, shape(want), want.Anomalies)
		}
	}
}

func TestTraverseTruncatesAtMaxNodes(t *testing.T) {
	f := messyTree(t)
	h, err := f.client(t, 2).Traverse(context.Background(), "root", TraverseOptions{MaxNodes: 4})
	if err != nil {
		t.Fatal(err)
	}
	if want := cleanShape[:4]; !reflect.DeepEqual(shape(h), want) {
		t.Fatalf("nodes = %q, want %q", shape(h), want)
	}
	last := h.Anomalies[len(h.Anomalies)-1]
	if last.Kind != "truncated" || last.SubjectID != "a2" || last.ManagerID != "a" || !strings.Contains(last.Detail, "MaxNodes 4") {
		t.Fatalf("last anomaly = %+v", last)
	}
	if h.Complete {
		t.Fatal("a truncated traversal is not complete")
	}
	// Exactly at the cap nothing is cut.
	f = cleanTree(t)
	if h, err = f.client(t, 2).Traverse(context.Background(), "root", TraverseOptions{MaxNodes: len(cleanShape)}); err != nil || !h.Complete || len(h.Nodes) != len(cleanShape) {
		t.Fatalf("at the cap: %v complete=%v nodes=%d", err, h.Complete, len(h.Nodes))
	}
}

func TestTraverseRootErrors(t *testing.T) {
	f := cleanTree(t)
	f.set(func() { f.status["locked@example.com"] = http.StatusForbidden })
	c := f.client(t, 2)
	if h, err := c.Traverse(context.Background(), "nobody@example.com", TraverseOptions{}); h != nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown root: %v, %v", h, err)
	}
	if h, err := c.Traverse(context.Background(), "locked@example.com", TraverseOptions{}); h != nil || !errors.Is(err, ErrForbidden) {
		t.Fatalf("forbidden root: %v, %v", h, err)
	}
	if h, err := c.Traverse(context.Background(), "a/b", TraverseOptions{}); h != nil || err == nil {
		t.Fatalf("invalid root: %v, %v", h, err)
	}
	if n := f.requests(); n != 2 {
		t.Fatalf("want one request per resolvable attempt, got %d", n)
	}
}

func TestTraverseRecordsUnreadableSubtrees(t *testing.T) {
	f := cleanTree(t)
	f.set(func() { f.status["a1/directReports"] = http.StatusNotFound }) // deleted while the walk was under way
	h, err := f.client(t, 2).Traverse(context.Background(), "root", TraverseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := []Anomaly{{Kind: "not_found", SubjectID: "a1", ManagerID: "a", Detail: "directReports: HTTP 404 Request_ResourceNotFound"}}
	if !reflect.DeepEqual(h.Anomalies, want) || h.Complete {
		t.Fatalf("complete=%v anomalies=%+v", h.Complete, h.Anomalies)
	}
	if got, want := shape(h), []string{"1 root>a", "1 root>b", "1 root>c", "2 a>a1", "2 a>a2", "2 a>a3", "2 b>b1", "3 b1>b1a"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("the other subtrees must still be walked: %q", got)
	}

	// Even the root's own reports being unreadable is a recorded gap, not an error.
	f = cleanTree(t)
	f.set(func() { f.status["root/directReports"] = http.StatusForbidden })
	h, err = f.client(t, 2).Traverse(context.Background(), "root", TraverseOptions{})
	if err != nil || h.Complete || len(h.Nodes) != 0 || len(h.Anomalies) != 1 ||
		h.Anomalies[0] != (Anomaly{Kind: "permission_denied", SubjectID: "root", Detail: "directReports: HTTP 403 Authorization_RequestDenied"}) {
		t.Fatalf("err=%v hierarchy=%+v", err, h)
	}

	// A failure part-way through a manager's pages keeps what was read and flags the gap.
	f = cleanTree(t)
	f.set(func() { f.nextLink["a"] = f.srv.URL + "/v1.0/users/a3/directReports?$select=" + userSelect + "&$top=2" })
	f.set(func() { f.status["a3/directReports"] = http.StatusForbidden })
	h, err = f.client(t, 2).Traverse(context.Background(), "root", TraverseOptions{})
	if err != nil || h.Complete || !slices.Contains(shape(h), "2 a>a1") || slices.Contains(shape(h), "2 a>a2") {
		t.Fatalf("err=%v nodes=%q", err, shape(h))
	}
}

func TestTraverseAbortsOnOtherErrors(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusInternalServerError, http.StatusBadRequest} {
		f := cleanTree(t)
		f.set(func() { f.status["b/directReports"] = status })
		h, err := f.client(t, 2).Traverse(context.Background(), "root", TraverseOptions{MaxConcurrent: 8})
		if h != nil || !httpx.IsStatus(err, status) || errors.Is(err, ErrForbidden) || errors.Is(err, ErrNotFound) {
			t.Fatalf("HTTP %d: want the traversal aborted with that status, got %v, %v", status, h, err)
		}
	}

	// A next link leaving the allowed origin aborts as well.
	f := cleanTree(t)
	f.set(func() { f.nextLink["a"] = "https://graph.example.net/v1.0/users/a/directReports?$skiptoken=x" })
	if h, err := f.client(t, 2).Traverse(context.Background(), "root", TraverseOptions{}); h != nil || !errors.Is(err, httpx.ErrHostNotAllowed) {
		t.Fatalf("foreign next link: %v, %v", h, err)
	}

	// So does a status that did not come from Graph itself (here: a token endpoint behind the
	// authorizer answering 404), which must never be read as "user not found".
	f = cleanTree(t)
	var applied atomic.Int32
	hosts, _ := AllowedHosts(f.srv.URL)
	hc, err := httpx.New(httpx.Options{
		Name: "graph", AllowedHosts: hosts, AllowInsecureLocal: true, RatePerSecond: 1e6, MaxRetries: -1,
		Auth: httpx.AuthorizerFunc(func(_ context.Context, r *http.Request) error {
			if applied.Add(1) > 3 {
				return &httpx.StatusError{Service: "token-endpoint", Method: "POST", Status: http.StatusNotFound}
			}
			r.Header.Set("Authorization", "Bearer "+testToken)
			return nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{HTTP: hc, BaseURL: f.srv.URL + "/v1.0", PageSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if h, err := c.Traverse(context.Background(), "root", TraverseOptions{}); h != nil || err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign status: %v, %v", h, err)
	}

	// So does a cancelled context.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if h, err := cleanTree(t).client(t, 2).Traverse(ctx, "root", TraverseOptions{}); h != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v, %v", h, err)
	}
}

func TestTraverseSelfReferenceAndRepeatedEntries(t *testing.T) {
	f := newFakeGraph(t)
	f.user("root", "")
	f.user("a", "root")
	f.edge("a", "a")    // reports to itself
	f.edge("root", "a") // the same entry served twice (e.g. on two pages)
	f.user("b", "a")
	f.object("a", map[string]any{"id": "no-type"}) // no @odata.type: taken as a user
	h, err := f.client(t, 1).Traverse(context.Background(), "root", TraverseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := shape(h), []string{"1 root>a", "2 a>b", "2 a>no-type"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("nodes = %q", got)
	}
	want := []Anomaly{{Kind: "cycle", SubjectID: "a", ManagerID: "a", Detail: "edge back to the root or an ancestor; not followed"}}
	if !reflect.DeepEqual(h.Anomalies, want) || !h.Complete {
		t.Fatalf("complete=%v anomalies=%+v", h.Complete, h.Anomalies)
	}

	// An entry without an id cannot be keyed: the traversal refuses to guess.
	f.object("b", map[string]any{"id": "", "@odata.type": "#microsoft.graph.user"})
	if h, err := f.client(t, 1).Traverse(context.Background(), "root", TraverseOptions{}); h != nil || err == nil || !strings.Contains(err.Error(), "without an id") {
		t.Fatalf("missing id: %v, %v", h, err)
	}
}

// Object ids are GUIDs, unrelated to the shape of the organisation: a level must be
// ordered by manager id even when the managers were discovered in another order.
func TestTraverseOrdersEachLevelByManagerID(t *testing.T) {
	f := newFakeGraph(t)
	f.user("root", "")
	f.user("a", "root")
	f.user("b", "root")
	f.user("z", "a") // discovered first (under a) ...
	f.user("m", "b") // ... but m sorts before z
	f.user("z1", "z")
	f.user("m1", "m")
	f.user("shared", "z")
	f.edge("m", "shared") // listed under both: stays under m, the lower manager id of that level
	h, err := f.client(t, 5).Traverse(context.Background(), "root", TraverseOptions{MaxConcurrent: 2})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"1 root>a", "1 root>b", "2 a>z", "2 b>m", "3 m>m1", "3 m>shared", "3 z>z1"}
	if !reflect.DeepEqual(shape(h), want) {
		t.Fatalf("nodes = %q", shape(h))
	}
	wantAnomalies := []Anomaly{{Kind: "duplicate_edge", SubjectID: "shared", ManagerID: "z", Detail: "kept under manager m"}}
	if !reflect.DeepEqual(h.Anomalies, wantAnomalies) || !h.Complete {
		t.Fatalf("complete=%v anomalies=%+v", h.Complete, h.Anomalies)
	}
}

func TestTraverseFollowsMembershipChanges(t *testing.T) {
	f := cleanTree(t)
	c := f.client(t, 2)
	manager := func(h *Hierarchy, id string) (string, int) {
		t.Helper()
		for _, n := range h.Nodes {
			if n.User.ID == id {
				return n.ManagerID, n.Depth
			}
		}
		t.Fatalf("%s is not in the hierarchy", id)
		return "", 0
	}
	before, err := c.Traverse(context.Background(), "root", TraverseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if m, d := manager(before, "b1"); m != "b" || d != 2 {
		t.Fatalf("before: b1 under %s at depth %d", m, d)
	}

	f.move("b1", "b", "c")  // a sideways move
	f.move("a1", "a", "b1") // a manager moves, taking the subtree along
	after, err := c.Traverse(context.Background(), "root", TraverseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]struct {
		manager string
		depth   int
	}{"b1": {"c", 2}, "a1": {"b1", 3}, "a1a": {"a1", 4}, "b1a": {"b1", 3}, "a2": {"a", 2}} {
		if m, d := manager(after, id); m != want.manager || d != want.depth {
			t.Errorf("after: %s under %s at depth %d, want %s at %d", id, m, d, want.manager, want.depth)
		}
	}
	if len(after.Nodes) != len(before.Nodes) || !after.Complete || len(after.Anomalies) != 0 {
		t.Fatalf("after: %d nodes, complete=%v, anomalies=%+v", len(after.Nodes), after.Complete, after.Anomalies)
	}
	if want := []string{
		"1 root>a", "1 root>b", "1 root>c",
		"2 a>a2", "2 a>a3", "2 c>b1",
		"3 b1>a1", "3 b1>b1a",
		"4 a1>a1a", "4 a1>a1b",
	}; !reflect.DeepEqual(shape(after), want) {
		t.Fatalf("after = %q", shape(after))
	}
}
