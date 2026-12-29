package app_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/ado"
	"ee-analytics/internal/app"
	"ee-analytics/internal/collect"
	"ee-analytics/internal/config"
	"ee-analytics/internal/gitx"
	"ee-analytics/internal/graph"
	"ee-analytics/internal/httpx"
	"ee-analytics/internal/jira"
	"ee-analytics/internal/metrics"
	"ee-analytics/internal/orchestrator"
	"ee-analytics/internal/storage"
	"ee-analytics/internal/testdb"
)

func at(month time.Month, day, hour int) time.Time {
	return time.Date(2026, month, day, hour, 0, 0, 0, time.UTC)
}

func ptr[T any](v T) *T { return &v }

type world struct {
	t     *testing.T
	ctx   context.Context
	st    *storage.Store
	cfg   *config.Config
	deps  *collect.Deps
	graph *mockGraph
	ado   *mockADO
	jira  *mockJira
	git   *gitFixture
	sha   map[string]string
	svc   *mRepo
	ui    *mRepo
	log   *slog.Logger
}

func fastHTTP(t *testing.T, name string, hosts []string, mut func(*httpx.Options)) *httpx.Client {
	t.Helper()
	o := httpx.Options{Name: name, AllowedHosts: hosts, RatePerSecond: 100000, MaxConcurrent: 8, MaxRetries: 1, BaseBackoff: time.Millisecond,
		MaxBackoff: 5 * time.Millisecond, Timeout: 20 * time.Second}
	if mut != nil {
		mut(&o)
	}
	c, err := httpx.New(o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, ctx: context.Background(), st: testdb.New(t), sha: map[string]string{},
		log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	// ---- organisation: evp → mgr → dev1, dev2, qa1
	w.graph = newMockGraph()
	root := w.graph.add("evp", "Eve Root", "EVP", "")
	w.graph.add("mgr", "Morgan Manager", "Director", "evp")
	for _, k := range []string{"dev1", "dev2", "qa1"} {
		w.graph.add(k, "Person "+k, "Engineer", "mgr")
	}
	gsrv := httptest.NewServer(w.graph)
	t.Cleanup(gsrv.Close)

	// ---- git fixture for the "svc" repository (known line counts)
	g := newGitFixture(t)
	w.git = g
	g.write("src/a.go", lines(10, "a"))
	w.sha["c1"] = g.commit("dev1", at(1, 5, 9), "c1") // root: +10
	g.write("src/a.go", lines(8, "a")+lines(5, "A2"))
	w.sha["c2"] = g.commit("dev2", at(1, 8, 9), "c2") // +5 −2
	g.git(time.Time{}, "", "checkout", "--quiet", "-b", "feature/1")
	g.write("src/b.go", lines(20, "b"))
	w.sha["f1"] = g.commit("dev1", at(1, 10, 9), "f1") // +20
	g.write("src/b.go", lines(19, "b")+lines(3, "B2"))
	w.sha["f2"] = g.commit("dev1", at(1, 11, 9), "f2") // +3 −1
	g.git(time.Time{}, "", "checkout", "--quiet", "main")
	g.git(at(1, 12, 9), "dev2", "merge", "--quiet", "--no-ff", "-m", "merge PR 1", "feature/1")
	w.sha["m1"] = g.git(time.Time{}, "", "rev-parse", "HEAD") // PR 1 integrated: +22 −0 against c2
	g.write("src/c.go", lines(7, "c"))
	g.write("src/a.go", lines(1, "a")+lines(5, "A2"))
	w.sha["q"] = g.commit("dev2", at(2, 3, 9), "squash PR 2") // PR 2: +7 −7
	g.write("package-lock.json", lines(100, "lock"))
	w.sha["d1"] = g.commit("dev1", at(2, 10, 9), "direct push") // lockfile only: counted commit, 0 filtered lines

	// ---- Azure DevOps
	a := newMockADO()
	w.ado = a
	for _, k := range []string{"dev1", "dev2", "qa1", "mgr"} {
		a.people[k] = guid("person:" + k)
	}
	a.people["ext"] = guid("person:not-in-tree")
	a.people["ci-bot"] = ""
	w.svc = &mRepo{ID: guid("repo:svc"), Name: "svc", Default: "refs/heads/main", Remote: g.dir}
	w.ui = &mRepo{ID: guid("repo:ui"), Name: "ui", Default: "refs/heads/master", Remote: newGitFixture(t).dir} // remote without commits
	empty := &mRepo{ID: guid("repo:empty"), Name: "empty"}
	a.repos = []*mRepo{w.svc, w.ui, empty}
	w.svc.PRs = []*mPR{
		{ID: 1, Status: "completed", Created: at(1, 10, 10), Closed: ptr(at(1, 12, 9)), Target: "refs/heads/main", Strategy: "noFastForward",
			Creator: "dev1", MergeSHA: w.sha["m1"], SrcSHA: w.sha["f2"], Tgt: w.sha["c2"], Reviewers: map[string]int{"qa1": 10},
			Iters: []mIter{{ID: 1, At: at(1, 10, 10), Src: w.sha["f1"], Changes: [][3]string{{"/src/b.go", "add", "blob-1"}}},
				{ID: 2, At: at(1, 11, 10), Src: w.sha["f2"], Changes: [][3]string{{"/src/b.go", "add", "blob-2"}}}},
			Threads: []mThread{
				{ID: 11, At: at(1, 10, 12), Author: "dev2", Iter: 1, Replies: []string{"dev1"}},
				{ID: 12, At: at(1, 11, 10), Type: "RefUpdate", Author: "dev1"},
				{ID: 13, At: at(1, 11, 12), Author: "dev2", Iter: 2},
				{ID: 14, At: at(1, 12, 8), Type: "VoteUpdate", Author: "qa1", Vote: 10},
				{ID: 15, At: at(1, 11, 13), Author: "ci-bot"},
			}},
		{ID: 2, Status: "completed", Created: at(1, 30, 10), Closed: ptr(at(2, 3, 9)), Target: "refs/heads/main", Strategy: "squash",
			Creator: "dev2", MergeSHA: w.sha["q"], SrcSHA: guidSHA("pr2-src"), Tgt: w.sha["m1"],
			Iters:   []mIter{{ID: 1, At: at(1, 30, 10), Src: guidSHA("pr2-src")}},
			Threads: []mThread{{ID: 21, At: at(2, 2, 9), Type: "VoteUpdate", Author: "dev1", Vote: 10}}},
		{ID: 3, Status: "active", Created: at(2, 20, 10), Target: "refs/heads/main", Creator: "ext", Iters: []mIter{{ID: 1, At: at(2, 20, 10), Src: guidSHA("pr3-src")}}},
	}
	w.ui.PRs = []*mPR{
		{ID: 10, Status: "completed", Created: at(1, 15, 10), Closed: ptr(at(1, 16, 10)), Target: "refs/heads/development", Strategy: "squash", Creator: "dev1",
			MergeSHA: guidSHA("ui10"), SrcSHA: guidSHA("ui10s"), Tgt: guidSHA("ui10t"), Iters: []mIter{{ID: 1, At: at(1, 15, 10), Src: guidSHA("ui10s")}}},
		{ID: 11, Status: "completed", Created: at(2, 1, 10), Closed: ptr(at(2, 2, 10)), Target: "refs/heads/development", Strategy: "squash", Creator: "dev2",
			MergeSHA: guidSHA("ui11"), SrcSHA: guidSHA("ui11s"), Tgt: guidSHA("ui11t"), Iters: []mIter{{ID: 1, At: at(2, 1, 10), Src: guidSHA("ui11s")}}},
		{ID: 12, Status: "completed", Created: at(2, 5, 10), Closed: ptr(at(2, 6, 10)), Target: "refs/heads/master", Strategy: "noFastForward", Creator: "mgr",
			MergeSHA: guidSHA("ui12"), SrcSHA: guidSHA("ui12s"), Tgt: guidSHA("ui12t"), Iters: []mIter{{ID: 1, At: at(2, 5, 10), Src: guidSHA("ui12s")}}},
	}

	// ---- JIRA Cloud (account time zone America/New_York; two results per page)
	j := newMockJira()
	w.jira = j
	j.projects = [][3]string{{"100", "AAA", "Alpha"}, {"200", "BBB", "Beta"}, {"300", "CCC", "Gamma"}, {"900", "PQ", "QA"}}
	j.hidden["300"] = true
	j.issues = []*mIssue{
		{ID: "1001", Key: "AAA-1", Project: "100", Type: "Bug", Status: "5", Created: at(1, 10, 10), Updated: at(1, 13, 10), Labels: []string{"FoundByAutomation"},
			Modules: []string{"M1"}, Changes: []mChange{
				{ID: "501", At: at(1, 11, 10), Field: "status", FieldID: "status", From: "1", To: "3", FS: "Open", TS: "In Progress"},
				{ID: "502", At: at(1, 13, 10), Field: "status", FieldID: "status", From: "3", To: "5", FS: "In Progress", TS: "Closed"}}},
		{ID: "1002", Key: "AAA-2", Project: "100", Type: "Bug", Status: "1", Created: at(1, 20, 10), Updated: at(1, 20, 10), Modules: []string{"M1", "M2"}},
		{ID: "1003", Key: "AAA-3", Project: "100", Type: "Bug", Status: "1", Created: at(1, 31, 23), Updated: at(1, 31, 23), Modules: []string{}},
		{ID: "1004", Key: "AAA-4", Project: "100", Type: "Story", Status: "1", Created: at(1, 21, 10), Updated: at(1, 21, 10), Modules: []string{"M1"}},
		{ID: "2001", Key: "BBB-1", Project: "200", Type: "Bug", Status: "1", Created: at(2, 5, 10), Updated: at(2, 5, 10)}, // project without a Module field
		{ID: "3001", Key: "CCC-1", Project: "300", Type: "Bug", Status: "1", Created: time.Date(2025, 6, 1, 9, 0, 0, 0, time.UTC),
			Updated: time.Date(2025, 6, 2, 9, 0, 0, 0, time.UTC), Modules: []string{"M2"}},
		{ID: "9001", Key: "PQ-1", Project: "900", Type: "Test", Status: "1", Created: at(1, 3, 10), Updated: at(1, 3, 10), Modules: []string{"M1"}, Auto: "opt-u"},
		{ID: "9002", Key: "PQ-2", Project: "900", Type: "Test", Status: "1", Created: at(1, 4, 10), Updated: at(1, 4, 10), Modules: []string{"M1"}, Auto: "opt-p"},
		{ID: "9003", Key: "PQ-3", Project: "900", Type: "Test", Status: "1", Created: at(2, 4, 10), Updated: at(2, 4, 10), Modules: []string{"M1", "M2"}},
	}
	jsrv := httptest.NewServer(j)
	t.Cleanup(jsrv.Close)

	// ---- configuration and clients
	cfg := config.Default()
	cfg.Organisation.EVPEmailOrObjectID = root
	cfg.Organisation.TenantID = "tenant-0001"
	cfg.ADO.OrganisationURL, cfg.ADO.Project = "https://dev.azure.com/fixture", "Fixture"
	cfg.Jira.SiteURL, cfg.Jira.Email, cfg.Jira.AllowInsecure = jsrv.URL, "collector@example.test", true
	cfg.Jira.ModuleFieldIDs = []string{"customfield_101"}
	cfg.Jira.StatusConfig = []config.JiraStatusConfig{{ProjectKey: "AAA", PausingStatusIDs: []string{"4", "5"}, TerminalStatusIDs: []string{"5"}}}
	cfg.QA = config.QA{Enabled: true, ProjectKey: "PQ", IssueTypes: []string{"Test"}, AutomationFieldID: "customfield_102",
		AutomationMap: map[string][]string{"U": {"opt-u"}, "P": {"opt-p"}}}
	cfg.Teams = []config.Team{{Key: "T1", Name: "Team One", Lead: "mgr@example.test", JiraModuleIDs: []string{"M1"}, QAModuleIDs: []string{"M1"}},
		{Key: "T2", Name: "Team Two", Lead: "mgr@example.test", JiraModuleIDs: []string{"M2"}, QAModuleIDs: []string{"M2"}}}
	cfg.Security.VeracodeCI.Enabled = true
	cfg.Git.Enabled = true
	cfg.Collection.Workers, cfg.Collection.DetailWorkers = 4, 1 // sequential PR detail keeps the failure-injection test deterministic
	w.cfg = cfg

	ju, _ := url.Parse(jsrv.URL)
	gu, _ := url.Parse(gsrv.URL)
	adoHTTP := fastHTTP(t, "ado", []string{"dev.azure.com", "vssps.dev.azure.com"}, func(o *httpx.Options) { o.Transport = handlerTransport{a} })
	adoClient, err := ado.New(ado.Options{OrganisationURL: cfg.ADO.OrganisationURL, Project: cfg.ADO.Project, HTTP: adoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	jiraHTTP := fastHTTP(t, "jira", []string{ju.Host}, func(o *httpx.Options) { o.AllowInsecureLocal = true; o.ReadOnlyPOSTPaths = jira.ReadOnlyPOSTPaths() })
	jiraClient, err := jira.New(jira.Options{SiteURL: jsrv.URL, HTTP: jiraHTTP})
	if err != nil {
		t.Fatal(err)
	}
	graphHTTP := fastHTTP(t, "graph", []string{gu.Host}, func(o *httpx.Options) { o.AllowInsecureLocal = true })
	graphClient, err := graph.New(graph.Options{HTTP: graphHTTP, BaseURL: gsrv.URL + "/v1.0"})
	if err != nil {
		t.Fatal(err)
	}
	gitClient, err := gitx.New(gitx.Options{DataDir: t.TempDir(), AllowLocalPaths: true})
	if err != nil {
		t.Fatal(err)
	}
	w.deps = &collect.Deps{Cfg: cfg, Store: w.st, Log: w.log, Graph: graphClient, ADO: adoClient, Jira: jiraClient, Git: gitClient, ADOOrg: "fixture",
		Unavailable: map[string]string{collect.SrcSonar: "not configured", collect.SrcSecurity: "not configured"},
		Metrics: func(ctx context.Context, cutoff time.Time, trigger string) (int64, error) {
			return (&metrics.Recomputer{Store: w.st, Cfg: cfg}).Recompute(ctx, cutoff, trigger)
		}}
	return w
}

func guidSHA(label string) string {
	h := strings.ReplaceAll(guid(label), "-", "")
	return (h + h)[:40]
}

func (w *world) engine() *orchestrator.Engine {
	return orchestrator.New(w.st, w.log, orchestrator.Settings{Workers: 4, Lease: 30 * time.Second, MaxAttempts: 3, RetryBase: 5 * time.Millisecond,
		RetryMax: 20 * time.Millisecond, Poll: 5 * time.Millisecond, Grace: time.Second, IsPermanent: collect.IsPermanent})
}

func (w *world) run(opts app.RunOptions) *orchestrator.Summary {
	w.t.Helper()
	sum, err := app.RunWith(w.ctx, w.engine(), w.cfg, w.deps, opts)
	if err != nil {
		w.t.Fatalf("run %+v: %v", opts, err)
	}
	return sum
}

func (w *world) count(q string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.st.Pool.QueryRow(w.ctx, q, args...).Scan(&n); err != nil {
		w.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (w *world) checkpoint(source, scope, stream string) *orchestrator.Checkpoint {
	w.t.Helper()
	c, err := orchestrator.GetCheckpoint(w.ctx, w.st.Pool, source, scope, stream)
	if err != nil {
		w.t.Fatal(err)
	}
	return c
}

func (w *world) dataset() *metrics.Dataset {
	w.t.Helper()
	d, err := metrics.LoadPublished(w.ctx, w.st)
	if err != nil {
		w.t.Fatal(err)
	}
	return d
}

// entityCounts is the logical state that must not change when the same window is collected again.
func (w *world) entityCounts() map[string]int {
	out := map[string]int{}
	for _, tbl := range []string{"person", "identity", "repo", "pull_request", "pr_iteration", "pr_thread", "pr_comment", "pr_reviewer", "git_commit",
		"commit_ref", "commit_stat", "commit_file_stat", "pr_loc", "pr_file_stat", "jira_issue", "jira_change", "jira_project", "qa_test_case",
		"qa_test_case_obs", "contribution_branch", "jira_status_config", "team", "team_scope"} {
		out[tbl] = w.count(`SELECT count(*) FROM ` + tbl)
	}
	return out
}

var (
	t0 = at(3, 1, 0)
	t1 = at(3, 8, 0)
	t2 = at(3, 15, 0)
	t3 = at(3, 22, 0)
)

func TestEndToEndBackfillSyncAndRecovery(t *testing.T) {
	w := newWorld(t)

	// ================================================================ 1. inception backfill, fixed cutoff t0
	// A failure in the middle of the detail stage ("crash after partial writes"): the unit fails after the review
	// history of PRs 1 and 2 was stored, is retried, and must neither lose PR 3 nor fetch PRs 1 and 2 again.
	w.ado.failThreads[3] = 2 // more failures than the HTTP client retries
	sum := w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, Cutoff: t0})
	if sum.Status != orchestrator.StatusCompleted {
		t.Fatalf("backfill: %+v", sum)
	}
	if a, b, c := w.ado.calls["iterations:1"], w.ado.calls["iterations:2"], w.ado.calls["iterations:3"]; a != 1 || b != 1 || c != 2 {
		t.Fatalf("detail fetches after the mid-stage failure: PR1=%d PR2=%d PR3=%d (completed work must be skipped on retry, the failed PR retried)", a, b, c)
	}
	if n := w.count(`SELECT attempts FROM work_unit WHERE kind = 'ado.pr_detail' AND scope_key = $1`, w.svc.ID); n != 2 {
		t.Fatalf("detail unit attempts: %d, want 2", n)
	}
	if n := w.count(`SELECT count(*) FROM pull_request WHERE detail_status = 'COMPLETE'`); n != 6 {
		t.Fatalf("PRs with complete review history: %d, want 6", n)
	}
	if w.ado.calls["MUTATION"] != 0 || w.jira.mutations != 0 {
		t.Fatal("a collector attempted a non-read request")
	}
	// Creator, completing actor, merge commit, refs, status and timestamps are persisted for completed PRs.
	if n := w.count(`SELECT count(*) FROM pull_request WHERE status = 'completed' AND closed_by_identity_id IS NOT NULL
		AND creator_identity_id IS NOT NULL AND last_merge_commit_sha <> '' AND closed_at IS NOT NULL`); n != 5 {
		t.Fatalf("completed PRs with completing actor and merge evidence: %d, want 5", n)
	}

	// -- organisation
	if n := w.count(`SELECT person_count FROM org_snapshot`); n != 4 {
		t.Fatalf("snapshot people (root excluded): %d", n)
	}
	// -- repositories: only the configured project, empty repo recognised, all scopes checkpointed at the ORIGINAL cutoff
	if n := w.count(`SELECT count(*) FROM repo WHERE status = 'EMPTY'`); n != 1 {
		t.Fatalf("empty repositories: %d", n)
	}
	for _, r := range []*mRepo{w.svc, w.ui} {
		cp := w.checkpoint("ado", "repo:"+r.ID, collect.StreamPRs)
		if cp == nil || !cp.HighWater.Equal(t0) || !cp.BackfillCutoff.Equal(t0) {
			t.Fatalf("checkpoint of %s: %+v (must equal the backfill cutoff %s, never the finish time)", r.Name, cp, t0)
		}
	}
	// -- branch inference from all completed PRs; default ref is not the definition
	var svcRef, uiRef, uiStatus string
	w.st.Pool.QueryRow(w.ctx, `SELECT c.ref FROM contribution_branch c JOIN repo r ON r.id = c.repo_id WHERE r.name = 'svc'`).Scan(&svcRef)
	w.st.Pool.QueryRow(w.ctx, `SELECT c.ref FROM contribution_branch c JOIN repo r ON r.id = c.repo_id WHERE r.name = 'ui'`).Scan(&uiRef)
	w.st.Pool.QueryRow(w.ctx, `SELECT b.status FROM branch_inference b JOIN repo r ON r.id = b.repo_id WHERE r.name = 'ui'`).Scan(&uiStatus)
	if svcRef != "refs/heads/main" || uiRef != "refs/heads/development" || uiStatus != "SMALL_SAMPLE" {
		t.Fatalf("contribution branches svc=%s ui=%s (%s)", svcRef, uiRef, uiStatus)
	}
	// -- git: commits on the default ref, line statistics, integrated PR diffs for merge and squash strategies
	if n := w.count(`SELECT count(*) FROM commit_ref WHERE removed_at IS NULL`); n != 7 {
		t.Fatalf("default-ref commits: %d, want 7", n)
	}
	var added, removed int
	var method string
	if err := w.st.Pool.QueryRow(w.ctx, `SELECT l.added, l.removed, l.method FROM pr_loc l JOIN pull_request p ON p.id = l.pull_request_id WHERE p.pr_number = 1`).
		Scan(&added, &removed, &method); err != nil || added != 22 || removed != 0 || !strings.HasPrefix(method, "merge-commit") {
		// The integrated change (first parent → merge commit) is +22 −0, not the +23 −1 sum of the branch's commits.
		t.Fatalf("PR 1 integrated diff +%d −%d (%s) err=%v, want +22 −0", added, removed, method, err)
	}
	if err := w.st.Pool.QueryRow(w.ctx, `SELECT l.added, l.removed, l.method FROM pr_loc l JOIN pull_request p ON p.id = l.pull_request_id WHERE p.pr_number = 2`).
		Scan(&added, &removed, &method); err != nil || added != 7 || removed != 7 || method != "squash:parent" {
		t.Fatalf("PR 2 integrated diff +%d −%d (%s) err=%v, want +7 −7", added, removed, method, err)
	}
	// Commits of the ui repository are unavailable (its remote has no default ref): unknown, not zero.
	if n := w.count(`SELECT count(*) FROM m_pr m JOIN metric_run r ON r.id = m.run_id AND r.status = 'PUBLISHED'
		WHERE m.completed AND m.loc_status = 'UNAVAILABLE' AND m.loc_added IS NULL`); n != 3 {
		t.Fatalf("PR diffs without commits must be unknown (never zero): %d", n)
	}
	// -- identities resolved through the identity service (Entra object id), unknown ones kept for review
	if n := w.count(`SELECT count(*) FROM identity WHERE source = 'ado' AND entra_object_id IS NOT NULL`); n != 5 {
		t.Fatalf("resolved ADO identities: %d", n)
	}
	if n := w.count(`SELECT count(*) FROM identity WHERE source = 'ado' AND resolve_status = 'NOT_FOUND'`); n != 1 {
		t.Fatalf("unresolved identity must be retained: %d", n)
	}

	// -- JIRA: site-wide `issuetype = Bug` across projects, paginated, every accessible bug exactly once
	if n := w.count(`SELECT count(*) FROM jira_issue WHERE is_bug`); n != 4 {
		t.Fatalf("bugs: %d, want 4 (AAA-1..3, BBB-1; the story and the hidden project are not collected)", n)
	}
	if n := w.count(`SELECT count(*) FROM jira_issue WHERE NOT is_bug`); n != 0 {
		t.Fatalf("non-bug stored: %d", n)
	}
	if n := w.count(`SELECT count(*) FROM jira_issue WHERE module_ids IS NULL`); n != 1 {
		t.Fatalf("project without a Module field: %d bugs with unknown module, want 1", n)
	}
	if n := w.count(`SELECT count(*) FROM jira_issue WHERE module_ids = '{}'`); n != 1 {
		t.Fatalf("bug with no module value: %d", n)
	}
	if n := w.count(`SELECT count(*) FROM jira_change WHERE field = 'status'`); n != 2 {
		t.Fatalf("status transitions: %d", n)
	}
	var created time.Time
	w.st.Pool.QueryRow(w.ctx, `SELECT created_at FROM jira_issue WHERE key = 'AAA-3'`).Scan(&created)
	if !created.Equal(at(1, 31, 23)) {
		t.Fatalf("offset timestamps must be stored as UTC instants: %s", created.UTC())
	}
	cp := w.checkpoint("jira", "site-bugs", collect.StreamIssues)
	if cp == nil || !cp.HighWater.Equal(t0) {
		t.Fatalf("jira checkpoint: %+v", cp)
	}
	if n := w.count(`SELECT count(*) FROM qa_test_case`); n != 3 {
		t.Fatalf("QA test cases: %d", n)
	}
	if w.jira.searches < 6 {
		t.Fatalf("pagination was not exercised (%d search calls)", w.jira.searches)
	}
	// JQL date literals are rendered in the account time zone (America/New_York), not UTC.
	foundLocal := false
	for _, q := range w.jira.lastJQL {
		if strings.Contains(q, `created >= "2025-12-31 19:00"`) {
			foundLocal = true
		}
	}
	if !foundLocal {
		t.Fatalf("JQL windows must use the account time zone; saw %q", w.jira.lastJQL[:min(len(w.jira.lastJQL), 6)])
	}
	// -- status classification: explicit config approved, other projects only proposed
	if n := w.count(`SELECT count(*) FROM jira_status_config c JOIN jira_project p ON p.project_id = c.project_id WHERE p.key = 'AAA' AND c.state = 'APPROVED'`); n != 1 {
		t.Fatalf("explicit status config must be approved: %d", n)
	}
	if n := w.count(`SELECT count(*) FROM jira_status_config c JOIN jira_project p ON p.project_id = c.project_id WHERE p.key = 'BBB' AND c.state = 'PROPOSED'`); n != 1 {
		t.Fatalf("heuristic mapping must stay a proposal: %d", n)
	}

	// -- data minimisation: titles, descriptions, merge messages, comment bodies and summaries never reach the database
	for _, tbl := range []string{"raw_payload", "pull_request", "pr_comment", "jira_issue", "jira_change"} {
		if n := w.count(`SELECT count(*) FROM ` + tbl + ` t WHERE t::text LIKE '%CONFIDENTIAL%'`); n != 0 {
			t.Fatalf("confidential content leaked into %s (%d rows)", tbl, n)
		}
	}
	if n := w.count(`SELECT count(*) FROM raw_payload`); n == 0 {
		t.Fatal("raw observation layer is empty")
	}

	// -- derived metrics published by the run, for the run cutoff
	d := w.dataset()
	if !d.Cutoff.Equal(t0) {
		t.Fatalf("metric cutoff %s", d.Cutoff)
	}
	org := d.Aggregate(d.OrgScope(), d.FullFilter())
	// Counted commits: c1, c2, f1, f2, q, d1 (the merge commit m1 is excluded). The lockfile commit counts but adds no lines.
	if org.Commits != 6 || org.Added != 45 || org.Removed != 10 || org.LOCMeasured != 6 {
		t.Fatalf("commit facts: commits=%d +%d −%d measured=%d", org.Commits, org.Added, org.Removed, org.LOCMeasured)
	}
	// PR 1 (dev1): comments by dev2 on two material revisions ⇒ 2 rounds; qa1's approval and the bot do not count.
	// PR 2 (dev2): vote only ⇒ 0. PRs 10 and 11 of ui (development) qualify; PR 12 (master) and the active PR do not.
	if org.QualPRs != 4 || org.QualReviewKnown != 4 || org.QualLOCMeasured != 2 || org.QualAdded != 29 || org.QualRemoved != 7 {
		t.Fatalf("qualifying PR facts: %+v", org)
	}
	if v := org.Rates.AvgIterations.V; v == nil || *v != 0.5 {
		t.Fatalf("average review iterations: %+v", org.Rates.AvgIterations)
	}
	// PR 1 and PR 2 target the default ref and their merge commits are on it; ui's commits are unverifiable.
	// Only PRs approved by someone other than their creator count as completed (PR 1 and PR 2).
	if org.Merged != 2 || org.Completed != 2 || org.Authored != 5 {
		t.Fatalf("authored=%d completed=%d merged=%d", org.Authored, org.Completed, org.Merged)
	}
	if org.Participations != 3 || org.Approvals != 2 || org.Comments != 2 {
		t.Fatalf("participations=%d approvals=%d comments=%d", org.Participations, org.Approvals, org.Comments)
	}
	// The verified outside contributor (active PR by "ext") is kept, but not in subtree totals.
	if out := d.Outside(d.FullFilter()); len(out) != 1 || out[0].Class != metrics.ClassOutside || out[0].Authored != 1 {
		t.Fatalf("outside contributors: %+v", out)
	}
	iv := d.Initiatives(d.FullFilter())
	if iv.Site.Raw != 4 || len(iv.Projects) != 2 || len(iv.Teams) != 2 {
		t.Fatalf("initiatives: site=%d projects=%d teams=%d", iv.Site.Raw, len(iv.Projects), len(iv.Teams))
	}
	teamRaw := map[string]int{}
	for _, tr := range iv.Teams {
		teamRaw[tr.Key] = tr.Bugs.Raw
		if tr.Lead != "Morgan Manager" {
			t.Fatalf("team lead must be resolved by verified e-mail: %+v", tr)
		}
	}
	if teamRaw["T1"] != 2 || teamRaw["T2"] != 1 {
		t.Fatalf("team bugs: %+v", teamRaw)
	}

	// ================================================================ 2. the same window twice is idempotent
	before, digest := w.entityCounts(), d.Digest
	rawVersions, rawObs := w.count(`SELECT count(*) FROM raw_payload`), w.count(`SELECT COALESCE(sum(observations),0) FROM raw_payload`)
	from, to := at(1, 1, 0), t0
	for i := 0; i < 2; i++ {
		rs := w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, From: &from, To: &to, Cutoff: t0})
		if rs.Status != orchestrator.StatusCompleted || rs.Run.Mode != orchestrator.ModeRepair {
			t.Fatalf("repair window: %+v", rs)
		}
	}
	after := w.entityCounts()
	for k, v := range before {
		if k == "qa_test_case_obs" {
			continue
		}
		if after[k] != v {
			t.Fatalf("idempotency: %s changed from %d to %d after re-collecting the same window", k, v, after[k])
		}
	}
	if d2 := w.dataset(); d2.Digest != digest {
		t.Fatalf("derived metrics changed after re-collecting the same window:\n%s\n%s", digest, d2.Digest)
	}
	if w.count(`SELECT count(*) FROM raw_payload`) != rawVersions {
		t.Fatal("identical payloads must not create new raw versions")
	}
	if w.count(`SELECT COALESCE(sum(observations),0) FROM raw_payload`) <= rawObs {
		t.Fatal("raw observation counters should record the repeated observations")
	}
	// An explicit repair window never moves incremental checkpoints.
	if cp := w.checkpoint("jira", "site-bugs", collect.StreamIssues); !cp.HighWater.Equal(t0) {
		t.Fatalf("repair moved the checkpoint to %s", cp.HighWater)
	}

	// ================================================================ 3. weekly sync at t1 with source changes
	w.git.write("src/d.go", lines(4, "d"))
	w.sha["s1"] = w.git.commit("dev2", at(3, 3, 9), "new work")
	// a late reply on the old PR 1 (inside the rolling re-fetch window)
	w.svc.PRs[0].Threads[0].Replies = append(w.svc.PRs[0].Threads[0].Replies, "qa1")
	w.svc.PRs[0].Threads[0].UpdatedAt = at(3, 4, 9)
	// a new PR, and a repository that did not exist before, with an OLD pull request
	w.svc.PRs = append(w.svc.PRs, &mPR{ID: 4, Status: "completed", Created: at(3, 2, 10), Closed: ptr(at(3, 3, 9)), Target: "refs/heads/main", Strategy: "squash",
		Creator: "dev2", MergeSHA: w.sha["s1"], SrcSHA: guidSHA("pr4s"), Tgt: w.sha["d1"], Iters: []mIter{{ID: 1, At: at(3, 2, 10), Src: guidSHA("pr4s")}}})
	newRepo := &mRepo{ID: guid("repo:newrepo"), Name: "newrepo", Default: "refs/heads/main", Remote: newGitFixture(t).dir,
		PRs: []*mPR{{ID: 50, Status: "completed", Created: time.Date(2025, 7, 1, 9, 0, 0, 0, time.UTC), Closed: ptr(time.Date(2025, 7, 2, 9, 0, 0, 0, time.UTC)),
			Target: "refs/heads/main", Strategy: "squash", Creator: "dev1", MergeSHA: guidSHA("n50"), SrcSHA: guidSHA("n50s"), Tgt: guidSHA("n50t"),
			Iters: []mIter{{ID: 1, At: time.Date(2025, 7, 1, 9, 0, 0, 0, time.UTC), Src: guidSHA("n50s")}}}}}
	w.ado.repos = append(w.ado.repos, newRepo)
	// JIRA: a module change, a project that becomes visible with an OLD bug, a brand-new bug
	a1 := w.jira.issues[0]
	a1.Modules, a1.Updated = []string{"M2"}, at(3, 5, 10)
	a1.Changes = append(a1.Changes, mChange{ID: "503", At: at(3, 5, 10), Field: "Module", FieldID: "customfield_101", From: "[M1]", To: "[M2]", FS: "MODULE-M1", TS: "MODULE-M2"})
	w.jira.hidden["300"] = false
	w.jira.issues = append(w.jira.issues, &mIssue{ID: "1005", Key: "AAA-5", Project: "100", Type: "Bug", Status: "1", Created: at(3, 6, 10), Updated: at(3, 6, 10), Modules: []string{"M1"}})
	w.jira.issues[1].Updated = at(3, 4, 10) // a third updated bug forces a second page …
	w.jira.expireOnce = true                // … whose cursor expires once: the bounded window is replayed

	sum = w.run(app.RunOptions{Mode: orchestrator.ModeSync, Cutoff: t1})
	if sum.Status != orchestrator.StatusCompleted {
		t.Fatalf("sync: %+v", sum)
	}
	if w.jira.expireOnce {
		t.Fatal("the expired-cursor path was not exercised")
	}
	// Checkpoints advance to the run cutoff, atomically with success.
	if cp := w.checkpoint("jira", "site-bugs", collect.StreamIssues); !cp.HighWater.Equal(t1) || !cp.BackfillCutoff.Equal(t0) {
		t.Fatalf("jira checkpoint after sync: %+v", cp)
	}
	if cp := w.checkpoint("ado", "repo:"+w.svc.ID, collect.StreamPRs); !cp.HighWater.Equal(t1) {
		t.Fatalf("svc checkpoint after sync: %+v", cp)
	}
	// The first sync window starts at the backfill cutoff minus the overlap.
	wantFrom := jira.FormatJQLTime(t0.Add(-24*time.Hour), w.jira.tz)
	seen := false
	for _, q := range w.jira.lastJQL {
		if strings.Contains(q, `updated >= "`+wantFrom+`"`) {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("sync window must start at cutoff − overlap (%s)", wantFrom)
	}
	// New scopes get their own inception backfill instead of starting at the weekly checkpoint.
	if n := w.count(`SELECT count(*) FROM pull_request p JOIN repo r ON r.id = p.repo_id WHERE r.name = 'newrepo'`); n != 1 {
		t.Fatalf("old PR of the newly discovered repository: %d", n)
	}
	if cp := w.checkpoint("ado", "repo:"+newRepo.ID, collect.StreamPRs); cp == nil || !cp.BackfillCutoff.Equal(t1) {
		t.Fatalf("new repository checkpoint: %+v", cp)
	}
	if n := w.count(`SELECT count(*) FROM jira_issue WHERE key = 'CCC-1' AND is_bug`); n != 1 {
		t.Fatal("older bug of the newly accessible project was not backfilled")
	}
	if n := w.count(`SELECT count(*) FROM jira_project WHERE key = 'CCC' AND backfill_cutoff IS NOT NULL`); n != 1 {
		t.Fatal("newly accessible project must be marked backfilled")
	}
	if n := w.count(`SELECT count(*) FROM jira_issue WHERE is_bug`); n != 6 {
		t.Fatalf("bugs after sync: %d, want 6 (no gaps or duplicates after the cursor replay)", n)
	}
	// Late review activity on the old PR was picked up by the rolling re-fetch.
	if n := w.count(`SELECT count(*) FROM pr_comment c JOIN pull_request p ON p.id = c.pull_request_id WHERE p.pr_number = 1 AND c.comment_type = 'text'`); n != 5 {
		t.Fatalf("PR 1 comments after the late reply: %d, want 5", n)
	}
	// Incremental git: only the new commit was added; the PR built on it is measured.
	if n := w.count(`SELECT count(*) FROM commit_ref cr JOIN repo r ON r.id = cr.repo_id WHERE r.name = 'svc' AND cr.removed_at IS NULL`); n != 8 {
		t.Fatalf("svc default-ref commits after sync: %d", n)
	}
	d = w.dataset()
	if !d.Cutoff.Equal(t1) {
		t.Fatalf("metric cutoff after sync: %s", d.Cutoff)
	}
	iv = d.Initiatives(d.FullFilter())
	teamRaw = map[string]int{}
	for _, tr := range iv.Teams {
		teamRaw[tr.Key] = tr.Bugs.Raw
	}
	// AAA-1 moved from M1 to M2: T1 = {AAA-2, AAA-5}; T2 = {AAA-1, AAA-2, CCC-1}; the site still counts every bug once.
	if teamRaw["T1"] != 2 || teamRaw["T2"] != 3 || iv.Site.Raw != 6 {
		t.Fatalf("after the module change: %+v site=%d", teamRaw, iv.Site.Raw)
	}
	// The late comment counts in January (the PR's opening month); its author had already voted on that PR, so
	// the number of reviewer–PR participations is unchanged while comments grow from 2 to 3.
	jan, _ := d.NewFilter("2026-01", "2026-01", nil)
	if a := d.Aggregate(d.OrgScope(), jan); a.Participations != 3 || a.Comments != 3 {
		t.Fatalf("January participation after the late comment: participations=%d comments=%d", a.Participations, a.Comments)
	}

	// ================================================================ 4. one source fails, the others progress
	w.jira.down = true
	w.svc.PRs = append(w.svc.PRs, &mPR{ID: 5, Status: "active", Created: at(3, 10, 10), Target: "refs/heads/main", Creator: "dev1",
		Iters: []mIter{{ID: 1, At: at(3, 10, 10), Src: guidSHA("pr5s")}}})
	sum = w.run(app.RunOptions{Mode: orchestrator.ModeSync, Cutoff: t2})
	if sum.Status != orchestrator.StatusPartial || app.ExitCode(sum, nil) != app.ExitPartial {
		t.Fatalf("a failed source must yield a PARTIAL run and a non-zero exit status: %+v (exit %d)", sum, app.ExitCode(sum, nil))
	}
	if cp := w.checkpoint("ado", "repo:"+w.svc.ID, collect.StreamPRs); !cp.HighWater.Equal(t2) {
		t.Fatalf("healthy source must advance independently: %+v", cp)
	}
	if cp := w.checkpoint("jira", "site-bugs", collect.StreamIssues); !cp.HighWater.Equal(t1) {
		t.Fatalf("failed source must keep its last successful checkpoint: %+v", cp)
	}
	var covStatus string
	w.st.Pool.QueryRow(w.ctx, `SELECT status FROM coverage WHERE source = 'jira' AND scope_key = 'site' AND stream = 'projects'`).Scan(&covStatus)
	if covStatus != "FAILED" {
		t.Fatalf("failed source coverage: %q (must be reported as failed, not as empty)", covStatus)
	}
	if n := w.count(`SELECT count(*) FROM jira_issue WHERE is_bug AND in_scope`); n != 6 {
		t.Fatalf("an outage must not be read as zero bugs: %d", n)
	}
	if d = w.dataset(); !d.Cutoff.Equal(t2) || len(d.Bugs) != 6 {
		t.Fatalf("metrics after a partial run: cutoff=%s bugs=%d", d.Cutoff, len(d.Bugs))
	}

	// ================================================================ 5. recovery: retry from the last SUCCESSFUL cutoff, plus reconciliation
	w.jira.down = false
	w.jira.issues[2].Deleted = true                                         // AAA-3 deleted at the source
	w.jira.issues[1].Type, w.jira.issues[1].Updated = "Story", at(3, 9, 10) // AAA-2 is no longer a bug
	w.jira.lastJQL = nil
	sum = w.run(app.RunOptions{Mode: orchestrator.ModeSync, Cutoff: t3, Reconcile: true})
	if sum.Status != orchestrator.StatusCompleted {
		t.Fatalf("recovery sync: %+v", sum)
	}
	wantFrom = jira.FormatJQLTime(t1.Add(-24*time.Hour), w.jira.tz)
	seen = false
	for _, q := range w.jira.lastJQL {
		if strings.Contains(q, `updated >= "`+wantFrom+`"`) {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("after a failed run the window must restart at the last successful cutoff − overlap (%s)", wantFrom)
	}
	if cp := w.checkpoint("jira", "site-bugs", collect.StreamIssues); !cp.HighWater.Equal(t3) || cp.LastReconciledAt == nil {
		t.Fatalf("jira checkpoint after recovery: %+v", cp)
	}
	var note string
	w.st.Pool.QueryRow(w.ctx, `SELECT scope_note FROM jira_issue WHERE key = 'AAA-3' AND NOT in_scope`).Scan(&note)
	if !strings.Contains(note, "deleted or no longer accessible") {
		t.Fatalf("deletion must be detected by reconciliation: %q", note)
	}
	w.st.Pool.QueryRow(w.ctx, `SELECT scope_note FROM jira_issue WHERE key = 'AAA-2' AND NOT in_scope`).Scan(&note)
	if !strings.Contains(note, "issue type changed to Story") {
		t.Fatalf("issue type change must be recorded: %q", note)
	}
	if d = w.dataset(); len(d.Bugs) != 4 {
		t.Fatalf("bugs in metrics after reconciliation: %d, want 4", len(d.Bugs))
	}
	// ADO reconciliation re-listed everything but did not re-fetch unchanged old review history.
	if n := w.ado.calls["iterations:50"]; n != 1 {
		t.Fatalf("unchanged old PR detail re-fetched during reconcile (%d fetches)", n)
	}
}

func TestInterruptedBackfillResumesWithOriginalCutoff(t *testing.T) {
	w := newWorld(t)
	// The JIRA source is down for the first attempt: the run ends PARTIAL and stays resumable.
	w.jira.down = true
	sum := w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, Cutoff: t0})
	if sum.Status != orchestrator.StatusPartial {
		t.Fatalf("first attempt: %+v", sum)
	}
	if cp := w.checkpoint("jira", "site-bugs", collect.StreamIssues); cp != nil {
		t.Fatalf("incomplete scope must not be handed over to incremental sync: %+v", cp)
	}
	prsFetched := w.ado.calls["iterations:1"]
	// A second backfill without --resume is refused while one is unfinished.
	if _, err := app.RunWith(w.ctx, w.engine(), w.cfg, w.deps, app.RunOptions{Mode: orchestrator.ModeBackfill, Cutoff: t1}); err == nil ||
		!strings.Contains(err.Error(), "--resume") {
		t.Fatalf("starting over an unfinished backfill must be refused with guidance, got %v", err)
	}
	w.jira.down = false
	sum = w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, Resume: true})
	if sum.Status != orchestrator.StatusCompleted || !sum.Run.Cutoff.Equal(t0) {
		t.Fatalf("resume: %+v cutoff=%s (the original cutoff must be reused)", sum, sum.Run.Cutoff)
	}
	if w.ado.calls["iterations:1"] != prsFetched {
		t.Fatal("completed work units were executed again on resume")
	}
	if cp := w.checkpoint("jira", "site-bugs", collect.StreamIssues); cp == nil || !cp.HighWater.Equal(t0) {
		t.Fatalf("handover after resume: %+v", cp)
	}
	if n := w.count(`SELECT count(*) FROM jira_issue WHERE is_bug`); n != 4 {
		t.Fatalf("bugs after resume: %d", n)
	}
	if _, err := app.RunWith(w.ctx, w.engine(), w.cfg, w.deps, app.RunOptions{Mode: orchestrator.ModeBackfill, Resume: true}); !errors.Is(err, app.ErrNothingToResume) {
		t.Fatalf("want ErrNothingToResume, got %v", err)
	}
}

