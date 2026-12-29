package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// CIScan is the evidence of one CI scan run.
type CIScan struct {
	Source                            string
	RepoID                            int64
	BuildID                           int64
	DefinitionID                      int
	DefinitionName, Reason            string
	PRNumber                          int64 // 0 = not a PR run
	SourceBranch, ScannedSHA          string
	ParentSHAs                        []string
	TargetRef, BuildResult            string
	ScanStatus                        string
	ScanComplete                      bool
	ScanID, ScanType, EngineVersion   string
	Modules                           []string
	ConfigSig                         string
	FinishedAt                        *time.Time
	ArtifactName, ArtifactHash        string
	FindingCount, PolicyFilteredCount *int
	BaselineArtifactHash              string
	EvidenceStatus, EvidenceNote      string
	Findings                          []CIScanFinding
}

// CIScanFinding is one finding identity.
type CIScanFinding struct {
	Fingerprint string
	Ordinal     int
	Severity    int
	CWE         string
	NativeNew   *bool
}

// HasCIScanEvidence reports whether a build's scan evidence is already stored and usable.
func HasCIScanEvidence(ctx context.Context, db DB, source string, repoID, buildID int64) (bool, error) {
	var ok bool
	err := db.QueryRow(ctx, `SELECT evidence_status = 'OK' FROM ci_scan WHERE source = $1 AND repo_id = $2 AND build_id = $3`,
		source, repoID, buildID).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return ok, err
}

// SaveCIScan upserts scan evidence. Usable evidence is never replaced by a later, poorer observation
// (for example after the artifact expired).
func SaveCIScan(ctx context.Context, tx pgx.Tx, s CIScan, at time.Time) error {
	mods, err := json.Marshal(s.Modules)
	if err != nil {
		return err
	}
	if s.Modules == nil {
		mods = []byte("[]")
	}
	parents := s.ParentSHAs
	if parents == nil {
		parents = []string{}
	}
	var pr any
	if s.PRNumber != 0 {
		pr = s.PRNumber
	}
	var id int64
	err = tx.QueryRow(ctx, `
		INSERT INTO ci_scan (source, repo_id, build_id, definition_id, definition_name, reason, pr_number, source_branch, scanned_sha,
		                     parent_shas, target_ref, build_result, scan_status, scan_complete, scan_id, scan_type, engine_version,
		                     modules, config_sig, finished_at, artifact_name, artifact_hash, finding_count, policy_filtered_count,
		                     baseline_artifact_hash, evidence_status, evidence_note, observed_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28)
		ON CONFLICT (source, repo_id, build_id) DO UPDATE
		SET definition_name = EXCLUDED.definition_name, reason = EXCLUDED.reason, pr_number = EXCLUDED.pr_number,
		    source_branch = EXCLUDED.source_branch, scanned_sha = EXCLUDED.scanned_sha, parent_shas = EXCLUDED.parent_shas,
		    target_ref = EXCLUDED.target_ref, build_result = EXCLUDED.build_result, scan_status = EXCLUDED.scan_status,
		    scan_complete = EXCLUDED.scan_complete, scan_id = EXCLUDED.scan_id, scan_type = EXCLUDED.scan_type,
		    engine_version = EXCLUDED.engine_version, modules = EXCLUDED.modules, config_sig = EXCLUDED.config_sig,
		    finished_at = EXCLUDED.finished_at, artifact_name = EXCLUDED.artifact_name, artifact_hash = EXCLUDED.artifact_hash,
		    finding_count = EXCLUDED.finding_count, policy_filtered_count = EXCLUDED.policy_filtered_count,
		    baseline_artifact_hash = EXCLUDED.baseline_artifact_hash, evidence_status = EXCLUDED.evidence_status,
		    evidence_note = EXCLUDED.evidence_note, observed_at = EXCLUDED.observed_at
		WHERE ci_scan.evidence_status <> 'OK' OR EXCLUDED.evidence_status = 'OK'
		RETURNING id`,
		s.Source, s.RepoID, s.BuildID, s.DefinitionID, s.DefinitionName, s.Reason, pr, s.SourceBranch, s.ScannedSHA, parents,
		s.TargetRef, s.BuildResult, s.ScanStatus, s.ScanComplete, s.ScanID, s.ScanType, s.EngineVersion, mods, s.ConfigSig,
		s.FinishedAt, s.ArtifactName, s.ArtifactHash, s.FindingCount, s.PolicyFilteredCount, s.BaselineArtifactHash,
		s.EvidenceStatus, truncate(s.EvidenceNote, 300), at.UTC()).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // existing usable evidence kept
	}
	if err != nil {
		return fmt.Errorf("storage: ci scan build %d: %w", s.BuildID, err)
	}
	if _, err = tx.Exec(ctx, `DELETE FROM ci_scan_finding WHERE ci_scan_id = $1`, id); err != nil {
		return err
	}
	rows := make([][]any, 0, len(s.Findings))
	for _, f := range s.Findings {
		rows = append(rows, []any{id, f.Fingerprint, f.Ordinal, f.Severity, f.CWE, f.NativeNew})
	}
	_, err = tx.CopyFrom(ctx, pgx.Identifier{"ci_scan_finding"}, []string{"ci_scan_id", "fingerprint", "ordinal", "severity", "cwe_id", "native_new"},
		pgx.CopyFromRows(rows))
	return err
}

