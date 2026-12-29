// Package storage owns the PostgreSQL connection, bootstrap, migrations and the
// idempotent persistence primitives shared by collectors and metrics.
package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"ee-analytics/internal/redact"
	"ee-analytics/migrations"
)

// DB is the subset of pgx shared by a pool and a transaction, so persistence
// helpers can run either standalone or inside a caller's transaction.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	CopyFrom(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error)
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// Store wraps the connection pool.
type Store struct {
	Pool  *pgxpool.Pool
	stats *dbStats
}

// Open connects to an existing database.
func Open(ctx context.Context, dsn string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("storage: invalid database URL: %w", redact.Error(err))
	}
	if cfg.MaxConns < 8 {
		cfg.MaxConns = 12
	}
	cfg.ConnConfig.RuntimeParams["application_name"] = "ee-analytics"
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	stats := &dbStats{}
	cfg.ConnConfig.Tracer = tracer{s: stats}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("storage: connect: %w", redact.Error(err))
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := pool.Ping(pctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("storage: connect: %w", redact.Error(err))
	}
	return &Store{Pool: pool, stats: stats}, nil
}

// Close releases the pool.
func (s *Store) Close() {
	if s != nil && s.Pool != nil {
		s.Pool.Close()
	}
}

// Tx runs fn in a transaction; any error (or panic) rolls back.
func (s *Store) Tx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.Pool, fn)
}

var reDBName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)

// IsMissingDatabase reports the "database does not exist" connection failure.
func IsMissingDatabase(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "3D000"
}

// BootstrapResult describes what Bootstrap did.
type BootstrapResult struct {
	Database        string
	CreatedDatabase bool
	Applied         []string // migrations applied by this call
	Existing        int      // migrations already present
}

// Bootstrap makes the configured database usable: it reuses the database when
// present, creates it when absent (connecting to the server's maintenance
// database with the same role), and applies pending migrations. It never drops
// or truncates anything, so repeating it preserves existing records.
func Bootstrap(ctx context.Context, dsn string) (*Store, *BootstrapResult, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("storage: invalid database URL: %w", redact.Error(err))
	}
	res := &BootstrapResult{Database: cfg.Database}
	if !reDBName.MatchString(cfg.Database) {
		return nil, nil, fmt.Errorf("storage: database name %q is not a simple identifier", cfg.Database)
	}
	probe, err := pgx.ConnectConfig(ctx, cfg)
	switch {
	case err == nil:
		probe.Close(ctx)
	case IsMissingDatabase(err):
		admin := cfg.Copy()
		admin.Database = "postgres"
		conn, aerr := pgx.ConnectConfig(ctx, admin)
		if aerr != nil {
			return nil, nil, fmt.Errorf("storage: database %q is absent and the maintenance database is unreachable: %w", cfg.Database, redact.Error(aerr))
		}
		_, cerr := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{cfg.Database}.Sanitize())
		conn.Close(ctx)
		var pg *pgconn.PgError
		if cerr != nil && !(errors.As(cerr, &pg) && pg.Code == "42P04") { // 42P04: created concurrently
			return nil, nil, fmt.Errorf("storage: create database %q: %w", cfg.Database, redact.Error(cerr))
		}
		res.CreatedDatabase = cerr == nil
	default:
		return nil, nil, fmt.Errorf("storage: connect: %w", redact.Error(err))
	}
	st, err := Open(ctx, dsn)
	if err != nil {
		return nil, nil, err
	}
	applied, existing, err := st.Migrate(ctx)
	if err != nil {
		st.Close()
		return nil, nil, err
	}
	res.Applied, res.Existing = applied, existing
	return st, res, nil
}

const migrationLockKey = 0x65655f6d6967 // "ee_mig"

// Migrate applies pending embedded migrations in lexical order, each in its own
// transaction, serialised across processes by an advisory lock. A migration
// whose content changed after being applied is reported, never re-run.
func (s *Store) Migrate(ctx context.Context) (applied []string, existing int, err error) {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("storage: migrate: %w", redact.Error(err))
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", int64(migrationLockKey)); err != nil {
		return nil, 0, fmt.Errorf("storage: migrate lock: %w", err)
	}
	defer conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", int64(migrationLockKey)) //nolint:errcheck

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		name text PRIMARY KEY, checksum text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return nil, 0, fmt.Errorf("storage: migrate: %w", err)
	}
	done := map[string]string{}
	rows, err := conn.Query(ctx, "SELECT name, checksum FROM schema_migrations")
	if err != nil {
		return nil, 0, fmt.Errorf("storage: migrate: %w", err)
	}
	for rows.Next() {
		var n, c string
		if err := rows.Scan(&n, &c); err != nil {
			rows.Close()
			return nil, 0, err
		}
		done[n] = c
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		return nil, 0, err
	}
	sort.Strings(names)
	for _, name := range names {
		body, err := migrations.FS.ReadFile(name)
		if err != nil {
			return applied, existing, err
		}
		sum := sha256.Sum256(body)
		checksum := hex.EncodeToString(sum[:])
		if prev, ok := done[name]; ok {
			if prev != checksum {
				return applied, existing, fmt.Errorf("storage: migration %s was modified after it was applied; add a new migration instead", name)
			}
			existing++
			continue
		}
		err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, string(body)); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "INSERT INTO schema_migrations (name, checksum) VALUES ($1, $2)", name, checksum)
			return err
		})
		if err != nil {
			return applied, existing, fmt.Errorf("storage: migration %s: %w", name, err)
		}
		applied = append(applied, name)
	}
	return applied, existing, nil
}