func TestConcurrentRunIsRefused(t *testing.T) {
	w := newWorld(t)
	eng := w.engine()
	held, err := eng.StartRun(w.ctx, orchestrator.RunSpec{Mode: orchestrator.ModeSync, Cutoff: t0, ConfigHash: "x", LockKeys: collect.LockKeys([]string{collect.SrcJira})})
	if err != nil {
		t.Fatal(err)
	}
	_ = held
	_, err = app.RunWith(w.ctx, w.engine(), w.cfg, w.deps, app.RunOptions{Mode: orchestrator.ModeSync, Cutoff: t0})
	if !errors.Is(err, orchestrator.ErrLocked) {
		t.Fatalf("overlapping run on the same source must be refused, got %v", err)
	}
	// A run restricted to another source is independent.
	sum, err := app.RunWith(w.ctx, w.engine(), w.cfg, w.deps, app.RunOptions{Mode: orchestrator.ModeSync, Cutoff: t0, Sources: []string{collect.SrcGraph}})
	if err != nil || sum.Status != orchestrator.StatusCompleted {
		t.Fatalf("independent source: %v %+v", err, sum)
	}
}

func TestSeedIssueAndCustomSearchScopes(t *testing.T) {
	w := newWorld(t)
	site := w.cfg.Jira.SiteURL
	w.cfg.Jira.BugScopes = []config.JiraScope{{Name: "custom", URL: site + "/issues/?jql=" + url.QueryEscape("project = 200 AND issuetype = Bug")}}
	w.cfg.Jira.SeedIssueURLs = []string{site + "/browse/AAA-2"}
	sum := w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, Cutoff: t0, Sources: []string{collect.SrcJira}})
	if sum.Status != orchestrator.StatusCompleted {
		t.Fatalf("%+v", sum)
	}
	// The custom search returned project BBB's bug; the seed resolved project AAA (id 100) and collected all its bugs.
	if n := w.count(`SELECT count(*) FROM jira_issue WHERE is_bug AND 'custom' = ANY(scopes)`); n != 1 {
		t.Fatalf("custom search scope: %d", n)
	}
	if n := w.count(`SELECT count(*) FROM jira_issue WHERE is_bug AND 'project-100' = ANY(scopes)`); n != 3 {
		t.Fatalf("seeded project scope: %d", n)
	}
	if w.checkpoint("jira", "project-100", collect.StreamIssues) == nil || w.checkpoint("jira", "custom", collect.StreamIssues) == nil {
		t.Fatal("each configured scope needs its own checkpoint")
	}
	// An unsupported or foreign seed URL is rejected with an actionable message and nothing is sent to that host.
	w2 := newWorld(t)
	w2.cfg.Jira.SeedIssueURLs = []string{"https://evil.example.test/browse/AAA-2"}
	s2, err := app.RunWith(w2.ctx, w2.engine(), w2.cfg, w2.deps, app.RunOptions{Mode: orchestrator.ModeBackfill, Cutoff: t0, Sources: []string{collect.SrcJira}})
	if err != nil {
		t.Fatal(err)
	}
	if s2.Status == orchestrator.StatusCompleted || len(s2.Failures) == 0 || !strings.Contains(s2.Failures[0].Error, "seed_issue_urls") {
		t.Fatalf("foreign seed URL: %+v", s2)
	}
	if s2.Failures[0].Attempts < 3 {
		// permanent configuration errors are not retried
		if n := w2.count(`SELECT attempts FROM work_unit WHERE kind = 'jira.discover'`); n != 3 {
			t.Fatalf("permanent error must exhaust attempts immediately: %d", n)
		}
	}
}

