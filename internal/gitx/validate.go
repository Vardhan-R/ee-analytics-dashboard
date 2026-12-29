package gitx

import (
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"ee-analytics/internal/redact"
)

var (
	reRepoKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

	// rePartialFilter accepts blob filters only: commits and trees must always
	// be local, blobs can be fetched on demand when a diff needs them. The
	// value becomes a single --filter=<value> argument.
	rePartialFilter = regexp.MustCompile(`^(?:blob:none|blob:limit=[0-9]{1,12}[kmgKMG]?)$`)

	// reAuthority is the host[:port] part of an HTTPS remote. Anything else,
	// in particular '@' (userinfo), '\' and IPv6 literals, is refused so that
	// no URL parser can disagree about where the request goes.
	reAuthority = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]{0,253}[A-Za-z0-9])?(?::[0-9]{1,5})?$`)

	reHeaderName = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
)

const defaultRefspec = "+refs/heads/*:refs/remotes/origin/*"

// quoteArg renders caller input for an error message: quoted, with control
// characters escaped, and bounded in length.
func quoteArg(s string) string {
	const limit = 80
	if len(s) > limit {
		return strconv.Quote(strings.ToValidUTF8(s[:limit], "")) + "..."
	}
	return strconv.Quote(s)
}

// isSHA reports whether s is a full SHA-1 or SHA-256 object ID in lower-case hex.
func isSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func checkSHA(what, s string) error {
	if !isSHA(s) {
		return fmt.Errorf("%w: %s %s is not a full object ID", ErrInvalidArgument, what, quoteArg(s))
	}
	return nil
}

// checkRefName enforces git's refname rules (git-check-ref-format) for a full
// ref name. With allowGlob a single '*' is accepted, as used in refspecs.
func checkRefName(name string, allowGlob bool) error {
	bad := func(why string) error {
		return fmt.Errorf("%w: ref %s %s", ErrInvalidArgument, quoteArg(name), why)
	}
	if !strings.HasPrefix(name, "refs/") {
		return bad("does not start with refs/")
	}
	if strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") {
		return bad("ends with '/' or '.'")
	}
	if strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") {
		return bad("contains '..', '//' or '@{'")
	}
	globs := 0
	for i := 0; i < len(name); i++ {
		switch c := name[i]; {
		case c <= 0x20 || c == 0x7f:
			return bad("contains a space or control character")
		case c == '~' || c == '^' || c == ':' || c == '?' || c == '[' || c == '\\':
			return bad("contains one of ~^:?[\\")
		case c == '*':
			globs++
		}
	}
	if globs > 1 || (globs == 1 && !allowGlob) {
		return bad("contains '*'")
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return bad("has a component starting with '.' or ending with .lock")
		}
	}
	return nil
}

// checkRefspec accepts only [+]refs/<src>:refs/<dst>, optionally with one '*'
// on each side.
func checkRefspec(spec string) error {
	src, dst, ok := strings.Cut(strings.TrimPrefix(spec, "+"), ":")
	if !ok {
		return fmt.Errorf("%w: refspec %s is not of the form [+]refs/...:refs/...", ErrInvalidArgument, quoteArg(spec))
	}
	if err := checkRefName(src, true); err != nil {
		return err
	}
	if err := checkRefName(dst, true); err != nil {
		return err
	}
	if strings.Contains(src, "*") != strings.Contains(dst, "*") {
		return fmt.Errorf("%w: refspec %s has '*' on one side only", ErrInvalidArgument, quoteArg(spec))
	}
	return nil
}

// normaliseHosts lower-cases the allow-list and refuses entries that are not
// plain host[:port] values, which would otherwise silently never match.
func normaliseHosts(hosts []string) ([]string, error) {
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		if !reAuthority.MatchString(h) {
			return nil, fmt.Errorf("%w: AllowedHosts entry %s is not a host name", ErrInvalidArgument, quoteArg(h))
		}
		out = append(out, h)
	}
	return out, nil
}

// hostAllowed matches host[:port] against the allow-list. An entry without a
// port permits the default HTTPS port only.
func (g *Git) hostAllowed(authority string) bool {
	authority = strings.ToLower(authority)
	host, port, hasPort := strings.Cut(authority, ":")
	for _, allowed := range g.allowedHosts {
		switch {
		case allowed == authority:
			return true
		case hasPort && port == "443" && allowed == host:
			return true
		case !hasPort && allowed == host+":443":
			return true
		}
	}
	return false
}

// checkRemote decides whether a remote URL may be stored and fetched from.
// For HTTPS remotes it returns the URL prefix ("https://host/") that
// credentials are scoped to; for local remotes the scope is empty.
//
// The URL itself is never echoed in the error: it may carry credentials.
func (g *Git) checkRemote(raw string) (scope string, err error) {
	reject := func(why string) (string, error) {
		return "", fmt.Errorf("%w: %s", ErrRemoteNotAllowed, why)
	}
	if raw == "" {
		return reject("empty URL")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return reject("control character in URL")
		}
	}

	if rest, ok := strings.CutPrefix(raw, "https://"); ok {
		slash := strings.IndexByte(rest, '/')
		if slash < 0 {
			slash = len(rest)
		}
		authority, path := rest[:slash], rest[slash:]
		if strings.Contains(authority, "@") {
			return reject("URL contains userinfo; credentials must be supplied through AuthHeader")
		}
		if !reAuthority.MatchString(authority) {
			return reject("malformed host")
		}
		if path == "" || path == "/" {
			return reject("URL has no repository path")
		}
		for i := 0; i < len(path); i++ {
			if c := path[i]; c <= 0x20 || c >= 0x7f || c == '?' || c == '#' || c == '\\' {
				return reject("URL path contains a query, fragment or unescaped character")
			}
		}
		u, perr := url.Parse(raw)
		if perr != nil || u.Scheme != "https" || u.User != nil || !strings.EqualFold(u.Host, authority) {
			return reject("malformed URL")
		}
		if !g.hostAllowed(authority) {
			return reject("host is not in AllowedHosts")
		}
		return "https://" + strings.ToLower(authority) + "/", nil
	}

	if g.allowLocal {
		if path, ok := strings.CutPrefix(raw, "file://"); ok {
			if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#") {
				return reject("file URL must be file:///absolute/path")
			}
			return "", nil
		}
		if filepath.IsAbs(raw) {
			return "", nil
		}
	}
	return reject("only https:// remotes on an allowed host are accepted")
}

// checkAuthHeader validates a "Name: value" header line. Control characters
// are refused, which rules out header injection through CR/LF. The value is
// never echoed.
func checkAuthHeader(h string) error {
	name, value, ok := strings.Cut(h, ":")
	if !ok || !reHeaderName.MatchString(name) || strings.TrimSpace(value) == "" {
		return fmt.Errorf("%w: AuthHeader must return a \"Name: value\" header line", ErrInvalidArgument)
	}
	for i := 0; i < len(h); i++ {
		if h[i] < 0x20 || h[i] == 0x7f {
			return fmt.Errorf("%w: AuthHeader returned a control character", ErrInvalidArgument)
		}
	}
	return nil
}

// registerSecret makes sure the header, its value and the bare credential are
// masked wherever git or a server might echo them.
func registerSecret(header string) {
	_, value, _ := strings.Cut(header, ":")
	value = strings.TrimSpace(value)
	redact.Register(header, value)
	if i := strings.LastIndexByte(value, ' '); i >= 0 {
		redact.Register(value[i+1:])
	}
}
