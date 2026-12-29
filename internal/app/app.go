// Package app wires configuration, source clients, the orchestrator and metrics together. The CLI is a
// thin layer over it, so tests can drive the same code paths with mock services.
package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"ee-analytics/internal/ado"
	"ee-analytics/internal/auth"
	"ee-analytics/internal/collect"
	"ee-analytics/internal/config"
	"ee-analytics/internal/gitx"
	"ee-analytics/internal/graph"
	"ee-analytics/internal/httpx"
	"ee-analytics/internal/jira"
	"ee-analytics/internal/metrics"
	"ee-analytics/internal/orchestrator"
	"ee-analytics/internal/redact"
	"ee-analytics/internal/sonar"
	"ee-analytics/internal/storage"
)

// Exit codes of the CLI.
const (
	ExitOK        = 0
	ExitError     = 1
	ExitPartial   = 2 // run finished but some scopes failed or are incomplete
	ExitCancelled = 3 // interrupted; resumable
)

// NewLogger builds a redacting logger.
func NewLogger(w io.Writer, format string, level slog.Level) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler = slog.NewTextHandler(w, opts)
	if format == "json" {
		h = slog.NewJSONHandler(w, opts)
	}
	return slog.New(redact.NewHandler(h))
}

// Clients holds the HTTP clients for statistics.
type Clients struct {
	HTTP map[string]*httpx.Client
}

// Stats renders API latency/throughput/retry counters measured during a run.
func (c *Clients) Stats() []string {
	var out []string
	for _, name := range []string{"graph", "ado", "jira", "sonar"} {
		h := c.HTTP[name]
		if h == nil {
			continue
		}
		s := h.Stats()
		if s.Requests == 0 {
			continue
		}
		avg := time.Duration(0)
		if s.Requests > 0 {
			avg = s.TotalLatency / time.Duration(s.Requests)
		}
		out = append(out, fmt.Sprintf("%-6s requests=%d retries=%d throttled=%d failed=%d avg-latency=%s received=%.1f MiB",
			name, s.Requests, s.Retries, s.Throttled, s.Errors, avg.Round(time.Millisecond), float64(s.Bytes)/(1<<20)))
	}
	return out
}

func envSet(name string) bool {
	n := config.EnvName(name)
	return n != "" && strings.TrimSpace(os.Getenv(n)) != ""
}

type tokenAsUser struct{ env string }

func (t tokenAsUser) Apply(_ context.Context, r *http.Request) error {
	v, err := auth.EnvSecret(t.env)
	if err != nil {
		return err
	}
	r.SetBasicAuth(v, "")
	return nil
}

