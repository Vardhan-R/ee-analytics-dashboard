package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/storage"
)

// ErrNoPublishedRun means metrics have never been computed.
var ErrNoPublishedRun = errors.New("metrics: no published metric run (run `scraper recompute` after collecting data)")

// PersonNode is one member of the pinned organisation snapshot.
type PersonNode struct {
	ID          int64
	Name, Title string
	ManagerID   *int64
	Depth       int
	Children    []*PersonNode
	Descendants int // everyone below this node
	Actor       int // actor index of this person
	InTotals    bool
}

// ActorInfo is a classified contributor (a person of the subtree, or an outside/unmatched/bot actor).
type ActorInfo struct {
	Key, Class, Label, Method string
	PersonID                  int64 // 0 when not a snapshot person
	Candidates                []int64
}

// Cell is the additive activity of one actor in one UTC month in one repository. Every person- and
// subtree-level number is a fold over cells, so roll-ups reconcile by construction.
type Cell struct {
	Actor int
	Month int
	Repo  int64

	Commits, LOCMeasured, LOCOversize, LOCUnavailable int
	Added, Removed                                    int64

	Authored, Completed, Merged                               int
	Cycle                                                     []int64
	ReviewedPRs, RevisionSum, OneRevision, RevisionIncomplete int

	Participations, Approvals, Comments int

	QualPRs, QualLOCMeasured int
	QualAdded, QualRemoved   int64
	QualReviewKnown          int
	QualMeanSum              float64
	QualMaxSum               int
	ScanCompared             int
	ScanNew                  map[string]int
}

// PRFact is one pull request of the run (drill-downs).
type PRFact struct {
	ID, RepoID, Number      int64
	Actor                   int
	Status                  string
	Created                 time.Time
	Closed                  *time.Time
	Target                  string
	Completed, Merged       bool
	MergeEvidence           string
	ReviewedRevisions       *int
	RevisionStatus          string
	Qualifying              bool
	QualifyNote, ContribRef string
	LOCStatus               string
	LOCAdded, LOCRemoved    *int64
	ReviewStatus            string
	Commenters, Sum, Max    *int
	MaterialRevisions       *int
	CycleSeconds            *int64
	IndependentApproval     bool // approved by a human other than the creator; required for completed / merged / cycle
	Scan                    *ScanFact
	CommenterRounds         []CommenterFact
}

// CommenterFact is R_c for one commenter of a qualifying PR.
type CommenterFact struct {
	Actor                              int
	Rounds, Threads, ByContext, ByTime int
	Ambiguous                          bool
}

// ScanFact is the Veracode comparison of one qualifying PR.
type ScanFact struct {
	Status        string         `json:"status"` // COMPARED | NA
	Reason        string         `json:"reason,omitempty"`
	Method        string         `json:"method,omitempty"`
	Subset        string         `json:"subset,omitempty"`
	PRScanSHA     string         `json:"pr_scan_sha,omitempty"`
	BaselineSHA   string         `json:"baseline_sha,omitempty"`
	NewTotal      *int           `json:"new_total"`
	NewBySeverity map[string]int `json:"new_by_severity,omitempty"`
}

// BugFact is one bug as of the cutoff.
type BugFact struct {
	Site, ID, Key, ProjectID string
	Created                  time.Time
	State                    string
	ResolvedAt               *time.Time
	Eligible                 bool
	Exclusion                string
	Complete                 bool
	IncompleteReason         string
	Running, Elapsed         *int64
	ReopenCount              *int
	QADetected               *bool
	Modules                  []string // nil = unknown
	Priority, StatusName     string
}

// TestFact is one QA test case of the inventory.
type TestFact struct {
	ID, Key string
	Modules []string
	Active  bool
	Class   string
}

// AnalysisFact is one repository analysis.
type AnalysisFact struct {
	RepoID     int64
	At         time.Time
	Coverage   *float64
	Tests      *int64
	PassPct    *float64
	ProjectKey string
}

