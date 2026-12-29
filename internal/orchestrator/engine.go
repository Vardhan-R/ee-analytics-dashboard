// Package orchestrator runs collection as durable, leased, retryable work
// units stored in PostgreSQL.
//
// Guarantees:
//   - a unit is COMPLETED only in the same transaction that persisted its
//     output (UnitContext.Complete), fenced by the lease token, so a crash
//     between persistence and acknowledgement is safe to retry and a worker
//     that lost its lease can never mark work done;
//   - abandoned leases are reclaimed, failed units are retried with backoff
//     up to max_attempts, completed units are skipped on resume;
//   - units of one chain run in stage order; barrier units wait for every
//     lower stage to be terminal, so one failing scope does not block others;
//   - one run per source at a time (scope locks with fencing tokens);
//   - checkpoints move only inside a fenced transaction and only forward.
package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/storage"
)

// Run modes.
const (
	ModeBackfill = "backfill"
	ModeSync     = "sync"
	ModeRepair   = "repair"
	ModeDiscover = "discover"
	ModeProbe    = "probe"
)

// Unit and run statuses.
const (
	StatusPending   = "PENDING"
	StatusRunning   = "RUNNING"
	StatusCompleted = "COMPLETED"
	StatusFailed    = "FAILED"
	StatusPartial   = "PARTIAL"
	StatusCancelled = "CANCELLED"
)

var (
	// ErrLeaseLost means another worker took the unit over; all of this worker's writes were rolled back.
	ErrLeaseLost = errors.New("orchestrator: lease lost")
	// ErrLocked means another run holds the lock for a source.
	ErrLocked = errors.New("orchestrator: scope locked by another run")
	// ErrFenced means the run lock was taken over; checkpoint writes are refused.
	ErrFenced = errors.New("orchestrator: run lock lost (fenced)")
)

type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// Permanent marks an error as not worth retrying (authentication, permission, malformed request, bad config).
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err}
}

// IsPermanent reports whether err was marked Permanent.
func IsPermanent(err error) bool {
	var p *permanentError
	return errors.As(err, &p)
}

// Settings tunes the engine.
type Settings struct {
	Workers     int
	Lease       time.Duration
	MaxAttempts int
	RetryBase   time.Duration // first retry delay (doubles per attempt, capped at RetryMax)
	RetryMax    time.Duration
	Poll        time.Duration // idle wait between claim attempts
	Grace       time.Duration // time in-flight units get to finish after cancellation
	// IsPermanent lets the caller classify source errors (e.g. HTTP 401/403) as permanent.
	IsPermanent func(error) bool
}

func (s *Settings) defaults() {
	if s.Workers <= 0 {
		s.Workers = 4
	}
	if s.Lease <= 0 {
		s.Lease = 5 * time.Minute
	}
	if s.MaxAttempts <= 0 {
		s.MaxAttempts = 5
	}
	if s.RetryBase <= 0 {
		s.RetryBase = 5 * time.Second
	}
	if s.RetryMax <= 0 {
		s.RetryMax = 5 * time.Minute
	}
	if s.Poll <= 0 {
		s.Poll = 500 * time.Millisecond
	}
	if s.Grace <= 0 {
		s.Grace = 20 * time.Second
	}
}

// Run is one execution of a mode with a fixed cutoff.
type Run struct {
	ID         int64
	Mode       string
	Status     string
	Cutoff     time.Time
	WindowFrom *time.Time
	WindowTo   *time.Time
	Sources    []string
	Reconcile  bool
	ConfigHash string
	StartedAt  time.Time
	Params     json.RawMessage

	lockTokens map[string]int64
}

// HasSource reports whether the run covers a source (empty Sources = all).
func (r *Run) HasSource(s string) bool {
	if len(r.Sources) == 0 {
		return true
	}
	for _, x := range r.Sources {
		if x == s {
			return true
		}
	}
	return false
}

// AdvancesCheckpoints is false for explicit repair windows, discovery and probes.
func (r *Run) AdvancesCheckpoints() bool {
	return (r.Mode == ModeBackfill || r.Mode == ModeSync) && r.WindowFrom == nil && r.WindowTo == nil
}

// NewUnit describes a unit to plan.
type NewUnit struct {
	Stage       string
	StageOrder  int
	Kind        string
	Source      string
	Chain       string
	ScopeKey    string
	Barrier     bool
	Params      any
	MaxAttempts int
}

// Unit is a claimed work unit.
type Unit struct {
	ID         int64
	RunID      int64
	Stage      string
	StageOrder int
	Kind       string
	Source     string
	Chain      string
	ScopeKey   string
	Barrier    bool
	Params     json.RawMessage
	Attempts   int
	LeaseToken int64
	Progress   json.RawMessage
}

// Handler executes one unit. Durable output must go through UnitContext.Complete.
type Handler func(ctx context.Context, uc *UnitContext) error

