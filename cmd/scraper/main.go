// Command scraper collects engineering activity from Microsoft Graph, Azure DevOps and JIRA into
// PostgreSQL, derives metrics offline and serves the dashboard. Every source operation is read-only.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"ee-analytics/internal/app"
	"ee-analytics/internal/collect"
	"ee-analytics/internal/config"
	"ee-analytics/internal/metrics"
	"ee-analytics/internal/orchestrator"
	"ee-analytics/internal/storage"
	"ee-analytics/internal/web"
)

// version is set at build time (-ldflags "-X main.version=…").
var version = "dev"

const usage = `scraper — engineering activity analytics (read-only collection, offline metrics, local dashboard)

Usage: scraper [global flags] <command> [flags]

Setup and diagnostics
  doctor [--offline]            check tools, configuration, credentials (presence only), database and source access
  bootstrap                     create the database if absent and apply pending migrations (never destructive)
  status                        runs, progress, checkpoints, published metrics and coverage
  demo                          write SYNTHETIC data to a separate "<db>_demo" database to preview the dashboard
  version | help

Collection (all remote operations are read-only)
  discover [--source S]         snapshot hierarchy, repositories and JIRA scope; no history is fetched
  probe [--days N] [--max-people N] [--scan-days N]
                                bounded live end-to-end check on the seed repository into a separate "<db>_probe" database
  backfill --plan               dry run: scope and cost, nothing written
  backfill                      inception backfill up to a fixed cutoff (now); needs explicit operator start
  backfill --resume             continue the unfinished backfill with its ORIGINAL cutoff
  backfill --from D --to D [--source S]   repair an explicit window (never moves incremental checkpoints)
  sync --plan                   dry run of the weekly incremental sync
  sync [--source S] [--reconcile|--reconcile-deep]   incremental sync from each scope's last successful cutoff minus overlap
  sync --resume                 continue the unfinished sync with its original cutoff
                                (backfill and sync also accept --quiet: no progress display)
  recompute [--cutoff T]        derive and publish metrics offline from stored data

Dashboard
  serve                         serve the dashboard (loopback by default)

Interpretation (audited)
  branch list | branch set --repo NAME --ref refs/heads/X [--from DATE] --reason TEXT
  jira statuses [--project KEY] | jira approve --project KEY [--pausing IDS --terminal IDS --excluded-status IDS --excluded-resolution IDS]
                                (approve: a list that is not given keeps its current value; unchanged values re-approve)
  identity list [--class UNMATCHED|AMBIGUOUS|OUTSIDE] | identity map --id N --person EMAIL_OR_OBJECT_ID | identity bot --id N | identity external --id N

Recovery
  runs abandon ID               give up an unfinished run so a new one can start
  unlock [--force]              release expired run locks (--force: all locks, only when no scraper process is running)

Global flags
  --config FILE                 configuration file (default $EE_CONFIG or ./config.yaml)
  --log-format text|json        log format on stderr (default text)
  --verbose                     debug logging

Sources for --source: graph, ado, jira, sonar, security. Dates: YYYY-MM-DD or RFC3339 (UTC).
Exit status: 0 success, 1 error, 2 partial (some scopes failed, or a configured source was skipped), 3 interrupted (resumable).
`

type env struct {
	cfg *config.Config
	log *slog.Logger
	out io.Writer
	tty bool
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func isTTY(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func run(args []string, stdout, stderr *os.File) int {
	global := flag.NewFlagSet("scraper", flag.ContinueOnError)
	global.SetOutput(stderr)
	global.Usage = func() { fmt.Fprint(stderr, usage) }
	cfgPath := global.String("config", "", "configuration file")
	logFormat := global.String("log-format", "text", "text or json")
	verbose := global.Bool("verbose", false, "debug logging")
	if err := global.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return app.ExitOK
		}
		return app.ExitError
	}
	rest := global.Args()
	if len(rest) == 0 {
		fmt.Fprint(stderr, usage)
		return app.ExitError
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := app.NewLogger(stderr, *logFormat, level)
	cmd, cmdArgs := rest[0], rest[1:]
	if cmd == "version" {
		fmt.Fprintf(stdout, "scraper %s (metrics %s)\n", version, metrics.Version)
		return app.ExitOK
	}
	if cmd == "help" {
		fmt.Fprint(stdout, usage)
		return app.ExitOK
	}
	path := *cfgPath
	if path == "" {
		path = os.Getenv("EE_CONFIG")
	}
	if path == "" {
		path = "config.yaml"
	}
	cfg, err := config.Load(path)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(stderr, "hint: copy config.example.yaml to config.yaml (or pass --config / set EE_CONFIG)")
		}
		return app.ExitError
	}
	metrics.SetHiddenDisplayNames(cfg.Organisation.HiddenDisplayNames) // organisation tree of every loaded run
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	e := &env{cfg: cfg, log: log, out: stdout, tty: isTTY(stdout)}

	var code int
	switch cmd {
	case "doctor":
		code = e.doctor(ctx, cmdArgs)
	case "bootstrap":
		code = e.bootstrap(ctx)
	case "discover":
		code = e.collect(ctx, cmdArgs, orchestrator.ModeDiscover)
	case "backfill":
		code = e.collect(ctx, cmdArgs, orchestrator.ModeBackfill)
	case "sync":
		code = e.collect(ctx, cmdArgs, orchestrator.ModeSync)
	case "probe":
		code = e.probe(ctx, cmdArgs)
	case "recompute":
		code = e.recompute(ctx, cmdArgs)
	case "serve":
		code = e.serve(ctx)
	case "status":
		code = e.status(ctx)
	case "branch":
		code = e.branch(ctx, cmdArgs)
	case "jira":
		code = e.jira(ctx, cmdArgs)
	case "identity":
		code = e.identity(ctx, cmdArgs)
	case "runs":
		code = e.runs(ctx, cmdArgs)
	case "unlock":
		code = e.unlock(ctx, cmdArgs)
	case "demo":
		code = e.demo(ctx, cmdArgs)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", cmd, usage)
		code = app.ExitError
	}
	return code
}

