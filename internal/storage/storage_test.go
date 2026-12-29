package storage_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/config"
	"ee-analytics/internal/storage"
	"ee-analytics/internal/testdb"
)

var (
	older = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	newer = time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
)

func scalar[T any](t *testing.T, st *storage.Store, q string, args ...any) T {
	t.Helper()
	var v T
	if err := st.Pool.QueryRow(context.Background(), q, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return v
}

// During a parallel backfill and sync an older observation may arrive after a newer one. It must never
// overwrite the newer entity state.
func TestStaleObservationCannotOverwriteNewerState(t *testing.T) {
	st := testdb.New(t)
	ctx := context.Background()
	var repoID int64
	tx := func(fn func(tx pgx.Tx) error) {
		t.Helper()
		if err := st.Tx(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}

	// repository
	tx(func(tx pgx.Tx) error {
		var err error
		repoID, err = storage.UpsertRepo(ctx, tx, storage.Repo{Org: "o", ProjectID: "p", ProjectName: "P", ADORepoID: "r1", Name: "new-name",
			DefaultRef: "refs/heads/main", Status: "ACTIVE"}, newer)
		return err
	})
	tx(func(tx pgx.Tx) error {
		id, err := storage.UpsertRepo(ctx, tx, storage.Repo{Org: "o", ProjectID: "p", ProjectName: "P", ADORepoID: "r1", Name: "old-name",
			DefaultRef: "refs/heads/master", Status: "DISABLED"}, older)
		if id != repoID {
			t.Fatalf("stale upsert must still resolve the row id: %d vs %d", id, repoID)
		}
		return err
	})
	if name := scalar[string](t, st, `SELECT name || '/' || default_ref || '/' || status FROM repo WHERE id = $1`, repoID); name != "new-name/refs/heads/main/ACTIVE" {
		t.Fatalf("repository regressed to %s", name)
	}
	if n := scalar[int](t, st, `SELECT count(*) FROM repo_default_ref WHERE repo_id = $1`, repoID); n != 1 {
		t.Fatalf("stale observation changed the default ref history (%d rows)", n)
	}

	// pull request metadata and review detail
	closed := newer.Add(-time.Hour)
	var prID int64
	tx(func(tx pgx.Tx) error {
		var err error
		var applied bool
		prID, applied, err = storage.UpsertPullRequest(ctx, tx, storage.PullRequest{RepoID: repoID, Number: 7, Status: "completed", CreatedAt: older,
			ClosedAt: &closed, TargetRef: "refs/heads/main", LastMergeCommitSHA: "abc"}, newer, storage.DetailDue{})
		if !applied {
			t.Fatal("first observation must apply")
		}
		return err
	})
	tx(func(tx pgx.Tx) error {
		id, applied, err := storage.UpsertPullRequest(ctx, tx, storage.PullRequest{RepoID: repoID, Number: 7, Status: "active", CreatedAt: older,
			TargetRef: "refs/heads/main"}, older, storage.DetailDue{Run: 99})
		if applied || id != prID {
			t.Fatalf("stale PR observation applied=%v id=%d", applied, id)
		}
		return err
	})
	if s := scalar[string](t, st, `SELECT status || '/' || last_merge_commit_sha FROM pull_request WHERE id = $1`, prID); s != "completed/abc" {
		t.Fatalf("pull request regressed to %s", s)
	}
	if due := scalar[int64](t, st, `SELECT detail_due_run FROM pull_request WHERE id = $1`, prID); due != 99 {
		t.Fatalf("a detail request carried by a stale observation is still honoured: %d", due)
	}
	thread := func(id int64) []storage.PRThread {
		return []storage.PRThread{{ID: id, PublishedAt: older, Comments: []storage.PRComment{{ID: 1, Type: "text", PublishedAt: older}}}}
	}
	tx(func(tx pgx.Tx) error {
		_, err := storage.SavePRDetail(ctx, tx, prID, []storage.PRIteration{{ID: 1, CreatedAt: older}, {ID: 2, CreatedAt: older}}, thread(200), newer)
		return err
	})
	tx(func(tx pgx.Tx) error {
		applied, err := storage.SavePRDetail(ctx, tx, prID, []storage.PRIteration{{ID: 1, CreatedAt: older}}, thread(100), older)
		if applied {
			t.Fatal("stale review history must not replace newer history")
		}
		return err
	})
	if n := scalar[int](t, st, `SELECT count(*) FROM pr_iteration WHERE pull_request_id = $1`, prID); n != 2 {
		t.Fatalf("iterations regressed: %d", n)
	}
	if id := scalar[int64](t, st, `SELECT thread_id FROM pr_thread WHERE pull_request_id = $1`, prID); id != 200 {
		t.Fatalf("threads regressed: %d", id)
	}
	// "history unavailable" never downgrades a complete history.
	if err := storage.MarkPRDetailUnavailable(ctx, st.Pool, prID, "404", newer.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if s := scalar[string](t, st, `SELECT detail_status FROM pull_request WHERE id = $1`, prID); s != "COMPLETE" {
		t.Fatalf("detail status downgraded to %s", s)
	}

	// JIRA issue: ordered by the source's updated time first
	issue := func(status string, updated time.Time, changes ...storage.JiraChange) storage.JiraIssue {
		return storage.JiraIssue{Site: "s", ID: "1", Key: "K-1", ProjectID: "10", IssueTypeName: "Bug", IsBug: true, StatusID: status,
			CreatedAt: older, UpdatedAt: updated, Labels: []string{"x"}, ModuleKnown: true, ModuleIDs: []string{"M1"}, HistoryStatus: "COMPLETE",
			Scope: "site", Changes: changes}
	}
	ch := storage.JiraChange{ChangelogID: "1", At: older, Field: "status", From: "1", To: "5"}
	tx(func(tx pgx.Tx) error {
		_, err := storage.SaveJiraIssue(ctx, tx, issue("5", newer, ch), newer)
		return err
	})
	tx(func(tx pgx.Tx) error {
		applied, err := storage.SaveJiraIssue(ctx, tx, issue("1", older), newer.Add(time.Hour)) // observed later, but an older source state
		if applied {
			t.Fatal("older source state must not overwrite a newer one")
		}
		return err
	})
	if s := scalar[string](t, st, `SELECT status_id FROM jira_issue WHERE issue_id = '1'`); s != "5" {
		t.Fatalf("issue regressed to status %s", s)
	}
	if n := scalar[int](t, st, `SELECT count(*) FROM jira_change WHERE issue_id = '1'`); n != 1 {
		t.Fatalf("issue history regressed: %d", n)
	}
	// A second scope returning the same issue is remembered without duplicating the issue.
	second := issue("5", newer, ch)
	second.Scope = "project-10"
	tx(func(tx pgx.Tx) error {
		_, err := storage.SaveJiraIssue(ctx, tx, second, newer.Add(2*time.Hour))
		return err
	})
	if n := scalar[int](t, st, `SELECT count(*) FROM jira_issue`); n != 1 {
		t.Fatalf("issue duplicated across scopes: %d", n)
	}
	if n := scalar[int](t, st, `SELECT cardinality(scopes) FROM jira_issue WHERE issue_id = '1'`); n != 2 {
		t.Fatalf("scopes: %d", n)
	}

	// Usable CI scan evidence is not replaced by a poorer later observation (artifact expired).
	n1 := 1
	tx(func(tx pgx.Tx) error {
		return storage.SaveCIScan(ctx, tx, storage.CIScan{Source: "v", RepoID: repoID, BuildID: 5, ScannedSHA: "s", ScanComplete: true,
			EvidenceStatus: "OK", FindingCount: &n1, Findings: []storage.CIScanFinding{{Fingerprint: "f", Severity: 4}}}, older)
	})
	tx(func(tx pgx.Tx) error {
		return storage.SaveCIScan(ctx, tx, storage.CIScan{Source: "v", RepoID: repoID, BuildID: 5, ScannedSHA: "s", EvidenceStatus: "EXPIRED"}, newer)
	})
	if s := scalar[string](t, st, `SELECT evidence_status FROM ci_scan WHERE build_id = 5`); s != "OK" {
		t.Fatalf("scan evidence downgraded to %s", s)
	}
	if n := scalar[int](t, st, `SELECT count(*) FROM ci_scan_finding`); n != 1 {
		t.Fatalf("scan findings lost: %d", n)
	}
}

func TestRawPayloadVersionsAndObservationCounters(t *testing.T) {
	st := testdb.New(t)
	ctx := context.Background()
	put := func(payload any, at time.Time) {
		t.Helper()
		if err := storage.PutRaw(ctx, st.Pool, storage.Raw{Source: "ado", EntityKind: "pull_request", EntityKey: "r/1", Endpoint: "e", SchemaVersion: 1,
			Payload: payload, ObservedAt: at, RunID: 0}); err != nil {
			t.Fatal(err)
		}
	}
	put(map[string]any{"status": "active", "votes": 1}, older)
	put(map[string]any{"votes": 1, "status": "active"}, newer) // same content, different key order
	if n := scalar[int](t, st, `SELECT count(*) FROM raw_payload`); n != 1 {
		t.Fatalf("identical payloads must be stored once: %d", n)
	}
	if n := scalar[int](t, st, `SELECT observations FROM raw_payload`); n != 2 {
		t.Fatalf("observation counter: %d", n)
	}
	put(map[string]any{"status": "completed", "votes": 1}, newer)
	if n := scalar[int](t, st, `SELECT count(*) FROM raw_payload`); n != 2 {
		t.Fatalf("a changed payload is a new version (history preserved): %d", n)
	}
	// Defence in depth: a credential-shaped value never reaches the raw layer.
	put(map[string]any{"note": "Authorization: Basic c2VjcmV0OnBhc3N3b3Jk"}, newer)
	if n := scalar[int](t, st, `SELECT count(*) FROM raw_payload WHERE payload::text LIKE '%c2VjcmV0%'`); n != 0 {
		t.Fatal("credential-shaped content stored in the raw layer")
	}
}

func TestMigrationsAreRepeatableAndTamperEvident(t *testing.T) {
	st := testdb.New(t)
	ctx := context.Background()
	applied, existing, err := st.Migrate(ctx)
	if err != nil || len(applied) != 0 || existing < 3 {
		t.Fatalf("second migrate must be a no-op: applied=%v existing=%d err=%v", applied, existing, err)
	}
	if p, err := st.PendingMigrations(ctx); err != nil || len(p) != 0 {
		t.Fatalf("pending: %v %v", p, err)
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE schema_migrations SET checksum = 'tampered' WHERE name = '0001_core.sql'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Migrate(ctx); err == nil || !strings.Contains(err.Error(), "modified after it was applied") {
		t.Fatalf("a changed migration must be reported, got %v", err)
	}
}

func findPG(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, pattern := range []string{"/Applications/Postgres.app/Contents/Versions/*/bin/", "/opt/homebrew/opt/postgresql@*/bin/",
		"/usr/local/opt/postgresql@*/bin/", "/usr/lib/postgresql/*/bin/"} {
		if m, _ := filepath.Glob(pattern + name); len(m) > 0 {
			return m[len(m)-1]
		}
	}
	return ""
}

// On a FRESH PostgreSQL instance bootstrap creates `engineering_excellence`, a repeated bootstrap keeps
// existing records, and the application connects with the documented default when no override is set.
func TestBootstrapOnFreshInstance(t *testing.T) {
	initdb, pgctl := findPG("initdb"), findPG("pg_ctl")
	if initdb == "" || pgctl == "" {
		t.Skip("initdb/pg_ctl not found: fresh-instance bootstrap NOT executed (install PostgreSQL binaries to run it)")
	}
	dir, err := os.MkdirTemp("/tmp", "eepg") // short path: unix socket paths are length-limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	u, _ := user.Current()
	if out, err := exec.Command(initdb, "-D", dir, "-U", u.Username, "--auth=trust", "-E", "UTF8", "--no-sync").CombinedOutput(); err != nil {
		t.Fatalf("initdb: %v\n%s", err, out)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	opts := fmt.Sprintf("-p %d -c listen_addresses=127.0.0.1 -c unix_socket_directories=%s -c fsync=off", port, dir)
	if out, err := exec.Command(pgctl, "-D", dir, "-o", opts, "-l", filepath.Join(dir, "log"), "-w", "start").CombinedOutput(); err != nil {
		t.Fatalf("pg_ctl start: %v\n%s", err, out)
	}
	t.Cleanup(func() { exec.Command(pgctl, "-D", dir, "-m", "immediate", "stop").Run() })

	ctx := context.Background()
	// The documented default, pointed at the throw-away instance only by its port.
	dsn := strings.Replace(config.DefaultDatabaseURL, ":5432/", fmt.Sprintf(":%d/", port), 1)
	if !strings.HasSuffix(dsn, "/engineering_excellence") {
		t.Fatalf("documented default database name changed: %s", config.DefaultDatabaseURL)
	}
	st, res, err := storage.Bootstrap(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if !res.CreatedDatabase || res.Database != "engineering_excellence" || len(res.Applied) < 3 || res.Existing != 0 {
		t.Fatalf("fresh bootstrap: %+v", res)
	}
	if _, err := st.Pool.Exec(ctx, `INSERT INTO audit_log (actor, action, subject) VALUES ('test','keep','me')`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	// Repeated setup: database reused, nothing re-applied, records preserved.
	st, res, err = storage.Bootstrap(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if res.CreatedDatabase || len(res.Applied) != 0 || res.Existing < 3 {
		t.Fatalf("repeated bootstrap must reuse the database: %+v", res)
	}
	if n := scalar[int](t, st, `SELECT count(*) FROM audit_log WHERE action = 'keep'`); n != 1 {
		t.Fatalf("existing records lost by a repeated bootstrap: %d", n)
	}
	// The application default (no override) is the documented loopback URL; the override wins only when set.
	cfg := config.Default()
	t.Setenv("ENGINEERING_EXCELLENCE_DATABASE_URL", "")
	if got, origin := cfg.DatabaseURL(); got != config.DefaultDatabaseURL || origin != "config" {
		t.Fatalf("default connection: %s (%s)", got, origin)
	}
	t.Setenv("ENGINEERING_EXCELLENCE_DATABASE_URL", dsn)
	got, origin := cfg.DatabaseURL()
	if got != dsn || origin != "env:ENGINEERING_EXCELLENCE_DATABASE_URL" {
		t.Fatalf("override: %s (%s)", got, origin)
	}
	open, err := storage.Open(ctx, got)
	if err != nil {
		t.Fatalf("the application must connect with the resolved URL: %v", err)
	}
	open.Close()
}

// An EMPTY listing must flag everything as no longer listed (a nil slice must not turn the comparison into NULL),
// and an issue that leaves one scope stays in scope while another scope still returns it.
func TestEmptyListingsAndPerScopeRemoval(t *testing.T) {
	st := testdb.New(t)
	ctx := context.Background()
	tx := func(fn func(tx pgx.Tx) error) {
		t.Helper()
		if err := st.Tx(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}
	tx(func(tx pgx.Tx) error {
		if _, err := storage.UpsertRepo(ctx, tx, storage.Repo{Org: "o", ProjectID: "p", ProjectName: "P", ADORepoID: "r1", Name: "one",
			DefaultRef: "refs/heads/main", Status: "ACTIVE"}, older); err != nil {
			return err
		}
		_, err := storage.SaveJiraProjects(ctx, tx, "s", []storage.JiraProject{{ID: "10", Key: "AAA"}, {ID: "20", Key: "BBB"}}, older)
		return err
	})
	tx(func(tx pgx.Tx) error {
		n, err := storage.MarkReposNotListed(ctx, tx, "o", "P", nil, newer)
		if n != 1 {
			t.Fatalf("an empty repository listing must flag the repository (flagged %d)", n)
		}
		if err != nil {
			return err
		}
		_, err = storage.SaveJiraProjects(ctx, tx, "s", nil, newer)
		return err
	})
	if s := scalar[string](t, st, `SELECT status FROM repo WHERE ado_repo_id = 'r1'`); s != "INACCESSIBLE" {
		t.Fatalf("repo status %s: a vanished repository is inaccessible, not silently active", s)
	}
	if n := scalar[int](t, st, `SELECT count(*) FROM jira_project WHERE status = 'INACCESSIBLE'`); n != 2 {
		t.Fatalf("projects flagged inaccessible after an empty listing: %d", n)
	}
	// When visibility returns, the projects owe a backfill again.
	tx(func(tx pgx.Tx) error {
		owed, err := storage.SaveJiraProjects(ctx, tx, "s", []storage.JiraProject{{ID: "10", Key: "AAA"}}, newer.Add(time.Hour))
		if len(owed) != 1 || owed[0] != "10" {
			t.Fatalf("project that became visible again must owe a backfill: %v", owed)
		}
		return err
	})

	issue := func(scope string) storage.JiraIssue {
		return storage.JiraIssue{Site: "s", ID: "1", Key: "AAA-1", ProjectID: "10", IssueTypeName: "Bug", IsBug: true, StatusID: "1",
			CreatedAt: older, UpdatedAt: older, Labels: []string{}, HistoryStatus: "COMPLETE", Scope: scope}
	}
	tx(func(tx pgx.Tx) error {
		if _, err := storage.SaveJiraIssue(ctx, tx, issue("site-bugs"), older); err != nil {
			return err
		}
		_, err := storage.SaveJiraIssue(ctx, tx, issue("project-10"), older.Add(time.Minute))
		return err
	})
	// The bug moved to another project: it left the project scope but the site-wide search still returns it.
	if err := storage.MarkJiraIssueOutOfScope(ctx, st.Pool, "s", "1", "project-10", "no longer matched by the scope search", newer); err != nil {
		t.Fatal(err)
	}
	if ok := scalar[bool](t, st, `SELECT in_scope AND scopes = ARRAY['site-bugs'] AND scope_note = '' FROM jira_issue WHERE issue_id = '1'`); !ok {
		t.Fatal("an issue still returned by another scope must stay in scope")
	}
	if err := storage.MarkJiraIssueOutOfScope(ctx, st.Pool, "s", "1", "site-bugs", "issue type changed to Story", newer); err != nil {
		t.Fatal(err)
	}
	if ok := scalar[bool](t, st, `SELECT NOT in_scope AND scope_note = 'issue type changed to Story' FROM jira_issue WHERE issue_id = '1'`); !ok {
		t.Fatal("an issue that left its last scope is out of scope with the reason")
	}
	// Deleted at the source: gone for every scope at once.
	tx(func(tx pgx.Tx) error {
		_, err := storage.SaveJiraIssue(ctx, tx, issue("site-bugs"), newer.Add(time.Hour))
		return err
	})
	if err := storage.MarkJiraIssueOutOfScope(ctx, st.Pool, "s", "1", "", "deleted or no longer accessible (HTTP 404)", newer.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if ok := scalar[bool](t, st, `SELECT NOT in_scope AND cardinality(scopes) = 0 FROM jira_issue WHERE issue_id = '1'`); !ok {
		t.Fatal("deleted issue must be out of every scope")
	}
}
