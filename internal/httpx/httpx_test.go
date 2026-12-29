package httpx

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ee-analytics/internal/redact"
)

func newTestClient(t *testing.T, srv *httptest.Server, mut func(*Options)) (*Client, *[]time.Duration) {
	t.Helper()
	u, _ := url.Parse(srv.URL)
	opts := Options{
		Name: "test", AllowedHosts: []string{u.Host}, AllowInsecureLocal: true,
		RatePerSecond: 10000, MaxRetries: 3, BaseBackoff: 10 * time.Millisecond, MaxBackoff: 5 * time.Second,
	}
	if mut != nil {
		mut(&opts)
	}
	c, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	waits := &[]time.Duration{}
	c.SetSleepForTest(func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		*waits = append(*waits, d)
		mu.Unlock()
		return ctx.Err()
	})
	return c, waits
}

func TestRetriesTransientThenSucceeds(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	c, _ := newTestClient(t, srv, nil)
	var out struct{ OK bool }
	if _, err := c.GetJSON(context.Background(), srv.URL+"/x", nil, &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || n.Load() != 3 {
		t.Fatalf("ok=%v attempts=%d", out.OK, n.Load())
	}
	if st := c.Stats(); st.Retries != 2 || st.Requests != 3 || st.Errors != 0 {
		t.Fatalf("stats %+v", st)
	}
}

func TestHonoursRetryAfter(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c, waits := newTestClient(t, srv, nil)
	if _, err := c.GetJSON(context.Background(), srv.URL, nil, nil); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range *waits {
		if w >= 3*time.Second {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a wait of at least Retry-After=3s, got %v", *waits)
	}
	if c.Stats().Throttled == 0 {
		t.Fatal("throttle not counted")
	}
}

func TestRetryAfterIsCapped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "86400")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c, waits := newTestClient(t, srv, func(o *Options) { o.MaxRetries = 1; o.MaxBackoff = 2 * time.Second })
	_, err := c.GetJSON(context.Background(), srv.URL, nil, nil)
	if !IsStatus(err, http.StatusTooManyRequests) {
		t.Fatalf("want 429 error, got %v", err)
	}
	for _, w := range *waits {
		if w > 2*time.Second {
			t.Fatalf("wait %v exceeds MaxBackoff", w)
		}
	}
}

func TestDoesNotRetryAuthOrBadRequest(t *testing.T) {
	for _, code := range []int{400, 401, 403, 404} {
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			w.WriteHeader(code)
		}))
		c, _ := newTestClient(t, srv, nil)
		_, err := c.GetJSON(context.Background(), srv.URL, nil, nil)
		srv.Close()
		if !IsStatus(err, code) {
			t.Fatalf("code %d: got %v", code, err)
		}
		if n.Load() != 1 {
			t.Fatalf("code %d retried %d times", code, n.Load()-1)
		}
	}
	if !IsAuth(&StatusError{Status: 401}) || !IsNotFound(&StatusError{Status: 404}) {
		t.Fatal("classification helpers")
	}
}

func TestGivesUpAfterMaxRetries(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	c, _ := newTestClient(t, srv, func(o *Options) { o.MaxRetries = 2 })
	_, err := c.GetJSON(context.Background(), srv.URL, nil, nil)
	if !IsStatus(err, http.StatusBadGateway) || n.Load() != 3 {
		t.Fatalf("err=%v attempts=%d", err, n.Load())
	}
	if c.Stats().Errors != 1 {
		t.Fatalf("stats %+v", c.Stats())
	}
}

