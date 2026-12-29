// Package httpx is the single outbound HTTP path for every source adapter.
//
// It enforces the security and throughput rules of the platform in one place:
//
//   - read-only by default: only GET/HEAD are allowed unless a POST path is
//     explicitly whitelisted as a read (search and bulk-fetch endpoints);
//   - credentials are attached only after the request host has been checked
//     against an explicit allowlist, and redirects are never followed;
//   - HTTPS is required except for explicitly allowed loopback test services;
//   - bounded concurrency, adaptive pacing, Retry-After aware retries with
//     jittered exponential backoff for transient failures only;
//   - response size limits and redacted errors;
//   - latency / retry / error counters per service.
package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ee-analytics/internal/redact"
)

// Authorizer attaches credentials to a request. It is invoked only for hosts
// that passed the allowlist check.
type Authorizer interface {
	Apply(ctx context.Context, req *http.Request) error
}

// AuthorizerFunc adapts a function to Authorizer.
type AuthorizerFunc func(ctx context.Context, req *http.Request) error

// Apply implements Authorizer.
func (f AuthorizerFunc) Apply(ctx context.Context, req *http.Request) error { return f(ctx, req) }

// Options configures a Client. Zero values pick conservative defaults.
type Options struct {
	Name               string        // service label used in logs and metrics
	AllowedHosts       []string      // exact host names (optionally host:port); anything else is rejected before sending
	AllowInsecureLocal bool          // permit http:// for loopback hosts that are in AllowedHosts (tests, local services)
	ReadOnlyPOSTPaths  []string      // path suffixes for which POST is a read (e.g. "/search/jql")
	Auth               Authorizer    // optional
	MaxConcurrent      int           // simultaneous in-flight requests (default 4)
	RatePerSecond      float64       // steady request budget (default 8/s)
	MaxRetries         int           // retries after the first attempt (default 5)
	BaseBackoff        time.Duration // default 500ms
	MaxBackoff         time.Duration // cap for a single wait, including Retry-After (default 2m)
	Timeout            time.Duration // per attempt (default 60s)
	MaxResponseBytes   int64         // default 64 MiB
	UserAgent          string
	Transport          http.RoundTripper // optional override (tests)
	Logger             *slog.Logger
}

// Stats are cumulative counters for one client.
type Stats struct {
	Requests     int64 // attempts sent
	Retries      int64
	Throttled    int64 // 429 or Retry-After seen
	Errors       int64 // requests that finally failed
	Bytes        int64
	TotalLatency time.Duration
}

// Client is safe for concurrent use.
type Client struct {
	opts    Options
	http    *http.Client
	allowed map[string]bool
	sem     chan struct{}
	log     *slog.Logger

	paceMu   sync.Mutex
	interval time.Duration // current spacing between requests
	baseIntv time.Duration
	next     time.Time
	holdOff  time.Time // server-requested pause shared by all workers

	requests, retries, throttled, errs, bytes, latencyNS atomic.Int64

	sleep func(ctx context.Context, d time.Duration) error // overridable for tests
}

// SharedTransport is the reusable transport for all services.
var SharedTransport = &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          64,
	MaxIdleConnsPerHost:   16,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   15 * time.Second,
	ExpectContinueTimeout: time.Second,
	ResponseHeaderTimeout: 60 * time.Second,
}

// ErrHostNotAllowed is returned before any network activity when the target
// host is not in the allowlist.
var ErrHostNotAllowed = errors.New("httpx: host not in allowlist")

// ErrRedirect is returned when a server answers with a redirect; redirects
// are never followed because they could carry credentials to another origin.
var ErrRedirect = errors.New("httpx: unexpected redirect refused")

// ErrMethodNotAllowed guards the read-only contract.
var ErrMethodNotAllowed = errors.New("httpx: non-read request refused (read-only client)")

// ErrTooLarge is returned when a response exceeds MaxResponseBytes.
var ErrTooLarge = errors.New("httpx: response exceeds size limit")

// StatusError is a non-2xx response.
type StatusError struct {
	Service    string
	Method     string
	URL        string // redacted
	Status     int
	Snippet    string // redacted, truncated
	RetryAfter time.Duration
	Location   string // redacted redirect target host, if any
}

func (e *StatusError) Error() string {
	s := fmt.Sprintf("%s: %s %s: HTTP %d", e.Service, e.Method, e.URL, e.Status)
	if e.Snippet != "" {
		s += ": " + e.Snippet
	}
	return s
}

// IsStatus reports whether err is a StatusError with one of the codes.
func IsStatus(err error, codes ...int) bool {
	var se *StatusError
	if !errors.As(err, &se) {
		return false
	}
	for _, c := range codes {
		if se.Status == c {
			return true
		}
	}
	return false
}

