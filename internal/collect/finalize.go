package collect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/config"
	"ee-analytics/internal/orchestrator"
	"ee-analytics/internal/storage"
)

// ---------------------------------------------------------------- SonarQube

func (d *Deps) repoByNameOrID(ctx context.Context, db storage.DB, ref string) (int64, error) {
	var id int64
	err := db.QueryRow(ctx, `SELECT id FROM repo WHERE org = $1 AND (ado_repo_id = lower($2) OR name = $2) ORDER BY (ado_repo_id = lower($2)) DESC LIMIT 1`,
		d.ADOOrg, ref).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("repository %q is not a discovered repository of the configured project", ref)
	}
	return id, err
}

// handleSonar stores the analysis history of one mapped SonarQube project branch.
func (d *Deps) handleSonar(ctx context.Context, uc *orchestrator.UnitContext) error {
	var p config.SonarProject
	if err := uc.Params(&p); err != nil {
		return orchestrator.Permanent(err)
	}
	repoID, err := d.repoByNameOrID(ctx, d.Store.Pool, p.Repository)
	if err != nil {
		return orchestrator.Permanent(fmt.Errorf("sonar.projects %s: %w", p.ProjectKey, err))
	}
	hist, err := d.Sonar.History(ctx, p.ProjectKey, p.Branch)
	if err != nil {
		return err
	}
	at := d.now()
	source := d.Cfg.Sonar.BaseURL
	rows := make([]storage.SonarAnalysis, 0, len(hist))
	var last *time.Time
	for _, a := range hist {
		if !a.Date.Before(uc.Run.Cutoff) {
			continue
		}
		rows = append(rows, storage.SonarAnalysis{Source: source, ProjectKey: p.ProjectKey, Branch: p.Branch, AnalysisID: a.Key, Revision: a.Revision,
			AnalysedAt: a.Date, CoveragePct: a.Coverage, TestSuccessPct: a.TestSuccessPct, LinesToCover: a.LinesToCover,
			UncoveredLines: a.UncoveredLines, Tests: a.Tests, TestFailures: a.TestFailures, TestErrors: a.TestErrors})
		t := a.Date
		last = &t
	}
	n := int64(len(rows))
	return uc.Complete(ctx, progress{Items: n}, func(tx pgx.Tx) error {
		if err := storage.MapSonarProject(ctx, tx, source, p.ProjectKey, p.Branch, repoID, "config"); err != nil {
			return err
		}
		if err := storage.SaveSonarAnalyses(ctx, tx, rows, at); err != nil {
			return err
		}
		status, detail := "OK", ""
		if n == 0 {
			status, detail = "EMPTY", "project has no analyses"
		}
		return storage.PutCoverage(ctx, tx, storage.Coverage{Source: SrcSonar, ScopeKey: p.ProjectKey + "@" + p.Branch, Stream: "analyses",
			Label: "SonarQube " + p.ProjectKey, Status: status, Detail: detail, DataThrough: last, Success: true, At: at, SampleSize: &n, RunID: uc.Run.ID})
	})
}

// ---------------------------------------------------------------- security feed (approved export file)

// FeedFile is the documented JSON layout of an approved findings export.
type FeedFile struct {
	ObservedAt string        `json:"observed_at"` // RFC3339; when the inventory was taken
	Complete   bool          `json:"complete"`    // false = partial export (never read as "no other findings")
	Scope      string        `json:"scope"`       // free label, e.g. "Zodiac default branches"
	Findings   []FeedFinding `json:"findings"`
}

// FeedFinding is one finding of the export. Secret findings must not contain the secret.
type FeedFinding struct {
	ID         string         `json:"id"`
	Repository string         `json:"repository"` // ADO repository id or exact name; "" = not repository-specific
	Category   string         `json:"category"`   // sast | dependency | secret
	Severity   string         `json:"severity"`   // critical | high | medium | low | info
	Status     string         `json:"status"`     // open | fixed | mitigated | dismissed
	DetectedAt string         `json:"detected_at"`
	FixedAt    string         `json:"fixed_at"`
	Metadata   map[string]any `json:"metadata"`
}

