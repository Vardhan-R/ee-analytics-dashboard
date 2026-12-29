package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSampleConfigIsValidAndCarriesOperatorSettings(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("config.example.yaml must load: %v", err)
	}
	if cfg.ADO.Project != "Zodiac" || cfg.ADO.TokenEnv != "ADO_PAT" || cfg.Jira.TokenEnv != "JIRA_API_TOKEN" ||
		cfg.Jira.BugScopes[0].JQL != "issuetype = Bug" || cfg.Collection.OverlapHours != 24 || cfg.Collection.Schedule != "weekly" ||
		cfg.Collection.Timezone != "UTC" || cfg.Storage.DatabaseURLEnv != "ENGINEERING_EXCELLENCE_DATABASE_URL" {
		t.Fatalf("operator settings missing from the sample: %+v", cfg.ADO)
	}
	if !IsPlaceholder(cfg.Organisation.GraphTenantIDEnv) || EnvName(cfg.Organisation.GraphClientSecretEnv) != "" {
		t.Fatal("unfilled placeholders must be treated as not configured")
	}
	// The sample must resolve to the default database; an operator's environment override must not leak in here.
	t.Setenv("ENGINEERING_EXCELLENCE_DATABASE_URL", "")
	if dsn, origin := cfg.DatabaseURL(); dsn != DefaultDatabaseURL || origin != "config" {
		t.Fatalf("default database not used (resolved from %s)", origin) // never print the URL: it may carry a password
	}
	if cfg.Web.Listen != "127.0.0.1:8787" || cfg.Web.AuthMode != "none" {
		t.Fatal("dashboard must default to loopback")
	}
	if cfg.Organisation.IncludeRoot {
		t.Fatal("the root is excluded by default")
	}
}

func TestSecretsAreNamesNeverValuesOrCommands(t *testing.T) {
	// The operator brief shows a shell substitution for the Graph token. It is interpreted as "use the Azure CLI"
	// and never executed or stored as a variable name.
	cfg, err := Parse([]byte("organisation:\n  graph_access_token_env: \"$(az account get-access-token --resource-type ms-graph --query accessToken -o tsv)\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Organisation.GraphUseAzCLI || cfg.Organisation.GraphAccessTokenEnv != "" {
		t.Fatalf("az substitution: %+v", cfg.Organisation)
	}
	for _, bad := range []string{"ado:\n  token_env: \"$(cat ~/.zshrc)\"\n", "jira:\n  token_env: \"ATATT3xFfGF0-looks-like-a-token\"\n",
		"ado:\n  token_env: \"ADO PAT\"\n"} {
		if _, err := Parse([]byte(bad)); err == nil || !strings.Contains(err.Error(), "NAME of an environment variable") {
			t.Fatalf("%q must be rejected as not being a variable name, got %v", bad, err)
		}
	}
	// The error never echoes the offending value (it might be a pasted secret).
	_, err = Parse([]byte("jira:\n  token_env: \"ATATT3xFfGF0-looks-like-a-token\"\n"))
	if strings.Contains(err.Error(), "ATATT3x") {
		t.Fatalf("validation error echoes the value: %v", err)
	}
}

func TestValidationRules(t *testing.T) {
	cases := map[string]string{
		"unknown key":             "collection:\n  overlap_hourz: 3\n",
		"plain http site":         "jira:\n  site_url: http://jira.example.test\n",
		"credentials in URL":      "ado:\n  organisation_url: https://user:pw@dev.azure.com/x\n",
		"scope with jql and url":  "jira:\n  bug_scopes:\n    - {name: a, jql: 'x', url: 'https://h/issues/?jql=x'}\n",
		"duplicate scope":         "jira:\n  bug_scopes:\n    - {name: a, jql: 'x'}\n    - {name: a, jql: 'y'}\n",
		"public bind, no auth":    "web:\n  listen: 0.0.0.0:8787\n",
		"token mode, no tokens":   "web:\n  auth_mode: token\n",
		"bad role":                "web:\n  auth_mode: token\n  tokens:\n    - {env: T, role: root}\n",
		"bad regexp":              "metrics:\n  bots:\n    name_patterns: ['(']\n",
		"bad time zone":           "collection:\n  timezone: Mars/Olympus\n",
		"sonar without url":       "sonar:\n  enabled: true\n",
		"bad automation class":    "qa:\n  automation_map:\n    Z: ['1']\n",
		"bad signature scope":     "collection:\n  signature_scope: some\n",
		"zero oversize threshold": "metrics:\n  commit_loc:\n    oversize_threshold: 0\n",
		"open without approval":   "web:\n  auth_mode: open\n",
		"open public, no TLS":     "web:\n  auth_mode: open\n  listen: 0.0.0.0:8787\n  open_access_approval: x\n",
		"TLS cert without key":    "web:\n  tls_cert_file: /c.pem\n",
	}
	for name, y := range cases {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: expected a validation error", name)
		}
	}
	ok := "jira:\n  site_url: http://127.0.0.1:8080\n  allow_insecure_local: true\nweb:\n  listen: '[::1]:9000'\n"
	if _, err := Parse([]byte(ok)); err != nil {
		t.Fatalf("explicitly allowed loopback test service must be accepted: %v", err)
	}
	if _, err := Parse(nil); err != nil {
		t.Fatalf("empty configuration = defaults: %v", err)
	}
}

func TestDatabaseOverrideAndHashes(t *testing.T) {
	cfg := Default()
	t.Setenv("ENGINEERING_EXCELLENCE_DATABASE_URL", "postgresql://db.internal:5432/other?password=hunter2")
	dsn, origin := cfg.DatabaseURL()
	if !strings.Contains(dsn, "db.internal") || origin != "env:ENGINEERING_EXCELLENCE_DATABASE_URL" {
		t.Fatalf("override: %s %s", dsn, origin)
	}
	os.Unsetenv("ENGINEERING_EXCELLENCE_DATABASE_URL")
	h1, m1 := cfg.Hash(), cfg.MetricsHash()
	if strings.Contains(h1, "hunter2") || len(h1) != 16 {
		t.Fatalf("hash: %s", h1)
	}
	cfg.Collection.Workers = 9
	if cfg.Hash() == h1 || cfg.MetricsHash() != m1 {
		t.Fatal("collection settings change the run hash but not the metric hash")
	}
	cfg.Metrics.CommitLOC.OversizeThreshold = 10
	if cfg.MetricsHash() == m1 {
		t.Fatal("metric policy changes must change the metric hash (provenance)")
	}
}

// Open access is accepted only as a recorded decision, and only over HTTPS beyond loopback.
func TestOpenDashboardNeedsApprovalAndTLS(t *testing.T) {
	cfg, err := Parse([]byte("web:\n  auth_mode: open\n  listen: 0.0.0.0:8787\n  open_access_approval: \"operator, 2026-12-08\"\n" +
		"  tls_cert_file: /opt/x/cert.pem\n  tls_key_file: /opt/x/key.pem\n"))
	if err != nil {
		t.Fatalf("approved open mode over HTTPS must be accepted: %v", err)
	}
	if cfg.Web.AuthMode != "open" || cfg.Web.LocalRole != "admin" {
		t.Fatalf("web: %+v", cfg.Web)
	}
	if _, err := Parse([]byte("web:\n  auth_mode: open\n  open_access_approval: local test\n")); err != nil {
		t.Fatalf("open mode on loopback without TLS: %v", err)
	}
}