// Engine executes runs.
type Engine struct {
	Store    *storage.Store
	Owner    string
	Log      *slog.Logger
	Settings Settings
	handlers map[string]Handler
	// afterPersistHook is a test seam invoked inside Complete after fn and before the unit is marked completed.
	afterPersistHook func(u Unit) error
}

// New builds an engine with a unique owner id.
func New(store *storage.Store, log *slog.Logger, s Settings) *Engine {
	s.defaults()
	host, _ := os.Hostname()
	if log == nil {
		log = slog.Default()
	}
	return &Engine{
		Store: store, Log: log, Settings: s, handlers: map[string]Handler{},
		Owner: fmt.Sprintf("%s:%d:%d", host, os.Getpid(), time.Now().UnixNano()),
	}
}

// Register binds a handler to a unit kind.
func (e *Engine) Register(kind string, h Handler) { e.handlers[kind] = h }

// SetAfterPersistHookForTest installs a crash-injection seam.
func (e *Engine) SetAfterPersistHookForTest(f func(u Unit) error) { e.afterPersistHook = f }

// RunSpec describes a run to start.
type RunSpec struct {
	Mode       string
	Cutoff     time.Time
	WindowFrom *time.Time
	WindowTo   *time.Time
	Sources    []string
	Reconcile  bool
	ConfigHash string
	Params     any
	LockKeys   []string // scope locks to hold for the whole run (e.g. "source:ado")
}

func lockInterval(d time.Duration) string { return fmt.Sprintf("%d milliseconds", d.Milliseconds()) }

// acquireLocks takes every lock or none.
func (e *Engine) acquireLocks(ctx context.Context, tx pgx.Tx, keys []string, runID int64) (map[string]int64, error) {
	sort.Strings(keys)
	tokens := map[string]int64{}
	for _, k := range keys {
		var token int64
		err := tx.QueryRow(ctx, `
			INSERT INTO scope_lock (scope_key, owner, token, run_id, expires_at)
			VALUES ($1, $2, nextval('scope_lock_token_seq'), $3, now() + $4::interval)
			ON CONFLICT (scope_key) DO UPDATE
			SET owner = EXCLUDED.owner, token = EXCLUDED.token, run_id = EXCLUDED.run_id,
			    acquired_at = now(), expires_at = EXCLUDED.expires_at
			WHERE scope_lock.expires_at < now() OR scope_lock.owner = EXCLUDED.owner
			RETURNING token`, k, e.Owner, runID, lockInterval(e.Settings.Lease)).Scan(&token)
		if errors.Is(err, pgx.ErrNoRows) {
			var owner string
			var until time.Time
			var heldRun *int64
			_ = tx.QueryRow(ctx, `SELECT owner, expires_at, run_id FROM scope_lock WHERE scope_key = $1`, k).Scan(&owner, &until, &heldRun)
			run := "unknown"
			if heldRun != nil {
				run = fmt.Sprint(*heldRun)
			}
			return nil, fmt.Errorf("%w: %s is held by run %s (owner %s) until %s; wait for it to finish or expire, "+
				"or release it with `scraper unlock` if that process is gone", ErrLocked, k, run, owner, until.UTC().Format(time.RFC3339))
		}
		if err != nil {
			return nil, err
		}
		tokens[k] = token
	}
	return tokens, nil
}

