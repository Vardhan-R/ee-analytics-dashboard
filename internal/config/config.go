// Package config loads and validates the operator configuration.
//
// Secrets never live in the file: the file names environment variables, and
// the values are read lazily by the auth package. A name that still contains
// angle brackets (e.g. "<GRAPH_TENANT_ID_ENV_NAME>") is treated as "not
// configured yet".
package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultDatabaseURL is the documented local default (loopback, local role, no password).
const DefaultDatabaseURL = "postgresql://127.0.0.1:5432/engineering_excellence"

// Config is the whole operator configuration.
type Config struct {
	Organisation Organisation `yaml:"organisation" json:"organisation"`
	ADO          ADO          `yaml:"ado" json:"ado"`
	Jira         Jira         `yaml:"jira" json:"jira"`
	QA           QA           `yaml:"qa" json:"qa"`
	Teams        []Team       `yaml:"teams" json:"teams"`
	Sonar        Sonar        `yaml:"sonar" json:"sonar"`
	Security     Security     `yaml:"security" json:"security"`
	Storage      Storage      `yaml:"storage" json:"storage"`
	Git          Git          `yaml:"git" json:"git"`
	Collection   Collection   `yaml:"collection" json:"collection"`
	Metrics      Metrics      `yaml:"metrics" json:"metrics"`
	Web          Web          `yaml:"web" json:"web"`

	path string
}

// Organisation holds the hierarchy root and Microsoft Graph authentication names.
type Organisation struct {
	EVPDisplayNameHint   string `yaml:"evp_display_name_hint" json:"evp_display_name_hint"`
	EVPEmailOrObjectID   string `yaml:"evp_email_or_object_id" json:"evp_email_or_object_id"`
	TenantID             string `yaml:"tenant_id" json:"tenant_id"`       // Entra tenant id (non-secret); labels person records
	IncludeRoot          bool   `yaml:"include_root" json:"include_root"` // root inclusion rule for totals (default false)
	GraphTenantIDEnv     string `yaml:"graph_tenant_id_env" json:"graph_tenant_id_env"`
	GraphClientIDEnv     string `yaml:"graph_client_id_env" json:"graph_client_id_env"`
	GraphClientSecretEnv string `yaml:"graph_client_secret_env" json:"graph_client_secret_env"`
	GraphAccessTokenEnv  string `yaml:"graph_access_token_env" json:"graph_access_token_env"`
	GraphUseAzCLI        bool   `yaml:"graph_use_az_cli" json:"graph_use_az_cli"`
	GraphAzTenantID      string `yaml:"graph_az_tenant_id" json:"graph_az_tenant_id"`
	GraphBaseURL         string `yaml:"graph_base_url" json:"graph_base_url"`
	MaxPeople            int    `yaml:"max_people" json:"max_people"`
	// ForcedMembers attaches people whom the directory places outside the root's reporting tree, together with their
	// own reports, under a chosen manager of the tree (operator decision). Someone already in the tree stays under their
	// real manager.
	ForcedMembers []ForcedMember `yaml:"forced_members" json:"forced_members"`
	// HiddenDisplayNames lists exact directory display names (service accounts and the like) that are left out of the
	// organisation tree and of the people metrics are attributed to.
	HiddenDisplayNames []string `yaml:"hidden_display_names" json:"hidden_display_names"`
}

// ForcedMember is one forced reporting line. Both are verified e-mail/UPN or Entra object ids. An empty Manager means
// the root; a Manager who is not in the tree at snapshot time also falls back to the root and is recorded as an anomaly.
type ForcedMember struct {
	Person  string `yaml:"person" json:"person"`
	Manager string `yaml:"manager" json:"manager"`
}