func TestCancellationStopsRetryLoop(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	c, err := New(Options{Name: "t", AllowedHosts: []string{u.Host}, AllowInsecureLocal: true, MaxRetries: 50, BaseBackoff: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = c.GetJSON(ctx, srv.URL, nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline exceeded, got %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("cancellation was not prompt")
	}
}

func TestHostAllowlistAndSchemeBeforeAnyRequest(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	authCalls := 0
	c, err := New(Options{
		Name: "t", AllowedHosts: []string{"api.example.test"},
		Auth: AuthorizerFunc(func(ctx context.Context, r *http.Request) error { authCalls++; return nil }),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{
		srv.URL + "/steal",                   // host not allowed
		"http://api.example.test/plain",      // HTTPS required
		"https://user:pw@api.example.test/x", // embedded credentials
		"https://api.example.test.evil.io/x", // look-alike host
		"ftp://api.example.test/x",
	} {
		if _, err := c.GetJSON(context.Background(), target, nil, nil); !errors.Is(err, ErrHostNotAllowed) {
			t.Fatalf("%s: want ErrHostNotAllowed, got %v", target, err)
		}
	}
	if hits.Load() != 0 || authCalls != 0 {
		t.Fatalf("request or credentials left the process: hits=%d auth=%d", hits.Load(), authCalls)
	}
	if c.HostAllowed("https://other.test/") || !c.HostAllowed("https://api.example.test/a") {
		t.Fatal("HostAllowed")
	}
}

func TestRedirectIsRefusedAndCredentialsNotForwarded(t *testing.T) {
	var evilHits atomic.Int32
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { evilHits.Add(1) }))
	defer evil.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL+"/collect", http.StatusFound)
	}))
	defer srv.Close()
	c, _ := newTestClient(t, srv, func(o *Options) {
		o.Auth = AuthorizerFunc(func(ctx context.Context, r *http.Request) error {
			r.Header.Set("Authorization", "Basic c2VjcmV0")
			return nil
		})
	})
	_, err := c.GetJSON(context.Background(), srv.URL, nil, nil)
	if !errors.Is(err, ErrRedirect) {
		t.Fatalf("want ErrRedirect, got %v", err)
	}
	if evilHits.Load() != 0 {
		t.Fatal("redirect was followed")
	}
	if c.Stats().Requests != 1 {
		t.Fatal("redirect must not be retried")
	}
}

func TestReadOnlyMethodGuard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c, _ := newTestClient(t, srv, func(o *Options) { o.ReadOnlyPOSTPaths = []string{"/search/jql"} })
	for _, m := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodPost} {
		if _, err := c.Do(context.Background(), Request{Method: m, URL: srv.URL + "/issue/1"}); !errors.Is(err, ErrMethodNotAllowed) {
			t.Fatalf("%s must be refused, got %v", m, err)
		}
	}
	if _, err := c.PostJSON(context.Background(), srv.URL+"/rest/api/3/search/jql", map[string]string{"jql": "x"}, nil); err != nil {
		t.Fatalf("whitelisted read POST failed: %v", err)
	}
}

func TestErrorsAndSnippetsAreRedacted(t *testing.T) {
	redact.Reset()
	defer redact.Reset()
	const secret = "s3cr3t-token-value-123456"
	redact.Register(secret)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"message":"bad header Authorization: Basic ` + secret + ` and token ` + secret + `"}`))
	}))
	defer srv.Close()
	c, _ := newTestClient(t, srv, nil)
	_, err := c.GetJSON(context.Background(), srv.URL+"/x?access_token="+secret, nil, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("secret leaked into error: %v", err)
	}
	if !strings.Contains(err.Error(), redact.Mask) {
		t.Fatalf("expected mask in %v", err)
	}
}

func TestResponseSizeLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("x", 4096)))
	}))
	defer srv.Close()
	c, _ := newTestClient(t, srv, func(o *Options) { o.MaxResponseBytes = 1024 })
	_, _, err := c.GetBytes(context.Background(), srv.URL, nil, "text/plain")
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
	if c.Stats().Requests != 1 {
		t.Fatal("oversize response must not be retried")
	}
}

func TestConcurrencyIsBounded(t *testing.T) {
	var cur, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		cur.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c, _ := newTestClient(t, srv, func(o *Options) { o.MaxConcurrent = 3 })
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.GetJSON(context.Background(), srv.URL, nil, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if peak.Load() > 3 {
		t.Fatalf("peak concurrency %d exceeds limit 3", peak.Load())
	}
}

func TestHTMLSignInPageIsAnErrorNotData(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNonAuthoritativeInfo)
		w.Write([]byte("<html>Sign in</html>"))
	}))
	defer srv.Close()
	c, _ := newTestClient(t, srv, nil)
	var out map[string]any
	if _, err := c.GetJSON(context.Background(), srv.URL, nil, &out); err == nil {
		t.Fatal("HTML sign-in page must not be accepted as JSON")
	}
}

func TestMissingCredentialsFailClearlyWithoutRetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	c, _ := newTestClient(t, srv, func(o *Options) {
		o.Auth = AuthorizerFunc(func(ctx context.Context, r *http.Request) error {
			return errors.New("environment variable ADO_PAT is not set")
		})
	})
	_, err := c.GetJSON(context.Background(), srv.URL, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "ADO_PAT is not set") {
		t.Fatalf("want clear credential error, got %v", err)
	}
	if hits.Load() != 0 || c.Stats().Retries != 0 {
		t.Fatal("request must not be sent or retried without credentials")
	}
}