func (e *env) fail(err error) int {
	e.log.Error(err.Error())
	return app.ExitError
}

// open connects to the configured database, with a clear hint when it has not been bootstrapped.
func (e *env) open(ctx context.Context) (*storage.Store, error) {
	dsn, origin := e.cfg.DatabaseURL()
	st, err := storage.Open(ctx, dsn)
	if err != nil {
		if storage.IsMissingDatabase(err) {
			return nil, fmt.Errorf("the database does not exist yet (URL from %s): run `scraper bootstrap` first", origin)
		}
		return nil, fmt.Errorf("database (URL from %s): %w", origin, err)
	}
	pending, err := st.PendingMigrations(ctx)
	if err != nil {
		st.Close()
		return nil, err
	}
	if len(pending) > 0 {
		st.Close()
		return nil, fmt.Errorf("%d schema migrations are pending (%s): run `scraper bootstrap`", len(pending), strings.Join(pending, ", "))
	}
	return st, nil
}

func (e *env) bootstrap(ctx context.Context) int {
	dsn, origin := e.cfg.DatabaseURL()
	st, res, err := storage.Bootstrap(ctx, dsn)
	if err != nil {
		return e.fail(err)
	}
	defer st.Close()
	verb := "reused existing"
	if res.CreatedDatabase {
		verb = "created"
	}
	fmt.Fprintf(e.out, "database %q: %s (connection from %s)\n", res.Database, verb, origin)
	fmt.Fprintf(e.out, "migrations: %d applied now, %d already present\n", len(res.Applied), res.Existing)
	for _, m := range res.Applied {
		fmt.Fprintln(e.out, "  applied", m)
	}
	return app.ExitOK
}

func parseSources(s string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.ToLower(strings.TrimSpace(p))
		ok := false
		for _, known := range collect.AllSources {
			ok = ok || known == p
		}
		if !ok {
			return nil, fmt.Errorf("unknown source %q (use %s)", p, strings.Join(collect.AllSources, ", "))
		}
		out = append(out, p)
	}
	return out, nil
}