// IsAuth reports an authentication or permission failure (never retried).
func IsAuth(err error) bool { return IsStatus(err, http.StatusUnauthorized, http.StatusForbidden) }

// IsNotFound reports HTTP 404/410.
func IsNotFound(err error) bool { return IsStatus(err, http.StatusNotFound, http.StatusGone) }

// New validates options and builds a client.
func New(opts Options) (*Client, error) {
	if len(opts.AllowedHosts) == 0 {
		return nil, errors.New("httpx: at least one allowed host is required")
	}
	if opts.Name == "" {
		opts.Name = "http"
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = 4
	}
	if opts.RatePerSecond <= 0 {
		opts.RatePerSecond = 8
	}
	if opts.MaxRetries < 0 {
		opts.MaxRetries = 0
	} else if opts.MaxRetries == 0 {
		opts.MaxRetries = 5
	}
	if opts.BaseBackoff <= 0 {
		opts.BaseBackoff = 500 * time.Millisecond
	}
	if opts.MaxBackoff <= 0 {
		opts.MaxBackoff = 2 * time.Minute
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 60 * time.Second
	}
	if opts.MaxResponseBytes <= 0 {
		opts.MaxResponseBytes = 64 << 20
	}
	if opts.UserAgent == "" {
		opts.UserAgent = "ee-analytics-scraper/1"
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	tr := opts.Transport
	if tr == nil {
		tr = SharedTransport
	}
	c := &Client{
		opts:    opts,
		allowed: map[string]bool{},
		sem:     make(chan struct{}, opts.MaxConcurrent),
		log:     opts.Logger.With("service", opts.Name),
		http: &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse // surface 3xx to the caller; never follow
			},
		},
		baseIntv: time.Duration(float64(time.Second) / opts.RatePerSecond),
	}
	c.interval = c.baseIntv
	c.sleep = sleepCtx
	for _, h := range opts.AllowedHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" || strings.ContainsAny(h, "/@?#") {
			return nil, fmt.Errorf("httpx: invalid allowed host %q", h)
		}
		c.allowed[h] = true
	}
	return c, nil
}

// Stats returns a snapshot of the counters.
func (c *Client) Stats() Stats {
	return Stats{
		Requests:     c.requests.Load(),
		Retries:      c.retries.Load(),
		Throttled:    c.throttled.Load(),
		Errors:       c.errs.Load(),
		Bytes:        c.bytes.Load(),
		TotalLatency: time.Duration(c.latencyNS.Load()),
	}
}

// Name is the service label.
func (c *Client) Name() string { return c.opts.Name }

// HostAllowed reports whether a URL may be contacted by this client.
func (c *Client) HostAllowed(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return c.checkURL(u) == nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c *Client) checkURL(u *url.URL) error {
	if u.User != nil {
		return fmt.Errorf("%w: credentials embedded in URL are refused", ErrHostNotAllowed)
	}
	host := strings.ToLower(u.Hostname())
	hostPort := strings.ToLower(u.Host)
	if !c.allowed[host] && !c.allowed[hostPort] {
		return fmt.Errorf("%w: %q (allowed: %s)", ErrHostNotAllowed, host, strings.Join(c.opts.AllowedHosts, ", "))
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if c.opts.AllowInsecureLocal && isLoopback(host) {
			return nil
		}
		return fmt.Errorf("%w: plain http refused for %q (HTTPS required)", ErrHostNotAllowed, host)
	default:
		return fmt.Errorf("%w: unsupported scheme %q", ErrHostNotAllowed, u.Scheme)
	}
}

// Request describes one call.
type Request struct {
	Method string // default GET
	URL    string
	Query  url.Values
	Header http.Header
	Body   []byte // for whitelisted read POSTs
	Accept string // default application/json
}

// Response is a fully read, size-limited reply.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

func (c *Client) methodAllowed(method, path string) bool {
	switch method {
	case http.MethodGet, http.MethodHead:
		return true
	case http.MethodPost:
		for _, suffix := range c.opts.ReadOnlyPOSTPaths {
			if strings.HasSuffix(path, suffix) {
				return true
			}
		}
	}
	return false
}

