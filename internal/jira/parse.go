package jira

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"ee-analytics/internal/redact"
)

// Option is one value of a select-list custom field.
type Option struct{ ID, Value string }

func isNull(raw json.RawMessage) bool {
	s := bytes.TrimSpace(raw)
	return len(s) == 0 || string(s) == "null"
}

// ParseOption decodes a single-select value; (nil,nil) for JSON null or empty input.
func ParseOption(raw json.RawMessage) (*Option, error) {
	if isNull(raw) {
		return nil, nil
	}
	var o struct {
		ID    str `json:"id"`
		Value str `json:"value"`
	}
	if bytes.TrimSpace(raw)[0] != '{' || json.Unmarshal(raw, &o) != nil || o.ID == "" && o.Value == "" {
		return nil, errors.New("jira: not a select option (expected an object with id and value)")
	}
	return &Option{ID: string(o.ID), Value: string(o.Value)}, nil
}

// ParseOptions decodes a multi-select value; (nil,nil) for JSON null; also accepts a single object.
func ParseOptions(raw json.RawMessage) ([]Option, error) {
	if isNull(raw) {
		return nil, nil
	}
	// Decode into a fresh slice: seeding it with raw would let the decoder reuse raw's backing array for the
	// first element and overwrite the caller's bytes.
	var items []json.RawMessage
	if bytes.TrimSpace(raw)[0] == '[' {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, errors.New("jira: not a list of select options")
		}
	} else {
		items = []json.RawMessage{raw}
	}
	out := make([]Option, 0, len(items))
	for _, item := range items {
		o, err := ParseOption(item)
		if err != nil {
			return nil, err
		}
		if o != nil {
			out = append(out, *o)
		}
	}
	return out, nil
}

const (
	keyPattern   = `[A-Za-z][A-Za-z0-9_]*-[1-9][0-9]*`
	issueShapes  = "/browse/KEY-123, /issues/KEY-123, /projects/KEY/issues/KEY-123, /jira/software/projects/KEY/issues/KEY-123, /jira/software/[c/]projects/KEY/boards/N[/backlog]?selectedIssue=KEY-123, /jira/servicedesk/projects/KEY/queues/custom/N/KEY-123"
	searchShapes = "/issues/?jql=…, /jira/software/[c/]projects/KEY/issues/?jql=…, /secure/IssueNavigator.jspa?jql=…"
	projectPath  = `(?:/jira/[a-z-]+(?:/c)?)?/projects/[^/]+`
)

