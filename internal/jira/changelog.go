package jira

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"ee-analytics/internal/httpx"
)

// ChangeItem is one field change. From/To are ids (status id, account id, project id; "" when
// null) and FromString/ToString their display values; for an issue move, the "Key" item carries
// the old and new issue keys in FromString/ToString. All four values are blanked for the
// free-text fields summary, description, environment, comment and attachment, whose values
// would be issue content.
type ChangeItem struct{ Field, FieldID, FieldType, From, FromString, To, ToString string }

// ChangeHistory is one changelog entry: the changes one author made at one instant (UTC).
type ChangeHistory struct {
	ID       string
	Created  time.Time
	AuthorID string
	Items    []ChangeItem
}

// Changelog is the change history of one issue.
type Changelog struct {
	Histories []ChangeHistory // ascending by Created, then numeric ID
	Truncated bool            // true when the source could not return the complete history
}

type historyJSON struct {
	ID      str    `json:"id"`
	Created jtime  `json:"created"` // string per issue, epoch milliseconds in bulk
	Author  entity `json:"author"`
	Items   []struct {
		Field      string `json:"field"`
		FieldID    string `json:"fieldId"`
		FieldType  string `json:"fieldtype"`
		From       str    `json:"from"`
		FromString str    `json:"fromString"`
		To         str    `json:"to"`
		ToString   str    `json:"toString"`
	} `json:"items"`
}

// contentFields are the fields whose change values are free text and therefore never kept.
var contentFields = map[string]bool{"summary": true, "description": true, "environment": true, "comment": true, "attachment": true}

var issueIDRe = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)

func (h historyJSON) history() ChangeHistory {
	out := ChangeHistory{ID: string(h.ID), Created: h.Created.Time, AuthorID: h.Author.user(), Items: make([]ChangeItem, len(h.Items))}
	for i, it := range h.Items {
		out.Items[i] = ChangeItem{Field: it.Field, FieldID: it.FieldID, FieldType: it.FieldType}
		if !contentFields[strings.ToLower(it.Field)] && !contentFields[strings.ToLower(it.FieldID)] {
			ci := &out.Items[i]
			ci.From, ci.FromString, ci.To, ci.ToString = string(it.From), string(it.FromString), string(it.To), string(it.ToString)
		}
	}
	return out
}

// newChangelog orders histories by time then numeric id, drops entries delivered twice and,
// when fieldIDs is not empty, keeps only the items of those fields (and the histories that
// still have items). An item without fieldId (older Data Center) is matched by its field name.
func newChangelog(raw []historyJSON, truncated bool, fieldIDs []string) *Changelog {
	hs := make([]ChangeHistory, 0, len(raw))
	for _, r := range raw {
		h := r.history()
		if len(fieldIDs) > 0 {
			h.Items = slices.DeleteFunc(h.Items, func(it ChangeItem) bool {
				return !slices.ContainsFunc(fieldIDs, func(id string) bool { return strings.EqualFold(id, cmp.Or(it.FieldID, it.Field)) })
			})
			if len(h.Items) == 0 {
				continue
			}
		}
		hs = append(hs, h)
	}
	slices.SortStableFunc(hs, func(a, b ChangeHistory) int {
		return cmp.Or(a.Created.Compare(b.Created), compareIDs(a.ID, b.ID))
	})
	hs = slices.CompactFunc(hs, func(a, b ChangeHistory) bool { return a.ID != "" && a.ID == b.ID })
	return &Changelog{Histories: hs, Truncated: truncated}
}

// compareIDs orders ids numerically ("9" before "10"), falling back to string order.
func compareIDs(a, b string) int {
	x, errA := strconv.ParseUint(a, 10, 64)
	y, errB := strconv.ParseUint(b, 10, 64)
	if errA != nil || errB != nil {
		return strings.Compare(a, b)
	}
	return cmp.Compare(x, y)
}

// IssueChangelog returns the change history of one issue, paging until it is complete. Data
// Center versions without changelog paging may embed only part of a long history; what exists is
// returned with Truncated set.
func (c *Client) IssueChangelog(ctx context.Context, issueIDOrKey string) (*Changelog, error) {
	return c.issueChangelog(ctx, issueIDOrKey, nil)
}