// Do executes a request with pacing, concurrency limits and retries.
func (c *Client) Do(ctx context.Context, r Request) (*Response, error) {
	method := r.Method
	if method == "" {
		method = http.MethodGet
	}
	u, err := url.Parse(r.URL)
	if err != nil {
		return nil, fmt.Errorf("%s: invalid URL: %w", c.opts.Name, redact.Error(err))
	}
	if len(r.Query) > 0 {
		q := u.Query()
		for k, vs := range r.Query {
			for _, v := range vs {
				q.Add(k, v)
			}
		}
		u.RawQuery = q.Encode()
	}
	if err := c.checkURL(u); err != nil {
		return nil, err
	}
	if !c.methodAllowed(method, u.Path) {
		return nil, fmt.Errorf("%w: %s %s", ErrMethodNotAllowed, method, u.Path)
	}
	safeURL := redact.URL(u.String())

	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.sem }()

	var lastErr error
	for attempt := 0; ; attempt++ {
		if err := c.pace(ctx); err != nil {
			return nil, err
		}
		resp, retryAfter, err := c.once(ctx, method, u, r, safeURL)
		if err == nil {
			c.relax()
			return resp, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		retryable, throttled := classify(err)
		if throttled {
			c.throttled.Add(1)
			c.penalise(retryAfter)
		}
		if !retryable || attempt >= c.opts.MaxRetries {
			c.errs.Add(1)
			return nil, lastErr
		}
		wait := c.backoff(attempt, retryAfter)
		c.retries.Add(1)
		c.log.Warn("retrying request", "url", safeURL, "attempt", attempt+1, "wait", wait.String(), "cause", redact.String(err.Error()))
		if err := c.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

func (c *Client) once(ctx context.Context, method string, u *url.URL, r Request, safeURL string) (*Response, time.Duration, error) {
	actx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	var body io.Reader
	if len(r.Body) > 0 {
		body = bytes.NewReader(r.Body)
	}
	req, err := http.NewRequestWithContext(actx, method, u.String(), body)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: build request: %w", c.opts.Name, redact.Error(err))
	}
	for k, vs := range r.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	accept := r.Accept
	if accept == "" {
		accept = "application/json"
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", c.opts.UserAgent)
	if len(r.Body) > 0 && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.opts.Auth != nil {
		if err := c.opts.Auth.Apply(actx, req); err != nil {
			return nil, 0, &permanentError{fmt.Errorf("%s: credentials unavailable: %w", c.opts.Name, redact.Error(err))}
		}
	}
	start := time.Now()
	c.requests.Add(1)
	resp, err := c.http.Do(req)
	c.latencyNS.Add(int64(time.Since(start)))
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		return nil, 0, &transientError{fmt.Errorf("%s: %s %s: %w", c.opts.Name, method, safeURL, redact.Error(err))}
	}
	defer resp.Body.Close()
	limited := io.LimitReader(resp.Body, c.opts.MaxResponseBytes+1)
	data, rerr := io.ReadAll(limited)
	c.bytes.Add(int64(len(data)))
	if rerr != nil {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		return nil, 0, &transientError{fmt.Errorf("%s: %s %s: read body: %w", c.opts.Name, method, safeURL, redact.Error(rerr))}
	}
	if int64(len(data)) > c.opts.MaxResponseBytes {
		return nil, 0, &permanentError{fmt.Errorf("%w: %s %s (limit %d bytes)", ErrTooLarge, method, safeURL, c.opts.MaxResponseBytes)}
	}
	retryAfter := parseRetryAfter(resp.Header, time.Now())
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := ""
		if l, perr := url.Parse(resp.Header.Get("Location")); perr == nil {
			loc = l.Hostname()
		}
		return nil, 0, &permanentError{fmt.Errorf("%w: %s %s answered HTTP %d towards host %q", ErrRedirect, method, safeURL, resp.StatusCode, loc)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		se := &StatusError{
			Service: c.opts.Name, Method: method, URL: safeURL, Status: resp.StatusCode,
			Snippet: snippet(data), RetryAfter: retryAfter,
		}
		return nil, retryAfter, se
	}
	if retryAfter > 0 {
		// A successful response may still ask the client to slow down.
		c.throttled.Add(1)
		c.penalise(retryAfter)
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: data}, 0, nil
}

type transientError struct{ err error }

func (e *transientError) Error() string { return e.err.Error() }
func (e *transientError) Unwrap() error { return e.err }

type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// classify decides whether an error is worth retrying and whether it was a throttle.
func classify(err error) (retryable, throttled bool) {
	var pe *permanentError
	if errors.As(err, &pe) {
		return false, false
	}
	var te *transientError
	if errors.As(err, &te) {
		return true, false
	}
	var se *StatusError
	if errors.As(err, &se) {
		switch se.Status {
		case http.StatusTooManyRequests:
			return true, true
		case http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusBadGateway,
			http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true, se.RetryAfter > 0
		}
		return false, false
	}
	return false, false
}

func snippet(b []byte) string {
	const max = 300
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > max {
		s = s[:max] + "…"
	}
	return redact.String(s)
}

// parseRetryAfter understands Retry-After (seconds or HTTP date) and the
// Azure DevOps X-RateLimit-Delay hint.
func parseRetryAfter(h http.Header, now time.Time) time.Duration {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if secs, err := strconv.ParseFloat(v, 64); err == nil && secs >= 0 {
			return time.Duration(secs * float64(time.Second))
		}
		if t, err := http.ParseTime(v); err == nil {
			if d := t.Sub(now); d > 0 {
				return d
			}
			return 0
		}
	}
	if v := strings.TrimSpace(h.Get("X-RateLimit-Delay")); v != "" {
		if secs, err := strconv.ParseFloat(v, 64); err == nil && secs > 0 {
			return time.Duration(secs * float64(time.Second))
		}
	}
	return 0
}

