package orchestrator_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/orchestrator"
	"ee-analytics/internal/storage"
	"ee-analytics/internal/testdb"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func fastSettings() orchestrator.Settings {
	return orchestrator.Settings{
		Workers: 4, Lease: 900 * time.Millisecond, MaxAttempts: 3,
		RetryBase: 20 * time.Millisecond, RetryMax: 80 * time.Millisecond, Poll: 20 * time.Millisecond, Grace: 300 * time.Millisecond,
	}
}

// The tests persist "output" into a scratch table so that duplicates and gaps are observable.
func scratch(t *testing.T, st *storage.Store) {
	t.Helper()
	if _, err := st.Pool.Exec(context.Background(), `CREATE TABLE t_out (k text PRIMARY KEY, n int NOT NULL DEFAULT 1)`); err != nil {
		t.Fatal(err)
	}
}

func writeOut(ctx context.Context, tx pgx.Tx, k string) error {
	_, err := tx.Exec(ctx, `INSERT INTO t_out (k) VALUES ($1) ON CONFLICT (k) DO UPDATE SET n = t_out.n + 1`, k)
	return err
}

func count(t *testing.T, st *storage.Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := st.Pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func unit(kind, scope string, order int) orchestrator.NewUnit {
	return orchestrator.NewUnit{Stage: kind, StageOrder: order, Kind: kind, Source: "test", Chain: "c:" + scope, ScopeKey: scope}
}

func start(t *testing.T, e *orchestrator.Engine, mode string, locks ...string) *orchestrator.Run {
	t.Helper()
	run, err := e.StartRun(context.Background(), orchestrator.RunSpec{
		Mode: mode, Cutoff: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), ConfigHash: "h", LockKeys: locks,
	})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func TestUnitsCompleteExactlyOnceAndSkipOnResume(t *testing.T) {
	st := testdb.New(t)
	scratch(t, st)
	e := orchestrator.New(st, quietLog(), fastSettings())
	var calls atomic.Int32
	e.Register("work", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		calls.Add(1)
		return uc.Complete(ctx, map[string]int{"items": 2}, func(tx pgx.Tx) error { return writeOut(ctx, tx, uc.Unit.ScopeKey) })
	})
	run := start(t, e, orchestrator.ModeBackfill, "source:test")
	var units []orchestrator.NewUnit
	for i := 0; i < 20; i++ {
		units = append(units, unit("work", fmt.Sprintf("s%02d", i), 10))
	}
	if _, err := e.Plan(context.Background(), run, units); err != nil {
		t.Fatal(err)
	}
	sum, err := e.Execute(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Status != orchestrator.StatusCompleted || sum.Completed != 20 || calls.Load() != 20 {
		t.Fatalf("summary %+v calls %d", sum, calls.Load())
	}
	if n := count(t, st, `SELECT count(*) FROM t_out WHERE n = 1`); n != 20 {
		t.Fatalf("outputs written exactly once: got %d", n)
	}
	// Re-planning the same units and executing again must not redo completed work.
	if ins, _ := e.Plan(context.Background(), run, units); ins != 0 {
		t.Fatalf("re-plan inserted %d units", ins)
	}
	if err := e.Resume(context.Background(), run, []string{"source:test"}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Execute(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 20 {
		t.Fatalf("completed units were re-executed: %d calls", calls.Load())
	}
	stages, err := e.Progress(context.Background(), run.ID)
	if err != nil || len(stages) != 1 || stages[0].Completed != 20 || stages[0].Items != 40 || stages[0].Status() != "done" {
		t.Fatalf("progress %+v err %v", stages, err)
	}
}

// A crash after the data was written but before the unit was acknowledged must roll both back,
// and the retry must leave exactly one copy of the output.
func TestCrashAfterPersistBeforeAckIsSafeToRetry(t *testing.T) {
	st := testdb.New(t)
	scratch(t, st)
	e := orchestrator.New(st, quietLog(), fastSettings())
	var crashed atomic.Bool
	e.SetAfterPersistHookForTest(func(u orchestrator.Unit) error {
		if u.ScopeKey == "victim" && crashed.CompareAndSwap(false, true) {
			return errors.New("simulated crash between persistence and acknowledgement")
		}
		return nil
	})
	e.Register("work", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		return uc.Complete(ctx, nil, func(tx pgx.Tx) error { return writeOut(ctx, tx, uc.Unit.ScopeKey) })
	})
	run := start(t, e, orchestrator.ModeBackfill)
	e.Plan(context.Background(), run, []orchestrator.NewUnit{unit("work", "victim", 10), unit("work", "other", 10)})
	sum, err := e.Execute(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	if !crashed.Load() || sum.Status != orchestrator.StatusCompleted {
		t.Fatalf("crashed=%v summary=%+v", crashed.Load(), sum)
	}
	if n := count(t, st, `SELECT n FROM t_out WHERE k = 'victim'`); n != 1 {
		t.Fatalf("victim output written %d times (want exactly 1: first attempt rolled back, retry committed)", n)
	}
	if a := count(t, st, `SELECT attempts FROM work_unit WHERE scope_key = 'victim'`); a != 2 {
		t.Fatalf("attempts = %d, want 2", a)
	}
}

// A worker that stalls past its lease loses the unit: another worker completes it, and the stale
// worker's late Complete is refused (fencing) without leaving a second copy.
func TestExpiredLeaseIsReclaimedAndStaleWorkerIsFenced(t *testing.T) {
	st := testdb.New(t)
	scratch(t, st)
	s := fastSettings()
	s.Lease = 300 * time.Millisecond
	// The hung process has a single worker: with a free worker its own loop could take the expired
	// unit back (which is legal, the first holder is fenced either way) and hang a second time, and
	// this test is about another process taking over.
	hung := s
	hung.Workers = 1
	slow := orchestrator.New(st, quietLog(), hung)
	fast := orchestrator.New(st, quietLog(), s)

	run := start(t, slow, orchestrator.ModeBackfill)
	slow.Plan(context.Background(), run, []orchestrator.NewUnit{unit("work", "x", 10)})

	staleResult := make(chan error, 1)
	release := make(chan struct{})
	slow.Register("work", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		// Simulate a hung process: ignore cancellation, stop heartbeating by blocking past the lease,
		// then try to commit with the old token.
		<-release
		err := uc.Complete(context.Background(), nil, func(tx pgx.Tx) error { return writeOut(context.Background(), tx, "x") })
		staleResult <- err
		return err
	})
	fast.Register("work", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		return uc.Complete(ctx, nil, func(tx pgx.Tx) error { return writeOut(ctx, tx, "x") })
	})

	go slow.Execute(context.Background(), run) //nolint:errcheck
	// Wait until the slow engine holds the unit, then kill its heartbeat by expiring the lease directly.
	deadline := time.Now().Add(5 * time.Second)
	for count(t, st, `SELECT count(*) FROM work_unit WHERE status = 'RUNNING'`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("unit never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The slow engine's own heartbeat is still ticking (only its handler hangs), so a single expiry
	// could be renewed before the other engine looks. A hung process would not renew: keep the first
	// holder's lease expired until somebody else has taken the unit. The token restricts this to the
	// first holder, so the lease of the engine that reclaims the unit is never touched.
	firstToken := count(t, st, `SELECT lease_token FROM work_unit WHERE scope_key = 'x'`)
	expire := func() {
		if _, err := st.Pool.Exec(context.Background(),
			`UPDATE work_unit SET lease_expires_at = now() - interval '1 second' WHERE status = 'RUNNING' AND lease_token = $1`, firstToken); err != nil {
			t.Fatal(err)
		}
	}
	expire()
	run2, err := fast.LoadRun(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The fast engine reclaims the abandoned lease and completes the unit.
	done := make(chan *orchestrator.Summary, 1)
	go func() {
		sum, _ := fast.Execute(context.Background(), run2)
		done <- sum
	}()
	deadline = time.Now().Add(5 * time.Second)
	for count(t, st, `SELECT count(*) FROM work_unit WHERE status = 'COMPLETED'`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("abandoned lease was not reclaimed")
		}
		expire()
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	if err := <-staleResult; !errors.Is(err, orchestrator.ErrLeaseLost) {
		t.Fatalf("stale worker commit must be fenced, got %v", err)
	}
	<-done
	if n := count(t, st, `SELECT n FROM t_out WHERE k = 'x'`); n != 1 {
		t.Fatalf("output written %d times, want 1", n)
	}
	if tok := count(t, st, `SELECT lease_token FROM work_unit WHERE scope_key = 'x'`); tok < 2 {
		t.Fatalf("lease token not bumped on reclaim: %d", tok)
	}
}

func TestRetryThenExhaustionAndIndependentChains(t *testing.T) {
	st := testdb.New(t)
	scratch(t, st)
	e := orchestrator.New(st, quietLog(), fastSettings())
	var flaky, bad, later atomic.Int32
	e.Register("fetch", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		switch uc.Unit.ScopeKey {
		case "flaky":
			if flaky.Add(1) < 3 {
				return errors.New("transient upstream error")
			}
		case "bad":
			bad.Add(1)
			return errors.New("always failing")
		case "denied":
			return orchestrator.Permanent(errors.New("HTTP 403"))
		}
		return uc.Complete(ctx, nil, func(tx pgx.Tx) error { return writeOut(ctx, tx, uc.Unit.ScopeKey) })
	})
	e.Register("detail", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		later.Add(1)
		return uc.Complete(ctx, nil, func(tx pgx.Tx) error { return writeOut(ctx, tx, "detail:"+uc.Unit.ScopeKey) })
	})
	var barrierRan atomic.Int32
	e.Register("metrics", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		barrierRan.Add(1)
		// Barrier: every lower-stage unit must be terminal by now.
		if n := count(t, st, `SELECT count(*) FROM work_unit WHERE run_id = $1 AND stage_order < 90
			AND NOT (status = 'COMPLETED' OR (status = 'FAILED' AND attempts >= max_attempts) OR (status = 'PENDING' AND kind = 'detail'))`, uc.Run.ID); n != 0 {
			return fmt.Errorf("barrier ran while %d lower units were still active", n)
		}
		return uc.Complete(ctx, nil, nil)
	})
	run := start(t, e, orchestrator.ModeBackfill)
	var units []orchestrator.NewUnit
	for _, s := range []string{"ok", "flaky", "bad", "denied"} {
		units = append(units, unit("fetch", s, 10))
		d := unit("detail", s, 20)
		units = append(units, d)
	}
	units = append(units, orchestrator.NewUnit{Stage: "metrics", StageOrder: 90, Kind: "metrics", Source: "test", Chain: "*", ScopeKey: "all", Barrier: true})
	e.Plan(context.Background(), run, units)
	sum, err := e.Execute(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Status != orchestrator.StatusPartial {
		t.Fatalf("status %s, want PARTIAL (%+v)", sum.Status, sum)
	}
	if flaky.Load() != 3 {
		t.Fatalf("flaky attempts %d, want 3", flaky.Load())
	}
	if bad.Load() != 3 {
		t.Fatalf("bad attempts %d, want max_attempts=3 (bounded retries)", bad.Load())
	}
	if a := count(t, st, `SELECT attempts FROM work_unit WHERE kind='fetch' AND scope_key='denied'`); a != 3 {
		t.Fatalf("permanent failure must exhaust attempts immediately, attempts=%d", a)
	}
	// Independent chains: details of healthy scopes ran, details of failed scopes stayed blocked.
	if later.Load() != 2 {
		t.Fatalf("detail ran %d times, want 2 (ok, flaky)", later.Load())
	}
	if n := count(t, st, `SELECT count(*) FROM work_unit WHERE kind='detail' AND status='PENDING'`); n != 2 {
		t.Fatalf("blocked details: %d, want 2", n)
	}
	if barrierRan.Load() != 1 {
		t.Fatalf("barrier unit ran %d times", barrierRan.Load())
	}
	if len(sum.Failures) != 2 {
		t.Fatalf("failures %+v", sum.Failures)
	}
}

func TestConcurrentRunLockAndRecoveryAfterExpiry(t *testing.T) {
	st := testdb.New(t)
	s := fastSettings()
	s.Lease = 400 * time.Millisecond
	a := orchestrator.New(st, quietLog(), s)
	b := orchestrator.New(st, quietLog(), s)
	runA := start(t, a, orchestrator.ModeSync, "source:ado", "source:jira")
	_, err := b.StartRun(context.Background(), orchestrator.RunSpec{Mode: orchestrator.ModeSync, Cutoff: time.Now(), ConfigHash: "h", LockKeys: []string{"source:jira"}})
	if !errors.Is(err, orchestrator.ErrLocked) {
		t.Fatalf("second run on the same source must be refused, got %v", err)
	}
	if n := count(t, st, `SELECT count(*) FROM sync_run`); n != 1 {
		t.Fatalf("refused run must not leave a run row (got %d rows)", n)
	}
	// A different source is independent.
	runC, err := b.StartRun(context.Background(), orchestrator.RunSpec{Mode: orchestrator.ModeSync, Cutoff: time.Now(), ConfigHash: "h", LockKeys: []string{"source:graph"}})
	if err != nil {
		t.Fatalf("independent source must not be blocked: %v", err)
	}
	_ = runC
	// Process A dies (never heartbeats): after expiry B can take over.
	time.Sleep(500 * time.Millisecond)
	if _, err := b.StartRun(context.Background(), orchestrator.RunSpec{Mode: orchestrator.ModeSync, Cutoff: time.Now(), ConfigHash: "h", LockKeys: []string{"source:jira"}}); err != nil {
		t.Fatalf("expired lock must be recoverable: %v", err)
	}
	// A wakes up: its checkpoint write must be fenced.
	a.Register("handover", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		return uc.Complete(ctx, nil, func(tx pgx.Tx) error {
			return uc.AdvanceCheckpoint(ctx, tx, "source:jira", "jira", "site", "issues", true)
		})
	})
	a.Plan(context.Background(), runA, []orchestrator.NewUnit{unit("handover", "h", 10)})
	_, _ = a.Execute(context.Background(), runA)
	if n := count(t, st, `SELECT count(*) FROM checkpoint`); n != 0 {
		t.Fatalf("fenced run advanced a checkpoint (%d rows)", n)
	}
	if e := count(t, st, `SELECT count(*) FROM work_unit WHERE kind='handover' AND error LIKE '%fenced%'`); e != 1 {
		t.Fatal("expected the handover unit to record the fencing error")
	}
}

func TestCheckpointSemantics(t *testing.T) {
	st := testdb.New(t)
	e := orchestrator.New(st, quietLog(), fastSettings())
	cutoff1 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	cutoff2 := cutoff1.Add(7 * 24 * time.Hour)
	handler := func(backfill bool) orchestrator.Handler {
		return func(ctx context.Context, uc *orchestrator.UnitContext) error {
			time.Sleep(30 * time.Millisecond) // the run finishes later than its cutoff
			return uc.Complete(ctx, nil, func(tx pgx.Tx) error {
				return uc.AdvanceCheckpoint(ctx, tx, "source:jira", "jira", "site", "issues", backfill)
			})
		}
	}
	exec := func(mode string, cutoff time.Time, from *time.Time, backfill bool) {
		t.Helper()
		e.Register("handover", handler(backfill))
		run, err := e.StartRun(context.Background(), orchestrator.RunSpec{Mode: mode, Cutoff: cutoff, WindowFrom: from, ConfigHash: "h", LockKeys: []string{"source:jira"}})
		if err != nil {
			t.Fatal(err)
		}
		e.Plan(context.Background(), run, []orchestrator.NewUnit{unit("handover", "h", 10)})
		if sum, err := e.Execute(context.Background(), run); err != nil || sum.Status != orchestrator.StatusCompleted {
			t.Fatalf("%v %+v", err, sum)
		}
	}
	get := func() *orchestrator.Checkpoint {
		t.Helper()
		c, err := orchestrator.GetCheckpoint(context.Background(), st.Pool, "jira", "site", "issues")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	// A sync before any backfill must not invent a checkpoint (new scopes backfill first).
	exec(orchestrator.ModeSync, cutoff1, nil, false)
	if get() != nil {
		t.Fatal("sync created a checkpoint for a scope that was never backfilled")
	}
	// Backfill hand-over: mark = ORIGINAL cutoff, not the finish time.
	exec(orchestrator.ModeBackfill, cutoff1, nil, true)
	if c := get(); c == nil || !c.HighWater.Equal(cutoff1) || !c.BackfillCutoff.Equal(cutoff1) {
		t.Fatalf("handover checkpoint %+v, want high_water = backfill cutoff %s", c, cutoff1)
	}
	// Explicit repair window: never advances.
	from := cutoff1.Add(-48 * time.Hour)
	exec(orchestrator.ModeRepair, cutoff2, &from, false)
	if c := get(); !c.HighWater.Equal(cutoff1) {
		t.Fatalf("repair window advanced the checkpoint to %s", c.HighWater)
	}
	// Successful sync advances to its cutoff.
	exec(orchestrator.ModeSync, cutoff2, nil, false)
	if c := get(); !c.HighWater.Equal(cutoff2) {
		t.Fatalf("sync checkpoint %s, want %s", c.HighWater, cutoff2)
	}
	// An older run finishing late cannot move it backwards.
	exec(orchestrator.ModeSync, cutoff1, nil, false)
	if c := get(); !c.HighWater.Equal(cutoff2) {
		t.Fatalf("checkpoint moved backwards to %s", c.HighWater)
	}
}

func TestInterruptionStopsAdmittingAndReleasesInFlightWork(t *testing.T) {
	st := testdb.New(t)
	scratch(t, st)
	s := fastSettings()
	s.Workers = 2
	s.Grace = 100 * time.Millisecond
	e := orchestrator.New(st, quietLog(), s)
	var started atomic.Int32
	e.Register("work", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		started.Add(1)
		select {
		case <-ctx.Done():
			return ctx.Err() // in-flight operation rolls back
		case <-time.After(5 * time.Second):
		}
		return uc.Complete(ctx, nil, func(tx pgx.Tx) error { return writeOut(ctx, tx, uc.Unit.ScopeKey) })
	})
	run := start(t, e, orchestrator.ModeBackfill, "source:test")
	var units []orchestrator.NewUnit
	for i := 0; i < 10; i++ {
		units = append(units, unit("work", fmt.Sprintf("u%d", i), 10))
	}
	e.Plan(context.Background(), run, units)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for started.Load() < 2 {
			time.Sleep(5 * time.Millisecond)
		}
		cancel() // SIGINT/SIGTERM
	}()
	sum, err := e.Execute(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Cancelled || sum.Status != orchestrator.StatusCancelled {
		t.Fatalf("summary %+v", sum)
	}
	if started.Load() != 2 {
		t.Fatalf("admitted %d units after interruption (want only the 2 in flight)", started.Load())
	}
	if n := count(t, st, `SELECT count(*) FROM work_unit WHERE status = 'COMPLETED'`); n != 0 {
		t.Fatalf("incomplete work marked successful: %d", n)
	}
	if n := count(t, st, `SELECT count(*) FROM work_unit WHERE status = 'PENDING' AND attempts = 0 AND lease_owner IS NULL`); n != 10 {
		t.Fatalf("interrupted units must be released without burning attempts: %d of 10", n)
	}
	if n := count(t, st, `SELECT count(*) FROM scope_lock`); n != 0 {
		t.Fatal("locks must be released on exit")
	}
	// Resume: same cutoff, everything completes exactly once.
	e.Register("work", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		return uc.Complete(ctx, nil, func(tx pgx.Tx) error { return writeOut(ctx, tx, uc.Unit.ScopeKey) })
	})
	again, err := e.LatestUnfinished(context.Background(), orchestrator.ModeBackfill)
	if err != nil || again == nil || again.ID != run.ID || !again.Cutoff.Equal(run.Cutoff) {
		t.Fatalf("resume must find the same run and cutoff: %+v %v", again, err)
	}
	if err := e.Resume(context.Background(), again, []string{"source:test"}, true); err != nil {
		t.Fatal(err)
	}
	sum, err = e.Execute(context.Background(), again)
	if err != nil || sum.Status != orchestrator.StatusCompleted {
		t.Fatalf("%v %+v", err, sum)
	}
	if n := count(t, st, `SELECT count(*) FROM t_out WHERE n = 1`); n != 10 {
		t.Fatalf("after resume: %d outputs exactly once, want 10", n)
	}
}

