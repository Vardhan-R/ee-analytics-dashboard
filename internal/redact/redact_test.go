package redact

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestRegisteredSecretsAreMaskedInEveryForm(t *testing.T) {
	Reset()
	defer Reset()
	const pat = "pat-value-0123456789abcdef"
	Register(pat, "abc") // too short: ignored
	RegisterBasic("user@example.test", "token-value-9876543210")
	for _, s := range []string{
		"plain " + pat,
		"query https://h/x?foo=" + pat,
		"basic " + "OnBhdC12YWx1ZS0wMTIzNDU2Nzg5YWJjZGVm",                 // base64(":"+pat)
		"header dXNlckBleGFtcGxlLnRlc3Q6dG9rZW4tdmFsdWUtOTg3NjU0MzIxMA==", // base64(user:token)
	} {
		out := String(s)
		if strings.Contains(out, pat) || strings.Contains(out, "OnBhdC12YWx1ZS0w") || strings.Contains(out, "dXNlckBleGFtcGxl") || !strings.Contains(out, Mask) {
			t.Fatalf("not masked: %q → %q", s, out)
		}
	}
	if String("abc is short") != "abc is short" {
		t.Fatal("short values must not mask unrelated text")
	}
}

func TestCredentialShapedTextIsMaskedWithoutRegistration(t *testing.T) {
	Reset()
	cases := map[string]string{
		"Authorization: Basic QWxhZGRpbjpvcGVuIHNlc2FtZQ==":                         "QWxhZGRpbjpvcGVu",
		"sent header authorization=Bearer abc.def.ghi-jkl":                          "abc.def.ghi",
		"GET https://alice:s3cret@host.example/path":                                "s3cret",
		"https://h/x?access_token=tok12345&y=1":                                     "tok12345",
		`{"client_secret":"shhh-very-secret","ok":true}`:                            "shhh-very-secret",
		"token eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.c2lnbmF0dXJlLXZhbA": "eyJzdWIiOiIx",
	}
	for in, leak := range cases {
		if out := String(in); strings.Contains(out, leak) {
			t.Errorf("leak %q in %q", leak, out)
		}
	}
	if got := URL("https://bob:pw@h.example/a?sig=zzz&keep=1"); strings.Contains(got, "pw@") || strings.Contains(got, "zzz") || !strings.Contains(got, "keep=1") {
		t.Fatalf("URL: %s", got)
	}
}

func TestErrorsAndLogsAreRedacted(t *testing.T) {
	Reset()
	defer Reset()
	const secret = "super-secret-value-000111"
	Register(secret)
	base := errors.New("dial failed for token " + secret)
	wrapped := Error(fmt.Errorf("outer: %w", base))
	if strings.Contains(wrapped.Error(), secret) || !errors.Is(wrapped, base) {
		t.Fatalf("error: %v", wrapped)
	}
	if clean := errors.New("nothing to hide"); Error(clean) != clean || Error(nil) != nil {
		t.Fatal("clean errors pass through unchanged")
	}
	var buf bytes.Buffer
	log := slog.New(NewHandler(slog.NewTextHandler(&buf, nil))).With("ctx", "boot "+secret)
	log.Info("message "+secret, "attr", secret, "err", base, slog.Group("g", "inner", secret), "n", 42)
	if out := buf.String(); strings.Contains(out, secret) || !strings.Contains(out, "n=42") {
		t.Fatalf("log leaked a secret:\n%s", out)
	}
}