func TestDryRunPlanWritesNothing(t *testing.T) {
	w := newWorld(t)
	before := w.count(`SELECT (SELECT count(*) FROM sync_run) + (SELECT count(*) FROM work_unit) + (SELECT count(*) FROM repo) + (SELECT count(*) FROM raw_payload)`)
	rep, err := w.deps.DryRun(w.ctx, orchestrator.ModeBackfill, nil, t0)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	rep.Print(&b)
	out := b.String()
	for _, want := range []string{"DRY RUN", "3 repositories", "inception backfill", "site-bugs", "≈ 4 issues", "qa", "nothing was written"} {
		if !strings.Contains(out, want) {
			t.Fatalf("plan output lacks %q:\n%s", want, out)
		}
	}
	if after := w.count(`SELECT (SELECT count(*) FROM sync_run) + (SELECT count(*) FROM work_unit) + (SELECT count(*) FROM repo) + (SELECT count(*) FROM raw_payload)`); after != before {
		t.Fatal("the dry run wrote to the database")
	}
	if w.ado.calls["MUTATION"] != 0 || w.jira.mutations != 0 || rep.Requests > 10 {
		t.Fatalf("plan must be bounded and read-only (requests=%d)", rep.Requests)
	}
}

// Resuming an OLD unfinished run after a newer run has published must not move the reporting cutoff or the
// coverage freshness backwards; an explicit repair window must not make stale data look fresh.
func TestOldRunsAndRepairWindowsDoNotChangeFreshness(t *testing.T) {
	w := newWorld(t)
	w.jira.down = true
	if s := w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, Cutoff: t0}); s.Status != orchestrator.StatusPartial {
		t.Fatalf("%+v", s)
	}
	w.jira.down = false
	if s := w.run(app.RunOptions{Mode: orchestrator.ModeSync, Cutoff: t1}); s.Status != orchestrator.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	if d := w.dataset(); !d.Cutoff.Equal(t1) {
		t.Fatalf("published cutoff after the sync: %s", d.Cutoff)
	}
	through := func(source, stream string) time.Time {
		t.Helper()
		var at time.Time
		if err := w.st.Pool.QueryRow(w.ctx, `SELECT min(data_through) FROM coverage WHERE source = $1 AND stream = $2 AND data_through IS NOT NULL`, source, stream).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	// The operator now finishes the old backfill (cutoff t0).
	s := w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, Resume: true})
	if s.Status != orchestrator.StatusCompleted || !s.Run.Cutoff.Equal(t0) {
		t.Fatalf("resume: %+v", s)
	}
	if d := w.dataset(); !d.Cutoff.Equal(t1) {
		t.Fatalf("resuming an older run moved the published cutoff back to %s", d.Cutoff)
	}
	if at := through("ado", collect.StreamPRs); !at.Equal(t1) {
		t.Fatalf("coverage data-through moved backwards to %s", at)
	}
	if cp := w.checkpoint("jira", "site-bugs", collect.StreamIssues); !cp.HighWater.Equal(t1) {
		t.Fatalf("checkpoint moved backwards: %+v", cp)
	}
	// A repair of an old window, run much later: nothing becomes "fresh".
	from, to := at(1, 1, 0), at(1, 15, 0)
	s = w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, From: &from, To: &to, Cutoff: t3})
	if s.Status != orchestrator.StatusCompleted {
		t.Fatalf("repair: %+v", s)
	}
	if d := w.dataset(); !d.Cutoff.Equal(t1) {
		t.Fatalf("a repair window moved the reporting cutoff to %s", d.Cutoff)
	}
	for _, sc := range [][2]string{{"ado", collect.StreamPRs}, {"jira", collect.StreamIssues}, {"jira", collect.StreamTests}} {
		if at := through(sc[0], sc[1]); !at.Equal(t1) {
			t.Fatalf("%s/%s data-through after a repair window: %s, want %s", sc[0], sc[1], at, t1)
		}
	}
}

