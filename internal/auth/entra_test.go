package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"ee-analytics/internal/httpx"
	"ee-analytics/internal/redact"
)

const (
	testTenant   = "0f8fad5b-d9cb-469f-a165-70867728950e"
	testClientID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	testSecret   = "client~secret.Value-0123456789"
)

// tokenEndpoint is a fake Entra token endpoint that records what it received.
type tokenEndpoint struct {
	srv *httptest.Server

	mu       sync.Mutex
	hits     int
	method   string
	path     string
	rawQuery string
	ctype    string
	form     url.Values
}

func newTokenEndpoint(t *testing.T, status int, body string) *tokenEndpoint {
	t.Helper()
	e := &tokenEndpoint{}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		e.mu.Lock()
		e.hits++
		e.method, e.path, e.rawQuery, e.ctype, e.form = r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Content-Type"), r.PostForm
		e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *tokenEndpoint) options() ClientCredentialsOptions {
	return ClientCredentialsOptions{
		TenantIDEnv: "EE_AUTH_TEST_TENANT", ClientIDEnv: "EE_AUTH_TEST_CLIENT", ClientSecretEnv: "EE_AUTH_TEST_CLIENT_SECRET",
		AuthorityHost: strings.TrimPrefix(e.srv.URL, "http://"), AllowInsecureLocal: true,
	}
}

func (e *tokenEndpoint) count() int { e.mu.Lock(); defer e.mu.Unlock(); return e.hits }

func setClientEnv(t *testing.T) {
	t.Helper()
	t.Setenv("EE_AUTH_TEST_TENANT", testTenant)
	t.Setenv("EE_AUTH_TEST_CLIENT", testClientID)
	t.Setenv("EE_AUTH_TEST_CLIENT_SECRET", testSecret)
}

