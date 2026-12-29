package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"ee-analytics/internal/httpx"
	"ee-analytics/internal/redact"
)

const (
	defaultScope     = "https://graph.microsoft.com/.default"
	defaultAuthority = "login.microsoftonline.com"
	tokenPath        = "/oauth2/v2.0/token"
	graphSkew        = 5 * time.Minute
)

// tenantRE accepts a GUID or a domain name: dot-separated labels of letters,
// digits and inner hyphens. It is deliberately narrower than "[A-Za-z0-9.-]+"
// so that "..", a leading '-' (an option for az) or an empty label can never
// reach a URL path or a command line.
var tenantRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`)

func validTenant(tenant string) bool { return len(tenant) <= 253 && tenantRE.MatchString(tenant) }

var (
	aadErrorRE = regexp.MustCompile(`"error"\s*:\s*"([A-Za-z0-9_]{1,64})"`)
	aadCodeRE  = regexp.MustCompile(`AADSTS\d{3,8}`)
)

// ClientCredentialsOptions configures the OAuth2 client-credentials flow for an approved application identity.
type ClientCredentialsOptions struct {
	TenantIDEnv, ClientIDEnv, ClientSecretEnv string // NAMES of environment variables
	Scope                                     string // default "https://graph.microsoft.com/.default"
	AuthorityHost                             string // default "login.microsoftonline.com"; tests may pass a loopback host:port
	AllowInsecureLocal                        bool   // tests only
}

type clientCredentials struct {
	opts   ClientCredentialsOptions
	http   *httpx.Client
	scheme string
	now    func() time.Time
}

// ClientCredentials returns a source that posts a form to
// https://{authority}/{tenant}/oauth2/v2.0/token through its own httpx client,
// restricted to the authority host and to that single POST path (the call
// obtains a token; it mutates nothing). The three variables must be set and
// the tenant must be a GUID or domain name when the source is built; they are
// read again for every token request and never retained. A rejected request
// yields an error carrying the AAD error code (e.g. "invalid_client") but not
// the description, which can echo request input.
func ClientCredentials(opts ClientCredentialsOptions) (TokenSource, error) {
	if opts.Scope == "" {
		opts.Scope = defaultScope
	}
	if opts.AuthorityHost == "" {
		opts.AuthorityHost = defaultAuthority
	}
	c := &clientCredentials{opts: opts, scheme: "https", now: time.Now}
	if opts.AllowInsecureLocal && isLoopback(opts.AuthorityHost) {
		c.scheme = "http"
	}
	if _, _, _, err := c.credentials(); err != nil {
		return nil, err
	}
	var err error
	c.http, err = httpx.New(httpx.Options{
		Name:               "entra-token",
		AllowedHosts:       []string{opts.AuthorityHost},
		AllowInsecureLocal: opts.AllowInsecureLocal,
		ReadOnlyPOSTPaths:  []string{tokenPath},
	})
	if err != nil {
		return nil, fmt.Errorf("auth: authority must be a bare host[:port]: %w", err)
	}
	return c, nil
}

func isLoopback(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// credentials reads and validates the three values; only the secret is registered for redaction.
func (c *clientCredentials) credentials() (tenant, clientID, secret string, err error) {
	if tenant, err = envValue(c.opts.TenantIDEnv); err != nil {
		return "", "", "", fmt.Errorf("graph tenant id: %w", err)
	}
	if !validTenant(tenant) {
		return "", "", "", fmt.Errorf("auth: the tenant id in environment variable %s is neither a GUID nor a domain name", strings.TrimSpace(c.opts.TenantIDEnv))
	}
	if clientID, err = envValue(c.opts.ClientIDEnv); err != nil {
		return "", "", "", fmt.Errorf("graph client id: %w", err)
	}
	if secret, err = EnvSecret(c.opts.ClientSecretEnv); err != nil {
		return "", "", "", fmt.Errorf("graph client secret: %w", err)
	}
	return tenant, clientID, secret, nil
}

func (c *clientCredentials) Token(ctx context.Context) (string, time.Time, error) {
	tenant, clientID, secret, err := c.credentials()
	if err != nil {
		return "", time.Time{}, err
	}
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {clientID},
		"client_secret": {secret},
		"scope":         {c.opts.Scope},
	}
	resp, err := c.http.Do(ctx, httpx.Request{
		Method: http.MethodPost,
		URL:    c.scheme + "://" + c.opts.AuthorityHost + "/" + url.PathEscape(tenant) + tokenPath,
		Header: http.Header{"Content-Type": {"application/x-www-form-urlencoded"}},
		Body:   []byte(form.Encode()),
	})
	if err != nil {
		var se *httpx.StatusError
		if errors.As(err, &se) {
			// A fresh error, not a wrapped one: the response snippet may echo request
			// input, and callers classifying their own HTTP status (403/404 from
			// Graph) must not mistake a token-endpoint status for it.
			return "", time.Time{}, fmt.Errorf("auth: client-credentials token request rejected (HTTP %d)%s", se.Status, aadError(se.Snippet))
		}
		return "", time.Time{}, fmt.Errorf("auth: client-credentials token request failed: %w", err)
	}
	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   any    `json:"expires_in"`
	}
	if json.Unmarshal(resp.Body, &body) != nil || body.AccessToken == "" {
		return "", time.Time{}, errors.New("auth: token endpoint answered without an access_token")
	}
	redact.Register(body.AccessToken)
	var expiry time.Time
	if secs, ok := seconds(body.ExpiresIn); ok {
		expiry = c.now().Add(time.Duration(secs) * time.Second)
	}
	return body.AccessToken, expiry, nil
}

// aadError extracts the OAuth error code and the AADSTS number from an error
// body; the free-text description is dropped.
func aadError(snippet string) string {
	var parts []string
	if m := aadErrorRE.FindStringSubmatch(snippet); m != nil {
		parts = append(parts, m[1])
	}
	if code := aadCodeRE.FindString(snippet); code != "" {
		parts = append(parts, code)
	}
	if len(parts) == 0 {
		return ""
	}
	return ": " + strings.Join(parts, " ")
}

// GraphConfig mirrors the operator settings; names may be empty or placeholders.
type GraphConfig struct {
	TenantIDEnv, ClientIDEnv, ClientSecretEnv string
	AccessTokenEnv                            string // NAME of an env var holding a token (not a command)
	UseAzCLI                                  bool
	AzTenantID                                string
}

// GraphTokenSource picks, in order: client credentials when all three env
// NAMES are configured and set; else AccessTokenEnv when configured and set;
// else the Azure CLI when UseAzCLI; else an error wrapping
// ErrMissingCredential that lists what to configure. It returns the chosen
// method name ("client_credentials" | "env_token" | "az_cli") for
// diagnostics; the source is wrapped with Cached(…, 5*time.Minute). A chosen
// method that is misconfigured (e.g. a malformed tenant id) is an error: the
// selection never falls through to a different identity silently.
func GraphTokenSource(cfg GraphConfig) (src TokenSource, method string, err error) {
	set := func(name string) bool { _, err := envValue(name); return err == nil }
	secretSet := func(name string) bool { _, err := EnvSecret(name); return err == nil } // also masks it from now on
	switch {
	case set(cfg.TenantIDEnv) && set(cfg.ClientIDEnv) && set(cfg.ClientSecretEnv):
		src, err = ClientCredentials(ClientCredentialsOptions{
			TenantIDEnv: cfg.TenantIDEnv, ClientIDEnv: cfg.ClientIDEnv, ClientSecretEnv: cfg.ClientSecretEnv,
		})
		if err != nil {
			return nil, "", err
		}
		return Cached(src, graphSkew), "client_credentials", nil
	case secretSet(cfg.AccessTokenEnv):
		return Cached(EnvToken(cfg.AccessTokenEnv), graphSkew), "env_token", nil
	case cfg.UseAzCLI:
		tenant := strings.TrimSpace(cfg.AzTenantID)
		if strings.ContainsAny(tenant, "<>") {
			tenant = "" // an unfilled placeholder means "the CLI's default tenant"
		}
		return Cached(AzCLI(AzCLIOptions{TenantID: tenant}), graphSkew), "az_cli", nil
	}
	state := func(label, name string) string {
		if _, err := envValue(name); err != nil {
			return label + ": " + strings.TrimPrefix(err.Error(), ErrMissingCredential.Error()+": ")
		}
		return label + ": set"
	}
	return nil, "", fmt.Errorf("%w: no Microsoft Graph credential is available; configure one of: "+
		"(1) client credentials, as the NAMES of three environment variables that are set [%s; %s; %s]; "+
		"(2) a ready-made access token, as the NAME of an environment variable that is set [%s]; "+
		"(3) the Azure CLI fallback (UseAzCLI) after `az login`",
		ErrMissingCredential,
		state("tenant id", cfg.TenantIDEnv), state("client id", cfg.ClientIDEnv), state("client secret", cfg.ClientSecretEnv),
		state("access token", cfg.AccessTokenEnv))
}