// FindingFact is one lifecycle security finding.
type FindingFact struct {
	Source, ID                 string
	RepoID                     *int64
	Category, Severity, Status string
	Detected, Fixed            *time.Time
}

// Dataset is a published metric run loaded into memory.
type Dataset struct {
	RunID       int64
	Version     string
	ConfigHash  string
	Cutoff      time.Time
	PublishedAt time.Time
	IncludeRoot bool
	Digest      string
	Context     Context

	Root    *PersonNode
	People  map[int64]*PersonNode
	Actors  []ActorInfo
	actorIx map[string]int

	Months []time.Time // contiguous UTC months from the first fact to the cutoff month
	Cells  []Cell

	PRs        []PRFact
	prsByActor map[int][]int
	Bugs       []BugFact
	Tests      []TestFact
	Analyses   []AnalysisFact
	Findings   []FindingFact
	repoByID   map[int64]*RepoInfo
}

// Repo returns the repository description.
func (d *Dataset) Repo(id int64) *RepoInfo { return d.repoByID[id] }

// MonthIndex returns the index of a month start, or -1.
func (d *Dataset) MonthIndex(t time.Time) int {
	if len(d.Months) == 0 {
		return -1
	}
	t = monthOf(t)
	i := (t.Year()-d.Months[0].Year())*12 + int(t.Month()) - int(d.Months[0].Month())
	if i < 0 || i >= len(d.Months) {
		return -1
	}
	return i
}

func (d *Dataset) actor(key, class, label, method string, person *int64) int {
	if i, ok := d.actorIx[key]; ok {
		return i
	}
	a := ActorInfo{Key: key, Class: class, Label: label, Method: method}
	if person != nil {
		a.PersonID = *person
	}
	d.Actors = append(d.Actors, a)
	d.actorIx[key] = len(d.Actors) - 1
	return len(d.Actors) - 1
}

type cellKey struct {
	actor, month int
	repo         int64
}

// LoadPublished loads the currently published metric run.
func LoadPublished(ctx context.Context, st *storage.Store) (*Dataset, error) {
	var id int64
	err := st.Pool.QueryRow(ctx, `SELECT id FROM metric_run WHERE status = 'PUBLISHED'`).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNoPublishedRun
	}
	if err != nil {
		return nil, err
	}
	return LoadRun(ctx, st, id)
}

// PublishedRunID returns the id of the published run (0 when none) — a cheap freshness probe.
func PublishedRunID(ctx context.Context, st *storage.Store) (int64, error) {
	var id int64
	err := st.Pool.QueryRow(ctx, `SELECT id FROM metric_run WHERE status = 'PUBLISHED'`).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// LoadRun loads one metric run inside a single read-only snapshot.
func LoadRun(ctx context.Context, st *storage.Store, runID int64) (*Dataset, error) {
	d := &Dataset{RunID: runID, People: map[int64]*PersonNode{}, actorIx: map[string]int{}, repoByID: map[int64]*RepoInfo{}, prsByActor: map[int][]int{}}
	err := pgx.BeginTxFunc(ctx, st.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var snapshot *int64
		var doc []byte
		var published *time.Time
		if err := tx.QueryRow(ctx, `SELECT version, config_hash, cutoff, org_snapshot_id, include_root, published_at, output_digest, context
			FROM metric_run WHERE id = $1`, runID).Scan(&d.Version, &d.ConfigHash, &d.Cutoff, &snapshot, &d.IncludeRoot, &published, &d.Digest, &doc); err != nil {
			return fmt.Errorf("metric run %d: %w", runID, err)
		}
		d.Cutoff = d.Cutoff.UTC()
		if published != nil {
			d.PublishedAt = published.UTC()
		}
		if err := json.Unmarshal(doc, &d.Context); err != nil {
			return fmt.Errorf("metric run context: %w", err)
		}
		for i := range d.Context.Repos {
			d.repoByID[d.Context.Repos[i].ID] = &d.Context.Repos[i]
		}
		if snapshot != nil {
			if err := d.loadTree(ctx, tx, *snapshot); err != nil {
				return err
			}
		}
		return d.loadFacts(ctx, tx)
	})
	if err != nil {
		return nil, err
	}
	return d, nil
}

