package orchestrator

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// StageProgress is committed work for one stage (never queued-only work).
type StageProgress struct {
	Stage          string
	Order          int
	Total          int
	Completed      int
	Running        int
	Failed         int // exhausted
	Retrying       int // failed, will be retried
	Pending        int
	Items          int64 // sum of the "items" counters reported by units (discovered records)
	LastCheckpoint *time.Time
	Started        *time.Time
}

// Status is a one-word state for display.
func (s StageProgress) Status() string {
	switch {
	case s.Total == 0:
		return "empty"
	case s.Completed == s.Total:
		return "done"
	case s.Running > 0:
		return "running"
	case s.Failed > 0 && s.Pending == 0 && s.Retrying == 0:
		return "failed"
	case s.Completed > 0 || s.Retrying > 0:
		return "in progress"
	}
	return "waiting"
}

// Progress returns per-stage counts for a run from committed unit state.
func (e *Engine) Progress(ctx context.Context, runID int64) ([]StageProgress, error) {
	rows, err := e.Store.Pool.Query(ctx, `
		SELECT stage, min(stage_order),
		       count(*),
		       count(*) FILTER (WHERE status = 'COMPLETED'),
		       count(*) FILTER (WHERE status = 'RUNNING'),
		       count(*) FILTER (WHERE status = 'FAILED' AND attempts >= max_attempts),
		       count(*) FILTER (WHERE status = 'FAILED' AND attempts < max_attempts),
		       count(*) FILTER (WHERE status = 'PENDING'),
		       COALESCE(sum(CASE WHEN jsonb_typeof(progress->'items') = 'number' THEN (progress->>'items')::bigint ELSE 0 END), 0),
		       max(completed_at), min(started_at)
		FROM work_unit WHERE run_id = $1 GROUP BY stage`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StageProgress
	for rows.Next() {
		var s StageProgress
		if err := rows.Scan(&s.Stage, &s.Order, &s.Total, &s.Completed, &s.Running, &s.Failed, &s.Retrying, &s.Pending,
			&s.Items, &s.LastCheckpoint, &s.Started); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Order < out[j].Order || (out[i].Order == out[j].Order && out[i].Stage < out[j].Stage)
	})
	return out, rows.Err()
}

// Reporter prints progress. In a terminal it redraws a block; otherwise it emits plain lines.
type Reporter struct {
	W         io.Writer
	TTY       bool
	Interval  time.Duration
	started   time.Time
	lastTotal map[string]int
	baseDone  int
	firstTick bool
	lines     int
}

// NewReporter builds a reporter.
func NewReporter(w io.Writer, tty bool, interval time.Duration) *Reporter {
	if interval <= 0 {
		interval = 2 * time.Second
		if !tty {
			interval = 30 * time.Second
		}
	}
	return &Reporter{W: w, TTY: tty, Interval: interval, started: time.Now(), lastTotal: map[string]int{}, firstTick: true}
}

// Watch reports until ctx ends, then prints a final state.
func (r *Reporter) Watch(ctx context.Context, e *Engine, run *Run) {
	t := time.NewTicker(r.Interval)
	defer t.Stop()
	r.print(ctx, e, run)
	for {
		select {
		case <-ctx.Done():
			r.print(context.WithoutCancel(ctx), e, run)
			return
		case <-t.C:
			r.print(ctx, e, run)
		}
	}
}

func fmtDur(d time.Duration) string {
	d = d.Round(time.Second)
	h, m, s := int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60
	if h > 0 {
		return fmt.Sprintf("%dh%02dm%02ds", h, m, s)
	}
	if m > 0 {
		return fmt.Sprintf("%dm%02ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

func (r *Reporter) print(ctx context.Context, e *Engine, run *Run) {
	stages, err := e.Progress(ctx, run.ID)
	if err != nil {
		return
	}
	done := 0
	for _, s := range stages {
		done += s.Completed
	}
	if r.firstTick {
		r.baseDone = done // work committed before this process started is not throughput
		r.firstTick = false
	}
	elapsed := time.Since(r.started)
	rate := 0.0
	if elapsed > 0 {
		rate = float64(done-r.baseDone) / elapsed.Minutes()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "run %d (%s) cutoff %s | elapsed %s | %.1f units/min\n", run.ID, run.Mode,
		run.Cutoff.UTC().Format("2006-01-02T15:04:05Z"), fmtDur(elapsed), rate)
	for _, s := range stages {
		grow := ""
		if prev, ok := r.lastTotal[s.Stage]; ok && s.Total > prev {
			grow = fmt.Sprintf(" (denominator grew +%d)", s.Total-prev)
		}
		r.lastTotal[s.Stage] = s.Total
		items := ""
		if s.Items > 0 {
			items = fmt.Sprintf(" | %d records", s.Items)
		}
		fail := ""
		if s.Failed > 0 || s.Retrying > 0 {
			fail = fmt.Sprintf(" | failed %d, retrying %d", s.Failed, s.Retrying)
		}
		last := "-"
		if s.LastCheckpoint != nil {
			last = s.LastCheckpoint.UTC().Format("15:04:05Z")
		}
		fmt.Fprintf(&b, "  %-16s %-11s %d/%d%s%s%s | last checkpoint %s\n", s.Stage, s.Status(), s.Completed, s.Total, grow, items, fail, last)
	}
	if len(stages) == 0 {
		b.WriteString("  (planning: totals not known yet)\n")
	}
	out := b.String()
	if r.TTY {
		if r.lines > 0 {
			fmt.Fprintf(r.W, "\x1b[%dA\x1b[J", r.lines)
		}
		r.lines = strings.Count(out, "\n")
	}
	io.WriteString(r.W, out)
}