// ADO is the Azure DevOps scope.
type ADO struct {
	OrganisationURL   string   `yaml:"organisation_url" json:"organisation_url"`
	Project           string   `yaml:"project" json:"project"`
	SeedRepositoryURL string   `yaml:"seed_repository_url" json:"seed_repository_url"`
	TokenEnv          string   `yaml:"token_env" json:"token_env"`
	RepositoryInclude []string `yaml:"repository_include" json:"repository_include"` // optional exact names; empty = all in project
	RepositoryExclude []string `yaml:"repository_exclude" json:"repository_exclude"`
	MaxConcurrent     int      `yaml:"max_concurrent" json:"max_concurrent"`
	RatePerSecond     float64  `yaml:"rate_per_second" json:"rate_per_second"`
	AllowInsecure     bool     `yaml:"allow_insecure_local" json:"allow_insecure_local"` // local test services only
}

// JiraScope is one configured bug search.
type JiraScope struct {
	Name string `yaml:"name" json:"name"`
	JQL  string `yaml:"jql" json:"jql"`
	URL  string `yaml:"url" json:"url"` // trusted /issues?jql=… URL as an alternative to jql
}

// JiraStatusConfig is an explicit, operator-supplied classification for one project.
type JiraStatusConfig struct {
	ProjectKey            string   `yaml:"project_key" json:"project_key"`
	PausingStatusIDs      []string `yaml:"pausing_status_ids" json:"pausing_status_ids"`
	TerminalStatusIDs     []string `yaml:"terminal_status_ids" json:"terminal_status_ids"`
	ExcludedStatusIDs     []string `yaml:"excluded_status_ids" json:"excluded_status_ids"`
	ExcludedResolutionIDs []string `yaml:"excluded_resolution_ids" json:"excluded_resolution_ids"`
}

// Jira is the JIRA scope.
type Jira struct {
	SiteURL               string             `yaml:"site_url" json:"site_url"`
	Email                 string             `yaml:"email" json:"email"`
	TokenEnv              string             `yaml:"token_env" json:"token_env"`
	BugScopes             []JiraScope        `yaml:"bug_scopes" json:"bug_scopes"`
	SeedIssueURLs         []string           `yaml:"seed_issue_urls" json:"seed_issue_urls"`
	AdditionalProjectKeys []string           `yaml:"additional_project_keys" json:"additional_project_keys"`
	ModuleFieldIDs        []string           `yaml:"module_field_ids" json:"module_field_ids"`
	QADetectionLabels     []string           `yaml:"qa_detection_labels" json:"qa_detection_labels"`
	StatusConfig          []JiraStatusConfig `yaml:"status_config" json:"status_config"`
	MaxConcurrent         int                `yaml:"max_concurrent" json:"max_concurrent"`
	RatePerSecond         float64            `yaml:"rate_per_second" json:"rate_per_second"`
	AllowInsecure         bool               `yaml:"allow_insecure_local" json:"allow_insecure_local"`
}

// QA configures the test inventory, independent of site-wide bug intake.
type QA struct {
	Enabled           bool                `yaml:"enabled" json:"enabled"`
	ProjectKey        string              `yaml:"project_key" json:"project_key"`
	IssueTypes        []string            `yaml:"issue_types" json:"issue_types"`
	ModuleIDs         []string            `yaml:"module_ids" json:"module_ids"` // empty = every module
	InactiveStatusIDs []string            `yaml:"inactive_status_ids" json:"inactive_status_ids"`
	AutomationFieldID string              `yaml:"automation_field_id" json:"automation_field_id"`
	AutomationMap     map[string][]string `yaml:"automation_map" json:"automation_map"` // class (U/A/P/N) → option ids
}

// Team maps a named team to an organisation node and to stable JIRA scope identifiers.
type Team struct {
	Key           string   `yaml:"key" json:"key"`
	Name          string   `yaml:"name" json:"name"`
	Lead          string   `yaml:"lead" json:"lead"` // verified e-mail/UPN or Entra object id (never a display name)
	LeadHint      string   `yaml:"lead_hint" json:"lead_hint"`
	JiraModuleIDs []string `yaml:"jira_module_ids" json:"jira_module_ids"`
	QAModuleIDs   []string `yaml:"qa_module_ids" json:"qa_module_ids"`
	JiraProjects  []string `yaml:"jira_project_keys" json:"jira_project_keys"`
	EffectiveFrom string   `yaml:"effective_from" json:"effective_from"` // RFC3339 or YYYY-MM-DD, optional
}

