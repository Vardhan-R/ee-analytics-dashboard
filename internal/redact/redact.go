// Package redact scrubs credentials from anything that may reach a log line,
// an error message, a stored payload or the terminal.
//
// Two layers are applied: exact secret values registered at start-up (and
// their common encodings), and pattern-based scrubbing of headers, bearer
// tokens, URL userinfo and sensitive query parameters.
package redact

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Mask is what replaces a secret.
const Mask = "[REDACTED]"

var (
	mu      sync.RWMutex
	secrets []string // sorted longest first so overlapping values are fully masked
)

// Register adds a secret value to the scrub list. Short values are ignored so
// that trivial strings do not mask unrelated text.
func Register(values ...string) {
	mu.Lock()
	defer mu.Unlock()
	for _, v := range values {
		v = strings.TrimSpace(v)
		if len(v) < 6 {
			continue
		}
		for _, form := range []string{
			v,
			url.QueryEscape(v),
			base64.StdEncoding.EncodeToString([]byte(v)),
			base64.StdEncoding.EncodeToString([]byte(":" + v)),
		} {
			if !contains(secrets, form) {
				secrets = append(secrets, form)
			}
		}
	}
	sort.SliceStable(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
}

// RegisterBasic registers the base64 form of a basic-auth pair so that an
// echoed Authorization header is masked even without the header name.
func RegisterBasic(user, secret string) {
	Register(secret)
	if secret == "" {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	form := base64.StdEncoding.EncodeToString([]byte(user + ":" + secret))
	if !contains(secrets, form) {
		secrets = append(secrets, form)
		sort.SliceStable(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	}
}

// Reset clears the registry (tests only).
func Reset() {
	mu.Lock()
	defer mu.Unlock()
	secrets = nil
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

var (
	reAuthHeader = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization|x-api-key|cookie|set-cookie|x-tfs-fedauthredirect)\s*[:=]\s*[^\r\n]+`)
	reBearer     = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`)
	reUserinfo   = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/\s:@]*:[^/\s@]+@`)
	reQuery      = regexp.MustCompile(`(?i)([?&](?:access_token|token|api_key|apikey|key|secret|client_secret|password|pwd|sig|signature|code|sv|se|sp)=)[^&\s"']+`)
	reJSONSecret = regexp.MustCompile(`(?i)("(?:access_token|refresh_token|id_token|client_secret|password|secret|api[_-]?token|authorization)"\s*:\s*")[^"]*(")`)
	reJWT        = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}\b`)
)

// String returns s with registered secrets and credential-shaped substrings masked.
func String(s string) string {
	if s == "" {
		return s
	}
	mu.RLock()
	for _, sec := range secrets {
		if strings.Contains(s, sec) {
			s = strings.ReplaceAll(s, sec, Mask)
		}
	}
	mu.RUnlock()
	s = reAuthHeader.ReplaceAllString(s, "$1: "+Mask)
	s = reBearer.ReplaceAllString(s, "$1 "+Mask)
	s = reUserinfo.ReplaceAllString(s, "${1}"+Mask+"@")
	s = reQuery.ReplaceAllString(s, "${1}"+Mask)
	s = reJSONSecret.ReplaceAllString(s, "${1}"+Mask+"${2}")
	s = reJWT.ReplaceAllString(s, Mask)
	return s
}

// Bytes is String for byte slices.
func Bytes(b []byte) []byte { return []byte(String(string(b))) }

// URL removes userinfo and masks sensitive query values of a URL string.
func URL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return String(raw)
	}
	u.User = nil
	return String(u.String())
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// Error wraps err so that its message is scrubbed while errors.Is/As keep working.
func Error(err error) error {
	if err == nil {
		return nil
	}
	var already *redactedError
	if errors.As(err, &already) && already.msg == err.Error() {
		return err
	}
	msg := String(err.Error())
	if msg == err.Error() {
		return err
	}
	return &redactedError{msg: msg, err: err}
}

// Handler is a slog.Handler that scrubs messages and string attributes.
type Handler struct{ inner slog.Handler }

// NewHandler wraps an slog handler with redaction.
func NewHandler(inner slog.Handler) *Handler { return &Handler{inner: inner} }

func (h *Handler) Enabled(ctx context.Context, l slog.Level) bool { return h.inner.Enabled(ctx, l) }

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	nr := slog.NewRecord(r.Time, r.Level, String(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		nr.AddAttrs(scrubAttr(a))
		return true
	})
	return h.inner.Handle(ctx, nr)
}

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		out[i] = scrubAttr(a)
	}
	return &Handler{inner: h.inner.WithAttrs(out)}
}

func (h *Handler) WithGroup(name string) slog.Handler {
	return &Handler{inner: h.inner.WithGroup(name)}
}

func scrubAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, String(v.String()))
	case slog.KindGroup:
		g := v.Group()
		out := make([]any, 0, len(g))
		for _, ga := range g {
			out = append(out, scrubAttr(ga))
		}
		return slog.Group(a.Key, out...)
	case slog.KindAny:
		switch x := v.Any().(type) {
		case error:
			return slog.String(a.Key, String(x.Error()))
		case interface{ String() string }:
			return slog.String(a.Key, String(x.String()))
		}
	}
	return a
}