func optDate(s string) (*time.Time, error) {
	if s == "" {
		return nil, nil
	}
	t, err := config.ParseTime(s)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// collect runs discover, backfill and sync through the same implementation.
func (e *env) collect(ctx context.Context, args []string, mode string) int {
	fs := flag.NewFlagSet(mode, flag.ContinueOnError)
	plan := fs.Bool("plan", false, "dry run: show scope and cost without writing")
	resume := fs.Bool("resume", false, "continue the unfinished run with its original cutoff")
	from := fs.String("from", "", "repair window start (UTC)")
	to := fs.String("to", "", "repair window end (UTC)")
	source := fs.String("source", "", "comma-separated sources (default all)")
	reconcile := fs.Bool("reconcile", false, "re-list complete inventories and re-fetch what changed")
	deep := fs.Bool("reconcile-deep", false, "reconcile and re-fetch the review history of every pull request")
	quiet := fs.Bool("quiet", false, "no progress display")
	if err := fs.Parse(args); err != nil {
		return app.ExitError
	}
	sources, err := parseSources(*source)
	if err != nil {
		return e.fail(err)
	}
	f, err := optDate(*from)
	if err != nil {
		return e.fail(fmt.Errorf("--from: %w", err))
	}
	t, err := optDate(*to)
	if err != nil {
		return e.fail(fmt.Errorf("--to: %w", err))
	}
	if (f != nil || t != nil) && *resume {
		return e.fail(errors.New("--resume cannot be combined with an explicit window"))
	}
	if f != nil && t != nil && !f.Before(*t) {
		return e.fail(errors.New("--from must be before --to"))
	}
	if mode == orchestrator.ModeDiscover && (*resume || f != nil || t != nil || *reconcile || *deep) {
		// Accepting a flag that does nothing would let an operator believe it did something.
		return e.fail(errors.New("discover lists the scopes as they are now: --resume, --from, --to and --reconcile do not apply (only --source and --quiet do)"))
	}
	if mode == orchestrator.ModeSync && (f != nil || t != nil) {
		return e.fail(errors.New("sync has no window: repair an explicit window with `backfill --from D --to D`"))
	}
	st, err := e.open(ctx)
	if err != nil {
		return e.fail(err)
	}
	defer st.Close()
	deps, clients := app.Build(e.cfg, st, e.log)
	if *plan {
		rep, err := deps.DryRun(ctx, mode, sources, time.Now().UTC().Truncate(time.Second))
		if err != nil {
			return e.fail(err)
		}
		rep.Print(e.out)
		return app.ExitOK
	}
	for src, reason := range deps.Unavailable {
		wanted := len(sources) == 0
		for _, s := range sources {
			wanted = wanted || s == src
		}
		if wanted {
			e.log.Warn("source will be skipped", "source", src, "reason", reason)
		}
	}
	for _, s := range sources { // an explicitly requested source must be usable
		if !deps.Available(s) {
			return e.fail(fmt.Errorf("source %s is not available: %s", s, deps.Unavailable[s]))
		}
	}
	sum, err := app.Run(ctx, e.cfg, st, e.log, deps, app.RunOptions{Mode: mode, Sources: sources, From: f, To: t, Reconcile: *reconcile,
		DeepReconcile: *deep, Resume: *resume, Out: e.out, TTY: e.tty, Quiet: *quiet})
	if err != nil {
		if errors.Is(err, orchestrator.ErrLocked) || errors.Is(err, app.ErrNothingToResume) {
			return e.fail(err)
		}
		app.PrintSummary(e.out, sum, clients)
		return e.fail(err)
	}
	app.PrintSummary(e.out, sum, clients)
	app.PrintDBStats(e.out, st)
	code := app.ExitCode(sum, nil)
	// A configured source that could not be collected (for example a missing credential in a scheduled job) makes
	// the run partial even though every planned unit succeeded.
	if skipped := deps.ConfiguredButUnavailable(sources); len(skipped) > 0 && mode != orchestrator.ModeDiscover {
		for src, reason := range skipped {
			fmt.Fprintf(e.out, "  skipped %s: %s\n", src, reason)
		}
		if code == app.ExitOK {
			code = app.ExitPartial
		}
	}
	return code
}

func (e *env) recompute(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("recompute", flag.ContinueOnError)
	cutoffFlag := fs.String("cutoff", "", "reporting cutoff (RFC3339 or YYYY-MM-DD, UTC); default now")
	if err := fs.Parse(args); err != nil {
		return app.ExitError
	}
	cutoff := time.Now().UTC().Truncate(time.Second)
	if *cutoffFlag != "" {
		t, err := config.ParseTime(*cutoffFlag)
		if err != nil {
			return e.fail(fmt.Errorf("--cutoff: %w", err))
		}
		cutoff = t
	}
	st, err := e.open(ctx)
	if err != nil {
		return e.fail(err)
	}
	defer st.Close()
	deps, _ := app.Build(e.cfg, st, e.log)
	if err := deps.ApplyTeams(ctx); err != nil {
		return e.fail(err)
	}
	id, err := (&metrics.Recomputer{Store: st, Cfg: e.cfg, Log: e.log}).Recompute(ctx, cutoff, "recompute")
	if err != nil {
		return e.fail(err)
	}
	ds, err := metrics.LoadRun(ctx, st, id)
	if err != nil {
		return e.fail(err)
	}
	fmt.Fprintf(e.out, "metric run %d published: version %s, config %s, cutoff %s\n", id, ds.Version, ds.ConfigHash, ds.Cutoff.Format(time.RFC3339))
	fmt.Fprintf(e.out, "  people in snapshot %d, months %d, pull requests %d, bugs %d, test cases %d\n",
		len(ds.People), len(ds.Months), len(ds.PRs), len(ds.Bugs), len(ds.Tests))
	for _, n := range ds.Context.Notes {
		fmt.Fprintln(e.out, "  note:", n)
	}
	return app.ExitOK
}

func (e *env) serve(ctx context.Context) int {
	st, err := e.open(ctx)
	if err != nil {
		return e.fail(err)
	}
	defer st.Close()
	srv, err := web.New(st, e.cfg, e.log)
	if err != nil {
		return e.fail(err)
	}
	if id, _ := metrics.PublishedRunID(ctx, st); id == 0 {
		e.log.Warn("no published metric run yet: the dashboard will report that until `scraper recompute` (or a run) publishes one")
	}
	if err := srv.Serve(ctx); err != nil {
		return e.fail(err)
	}
	return app.ExitOK
}