// SonarProject maps a SonarQube project/branch to an ADO repository.
type SonarProject struct {
	ProjectKey string `yaml:"project_key" json:"project_key"`
	Branch     string `yaml:"branch" json:"branch"`
	Repository string `yaml:"repository" json:"repository"` // ADO repository id or exact name
}

// Sonar configures the SonarQube source.
type Sonar struct {
	Enabled       bool           `yaml:"enabled" json:"enabled"`
	BaseURL       string         `yaml:"base_url" json:"base_url"`
	TokenEnv      string         `yaml:"token_env" json:"token_env"`
	Projects      []SonarProject `yaml:"projects" json:"projects"`
	AllowInsecure bool           `yaml:"allow_insecure_local" json:"allow_insecure_local"`
}

// VeracodeCI configures discovery of Veracode Pipeline Scan evidence in Azure Pipelines.
type VeracodeCI struct {
	Enabled           bool   `yaml:"enabled" json:"enabled"`
	DefinitionPattern string `yaml:"definition_name_pattern" json:"definition_name_pattern"`
	ArtifactName      string `yaml:"artifact_name" json:"artifact_name"`
	ResultsFile       string `yaml:"results_file" json:"results_file"`
	FilteredFile      string `yaml:"filtered_results_file" json:"filtered_results_file"`
	BaselineFile      string `yaml:"baseline_file" json:"baseline_file"`
	LookbackDays      int    `yaml:"lookback_days" json:"lookback_days"`
	MaxArtifactBytes  int64  `yaml:"max_artifact_bytes" json:"max_artifact_bytes"`
}

// SecurityFeed declares an approved findings feed delivered as a JSON file (see docs/operations.md).
type SecurityFeed struct {
	Source     string   `yaml:"source" json:"source"`
	Path       string   `yaml:"path" json:"path"`
	Categories []string `yaml:"categories" json:"categories"`
}

// Security groups the security sources.
type Security struct {
	VeracodeCI VeracodeCI     `yaml:"veracode_ci" json:"veracode_ci"`
	Feeds      []SecurityFeed `yaml:"feeds" json:"feeds"`
}

// Storage is the PostgreSQL location.
type Storage struct {
	DatabaseURL    string `yaml:"database_url" json:"-"`
	DatabaseURLEnv string `yaml:"database_url_env" json:"database_url_env"`
}

// Git configures the native-Git LOC fallback.
type Git struct {
	Enabled            bool   `yaml:"enabled" json:"enabled"`
	DataDir            string `yaml:"data_dir" json:"data_dir"`
	PartialCloneFilter string `yaml:"partial_clone_filter" json:"partial_clone_filter"`
	MaxConcurrent      int    `yaml:"max_concurrent" json:"max_concurrent"`
	FetchTimeoutMin    int    `yaml:"fetch_timeout_minutes" json:"fetch_timeout_minutes"` // overall cap of one fetch
	FetchStallMin      int    `yaml:"fetch_stall_minutes" json:"fetch_stall_minutes"`     // stop a fetch without progress for this long
}

// Collection tunes orchestration.
type Collection struct {
	OverlapHours   int    `yaml:"overlap_hours" json:"overlap_hours"`
	Schedule       string `yaml:"schedule" json:"schedule"`
	Timezone       string `yaml:"timezone" json:"timezone"`
	PRRefetchDays  int    `yaml:"pr_refetch_days" json:"pr_refetch_days"`
	Workers        int    `yaml:"workers" json:"workers"`
	LeaseSeconds   int    `yaml:"lease_seconds" json:"lease_seconds"`
	MaxAttempts    int    `yaml:"max_attempts" json:"max_attempts"`
	JiraWindowDays int    `yaml:"jira_window_days" json:"jira_window_days"`
	ReconcileDays  int    `yaml:"reconcile_every_days" json:"reconcile_every_days"`
	// SignatureScope selects the PRs whose per-iteration content signatures are fetched (material-change
	// detection): "qualifying" (completed PRs into the contribution branch, default) or "all" (targeted enrichment).
	SignatureScope string `yaml:"signature_scope" json:"signature_scope"`
	DetailWorkers  int    `yaml:"detail_workers" json:"detail_workers"`
}

