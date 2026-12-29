package auth

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"ee-analytics/internal/redact"
)

// AzCLIOptions configures the Azure CLI fallback for interactive, operator-approved use.
type AzCLIOptions struct {
	Path     string                                                                 // default: look up "az" in PATH
	Resource string                                                                 // default "ms-graph" → `--resource-type ms-graph`
	TenantID string                                                                 // optional → `--tenant <id>` (a GUID or domain name)
	Run      func(ctx context.Context, name string, args ...string) ([]byte, error) // injected in tests; default exec.CommandContext(...).Output()
	Timeout  time.Duration                                                          // default 60s
}

var azResourceRE = regexp.MustCompile(`^[a-z][a-z-]{1,31}$`)

var errAzMissing = errors.New("auth: the Azure CLI (az) was not found; install it and run `az login`, or configure another Graph credential")

type azCLI struct{ opts AzCLIOptions }

// AzCLI returns a source that runs
// `az account get-access-token --resource-type ms-graph --output json`
// (plus `--tenant <id>` when set; no secret ever appears in argv), parses
// {"accessToken", "expires_on" (epoch seconds, number or string) | "expiresOn"
// (local "2006-01-02 15:04:05.000000")} and registers the token with redact.
// A missing binary or a CLI that is not logged in yields an actionable error
// ("run `az login`") carrying at most the redacted first line of stderr.
func AzCLI(opts AzCLIOptions) TokenSource { return &azCLI{opts: opts} }

func (a *azCLI) Token(ctx context.Context) (string, time.Time, error) {
	resource := cmp.Or(a.opts.Resource, "ms-graph")
	if !azResourceRE.MatchString(resource) {
		return "", time.Time{}, errors.New("auth: Azure CLI resource must be a resource type such as \"ms-graph\"")
	}
	args := []string{"account", "get-access-token", "--resource-type", resource, "--output", "json"}
	if a.opts.TenantID != "" {
		if !validTenant(a.opts.TenantID) {
			return "", time.Time{}, errors.New("auth: Azure CLI tenant id is neither a GUID nor a domain name")
		}
		args = append(args, "--tenant", a.opts.TenantID)
	}
	run := a.opts.Run
	if run == nil {
		run = runCommand
	}
	timeout := a.opts.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := run(runCtx, cmp.Or(a.opts.Path, "az"), args...)
	switch {
	case err == nil:
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return "", time.Time{}, errAzMissing
	case ctx.Err() != nil:
		return "", time.Time{}, ctx.Err()
	case runCtx.Err() != nil:
		return "", time.Time{}, fmt.Errorf("auth: the Azure CLI did not answer within %s; run `az login` in a terminal and retry", timeout)
	default:
		detail := err.Error()
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			detail = string(exit.Stderr)
		}
		return "", time.Time{}, fmt.Errorf("auth: the Azure CLI could not provide a Graph token; run `az login` and retry (az: %s)", firstLine(detail))
	}
	var body struct {
		AccessToken string `json:"accessToken"`
		ExpiresOn   string `json:"expiresOn"`
		ExpiresAt   any    `json:"expires_on"`
	}
	if json.Unmarshal(out, &body) != nil || body.AccessToken == "" {
		return "", time.Time{}, errors.New("auth: the Azure CLI printed no access token; run `az login` and retry")
	}
	redact.Register(body.AccessToken)
	var expiry time.Time
	if secs, ok := seconds(body.ExpiresAt); ok {
		expiry = time.Unix(secs, 0)
	} else if t, err := time.ParseInLocation("2006-01-02 15:04:05", body.ExpiresOn, time.Local); err == nil {
		expiry = t // fractional seconds are accepted by the parser without being in the layout
	}
	return body.AccessToken, expiry, nil
}

func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 2 * time.Second // do not hang on a child that keeps the pipes open after the timeout
	return cmd.Output()
}

// firstLine returns the first non-empty line of s, redacted and then truncated.
func firstLine(s string) string {
	for line := range strings.Lines(s) {
		if line = redact.String(strings.TrimSpace(line)); line != "" {
			if r := []rune(line); len(r) > 200 {
				line = string(r[:200]) + "…"
			}
			return line
		}
	}
	return "no output"
}