// Build constructs the source clients that are configured and have credentials. A source that cannot
// be built is recorded in Deps.Unavailable with the precise reason; nothing is contacted here.
func Build(cfg *config.Config, st *storage.Store, log *slog.Logger) (*collect.Deps, *Clients) {
	deps := &collect.Deps{Cfg: cfg, Store: st, Log: log, Unavailable: map[string]string{}}
	clients := &Clients{HTTP: map[string]*httpx.Client{}}

	// ---- Azure DevOps
	func() {
		orgURL, project := cfg.ADO.OrganisationURL, cfg.ADO.Project
		if config.IsPlaceholder(orgURL) && !config.IsPlaceholder(cfg.ADO.SeedRepositoryURL) {
			u, p, _, err := ado.ParseRepoURL(cfg.ADO.SeedRepositoryURL)
			if err != nil {
				deps.Unavailable[collect.SrcADO] = "ado.seed_repository_url: " + err.Error()
				return
			}
			orgURL = u
			if config.IsPlaceholder(project) {
				project = p
			}
		}
		switch {
		case config.IsPlaceholder(orgURL):
			deps.Unavailable[collect.SrcADO] = "ado.organisation_url is not configured (set it, or supply ado.seed_repository_url to infer it)"
			return
		case config.IsPlaceholder(project):
			deps.Unavailable[collect.SrcADO] = "ado.project is not configured"
			return
		case !envSet(cfg.ADO.TokenEnv):
			deps.Unavailable[collect.SrcADO] = fmt.Sprintf("environment variable %s (ado.token_env) is not set in this shell", cfg.ADO.TokenEnv)
			return
		}
		hosts, org, err := ado.AllowedHosts(orgURL)
		if err != nil {
			deps.Unavailable[collect.SrcADO] = err.Error()
			return
		}
		hc, err := httpx.New(httpx.Options{Name: "ado", AllowedHosts: hosts, Auth: auth.Basic("", cfg.ADO.TokenEnv),
			MaxConcurrent: cfg.ADO.MaxConcurrent, RatePerSecond: cfg.ADO.RatePerSecond, Logger: log, MaxResponseBytes: 96 << 20})
		if err != nil {
			deps.Unavailable[collect.SrcADO] = err.Error()
			return
		}
		client, err := ado.New(ado.Options{OrganisationURL: orgURL, Project: project, HTTP: hc})
		if err != nil {
			deps.Unavailable[collect.SrcADO] = err.Error()
			return
		}
		cfg.ADO.Project = project
		deps.ADO, deps.ADOOrg = client, org
		clients.HTTP["ado"] = hc

		if !cfg.Git.Enabled {
			return
		}
		apiHost := ""
		if u, err := url.Parse(orgURL); err == nil {
			apiHost = strings.ToLower(u.Host)
		}
		g, err := gitx.New(gitx.Options{DataDir: cfg.GitDataDir(), AllowedHosts: []string{apiHost},
			PartialCloneFilter: cfg.Git.PartialCloneFilter,
			Timeout:            time.Hour, // log, diff and other local commands
			FetchTimeout:       time.Duration(cfg.Git.FetchTimeoutMin) * time.Minute,
			FetchStallTimeout:  time.Duration(cfg.Git.FetchStallMin) * time.Minute,
			AuthHeader: func(context.Context) (string, error) {
				pat, err := auth.EnvSecret(cfg.ADO.TokenEnv)
				if err != nil {
					return "", err
				}
				return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(":"+pat)), nil
			}})
		if err != nil {
			deps.Unavailable["git"] = err.Error()
			return
		}
		deps.Git = g
	}()

	// ---- JIRA
	func() {
		switch {
		case config.IsPlaceholder(cfg.Jira.SiteURL):
			deps.Unavailable[collect.SrcJira] = "jira.site_url is not configured"
			return
		case config.IsPlaceholder(cfg.Jira.Email):
			deps.Unavailable[collect.SrcJira] = "jira.email is not configured"
			return
		case !envSet(cfg.Jira.TokenEnv):
			deps.Unavailable[collect.SrcJira] = fmt.Sprintf("environment variable %s (jira.token_env) is not set in this shell", cfg.Jira.TokenEnv)
			return
		}
		hosts, err := jira.AllowedHosts(cfg.Jira.SiteURL, cfg.Jira.AllowInsecure)
		if err != nil {
			deps.Unavailable[collect.SrcJira] = err.Error()
			return
		}
		hc, err := httpx.New(httpx.Options{Name: "jira", AllowedHosts: hosts, AllowInsecureLocal: cfg.Jira.AllowInsecure,
			ReadOnlyPOSTPaths: jira.ReadOnlyPOSTPaths(), Auth: auth.Basic(cfg.Jira.Email, cfg.Jira.TokenEnv),
			MaxConcurrent: cfg.Jira.MaxConcurrent, RatePerSecond: cfg.Jira.RatePerSecond, Logger: log})
		if err != nil {
			deps.Unavailable[collect.SrcJira] = err.Error()
			return
		}
		client, err := jira.New(jira.Options{SiteURL: cfg.Jira.SiteURL, HTTP: hc})
		if err != nil {
			deps.Unavailable[collect.SrcJira] = err.Error()
			return
		}
		deps.Jira = client
		clients.HTTP["jira"] = hc
	}()

	// ---- Microsoft Graph
	func() {
		if config.IsPlaceholder(cfg.Organisation.EVPEmailOrObjectID) {
			deps.Unavailable[collect.SrcGraph] = "organisation.evp_email_or_object_id is not configured (verified e-mail/UPN or Entra object id required)"
			return
		}
		src, method, err := auth.GraphTokenSource(auth.GraphConfig{
			TenantIDEnv: config.EnvName(cfg.Organisation.GraphTenantIDEnv), ClientIDEnv: config.EnvName(cfg.Organisation.GraphClientIDEnv),
			ClientSecretEnv: config.EnvName(cfg.Organisation.GraphClientSecretEnv), AccessTokenEnv: config.EnvName(cfg.Organisation.GraphAccessTokenEnv),
			UseAzCLI: cfg.Organisation.GraphUseAzCLI, AzTenantID: cfg.Organisation.GraphAzTenantID})
		if err != nil {
			deps.Unavailable[collect.SrcGraph] = err.Error()
			return
		}
		base := cfg.Organisation.GraphBaseURL
		hosts, err := graph.AllowedHosts(base)
		if err != nil {
			deps.Unavailable[collect.SrcGraph] = err.Error()
			return
		}
		hc, err := httpx.New(httpx.Options{Name: "graph", AllowedHosts: hosts, Auth: auth.Bearer(src), MaxConcurrent: 4, RatePerSecond: 8, Logger: log})
		if err != nil {
			deps.Unavailable[collect.SrcGraph] = err.Error()
			return
		}
		client, err := graph.New(graph.Options{HTTP: hc, BaseURL: base})
		if err != nil {
			deps.Unavailable[collect.SrcGraph] = err.Error()
			return
		}
		deps.Graph = client
		clients.HTTP["graph"] = hc
		log.Debug("graph authentication selected", "method", method)
	}()

	// ---- SonarQube
	func() {
		if !cfg.Sonar.Enabled {
			deps.Unavailable[collect.SrcSonar] = "sonar.enabled is false (no approved SonarQube connection details supplied)"
			return
		}
		if !envSet(cfg.Sonar.TokenEnv) {
			deps.Unavailable[collect.SrcSonar] = fmt.Sprintf("environment variable %s (sonar.token_env) is not set in this shell", cfg.Sonar.TokenEnv)
			return
		}
		hosts, err := sonar.AllowedHosts(cfg.Sonar.BaseURL)
		if err != nil {
			deps.Unavailable[collect.SrcSonar] = err.Error()
			return
		}
		hc, err := httpx.New(httpx.Options{Name: "sonar", AllowedHosts: hosts, AllowInsecureLocal: cfg.Sonar.AllowInsecure,
			Auth: tokenAsUser{cfg.Sonar.TokenEnv}, MaxConcurrent: 2, RatePerSecond: 4, Logger: log})
		if err != nil {
			deps.Unavailable[collect.SrcSonar] = err.Error()
			return
		}
		client, err := sonar.New(hc, cfg.Sonar.BaseURL)
		if err != nil {
			deps.Unavailable[collect.SrcSonar] = err.Error()
			return
		}
		deps.Sonar = client
		clients.HTTP["sonar"] = hc
	}()
	if len(cfg.Security.Feeds) == 0 {
		deps.Unavailable[collect.SrcSecurity] = "no approved security feed configured (security.feeds is empty)"
	}
	deps.Metrics = func(ctx context.Context, cutoff time.Time, trigger string) (int64, error) {
		return (&metrics.Recomputer{Store: st, Cfg: cfg, Log: log}).Recompute(ctx, cutoff, trigger)
	}
	return deps, clients
}