// CommitLOC is the filtered commit LOC policy (versioned).
type CommitLOC struct {
	Version           string   `yaml:"version" json:"version"`
	OversizeThreshold int64    `yaml:"oversize_threshold" json:"oversize_threshold"`
	LockfileNames     []string `yaml:"lockfile_names" json:"lockfile_names"`
	GeneratedPatterns []string `yaml:"generated_patterns" json:"generated_patterns"` // regular expressions on the path
	VendoredPatterns  []string `yaml:"vendored_patterns" json:"vendored_patterns"`
	MinifiedPatterns  []string `yaml:"minified_patterns" json:"minified_patterns"`
}

// Bots is the versioned bot/service-account rule set.
type Bots struct {
	Version         string   `yaml:"version" json:"version"`
	NamePatterns    []string `yaml:"name_patterns" json:"name_patterns"`
	EmailPatterns   []string `yaml:"email_patterns" json:"email_patterns"`
	ADOIdentityIDs  []string `yaml:"ado_identity_ids" json:"ado_identity_ids"`
	TreatGroupsAsNo bool     `yaml:"-" json:"-"`
}

// Metrics holds metric policies.
type Metrics struct {
	CommitLOC            CommitLOC `yaml:"commit_loc" json:"commit_loc"`
	Bots                 Bots      `yaml:"bots" json:"bots"`
	BranchSmallSample    int       `yaml:"branch_small_sample" json:"branch_small_sample"`
	ApprovalMinVote      int       `yaml:"approval_min_vote" json:"approval_min_vote"`
	KeepPublishedRuns    int       `yaml:"keep_published_runs" json:"keep_published_runs"`
	SignatureMaxFiles    int       `yaml:"signature_max_files" json:"signature_max_files"`
	QALabelCaseSensitive bool      `yaml:"qa_label_case_sensitive" json:"qa_label_case_sensitive"`
}

// WebToken binds a bearer token (named by environment variable) to a role.
type WebToken struct {
	Env  string `yaml:"env" json:"env"`
	Role string `yaml:"role" json:"role"` // admin | people | viewer
}

// Web configures the dashboard.
type Web struct {
	Listen    string     `yaml:"listen" json:"listen"`
	AuthMode  string     `yaml:"auth_mode" json:"auth_mode"` // none (loopback only) | token | open (no authentication, see below)
	Tokens    []WebToken `yaml:"tokens" json:"tokens"`
	LocalRole string     `yaml:"local_role" json:"local_role"` // role of unauthenticated requests when auth_mode is none or open
	// OpenAccessApproval records who approved serving the dashboard WITHOUT authentication to everyone who can reach it
	// (auth_mode: open), and when. Required for that mode; shown in the startup warning.
	OpenAccessApproval string `yaml:"open_access_approval" json:"open_access_approval"`
	// TLSCertFile and TLSKeyFile (PEM) make the dashboard serve HTTPS. Required for auth_mode open on a non-loopback address.
	TLSCertFile string `yaml:"tls_cert_file" json:"tls_cert_file"`
	TLSKeyFile  string `yaml:"tls_key_file" json:"tls_key_file"`
	// MinGroupSize is the smallest group whose aggregates the viewer role may see (default 5).
	MinGroupSize int `yaml:"min_group_size" json:"min_group_size"`
}