// PendingMigrations lists embedded migrations not yet applied (no changes are made).
func (s *Store) PendingMigrations(ctx context.Context) ([]string, error) {
	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	done := map[string]bool{}
	rows, err := s.Pool.Query(ctx, "SELECT name FROM schema_migrations")
	if err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "42P01" { // table missing: nothing applied yet
			return names, nil
		}
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		done[n] = true
	}
	var pending []string
	for _, n := range names {
		if !done[n] {
			pending = append(pending, n)
		}
	}
	return pending, rows.Err()
}

// Raw is one sanitised source observation for layer 1.
type Raw struct {
	Source        string
	EntityKind    string
	EntityKey     string
	Endpoint      string
	SchemaVersion int
	Payload       any // marshalled to JSON; must already exclude bodies/secrets
	ObservedAt    time.Time
	RunID         int64
}

// PutRaw stores a raw observation. Identical content for the same entity only
// bumps the observation counters; changed content is kept as a new version.
func PutRaw(ctx context.Context, db DB, r Raw) error {
	data, err := canonicalRedactedJSON(r.Payload)
	if err != nil {
		return fmt.Errorf("storage: encode raw %s/%s: %w", r.EntityKind, r.EntityKey, err)
	}
	sum := sha256.Sum256(data)
	var run any
	if r.RunID != 0 {
		run = r.RunID
	}
	_, err = db.Exec(ctx, `
		INSERT INTO raw_payload (source, entity_kind, entity_key, endpoint, schema_version, content_hash, payload,
		                         first_observed_at, last_observed_at, first_run_id, last_run_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$8,$9,$9)
		ON CONFLICT (source, entity_kind, entity_key, content_hash) DO UPDATE
		SET last_observed_at = GREATEST(raw_payload.last_observed_at, EXCLUDED.last_observed_at),
		    observations     = raw_payload.observations + 1,
		    last_run_id      = COALESCE(EXCLUDED.last_run_id, raw_payload.last_run_id)`,
		r.Source, r.EntityKind, r.EntityKey, r.Endpoint, r.SchemaVersion, hex.EncodeToString(sum[:]), data,
		r.ObservedAt.UTC(), run)
	if err != nil {
		return fmt.Errorf("storage: put raw %s/%s: %w", r.EntityKind, r.EntityKey, err)
	}
	return nil
}

// canonicalRedactedJSON encodes v with sorted object keys (a stable basis for content hashing) and scrubs
// every string VALUE through the redactor. Scrubbing happens on decoded values, never on the encoded text,
// so the result is always valid JSON. Payload structs carry no credentials; this is defence in depth.
func canonicalRedactedJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return nil, err
	}
	return json.Marshal(scrub(tree))
}

func scrub(v any) any {
	switch x := v.(type) {
	case string:
		return redact.String(x)
	case []any:
		for i := range x {
			x[i] = scrub(x[i])
		}
		return x
	case map[string]any:
		for k, val := range x {
			x[k] = scrub(val)
		}
		return x
	}
	return v
}

// Audit records an operator action that changes interpretation.
func Audit(ctx context.Context, db DB, actor, action, subject string, detail any) error {
	b, err := canonicalRedactedJSON(detail)
	if err != nil {
		return err
	}
	_, err = db.Exec(ctx, `INSERT INTO audit_log (actor, action, subject, detail) VALUES ($1,$2,$3,$4)`, actor, action, subject, b)
	return err
}

// Coverage is one source/scope/stream freshness row.
type Coverage struct {
	Source, ScopeKey, Stream, Label string
	Status, Detail                  string
	DataThrough                     *time.Time
	Success                         bool // sets last_success_at
	At                              time.Time
	SampleSize                      *int64
	Gaps                            int64
	RunID                           int64
}

// PutCoverage upserts a coverage row; a failed attempt keeps the previous success time and data-through.
func PutCoverage(ctx context.Context, db DB, c Coverage) error {
	var success any
	if c.Success {
		success = c.At.UTC()
	}
	var run any
	if c.RunID != 0 {
		run = c.RunID
	}
	_, err := db.Exec(ctx, `
		INSERT INTO coverage (source, scope_key, stream, label, status, detail, data_through, last_success_at,
		                      last_attempt_at, sample_size, gaps, run_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		ON CONFLICT (source, scope_key, stream) DO UPDATE
		SET label = EXCLUDED.label, status = EXCLUDED.status, detail = EXCLUDED.detail,
		    data_through    = GREATEST(EXCLUDED.data_through, coverage.data_through), -- never moves backwards; NULL keeps the old value
		    last_success_at = COALESCE(EXCLUDED.last_success_at, coverage.last_success_at),
		    last_attempt_at = EXCLUDED.last_attempt_at,
		    sample_size     = COALESCE(EXCLUDED.sample_size, coverage.sample_size),
		    gaps = EXCLUDED.gaps, run_id = COALESCE(EXCLUDED.run_id, coverage.run_id)`,
		c.Source, c.ScopeKey, c.Stream, c.Label, c.Status, truncate(redact.String(c.Detail), 500),
		c.DataThrough, success, c.At.UTC(), c.SampleSize, c.Gaps, run)
	return err
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// SanitiseError turns an error into a short, redacted message suitable for storage.
func SanitiseError(err error) string {
	if err == nil {
		return ""
	}
	return truncate(redact.String(err.Error()), 1000)
}