// StartRun creates a run and takes its locks atomically.
func (e *Engine) StartRun(ctx context.Context, spec RunSpec) (*Run, error) {
	params, err := json.Marshal(spec.Params)
	if err != nil {
		return nil, err
	}
	if spec.Params == nil {
		params = []byte("{}")
	}
	run := &Run{
		Mode: spec.Mode, Status: StatusRunning, Cutoff: spec.Cutoff.UTC(), WindowFrom: spec.WindowFrom, WindowTo: spec.WindowTo,
		Sources: spec.Sources, Reconcile: spec.Reconcile, ConfigHash: spec.ConfigHash, Params: params,
	}
	if run.Sources == nil {
		run.Sources = []string{}
	}
	err = e.Store.Tx(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO sync_run (mode, status, cutoff, window_from, window_to, sources, reconcile, config_hash, owner, params)
			VALUES ($1,'RUNNING',$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id, started_at`,
			run.Mode, run.Cutoff, run.WindowFrom, run.WindowTo, run.Sources, run.Reconcile, run.ConfigHash, e.Owner, params,
		).Scan(&run.ID, &run.StartedAt); err != nil {
			return err
		}
		tokens, err := e.acquireLocks(ctx, tx, append([]string(nil), spec.LockKeys...), run.ID)
		if err != nil {
			return err
		}
		run.lockTokens = tokens
		return nil
	})
	if err != nil {
		return nil, err
	}
	return run, nil
}

// LoadRun reads a run without taking locks.
func (e *Engine) LoadRun(ctx context.Context, id int64) (*Run, error) {
	r := &Run{}
	err := e.Store.Pool.QueryRow(ctx, `
		SELECT id, mode, status, cutoff, window_from, window_to, sources, reconcile, config_hash, started_at, params
		FROM sync_run WHERE id = $1`, id).Scan(&r.ID, &r.Mode, &r.Status, &r.Cutoff, &r.WindowFrom, &r.WindowTo,
		&r.Sources, &r.Reconcile, &r.ConfigHash, &r.StartedAt, &r.Params)
	if err != nil {
		return nil, err
	}
	r.Cutoff, r.StartedAt = r.Cutoff.UTC(), r.StartedAt.UTC()
	return r, nil
}

// LatestUnfinished returns the newest run of a mode that is not COMPLETED/CANCELLED, or nil.
func (e *Engine) LatestUnfinished(ctx context.Context, mode string) (*Run, error) {
	var id int64
	err := e.Store.Pool.QueryRow(ctx, `
		SELECT id FROM sync_run WHERE mode = $1 AND status IN ('RUNNING','PARTIAL','FAILED')
		ORDER BY id DESC LIMIT 1`, mode).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return e.LoadRun(ctx, id)
}

// Resume re-attaches to an unfinished run: takes its locks (waiting out nothing — a live holder is an error),
// keeps the ORIGINAL cutoff, and makes exhausted units retryable again when retryFailed is set.
func (e *Engine) Resume(ctx context.Context, run *Run, lockKeys []string, retryFailed bool) error {
	return e.Store.Tx(ctx, func(tx pgx.Tx) error {
		tokens, err := e.acquireLocks(ctx, tx, append([]string(nil), lockKeys...), run.ID)
		if err != nil {
			return err
		}
		run.lockTokens = tokens
		if _, err := tx.Exec(ctx, `UPDATE sync_run SET status = 'RUNNING', owner = $2, heartbeat_at = now(), finished_at = NULL, error = NULL WHERE id = $1`,
			run.ID, e.Owner); err != nil {
			return err
		}
		if retryFailed {
			// A resume is an operator decision to try again (typically after fixing a cause): every unfinished unit,
			// failed or still pending after failed attempts, gets its full attempt budget back.
			if _, err := tx.Exec(ctx, `UPDATE work_unit SET attempts = 0, retry_at = NULL, status = 'PENDING', error = NULL
				WHERE run_id = $1 AND (status = 'FAILED' OR (status = 'PENDING' AND attempts > 0))`, run.ID); err != nil {
				return err
			}
		}
		// Barrier units (identity resolution, validation and hand-over, metrics) summarise the work below them:
		// when a resumed run redoes any of that work they must run again, so they are always re-armed.
		if _, err := tx.Exec(ctx, `UPDATE work_unit w SET attempts = 0, retry_at = NULL, status = 'PENDING', error = NULL, completed_at = NULL
			WHERE w.run_id = $1 AND w.barrier AND w.status IN ('COMPLETED','FAILED')
			  AND EXISTS (SELECT 1 FROM work_unit o WHERE o.run_id = $1 AND o.id <> w.id AND o.status <> 'COMPLETED'
			                AND (NOT o.barrier OR o.stage_order < w.stage_order))`, run.ID); err != nil {
			return err
		}
		run.Status = StatusRunning
		return nil
	})
}

func insertUnits(ctx context.Context, db storage.DB, runID int64, defaultMax int, units []NewUnit) (int64, error) {
	var inserted int64
	for _, u := range units {
		params, err := json.Marshal(u.Params)
		if err != nil {
			return inserted, err
		}
		if u.Params == nil {
			params = []byte("{}")
		}
		max := u.MaxAttempts
		if max <= 0 {
			max = defaultMax
		}
		tag, err := db.Exec(ctx, `
			INSERT INTO work_unit (run_id, stage, stage_order, kind, source, chain, barrier, scope_key, params, max_attempts)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			ON CONFLICT (run_id, kind, scope_key) DO NOTHING`,
			runID, u.Stage, u.StageOrder, u.Kind, u.Source, u.Chain, u.Barrier, u.ScopeKey, params, max)
		if err != nil {
			return inserted, fmt.Errorf("plan unit %s/%s: %w", u.Kind, u.ScopeKey, err)
		}
		inserted += tag.RowsAffected()
	}
	return inserted, nil
}

// Plan inserts units (idempotent: an existing unit with the same kind and scope is kept as is).
func (e *Engine) Plan(ctx context.Context, run *Run, units []NewUnit) (int64, error) {
	return insertUnits(ctx, e.Store.Pool, run.ID, e.Settings.MaxAttempts, units)
}

const unitColumns = `id, run_id, stage, stage_order, kind, source, chain, scope_key, barrier, params, attempts, lease_token, progress`

func scanUnit(row pgx.Row) (Unit, error) {
	var u Unit
	err := row.Scan(&u.ID, &u.RunID, &u.Stage, &u.StageOrder, &u.Kind, &u.Source, &u.Chain, &u.ScopeKey, &u.Barrier,
		&u.Params, &u.Attempts, &u.LeaseToken, &u.Progress)
	return u, err
}

// claim leases the next runnable unit, or returns ok=false.
func (e *Engine) claim(ctx context.Context, runID int64) (Unit, bool, error) {
	row := e.Store.Pool.QueryRow(ctx, `
		WITH c AS (
			SELECT u.id FROM work_unit u
			WHERE u.run_id = $1
			  AND u.attempts < u.max_attempts
			  AND ( u.status = 'PENDING'
			     OR (u.status = 'RUNNING' AND u.lease_expires_at < now())
			     OR (u.status = 'FAILED' AND (u.retry_at IS NULL OR u.retry_at <= now())) )
			  AND NOT EXISTS (
			      SELECT 1 FROM work_unit d
			      WHERE d.run_id = u.run_id AND d.stage_order < u.stage_order
			        AND ( (u.barrier AND (
			                 d.status = 'RUNNING'
			              OR (d.status = 'FAILED' AND d.attempts < d.max_attempts)
			              -- a pending unit still counts unless its chain is permanently blocked by an exhausted failure
			              OR (d.status = 'PENDING' AND (d.barrier OR NOT EXISTS (
			                    SELECT 1 FROM work_unit b
			                    WHERE b.run_id = d.run_id AND b.chain = d.chain AND b.stage_order < d.stage_order
			                      AND b.status = 'FAILED' AND b.attempts >= b.max_attempts)))))
			           OR (NOT u.barrier AND d.chain = u.chain AND d.status <> 'COMPLETED') ))
			ORDER BY u.stage_order, u.id
			LIMIT 1
			FOR UPDATE OF u SKIP LOCKED)
		UPDATE work_unit w
		SET status = 'RUNNING', attempts = w.attempts + 1, lease_owner = $2, lease_token = w.lease_token + 1,
		    lease_expires_at = now() + $3::interval, heartbeat_at = now(),
		    started_at = COALESCE(w.started_at, now()), error = NULL, retry_at = NULL
		FROM c WHERE w.id = c.id
		RETURNING w.id, w.run_id, w.stage, w.stage_order, w.kind, w.source, w.chain, w.scope_key, w.barrier, w.params,
		          w.attempts, w.lease_token, w.progress`,
		runID, e.Owner, lockInterval(e.Settings.Lease))
	u, err := scanUnit(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Unit{}, false, nil
	}
	if err != nil {
		return Unit{}, false, err
	}
	return u, true, nil
}

// sweepExhausted fails units whose lease expired on their last allowed attempt.
func (e *Engine) sweepExhausted(ctx context.Context, runID int64) error {
	_, err := e.Store.Pool.Exec(ctx, `
		UPDATE work_unit SET status = 'FAILED', lease_owner = NULL, lease_expires_at = NULL,
		       error = COALESCE(error, 'lease expired (worker lost) and attempts exhausted')
		WHERE run_id = $1 AND status = 'RUNNING' AND lease_expires_at < now() AND attempts >= max_attempts`, runID)
	return err
}

// pendingState says whether work may still become claimable, and when.
type pendingState struct {
	running   int
	retryable int // failed units that still have attempts left
	nextRetry *time.Time
}

func (e *Engine) pendingState(ctx context.Context, runID int64) (pendingState, error) {
	var st pendingState
	err := e.Store.Pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE status = 'RUNNING'),
		       count(*) FILTER (WHERE status = 'FAILED' AND attempts < max_attempts),
		       min(retry_at) FILTER (WHERE status = 'FAILED' AND attempts < max_attempts AND retry_at > now())
		FROM work_unit WHERE run_id = $1`, runID).Scan(&st.running, &st.retryable, &st.nextRetry)
	return st, err
}

// UnitContext is what a handler works with. Checkpoint may be called from several goroutines of one handler.
type UnitContext struct {
	Unit Unit
	Run  *Run
	eng  *Engine
	Log  *slog.Logger
	mu   sync.Mutex // guards Unit.Progress
}

// Params decodes the unit parameters.
func (uc *UnitContext) Params(v any) error {
	if len(uc.Unit.Params) == 0 {
		return nil
	}
	return json.Unmarshal(uc.Unit.Params, v)
}

// SavedProgress decodes progress persisted by an earlier attempt (resume inside a unit).
func (uc *UnitContext) SavedProgress(v any) error {
	if len(uc.Unit.Progress) == 0 || string(uc.Unit.Progress) == "{}" {
		return nil
	}
	return json.Unmarshal(uc.Unit.Progress, v)
}

// Store exposes the store for reads.
func (uc *UnitContext) Store() *storage.Store { return uc.eng.Store }

func (uc *UnitContext) fence(ctx context.Context, tx pgx.Tx) error {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT true FROM work_unit WHERE id = $1 AND lease_token = $2 AND status = 'RUNNING' FOR UPDATE`,
		uc.Unit.ID, uc.Unit.LeaseToken).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrLeaseLost
	}
	return err
}

// Checkpoint durably persists intermediate output together with resumable progress, fenced by the lease.
func (uc *UnitContext) Checkpoint(ctx context.Context, progress any, fn func(tx pgx.Tx) error) error {
	p, err := json.Marshal(progress)
	if err != nil {
		return err
	}
	return uc.eng.Store.Tx(ctx, func(tx pgx.Tx) error {
		if err := uc.fence(ctx, tx); err != nil {
			return err
		}
		if fn != nil {
			if err := fn(tx); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE work_unit SET progress = $3, heartbeat_at = now(),
			lease_expires_at = now() + $4::interval WHERE id = $1 AND lease_token = $2`,
			uc.Unit.ID, uc.Unit.LeaseToken, p, lockInterval(uc.eng.Settings.Lease))
		if err == nil {
			uc.mu.Lock()
			uc.Unit.Progress = p
			uc.mu.Unlock()
		}
		return err
	})
}