var (
	issueKeyRe   = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)-[1-9][0-9]*$`)
	anyCaseKeyRe = regexp.MustCompile(`^` + keyPattern + `$`)
	issuePathRe  = regexp.MustCompile(`^(?:/browse|/issues|` + projectPath + `/issues|/jira/servicedesk/projects/[^/]+/queues(?:/[^/]+){1,3})/(` + keyPattern + `)/?$`)
	boardPathRe  = regexp.MustCompile(`^/jira/[a-z-]+(?:/c)?/projects/[^/]+/boards/[0-9]+(?:/[a-z-]+)*/?$`)
	searchPathRe = regexp.MustCompile(`^(?:(?:` + projectPath + `)?/issues(?:/(?:` + keyPattern + `)?)?|/secure/IssueNavigator\.jspa)$`)
)

// ParseIssueURL extracts an issue key from the common Jira URL shapes, after checking the URL host equals the
// trusted site host (case-insensitive, HTTPS): /browse/KEY-123, /browse/KEY-123?focusedCommentId=…,
// /jira/software/projects/KEY/boards/1?selectedIssue=KEY-123, /jira/software/c/projects/KEY/boards/1/backlog?selectedIssue=KEY-123,
// /jira/software/projects/KEY/issues/KEY-123, /projects/KEY/issues/KEY-123, /jira/servicedesk/projects/KEY/queues/custom/1/KEY-123,
// /issues/KEY-123. Anything else returns an error that names the supported shapes and the offending host/path
// (never echoing query strings that might carry tokens).
//
// The key is returned upper-cased. Paths are matched below the context path of trustedSiteURL, if it has one.
func ParseIssueURL(raw, trustedSiteURL string) (issueKey string, err error) {
	u, path, err := trustedURL(raw, trustedSiteURL)
	if err != nil {
		return "", err
	}
	if m := issuePathRe.FindStringSubmatch(path); m != nil {
		return strings.ToUpper(m[1]), nil
	}
	if sel := u.Query().Get("selectedIssue"); boardPathRe.MatchString(path) && anyCaseKeyRe.MatchString(sel) {
		return strings.ToUpper(sel), nil
	}
	return "", unsupportedURL("issue", u, issueShapes)
}

// ParseSearchURL extracts decoded JQL from /issues/?jql=…, /issues?jql=…, /jira/software/(c/)projects/KEY/issues/?jql=…
// and /secure/IssueNavigator.jspa?jql=… on the trusted host; errors (actionably) on filter= URLs (saved filters need
// an explicit JQL), missing jql, or a foreign host.
//
// The navigator's detail view, which appends the selected issue key to the path (/issues/KEY-123?jql=…), is accepted too.
func ParseSearchURL(raw, trustedSiteURL string) (jql string, err error) {
	u, path, err := trustedURL(raw, trustedSiteURL)
	if err != nil {
		return "", err
	}
	if !searchPathRe.MatchString(path) {
		return "", unsupportedURL("search", u, searchShapes)
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", errors.New("jira: search URL has a malformed query string")
	}
	switch jql = strings.TrimSpace(q.Get("jql")); {
	case jql != "":
		return jql, nil
	case q.Has("filter"):
		return "", errors.New("jira: search URL points at a saved filter (filter=…), which is not resolved: open the filter in Jira, switch to JQL and pass that URL (…/issues/?jql=…) or the JQL text itself")
	}
	return "", errors.New("jira: search URL has no jql= parameter; supported shapes: " + searchShapes)
}

// trustedURL parses raw, verifies that it points at the trusted site (same host and port, HTTPS,
// no credentials) and returns it with its path relative to the site's context path. Plain http
// is accepted only when the trusted site itself is an http loopback URL (local test services).
// Errors never include the raw URL, its userinfo or its query.
func trustedURL(raw, trustedSiteURL string) (*url.URL, string, error) {
	site, err := parseSite(trustedSiteURL, true)
	if err != nil {
		return nil, "", err
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	switch {
	case err != nil || u.Hostname() == "":
		return nil, "", errors.New("jira: not an absolute Jira URL (expected e.g. https://" + site.Host + "/browse/KEY-123)")
	case u.User != nil:
		return nil, "", errors.New("jira: URL with embedded credentials refused")
	case u.Scheme != site.Scheme:
		return nil, "", fmt.Errorf("jira: URL for host %q must use %s", u.Host, site.Scheme)
	case hostPort(u) != hostPort(site):
		return nil, "", fmt.Errorf("jira: URL host %q is not the configured Jira site %q", u.Host, site.Host)
	}
	path, ok := strings.CutPrefix(u.Path, site.Path)
	if !ok || path != "" && path[0] != '/' {
		return nil, "", fmt.Errorf("jira: URL path %q is outside the configured Jira site %q", clip(u.Path), site.Host+site.Path)
	}
	return u, path, nil
}

// hostPort is the lower-case host with its explicit or scheme-default port.
func hostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
	}
	return strings.ToLower(u.Hostname()) + ":" + port
}

func unsupportedURL(kind string, u *url.URL, shapes string) error {
	return fmt.Errorf("jira: unsupported %s URL (host %q, path %q); supported shapes: %s", kind, u.Host, clip(u.Path), shapes)
}

// clip prepares untrusted text for an error message: registered secrets are masked, anything
// from a query, fragment or path-parameter delimiter on is dropped, and the length is bounded.
func clip(s string) string {
	if i := strings.IndexAny(s, "?#;"); i >= 0 {
		s = s[:i]
	}
	if r := []rune(s); len(r) > 120 {
		s = string(r[:120]) + "…"
	}
	return redact.String(s)
}

// ProjectKeyOf returns the project key part of an issue key ("ZOPD-1234" → "ZOPD"); error if malformed.
func ProjectKeyOf(issueKey string) (string, error) {
	m := issueKeyRe.FindStringSubmatch(issueKey)
	if m == nil {
		return "", fmt.Errorf("jira: malformed issue key %q (expected e.g. PROJ-123)", clip(issueKey))
	}
	return m[1], nil
}

// FormatJQLTime renders an instant as a JQL date literal ("yyyy-MM-dd HH:mm") in the given account time zone,
// truncated to the minute (JQL has minute precision; callers widen windows with an overlap).
// A nil loc means UTC.
func FormatJQLTime(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).Format("2006-01-02 15:04")
}

// QuoteJQL returns a safely double-quoted JQL string literal (escaping backslash and quote).
// Control characters, which JQL does not accept raw inside a literal, are written as their
// JQL escapes (\n, \r, \t, \uXXXX).
func QuoteJQL(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '\\' || r == '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r >= 0x7f && r <= 0x9f:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