func TestClientCredentials(t *testing.T) {
	redact.Reset()
	setClientEnv(t)
	e := newTokenEndpoint(t, http.StatusOK, `{"token_type":"Bearer","expires_in":3599,"ext_expires_in":3599,"access_token":"issued-access-token-000111"}`)
	src, err := ClientCredentials(e.options())
	if err != nil {
		t.Fatal(err)
	}
	clk := newClock()
	src.(*clientCredentials).now = clk.now
	token, expiry, err := src.Token(context.Background())
	if err != nil || token != "issued-access-token-000111" || !expiry.Equal(clk.now().Add(3599*time.Second)) {
		t.Fatalf("token=%q expiry=%v err=%v", token, expiry, err)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.method != http.MethodPost || e.path != "/"+testTenant+"/oauth2/v2.0/token" {
		t.Fatalf("request = %s %s", e.method, e.path)
	}
	if e.rawQuery != "" {
		t.Fatalf("nothing may travel in the URL query, got %q", e.rawQuery)
	}
	if e.ctype != "application/x-www-form-urlencoded" {
		t.Fatalf("Content-Type = %q", e.ctype)
	}
	want := url.Values{
		"grant_type":    {"client_credentials"},
		"scope":         {"https://graph.microsoft.com/.default"},
		"client_id":     {testClientID},
		"client_secret": {testSecret},
	}
	if e.form.Encode() != want.Encode() {
		t.Fatalf("form fields = %v", redact.String(e.form.Encode()))
	}
	assertMasked(t, "issued-access-token-000111")
	assertMasked(t, testSecret)
	if got := redact.String("tenant " + testTenant); !strings.Contains(got, testTenant) {
		t.Fatal("the tenant id is an identifier, not a secret, and must not be registered for masking")
	}
}

func TestClientCredentialsExpiresInAsString(t *testing.T) {
	setClientEnv(t)
	e := newTokenEndpoint(t, http.StatusOK, `{"expires_in":"600","access_token":"issued-access-token-000222"}`)
	opts := e.options()
	opts.Scope = "https://graph.microsoft.com/.default offline"
	src, err := ClientCredentials(opts)
	if err != nil {
		t.Fatal(err)
	}
	clk := newClock()
	src.(*clientCredentials).now = clk.now
	if _, expiry, err := src.Token(context.Background()); err != nil || !expiry.Equal(clk.now().Add(10*time.Minute)) {
		t.Fatalf("expiry=%v err=%v", expiry, err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if got := e.form.Get("scope"); got != opts.Scope {
		t.Fatalf("scope = %q", got)
	}
}

func TestClientCredentialsInvalidClient(t *testing.T) {
	redact.Reset()
	setClientEnv(t)
	body := `{"error":"invalid_client","error_description":"AADSTS7000215: Invalid client secret provided for app '` + testClientID +
		`'. Trace ID: 11111111-2222-3333-4444-555555555555","error_codes":[7000215]}`
	e := newTokenEndpoint(t, http.StatusUnauthorized, body)
	src, err := ClientCredentials(e.options())
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = src.Token(context.Background())
	if err == nil {
		t.Fatal("want an error")
	}
	msg := err.Error()
	for _, want := range []string{"invalid_client", "AADSTS7000215", "HTTP 401"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q lacks %q", msg, want)
		}
	}
	for _, leak := range []string{"Invalid client secret provided", testClientID, testSecret, "Trace ID"} {
		if strings.Contains(msg, leak) {
			t.Errorf("error %q echoes %q", msg, leak)
		}
	}
	// A token-endpoint status must not look like the caller's own 401/403/404.
	if httpx.IsAuth(err) || httpx.IsNotFound(err) {
		t.Fatalf("the token error must not unwrap to an httpx.StatusError: %v", err)
	}
	if e.count() != 1 {
		t.Fatalf("a rejected request must not be retried (hits=%d)", e.count())
	}
}

func TestClientCredentialsRejectsBadTenant(t *testing.T) {
	setClientEnv(t)
	e := newTokenEndpoint(t, http.StatusOK, `{"access_token":"must-never-be-issued"}`)
	for _, tenant := range []string{"../x", "..", ".", "a/b", "a..b", "-tenant", "contoso.com?x=1", "ten ant", "%2e%2e"} {
		t.Setenv("EE_AUTH_TEST_TENANT", tenant)
		_, err := ClientCredentials(e.options())
		if err == nil {
			t.Fatalf("tenant %q must be rejected", tenant)
		}
		if !strings.Contains(err.Error(), "EE_AUTH_TEST_TENANT") || (len(tenant) > 2 && strings.Contains(err.Error(), tenant)) {
			t.Fatalf("tenant %q: error should name the variable, not the value: %v", tenant, err)
		}
	}
	// A tenant that turns invalid after construction is caught before the request.
	t.Setenv("EE_AUTH_TEST_TENANT", "contoso.onmicrosoft.com")
	src, err := ClientCredentials(e.options())
	if err != nil {
		t.Fatalf("a domain tenant is valid: %v", err)
	}
	t.Setenv("EE_AUTH_TEST_TENANT", "../x")
	if _, _, err := src.Token(context.Background()); err == nil {
		t.Fatal("want an error")
	}
	if e.count() != 0 {
		t.Fatalf("no request may be sent for an invalid tenant (hits=%d)", e.count())
	}
}

func TestClientCredentialsMissingEnvAndDefaults(t *testing.T) {
	setClientEnv(t)
	unset(t, "EE_AUTH_TEST_CLIENT_SECRET")
	opts := ClientCredentialsOptions{TenantIDEnv: "EE_AUTH_TEST_TENANT", ClientIDEnv: "EE_AUTH_TEST_CLIENT", ClientSecretEnv: "EE_AUTH_TEST_CLIENT_SECRET"}
	if _, err := ClientCredentials(opts); !errors.Is(err, ErrMissingCredential) || !strings.Contains(err.Error(), "EE_AUTH_TEST_CLIENT_SECRET") {
		t.Fatalf("want ErrMissingCredential naming the variable, got %v", err)
	}
	opts.ClientSecretEnv = "<GRAPH_CLIENT_SECRET_ENV_NAME>"
	if _, err := ClientCredentials(opts); !errors.Is(err, ErrMissingCredential) || !strings.Contains(err.Error(), "client secret") {
		t.Fatalf("placeholder name: got %v", err)
	}

	// Defaults (no request is made here): public authority, HTTPS only.
	setClientEnv(t)
	opts.ClientSecretEnv = "EE_AUTH_TEST_CLIENT_SECRET"
	src, err := ClientCredentials(opts)
	if err != nil {
		t.Fatal(err)
	}
	c := src.(*clientCredentials)
	if c.scheme != "https" || c.opts.AuthorityHost != "login.microsoftonline.com" || c.opts.Scope != "https://graph.microsoft.com/.default" {
		t.Fatalf("defaults: %s://%s scope %q", c.scheme, c.opts.AuthorityHost, c.opts.Scope)
	}
	if !c.http.HostAllowed("https://login.microsoftonline.com/"+testTenant+tokenPath) || c.http.HostAllowed("https://graph.microsoft.com/v1.0/me") {
		t.Fatal("the token client must be restricted to the authority host")
	}
	// AllowInsecureLocal never downgrades a non-loopback authority.
	opts.AllowInsecureLocal = true
	if src, err = ClientCredentials(opts); err != nil || src.(*clientCredentials).scheme != "https" {
		t.Fatalf("scheme for a public authority must stay https (err=%v)", err)
	}
	opts.AuthorityHost = "https://login.microsoftonline.com/"
	if _, err := ClientCredentials(opts); err == nil {
		t.Fatal("an authority with scheme or path must be rejected")
	}
}

func TestGraphTokenSourcePrecedence(t *testing.T) {
	redact.Reset()
	setClientEnv(t)
	t.Setenv("EE_AUTH_TEST_GRAPH_TOKEN", "ready-made-graph-token-0001")
	all := GraphConfig{
		TenantIDEnv: "EE_AUTH_TEST_TENANT", ClientIDEnv: "EE_AUTH_TEST_CLIENT", ClientSecretEnv: "EE_AUTH_TEST_CLIENT_SECRET",
		AccessTokenEnv: "EE_AUTH_TEST_GRAPH_TOKEN", UseAzCLI: true, AzTenantID: testTenant,
	}
	inner := func(src TokenSource) TokenSource {
		t.Helper()
		c, ok := src.(*cachedSource)
		if !ok || c.skew != 5*time.Minute {
			t.Fatalf("the source must be wrapped with Cached(…, 5m), got %T", src)
		}
		return c.src
	}

	// 1. Client credentials win when all three variables are configured and set.
	src, method, err := GraphTokenSource(all)
	if err != nil || method != "client_credentials" {
		t.Fatalf("method=%q err=%v", method, err)
	}
	if _, ok := inner(src).(*clientCredentials); !ok {
		t.Fatalf("got %T", inner(src))
	}

	// 2. Placeholder names count as unconfigured: fall back to the token variable.
	placeholders := all
	placeholders.TenantIDEnv, placeholders.ClientIDEnv, placeholders.ClientSecretEnv = "<GRAPH_TENANT_ID_ENV_NAME>", "<GRAPH_CLIENT_ID_ENV_NAME>", "<GRAPH_CLIENT_SECRET_ENV_NAME>"
	src, method, err = GraphTokenSource(placeholders)
	if err != nil || method != "env_token" {
		t.Fatalf("method=%q err=%v", method, err)
	}
	assertMasked(t, "ready-made-graph-token-0001") // already at selection, before first use
	if _, ok := inner(src).(*envToken); !ok {
		t.Fatalf("got %T", inner(src))
	}
	if token, _, err := src.Token(context.Background()); err != nil || token != "ready-made-graph-token-0001" {
		t.Fatalf("token=%q err=%v", token, err)
	}

	// 3. Configured names with one variable unset are not enough either.
	unset(t, "EE_AUTH_TEST_CLIENT_SECRET")
	if _, method, err = GraphTokenSource(all); err != nil || method != "env_token" {
		t.Fatalf("method=%q err=%v", method, err)
	}

	// 4. No token variable: the Azure CLI, when allowed. (Token is not called: that would run az.)
	unset(t, "EE_AUTH_TEST_GRAPH_TOKEN")
	src, method, err = GraphTokenSource(all)
	if err != nil || method != "az_cli" {
		t.Fatalf("method=%q err=%v", method, err)
	}
	if az, ok := inner(src).(*azCLI); !ok || az.opts.TenantID != testTenant || az.opts.Run != nil {
		t.Fatalf("got %T", inner(src))
	}
	placeholders.AccessTokenEnv, placeholders.AzTenantID = "<GRAPH_ACCESS_TOKEN_ENV_NAME>", "<AZ_TENANT_ID>"
	src, method, err = GraphTokenSource(placeholders)
	if err != nil || method != "az_cli" || inner(src).(*azCLI).opts.TenantID != "" {
		t.Fatalf("placeholder tenant must mean the CLI default: method=%q err=%v", method, err)
	}

	// 5. Nothing usable: an error that says what to configure, with names only.
	placeholders.UseAzCLI = false
	for _, cfg := range []GraphConfig{{}, placeholders, {TenantIDEnv: "EE_AUTH_TEST_TENANT", ClientIDEnv: "EE_AUTH_TEST_CLIENT", ClientSecretEnv: "EE_AUTH_TEST_CLIENT_SECRET"}} {
		src, method, err = GraphTokenSource(cfg)
		if src != nil || method != "" || !errors.Is(err, ErrMissingCredential) {
			t.Fatalf("want ErrMissingCredential, got %v %q %v", src, method, err)
		}
		for _, want := range []string{"client credentials", "access token", "Azure CLI", "az login"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q lacks %q", err, want)
			}
		}
		if strings.Contains(err.Error(), testTenant) || strings.Contains(err.Error(), testClientID) {
			t.Fatalf("error must not contain values: %v", err)
		}
	}
	if !strings.Contains(err.Error(), "EE_AUTH_TEST_CLIENT_SECRET is not set") || !strings.Contains(err.Error(), "tenant id: set") {
		t.Fatalf("error should say which variable is missing: %v", err)
	}
}

func TestGraphTokenSourceDoesNotFallThroughOnBadTenant(t *testing.T) {
	setClientEnv(t)
	t.Setenv("EE_AUTH_TEST_TENANT", "../x")
	t.Setenv("EE_AUTH_TEST_GRAPH_TOKEN", "ready-made-graph-token-0001")
	_, method, err := GraphTokenSource(GraphConfig{
		TenantIDEnv: "EE_AUTH_TEST_TENANT", ClientIDEnv: "EE_AUTH_TEST_CLIENT", ClientSecretEnv: "EE_AUTH_TEST_CLIENT_SECRET",
		AccessTokenEnv: "EE_AUTH_TEST_GRAPH_TOKEN", UseAzCLI: true,
	})
	if err == nil || method != "" || errors.Is(err, ErrMissingCredential) {
		t.Fatalf("a malformed tenant must be an error, not a silent switch of identity: method=%q err=%v", method, err)
	}
}
