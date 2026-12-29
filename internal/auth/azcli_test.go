package auth

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"ee-analytics/internal/redact"
)

// azRunner is an injected command runner: it records the invocation and
// replies with canned output, so the real az binary is never executed.
type azRunner struct {
	out   string
	err   error
	calls int
	name  string
	args  []string
	limit time.Duration // time left on the context the runner was given
}

func (r *azRunner) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	r.calls++
	r.name, r.args = name, args
	if deadline, ok := ctx.Deadline(); ok {
		r.limit = time.Until(deadline)
	}
	return []byte(r.out), r.err
}

var azBaseArgs = []string{"account", "get-access-token", "--resource-type", "ms-graph", "--output", "json"}

func TestAzCLIArgvAndEpochExpiry(t *testing.T) {
	redact.Reset()
	r := &azRunner{out: `{"accessToken":"az-cli-access-token-0001","expiresOn":"2026-11-29 10:00:00.000000","expires_on":1795946400,` +
		`"subscription":"s","tenant":"t","tokenType":"Bearer"}`}
	token, expiry, err := AzCLI(AzCLIOptions{Run: r.run}).Token(context.Background())
	if err != nil || token != "az-cli-access-token-0001" {
		t.Fatalf("token=%q err=%v", token, err)
	}
	if !expiry.Equal(time.Unix(1795946400, 0)) {
		t.Fatalf("expires_on (epoch seconds) must win, got %v", expiry)
	}
	if r.name != "az" || !slices.Equal(r.args, azBaseArgs) {
		t.Fatalf("argv = %s %q", r.name, r.args)
	}
	if strings.Contains(strings.Join(r.args, " "), token) {
		t.Fatal("no secret may appear in argv")
	}
	if r.limit <= 0 || r.limit > 60*time.Second {
		t.Fatalf("the run must be bounded by the default 60s timeout, got %v", r.limit)
	}
	assertMasked(t, "az-cli-access-token-0001")
}

func TestAzCLIExpiryFormats(t *testing.T) {
	local := time.Date(2026, 11, 29, 10, 30, 0, 0, time.Local)
	for name, tc := range map[string]struct {
		out  string
		want time.Time
	}{
		"epoch as string":  {`{"accessToken":"az-cli-access-token-0002","expires_on":"1795946400"}`, time.Unix(1795946400, 0)},
		"local expiresOn":  {`{"accessToken":"az-cli-access-token-0002","expiresOn":"2026-11-29 10:30:00.000000"}`, local},
		"no expiry at all": {`{"accessToken":"az-cli-access-token-0002"}`, time.Time{}},
		"garbage expiry":   {`{"accessToken":"az-cli-access-token-0002","expiresOn":"soon","expires_on":{}}`, time.Time{}},
	} {
		r := &azRunner{out: tc.out}
		token, expiry, err := AzCLI(AzCLIOptions{Run: r.run}).Token(context.Background())
		if err != nil || token != "az-cli-access-token-0002" || !expiry.Equal(tc.want) {
			t.Errorf("%s: token=%q expiry=%v (want %v) err=%v", name, token, expiry, tc.want, err)
		}
	}
}

func TestAzCLIOptions(t *testing.T) {
	r := &azRunner{out: `{"accessToken":"az-cli-access-token-0003"}`}
	src := AzCLI(AzCLIOptions{Path: "/opt/tools/az", TenantID: testTenant, Timeout: 5 * time.Second, Run: r.run})
	if _, _, err := src.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(azBaseArgs), "--tenant", testTenant)
	if r.name != "/opt/tools/az" || !slices.Equal(r.args, want) {
		t.Fatalf("argv = %s %q", r.name, r.args)
	}
	if r.limit <= 0 || r.limit > 5*time.Second {
		t.Fatalf("timeout not applied: %v", r.limit)
	}

	// Values that could smuggle an option or a path are refused before anything runs.
	for _, opts := range []AzCLIOptions{
		{TenantID: "--query"}, {TenantID: "../x"}, {TenantID: "a b"}, {TenantID: "<AZ_TENANT_ID>"},
		{Resource: "--help"}, {Resource: "https://graph.microsoft.com"}, {Resource: "ms-graph --debug"},
	} {
		r := &azRunner{out: `{"accessToken":"az-cli-access-token-0003"}`}
		opts.Run = r.run
		if _, _, err := AzCLI(opts).Token(context.Background()); err == nil || r.calls != 0 {
			t.Errorf("%+v: want an error before running az (calls=%d, err=%v)", opts.TenantID+opts.Resource, r.calls, err)
		}
	}
}

func TestAzCLINotLoggedIn(t *testing.T) {
	redact.Reset()
	redact.Register("stale-refresh-token-9999")
	r := &azRunner{err: &exec.ExitError{Stderr: []byte("\nERROR: Please run 'az login' to setup account. stale-refresh-token-9999\n" +
		"Signed-in account: someone@example.com (subscription 1234)\n")}}
	_, _, err := AzCLI(AzCLIOptions{Run: r.run}).Token(context.Background())
	if err == nil {
		t.Fatal("want an error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "run `az login`") || !strings.Contains(msg, "Please run 'az login' to setup account.") {
		t.Fatalf("error is not actionable: %q", msg)
	}
	for _, leak := range []string{"someone@example.com", "subscription 1234", "stale-refresh-token-9999"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("error leaks %q: %q", leak, msg)
		}
	}

	// Output that is not the expected JSON is reported without being echoed.
	r = &azRunner{out: "WARNING: something unexpected account=someone@example.com"}
	if _, _, err = AzCLI(AzCLIOptions{Run: r.run}).Token(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "az login") || strings.Contains(err.Error(), "someone@example.com") {
		t.Fatalf("unexpected output: got %v", err)
	}
}

func TestAzCLIMissingBinary(t *testing.T) {
	wantMissing := func(label string, err error) {
		t.Helper()
		if !errors.Is(err, errAzMissing) || !strings.Contains(err.Error(), "az login") || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("%s: want the 'az not found' error, got %v", label, err)
		}
	}
	// Reported by an injected runner.
	r := &azRunner{err: &exec.Error{Name: "az", Err: exec.ErrNotFound}}
	_, _, err := AzCLI(AzCLIOptions{Run: r.run}).Token(context.Background())
	wantMissing("injected runner", err)

	// Default runner with a path that does not exist: nothing is executed.
	_, _, err = AzCLI(AzCLIOptions{Path: filepath.Join(t.TempDir(), "az-is-not-here")}).Token(context.Background())
	wantMissing("missing path", err)

	// Default runner with az absent from PATH (PATH is an empty directory, so the real az cannot be found).
	t.Setenv("PATH", t.TempDir())
	_, _, err = AzCLI(AzCLIOptions{}).Token(context.Background())
	wantMissing("lookup in PATH", err)
}

func TestAzCLITimeoutAndCancel(t *testing.T) {
	slow := func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	_, _, err := AzCLI(AzCLIOptions{Run: slow, Timeout: 10 * time.Millisecond}).Token(context.Background())
	if err == nil || !strings.Contains(err.Error(), "did not answer within 10ms") || !strings.Contains(err.Error(), "az login") {
		t.Fatalf("timeout: got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err = AzCLI(AzCLIOptions{Run: slow}).Token(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: got %v", err)
	}
}