func optTime(s string) (*time.Time, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	t, err := config.ParseTime(s)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// handleSecurityFeed imports one approved findings export. The file stays on company infrastructure;
// nothing is fetched from or sent to a third party.
func (d *Deps) handleSecurityFeed(ctx context.Context, uc *orchestrator.UnitContext) error {
	var f config.SecurityFeed
	if err := uc.Params(&f); err != nil {
		return orchestrator.Permanent(err)
	}
	path := f.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(d.Cfg.BaseDir(), path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return orchestrator.Permanent(fmt.Errorf("security feed %s: %w", f.Source, err))
	}
	var file FeedFile
	if err := json.Unmarshal(data, &file); err != nil {
		return orchestrator.Permanent(fmt.Errorf("security feed %s: invalid JSON: %w", f.Source, err))
	}
	observed, err := config.ParseTime(file.ObservedAt)
	if err != nil {
		return orchestrator.Permanent(fmt.Errorf("security feed %s: observed_at: %w", f.Source, err))
	}
	allowed := map[string]bool{}
	for _, c := range f.Categories {
		allowed[c] = true
	}
	var findings []storage.Finding
	for _, x := range file.Findings {
		if x.ID == "" {
			return orchestrator.Permanent(fmt.Errorf("security feed %s: finding without id", f.Source))
		}
		if !allowed[x.Category] {
			return orchestrator.Permanent(fmt.Errorf("security feed %s: finding %s has category %q which the feed is not declared to cover", f.Source, x.ID, x.Category))
		}
		row := storage.Finding{Source: f.Source, FindingID: x.ID, Category: x.Category, Severity: strings.ToLower(x.Severity),
			Status: strings.ToLower(x.Status), Metadata: x.Metadata}
		if row.Severity == "" {
			row.Severity = "unknown"
		}
		if row.DetectedAt, err = optTime(x.DetectedAt); err != nil {
			return orchestrator.Permanent(fmt.Errorf("security feed %s: finding %s detected_at: %w", f.Source, x.ID, err))
		}
		if row.FixedAt, err = optTime(x.FixedAt); err != nil {
			return orchestrator.Permanent(fmt.Errorf("security feed %s: finding %s fixed_at: %w", f.Source, x.ID, err))
		}
		if x.Repository != "" {
			id, rerr := d.repoByNameOrID(ctx, d.Store.Pool, x.Repository)
			if rerr != nil {
				return orchestrator.Permanent(fmt.Errorf("security feed %s: finding %s: %w", f.Source, x.ID, rerr))
			}
			row.RepoID = &id
		}
		findings = append(findings, row)
	}
	at := d.now()
	n := int64(len(findings))
	scope := file.Scope
	if scope == "" {
		scope = "org"
	}
	return uc.Complete(ctx, progress{Items: n}, func(tx pgx.Tx) error {
		if err := storage.SaveFindingsFeed(ctx, tx, f.Source, scope, f.Categories, findings, file.Complete, observed); err != nil {
			return err
		}
		status, detail := "OK", "categories: "+strings.Join(f.Categories, ", ")
		if !file.Complete {
			status, detail = "PARTIAL", "export is marked incomplete; "+detail
		}
		return storage.PutCoverage(ctx, tx, storage.Coverage{Source: SrcSecurity, ScopeKey: f.Source, Stream: "findings", Label: "Security feed " + f.Source,
			Status: status, Detail: detail, DataThrough: &observed, Success: true, At: at, SampleSize: &n, RunID: uc.Run.ID})
	})
}

// ---------------------------------------------------------------- teams

// applyTeams stores the configured teams. A lead is accepted only when the configured value matches
// exactly one person by Entra object id, e-mail or UPN; display names are never matched.
func (d *Deps) applyTeams(ctx context.Context, tx pgx.Tx) error {
	site := d.Site()
	var defs []storage.TeamDef
	for _, t := range d.Cfg.Teams {
		def := storage.TeamDef{Key: t.Key, Name: t.Name, LeadHint: t.LeadHint, Provenance: "config"}
		if def.Name == "" {
			def.Name = t.Key
		}
		if lead := strings.TrimSpace(t.Lead); lead != "" && !config.IsPlaceholder(lead) {
			rows, err := tx.Query(ctx, `SELECT object_id FROM person WHERE object_id = lower($1) OR lower(mail) = lower($1) OR lower(upn) = lower($1)`, lead)
			if err != nil {
				return err
			}
			ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			switch len(ids) {
			case 1:
				def.LeadObjectID, def.Provenance = ids[0], "config: lead verified against the directory snapshot"
			case 0:
				def.Provenance = "config: lead not found in the directory snapshot (team has no organisation node yet)"
			default:
				def.Provenance = "config: lead is ambiguous (matches several people); not applied"
			}
		} else {
			def.Provenance = "config: lead not configured (team has no organisation node)"
		}
		var from *time.Time
		if t.EffectiveFrom != "" {
			ts, err := config.ParseTime(t.EffectiveFrom)
			if err != nil {
				return err
			}
			from = &ts
		}
		for _, m := range t.JiraModuleIDs {
			def.Scopes = append(def.Scopes, storage.TeamScope{Kind: "jira_module", Site: site, ExternalID: m, EffectiveFrom: from})
		}
		for _, m := range t.QAModuleIDs {
			def.Scopes = append(def.Scopes, storage.TeamScope{Kind: "qa_module", Site: site, ExternalID: m, EffectiveFrom: from})
		}
		for _, key := range t.JiraProjects {
			var pid string
			err := tx.QueryRow(ctx, `SELECT project_id FROM jira_project WHERE site = $1 AND upper(key) = upper($2)`, site, key).Scan(&pid)
			if errors.Is(err, pgx.ErrNoRows) {
				continue // unknown project: mapping stays absent rather than guessed
			}
			if err != nil {
				return err
			}
			def.Scopes = append(def.Scopes, storage.TeamScope{Kind: "jira_project", Site: site, ExternalID: pid, EffectiveFrom: from})
		}
		defs = append(defs, def)
	}
	return storage.SaveTeams(ctx, tx, defs)
}

// ApplyTeams stores the configured teams outside a run (used by `recompute`).
func (d *Deps) ApplyTeams(ctx context.Context) error {
	return d.Store.Tx(ctx, func(tx pgx.Tx) error { return d.applyTeams(ctx, tx) })
}

// ---------------------------------------------------------------- validation and checkpoint hand-over

type chainState struct {
	chain, source       string
	total, done, failed int
	firstErr            string
}

func (c chainState) complete() bool { return c.total > 0 && c.done == c.total }

func (c chainState) statusDetail() (string, string) {
	switch {
	case c.complete():
		return "OK", ""
	case c.done > 0:
		return "PARTIAL", fmt.Sprintf("%d of %d steps completed; first failure: %s", c.done, c.total, c.firstErr)
	default:
		return "FAILED", c.firstErr
	}
}

// handleHandover runs after every collection unit is terminal. For each scope it publishes coverage and,
// only when all of that scope's units completed, moves the scope's checkpoint to the run cutoff in the same
// transaction (fenced by the run lock). A failed scope keeps its previous checkpoint and is reported as
// failed or partial — never as empty — while the other scopes progress independently.
func (d *Deps) handleHandover(ctx context.Context, uc *orchestrator.UnitContext) error {
	run := uc.Run
	rows, err := d.Store.Pool.Query(ctx, `
		SELECT chain, min(source), count(*), count(*) FILTER (WHERE status = 'COMPLETED'),
		       count(*) FILTER (WHERE status = 'FAILED'), COALESCE(min(error) FILTER (WHERE status = 'FAILED'), '')
		FROM work_unit WHERE run_id = $1 AND NOT barrier GROUP BY chain ORDER BY chain`, run.ID)
	if err != nil {
		return err
	}
	chains, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (chainState, error) {
		var c chainState
		err := r.Scan(&c.chain, &c.source, &c.total, &c.done, &c.failed, &c.firstErr)
		return c, err
	})
	if err != nil {
		return err
	}
	at := d.now()
	advanced := 0
	err = uc.Complete(ctx, nil, func(tx pgx.Tx) error {
		if err := d.applyTeams(ctx, tx); err != nil {
			return err
		}
		for _, c := range chains {
			switch {
			case strings.HasPrefix(c.chain, "ado:repo:"):
				ok, err := d.handoverRepo(ctx, tx, uc, c, at)
				if err != nil {
					return err
				}
				if ok {
					advanced++
				}
			case strings.HasPrefix(c.chain, "jira:"):
				ok, err := d.handoverJiraScope(ctx, tx, uc, c, at)
				if err != nil {
					return err
				}
				if ok {
					advanced++
				}
			default:
				if c.complete() {
					continue // the unit published its own coverage on success
				}
				status, detail := c.statusDetail()
				var cov storage.Coverage
				switch {
				case c.chain == "org":
					cov = storage.Coverage{Source: SrcGraph, ScopeKey: "org", Stream: StreamOrg, Label: "Organisation hierarchy"}
				case c.chain == "ado":
					cov = storage.Coverage{Source: SrcADO, ScopeKey: "project:" + d.Cfg.ADO.Project, Stream: "repositories", Label: "Repository discovery (" + d.Cfg.ADO.Project + ")"}
				case c.chain == "jira":
					cov = storage.Coverage{Source: SrcJira, ScopeKey: "site", Stream: "projects", Label: "JIRA project discovery"}
				case strings.HasPrefix(c.chain, "sonar:"):
					key := strings.TrimPrefix(c.chain, "sonar:")
					cov = storage.Coverage{Source: SrcSonar, ScopeKey: key, Stream: "analyses", Label: "SonarQube " + key}
				case strings.HasPrefix(c.chain, "security:"):
					key := strings.TrimPrefix(c.chain, "security:")
					cov = storage.Coverage{Source: SrcSecurity, ScopeKey: key, Stream: "findings", Label: "Security feed " + key}
				case strings.HasPrefix(c.chain, scanChainPrefix):
					rid := strings.TrimPrefix(c.chain, scanChainPrefix)
					var name string
					if err := tx.QueryRow(ctx, `SELECT name FROM repo WHERE org = $1 AND ado_repo_id = $2`, d.ADOOrg, rid).Scan(&name); err != nil {
						return err
					}
					cov = storage.Coverage{Source: SrcADO, ScopeKey: repoScope(rid), Stream: StreamScans, Label: name}
				default:
					continue
				}
				cov.Status, cov.Detail, cov.At, cov.RunID = status, detail, at, run.ID
				if err := storage.PutCoverage(ctx, tx, cov); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	uc.Log.Info("hand-over complete", "scopes", len(chains), "checkpoints_advanced", advanced)
	return nil
}

func (d *Deps) handoverRepo(ctx context.Context, tx pgx.Tx, uc *orchestrator.UnitContext, c chainState, at time.Time) (bool, error) {
	run := uc.Run
	adoID := strings.TrimPrefix(c.chain, "ado:repo:")
	scope := repoScope(adoID)
	var repoID int64
	var name string
	if err := tx.QueryRow(ctx, `SELECT id, name FROM repo WHERE org = $1 AND ado_repo_id = $2`, d.ADOOrg, adoID).Scan(&repoID, &name); err != nil {
		return false, err
	}
	var prs, noDetail int64
	if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE detail_status <> 'COMPLETE') FROM pull_request WHERE repo_id = $1`, repoID).
		Scan(&prs, &noDetail); err != nil {
		return false, err
	}
	// Pull-request hand-over depends on the listing, branch and detail units only: a clone that keeps failing must
	// not force a full re-listing and re-fetch of every PR on each sync.
	var prUnits, prDone int
	var prErr string
	if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE status = 'COMPLETED'), COALESCE(min(error) FILTER (WHERE status = 'FAILED'), '')
		FROM work_unit WHERE run_id = $1 AND chain = $2 AND kind = ANY($3)`, run.ID, c.chain, []string{KindADOPRs, KindADOBranch, KindADODetail}).
		Scan(&prUnits, &prDone, &prErr); err != nil {
		return false, err
	}
	prChain := chainState{chain: c.chain, total: prUnits, done: prDone, firstErr: prErr}
	if prErr == "" && !prChain.complete() {
		prChain.firstErr = "not run (an earlier step of this repository failed)"
	}
	status, detail := prChain.statusDetail()
	if status == "OK" && noDetail > 0 {
		detail = fmt.Sprintf("%d pull requests without retrievable review history", noDetail)
	}
	cov := storage.Coverage{Source: SrcADO, ScopeKey: scope, Stream: StreamPRs, Label: name, Status: status, Detail: detail, At: at,
		SampleSize: &prs, Gaps: noDetail, RunID: run.ID}
	if prChain.complete() && run.AdvancesCheckpoints() {
		cutoff := run.Cutoff
		cov.DataThrough, cov.Success = &cutoff, true // only a run that brings the scope up to its cutoff refreshes "data through"
	}
	if err := storage.PutCoverage(ctx, tx, cov); err != nil {
		return false, err
	}
	// Commit / line-statistics coverage from the clone state.
	var fetch, fetchErr string
	var commits, unmeasured int64
	err := tx.QueryRow(ctx, `SELECT fetch_status, fetch_error FROM repo_git_state WHERE repo_id = $1`, repoID).Scan(&fetch, &fetchErr)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if err := tx.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE s.status IS DISTINCT FROM 'MEASURED')
		FROM commit_ref r LEFT JOIN commit_stat s ON s.repo_id = r.repo_id AND s.sha = r.sha
		WHERE r.repo_id = $1 AND r.removed_at IS NULL`, repoID).Scan(&commits, &unmeasured); err != nil {
		return false, err
	}
	gc := storage.Coverage{Source: SrcADO, ScopeKey: scope, Stream: StreamGit, Label: name, At: at, SampleSize: &commits, Gaps: unmeasured, RunID: run.ID}
	// The stored clone state may be older than this run: the Git step only refreshed it if it completed here.
	var gitUnits, gitDone int
	var gitErr string
	if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE status = 'COMPLETED'), COALESCE(min(error) FILTER (WHERE status = 'FAILED'), '')
		FROM work_unit WHERE run_id = $1 AND chain = $2 AND kind = $3`, run.ID, c.chain, KindGit).Scan(&gitUnits, &gitDone, &gitErr); err != nil {
		return false, err
	}
	gitRefreshed := gitUnits > 0 && gitDone == gitUnits
	if fetch == "" {
		var repoStatus string
		if err := tx.QueryRow(ctx, `SELECT status FROM repo WHERE id = $1`, repoID).Scan(&repoStatus); err != nil {
			return false, err
		}
		if repoStatus == "EMPTY" {
			fetch, fetchErr = "EMPTY", "no default branch (empty repository)"
		}
	}
	switch fetch {
	case "OK":
		gc.Status = "OK"
		if unmeasured > 0 {
			gc.Status, gc.Detail = "PARTIAL", fmt.Sprintf("%d commits without line statistics", unmeasured)
		}
		if gitRefreshed {
			// A fetch always brings every ref, whatever the run mode, so a completed Git step is a real refresh.
			cutoff := run.Cutoff
			gc.DataThrough, gc.Success = &cutoff, true
			break
		}
		// The clone was fetched by an earlier run only: keep the previous "data through" and say why it did not move.
		why := "the Git step did not run (an earlier step of this repository failed)"
		if gitErr != "" {
			why = "the Git step failed: " + gitErr
		}
		gc.Status = "PARTIAL"
		if gc.Detail != "" {
			gc.Detail += "; "
		}
		gc.Detail += "clone not refreshed in this run: " + why
	case "EMPTY":
		gc.Status, gc.Detail = "EMPTY", fetchErr
	case "DISABLED":
		gc.Status, gc.Detail = "UNAVAILABLE", "native Git fallback disabled: commit and LOC measures unavailable"
	case "FAILED":
		gc.Status, gc.Detail = "FAILED", fetchErr
	default:
		gc.Status, gc.Detail = "PENDING", "clone not processed yet"
	}
	if err := storage.PutCoverage(ctx, tx, gc); err != nil {
		return false, err
	}
	if !prChain.complete() {
		return false, nil
	}
	cp, err := orchestrator.GetCheckpoint(ctx, tx, SrcADO, scope, StreamPRs)
	if err != nil {
		return false, err
	}
	backfill := cp == nil || run.Mode == orchestrator.ModeBackfill
	if err := uc.AdvanceCheckpoint(ctx, tx, orchestrator.ScopeLockKey(SrcADO), SrcADO, scope, StreamPRs, backfill); err != nil {
		return false, err
	}
	// A complete listing of every PR of the repository is a reconciliation (backfill, new scope or periodic).
	var fullListing bool
	if err := tx.QueryRow(ctx, `SELECT COALESCE(bool_or((params->>'full')::boolean), false) FROM work_unit
		WHERE run_id = $1 AND chain = $2 AND kind = $3`, run.ID, c.chain, KindADOPRs).Scan(&fullListing); err != nil {
		return false, err
	}
	if fullListing {
		if err := uc.MarkReconciled(ctx, tx, SrcADO, scope, StreamPRs); err != nil {
			return false, err
		}
	}
	return run.AdvancesCheckpoints(), nil
}