func TestSpawnedUnitsGrowTheDenominatorAndRunInChainOrder(t *testing.T) {
	st := testdb.New(t)
	e := orchestrator.New(st, quietLog(), fastSettings())
	var mu sync.Mutex
	var order []string
	note := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }
	e.Register("discover", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		note("discover")
		return uc.Complete(ctx, nil, func(tx pgx.Tx) error {
			var kids []orchestrator.NewUnit
			for _, r := range []string{"r1", "r2"} {
				kids = append(kids,
					orchestrator.NewUnit{Stage: "list", StageOrder: 20, Kind: "list", Source: "test", Chain: "repo:" + r, ScopeKey: r},
					orchestrator.NewUnit{Stage: "detail", StageOrder: 30, Kind: "detail", Source: "test", Chain: "repo:" + r, ScopeKey: r})
			}
			return uc.Spawn(ctx, tx, kids)
		})
	})
	for _, k := range []string{"list", "detail"} {
		k := k
		e.Register(k, func(ctx context.Context, uc *orchestrator.UnitContext) error {
			note(k + ":" + uc.Unit.ScopeKey)
			return uc.Complete(ctx, nil, nil)
		})
	}
	run := start(t, e, orchestrator.ModeBackfill)
	e.Plan(context.Background(), run, []orchestrator.NewUnit{{Stage: "discover", StageOrder: 10, Kind: "discover", Source: "test", Chain: "*", ScopeKey: "all"}})

	var buf bytes.Buffer
	rep := orchestrator.NewReporter(&buf, false, 10*time.Millisecond)
	wctx, wcancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { rep.Watch(wctx, e, run); close(done) }()
	sum, err := e.Execute(context.Background(), run)
	wcancel()
	<-done
	if err != nil || sum.Completed != 5 {
		t.Fatalf("%v %+v", err, sum)
	}
	pos := map[string]int{}
	for i, s := range order {
		pos[s] = i
	}
	for _, r := range []string{"r1", "r2"} {
		if !(pos["discover"] < pos["list:"+r] && pos["list:"+r] < pos["detail:"+r]) {
			t.Fatalf("chain order violated: %v", order)
		}
	}
	out := buf.String()
	if !strings.Contains(out, "discover") || !strings.Contains(out, "1/1") || !strings.Contains(out, "2/2") || !strings.Contains(out, "cutoff 2026-11-01T00:00:00Z") {
		t.Fatalf("progress output incomplete:\n%s", out)
	}
}

