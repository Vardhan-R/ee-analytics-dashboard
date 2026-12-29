package jira

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"ee-analytics/internal/httpx"
)

// Issue is the analytics view of an issue: identifiers, classification and timestamps (UTC),
// never free-text content.
type Issue struct {
	ID, Key                              string
	ProjectID, ProjectKey                string
	IssueTypeID, IssueTypeName           string
	StatusID, StatusName, StatusCategory string
	ResolutionID, ResolutionName         string
	ResolutionDate                       *time.Time
	Created, Updated                     time.Time
	PriorityID, PriorityName             string
	Labels                               []string
	AssigneeID                           string
	// Custom holds the raw JSON of each requested custom field that was present in the response
	// (JSON null is kept as the literal `null`; a field missing from the response has no map entry).
	Custom map[string]json.RawMessage
}

// SearchRequest is a JQL query plus the custom fields to return.
type SearchRequest struct {
	JQL          string
	CustomFields []string // e.g. "customfield_10118"; standard fields are always requested
}

// standardFields are the only system fields ever requested.
var standardFields = []string{
	"project", "issuetype", "status", "resolution", "resolutiondate",
	"created", "updated", "priority", "labels", "assignee",
}

var customFieldRe = regexp.MustCompile(`^customfield_[0-9]+$`)

// fieldList returns the fields to request. Only customfield_N ids are accepted on top of the
// standard set, so content fields (summary, description, comment, "*all") cannot be requested.
func fieldList(custom []string) ([]string, error) {
	fields := slices.Clone(standardFields)
	for _, f := range custom {
		if !customFieldRe.MatchString(f) {
			return nil, fmt.Errorf("jira: %q is not a custom field id (expected customfield_<number>)", clip(f))
		}
		if !slices.Contains(fields, f) {
			fields = append(fields, f)
		}
	}
	return fields, nil
}

type issueJSON struct {
	ID     str                        `json:"id"`
	Key    string                     `json:"key"`
	Fields map[string]json.RawMessage `json:"fields"`
}

func (j issueJSON) issue(custom []string) (Issue, error) {
	var (
		project, issueType, status, resolution, priority, assignee entity
		resolved, created, updated                                 jtime
		labels                                                     []string
	)
	for name, dst := range map[string]any{
		"project": &project, "issuetype": &issueType, "status": &status, "resolution": &resolution,
		"priority": &priority, "assignee": &assignee, "labels": &labels,
		"resolutiondate": &resolved, "created": &created, "updated": &updated,
	} {
		if raw, ok := j.Fields[name]; ok {
			if err := json.Unmarshal(raw, dst); err != nil {
				return Issue{}, fmt.Errorf("jira: issue %s: field %s: %w", j.Key, name, err)
			}
		}
	}
	is := Issue{
		ID: string(j.ID), Key: j.Key,
		ProjectID: string(project.ID), ProjectKey: project.Key,
		IssueTypeID: string(issueType.ID), IssueTypeName: issueType.Name,
		StatusID: string(status.ID), StatusName: status.Name, StatusCategory: status.Category.Key,
		ResolutionID: string(resolution.ID), ResolutionName: resolution.Name,
		Created: created.Time, Updated: updated.Time,
		PriorityID: string(priority.ID), PriorityName: priority.Name,
		Labels: labels, AssigneeID: assignee.user(),
	}
	if !resolved.IsZero() {
		is.ResolutionDate = &resolved.Time
	}
	for _, f := range custom {
		if raw, ok := j.Fields[f]; ok {
			if is.Custom == nil {
				is.Custom = map[string]json.RawMessage{}
			}
			is.Custom[f] = raw
		}
	}
	return is, nil
}

// emit converts one page and hands it to fn; empty pages are not delivered.
func emit(raw []issueJSON, custom []string, fn func([]Issue) error) error {
	if len(raw) == 0 {
		return nil
	}
	issues := make([]Issue, len(raw))
	for i, j := range raw {
		var err error
		if issues[i], err = j.issue(custom); err != nil {
			return err
		}
	}
	return fn(issues)
}