// Complete persists the unit's final output and marks it COMPLETED in one transaction.
// If the lease was lost the transaction is rolled back and ErrLeaseLost returned.
func (uc *UnitContext) Complete(ctx context.Context, progress any, fn func(tx pgx.Tx) error) error {
	p, err := json.Marshal(progress)
	if err != nil {
		return err
	}
	if progress == nil {
		uc.mu.Lock()
		p = uc.Unit.Progress
		uc.mu.Unlock()
		if len(p) == 0 {
			p = []byte("{}")
		}
	}
	return uc.eng.Store.Tx(ctx, func(tx pgx.Tx) error {
		if err := uc.fence(ctx, tx); err != nil {
			return err
		}
		if fn != nil {
			if err := fn(tx); err != nil {
				return err
			}
		}
		if hook := uc.eng.afterPersistHook; hook != nil {
			if err := hook(uc.Unit); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE work_unit SET status = 'COMPLETED', completed_at = now(), progress = $3,
			lease_owner = NULL, lease_expires_at = NULL, error = NULL
			WHERE id = $1 AND lease_token = $2 AND status = 'RUNNING'`, uc.Unit.ID, uc.Unit.LeaseToken, p)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrLeaseLost
		}
		return nil
	})
}

// Spawn plans follow-up units inside the caller's transaction (typically the one passed to Complete).
func (uc *UnitContext) Spawn(ctx context.Context, tx pgx.Tx, units []NewUnit) error {
	_, err := insertUnits(ctx, tx, uc.Run.ID, uc.eng.Settings.MaxAttempts, units)
	return err
}

// AdvanceCheckpoint moves a high-water mark to the run cutoff inside tx, fenced by the run lock.
// It refuses to act for runs that must not advance checkpoints (repair windows, discovery, probes).
func (uc *UnitContext) AdvanceCheckpoint(ctx context.Context, tx pgx.Tx, lockKey, source, scopeKey, stream string, backfill bool) error {
	return uc.eng.advanceCheckpoint(ctx, tx, uc.Run, lockKey, source, scopeKey, stream, backfill)
}

func (e *Engine) advanceCheckpoint(ctx context.Context, tx pgx.Tx, run *Run, lockKey, source, scopeKey, stream string, backfill bool) error {
	if !run.AdvancesCheckpoints() {
		return nil
	}
	token, held := run.lockTokens[lockKey]
	if !held {
		return fmt.Errorf("%w: run %d does not hold %s", ErrFenced, run.ID, lockKey)
	}
	var ok bool
	err := tx.QueryRow(ctx, `SELECT true FROM scope_lock WHERE scope_key = $1 AND token = $2 AND owner = $3 FOR SHARE`,
		lockKey, token, e.Owner).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrFenced, lockKey)
	}
	if err != nil {
		return err
	}
	if backfill {
		// Hand-over: the incremental mark starts at the ORIGINAL backfill cutoff, never its finish time.
		_, err = tx.Exec(ctx, `
			INSERT INTO checkpoint (source, scope_key, stream, high_water, backfill_cutoff, backfill_run_id, last_run_id)
			VALUES ($1,$2,$3,$4,$4,$5,$5)
			ON CONFLICT (source, scope_key, stream) DO UPDATE
			SET high_water = GREATEST(checkpoint.high_water, EXCLUDED.high_water), last_run_id = EXCLUDED.last_run_id, updated_at = now(),
			    retired_at = NULL, retired_reason = ''`,
			source, scopeKey, stream, run.Cutoff, run.ID)
		return err
	}
	// Sync: only scopes with a completed backfill have a row; never create one here.
	_, err = tx.Exec(ctx, `
		UPDATE checkpoint SET high_water = GREATEST(high_water, $4), last_run_id = $5, updated_at = now(),
		       retired_at = NULL, retired_reason = ''
		WHERE source = $1 AND scope_key = $2 AND stream = $3`, source, scopeKey, stream, run.Cutoff, run.ID)
	return err
}

// RetireCheckpoints reconciles the retirement marker of one source's checkpoints with the scopes that exist
// now. Among the checkpoints of source whose scope key starts with prefix, those missing from live are marked
// retired and those present are revived. A retired checkpoint keeps its row and its high-water mark, so a scope
// that comes back continues from where it stopped; it is only left out of freshness judgements, because nothing
// will ever refresh it. No high-water mark moves here.
//
// Call it only with a COMPLETE and successful listing of the live scopes: an empty or partial list would retire
// scopes that are merely unreachable.
func RetireCheckpoints(ctx context.Context, db storage.DB, source, prefix string, live []string, reason string, at time.Time) (int64, error) {
	if live == nil {
		live = []string{}
	}
	tag, err := db.Exec(ctx, `
		UPDATE checkpoint SET retired_at = $4, retired_reason = $5
		WHERE source = $1 AND starts_with(scope_key, $2) AND NOT (scope_key = ANY($3::text[])) AND retired_at IS NULL`,
		source, prefix, live, at.UTC(), reason)
	if err != nil {
		return 0, err
	}
	if _, err := db.Exec(ctx, `
		UPDATE checkpoint SET retired_at = NULL, retired_reason = ''
		WHERE source = $1 AND starts_with(scope_key, $2) AND scope_key = ANY($3::text[]) AND retired_at IS NOT NULL`,
		source, prefix, live); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// MarkReconciled records a completed reconciliation for a scope (fenced like a checkpoint).
func (uc *UnitContext) MarkReconciled(ctx context.Context, tx pgx.Tx, source, scopeKey, stream string) error {
	if !uc.Run.AdvancesCheckpoints() {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE checkpoint SET last_reconciled_at = $4 WHERE source = $1 AND scope_key = $2 AND stream = $3`,
		source, scopeKey, stream, uc.Run.Cutoff)
	return err
}

// Checkpoint is a stored high-water mark.
type Checkpoint struct {
	Source, ScopeKey, Stream string
	HighWater                time.Time
	BackfillCutoff           time.Time
	LastReconciledAt         *time.Time
}

// GetCheckpoint returns the mark for a scope, or nil when its backfill has not completed.
func GetCheckpoint(ctx context.Context, db storage.DB, source, scopeKey, stream string) (*Checkpoint, error) {
	c := &Checkpoint{Source: source, ScopeKey: scopeKey, Stream: stream}
	err := db.QueryRow(ctx, `SELECT high_water, backfill_cutoff, last_reconciled_at FROM checkpoint
		WHERE source = $1 AND scope_key = $2 AND stream = $3`, source, scopeKey, stream).
		Scan(&c.HighWater, &c.BackfillCutoff, &c.LastReconciledAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// Summary is the outcome of Execute.
type Summary struct {
	Run       *Run
	Completed int
	Failed    int // exhausted
	Pending   int // not run (blocked by a failed dependency, or interrupted)
	Running   int
	Status    string
	Cancelled bool
	Failures  []UnitFailure
}

// UnitFailure is one failed unit for reporting.
type UnitFailure struct {
	Kind, ScopeKey, Error string
	Attempts              int
}

// Execute runs units until none can make progress. Cancelling ctx stops admitting new units; units
// already in flight get Settings.Grace to finish, then their contexts are cancelled and they are
// released back to PENDING (their uncommitted work rolls back).
func (e *Engine) Execute(ctx context.Context, run *Run) (*Summary, error) {
	hardCtx, hardCancel := context.WithCancel(context.WithoutCancel(ctx))
	defer hardCancel()
	stopGrace := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			select {
			case <-time.After(e.Settings.Grace):
				hardCancel()
			case <-stopGrace:
			}
		case <-stopGrace:
		}
	}()
	defer close(stopGrace)

	hbCtx, hbCancel := context.WithCancel(hardCtx)
	defer hbCancel()
	fenced := make(chan error, 1)
	go e.runHeartbeat(hbCtx, run, fenced)

	sem := make(chan struct{}, e.Settings.Workers)
	var wg sync.WaitGroup
	var loopErr error
loop:
	for {
		if ctx.Err() != nil {
			break
		}
		select {
		case err := <-fenced:
			loopErr = err
			hardCancel()
			break loop
		default:
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break loop
		}
		if err := e.sweepExhausted(hardCtx, run.ID); err != nil {
			<-sem
			loopErr = err
			break
		}
		u, ok, err := e.claim(hardCtx, run.ID)
		if err != nil {
			<-sem
			loopErr = err
			break
		}
		if !ok {
			st, err := e.pendingState(hardCtx, run.ID)
			if err != nil {
				<-sem
				loopErr = err
				break
			}
			if st.running == 0 && st.retryable == 0 {
				// Quiescent. A unit may have completed between the claim and this check and unblocked
				// its successors, so claim once more; only an empty result here means done (or blocked).
				u, ok, err = e.claim(hardCtx, run.ID)
				if err != nil {
					<-sem
					loopErr = err
					break
				}
				if !ok {
					<-sem
					break
				}
			} else {
				<-sem
				wait := e.Settings.Poll
				if st.running == 0 && st.nextRetry != nil {
					if d := time.Until(*st.nextRetry); d > wait {
						wait = d
					}
				}
				select {
				case <-time.After(wait):
				case <-ctx.Done():
					break loop
				}
				continue
			}
		}
		wg.Add(1)
		go func(u Unit) {
			defer wg.Done()
			defer func() { <-sem }()
			e.runUnit(hardCtx, ctx, run, u)
		}(u)
	}
	wg.Wait()
	hbCancel()

	sum, err := e.finish(context.WithoutCancel(ctx), run, ctx.Err() != nil, loopErr)
	if loopErr != nil {
		return sum, loopErr
	}
	return sum, err
}

// runHeartbeat keeps the run row and its locks alive; losing a lock aborts the run.
func (e *Engine) runHeartbeat(ctx context.Context, run *Run, fenced chan<- error) {
	t := time.NewTicker(e.Settings.Lease / 3)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_, _ = e.Store.Pool.Exec(ctx, `UPDATE sync_run SET heartbeat_at = now() WHERE id = $1`, run.ID)
			for key, token := range run.lockTokens {
				tag, err := e.Store.Pool.Exec(ctx, `UPDATE scope_lock SET expires_at = now() + $4::interval
					WHERE scope_key = $1 AND token = $2 AND owner = $3`, key, token, e.Owner, lockInterval(e.Settings.Lease))
				if err == nil && tag.RowsAffected() == 0 {
					select {
					case fenced <- fmt.Errorf("%w: %s", ErrFenced, key):
					default:
					}
					return
				}
			}
		}
	}
}

