package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ee-analytics/internal/redact"
)

// fakeSource is a scripted TokenSource that counts its calls.
type fakeSource struct {
	calls atomic.Int32
	fn    func(call int) (string, time.Time, error)
}

func (f *fakeSource) Token(context.Context) (string, time.Time, error) {
	return f.fn(int(f.calls.Add(1)))
}

// clock is a manually advanced time source.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newClock() *clock { return &clock{t: time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)} }

// fakeJWT builds an unsigned JWT-shaped token with the given claims.
func fakeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + enc.EncodeToString(payload) + "." + enc.EncodeToString([]byte("not-a-real-signature"))
}

func TestBearer(t *testing.T) {
	redact.Reset()
	src := &fakeSource{fn: func(int) (string, time.Time, error) { return "opaque-bearer-token-0001", time.Time{}, nil }}
	req := newRequest(t)
	if err := Bearer(src).Apply(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer opaque-bearer-token-0001" {
		t.Fatalf("Authorization = %q", got)
	}
	assertMasked(t, "opaque-bearer-token-0001")

	boom := errors.New("boom")
	failing := &fakeSource{fn: func(int) (string, time.Time, error) { return "", time.Time{}, boom }}
	req = newRequest(t)
	if err := Bearer(failing).Apply(context.Background(), req); !errors.Is(err, boom) || req.Header.Get("Authorization") != "" {
		t.Fatalf("want the source error and no header, got %v / %q", err, req.Header.Get("Authorization"))
	}
	empty := &fakeSource{fn: func(int) (string, time.Time, error) { return "", time.Time{}, nil }}
	if err := Bearer(empty).Apply(context.Background(), newRequest(t)); !errors.Is(err, ErrMissingCredential) {
		t.Fatalf("empty token: got %v", err)
	}
	if err := Bearer(nil).Apply(context.Background(), newRequest(t)); !errors.Is(err, ErrMissingCredential) {
		t.Fatalf("nil source: got %v", err)
	}
}

func TestCachedReuseAndRefresh(t *testing.T) {
	clk := newClock()
	src := &fakeSource{fn: func(call int) (string, time.Time, error) {
		return fmt.Sprintf("token-%d", call), clk.now().Add(time.Hour), nil
	}}
	c := Cached(src, 5*time.Minute).(*cachedSource)
	c.now = clk.now
	ctx := context.Background()

	first, expiry, err := c.Token(ctx)
	if err != nil || first != "token-1" || !expiry.Equal(clk.now().Add(time.Hour)) {
		t.Fatalf("first: %q %v %v", first, expiry, err)
	}
	clk.advance(55*time.Minute - time.Second) // just inside expiry-skew
	if tok, _, _ := c.Token(ctx); tok != "token-1" || src.calls.Load() != 1 {
		t.Fatalf("want reuse, got %q after %d calls", tok, src.calls.Load())
	}
	clk.advance(time.Second) // exactly skew before expiry: refresh
	tok, expiry, err := c.Token(ctx)
	if err != nil || tok != "token-2" || src.calls.Load() != 2 || !expiry.Equal(clk.now().Add(time.Hour)) {
		t.Fatalf("want refresh, got %q %v %v after %d calls", tok, expiry, err, src.calls.Load())
	}
}

func TestCachedUnknownExpiryReusedForFiveMinutes(t *testing.T) {
	clk := newClock()
	src := &fakeSource{fn: func(call int) (string, time.Time, error) { return fmt.Sprintf("token-%d", call), time.Time{}, nil }}
	c := Cached(src, time.Hour).(*cachedSource) // the skew is irrelevant without an expiry
	c.now = clk.now
	ctx := context.Background()
	c.Token(ctx)
	clk.advance(5*time.Minute - time.Second)
	if tok, expiry, _ := c.Token(ctx); tok != "token-1" || !expiry.IsZero() || src.calls.Load() != 1 {
		t.Fatalf("want reuse, got %q %v after %d calls", tok, expiry, src.calls.Load())
	}
	clk.advance(time.Second)
	if tok, _, _ := c.Token(ctx); tok != "token-2" || src.calls.Load() != 2 {
		t.Fatalf("want refresh after 5 minutes, got %q after %d calls", tok, src.calls.Load())
	}
}