// SonarAnalysis is one stored analysis.
type SonarAnalysis struct {
	Source, ProjectKey, Branch, AnalysisID, Revision string
	AnalysedAt                                       time.Time
	CoveragePct, TestSuccessPct                      *float64
	LinesToCover, UncoveredLines                     *int64
	Tests, TestFailures, TestErrors                  *int64
}

// SaveSonarAnalyses upserts analyses (keyed by source/project/branch/analysis id).
func SaveSonarAnalyses(ctx context.Context, tx pgx.Tx, list []SonarAnalysis, at time.Time) error {
	b := &pgx.Batch{}
	for _, a := range list {
		b.Queue(`INSERT INTO sonar_analysis (source, project_key, branch, analysis_id, analysed_at, revision, coverage_pct, lines_to_cover,
			uncovered_lines, tests, test_failures, test_errors, test_success_pct, observed_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
			ON CONFLICT (source, project_key, branch, analysis_id) DO UPDATE
			SET analysed_at = EXCLUDED.analysed_at, revision = EXCLUDED.revision, coverage_pct = EXCLUDED.coverage_pct,
			    lines_to_cover = EXCLUDED.lines_to_cover, uncovered_lines = EXCLUDED.uncovered_lines, tests = EXCLUDED.tests,
			    test_failures = EXCLUDED.test_failures, test_errors = EXCLUDED.test_errors,
			    test_success_pct = EXCLUDED.test_success_pct, observed_at = EXCLUDED.observed_at
			WHERE sonar_analysis.observed_at <= EXCLUDED.observed_at`,
			a.Source, a.ProjectKey, a.Branch, a.AnalysisID, a.AnalysedAt.UTC(), a.Revision, a.CoveragePct, a.LinesToCover, a.UncoveredLines,
			a.Tests, a.TestFailures, a.TestErrors, a.TestSuccessPct, at.UTC())
	}
	if b.Len() == 0 {
		return nil
	}
	return tx.SendBatch(ctx, b).Close()
}