// When a resumed run redoes a failed lower barrier (identity resolution, status configuration, hand-over), the
// barriers above it (metrics) must run again; otherwise the run would end COMPLETED on stale output.
func TestResumeRearmsHigherBarriersAfterALowerBarrierFailed(t *testing.T) {
	st := testdb.New(t)
	e := orchestrator.New(st, quietLog(), fastSettings())
	var lower, higher atomic.Int32
	var broken atomic.Bool
	broken.Store(true)
	e.Register("work", func(ctx context.Context, uc *orchestrator.UnitContext) error { return uc.Complete(ctx, nil, nil) })
	e.Register("lower", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		lower.Add(1)
		if broken.Load() {
			return orchestrator.Permanent(errors.New("bad configuration"))
		}
		return uc.Complete(ctx, nil, nil)
	})
	e.Register("higher", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		higher.Add(1)
		return uc.Complete(ctx, nil, nil)
	})
	run := start(t, e, orchestrator.ModeBackfill, "source:test")
	bar := func(kind string, order int) orchestrator.NewUnit {
		return orchestrator.NewUnit{Stage: kind, StageOrder: order, Kind: kind, Source: "test", Chain: "*", ScopeKey: "all", Barrier: true}
	}
	e.Plan(context.Background(), run, []orchestrator.NewUnit{unit("work", "a", 10), bar("lower", 60), bar("higher", 90)})
	sum, err := e.Execute(context.Background(), run)
	if err != nil || sum.Status != orchestrator.StatusPartial || lower.Load() != 1 || higher.Load() != 1 {
		t.Fatalf("first attempt: %v %+v lower=%d higher=%d", err, sum, lower.Load(), higher.Load())
	}
	broken.Store(false)
	if err := e.Resume(context.Background(), run, []string{"source:test"}, true); err != nil {
		t.Fatal(err)
	}
	sum, err = e.Execute(context.Background(), run)
	if err != nil || sum.Status != orchestrator.StatusCompleted {
		t.Fatalf("resume: %v %+v", err, sum)
	}
	if lower.Load() != 2 || higher.Load() != 2 {
		t.Fatalf("after resume lower ran %d times and higher %d times; the higher barrier must be redone", lower.Load(), higher.Load())
	}
	// A resume with nothing left to do re-arms nothing.
	if err := e.Resume(context.Background(), run, []string{"source:test"}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Execute(context.Background(), run); err != nil || higher.Load() != 2 {
		t.Fatalf("completed barriers must not be repeated without cause: %v higher=%d", err, higher.Load())
	}
}