func (e *Engine) runUnit(hardCtx, softCtx context.Context, run *Run, u Unit) {
	uctx, cancel := context.WithCancel(hardCtx)
	defer cancel()
	log := e.Log.With("unit", u.ID, "kind", u.Kind, "scope", u.ScopeKey, "attempt", u.Attempts)

	// lease heartbeat for this unit
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		t := time.NewTicker(e.Settings.Lease / 3)
		defer t.Stop()
		for {
			select {
			case <-uctx.Done():
				return
			case <-t.C:
				tag, err := e.Store.Pool.Exec(uctx, `UPDATE work_unit SET lease_expires_at = now() + $3::interval, heartbeat_at = now()
					WHERE id = $1 AND lease_token = $2 AND status = 'RUNNING'`, u.ID, u.LeaseToken, lockInterval(e.Settings.Lease))
				if err == nil && tag.RowsAffected() == 0 {
					log.Warn("lease lost; cancelling unit")
					cancel()
					return
				}
			}
		}
	}()

	h, ok := e.handlers[u.Kind]
	var err error
	if !ok {
		err = Permanent(fmt.Errorf("no handler registered for unit kind %q", u.Kind))
	} else {
		func() {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("panic in unit handler: %v", r)
				}
			}()
			err = h(uctx, &UnitContext{Unit: u, Run: run, eng: e, Log: log})
		}()
	}
	cancel()
	<-hbDone

	cctx, ccancel := context.WithTimeout(context.WithoutCancel(hardCtx), 15*time.Second)
	defer ccancel()
	switch {
	case err == nil:
		// A handler that returns nil must have called Complete; if it did not, treat as a failure.
		var status string
		_ = e.Store.Pool.QueryRow(cctx, `SELECT status FROM work_unit WHERE id = $1`, u.ID).Scan(&status)
		if status == StatusRunning {
			e.failUnit(cctx, u, errors.New("handler returned without completing the unit"), true)
		}
	case errors.Is(err, ErrLeaseLost):
		log.Warn("unit abandoned: lease lost, work rolled back")
	case hardCtx.Err() != nil || (softCtx.Err() != nil && errors.Is(err, context.Canceled)):
		// Interrupted: release without burning an attempt.
		_, _ = e.Store.Pool.Exec(cctx, `UPDATE work_unit SET status = 'PENDING', attempts = GREATEST(attempts - 1, 0),
			lease_owner = NULL, lease_expires_at = NULL WHERE id = $1 AND lease_token = $2 AND status = 'RUNNING'`, u.ID, u.LeaseToken)
		log.Info("unit released after interruption")
	default:
		perm := IsPermanent(err) || (e.Settings.IsPermanent != nil && e.Settings.IsPermanent(err))
		e.failUnit(cctx, u, err, perm)
		log.Warn("unit failed", "permanent", perm, "error", storage.SanitiseError(err))
	}
}