// Default returns the built-in defaults (also used for tests).
func Default() *Config {
	return &Config{
		Organisation: Organisation{GraphUseAzCLI: false, MaxPeople: 20000},
		ADO:          ADO{TokenEnv: "ADO_PAT", MaxConcurrent: 4, RatePerSecond: 6},
		Jira: Jira{
			TokenEnv: "JIRA_API_TOKEN", MaxConcurrent: 3, RatePerSecond: 4,
			BugScopes:         []JiraScope{{Name: "site-bugs", JQL: "issuetype = Bug"}},
			QADetectionLabels: []string{"FoundByAutomation"},
		},
		QA: QA{IssueTypes: []string{"Test"}},
		Security: Security{VeracodeCI: VeracodeCI{
			DefinitionPattern: `(?i)veracode`, ArtifactName: "veracode-sast-scan-results",
			ResultsFile: "results.json", FilteredFile: "filtered_results.json", BaselineFile: "baseline.json",
			LookbackDays: 35, MaxArtifactBytes: 32 << 20,
		}},
		Storage: Storage{DatabaseURL: DefaultDatabaseURL, DatabaseURLEnv: "ENGINEERING_EXCELLENCE_DATABASE_URL"},
		Git:     Git{DataDir: "var/git", MaxConcurrent: 2, FetchTimeoutMin: 360, FetchStallMin: 10},
		Collection: Collection{
			OverlapHours: 24, Schedule: "weekly", Timezone: "UTC", PRRefetchDays: 90, Workers: 4,
			LeaseSeconds: 300, MaxAttempts: 5, JiraWindowDays: 31, ReconcileDays: 28,
			SignatureScope: "qualifying", DetailWorkers: 4,
		},
		Metrics: Metrics{
			CommitLOC: CommitLOC{
				Version: "commit-loc-v1", OversizeThreshold: 50000,
				LockfileNames: []string{
					"package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "pnpm-lock.yaml", "bun.lockb", "bun.lock",
					"go.sum", "Cargo.lock", "Gemfile.lock", "composer.lock", "poetry.lock", "Pipfile.lock", "uv.lock",
					"packages.lock.json", "gradle.lockfile", "Podfile.lock", "pubspec.lock", "mix.lock", "flake.lock",
				},
				GeneratedPatterns: []string{
					`(^|/)(dist|build|out|target|bin|obj|coverage|\.next|\.nuxt|__generated__|generated|gen)/`,
					`\.(pb|pb\.gw)\.go$`, `_pb2(_grpc)?\.py$`, `\.g\.(cs|dart)$`, `\.designer\.cs$`, `\.generated\.[a-z]+$`,
					`(^|/)[^/]*\.snap$`, `\.(map)$`, `(^|/)swagger\.json$`, `(^|/)openapi\.(json|ya?ml)$`,
				},
				VendoredPatterns: []string{`(^|/)(vendor|node_modules|third_party|third-party|bower_components|Pods)/`},
				MinifiedPatterns: []string{`\.min\.(js|css)$`, `[-.]bundle\.js$`},
			},
			Bots: Bots{
				Version: "bots-v1",
				NamePatterns: []string{
					`(?i)\bbuild service\b`, `(?i)\bbot\b`, `(?i)\[bot\]`, `(?i)^azure pipelines`, `(?i)^project collection`,
					`(?i)\bservice account\b`, `(?i)^microsoft\.visualstudio\.services`, `(?i)dependabot`, `(?i)renovate`,
				},
				EmailPatterns: []string{`(?i)^noreply@`, `(?i)^no-reply@`, `(?i)\[bot\]@`, `(?i)@users\.noreply\.github\.com$`, `(?i)^build@`},
			},
			BranchSmallSample: 5, ApprovalMinVote: 5, KeepPublishedRuns: 5, SignatureMaxFiles: 5000,
		},
		Web: Web{Listen: "127.0.0.1:8787", AuthMode: "none", LocalRole: "admin", MinGroupSize: 5},
	}
}

// Load reads a YAML file over the defaults and validates it.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	cfg.path = path
	return cfg, nil
}