// Overlapping scopes, a search copied with ORDER BY, a vanished seed, and a skipped configured source.
func TestScopeEdgeCases(t *testing.T) {
	w := newWorld(t)
	site := w.cfg.Jira.SiteURL
	w.cfg.Jira.BugScopes = []config.JiraScope{{Name: "site-bugs", URL: site + "/issues/?jql=" + url.QueryEscape("issuetype = Bug ORDER BY created DESC")}}
	w.cfg.Jira.AdditionalProjectKeys = []string{"AAA"}
	w.cfg.Jira.SeedIssueURLs = []string{site + "/browse/AAA-999"} // deleted since it was configured
	if s := w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, Cutoff: t0, Sources: []string{collect.SrcJira}}); s.Status != orchestrator.StatusCompleted {
		t.Fatalf("a vanished seed must not stop the other scopes: %+v", s)
	}
	for _, q := range w.jira.lastJQL {
		if strings.Contains(q, "DESC") || strings.Count(q, "ORDER BY") > 1 {
			t.Fatalf("configured ORDER BY must be stripped before wrapping: %q", q)
		}
	}
	if n := w.count(`SELECT count(*) FROM coverage WHERE source = 'jira' AND scope_key = 'seed:AAA-999' AND status = 'INACCESSIBLE'`); n != 1 {
		t.Fatal("the vanished seed must be reported as an inaccessible scope")
	}
	if n := w.count(`SELECT count(*) FROM jira_issue WHERE is_bug AND in_scope`); n != 4 {
		t.Fatalf("bugs: %d", n)
	}
	// AAA-1 moves to project BBB (still a bug). The project scope loses it; the site scope keeps it.
	w.jira.issues[0].Project, w.jira.issues[0].Updated = "200", at(3, 5, 10)
	if s := w.run(app.RunOptions{Mode: orchestrator.ModeSync, Cutoff: t1, Sources: []string{collect.SrcJira}, Reconcile: true}); s.Status != orchestrator.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	var inScope bool
	var scopes []string
	var project string
	if err := w.st.Pool.QueryRow(w.ctx, `SELECT in_scope, scopes, project_id FROM jira_issue WHERE issue_id = '1001'`).Scan(&inScope, &scopes, &project); err != nil {
		t.Fatal(err)
	}
	if !inScope || len(scopes) != 1 || scopes[0] != "site-bugs" || project != "200" {
		t.Fatalf("moved bug: in_scope=%v scopes=%v project=%s (must stay in the site scope under its new project)", inScope, scopes, project)
	}
	if d := w.dataset(); len(d.Bugs) != 4 {
		t.Fatalf("a bug that moved projects must still be counted once: %d bugs", len(d.Bugs))
	}
	// A configured source without credentials is a skipped source, not a clean run.
	w.deps.Jira = nil
	w.deps.Unavailable[collect.SrcJira] = "environment variable JIRA_API_TOKEN (jira.token_env) is not set in this shell"
	skipped := w.deps.ConfiguredButUnavailable(nil)
	if len(skipped) != 1 || !strings.Contains(skipped[collect.SrcJira], "JIRA_API_TOKEN") {
		t.Fatalf("skipped configured sources: %+v", skipped)
	}
	if len(w.deps.ConfiguredButUnavailable([]string{collect.SrcADO})) != 0 {
		t.Fatal("a source that was not requested is not a skipped source")
	}
}

