package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ee-analytics/internal/httpx"
	"ee-analytics/internal/redact"
)

// TokenSource yields a bearer token and its expiry (zero time = unknown).
type TokenSource interface {
	Token(ctx context.Context) (token string, expiry time.Time, err error)
}

// Bearer returns an Authorizer that sets "Authorization: Bearer <token>" from the source.
func Bearer(src TokenSource) httpx.Authorizer {
	return httpx.AuthorizerFunc(func(ctx context.Context, req *http.Request) error {
		if src == nil {
			return fmt.Errorf("%w: no bearer token source", ErrMissingCredential)
		}
		token, _, err := src.Token(ctx)
		if err != nil {
			return err
		}
		if token == "" {
			return fmt.Errorf("%w: token source returned an empty token", ErrMissingCredential)
		}
		redact.Register(token)
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	})
}

// reuseUnknownExpiry is how long Cached reuses a token whose expiry is unknown.
const reuseUnknownExpiry = 5 * time.Minute

type cachedSource struct {
	src  TokenSource
	skew time.Duration
	now  func() time.Time
	lock chan struct{} // one-slot lock, so that waiting honours context cancellation

	token  string
	expiry time.Time // as reported by src
	until  time.Time // reuse deadline
}

// Cached wraps a source, reusing a token until skew before its expiry (an
// unknown expiry means reuse for 5 minutes). It is safe for concurrent use,
// lets only one caller refresh at a time, and never caches errors.
func Cached(src TokenSource, skew time.Duration) TokenSource {
	return &cachedSource{src: src, skew: max(skew, 0), now: time.Now, lock: make(chan struct{}, 1)}
}

// String keeps the cached token out of accidental %v dumps.
func (c *cachedSource) String() string { return "auth.Cached" }

// GoString keeps the cached token out of accidental %#v dumps.
func (c *cachedSource) GoString() string { return c.String() }

func (c *cachedSource) Token(ctx context.Context) (string, time.Time, error) {
	select {
	case c.lock <- struct{}{}:
	case <-ctx.Done():
		return "", time.Time{}, ctx.Err()
	}
	defer func() { <-c.lock }()
	if c.token != "" && c.now().Before(c.until) {
		return c.token, c.expiry, nil
	}
	token, expiry, err := c.src.Token(ctx)
	if err != nil {
		return "", time.Time{}, err // not remembered: the next call asks the source again
	}
	if token == "" {
		return "", time.Time{}, fmt.Errorf("%w: token source returned an empty token", ErrMissingCredential)
	}
	c.token, c.expiry, c.until = token, expiry, expiry.Add(-c.skew)
	if expiry.IsZero() {
		c.until = c.now().Add(reuseUnknownExpiry)
	}
	return token, expiry, nil
}

type envToken struct {
	name string
	now  func() time.Time
}

// EnvToken reads a ready-made access token from an environment variable; it
// cannot be renewed, so it suits bounded probes only. The expiry comes from
// the JWT `exp` claim when the token is a JWT (payload decoded, signature not
// verified: the token is only forwarded to Graph, which verifies it). An
// already expired token is an error telling the operator how to regenerate it.
func EnvToken(envName string) TokenSource { return &envToken{name: envName, now: time.Now} }

func (e *envToken) Token(context.Context) (string, time.Time, error) {
	token, err := EnvSecret(e.name)
	if err != nil {
		return "", time.Time{}, err
	}
	expiry := jwtExpiry(token)
	if !expiry.IsZero() && !e.now().Before(expiry) {
		return "", time.Time{}, fmt.Errorf("auth: the access token in environment variable %s expired at %s; regenerate it "+
			"(`az account get-access-token --resource-type ms-graph --query accessToken --output tsv`) and export it again",
			strings.TrimSpace(e.name), expiry.UTC().Format(time.RFC3339))
	}
	return token, expiry, nil
}

// jwtExpiry returns the `exp` claim of a JWT, or the zero time for opaque tokens.
func jwtExpiry(token string) time.Time {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}
	}
	var claims struct {
		Exp any `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return time.Time{}
	}
	if secs, ok := seconds(claims.Exp); ok {
		return time.Unix(secs, 0)
	}
	return time.Time{}
}

// seconds reads a positive number of seconds that JSON carried as a number or as a string.
func seconds(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), x > 0
	case string:
		n, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return int64(n), err == nil && n > 0
	}
	return 0, false
}