func (c *Client) backoff(attempt int, retryAfter time.Duration) time.Duration {
	d := c.opts.BaseBackoff << uint(min(attempt, 16))
	if d > c.opts.MaxBackoff || d <= 0 {
		d = c.opts.MaxBackoff
	}
	// full jitter in [d/2, d]
	d = d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
	if retryAfter > d {
		d = retryAfter
	}
	if d > c.opts.MaxBackoff {
		d = c.opts.MaxBackoff
	}
	return d
}

// pace spaces requests and honours a shared server-requested hold-off.
func (c *Client) pace(ctx context.Context) error {
	c.paceMu.Lock()
	now := time.Now()
	at := c.next
	if at.Before(now) {
		at = now
	}
	if c.holdOff.After(at) {
		at = c.holdOff
	}
	c.next = at.Add(c.interval)
	c.paceMu.Unlock()
	if wait := time.Until(at); wait > 0 {
		return c.sleep(ctx, wait)
	}
	return ctx.Err()
}

// penalise slows the client after a throttle signal.
func (c *Client) penalise(retryAfter time.Duration) {
	c.paceMu.Lock()
	defer c.paceMu.Unlock()
	c.interval *= 2
	if maxIntv := 30 * time.Second; c.interval > maxIntv {
		c.interval = maxIntv
	}
	if retryAfter > 0 {
		if retryAfter > c.opts.MaxBackoff {
			retryAfter = c.opts.MaxBackoff
		}
		if until := time.Now().Add(retryAfter); until.After(c.holdOff) {
			c.holdOff = until
		}
	}
}

// relax recovers the configured rate gradually after successes.
func (c *Client) relax() {
	c.paceMu.Lock()
	if c.interval > c.baseIntv {
		c.interval = c.interval * 9 / 10
		if c.interval < c.baseIntv {
			c.interval = c.baseIntv
		}
	}
	c.paceMu.Unlock()
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// GetJSON performs a GET and decodes a JSON body into out (may be nil).
func (c *Client) GetJSON(ctx context.Context, rawURL string, query url.Values, out any) (http.Header, error) {
	resp, err := c.Do(ctx, Request{URL: rawURL, Query: query})
	if err != nil {
		return nil, err
	}
	return resp.Header, c.decode(resp, rawURL, out)
}

// PostJSON performs a whitelisted read-only POST with a JSON body.
func (c *Client) PostJSON(ctx context.Context, rawURL string, body any, out any) (http.Header, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("%s: encode request: %w", c.opts.Name, err)
	}
	resp, err := c.Do(ctx, Request{Method: http.MethodPost, URL: rawURL, Body: payload})
	if err != nil {
		return nil, err
	}
	return resp.Header, c.decode(resp, rawURL, out)
}

// GetBytes performs a GET for non-JSON content (logs, artifacts).
func (c *Client) GetBytes(ctx context.Context, rawURL string, query url.Values, accept string) ([]byte, http.Header, error) {
	resp, err := c.Do(ctx, Request{URL: rawURL, Query: query, Accept: accept})
	if err != nil {
		return nil, nil, err
	}
	return resp.Body, resp.Header, nil
}

func (c *Client) decode(resp *Response, rawURL string, out any) error {
	if out == nil {
		return nil
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" && !strings.Contains(ct, "json") {
		// Sign-in pages come back as 200 text/html when a token is invalid.
		return &StatusError{Service: c.opts.Name, Method: "GET", URL: redact.URL(rawURL), Status: resp.Status,
			Snippet: "unexpected content type " + ct + " (expected JSON; credentials may be invalid or expired)"}
	}
	if err := json.Unmarshal(resp.Body, out); err != nil {
		return fmt.Errorf("%s: decode %s: %w", c.opts.Name, redact.URL(rawURL), err)
	}
	return nil
}

// SetSleepForTest replaces the sleeper so tests can observe waits without delay.
func (c *Client) SetSleepForTest(f func(ctx context.Context, d time.Duration) error) { c.sleep = f }
