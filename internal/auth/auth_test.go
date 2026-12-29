package auth

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"ee-analytics/internal/httpx"
	"ee-analytics/internal/redact"
)

// unset guarantees the variable is absent for the test and restored afterwards.
func unset(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

// assertMasked fails when redact.String lets the secret through.
func assertMasked(t *testing.T, secret string) {
	t.Helper()
	if got := redact.String("prefix " + secret + " suffix"); strings.Contains(got, secret) {
		t.Fatalf("secret is not masked by redact.String: %q", got)
	}
}

func newRequest(t *testing.T) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "https://example.invalid/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestEnvSecret(t *testing.T) {
	redact.Reset()
	t.Setenv("EE_AUTH_TEST_SECRET", "  s3cr3t-value-0001\n")
	got, err := EnvSecret("EE_AUTH_TEST_SECRET")
	if err != nil || got != "s3cr3t-value-0001" {
		t.Fatalf("got %q, %v", got, err)
	}
	assertMasked(t, "s3cr3t-value-0001")

	unset(t, "EE_AUTH_TEST_UNSET")
	t.Setenv("EE_AUTH_TEST_EMPTY", "   ")
	for _, name := range []string{"EE_AUTH_TEST_UNSET", "EE_AUTH_TEST_EMPTY"} {
		_, err := EnvSecret(name)
		if !errors.Is(err, ErrMissingCredential) || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s: want ErrMissingCredential naming the variable, got %v", name, err)
		}
	}
}

func TestEnvSecretNameNotConfigured(t *testing.T) {
	for _, name := range []string{"", "   ", "<GRAPH_TENANT_ID_ENV_NAME>", "<ADO_PAT_ENV_NAME>", "PREFIX_<X>"} {
		_, err := EnvSecret(name)
		if !errors.Is(err, ErrMissingCredential) || !strings.Contains(err.Error(), "NAME is not configured") {
			t.Fatalf("%q: want a 'NAME is not configured' error, got %v", name, err)
		}
	}
	// A value pasted where a name belongs is refused without being echoed.
	const pasted = "p@ssw0rd/with=odd+chars"
	_, err := EnvSecret(pasted)
	if !errors.Is(err, ErrMissingCredential) || strings.Contains(err.Error(), pasted) {
		t.Fatalf("want a non-echoing ErrMissingCredential, got %v", err)
	}
}

func TestBasicPATWithEmptyUser(t *testing.T) {
	redact.Reset()
	t.Setenv("EE_AUTH_TEST_PAT", "pat-value-abcdef0123456789")
	req := newRequest(t)
	if err := Basic("", "EE_AUTH_TEST_PAT").Apply(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	pair := base64.StdEncoding.EncodeToString([]byte(":pat-value-abcdef0123456789"))
	if got := req.Header.Get("Authorization"); got != "Basic "+pair {
		t.Fatalf("Authorization = %q", got)
	}
	assertMasked(t, "pat-value-abcdef0123456789")
	assertMasked(t, pair)
}

func TestBasicEmailAndToken(t *testing.T) {
	redact.Reset()
	t.Setenv("EE_AUTH_TEST_JIRA", "jira-api-token-000111222")
	req := newRequest(t)
	if err := Basic("someone@example.com", "EE_AUTH_TEST_JIRA").Apply(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	user, pass, ok := req.BasicAuth()
	if !ok || user != "someone@example.com" || pass != "jira-api-token-000111222" {
		t.Fatalf("basic auth = %q/%q/%v", user, pass, ok)
	}
	assertMasked(t, "jira-api-token-000111222")
	assertMasked(t, base64.StdEncoding.EncodeToString([]byte("someone@example.com:jira-api-token-000111222")))
}

func TestBasicIsLazy(t *testing.T) {
	unset(t, "EE_AUTH_TEST_LATE")
	a := Basic("", "EE_AUTH_TEST_LATE") // building it must not fail or read anything
	req := newRequest(t)
	err := a.Apply(context.Background(), req)
	if !errors.Is(err, ErrMissingCredential) || !strings.Contains(err.Error(), "EE_AUTH_TEST_LATE") {
		t.Fatalf("want ErrMissingCredential naming the variable, got %v", err)
	}
	if req.Header.Get("Authorization") != "" {
		t.Fatal("no header may be set when the credential is missing")
	}
	t.Setenv("EE_AUTH_TEST_LATE", "late-secret-value-42")
	if err := a.Apply(context.Background(), req); err != nil {
		t.Fatalf("the variable is read on each request, got %v", err)
	}
	if _, pass, _ := req.BasicAuth(); pass != "late-secret-value-42" {
		t.Fatalf("password = %q", pass)
	}
	if err := Basic("<JIRA_EMAIL>", "EE_AUTH_TEST_LATE").Apply(context.Background(), newRequest(t)); !errors.Is(err, ErrMissingCredential) {
		t.Fatalf("placeholder user: got %v", err)
	}
}

// The authorizers plug into httpx: the header arrives, and a missing
// credential surfaces as ErrMissingCredential without any request being sent.
func TestBasicThroughHTTPX(t *testing.T) {
	var (
		mu               sync.Mutex
		hits             int
		gotUser, gotPass string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		gotUser, gotPass, _ = r.BasicAuth()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	client := func(a httpx.Authorizer) *httpx.Client {
		c, err := httpx.New(httpx.Options{
			Name: "ado", AllowedHosts: []string{strings.TrimPrefix(srv.URL, "http://")}, AllowInsecureLocal: true,
			RatePerSecond: 1e6, MaxRetries: -1, Auth: a,
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	t.Setenv("EE_AUTH_TEST_PAT", "pat-value-abcdef0123456789")
	if _, err := client(Basic("", "EE_AUTH_TEST_PAT")).GetJSON(context.Background(), srv.URL+"/x", nil, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if hits != 1 || gotUser != "" || gotPass != "pat-value-abcdef0123456789" {
		t.Fatalf("hits=%d user=%q pass=%q", hits, gotUser, gotPass)
	}
	mu.Unlock()
	unset(t, "EE_AUTH_TEST_PAT")
	_, err := client(Basic("", "EE_AUTH_TEST_PAT")).GetJSON(context.Background(), srv.URL+"/x", nil, nil)
	if !errors.Is(err, ErrMissingCredential) || !strings.Contains(err.Error(), "EE_AUTH_TEST_PAT") {
		t.Fatalf("want ErrMissingCredential naming the variable, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 1 {
		t.Fatalf("a request was sent without credentials (hits=%d)", hits)
	}
}