// RunOptions selects what a collection run does.
type RunOptions struct {
	Mode          string // orchestrator mode
	Sources       []string
	From, To      *time.Time // explicit window ⇒ repair semantics (checkpoints untouched)
	Reconcile     bool
	DeepReconcile bool
	Resume        bool
	Cutoff        time.Time // zero = now
	Out           io.Writer
	TTY           bool
	Quiet         bool
}

// ErrNothingToResume is returned by a resume without an unfinished run.
var ErrNothingToResume = errors.New("no unfinished run to resume")

// EngineSettings derives orchestrator settings from the configuration.
func EngineSettings(cfg *config.Config) orchestrator.Settings {
	return orchestrator.Settings{Workers: cfg.Collection.Workers, Lease: time.Duration(cfg.Collection.LeaseSeconds) * time.Second,
		MaxAttempts: cfg.Collection.MaxAttempts, IsPermanent: collect.IsPermanent}
}

// Run starts (or resumes) a collection run and executes it to the end, an interruption, or a failure.
func Run(ctx context.Context, cfg *config.Config, st *storage.Store, log *slog.Logger, deps *collect.Deps, opts RunOptions) (*orchestrator.Summary, error) {
	eng := orchestrator.New(st, log, EngineSettings(cfg))
	return RunWith(ctx, eng, cfg, deps, opts)
}