func (e *Engine) failUnit(ctx context.Context, u Unit, cause error, permanent bool) {
	delay := e.Settings.RetryBase << uint(min(u.Attempts-1, 10))
	if delay > e.Settings.RetryMax || delay <= 0 {
		delay = e.Settings.RetryMax
	}
	_, _ = e.Store.Pool.Exec(ctx, `
		UPDATE work_unit SET status = 'FAILED', error = $3, lease_owner = NULL, lease_expires_at = NULL,
		       retry_at = now() + $4::interval,
		       attempts = CASE WHEN $5 THEN max_attempts ELSE attempts END
		WHERE id = $1 AND lease_token = $2 AND status = 'RUNNING'`,
		u.ID, u.LeaseToken, storage.SanitiseError(cause), lockInterval(delay), permanent)
}

// finish computes the run outcome, stores it and releases the locks.
func (e *Engine) finish(ctx context.Context, run *Run, cancelled bool, loopErr error) (*Summary, error) {
	sum := &Summary{Run: run, Cancelled: cancelled}
	rows, err := e.Store.Pool.Query(ctx, `SELECT status, count(*) FROM work_unit WHERE run_id = $1 GROUP BY status`, run.ID)
	if err != nil {
		return sum, err
	}
	for rows.Next() {
		var s string
		var n int
		if err := rows.Scan(&s, &n); err != nil {
			rows.Close()
			return sum, err
		}
		switch s {
		case StatusCompleted:
			sum.Completed = n
		case StatusFailed:
			sum.Failed = n
		case StatusPending:
			sum.Pending = n
		case StatusRunning:
			sum.Running = n
		}
	}
	rows.Close()
	frows, err := e.Store.Pool.Query(ctx, `SELECT kind, scope_key, COALESCE(error,''), attempts FROM work_unit
		WHERE run_id = $1 AND status = 'FAILED' ORDER BY stage_order, id LIMIT 50`, run.ID)
	if err == nil {
		for frows.Next() {
			var f UnitFailure
			if err := frows.Scan(&f.Kind, &f.ScopeKey, &f.Error, &f.Attempts); err == nil {
				sum.Failures = append(sum.Failures, f)
			}
		}
		frows.Close()
	}
	var errText *string
	switch {
	case loopErr != nil:
		sum.Status = StatusFailed
		s := storage.SanitiseError(loopErr)
		errText = &s
	case cancelled && (sum.Pending > 0 || sum.Running > 0):
		sum.Status = StatusCancelled
	case sum.Failed == 0 && sum.Pending == 0 && sum.Running == 0:
		sum.Status = StatusCompleted
	case sum.Completed == 0:
		sum.Status = StatusFailed
	default:
		sum.Status = StatusPartial
	}
	// CANCELLED runs stay resumable: stored as PARTIAL so `--resume` finds them.
	stored := sum.Status
	if stored == StatusCancelled {
		stored = StatusPartial
	}
	run.Status = stored
	if _, err := e.Store.Pool.Exec(ctx, `UPDATE sync_run SET status = $2, finished_at = now(), error = $3 WHERE id = $1`,
		run.ID, stored, errText); err != nil {
		return sum, err
	}
	for key, token := range run.lockTokens {
		_, _ = e.Store.Pool.Exec(ctx, `DELETE FROM scope_lock WHERE scope_key = $1 AND token = $2 AND owner = $3`, key, token, e.Owner)
	}
	return sum, nil
}

// Abort gives up a run that could not be planned: it is marked CANCELLED (not resumable) and its locks are released,
// so a half-planned run can never be mistaken for a complete one.
func (e *Engine) Abort(ctx context.Context, run *Run, cause error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	_, _ = e.Store.Pool.Exec(ctx, `UPDATE sync_run SET status = 'CANCELLED', finished_at = now(), error = $2 WHERE id = $1`,
		run.ID, "planning failed: "+storage.SanitiseError(cause))
	for key, token := range run.lockTokens {
		_, _ = e.Store.Pool.Exec(ctx, `DELETE FROM scope_lock WHERE scope_key = $1 AND token = $2 AND owner = $3`, key, token, e.Owner)
	}
}

// ForceUnlock removes run locks whose owner process is gone (operator-confirmed).
func ForceUnlock(ctx context.Context, db storage.DB, onlyExpired bool) (int64, error) {
	q := `DELETE FROM scope_lock`
	if onlyExpired {
		q += ` WHERE expires_at < now()`
	}
	tag, err := db.Exec(ctx, q)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ScopeLockKey is the lock name for a source.
func ScopeLockKey(source string) string { return "source:" + strings.ToLower(source) }