// HiddenDisplayNames is organisation.hidden_display_names, set once at start-up (SetHiddenDisplayNames): those
// directory accounts are left out of the organisation tree of every loaded run.
var HiddenDisplayNames []string

// SetHiddenDisplayNames applies organisation.hidden_display_names to datasets loaded from now on.
func SetHiddenDisplayNames(names []string) { HiddenDisplayNames = append([]string(nil), names...) }

// hiddenNames is never nil: "x = ANY(NULL)" would hide nobody but also select nobody.
func hiddenNames(names []string) []string {
	out := []string{}
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out
}

func (d *Dataset) loadTree(ctx context.Context, tx pgx.Tx, snapshot int64) error {
	rows, err := tx.Query(ctx, `SELECT m.person_id, m.manager_person_id, m.depth, p.display_name, p.job_title
		FROM org_member m JOIN person p ON p.id = m.person_id
		WHERE m.snapshot_id = $1 AND NOT (p.display_name = ANY($2::text[])) /* organisation.hidden_display_names */
		ORDER BY m.depth, p.display_name, m.person_id`, snapshot, hiddenNames(HiddenDisplayNames))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		n := &PersonNode{}
		if err := rows.Scan(&n.ID, &n.ManagerID, &n.Depth, &n.Name, &n.Title); err != nil {
			return err
		}
		n.InTotals = n.Depth >= 1 || d.IncludeRoot
		d.People[n.ID] = n
		if n.Depth == 0 {
			d.Root = n
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	ordered := make([]*PersonNode, 0, len(d.People))
	for _, n := range d.People {
		ordered = append(ordered, n)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Name != ordered[j].Name {
			return ordered[i].Name < ordered[j].Name
		}
		return ordered[i].ID < ordered[j].ID
	})
	for _, n := range ordered {
		if n.ManagerID != nil {
			if m := d.People[*n.ManagerID]; m != nil {
				m.Children = append(m.Children, n)
			}
		}
		key, class, method := fmt.Sprintf("p:%d", n.ID), ClassSubtree, "directory"
		if !n.InTotals {
			key, class, method = fmt.Sprintf("r:%d", n.ID), ClassOutside, "root, excluded from totals by the root inclusion rule"
		}
		id := n.ID
		n.Actor = d.actor(key, class, n.Name, method, &id)
	}
	var count func(n *PersonNode) int
	count = func(n *PersonNode) int {
		total := 0
		for _, c := range n.Children {
			total += 1 + count(c)
		}
		n.Descendants = total
		return total
	}
	if d.Root != nil {
		count(d.Root)
	}
	return nil
}