// A run whose planning failed is cancelled and unlocked: it can neither block the next run nor be resumed as if
// its (partial) plan were complete.
func TestAbortedRunIsNotResumableAndReleasesItsLocks(t *testing.T) {
	st := testdb.New(t)
	e := orchestrator.New(st, quietLog(), fastSettings())
	run := start(t, e, orchestrator.ModeBackfill, "source:test")
	e.Plan(context.Background(), run, []orchestrator.NewUnit{unit("work", "a", 10)})
	e.Abort(context.Background(), run, errors.New("planning failed half-way"))
	if n := count(t, st, `SELECT count(*) FROM scope_lock`); n != 0 {
		t.Fatalf("locks left behind: %d", n)
	}
	if again, err := e.LatestUnfinished(context.Background(), orchestrator.ModeBackfill); err != nil || again != nil {
		t.Fatalf("aborted run must not be resumable: %+v %v", again, err)
	}
	if n := count(t, st, `SELECT count(*) FROM sync_run WHERE status = 'CANCELLED' AND error LIKE 'planning failed%'`); n != 1 {
		t.Fatalf("aborted run state: %d", n)
	}
	if _, err := e.StartRun(context.Background(), orchestrator.RunSpec{Mode: orchestrator.ModeBackfill, Cutoff: time.Now(), ConfigHash: "h", LockKeys: []string{"source:test"}}); err != nil {
		t.Fatalf("a new run must be able to start: %v", err)
	}
}

