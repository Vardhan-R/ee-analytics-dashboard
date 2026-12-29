// Package graph is a read-only Microsoft Graph client for the reporting
// hierarchy: user lookup, paged direct reports, and a deterministic
// breadth-first traversal of everyone below a root manager.
//
// All traffic goes through the supplied httpx client, which owns the host
// allowlist and the credentials. An @odata.nextLink is followed only through
// that same client, so a link to a foreign origin is refused before any
// request (or token) leaves the process. Nothing here looks at display names.
package graph

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"ee-analytics/internal/httpx"
)

const (
	defaultBaseURL = "https://graph.microsoft.com/v1.0"
	userSelect     = "id,displayName,jobTitle,mail,userPrincipalName,accountEnabled,userType"
	userODataType  = "#microsoft.graph.user"
	maxPageSize    = 999
)

// Options configures a Client.
type Options struct {
	HTTP     *httpx.Client
	BaseURL  string // default "https://graph.microsoft.com/v1.0"
	PageSize int    // $top, default 999 (tests use small values)
}

// Client reads users and reporting lines from Microsoft Graph. It is safe for concurrent use.
type Client struct {
	http *httpx.Client
	base string
	top  int
}

// New validates the options and builds a client.
func New(opts Options) (*Client, error) {
	if opts.HTTP == nil {
		return nil, errors.New("graph: an HTTP client is required")
	}
	u, err := parseBase(opts.BaseURL)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(u.String(), "/")
	if !opts.HTTP.HostAllowed(base) {
		return nil, fmt.Errorf("graph: the HTTP client does not allow the base URL host %q", u.Host)
	}
	top := opts.PageSize
	if top <= 0 || top > maxPageSize {
		top = maxPageSize
	}
	return &Client{http: opts.HTTP, base: base, top: top}, nil
}

func parseBase(raw string) (*url.URL, error) {
	u, err := url.Parse(cmp.Or(raw, defaultBaseURL))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("graph: base URL must be an absolute http(s) URL without credentials, query or fragment")
	}
	return u, nil
}

// AllowedHosts returns the host of the base URL ("graph.microsoft.com" by
// default) for the httpx allowlist; a non-default port is kept so that only
// that origin is reachable.
func AllowedHosts(baseURL string) ([]string, error) {
	u, err := parseBase(baseURL)
	if err != nil {
		return nil, err
	}
	if port := u.Port(); port == "" || (port == "443" && u.Scheme == "https") || (port == "80" && u.Scheme == "http") {
		return []string{strings.ToLower(u.Hostname())}, nil
	}
	return []string{strings.ToLower(u.Host)}, nil
}

// User is the subset of a Graph user needed to build the hierarchy.
type User struct {
	ID, DisplayName, JobTitle, Mail, UPN string
	UserType                             string
	AccountEnabled                       *bool // nil when not returned
}

// ErrNotFound is wrapped when Graph answers 404/410: no such user.
var ErrNotFound = errors.New("graph: user not found")

// ErrForbidden is wrapped when Graph answers 403 (Authorization_RequestDenied):
// the token lacks a permission, as opposed to the user not existing.
var ErrForbidden = errors.New("graph: insufficient privileges")

// wireObject is the JSON shape of a directory object as selected by userSelect.
type wireObject struct {
	ODataType      string `json:"@odata.type"`
	ID             string `json:"id"`
	DisplayName    string `json:"displayName"`
	JobTitle       string `json:"jobTitle"`
	Mail           string `json:"mail"`
	UPN            string `json:"userPrincipalName"`
	UserType       string `json:"userType"`
	AccountEnabled *bool  `json:"accountEnabled"`
}

func (w wireObject) user() User {
	return User{
		ID: w.ID, DisplayName: w.DisplayName, JobTitle: w.JobTitle, Mail: w.Mail, UPN: w.UPN,
		UserType: w.UserType, AccountEnabled: w.AccountEnabled,
	}
}

// segment validates an object id or UPN and escapes it as one URL path segment.
func segment(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" || v == "." || v == ".." || strings.ContainsAny(v, `/?#\`) || strings.ContainsFunc(v, unicode.IsControl) {
		return "", fmt.Errorf("graph: invalid user identifier %q: it must be an object id or a UPN without '/', '?' or '#'", v)
	}
	return url.PathEscape(v), nil
}

// classify maps the statuses of this client's own requests onto the sentinel
// errors. A status that originated elsewhere (say, a token endpoint behind
// the authorizer) is left alone, as is 401: an invalid token is not a missing
// permission and must abort instead of being recorded per user.
func (c *Client) classify(err error) error {
	var se *httpx.StatusError
	if !errors.As(err, &se) || se.Service != c.http.Name() {
		return err
	}
	switch se.Status {
	case http.StatusNotFound, http.StatusGone:
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	case http.StatusForbidden:
		return fmt.Errorf("%w: %w", ErrForbidden, err)
	}
	return err
}

// GetUser fetches one user by object id or UPN. The error wraps ErrNotFound
// or ErrForbidden when Graph answers 404 or 403.
func (c *Client) GetUser(ctx context.Context, idOrUPN string) (*User, error) {
	seg, err := segment(idOrUPN)
	if err != nil {
		return nil, err
	}
	var w wireObject
	if _, err := c.http.GetJSON(ctx, c.base+"/users/"+seg, url.Values{"$select": {userSelect}}, &w); err != nil {
		return nil, c.classify(err)
	}
	if w.ID == "" {
		return nil, errors.New("graph: user response carries no id")
	}
	u := w.user()
	return &u, nil
}

// DirectReport is one entry of a manager's directReports collection.
type DirectReport struct {
	User
	ODataType string // e.g. "#microsoft.graph.user", "#microsoft.graph.orgContact"
}

// DirectReports streams every non-empty page (following @odata.nextLink) to
// fn, in server order; an error from fn stops the paging and is returned.
func (c *Client) DirectReports(ctx context.Context, userID string, fn func(page []DirectReport) error) error {
	_, err := c.directReports(ctx, userID, fn)
	return err
}

// directReports also reports how many page requests were issued (retries not counted).
func (c *Client) directReports(ctx context.Context, userID string, fn func(page []DirectReport) error) (requests int, err error) {
	seg, err := segment(userID)
	if err != nil {
		return 0, err
	}
	next := c.base + "/users/" + seg + "/directReports"
	query := url.Values{"$select": {userSelect}, "$top": {strconv.Itoa(c.top)}}
	seen := map[string]bool{}
	for next != "" {
		if seen[next] {
			return requests, errors.New("graph: directReports paging loop (@odata.nextLink repeats)")
		}
		seen[next] = true
		var page struct {
			Value []wireObject `json:"value"`
			Next  string       `json:"@odata.nextLink"`
		}
		requests++
		if _, err := c.http.GetJSON(ctx, next, query, &page); err != nil {
			return requests, c.classify(err)
		}
		if len(page.Value) > 0 {
			reports := make([]DirectReport, len(page.Value))
			for i, w := range page.Value {
				reports[i] = DirectReport{User: w.user(), ODataType: w.ODataType}
			}
			if err := fn(reports); err != nil {
				return requests, err
			}
		}
		// The next link is absolute and complete. It goes back through the same
		// client, whose allowlist refuses any other origin before sending.
		next, query = page.Next, nil
	}
	return requests, nil
}
