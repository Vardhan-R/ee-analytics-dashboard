// Package jira is a read-only client for the Jira REST API used by the analytics scraper.
//
// It speaks Jira Cloud (REST v3: token-paged JQL search, approximate counts, bulk changelog
// fetch) and Jira Data Center / Server (REST v2: startAt paging), detecting the deployment once
// through serverInfo. All traffic goes through an *httpx.Client supplied by the caller, which
// owns credentials, the host allowlist, HTTPS enforcement, retries and the read-only method
// policy. The client never requests or keeps summary, description, comment or attachment
// content.
package jira

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ee-analytics/internal/httpx"
)

// Deployment is the flavour of Jira behind a site URL.
type Deployment string

// Supported deployments. Jira Server is treated as Data Center (same REST v2 API).
const (
	Cloud      Deployment = "cloud"
	DataCenter Deployment = "datacenter"
)

const (
	apiV3 = "/rest/api/3" // Cloud
	apiV2 = "/rest/api/2" // Data Center / Server

	maxPageSize   = 100  // Jira caps pages at 100 once fields are requested
	bulkChunk     = 1000 // issues per changelog bulkfetch request
	bulkFieldIDs  = 10   // field ids per changelog bulkfetch request
	dcBulkWorkers = 4    // parallel per-issue changelog calls on Data Center
)

// ErrCursorExpired reports that a Cloud search page token was rejected (HTTP 400) in the middle
// of a paged search; the caller should replay its bounded window from the start.
var ErrCursorExpired = errors.New("jira: search cursor expired")

// errNotPaged marks a 200 response that is not a startAt-paged envelope.
var errNotPaged = errors.New("jira: response is not a paged list")

// AllowedHosts returns the single host an httpx.Client must allow for the site; rejects non-HTTPS
// (except loopback http when allowLocal is true), userinfo, and malformed URLs.
func AllowedHosts(siteURL string, allowLocal bool) ([]string, error) {
	u, err := parseSite(siteURL, allowLocal)
	if err != nil {
		return nil, err
	}
	return []string{u.Host}, nil
}

// ReadOnlyPOSTPaths lists the POST endpoints that are pure reads and must be whitelisted in httpx.
func ReadOnlyPOSTPaths() []string {
	return []string{apiV3 + "/search/jql", apiV3 + "/search/approximate-count", apiV3 + "/changelog/bulkfetch"}
}

var sitePathRe = regexp.MustCompile(`^(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*/?$`)

// parseSite validates a site URL and normalises it to a lower-case host and a context path
// without trailing slash. Error messages never echo the input (it may carry credentials).
func parseSite(siteURL string, allowLocal bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(siteURL))
	switch {
	case err != nil || u.Hostname() == "" || u.Opaque != "":
		return nil, errors.New("jira: site URL is malformed (expected e.g. https://example.atlassian.net)")
	case u.User != nil:
		return nil, errors.New("jira: site URL must not contain credentials")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || !sitePathRe.MatchString(u.Path):
		return nil, errors.New("jira: site URL must be a plain base URL without query, fragment or escaped path")
	case u.Scheme == "https", u.Scheme == "http" && allowLocal && isLoopback(u.Hostname()):
	default:
		return nil, fmt.Errorf("jira: site URL for %q must use https", u.Hostname())
	}
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}

// Options configures a Client.
type Options struct {
	SiteURL  string        // e.g. https://example.atlassian.net (a Data Center context path is allowed)
	HTTP     *httpx.Client // must allow the site host and, for Cloud, ReadOnlyPOSTPaths
	PageSize int           // default 100, which is also the maximum
}

// Client is a read-only Jira client; it is safe for concurrent use.
type Client struct {
	http     *httpx.Client
	base     string // scheme://host[/context], no trailing slash
	pageSize int

	mu   sync.Mutex // guards info
	info *ServerInfo

	noPagedChangelog atomic.Bool // Data Center without /issue/{id}/changelog
}

// New validates the options. No request is made until the first call.
func New(opts Options) (*Client, error) {
	if opts.HTTP == nil {
		return nil, errors.New("jira: Options.HTTP is required")
	}
	u, err := parseSite(opts.SiteURL, true)
	if err != nil {
		return nil, err
	}
	base := u.Scheme + "://" + u.Host + u.Path
	if !opts.HTTP.HostAllowed(base) {
		return nil, fmt.Errorf("jira: site %q is refused by the HTTP client (host allowlist / HTTPS-only)", u.Host)
	}
	size := opts.PageSize
	if size <= 0 || size > maxPageSize {
		size = maxPageSize
	}
	return &Client{http: opts.HTTP, base: base, pageSize: size}, nil
}

// ServerInfo describes the Jira instance.
type ServerInfo struct {
	Deployment     Deployment
	DeploymentType string // raw value
	Version        string
	BaseURL        string
}

// ServerInfo detects the deployment (REST v3 first, v2 when v3 does not exist) and caches the
// result; every other call uses it lazily. Failures are not cached.
func (c *Client) ServerInfo(ctx context.Context) (*ServerInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.info == nil {
		var raw struct {
			DeploymentType string `json:"deploymentType"`
			Version        string `json:"version"`
			BaseURL        string `json:"baseUrl"`
		}
		err := c.get(ctx, apiV3+"/serverInfo", nil, &raw)
		if httpx.IsStatus(err, http.StatusNotFound) {
			err = c.get(ctx, apiV2+"/serverInfo", nil, &raw)
		}
		if err != nil {
			return nil, fmt.Errorf("jira: detect deployment: %w", err)
		}
		if raw.DeploymentType == "" && raw.Version == "" {
			return nil, errors.New("jira: detect deployment: serverInfo carries neither deploymentType nor version")
		}
		info := &ServerInfo{Deployment: DataCenter, DeploymentType: raw.DeploymentType, Version: raw.Version, BaseURL: raw.BaseURL}
		if strings.EqualFold(raw.DeploymentType, "Cloud") {
			info.Deployment = Cloud
		}
		c.info = info
	}
	info := *c.info
	return &info, nil
}