func (d *Deps) handoverJiraScope(ctx context.Context, tx pgx.Tx, uc *orchestrator.UnitContext, c chainState, at time.Time) (bool, error) {
	run := uc.Run
	scope := strings.TrimPrefix(c.chain, "jira:")
	site := d.Site()
	stream, label := StreamIssues, "JIRA bugs: "+scope
	var total, gaps int64
	if scope == "qa" {
		stream, label = StreamTests, "QA test inventory"
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM qa_test_case WHERE site = $1 AND in_scope`, site).Scan(&total); err != nil {
			return false, err
		}
	} else if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE history_status <> 'COMPLETE') FROM jira_issue
		WHERE site = $1 AND $2 = ANY(scopes) AND in_scope AND is_bug`, site, scope).Scan(&total, &gaps); err != nil {
		return false, err
	}
	status, detail := c.statusDetail()
	if status == "OK" && gaps > 0 {
		detail = fmt.Sprintf("%d bugs with incomplete status history", gaps)
	}
	cov := storage.Coverage{Source: SrcJira, ScopeKey: scope, Stream: stream, Label: label, Status: status, Detail: detail, At: at,
		SampleSize: &total, Gaps: gaps, RunID: run.ID}
	if c.complete() {
		if run.AdvancesCheckpoints() {
			cutoff := run.Cutoff
			cov.DataThrough, cov.Success = &cutoff, true
		}
		if total == 0 {
			cov.Status, cov.Detail = "EMPTY", "search completed and returned no issues"
		}
	}
	if err := storage.PutCoverage(ctx, tx, cov); err != nil {
		return false, err
	}
	if !c.complete() {
		return false, nil
	}
	cp, err := orchestrator.GetCheckpoint(ctx, tx, SrcJira, scope, stream)
	if err != nil {
		return false, err
	}
	backfill := cp == nil || run.Mode == orchestrator.ModeBackfill
	if err := uc.AdvanceCheckpoint(ctx, tx, orchestrator.ScopeLockKey(SrcJira), SrcJira, scope, stream, backfill); err != nil {
		return false, err
	}
	if backfill {
		// An inception backfill by creation windows is a complete inventory.
		if err := uc.MarkReconciled(ctx, tx, SrcJira, scope, stream); err != nil {
			return false, err
		}
	}
	if backfill && run.AdvancesCheckpoints() && scope != "qa" {
		// A completed inception backfill of a configured search covers every project visible at its cutoff.
		for _, s := range d.Cfg.Jira.BugScopes {
			if s.Name == scope {
				if _, err := tx.Exec(ctx, `UPDATE jira_project SET backfill_cutoff = $2 WHERE site = $1 AND status = 'ACTIVE' AND backfill_cutoff IS NULL`,
					site, run.Cutoff); err != nil {
					return false, err
				}
			}
		}
	}
	return run.AdvancesCheckpoints(), nil
}

// handleMetrics recomputes and publishes the derived layer for the run cutoff.
func (d *Deps) handleMetrics(ctx context.Context, uc *orchestrator.UnitContext) error {
	if d.Metrics == nil {
		return uc.Complete(ctx, progress{Note: "metrics not configured"}, nil)
	}
	// The reporting cutoff never moves backwards (resuming an old run must not supersede newer metrics), and a run
	// that does not advance checkpoints (explicit window, probe) keeps the published cutoff: it re-read old data,
	// it did not bring the sources up to "now".
	cutoff := uc.Run.Cutoff
	var published *time.Time
	if err := d.Store.Pool.QueryRow(ctx, `SELECT max(cutoff) FROM metric_run WHERE status = 'PUBLISHED'`).Scan(&published); err != nil {
		return err
	}
	if published != nil && (published.After(cutoff) || !uc.Run.AdvancesCheckpoints()) {
		cutoff = *published
	}
	id, err := d.Metrics(ctx, cutoff, fmt.Sprintf("run:%d", uc.Run.ID))
	if err != nil {
		return fmt.Errorf("metrics: %w", err)
	}
	return uc.Complete(ctx, progress{Note: fmt.Sprintf("metric run %d published", id)}, nil)
}