// A scope that is no longer collected keeps its checkpoint but is retired (and so no longer judged for freshness),
// and comes back live when it is collected again. A clone that a run did not refresh keeps its previous
// "data through" instead of being reported as current.
func TestRetiredScopesAndUnrefreshedClone(t *testing.T) {
	w := newWorld(t)
	if s := w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, Cutoff: t0}); s.Status != orchestrator.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	retired := func() []string {
		t.Helper()
		rows, err := w.st.Pool.Query(w.ctx, `SELECT source || '/' || scope_key FROM checkpoint WHERE retired_at IS NOT NULL ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	gitCoverage := func() (status, detail string, through time.Time) {
		t.Helper()
		if err := w.st.Pool.QueryRow(w.ctx, `SELECT status, detail, data_through FROM coverage WHERE source = 'ado' AND scope_key = $1 AND stream = $2`,
			"repo:"+w.svc.ID, collect.StreamGit).Scan(&status, &detail, &through); err != nil {
			t.Fatal(err)
		}
		return
	}
	if r := retired(); len(r) != 0 {
		t.Fatalf("retired after the backfill: %v", r)
	}
	if _, _, through := gitCoverage(); !through.Equal(t0) {
		t.Fatalf("commit coverage after the backfill: %s", through)
	}

	// The operator excludes a repository and switches the QA inventory off; the review history of one PR of the
	// other repository cannot be fetched, so that repository's Git step never runs in this sync.
	w.cfg.ADO.RepositoryExclude = []string{"ui"}
	w.cfg.QA.Enabled = false
	w.svc.PRs[0].Threads[0].UpdatedAt = at(3, 4, 9)
	w.ado.failThreads[1] = 1 << 20
	if s := w.run(app.RunOptions{Mode: orchestrator.ModeSync, Cutoff: t1}); s.Status != orchestrator.StatusPartial {
		t.Fatalf("%+v", s)
	}
	want := []string{"ado/repo:" + w.ui.ID, "jira/qa"}
	if r := retired(); !slices.Equal(r, want) {
		t.Fatalf("retired scopes: %v, want %v", r, want)
	}
	if cp := w.checkpoint("ado", "repo:"+w.ui.ID, collect.StreamPRs); cp == nil || !cp.HighWater.Equal(t0) {
		t.Fatalf("a retired checkpoint keeps its high-water mark: %+v", cp)
	}
	if cp := w.checkpoint("ado", "repo:"+w.svc.ID, collect.StreamPRs); !cp.HighWater.Equal(t0) {
		t.Fatalf("the failed repository must keep its checkpoint: %+v", cp)
	}
	status, detail, through := gitCoverage()
	if !through.Equal(t0) || status != "PARTIAL" || !strings.Contains(detail, "clone not refreshed in this run") {
		t.Fatalf("commit coverage of a repository whose Git step did not run: %s %q through %s (want PARTIAL, through %s)", status, detail, through, t0)
	}
	// Live checkpoints only: the failed repository is behind, the retired ones are not counted.
	var oldest time.Time
	var live int
	if err := w.st.Pool.QueryRow(w.ctx, `SELECT min(high_water), count(*) FROM checkpoint WHERE retired_at IS NULL`).Scan(&oldest, &live); err != nil {
		t.Fatal(err)
	}
	if !oldest.Equal(t0) || live == 0 {
		t.Fatalf("oldest live checkpoint: %s over %d", oldest, live)
	}

	// Everything comes back: the scopes are collected again from their old marks and are live again.
	w.cfg.ADO.RepositoryExclude = nil
	w.cfg.QA.Enabled = true
	w.ado.failThreads[1] = 0
	if s := w.run(app.RunOptions{Mode: orchestrator.ModeSync, Cutoff: t2}); s.Status != orchestrator.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	if r := retired(); len(r) != 0 {
		t.Fatalf("still retired after the scopes returned: %v", r)
	}
	for _, sc := range [][3]string{{"ado", "repo:" + w.ui.ID, collect.StreamPRs}, {"ado", "repo:" + w.svc.ID, collect.StreamPRs}, {"jira", "qa", collect.StreamTests}} {
		if cp := w.checkpoint(sc[0], sc[1], sc[2]); cp == nil || !cp.HighWater.Equal(t2) {
			t.Fatalf("%s/%s after the return: %+v", sc[0], sc[1], cp)
		}
	}
	if status, _, through := gitCoverage(); !through.Equal(t2) || status != "OK" {
		t.Fatalf("commit coverage after a completed Git step: %s through %s", status, through)
	}
}

// organisation.forced_members attaches someone outside the root's tree (with their reports) under a chosen manager;
// organisation.hidden_display_names leaves an account out of the tree and out of metric attribution.
func TestForcedMemberAndHiddenAccount(t *testing.T) {
	w := newWorld(t)
	w.graph.add("ext", "Ext Outsider", "Lead", "")         // not under the root
	w.graph.add("extdev", "Ext Report", "Engineer", "ext") // their report
	w.graph.add("ext2", "Ext Orphan", "Lead", "")          // forced under a manager who does not exist
	w.cfg.Organisation.ForcedMembers = []config.ForcedMember{
		{Person: "ext@example.test", Manager: "mgr@example.test"},
		{Person: "ext2@example.test", Manager: "nobody@example.test"},
		{Person: "dev1@example.test", Manager: "evp@example.test"}, // already in the tree: stays under the real manager
	}
	w.cfg.Organisation.HiddenDisplayNames = []string{"Person qa1"}
	metrics.SetHiddenDisplayNames(w.cfg.Organisation.HiddenDisplayNames)
	t.Cleanup(func() { metrics.SetHiddenDisplayNames(nil) })

	if s := w.run(app.RunOptions{Mode: orchestrator.ModeBackfill, Cutoff: t0}); s.Status != orchestrator.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	type mem struct {
		manager string
		depth   int
	}
	members := map[string]mem{}
	rows, err := w.st.Pool.Query(w.ctx, `SELECT p.display_name, coalesce(mp.display_name, ''), m.depth FROM org_member m
		JOIN person p ON p.id = m.person_id LEFT JOIN person mp ON mp.id = m.manager_person_id
		WHERE m.snapshot_id = (SELECT max(id) FROM org_snapshot)`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name, manager string
		var depth int
		if err := rows.Scan(&name, &manager, &depth); err != nil {
			t.Fatal(err)
		}
		members[name] = mem{manager, depth}
	}
	rows.Close()
	if got := members["Ext Outsider"]; got != (mem{"Morgan Manager", 2}) {
		t.Fatalf("forced member: %+v, want under the configured manager at depth 2", got)
	}
	if got := members["Ext Report"]; got != (mem{"Ext Outsider", 3}) {
		t.Fatalf("forced member's report: %+v, want under the forced member at depth 3", got)
	}
	if got := members["Ext Orphan"]; got != (mem{"Eve Root", 1}) {
		t.Fatalf("forced member with an unknown manager: %+v, want under the root at depth 1", got)
	}
	if got := members["Person dev1"]; got != (mem{"Morgan Manager", 2}) {
		t.Fatalf("a forced member already in the tree must stay under their real manager: %+v", got)
	}

	d := w.dataset()
	names := map[string]bool{}
	for _, n := range d.People {
		names[n.Name] = true
	}
	if !names["Ext Outsider"] || !names["Ext Report"] || !names["Ext Orphan"] || names["Person qa1"] {
		t.Fatalf("dashboard tree: forced %v/%v, hidden still present %v", names["Ext Outsider"], names["Ext Report"], names["Person qa1"])
	}
	if n := w.count(`SELECT count(*) FROM m_actor a JOIN person p ON p.id = a.person_id
		WHERE a.run_id = (SELECT id FROM metric_run WHERE status = 'PUBLISHED') AND p.display_name = 'Person qa1'`); n != 0 {
		t.Fatalf("hidden account still attributed in %d actor rows", n)
	}
}
