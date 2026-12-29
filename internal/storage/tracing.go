package storage

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

// dbStats accumulates database timings so that runs can report where time went.
type dbStats struct {
	statements atomic.Int64
	nanos      atomic.Int64
}

type traceStart struct{}

// tracer measures every statement, batch and COPY sent through the pool.
type tracer struct{ s *dbStats }

func (t tracer) begin(ctx context.Context) context.Context {
	return context.WithValue(ctx, traceStart{}, time.Now())
}

func (t tracer) end(ctx context.Context) {
	if start, ok := ctx.Value(traceStart{}).(time.Time); ok {
		t.s.statements.Add(1)
		t.s.nanos.Add(int64(time.Since(start)))
	}
}

func (t tracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return t.begin(ctx)
}
func (t tracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) { t.end(ctx) }
func (t tracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return t.begin(ctx)
}
func (t tracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData)     {}
func (t tracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchEndData) { t.end(ctx) }
func (t tracer) TraceCopyFromStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceCopyFromStartData) context.Context {
	return t.begin(ctx)
}
func (t tracer) TraceCopyFromEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceCopyFromEndData) {
	t.end(ctx)
}

// DBStats is a snapshot of database activity through this store.
type DBStats struct {
	Statements int64
	Total      time.Duration
}

// Stats returns the cumulative database timings.
func (s *Store) Stats() DBStats {
	if s == nil || s.stats == nil {
		return DBStats{}
	}
	return DBStats{Statements: s.stats.statements.Load(), Total: time.Duration(s.stats.nanos.Load())}
}