func TestCachedConcurrentCallersShareOneFetch(t *testing.T) {
	src := &fakeSource{fn: func(call int) (string, time.Time, error) {
		time.Sleep(5 * time.Millisecond)
		return fmt.Sprintf("token-%d", call), time.Now().Add(time.Hour), nil
	}}
	c := Cached(src, time.Minute)
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if tok, _, err := c.Token(context.Background()); err != nil || tok != "token-1" {
				t.Errorf("got %q, %v", tok, err)
			}
		})
	}
	wg.Wait()
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("source called %d times, want 1", n)
	}
}

func TestCachedNeverCachesErrors(t *testing.T) {
	boom := errors.New("token endpoint down")
	src := &fakeSource{fn: func(call int) (string, time.Time, error) {
		if call == 1 {
			return "", time.Time{}, boom
		}
		return "token-after-failure", time.Now().Add(time.Hour), nil
	}}
	c := Cached(src, time.Minute)
	if _, _, err := c.Token(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("first call: got %v", err)
	}
	if tok, _, err := c.Token(context.Background()); err != nil || tok != "token-after-failure" || src.calls.Load() != 2 {
		t.Fatalf("second call: %q %v after %d calls", tok, err, src.calls.Load())
	}
}

func TestCachedHonoursContextAndHidesTokenInDumps(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	src := &fakeSource{fn: func(int) (string, time.Time, error) {
		close(started)
		<-release
		return "slow-token-value-777", time.Time{}, nil
	}}
	c := Cached(src, 0)
	done := make(chan struct{})
	go func() { defer close(done); c.Token(context.Background()) }()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := c.Token(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a waiting caller must give up with its context, got %v", err)
	}
	close(release)
	<-done
	for _, dump := range []string{fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c)} {
		if strings.Contains(dump, "slow-token-value-777") {
			t.Fatalf("token leaked into a struct dump: %s", dump)
		}
	}
}

func TestEnvTokenJWTExpiry(t *testing.T) {
	redact.Reset()
	exp := time.Now().Add(40 * time.Minute).Truncate(time.Second)
	token := fakeJWT(t, map[string]any{"exp": exp.Unix(), "aud": "https://graph.microsoft.com"})
	t.Setenv("EE_AUTH_TEST_GRAPH_TOKEN", token+"\n")
	got, expiry, err := EnvToken("EE_AUTH_TEST_GRAPH_TOKEN").Token(context.Background())
	if err != nil || got != token || !expiry.Equal(exp) {
		t.Fatalf("got expiry %v (want %v), err %v", expiry, exp, err)
	}
	assertMasked(t, token)
}

func TestEnvTokenExpired(t *testing.T) {
	token := fakeJWT(t, map[string]any{"exp": time.Now().Add(-time.Minute).Unix()})
	t.Setenv("EE_AUTH_TEST_GRAPH_TOKEN", token)
	_, _, err := EnvToken("EE_AUTH_TEST_GRAPH_TOKEN").Token(context.Background())
	if err == nil {
		t.Fatal("an expired token must be refused")
	}
	msg := err.Error()
	for _, want := range []string{"expired", "EE_AUTH_TEST_GRAPH_TOKEN", "az account get-access-token --resource-type ms-graph"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, token) || strings.Contains(msg, strings.Split(token, ".")[1]) {
		t.Fatalf("error leaks the token: %q", msg)
	}
}

func TestEnvTokenOpaqueAndMissing(t *testing.T) {
	redact.Reset()
	for _, token := range []string{
		"opaque-access-token-0123456789",
		"three.dotted.parts-but-not-a-jwt",
		fakeJWT(t, map[string]any{"sub": "no exp claim"}),
	} {
		t.Setenv("EE_AUTH_TEST_GRAPH_TOKEN", token)
		got, expiry, err := EnvToken("EE_AUTH_TEST_GRAPH_TOKEN").Token(context.Background())
		if err != nil || got != token || !expiry.IsZero() {
			t.Fatalf("%q: got %q %v %v", token, got, expiry, err)
		}
		assertMasked(t, token)
	}
	unset(t, "EE_AUTH_TEST_GRAPH_TOKEN")
	if _, _, err := EnvToken("EE_AUTH_TEST_GRAPH_TOKEN").Token(context.Background()); !errors.Is(err, ErrMissingCredential) {
		t.Fatalf("unset: got %v", err)
	}
	if _, _, err := EnvToken("<GRAPH_ACCESS_TOKEN_ENV_NAME>").Token(context.Background()); !errors.Is(err, ErrMissingCredential) {
		t.Fatalf("placeholder: got %v", err)
	}
}