// Parse decodes YAML over the defaults and validates it. Unknown keys are errors so that typos surface.
func Parse(data []byte) (*Config, error) {
	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	cfg.normalise()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// normalise applies safe interpretations of operator input before validation.
func (c *Config) normalise() {
	// The operator brief shows graph_access_token_env as a `$(az account get-access-token …)` shell
	// substitution. That string is never executed; it is read as "use the Azure CLI", which runs a
	// fixed, argument-safe command instead.
	if v := c.Organisation.GraphAccessTokenEnv; strings.Contains(v, "az account get-access-token") {
		c.Organisation.GraphUseAzCLI = true
		c.Organisation.GraphAccessTokenEnv = ""
	}
	c.ADO.OrganisationURL = strings.TrimRight(strings.TrimSpace(c.ADO.OrganisationURL), "/")
	c.Jira.SiteURL = strings.TrimRight(strings.TrimSpace(c.Jira.SiteURL), "/")
	c.Sonar.BaseURL = strings.TrimRight(strings.TrimSpace(c.Sonar.BaseURL), "/")
}

// Path is the file the configuration was loaded from ("" for in-memory configs).
func (c *Config) Path() string { return c.path }

// BaseDir is the directory relative paths resolve against.
func (c *Config) BaseDir() string {
	if c.path == "" {
		return "."
	}
	return filepath.Dir(c.path)
}

// GitDataDir is the absolute directory for bare clones.
func (c *Config) GitDataDir() string {
	d := c.Git.DataDir
	if d == "" {
		d = "var/git"
	}
	if !filepath.IsAbs(d) {
		d = filepath.Join(c.BaseDir(), d)
	}
	abs, err := filepath.Abs(d)
	if err != nil {
		return d
	}
	return abs
}

// IsPlaceholder reports whether a setting is empty or still an "<…>" placeholder.
func IsPlaceholder(v string) bool {
	v = strings.TrimSpace(v)
	return v == "" || strings.ContainsAny(v, "<>")
}

var reEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// EnvName returns a usable environment variable name or "" when unset/placeholder.
// A value that is not a plain variable name (for example a shell command pasted into the
// setting) is rejected by Validate rather than silently executed.
func EnvName(v string) string {
	v = strings.TrimSpace(v)
	if IsPlaceholder(v) || !reEnvName.MatchString(v) {
		return ""
	}
	return v
}

// DatabaseURL resolves the connection string: explicit env override, else the configured/default URL.
// The second value names where it came from (for diagnostics; never the URL itself if it has a password).
func (c *Config) DatabaseURL() (dsn, origin string) {
	if name := EnvName(c.Storage.DatabaseURLEnv); name != "" {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v, "env:" + name
		}
	}
	if strings.TrimSpace(c.Storage.DatabaseURL) != "" {
		return c.Storage.DatabaseURL, "config"
	}
	return DefaultDatabaseURL, "default"
}