func (d *Dataset) loadFacts(ctx context.Context, tx pgx.Tx) error {
	// Actors (classification of source identities); snapshot people are already registered.
	arows, err := tx.Query(ctx, `SELECT actor_key, class, person_id, method, label, candidates FROM m_actor WHERE run_id = $1 ORDER BY identity_id`, d.RunID)
	if err != nil {
		return err
	}
	for arows.Next() {
		var key, class, method, label string
		var person *int64
		var cands []int64
		if err := arows.Scan(&key, &class, &person, &method, &label, &cands); err != nil {
			arows.Close()
			return err
		}
		i := d.actor(key, class, label, method, person)
		if len(cands) > 0 {
			d.Actors[i].Candidates = cands
		}
	}
	arows.Close()
	if err := arows.Err(); err != nil {
		return err
	}

	// Month axis.
	var first *time.Time
	if err := tx.QueryRow(ctx, `SELECT min(m) FROM (
		SELECT min(month)::timestamptz AS m FROM m_commit WHERE run_id = $1 AND counted
		UNION ALL SELECT min(open_month)::timestamptz FROM m_pr WHERE run_id = $1
		UNION ALL SELECT date_trunc('month', min(created_at) AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' FROM m_bug WHERE run_id = $1) x`, d.RunID).Scan(&first); err != nil {
		return err
	}
	last := monthOf(d.Cutoff.Add(-time.Nanosecond))
	start := last
	if first != nil && monthOf(*first).Before(last) {
		start = monthOf(*first)
	}
	for m := start; !m.After(last); m = m.AddDate(0, 1, 0) {
		d.Months = append(d.Months, m)
	}

	cells := map[cellKey]*Cell{}
	cell := func(actor int, month time.Time, repo int64) *Cell {
		mi := d.MonthIndex(month)
		if mi < 0 {
			return nil
		}
		k := cellKey{actor, mi, repo}
		c := cells[k]
		if c == nil {
			c = &Cell{Actor: actor, Month: mi, Repo: repo}
			cells[k] = c
		}
		return c
	}

	crows, err := tx.Query(ctx, `SELECT actor_key, class, person_id, repo_id, month, loc_status, count(*), COALESCE(sum(added),0), COALESCE(sum(removed),0)
		FROM m_commit WHERE run_id = $1 AND counted GROUP BY actor_key, class, person_id, repo_id, month, loc_status`, d.RunID)
	if err != nil {
		return err
	}
	for crows.Next() {
		var key, class, status string
		var person *int64
		var repo int64
		var month time.Time
		var n int
		var added, removed int64
		if err := crows.Scan(&key, &class, &person, &repo, &month, &status, &n, &added, &removed); err != nil {
			crows.Close()
			return err
		}
		c := cell(d.actor(key, class, "", "", person), month, repo)
		if c == nil {
			continue
		}
		c.Commits += n
		switch status {
		case "MEASURED":
			c.LOCMeasured += n
			c.Added += added
			c.Removed += removed
		case "OVERSIZE":
			c.LOCOversize += n
		default:
			c.LOCUnavailable += n
		}
	}
	crows.Close()
	if err := crows.Err(); err != nil {
		return err
	}

	prIndex := map[int64]int{}
	prows, err := tx.Query(ctx, `SELECT pull_request_id, repo_id, pr_number, actor_key, class, person_id, status, created_at, closed_at, target_ref,
		completed, cycle_seconds, merged, merge_evidence, reviewed_revisions, revision_status, qualifying, qualify_note, contribution_ref,
		loc_status, loc_added, loc_removed, review_status, commenters, rounds_sum, rounds_max, material_revisions, independent_approval
		FROM m_pr WHERE run_id = $1 ORDER BY pull_request_id`, d.RunID)
	if err != nil {
		return err
	}
	for prows.Next() {
		var p PRFact
		var key, class string
		var person *int64
		if err := prows.Scan(&p.ID, &p.RepoID, &p.Number, &key, &class, &person, &p.Status, &p.Created, &p.Closed, &p.Target, &p.Completed,
			&p.CycleSeconds, &p.Merged, &p.MergeEvidence, &p.ReviewedRevisions, &p.RevisionStatus, &p.Qualifying, &p.QualifyNote, &p.ContribRef,
			&p.LOCStatus, &p.LOCAdded, &p.LOCRemoved, &p.ReviewStatus, &p.Commenters, &p.Sum, &p.Max, &p.MaterialRevisions,
			&p.IndependentApproval); err != nil {
			prows.Close()
			return err
		}
		p.Actor = d.actor(key, class, "", "", person)
		prIndex[p.ID] = len(d.PRs)
		d.PRs = append(d.PRs, p)
	}
	prows.Close()
	if err := prows.Err(); err != nil {
		return err
	}

	srows, err := tx.Query(ctx, `SELECT pull_request_id, status, reason, method, subset, pr_scan_sha, baseline_sha, new_total, new_by_severity
		FROM m_pr_scan WHERE run_id = $1`, d.RunID)
	if err != nil {
		return err
	}
	for srows.Next() {
		var id int64
		var s ScanFact
		var by []byte
		if err := srows.Scan(&id, &s.Status, &s.Reason, &s.Method, &s.Subset, &s.PRScanSHA, &s.BaselineSHA, &s.NewTotal, &by); err != nil {
			srows.Close()
			return err
		}
		_ = json.Unmarshal(by, &s.NewBySeverity)
		if i, ok := prIndex[id]; ok {
			sc := s
			d.PRs[i].Scan = &sc
		}
	}
	srows.Close()

	mrows, err := tx.Query(ctx, `SELECT pull_request_id, actor_key, rounds, threads, by_context, by_time, ambiguous
		FROM m_pr_commenter WHERE run_id = $1 ORDER BY pull_request_id, actor_key`, d.RunID)
	if err != nil {
		return err
	}
	for mrows.Next() {
		var id int64
		var key string
		var c CommenterFact
		if err := mrows.Scan(&id, &key, &c.Rounds, &c.Threads, &c.ByContext, &c.ByTime, &c.Ambiguous); err != nil {
			mrows.Close()
			return err
		}
		c.Actor = d.actor(key, ClassUnmatched, "", "", nil)
		if i, ok := prIndex[id]; ok {
			d.PRs[i].CommenterRounds = append(d.PRs[i].CommenterRounds, c)
		}
	}
	mrows.Close()

	for i := range d.PRs {
		p := &d.PRs[i]
		d.prsByActor[p.Actor] = append(d.prsByActor[p.Actor], i)
		if c := cell(p.Actor, p.Created, p.RepoID); c != nil {
			c.Authored++
		}
		if !p.Completed || p.Closed == nil {
			continue
		}
		c := cell(p.Actor, *p.Closed, p.RepoID)
		if c == nil {
			continue
		}
		if p.IndependentApproval { // completed / merged / cycle only count PRs approved by someone other than the creator
			c.Completed++
			if p.CycleSeconds != nil {
				c.Cycle = append(c.Cycle, *p.CycleSeconds)
			}
			if p.Merged {
				c.Merged++
			}
		}
		switch {
		case p.RevisionStatus != "COMPLETE":
			c.RevisionIncomplete++
		case p.ReviewedRevisions != nil && *p.ReviewedRevisions > 0:
			c.ReviewedPRs++
			c.RevisionSum += *p.ReviewedRevisions
			if *p.ReviewedRevisions == 1 {
				c.OneRevision++
			}
		}
		if p.Qualifying {
			c.QualPRs++
			if p.LOCStatus == "MEASURED" && p.LOCAdded != nil && p.LOCRemoved != nil {
				c.QualLOCMeasured++
				c.QualAdded += *p.LOCAdded
				c.QualRemoved += *p.LOCRemoved
			}
			if p.ReviewStatus == "COMPLETE" && p.Commenters != nil {
				c.QualReviewKnown++
				if *p.Commenters > 0 {
					c.QualMeanSum += float64(*p.Sum) / float64(*p.Commenters)
				}
				c.QualMaxSum += *p.Max
			}
			if p.Scan != nil && p.Scan.Status == "COMPARED" {
				c.ScanCompared++
				for sev, n := range p.Scan.NewBySeverity {
					if c.ScanNew == nil {
						c.ScanNew = map[string]int{}
					}
					c.ScanNew[sev] += n
				}
			}
		}
	}

	rrows, err := tx.Query(ctx, `SELECT pull_request_id, actor_key, class, person_id, approved, comments FROM m_pr_review WHERE run_id = $1`, d.RunID)
	if err != nil {
		return err
	}
	for rrows.Next() {
		var id int64
		var key, class string
		var person *int64
		var approved bool
		var comments int
		if err := rrows.Scan(&id, &key, &class, &person, &approved, &comments); err != nil {
			rrows.Close()
			return err
		}
		i, ok := prIndex[id]
		if !ok {
			continue
		}
		p := d.PRs[i]
		// Participation is attributed to the reviewer in the PR's OPENING month.
		c := cell(d.actor(key, class, "", "", person), p.Created, p.RepoID)
		if c == nil {
			continue
		}
		c.Participations++
		c.Comments += comments
		if approved {
			c.Approvals++
		}
	}
	rrows.Close()
	if err := rrows.Err(); err != nil {
		return err
	}

	d.Cells = make([]Cell, 0, len(cells))
	for _, c := range cells {
		d.Cells = append(d.Cells, *c)
	}
	sort.Slice(d.Cells, func(i, j int) bool {
		a, b := d.Cells[i], d.Cells[j]
		if a.Month != b.Month {
			return a.Month < b.Month
		}
		if a.Actor != b.Actor {
			return a.Actor < b.Actor
		}
		return a.Repo < b.Repo
	})

	brows, err := tx.Query(ctx, `SELECT site, issue_id, key, project_id, created_at, state, resolved_at, eligible, exclusion, duration_status,
		incomplete_reason, running_seconds, elapsed_seconds, reopen_count, qa_detected, module_ids, priority_name, status_name
		FROM m_bug WHERE run_id = $1 ORDER BY site, issue_id`, d.RunID)
	if err != nil {
		return err
	}
	for brows.Next() {
		var f BugFact
		var dur string
		if err := brows.Scan(&f.Site, &f.ID, &f.Key, &f.ProjectID, &f.Created, &f.State, &f.ResolvedAt, &f.Eligible, &f.Exclusion, &dur,
			&f.IncompleteReason, &f.Running, &f.Elapsed, &f.ReopenCount, &f.QADetected, &f.Modules, &f.Priority, &f.StatusName); err != nil {
			brows.Close()
			return err
		}
		f.Complete = dur == "COMPLETE"
		d.Bugs = append(d.Bugs, f)
	}
	brows.Close()
	if err := brows.Err(); err != nil {
		return err
	}

	trows, err := tx.Query(ctx, `SELECT issue_id, key, module_ids, active, class FROM m_test_case WHERE run_id = $1 ORDER BY issue_id`, d.RunID)
	if err != nil {
		return err
	}
	for trows.Next() {
		var t TestFact
		if err := trows.Scan(&t.ID, &t.Key, &t.Modules, &t.Active, &t.Class); err != nil {
			trows.Close()
			return err
		}
		d.Tests = append(d.Tests, t)
	}
	trows.Close()

	anrows, err := tx.Query(ctx, `SELECT repo_id, analysed_at, coverage_pct, tests, pass_pct, project_key FROM m_analysis WHERE run_id = $1
		ORDER BY repo_id, analysed_at`, d.RunID)
	if err != nil {
		return err
	}
	for anrows.Next() {
		var a AnalysisFact
		if err := anrows.Scan(&a.RepoID, &a.At, &a.Coverage, &a.Tests, &a.PassPct, &a.ProjectKey); err != nil {
			anrows.Close()
			return err
		}
		d.Analyses = append(d.Analyses, a)
	}
	anrows.Close()

	frows, err := tx.Query(ctx, `SELECT source, finding_id, repo_id, category, severity, status, detected_at, fixed_at FROM m_finding
		WHERE run_id = $1 ORDER BY source, finding_id`, d.RunID)
	if err != nil {
		return err
	}
	for frows.Next() {
		var f FindingFact
		if err := frows.Scan(&f.Source, &f.ID, &f.RepoID, &f.Category, &f.Severity, &f.Status, &f.Detected, &f.Fixed); err != nil {
			frows.Close()
			return err
		}
		d.Findings = append(d.Findings, f)
	}
	frows.Close()
	return frows.Err()
}