func (c *Client) issueChangelog(ctx context.Context, issueIDOrKey string, fieldIDs []string) (*Changelog, error) {
	id, err := segment(issueIDOrKey)
	if err != nil {
		return nil, err
	}
	root, cloud, err := c.api(ctx)
	if err != nil {
		return nil, err
	}
	if cloud || !c.noPagedChangelog.Load() {
		raw, complete, err := paged[historyJSON](ctx, c, root+"/issue/"+id+"/changelog")
		if err == nil {
			return newChangelog(raw, !complete, fieldIDs), nil
		}
		if cloud || !(httpx.IsStatus(err, http.StatusNotFound, http.StatusMethodNotAllowed) || errors.Is(err, errNotPaged)) {
			return nil, err
		}
	}
	// Older Data Center: the changelog only comes embedded in the issue, possibly cut short.
	var out struct {
		Changelog struct {
			Total     int           `json:"total"`
			Histories []historyJSON `json:"histories"`
		} `json:"changelog"`
	}
	if err := c.get(ctx, root+"/issue/"+id, url.Values{"expand": {"changelog"}, "fields": {"none"}}, &out); err != nil {
		return nil, err
	}
	c.noPagedChangelog.Store(true) // the issue exists, so it is the paged endpoint that is missing
	return newChangelog(out.Changelog.Histories, out.Changelog.Total > len(out.Changelog.Histories), fieldIDs), nil
}

// BulkChangelogs returns complete histories keyed by issue id for every requested id (ids with no
// history map to an empty, non-truncated Changelog). Cloud uses bulkfetch in chunks of ≤1000 ids;
// Data Center falls back to per-issue calls. fieldIDs may be nil (all fields).
//
// issueIDs must be numeric issue ids, not keys: bulkfetch answers by id only. With fieldIDs,
// histories keep only the items of those fields on both deployments (Cloud also filters
// server-side when at most 10 field ids are given). A Data Center history the server cut short
// is returned with Truncated set; any failing issue fails the whole call.
func (c *Client) BulkChangelogs(ctx context.Context, issueIDs []string, fieldIDs []string) (map[string]*Changelog, error) {
	ids, requested := make([]string, 0, len(issueIDs)), make(map[string]bool, len(issueIDs))
	for _, id := range issueIDs {
		if !issueIDRe.MatchString(id) {
			return nil, fmt.Errorf("jira: BulkChangelogs needs numeric issue ids, got %q", clip(id))
		}
		if !requested[id] {
			requested[id] = true
			ids = append(ids, id)
		}
	}
	out := make(map[string]*Changelog, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	_, cloud, err := c.api(ctx)
	if err != nil {
		return nil, err
	}
	if !cloud {
		if err := c.eachIssueChangelog(ctx, ids, fieldIDs, out); err != nil {
			return nil, err
		}
		return out, nil
	}
	raw := make(map[string][]historyJSON, len(ids))
	for chunk := range slices.Chunk(ids, bulkChunk) {
		body := struct {
			IssueIDs      []string `json:"issueIdsOrKeys"`
			FieldIDs      []string `json:"fieldIds,omitempty"`
			MaxResults    int      `json:"maxResults"`
			NextPageToken string   `json:"nextPageToken,omitempty"`
		}{IssueIDs: chunk, MaxResults: 1000}
		if len(fieldIDs) <= bulkFieldIDs {
			body.FieldIDs = fieldIDs
		}
		for {
			var p struct {
				Logs []struct {
					IssueID   str           `json:"issueId"`
					Histories []historyJSON `json:"changeHistories"`
				} `json:"issueChangeLogs"`
				NextPageToken string `json:"nextPageToken"`
			}
			if err := c.post(ctx, apiV3+"/changelog/bulkfetch", body, &p); err != nil {
				return nil, err
			}
			for _, l := range p.Logs { // the same issue may continue on a later page
				if id := string(l.IssueID); requested[id] {
					raw[id] = append(raw[id], l.Histories...)
				}
			}
			if p.NextPageToken == "" {
				break
			}
			if p.NextPageToken == body.NextPageToken {
				return nil, errors.New("jira: changelog bulkfetch returned the same page token twice")
			}
			body.NextPageToken = p.NextPageToken
		}
	}
	for _, id := range ids {
		out[id] = newChangelog(raw[id], false, fieldIDs)
	}
	return out, nil
}

// eachIssueChangelog fills out with per-issue changelogs using a few parallel workers; the
// shared httpx client still bounds the request rate.
func (c *Client) eachIssueChangelog(ctx context.Context, ids, fieldIDs []string, out map[string]*Changelog) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		next     = make(chan string)
	)
	for range min(dcBulkWorkers, len(ids)) {
		wg.Go(func() {
			for id := range next {
				cl, err := c.issueChangelog(ctx, id, fieldIDs)
				mu.Lock()
				if err == nil {
					out[id] = cl
				} else if firstErr == nil {
					firstErr = fmt.Errorf("jira: changelog of issue %s: %w", id, err)
					cancel()
				}
				mu.Unlock()
			}
		})
	}
feed:
	for _, id := range ids {
		select {
		case next <- id:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err() // the caller's context ended before every id was handed out
}