// Location returns the configured collection time zone (UTC by default).
func (c *Config) Location() *time.Location {
	if c.Collection.Timezone == "" || strings.EqualFold(c.Collection.Timezone, "UTC") {
		return time.UTC
	}
	loc, err := time.LoadLocation(c.Collection.Timezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

// Overlap is the incremental overlap window.
func (c *Config) Overlap() time.Duration {
	return time.Duration(c.Collection.OverlapHours) * time.Hour
}

func httpsOrLocal(raw string, allowLocal bool, what string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return fmt.Errorf("%s: %q is not a valid URL", what, raw)
	}
	if u.User != nil {
		return fmt.Errorf("%s: credentials must not be embedded in the URL", what)
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" && allowLocal {
		h := u.Hostname()
		if h == "localhost" || h == "127.0.0.1" || h == "::1" {
			return nil
		}
	}
	return fmt.Errorf("%s: %q must use https (plain http is accepted only for an explicitly allowed loopback test service)", what, raw)
}

// Validate checks structural rules that do not need network access.
func (c *Config) Validate() error {
	var errs []string
	add := func(format string, a ...any) { errs = append(errs, fmt.Sprintf(format, a...)) }

	for label, v := range map[string]string{
		"organisation.graph_tenant_id_env":     c.Organisation.GraphTenantIDEnv,
		"organisation.graph_client_id_env":     c.Organisation.GraphClientIDEnv,
		"organisation.graph_client_secret_env": c.Organisation.GraphClientSecretEnv,
		"organisation.graph_access_token_env":  c.Organisation.GraphAccessTokenEnv,
		"ado.token_env":                        c.ADO.TokenEnv,
		"jira.token_env":                       c.Jira.TokenEnv,
		"sonar.token_env":                      c.Sonar.TokenEnv,
		"storage.database_url_env":             c.Storage.DatabaseURLEnv,
	} {
		if !IsPlaceholder(v) && !reEnvName.MatchString(strings.TrimSpace(v)) {
			add("%s must be the NAME of an environment variable (letters, digits, underscore), not a value or a command; "+
				"to use the Azure CLI set organisation.graph_use_az_cli: true", label)
		}
	}
	if !IsPlaceholder(c.ADO.OrganisationURL) {
		if err := httpsOrLocal(c.ADO.OrganisationURL, c.ADO.AllowInsecure, "ado.organisation_url"); err != nil {
			add("%v", err)
		}
	}
	if !IsPlaceholder(c.ADO.SeedRepositoryURL) {
		if err := httpsOrLocal(c.ADO.SeedRepositoryURL, c.ADO.AllowInsecure, "ado.seed_repository_url"); err != nil {
			add("%v", err)
		}
	}
	if !IsPlaceholder(c.Jira.SiteURL) {
		if err := httpsOrLocal(c.Jira.SiteURL, c.Jira.AllowInsecure, "jira.site_url"); err != nil {
			add("%v", err)
		}
	}
	if c.Sonar.Enabled {
		if IsPlaceholder(c.Sonar.BaseURL) {
			add("sonar.enabled is true but sonar.base_url is not set")
		} else if err := httpsOrLocal(c.Sonar.BaseURL, c.Sonar.AllowInsecure, "sonar.base_url"); err != nil {
			add("%v", err)
		}
	}
	for i, s := range c.Jira.BugScopes {
		if (strings.TrimSpace(s.JQL) == "") == (strings.TrimSpace(s.URL) == "") {
			add("jira.bug_scopes[%d]: set exactly one of jql or url", i)
		}
	}
	seen := map[string]bool{}
	for i := range c.Jira.BugScopes {
		name := c.Jira.BugScopes[i].Name
		if name == "" {
			name = fmt.Sprintf("scope-%d", i+1)
			c.Jira.BugScopes[i].Name = name
		}
		if !regexp.MustCompile(`^[A-Za-z0-9._-]{1,60}$`).MatchString(name) {
			add("jira.bug_scopes[%d].name %q: use letters, digits, dot, underscore or dash", i, name)
		}
		if seen[name] {
			add("jira.bug_scopes: duplicate name %q", name)
		}
		seen[name] = true
	}
	if c.Collection.OverlapHours < 0 || c.Collection.OverlapHours > 24*30 {
		add("collection.overlap_hours must be between 0 and 720")
	}
	if c.Collection.Workers < 1 || c.Collection.Workers > 64 {
		add("collection.workers must be between 1 and 64")
	}
	if c.Collection.LeaseSeconds < 10 {
		add("collection.lease_seconds must be at least 10")
	}
	if c.Collection.SignatureScope != "qualifying" && c.Collection.SignatureScope != "all" {
		add("collection.signature_scope must be \"qualifying\" or \"all\"")
	}
	if c.Collection.MaxAttempts < 1 {
		add("collection.max_attempts must be at least 1")
	}
	if c.Collection.Timezone != "" && !strings.EqualFold(c.Collection.Timezone, "UTC") {
		if _, err := time.LoadLocation(c.Collection.Timezone); err != nil {
			add("collection.timezone %q is not a known time zone", c.Collection.Timezone)
		}
	}
	if c.Metrics.CommitLOC.OversizeThreshold <= 0 {
		add("metrics.commit_loc.oversize_threshold must be positive")
	}
	for label, pats := range map[string][]string{
		"metrics.commit_loc.generated_patterns":        c.Metrics.CommitLOC.GeneratedPatterns,
		"metrics.commit_loc.vendored_patterns":         c.Metrics.CommitLOC.VendoredPatterns,
		"metrics.commit_loc.minified_patterns":         c.Metrics.CommitLOC.MinifiedPatterns,
		"metrics.bots.name_patterns":                   c.Metrics.Bots.NamePatterns,
		"metrics.bots.email_patterns":                  c.Metrics.Bots.EmailPatterns,
		"security.veracode_ci.definition_name_pattern": {c.Security.VeracodeCI.DefinitionPattern},
	} {
		for _, p := range pats {
			if _, err := regexp.Compile(p); err != nil {
				add("%s: invalid regular expression %q: %v", label, p, err)
			}
		}
	}
	switch c.Web.AuthMode {
	case "none":
		if !isLoopbackListen(c.Web.Listen) {
			add("web.auth_mode \"none\" is only permitted when web.listen binds a loopback address (got %q); "+
				"configure web.auth_mode: token for any shared deployment", c.Web.Listen)
		}
	case "token":
		if len(c.Web.Tokens) == 0 {
			add("web.auth_mode \"token\" needs at least one entry in web.tokens")
		}
	case "open":
		// Everyone who can reach the listener sees everything with web.local_role: a deliberate, recorded decision only.
		if strings.TrimSpace(c.Web.OpenAccessApproval) == "" {
			add("web.auth_mode \"open\" serves the dashboard without authentication; set web.open_access_approval to who approved it and when")
		}
		if !isLoopbackListen(c.Web.Listen) && (c.Web.TLSCertFile == "" || c.Web.TLSKeyFile == "") {
			add("web.auth_mode \"open\" on a non-loopback address (%q) requires HTTPS: set web.tls_cert_file and web.tls_key_file", c.Web.Listen)
		}
	default:
		add("web.auth_mode must be \"none\", \"token\" or \"open\"")
	}
	if (c.Web.TLSCertFile == "") != (c.Web.TLSKeyFile == "") {
		add("web.tls_cert_file and web.tls_key_file must be set together")
	}
	for i, t := range c.Web.Tokens {
		if EnvName(t.Env) == "" {
			add("web.tokens[%d].env must name an environment variable", i)
		}
		if !ValidRole(t.Role) {
			add("web.tokens[%d].role must be admin, people or viewer", i)
		}
	}
	if !ValidRole(c.Web.LocalRole) {
		add("web.local_role must be admin, people or viewer")
	}
	keys := map[string]bool{}
	for i, t := range c.Teams {
		if !regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`).MatchString(t.Key) {
			add("teams[%d].key %q: use letters, digits, underscore or dash", i, t.Key)
		}
		if keys[t.Key] {
			add("teams: duplicate key %q", t.Key)
		}
		keys[t.Key] = true
		if t.EffectiveFrom != "" {
			if _, err := ParseTime(t.EffectiveFrom); err != nil {
				add("teams[%d].effective_from: %v", i, err)
			}
		}
	}
	for class := range c.QA.AutomationMap {
		switch class {
		case "U", "A", "P", "N":
		default:
			add("qa.automation_map: unknown class %q (use U, A, P, N)", class)
		}
	}
	if len(errs) > 0 {
		return errors.New("invalid configuration:\n  - " + strings.Join(errs, "\n  - "))
	}
	return nil
}

// ValidRole reports whether a dashboard role name is known.
func ValidRole(r string) bool { return r == "admin" || r == "people" || r == "viewer" }

func isLoopbackListen(addr string) bool {
	host := addr
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		host = addr[:i]
	}
	host = strings.Trim(host, "[]")
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// ParseTime accepts RFC3339 or a plain date (interpreted as 00:00 UTC).
func ParseTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("%q is neither RFC3339 nor YYYY-MM-DD", s)
}

// Hash is a stable digest of the non-secret configuration (provenance for runs).
func (c *Config) Hash() string {
	b, _ := json.Marshal(c)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// MetricsHash is a stable digest of only the settings that change metric results.
func (c *Config) MetricsHash() string {
	b, _ := json.Marshal(struct {
		M     Metrics
		Root  bool
		Teams []Team
		QA    QA
		Mod   []string
		Lab   []string
		Hide  []string
	}{c.Metrics, c.Organisation.IncludeRoot, c.Teams, c.QA, c.Jira.ModuleFieldIDs, c.Jira.QADetectionLabels, c.Organisation.HiddenDisplayNames})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}