// api returns the REST root of the detected deployment.
func (c *Client) api(ctx context.Context) (root string, cloud bool, err error) {
	info, err := c.ServerInfo(ctx)
	if err != nil {
		return "", false, err
	}
	if info.Deployment == Cloud {
		return apiV3, true, nil
	}
	return apiV2, false, nil
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	_, err := c.http.GetJSON(ctx, c.base+path, q, out)
	return err
}

// post sends one of the whitelisted read-only POSTs; path is always a constant.
func (c *Client) post(ctx context.Context, path string, body, out any) error {
	_, err := c.http.PostJSON(ctx, c.base+path, body, out)
	return err
}

var segmentRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)

// segment returns a remote-supplied id or key as one URL path segment. Jira ids and keys only
// use letters, digits, "_" and "-"; anything else (slashes, dots, escapes, query characters)
// is refused so that remote data can never change the host or the path structure.
func segment(s string) (string, error) {
	if !segmentRe.MatchString(s) {
		return "", fmt.Errorf("jira: invalid id or key %q", clip(s))
	}
	return url.PathEscape(s), nil
}

// page is the startAt-paged envelope of project search and changelogs.
type page[T any] struct {
	Total  *int  `json:"total"`
	IsLast *bool `json:"isLast"`
	Values []T   `json:"values"`
}

// paged collects every item of a startAt-paged GET. It stops on isLast, when the reported total
// is reached, or on an empty page; complete is false when the server stopped returning items
// before its own total.
func paged[T any](ctx context.Context, c *Client, path string) (items []T, complete bool, err error) {
	q := url.Values{"maxResults": {strconv.Itoa(c.pageSize)}}
	for {
		q.Set("startAt", strconv.Itoa(len(items)))
		var p page[T]
		if err := c.get(ctx, path, q, &p); err != nil {
			return nil, false, err
		}
		if p.Values == nil && p.Total == nil && p.IsLast == nil {
			return nil, false, errNotPaged
		}
		items = append(items, p.Values...)
		switch {
		case p.IsLast != nil && *p.IsLast, p.Total != nil && len(items) >= *p.Total:
			return items, true, nil
		case len(p.Values) == 0:
			return items, p.Total == nil, nil
		}
	}
}

// str decodes a JSON string, number or null into a string: ids are strings on most endpoints
// but numbers on a few, and change item values are frequently null.
type str string

func (s *str) UnmarshalJSON(b []byte) error {
	switch {
	case len(b) == 0 || string(b) == "null":
		*s = ""
	case b[0] == '"':
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*s = str(v)
	case b[0] == '{' || b[0] == '[':
		return errors.New("jira: expected a string or number, got an object or array")
	default:
		*s = str(b)
	}
	return nil
}

// jtime decodes a Jira timestamp (ISO-8601 string or epoch milliseconds) into UTC; null and ""
// leave it zero.
type jtime struct{ time.Time }

func (t *jtime) UnmarshalJSON(b []byte) error {
	var s str
	if err := s.UnmarshalJSON(b); err != nil || s == "" {
		t.Time = time.Time{}
		return err
	}
	v, err := parseTime(string(s))
	t.Time = v
	return err
}

// parseTime understands the offsets Jira emits ("-0400", "-04:00", "Z"), with or without
// fractional seconds, and epoch milliseconds (bulk changelog). The result is in UTC.
func parseTime(s string) (time.Time, error) {
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.UnixMilli(ms).UTC(), nil
	}
	for _, layout := range []string{"2006-01-02T15:04:05Z0700", "2006-01-02T15:04:05Z07:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("jira: unrecognised timestamp %q", clip(s))
}

// entity is the superset of the small objects Jira returns for projects, users, statuses,
// issue types, resolutions, priorities and fields; members that do not apply stay zero.
type entity struct {
	ID          str    `json:"id"`
	Key         string `json:"key"`
	Name        string `json:"name"`
	AccountID   string `json:"accountId"`
	DisplayName string `json:"displayName"`
	TimeZone    string `json:"timeZone"`
	TypeKey     string `json:"projectTypeKey"`
	Style       string `json:"style"`
	Subtask     bool   `json:"subtask"`
	Custom      bool   `json:"custom"`
	Category    struct {
		Key string `json:"key"`
	} `json:"statusCategory"`
	Scope struct {
		Project struct {
			ID str `json:"id"`
		} `json:"project"`
	} `json:"scope"`
	Schema struct {
		Type   string `json:"type"`
		Items  string `json:"items"`
		Custom string `json:"custom"`
	} `json:"schema"`
	Statuses []entity `json:"statuses"`
}

// user is the stable user identifier: accountId on Cloud, key (or name) on Data Center.
func (e entity) user() string { return cmp.Or(e.AccountID, e.Key, e.Name) }

func (e entity) scope() string { return string(e.Scope.Project.ID) }
