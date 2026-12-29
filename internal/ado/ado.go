// Package ado is a read-only client for the Azure DevOps Services REST API:
// Git repositories, pull requests and their review history, identities, and
// pipeline builds with their artifacts.
//
// Every call is a GET sent through an *httpx.Client, which owns credentials,
// the host allowlist, pacing and retries; this package never sees a secret.
// Confidential free text (pull-request titles and descriptions, comment
// bodies, commit messages) is never decoded: no struct here has a field for it.
package ado

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"ee-analytics/internal/httpx"
)

const (
	apiVersion          = "7.1"
	containerAPIVersion = "7.1-preview.4"
	defaultPageSize     = 100
	maxPageSize         = 1000
	identityBatch       = 50
	continuationHeader  = "x-ms-continuationtoken"
	// anonymousID is the identity connectionData reports for a request that
	// carried no usable credentials.
	anonymousID = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
)

var (
	orgNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,48}[a-z0-9])?$`)
	guidRE    = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	shaRE     = regexp.MustCompile(`^[0-9a-fA-F]{4,64}$`)
)

// orgRef is a parsed organisation URL plus whatever followed it.
type orgRef struct {
	name                      string   // lower-cased organisation name
	apiURL, apiHost           string   // https://dev.azure.com/{org} or https://{org}.visualstudio.com
	identityURL, identityHost string   // https://vssps.dev.azure.com/{org} or https://{org}.vssps.visualstudio.com
	rest                      []string // unescaped path segments after the organisation, DefaultCollection removed
	extra                     bool     // a query or fragment was present
}

// parseOrg recognises the two Azure DevOps Services URL forms. Its errors never
// echo the input, which may embed credentials.
func parseOrg(raw string) (orgRef, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	switch {
	case err != nil:
		return orgRef{}, errors.New("ado: malformed URL")
	case u.Scheme != "https":
		return orgRef{}, errors.New("ado: URL must use https")
	case u.User != nil:
		return orgRef{}, errors.New("ado: URL must not embed a user name or credentials")
	case u.Port() != "":
		return orgRef{}, errors.New("ado: URL must not carry a port")
	}
	var segs []string
	for s := range strings.SplitSeq(u.EscapedPath(), "/") {
		if s == "" {
			continue
		}
		v, err := url.PathUnescape(s)
		if err != nil {
			return orgRef{}, errors.New("ado: malformed URL path")
		}
		segs = append(segs, v)
	}
	o := orgRef{extra: u.RawQuery != "" || u.ForceQuery || u.Fragment != ""}
	switch host := strings.ToLower(u.Hostname()); {
	case host == "dev.azure.com" && len(segs) > 0:
		o.name, segs = strings.ToLower(segs[0]), segs[1:]
		o.apiHost, o.identityHost = host, "vssps.dev.azure.com"
		o.apiURL, o.identityURL = "https://"+o.apiHost+"/"+o.name, "https://"+o.identityHost+"/"+o.name
	case strings.HasSuffix(host, ".visualstudio.com"):
		o.name = strings.TrimSuffix(host, ".visualstudio.com")
		o.apiHost, o.identityHost = host, o.name+".vssps.visualstudio.com"
		o.apiURL, o.identityURL = "https://"+o.apiHost, "https://"+o.identityHost
	default:
		return orgRef{}, errors.New("ado: not an Azure DevOps organisation URL (want https://dev.azure.com/{org} or https://{org}.visualstudio.com)")
	}
	if !orgNameRE.MatchString(o.name) {
		return orgRef{}, errors.New("ado: invalid organisation name in URL")
	}
	if len(segs) > 0 && strings.EqualFold(segs[0], "DefaultCollection") {
		segs = segs[1:]
	}
	o.rest = segs
	return o, nil
}

// parseOrgURL is parseOrg for a bare organisation URL: nothing may follow it.
func parseOrgURL(raw string) (orgRef, error) {
	o, err := parseOrg(raw)
	if err == nil && (len(o.rest) > 0 || o.extra) {
		err = errors.New("ado: organisation URL must not carry a project path, query or fragment")
	}
	return o, err
}

// AllowedHosts returns the host names an httpx.Client must allow for this
// organisation URL (API host first, then the identity host) and the
// lower-cased organisation name. It rejects non-HTTPS URLs, embedded
// credentials and anything that is not https://dev.azure.com/{org} or
// https://{org}.visualstudio.com (a trailing /DefaultCollection is tolerated).
func AllowedHosts(orgURL string) (hosts []string, org string, err error) {
	o, err := parseOrgURL(orgURL)
	if err != nil {
		return nil, "", err
	}
	return []string{o.apiHost, o.identityHost}, o.name, nil
}

// ParseRepoURL understands https://{org}.visualstudio.com/{project}/_git/{repo}
// and https://dev.azure.com/{org}/{project}/_git/{repo}, optionally with a
// DefaultCollection segment after the organisation. Anything after the
// repository (path, query, fragment) is ignored; a user@ prefix is rejected.
// It returns the canonical organisation URL (lower-cased, no DefaultCollection)
// and the unescaped project and repository names.
func ParseRepoURL(raw string) (orgURL, project, repo string, err error) {
	o, err := parseOrg(raw)
	if err != nil {
		return "", "", "", err
	}
	if len(o.rest) < 3 || !strings.EqualFold(o.rest[1], "_git") || checkProject(o.rest[0]) != nil || checkSegment(o.rest[2]) != nil {
		return "", "", "", errors.New("ado: repository URL must look like {organisation URL}/{project}/_git/{repository}")
	}
	return o.apiURL, o.rest[0], o.rest[2], nil
}

// checkSegment rejects values that could change the structure of a URL path
// even after escaping: empty, dot segments, separators and control characters.
func checkSegment(s string) error {
	bad := s == "" || s == "." || s == ".." ||
		strings.ContainsFunc(s, func(r rune) bool { return r == '/' || r == '\\' || r < 0x20 || r == 0x7f })
	if bad {
		return fmt.Errorf("ado: %q cannot be used as a URL path segment", s)
	}
	return nil
}

// checkProject is checkSegment plus the rule that keeps a project name from
// being read as a reserved route such as _apis or _git.
func checkProject(s string) error {
	if strings.HasPrefix(s, "_") {
		return fmt.Errorf("ado: invalid project name %q", s)
	}
	return checkSegment(s)
}

// endpoint appends path segments to base, validating and escaping each one so
// that remote-supplied IDs cannot alter the host or the path structure.
func endpoint(base string, segs ...string) (string, error) {
	var b strings.Builder
	b.WriteString(base)
	for _, s := range segs {
		if err := checkSegment(s); err != nil {
			return "", err
		}
		b.WriteByte('/')
		b.WriteString(url.PathEscape(s))
	}
	return b.String(), nil
}

// decimal renders a numeric ID as a path segment, rejecting non-positive values.
func decimal(what string, n int64) (string, error) {
	if n <= 0 {
		return "", fmt.Errorf("ado: invalid %s %d", what, n)
	}
	return strconv.FormatInt(n, 10), nil
}

// Options configures a Client.
type Options struct {
	OrganisationURL string        // https://dev.azure.com/{org} or https://{org}.visualstudio.com
	Project         string        // project name or ID
	HTTP            *httpx.Client // must allow the hosts reported by AllowedHosts
	PageSize        int           // default 100 for PRs (max 1000), used as $top
}

// Client reads one project of one Azure DevOps organisation. It is safe for
// concurrent use.
type Client struct {
	http        *httpx.Client
	org         string
	orgURL      string // organisation-scoped API base
	projectURL  string // project-scoped API base
	identityURL string // identity service base
	pageSize    int
}

// New validates the options and builds a Client. It fails early when the HTTP
// client would refuse the API or identity host.
func New(opts Options) (*Client, error) {
	o, err := parseOrgURL(opts.OrganisationURL)
	if err != nil {
		return nil, err
	}
	if opts.HTTP == nil {
		return nil, errors.New("ado: Options.HTTP is required")
	}
	if err := checkProject(opts.Project); err != nil {
		return nil, err
	}
	for _, base := range []string{o.apiURL, o.identityURL} {
		if !opts.HTTP.HostAllowed(base) {
			return nil, fmt.Errorf("ado: the HTTP client does not allow %s (build it with AllowedHosts)", base)
		}
	}
	size := opts.PageSize
	if size <= 0 {
		size = defaultPageSize
	}
	return &Client{
		http:        opts.HTTP,
		org:         o.name,
		orgURL:      o.apiURL,
		projectURL:  o.apiURL + "/" + url.PathEscape(opts.Project),
		identityURL: o.identityURL,
		pageSize:    min(size, maxPageSize),
	}, nil
}

// Organisation returns the lower-cased organisation name.
func (c *Client) Organisation() string { return c.org }

// get performs a GET with the default api-version (unless q sets one) and
// decodes the JSON reply into out.
func (c *Client) get(ctx context.Context, rawURL string, q url.Values, out any) (http.Header, error) {
	if q == nil {
		q = url.Values{}
	}
	if !q.Has("api-version") {
		q.Set("api-version", apiVersion)
	}
	return c.http.GetJSON(ctx, rawURL, q, out)
}

// CheckAuth asks the organisation who the caller is. connectionData answers
// 200 with the anonymous identity when credentials are missing or unusable;
// that case is reported as a 401 httpx.StatusError so httpx.IsAuth matches it.
func (c *Client) CheckAuth(ctx context.Context) (userID, displayName string, err error) {
	u := c.orgURL + "/_apis/connectionData"
	var out struct {
		User struct {
			ID   string `json:"id"`
			Name string `json:"providerDisplayName"`
		} `json:"authenticatedUser"`
	}
	// No api-version: the resource is preview-only and rejects a plain "7.1".
	if _, err := c.http.GetJSON(ctx, u, nil, &out); err != nil {
		return "", "", fmt.Errorf("ado: check authentication: %w", err)
	}
	if out.User.ID == "" || strings.EqualFold(out.User.ID, anonymousID) {
		return "", "", fmt.Errorf("ado: check authentication: %w", &httpx.StatusError{
			Service: c.http.Name(), Method: http.MethodGet, URL: u, Status: http.StatusUnauthorized,
			Snippet: "not authenticated: the server answered 200 with the anonymous identity (credentials missing, invalid or expired)",
		})
	}
	return out.User.ID, out.User.Name, nil
}

// listOf is the {count, value: […]} envelope of most list endpoints.
type listOf[W any] struct {
	Value []W `json:"value"`
}

// mapSlice converts decoded wire values; the result is never nil.
func mapSlice[W, T any](in []W, f func(W) T) []T {
	out := make([]T, len(in))
	for i, w := range in {
		out[i] = f(w)
	}
	return out
}

// tokenPages walks an endpoint that pages with the x-ms-continuationtoken
// response header, calling fn once per non-empty page.
func tokenPages[W, T any](ctx context.Context, c *Client, what, rawURL string, q url.Values, conv func(W) T, fn func([]T) error) error {
	for token := ""; ; {
		var out listOf[W]
		hdr, err := c.get(ctx, rawURL, q, &out)
		if err != nil {
			return fmt.Errorf("ado: %s: %w", what, err)
		}
		if len(out.Value) > 0 {
			if err := fn(mapSlice(out.Value, conv)); err != nil {
				return err
			}
		}
		next := hdr.Get(continuationHeader)
		if next == "" {
			return nil
		}
		if next == token {
			return fmt.Errorf("ado: %s: continuation token did not advance", what)
		}
		token = next
		q.Set("continuationToken", token)
	}
}

// timestamp decodes Azure DevOps date-times: RFC 3339 with any number of
// fractional digits (the service sends seven), with or without a zone. JSON
// null, "" and the .NET zero date decode to the zero time.
type timestamp struct{ time.Time }

func (t *timestamp) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New("ado: timestamp is not a JSON string")
	}
	v, err := parseTime(s)
	t.Time = v
	return err
}

// ptr returns nil for an absent timestamp.
func (t timestamp) ptr() *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t.Time
}

func parseTime(s string) (time.Time, error) {
	if s = strings.TrimSpace(s); s == "" {
		return time.Time{}, nil
	}
	// time.Parse accepts a fractional second even where the layout has none.
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05"} {
		if v, err := time.Parse(layout, s); err == nil {
			if v.Year() <= 1 {
				return time.Time{}, nil
			}
			return v.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("ado: unrecognised timestamp %q", s)
}

// lowerBound and upperBound format the edges of a time window in whole
// seconds, rounding outwards so that the window never shrinks.
func lowerBound(t time.Time) string { return t.UTC().Truncate(time.Second).Format(time.RFC3339) }

func upperBound(t time.Time) string {
	t = t.UTC()
	if floor := t.Truncate(time.Second); !floor.Equal(t) {
		t = floor.Add(time.Second)
	}
	return t.Format(time.RFC3339)
}

// scalar decodes a JSON string, number or boolean into its text form, either
// bare or wrapped the way Azure DevOps property bags wrap values:
// {"$type":"System.String","$value":"VoteUpdate"}. Anything else decodes to "".
type scalar string

func (s *scalar) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '{' {
		var w struct {
			Value json.RawMessage `json:"$value"`
		}
		if err := json.Unmarshal(b, &w); err != nil {
			return err
		}
		b = w.Value
	}
	switch {
	case len(b) == 0 || b[0] == 'n' || b[0] == '{' || b[0] == '[':
		*s = ""
	case b[0] == '"':
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*s = scalar(v)
	default:
		*s = scalar(b)
	}
	return nil
}

// int reads the value as a decimal integer.
func (s scalar) int() (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(string(s)), 10, 64)
	return n, err == nil
}

// textLen decodes a JSON string and keeps only its length in bytes, so that
// confidential text never outlives decoding.
type textLen int

func (l *textLen) UnmarshalJSON(b []byte) error {
	var s string
	_ = json.Unmarshal(b, &s) // null or a non-string counts as empty
	*l = textLen(len(s))
	return nil
}
