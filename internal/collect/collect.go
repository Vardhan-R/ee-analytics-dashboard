// Package collect contains the work-unit handlers: one shared implementation used by backfill, sync,
// repair and discovery runs. Handlers only read from the sources and write to PostgreSQL.
package collect

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sync"
	"time"

	"ee-analytics/internal/ado"
	"ee-analytics/internal/auth"
	"ee-analytics/internal/config"
	"ee-analytics/internal/gitx"
	"ee-analytics/internal/graph"
	"ee-analytics/internal/httpx"
	"ee-analytics/internal/jira"
	"ee-analytics/internal/orchestrator"
	"ee-analytics/internal/sonar"
	"ee-analytics/internal/storage"
)

// Sources.
const (
	SrcGraph    = "graph"
	SrcADO      = "ado"
	SrcJira     = "jira"
	SrcSonar    = "sonar"
	SrcSecurity = "security"
)

// AllSources lists every source in planning order.
var AllSources = []string{SrcGraph, SrcADO, SrcJira, SrcSonar, SrcSecurity}

// Unit kinds.
const (
	KindOrg           = "org.snapshot"
	KindADORepos      = "ado.repos"
	KindADOPRs        = "ado.prs"
	KindADOBranch     = "ado.branch"
	KindADODetail     = "ado.pr_detail"
	KindGit           = "git.sync"
	KindCIScans       = "ado.ci_scans"
	KindJiraDiscover  = "jira.discover"
	KindJiraIssues    = "jira.issues"
	KindJiraReconcile = "jira.reconcile"
	KindQATests       = "jira.tests"
	KindSonar         = "sonar.project"
	KindSecFeed       = "security.feed"
	KindIdentities    = "ado.identities"
	KindJiraConfig    = "jira.status_config"
	KindHandover      = "handover"
	KindMetrics       = "metrics"
)

// Stages (name, order). Lower orders of the same chain must complete first.
type stage struct {
	Name  string
	Order int
}

var (
	stDiscover = stage{"discovery", 10}
	stPRMeta   = stage{"pr-metadata", 20}
	stJira     = stage{"jira-issues", 20}
	stQA       = stage{"qa-inventory", 20}
	stQuality  = stage{"quality-feeds", 20}
	stBranch   = stage{"branch-inference", 30}
	stDetail   = stage{"pr-detail", 40}
	stGit      = stage{"git-loc", 50}
	stScans    = stage{"ci-scans", 55}
	stIdent    = stage{"identities", 60}
	stJiraCfg  = stage{"jira-config", 65}
	stHandover = stage{"validate-handover", 80}
	stMetrics  = stage{"metrics", 90}
)

// Streams used for checkpoints and coverage.
const (
	StreamPRs    = "pull-requests"
	StreamGit    = "commits"
	StreamScans  = "ci-scans"
	StreamIssues = "issues"
	StreamTests  = "test-cases"
	StreamOrg    = "hierarchy"
)

// MetricsFunc recomputes and publishes derived metrics for a cutoff (injected to avoid an import cycle).
type MetricsFunc func(ctx context.Context, cutoff time.Time, trigger string) (runID int64, err error)

// Deps are the collaborators of the handlers. A nil client means the source is not configured; the
// reason is kept in Unavailable and published as coverage instead of being treated as zero activity.
type Deps struct {
	Cfg   *config.Config
	Store *storage.Store
	Log   *slog.Logger

	Graph  *graph.Client
	ADO    *ado.Client
	Jira   *jira.Client
	Git    *gitx.Git
	Sonar  *sonar.Client
	ADOOrg string // organisation name (identity scope)

	Unavailable map[string]string // source → reason
	Metrics     MetricsFunc
	Now         func() time.Time

	jiraOnce sync.Once
	jiraTZ   *time.Location
	jiraErr  error
	site     string

	optMu   sync.Mutex
	options map[string]map[string]string // field id → option id → display value (buffered)

	gitOnce sync.Once
	gitSem  chan struct{} // bounds concurrent clone/fetch/diff work (git.max_concurrent)
}