// Search streams pages to fn; stops on fn error. Never requests description/comment/summary fields.
//
// Cloud pages by token: a token rejected with HTTP 400 yields an error wrapping ErrCursorExpired
// after earlier pages were already delivered. Data Center pages by startAt, so the JQL should
// carry a stable ORDER BY. A query without matches never calls fn.
func (c *Client) Search(ctx context.Context, req SearchRequest, fn func(page []Issue) error) error {
	if fn == nil {
		return errors.New("jira: Search needs a page callback")
	}
	fields, err := fieldList(req.CustomFields)
	if err != nil {
		return err
	}
	root, cloud, err := c.api(ctx)
	if err != nil {
		return err
	}
	if !cloud {
		q := url.Values{"jql": {req.JQL}, "fields": {strings.Join(fields, ",")}, "maxResults": {strconv.Itoa(c.pageSize)}}
		for start := 0; ; {
			q.Set("startAt", strconv.Itoa(start))
			var p struct {
				Total  int         `json:"total"`
				Issues []issueJSON `json:"issues"`
			}
			if err := c.get(ctx, root+"/search", q, &p); err != nil {
				return err
			}
			if err := emit(p.Issues, req.CustomFields, fn); err != nil {
				return err
			}
			if start += len(p.Issues); len(p.Issues) == 0 || start >= p.Total {
				return nil
			}
		}
	}
	body := struct {
		JQL           string   `json:"jql"`
		MaxResults    int      `json:"maxResults"`
		Fields        []string `json:"fields"`
		NextPageToken string   `json:"nextPageToken,omitempty"`
	}{JQL: req.JQL, MaxResults: c.pageSize, Fields: fields}
	for {
		var p struct {
			Issues        []issueJSON `json:"issues"`
			NextPageToken string      `json:"nextPageToken"`
			IsLast        bool        `json:"isLast"`
		}
		if err := c.post(ctx, root+"/search/jql", body, &p); err != nil {
			if body.NextPageToken != "" && httpx.IsStatus(err, http.StatusBadRequest) {
				return fmt.Errorf("%w: %w", ErrCursorExpired, err)
			}
			return err
		}
		if err := emit(p.Issues, req.CustomFields, fn); err != nil {
			return err
		}
		switch {
		case p.IsLast || p.NextPageToken == "":
			return nil
		case p.NextPageToken == body.NextPageToken:
			return errors.New("jira: search returned the same page token twice")
		}
		body.NextPageToken = p.NextPageToken
	}
}

// Count returns the number of issues matching jql: approximate on Cloud, exact on Data Center.
func (c *Client) Count(ctx context.Context, jql string) (int64, error) {
	root, cloud, err := c.api(ctx)
	if err != nil {
		return 0, err
	}
	var out struct {
		Count int64 `json:"count"`
		Total int64 `json:"total"`
	}
	if cloud {
		err = c.post(ctx, root+"/search/approximate-count", map[string]string{"jql": jql}, &out)
		return out.Count, err
	}
	err = c.get(ctx, root+"/search", url.Values{"jql": {jql}, "startAt": {"0"}, "maxResults": {"0"}}, &out)
	return out.Total, err
}

// GetIssue fetches one issue by id or key with the standard fields plus customFields.
func (c *Client) GetIssue(ctx context.Context, idOrKey string, customFields []string) (*Issue, error) {
	id, err := segment(idOrKey)
	if err != nil {
		return nil, err
	}
	fields, err := fieldList(customFields)
	if err != nil {
		return nil, err
	}
	root, _, err := c.api(ctx)
	if err != nil {
		return nil, err
	}
	var raw issueJSON
	if err := c.get(ctx, root+"/issue/"+id, url.Values{"fields": {strings.Join(fields, ",")}}, &raw); err != nil {
		return nil, err
	}
	is, err := raw.issue(customFields)
	if err != nil {
		return nil, err
	}
	return &is, nil
}