// Progress may be checkpointed from several goroutines of one handler (PR detail workers).
func TestConcurrentCheckpointsFromOneHandler(t *testing.T) {
	st := testdb.New(t)
	e := orchestrator.New(st, quietLog(), fastSettings())
	e.Register("work", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if err := uc.Checkpoint(ctx, map[string]int{"items": i}, nil); err != nil {
					t.Error(err)
				}
			}(i)
		}
		wg.Wait()
		return uc.Complete(ctx, nil, nil)
	})
	run := start(t, e, orchestrator.ModeBackfill)
	e.Plan(context.Background(), run, []orchestrator.NewUnit{unit("work", "a", 10)})
	if sum, err := e.Execute(context.Background(), run); err != nil || sum.Status != orchestrator.StatusCompleted {
		t.Fatalf("%v %+v", err, sum)
	}
}

// A resume gives every unfinished unit its full attempt budget back, including a unit that is pending after
// failed attempts (it was released by an interruption). Without that, a unit that already used most of its
// attempts on a cause the operator has since fixed would be exhausted by one more transient error.
func TestResumeRestoresTheAttemptBudgetOfPendingUnits(t *testing.T) {
	st := testdb.New(t)
	e := orchestrator.New(st, quietLog(), fastSettings())
	var calls atomic.Int32
	e.Register("work", func(ctx context.Context, uc *orchestrator.UnitContext) error {
		if calls.Add(1) == 1 {
			return errors.New("transient")
		}
		return uc.Complete(ctx, nil, nil)
	})
	run := start(t, e, orchestrator.ModeBackfill, "source:test")
	if _, err := e.Plan(context.Background(), run, []orchestrator.NewUnit{unit("work", "a", 10)}); err != nil {
		t.Fatal(err)
	}
	// State left by earlier sessions: all but one attempt used, released as pending, run partial.
	if _, err := st.Pool.Exec(context.Background(), `UPDATE work_unit SET attempts = max_attempts - 1 WHERE run_id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(context.Background(), `UPDATE sync_run SET status = 'PARTIAL' WHERE id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.Resume(context.Background(), run, []string{"source:test"}, true); err != nil {
		t.Fatal(err)
	}
	if n := count(t, st, `SELECT attempts FROM work_unit WHERE run_id = $1`, run.ID); n != 0 {
		t.Fatalf("attempts after resume: %d, want 0", n)
	}
	sum, err := e.Execute(context.Background(), run)
	if err != nil || sum.Status != orchestrator.StatusCompleted || calls.Load() != 2 {
		t.Fatalf("one transient failure after a resume must be retried: %v %+v calls=%d", err, sum, calls.Load())
	}
}