// gitSlot waits for one of the git.max_concurrent slots.
func (d *Deps) gitSlot(ctx context.Context) (release func(), err error) {
	d.gitOnce.Do(func() {
		n := d.Cfg.Git.MaxConcurrent
		if n < 1 {
			n = 1
		}
		d.gitSem = make(chan struct{}, n)
	})
	select {
	case d.gitSem <- struct{}{}:
		return func() { <-d.gitSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ConfiguredButUnavailable lists the core sources whose scope is configured but which cannot be collected (missing
// credential, failed authentication set-up). A run that silently skips one of them is not a complete run.
func (d *Deps) ConfiguredButUnavailable(sources []string) map[string]string {
	want := func(s string) bool {
		if len(sources) == 0 {
			return true
		}
		for _, x := range sources {
			if x == s {
				return true
			}
		}
		return false
	}
	out := map[string]string{}
	c := d.Cfg
	configured := map[string]bool{
		SrcADO:   !config.IsPlaceholder(c.ADO.OrganisationURL) || !config.IsPlaceholder(c.ADO.SeedRepositoryURL),
		SrcJira:  !config.IsPlaceholder(c.Jira.SiteURL),
		SrcGraph: !config.IsPlaceholder(c.Organisation.EVPEmailOrObjectID),
		SrcSonar: c.Sonar.Enabled,
	}
	for src, ok := range configured {
		if ok && want(src) && !d.Available(src) {
			out[src] = d.Unavailable[src]
		}
	}
	return out
}

func (d *Deps) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

// Site is the canonical JIRA site key (the configured site URL).
func (d *Deps) Site() string {
	if d.site == "" {
		d.site = d.Cfg.Jira.SiteURL
	}
	return d.site
}

// Available reports whether a source can be collected.
func (d *Deps) Available(source string) bool {
	switch source {
	case SrcGraph:
		return d.Graph != nil
	case SrcADO:
		return d.ADO != nil
	case SrcJira:
		return d.Jira != nil
	case SrcSonar:
		return d.Sonar != nil && d.Cfg.Sonar.Enabled
	case SrcSecurity:
		return len(d.Cfg.Security.Feeds) > 0
	}
	return false
}

// Register binds every handler to the engine.
func (d *Deps) Register(e *orchestrator.Engine) {
	e.Register(KindOrg, d.handleOrg)
	e.Register(KindADORepos, d.handleADORepos)
	e.Register(KindADOPRs, d.handleADOPRs)
	e.Register(KindADOBranch, d.handleADOBranch)
	e.Register(KindADODetail, d.handleADODetail)
	e.Register(KindGit, d.handleGit)
	e.Register(KindCIScans, d.handleCIScans)
	e.Register(KindJiraDiscover, d.handleJiraDiscover)
	e.Register(KindJiraIssues, d.handleJiraIssues)
	e.Register(KindJiraReconcile, d.handleJiraReconcile)
	e.Register(KindQATests, d.handleQATests)
	e.Register(KindSonar, d.handleSonar)
	e.Register(KindSecFeed, d.handleSecurityFeed)
	e.Register(KindIdentities, d.handleIdentities)
	e.Register(KindJiraConfig, d.handleJiraConfig)
	e.Register(KindHandover, d.handleHandover)
	e.Register(KindMetrics, d.handleMetrics)
}

// IsPermanent classifies source errors that must not be retried: authentication, permission, missing
// credentials, refused hosts/redirects and malformed requests.
func IsPermanent(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, jira.ErrCursorExpired) {
		return false // the bounded window is simply replayed
	}
	if httpx.IsAuth(err) || httpx.IsStatus(err, 400, 405, 422) {
		return true
	}
	return errors.Is(err, auth.ErrMissingCredential) || errors.Is(err, httpx.ErrHostNotAllowed) ||
		errors.Is(err, httpx.ErrRedirect) || errors.Is(err, httpx.ErrMethodNotAllowed) ||
		errors.Is(err, gitx.ErrRemoteNotAllowed) || errors.Is(err, gitx.ErrInvalidArgument) ||
		errors.Is(err, graph.ErrForbidden) || errors.Is(err, graph.ErrNotFound)
}

// LockKeys returns the run locks for the selected sources (JIRA covers the QA inventory too).
func LockKeys(sources []string) []string {
	if len(sources) == 0 {
		sources = AllSources
	}
	keys := make([]string, 0, len(sources))
	for _, s := range sources {
		keys = append(keys, orchestrator.ScopeLockKey(s))
	}
	return keys
}

func unit(st stage, kind, source, chain, scope string, params any) orchestrator.NewUnit {
	return orchestrator.NewUnit{Stage: st.Name, StageOrder: st.Order, Kind: kind, Source: source, Chain: chain, ScopeKey: scope, Params: params}
}

func barrier(st stage, kind, source string) orchestrator.NewUnit {
	return orchestrator.NewUnit{Stage: st.Name, StageOrder: st.Order, Kind: kind, Source: source, Chain: "*", ScopeKey: "all", Barrier: true}
}

// Plan inserts the initial units of a run. Per-scope units are spawned by the discovery units once the
// scopes are known, so totals grow during discovery (reported as such by the progress display).
func (d *Deps) Plan(ctx context.Context, e *orchestrator.Engine, run *orchestrator.Run) error {
	var units []orchestrator.NewUnit
	at := d.now()
	for _, src := range AllSources {
		if !run.HasSource(src) {
			continue
		}
		if !d.Available(src) {
			reason := d.Unavailable[src]
			if reason == "" {
				reason = "source not configured"
			}
			if err := storage.PutCoverage(ctx, d.Store.Pool, storage.Coverage{Source: src, ScopeKey: "source", Stream: "availability",
				Label: src, Status: "UNAVAILABLE", Detail: reason, At: at, RunID: run.ID}); err != nil {
				return err
			}
			continue
		}
		switch src {
		case SrcGraph:
			units = append(units, unit(stDiscover, KindOrg, SrcGraph, "org", "org", nil))
		case SrcADO:
			units = append(units, unit(stDiscover, KindADORepos, SrcADO, "ado", "repos", nil),
				barrier(stIdent, KindIdentities, SrcADO))
		case SrcJira:
			units = append(units, unit(stDiscover, KindJiraDiscover, SrcJira, "jira", "discover", nil),
				barrier(stJiraCfg, KindJiraConfig, SrcJira))
		case SrcSonar:
			if run.Mode == orchestrator.ModeDiscover {
				continue // discovery snapshots scope only; no history is fetched
			}
			for _, p := range d.Cfg.Sonar.Projects {
				key := p.ProjectKey + "@" + p.Branch
				units = append(units, unit(stQuality, KindSonar, SrcSonar, "sonar:"+key, key, p))
			}
		case SrcSecurity:
			if run.Mode == orchestrator.ModeDiscover {
				continue
			}
			for _, f := range d.Cfg.Security.Feeds {
				units = append(units, unit(stQuality, KindSecFeed, SrcSecurity, "security:"+f.Source, f.Source, f))
			}
		}
	}
	if run.Mode != orchestrator.ModeDiscover && run.Mode != orchestrator.ModeProbe {
		units = append(units, barrier(stHandover, KindHandover, "all"))
		if d.Metrics != nil {
			units = append(units, barrier(stMetrics, KindMetrics, "all"))
		}
	} else {
		units = append(units, barrier(stHandover, KindHandover, "all"))
	}
	_, err := e.Plan(ctx, run, units)
	return err
}

// repoAllowed applies the optional include/exclude name filters.
func (d *Deps) repoAllowed(name string) bool {
	if len(d.Cfg.ADO.RepositoryInclude) > 0 {
		ok := false
		for _, n := range d.Cfg.ADO.RepositoryInclude {
			if n == name {
				ok = true
			}
		}
		if !ok {
			return false
		}
	}
	for _, n := range d.Cfg.ADO.RepositoryExclude {
		if n == name {
			return false
		}
	}
	return true
}

func compileAll(pats []string) ([]*regexp.Regexp, error) {
	var out []*regexp.Regexp
	for _, p := range pats {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("invalid pattern %q: %w", p, err)
		}
		out = append(out, re)
	}
	return out, nil
}

type progress struct {
	Items int64  `json:"items"`
	Note  string `json:"note,omitempty"`
}
