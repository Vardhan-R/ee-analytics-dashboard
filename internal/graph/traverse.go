package graph

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"ee-analytics/internal/httpx"
)

// Node is one descendant of the root.
type Node struct {
	User      User
	ManagerID string // Entra object id of the manager under which the node was first reached
	Depth     int    // 1 = direct report of the root
}

// Anomaly records something the traversal saw but could not treat as a plain
// reporting line. For "permission_denied" and "not_found" SubjectID is the
// manager whose direct reports could not be read and ManagerID is that
// manager's own manager; for "truncated" SubjectID is the first user left out.
type Anomaly struct {
	Kind      string // "cycle" | "duplicate_edge" | "non_user" | "permission_denied" | "not_found" | "truncated"
	SubjectID string
	ManagerID string
	Detail    string
}

// Hierarchy is the result of a traversal.
type Hierarchy struct {
	Root      User
	Nodes     []Node    // every distinct descendant exactly once, root excluded, deterministic order (depth, then manager id, then user id)
	Anomalies []Anomaly // deterministic order: breadth-first discovery (depth, then manager id, then subject id)
	Complete  bool      // false when any subtree could not be read (permission_denied / not_found / truncated)
	Requests  int       // Graph requests issued: the root lookup plus every directReports page (retries not counted)
}

// TraverseOptions bounds a traversal.
type TraverseOptions struct {
	MaxConcurrent int // bounded workers per BFS level (default 4)
	MaxNodes      int // safety cap (default 20000); exceeding it stops traversal with a "truncated" anomaly and Complete=false
}

// Traverse resolves the root (by object id or UPN/e-mail) and walks all
// direct reports breadth-first, through every manager regardless of activity.
//
// The visited set is keyed by object id. A user reached again under a
// different manager stays under the first one (shallowest depth, then lowest
// manager id) and the extra edge is recorded as "duplicate_edge"; an edge
// back to the root or to an ancestor is a "cycle" and is not followed;
// non-user objects are recorded as "non_user" and not traversed. A 403 on one
// manager's direct reports records "permission_denied", a 404 (user deleted
// during the walk) records "not_found"; both clear Complete and the walk
// continues with the rest. Any other error aborts with that error, and a
// failure to resolve the root is returned as an error wrapping ErrNotFound or
// ErrForbidden.
//
// Each level is fetched by a bounded worker pool but merged sequentially in
// sorted order, so identical inputs give identical results regardless of
// goroutine scheduling.
func (c *Client) Traverse(ctx context.Context, root string, opts TraverseOptions) (*Hierarchy, error) {
	workers, maxNodes := opts.MaxConcurrent, opts.MaxNodes
	if workers <= 0 {
		workers = 4
	}
	if maxNodes <= 0 {
		maxNodes = 20000
	}
	rootUser, err := c.GetUser(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("graph: resolve hierarchy root: %w", err)
	}
	h := &Hierarchy{Root: *rootUser, Complete: true, Requests: 1}
	parent := map[string]string{rootUser.ID: ""} // visited set: object id → manager it was first reached under
	level := []string{rootUser.ID}               // managers to expand, sorted by id
	for depth := 1; len(level) > 0; depth++ {
		fetched, err := c.fetchLevel(ctx, level, workers)
		if err != nil {
			return nil, err
		}
		for _, f := range fetched {
			h.Requests += f.requests
		}
		var next []string
		for i, manager := range level {
			f := fetched[i]
			if f.kind != "" {
				h.Complete = false
				h.Anomalies = append(h.Anomalies, Anomaly{Kind: f.kind, SubjectID: manager, ManagerID: parent[manager], Detail: f.detail})
			}
			for _, r := range f.reports {
				anomaly := Anomaly{SubjectID: r.ID, ManagerID: manager}
				switch first, visited := parent[r.ID]; {
				case r.ODataType != "" && !strings.EqualFold(r.ODataType, userODataType):
					anomaly.Kind, anomaly.Detail = "non_user", r.ODataType
				case visited && isAncestor(parent, r.ID, manager):
					anomaly.Kind, anomaly.Detail = "cycle", "edge back to the root or an ancestor; not followed"
				case visited:
					anomaly.Kind, anomaly.Detail = "duplicate_edge", "kept under manager "+first
				case len(h.Nodes) >= maxNodes:
					anomaly.Kind, anomaly.Detail = "truncated", "MaxNodes "+strconv.Itoa(maxNodes)+" reached; traversal stopped"
					h.Anomalies, h.Complete = append(h.Anomalies, anomaly), false
					return h, nil
				default:
					parent[r.ID] = manager
					h.Nodes = append(h.Nodes, Node{User: r.User, ManagerID: manager, Depth: depth})
					next = append(next, r.ID)
					continue
				}
				h.Anomalies = append(h.Anomalies, anomaly)
			}
		}
		slices.Sort(next)
		level = next
	}
	return h, nil
}

// isAncestor reports whether id is of itself or lies on of's chain of managers up to the root.
func isAncestor(parent map[string]string, id, of string) bool {
	for cur := of; cur != ""; cur = parent[cur] {
		if cur == id {
			return true
		}
	}
	return false
}

// fetched is what one manager's directReports yielded.
type fetched struct {
	reports      []DirectReport // sorted by id, one entry per id
	requests     int
	kind, detail string // anomaly when the collection could not be read to the end
	err          error  // anything else: aborts the traversal
}

// fetchLevel reads the direct reports of every manager of a level with a
// bounded worker pool. Results are index-aligned with level, so the caller's
// merge does not depend on completion order.
func (c *Client) fetchLevel(ctx context.Context, level []string, workers int) ([]fetched, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	out := make([]fetched, len(level))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(workers, len(level)) {
		wg.Go(func() {
			for i := range jobs {
				if out[i] = c.fetch(ctx, level[i]); out[i].err != nil {
					cancel() // abort the level: the remaining lookups fail fast without a request
				}
			}
		})
	}
	for i := range level {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	var first error // the first failure in level order, preferring a cause over our own cancellation
	for _, f := range out {
		if f.err != nil && (first == nil || errors.Is(first, context.Canceled) && !errors.Is(f.err, context.Canceled)) {
			first = f.err
		}
	}
	return out, first
}

var graphCodeRE = regexp.MustCompile(`"code"\s*:\s*"([A-Za-z0-9_.]{1,64})"`)

func (c *Client) fetch(ctx context.Context, managerID string) (f fetched) {
	var err error
	f.requests, err = c.directReports(ctx, managerID, func(page []DirectReport) error {
		for _, r := range page {
			if r.ID == "" {
				return errors.New("graph: directReports returned an object without an id")
			}
		}
		f.reports = append(f.reports, page...)
		return nil
	})
	switch {
	case errors.Is(err, ErrForbidden):
		f.kind = "permission_denied"
	case errors.Is(err, ErrNotFound):
		f.kind = "not_found"
	default:
		f.err = err
	}
	var se *httpx.StatusError
	if f.kind != "" && errors.As(err, &se) {
		f.detail = "directReports: HTTP " + strconv.Itoa(se.Status)
		if m := graphCodeRE.FindStringSubmatch(se.Snippet); m != nil {
			f.detail += " " + m[1]
		}
	}
	// Pages read before a failure are kept; Complete=false tells the caller the list may be partial.
	slices.SortStableFunc(f.reports, func(a, b DirectReport) int { return strings.Compare(a.ID, b.ID) })
	f.reports = slices.CompactFunc(f.reports, func(a, b DirectReport) bool { return a.ID == b.ID })
	return f
}
