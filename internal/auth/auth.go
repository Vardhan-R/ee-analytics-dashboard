// Package auth supplies credentials to the read-only source adapters: HTTP
// Basic for Azure DevOps (PAT with an empty user) and JIRA (e-mail + API
// token), and bearer tokens for Microsoft Graph.
//
// Secrets are referenced by the NAME of an environment variable, read lazily
// at the moment of use, registered with package redact, and never placed in
// URLs, process arguments, error messages or long-lived structs.
package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"

	"ee-analytics/internal/httpx"
	"ee-analytics/internal/redact"
)

// ErrMissingCredential is wrapped by every "credential not configured/empty" failure.
var ErrMissingCredential = errors.New("auth: credential missing")

// envNameRE is the shape of a usable environment variable name.
var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// envValue returns the trimmed value of the named environment variable
// without registering it for redaction: tenant and client ids are not secrets
// and masking them would also mask look-alike text in collected data.
func envValue(name string) (string, error) {
	name = strings.TrimSpace(name)
	switch {
	case name == "" || strings.ContainsAny(name, "<>"):
		return "", fmt.Errorf("%w: environment variable NAME is not configured", ErrMissingCredential)
	case !envNameRE.MatchString(name):
		// Not echoed on purpose: a secret pasted where a variable name belongs must not reach a log.
		return "", fmt.Errorf("%w: environment variable NAME is not a valid variable name (configure the NAME of a variable, never a value)", ErrMissingCredential)
	}
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return "", fmt.Errorf("%w: environment variable %s is not set or is empty", ErrMissingCredential, name)
	}
	return v, nil
}

// EnvSecret reads a secret from the named environment variable, registers it
// with redact, and returns it. Errors wrap ErrMissingCredential and name the
// variable but never include a value. An empty name, or a template
// placeholder such as "<GRAPH_TENANT_ID_ENV_NAME>" (anything containing '<'
// or '>'), is reported as "environment variable NAME is not configured".
func EnvSecret(name string) (string, error) {
	v, err := envValue(name)
	if err != nil {
		return "", err
	}
	redact.Register(v)
	return v, nil
}

// Basic returns an httpx.Authorizer that sets HTTP Basic credentials read
// lazily from the environment on each request, so a missing variable fails
// clearly at first use and no secret is held by the authorizer. An empty user
// is valid (Azure DevOps PAT). The base64 pair is registered with redact.
func Basic(user, secretEnvName string) httpx.Authorizer {
	return httpx.AuthorizerFunc(func(_ context.Context, req *http.Request) error {
		if strings.ContainsAny(user, "<>") {
			return fmt.Errorf("%w: basic-auth user is still a placeholder", ErrMissingCredential)
		}
		secret, err := EnvSecret(secretEnvName)
		if err != nil {
			return err
		}
		redact.RegisterBasic(user, secret)
		req.SetBasicAuth(user, secret)
		return nil
	})
}