// RunWith is Run on a caller-supplied engine (tests tune leases and inject faults).
func RunWith(ctx context.Context, eng *orchestrator.Engine, cfg *config.Config, deps *collect.Deps, opts RunOptions) (*orchestrator.Summary, error) {
	deps.Register(eng)
	mode := opts.Mode
	if (opts.From != nil || opts.To != nil) && (mode == orchestrator.ModeBackfill || mode == orchestrator.ModeSync) {
		mode = orchestrator.ModeRepair
	}
	var run *orchestrator.Run
	var err error
	if opts.Resume {
		if run, err = eng.LatestUnfinished(ctx, mode); err != nil {
			return nil, err
		}
		if run == nil {
			return nil, fmt.Errorf("%w (mode %s)", ErrNothingToResume, mode)
		}
		// The ORIGINAL cutoff is reused; completed units are skipped, failed units get fresh attempts.
		if err = eng.Resume(ctx, run, collect.LockKeys(run.Sources), true); err != nil {
			return nil, err
		}
	} else {
		if mode == orchestrator.ModeBackfill {
			if prev, perr := eng.LatestUnfinished(ctx, mode); perr != nil {
				return nil, perr
			} else if prev != nil {
				return nil, fmt.Errorf("backfill run %d (cutoff %s) is unfinished: continue it with `scraper backfill --resume`, "+
					"or discard it with `scraper runs abandon %d` before starting a new one", prev.ID, prev.Cutoff.Format(time.RFC3339), prev.ID)
			}
		}
		cutoff := opts.Cutoff
		if cutoff.IsZero() {
			cutoff = time.Now()
		}
		cutoff = cutoff.UTC().Truncate(time.Second)
		params := map[string]any{}
		if opts.DeepReconcile {
			params["deep_reconcile"] = true
		}
		run, err = eng.StartRun(ctx, orchestrator.RunSpec{Mode: mode, Cutoff: cutoff, WindowFrom: opts.From, WindowTo: opts.To,
			Sources: opts.Sources, Reconcile: opts.Reconcile || opts.DeepReconcile, ConfigHash: cfg.Hash(), Params: params,
			LockKeys: collect.LockKeys(opts.Sources)})
		if err != nil {
			return nil, err
		}
		if err = deps.Plan(ctx, eng, run); err != nil {
			eng.Abort(ctx, run, err)
			return nil, fmt.Errorf("planning run %d: %w", run.ID, err)
		}
	}
	var done chan struct{}
	watchCtx, stopWatch := context.WithCancel(context.Background())
	if opts.Out != nil && !opts.Quiet {
		done = make(chan struct{})
		rep := orchestrator.NewReporter(opts.Out, opts.TTY, 0)
		go func() { rep.Watch(watchCtx, eng, run); close(done) }()
	}
	sum, err := eng.Execute(ctx, run)
	stopWatch()
	if done != nil {
		<-done
	}
	return sum, err
}

// ExitCode maps a run summary to the process exit status.
func ExitCode(sum *orchestrator.Summary, err error) int {
	switch {
	case err != nil || sum == nil:
		return ExitError
	case sum.Status == orchestrator.StatusCompleted:
		return ExitOK
	case sum.Status == orchestrator.StatusCancelled:
		return ExitCancelled
	case sum.Status == orchestrator.StatusPartial:
		return ExitPartial
	}
	return ExitError
}

// PrintDBStats writes the measured database timings of this process.
func PrintDBStats(w io.Writer, st *storage.Store) {
	if s := st.Stats(); s.Statements > 0 {
		fmt.Fprintf(w, "  db      statements=%d total=%s avg=%s\n", s.Statements, s.Total.Round(time.Millisecond),
			(s.Total / time.Duration(s.Statements)).Round(10*time.Microsecond))
	}
}

// PrintSummary writes the outcome of a run.
func PrintSummary(w io.Writer, sum *orchestrator.Summary, clients *Clients) {
	if sum == nil {
		return
	}
	fmt.Fprintf(w, "\nrun %d (%s) finished: %s — units completed %d, failed %d, not run %d\n", sum.Run.ID, sum.Run.Mode, sum.Status,
		sum.Completed, sum.Failed, sum.Pending+sum.Running)
	for _, f := range sum.Failures {
		fmt.Fprintf(w, "  failed  %s %s (attempts %d): %s\n", f.Kind, f.ScopeKey, f.Attempts, f.Error)
	}
	if sum.Status == orchestrator.StatusCancelled {
		switch sum.Run.Mode {
		case orchestrator.ModeBackfill, orchestrator.ModeSync:
			fmt.Fprintf(w, "  interrupted: continue with the same cutoff using `scraper %s --resume`\n", sum.Run.Mode)
		default:
			fmt.Fprintln(w, "  interrupted: run the same command again (explicit windows, discovery and probes are idempotent and are not resumed)")
		}
	}
	if clients != nil {
		for _, line := range clients.Stats() {
			fmt.Fprintln(w, "  api    ", line)
		}
	}
}