// MapSonarProject binds a SonarQube project/branch to a repository (effective from first mapping).
func MapSonarProject(ctx context.Context, tx pgx.Tx, source, projectKey, branch string, repoID int64, provenance string) error {
	var cur int64
	err := tx.QueryRow(ctx, `SELECT repo_id FROM sonar_project_map WHERE source = $1 AND project_key = $2 AND branch = $3 AND effective_to IS NULL`,
		source, projectKey, branch).Scan(&cur)
	if err == nil && cur == repoID {
		return nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	now := time.Now().UTC()
	if err == nil {
		if _, err := tx.Exec(ctx, `UPDATE sonar_project_map SET effective_to = $4 WHERE source = $1 AND project_key = $2 AND branch = $3 AND effective_to IS NULL`,
			source, projectKey, branch, now); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO sonar_project_map (source, project_key, branch, repo_id, effective_from, provenance) VALUES ($1,$2,$3,$4,$5,$6)`,
			source, projectKey, branch, repoID, now, provenance)
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO sonar_project_map (source, project_key, branch, repo_id, provenance) VALUES ($1,$2,$3,$4,$5)`,
		source, projectKey, branch, repoID, provenance)
	return err
}

// Finding is one lifecycle finding from an approved security feed.
type Finding struct {
	Source, FindingID   string
	RepoID              *int64
	Category, Severity  string
	Status              string
	DetectedAt, FixedAt *time.Time
	Metadata            map[string]any
}

// SaveFindingsFeed records one complete feed observation and upserts its findings. Secret findings keep
// metadata only: any key that could hold the secret itself is dropped.
func SaveFindingsFeed(ctx context.Context, tx pgx.Tx, source, scopeKey string, categories []string, findings []Finding, complete bool, at time.Time) error {
	if _, err := tx.Exec(ctx, `INSERT INTO security_feed (source, scope_key, categories, observed_at, complete, finding_count)
		VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (source, scope_key, observed_at) DO UPDATE
		SET categories = EXCLUDED.categories, complete = EXCLUDED.complete, finding_count = EXCLUDED.finding_count`,
		source, scopeKey, categories, at.UTC(), complete, len(findings)); err != nil {
		return err
	}
	for _, f := range findings {
		meta := map[string]any{}
		for k, v := range f.Metadata {
			lk := strings.ToLower(k)
			if f.Category == "secret" && (strings.Contains(lk, "secret") || strings.Contains(lk, "match") || strings.Contains(lk, "value") ||
				strings.Contains(lk, "snippet") || strings.Contains(lk, "line") || strings.Contains(lk, "content")) {
				continue
			}
			meta[k] = v
		}
		mb, err := json.Marshal(meta)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO security_finding (source, finding_id, repo_id, category, severity, status, detected_at, fixed_at,
			                              first_observed_at, last_observed_at, metadata)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9,$10)
			ON CONFLICT (source, finding_id) DO UPDATE
			SET repo_id = EXCLUDED.repo_id, category = EXCLUDED.category, severity = EXCLUDED.severity, status = EXCLUDED.status,
			    detected_at = COALESCE(EXCLUDED.detected_at, security_finding.detected_at), fixed_at = EXCLUDED.fixed_at,
			    last_observed_at = GREATEST(security_finding.last_observed_at, EXCLUDED.last_observed_at), metadata = EXCLUDED.metadata
			WHERE security_finding.last_observed_at <= EXCLUDED.last_observed_at`,
			f.Source, f.FindingID, f.RepoID, f.Category, f.Severity, f.Status, f.DetectedAt, f.FixedAt, at.UTC(), mb); err != nil {
			return fmt.Errorf("storage: finding %s: %w", f.FindingID, err)
		}
	}
	return nil
}

// TeamDef is a configured team with its stable scope identifiers.
type TeamDef struct {
	Key, Name, LeadObjectID, LeadHint, Provenance string
	Scopes                                        []TeamScope
}

// TeamScope is one mapped scope (module option id, project id).
type TeamScope struct {
	Kind, Site, ExternalID string
	EffectiveFrom          *time.Time
}

// SaveTeams replaces the configured team definitions (configuration is the source of truth; history of
// effective dates is carried by the configuration itself).
func SaveTeams(ctx context.Context, tx pgx.Tx, teams []TeamDef) error {
	keys := make([]string, 0, len(teams))
	for _, t := range teams {
		keys = append(keys, t.Key)
		var lead any
		if t.LeadObjectID != "" {
			lead = strings.ToLower(t.LeadObjectID)
		}
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO team (key, name, lead_object_id, lead_hint, provenance) VALUES ($1,$2,$3,$4,$5)
			ON CONFLICT (key) DO UPDATE SET name = EXCLUDED.name, lead_object_id = EXCLUDED.lead_object_id, lead_hint = EXCLUDED.lead_hint,
			provenance = EXCLUDED.provenance RETURNING id`, t.Key, t.Name, lead, t.LeadHint, t.Provenance).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM team_scope WHERE team_id = $1`, id); err != nil {
			return err
		}
		for _, s := range t.Scopes {
			if s.EffectiveFrom != nil {
				_, err := tx.Exec(ctx, `INSERT INTO team_scope (team_id, kind, site, external_id, effective_from, provenance) VALUES ($1,$2,$3,$4,$5,'config')
					ON CONFLICT DO NOTHING`, id, s.Kind, s.Site, s.ExternalID, s.EffectiveFrom.UTC())
				if err != nil {
					return err
				}
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO team_scope (team_id, kind, site, external_id, provenance) VALUES ($1,$2,$3,$4,'config')
				ON CONFLICT DO NOTHING`, id, s.Kind, s.Site, s.ExternalID); err != nil {
				return err
			}
		}
	}
	_, err := tx.Exec(ctx, `DELETE FROM team WHERE NOT (key = ANY($1))`, keys)
	return err
}
