package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ---------------------------------------------------------------- git

// GitCommit is commit metadata from the bare clone (no message is stored).
type GitCommit struct {
	SHA, TreeSHA                  string
	Parents                       []string
	AuthorName, AuthorEmail       string
	AuthorAt                      time.Time
	CommitterName, CommitterEmail string
	CommitterAt                   time.Time
	AuthorIdentityID              *int64
}

// SaveCommits upserts commits (immutable, keyed by repository and SHA) and their membership of a ref.
func SaveCommits(ctx context.Context, tx pgx.Tx, repoID int64, ref string, commits []GitCommit, at time.Time) error {
	b := &pgx.Batch{}
	for _, c := range commits {
		parents := c.Parents
		if parents == nil {
			parents = []string{}
		}
		b.Queue(`INSERT INTO git_commit (repo_id, sha, tree_sha, parent_shas, author_name, author_email, author_at,
			committer_name, committer_email, committer_at, author_identity_id, observed_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
			ON CONFLICT (repo_id, sha) DO UPDATE SET author_identity_id = COALESCE(git_commit.author_identity_id, EXCLUDED.author_identity_id)`,
			repoID, c.SHA, c.TreeSHA, parents, c.AuthorName, c.AuthorEmail, c.AuthorAt.UTC(), c.CommitterName, c.CommitterEmail,
			c.CommitterAt.UTC(), c.AuthorIdentityID, at.UTC())
		b.Queue(`INSERT INTO commit_ref (repo_id, ref, sha, first_seen_at) VALUES ($1,$2,$3,$4)
			ON CONFLICT (repo_id, ref, sha) DO UPDATE SET removed_at = NULL`, repoID, ref, c.SHA, at.UTC())
	}
	if b.Len() == 0 {
		return nil
	}
	if err := tx.SendBatch(ctx, b).Close(); err != nil {
		return fmt.Errorf("storage: save commits: %w", err)
	}
	return nil
}

// ReconcileRefMembership marks commits that are no longer reachable from a ref (after a force-push or a
// default-branch change). reachable must be the complete current set.
func ReconcileRefMembership(ctx context.Context, tx pgx.Tx, repoID int64, ref string, reachable []string, at time.Time) (removed int64, err error) {
	if _, err = tx.Exec(ctx, `CREATE TEMP TABLE IF NOT EXISTS tmp_reach (sha text PRIMARY KEY) ON COMMIT DROP`); err != nil {
		return 0, err
	}
	if _, err = tx.Exec(ctx, `TRUNCATE tmp_reach`); err != nil {
		return 0, err
	}
	rows := make([][]any, len(reachable))
	for i, s := range reachable {
		rows[i] = []any{s}
	}
	if _, err = tx.CopyFrom(ctx, pgx.Identifier{"tmp_reach"}, []string{"sha"}, pgx.CopyFromRows(rows)); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `UPDATE commit_ref c SET removed_at = $3
		WHERE c.repo_id = $1 AND c.ref = $2 AND c.removed_at IS NULL AND NOT EXISTS (SELECT 1 FROM tmp_reach t WHERE t.sha = c.sha)`,
		repoID, ref, at.UTC())
	if err != nil {
		return 0, err
	}
	// Other refs of this repository are no longer the default ref: their memberships end too.
	if _, err = tx.Exec(ctx, `UPDATE commit_ref SET removed_at = $3 WHERE repo_id = $1 AND ref <> $2 AND removed_at IS NULL`,
		repoID, ref, at.UTC()); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// GitState is the processing state of a repository clone.
type GitState struct {
	FetchStatus   string
	DefaultRef    string
	DefaultTipSHA string
}

// GetGitState returns the stored clone state (zero value when none).
func GetGitState(ctx context.Context, db DB, repoID int64) (GitState, error) {
	var s GitState
	var ref, tip *string
	err := db.QueryRow(ctx, `SELECT fetch_status, default_ref, default_tip_sha FROM repo_git_state WHERE repo_id = $1`, repoID).
		Scan(&s.FetchStatus, &ref, &tip)
	if errors.Is(err, pgx.ErrNoRows) {
		return GitState{FetchStatus: "NONE"}, nil
	}
	if ref != nil {
		s.DefaultRef = *ref
	}
	if tip != nil {
		s.DefaultTipSHA = *tip
	}
	return s, err
}

// SaveGitState records a fetch outcome and, when tip is non-empty, the last fully processed default-ref tip.
func SaveGitState(ctx context.Context, db DB, repoID int64, status, errText, ref, tip string, at time.Time) error {
	_, err := db.Exec(ctx, `
		INSERT INTO repo_git_state (repo_id, last_fetch_at, fetch_status, fetch_error, default_ref, default_tip_sha, processed_at)
		VALUES ($1,$2::timestamptz,$3,$4,NULLIF($5::text,''),NULLIF($6::text,''), CASE WHEN $6::text <> '' THEN $2::timestamptz END)
		ON CONFLICT (repo_id) DO UPDATE
		SET last_fetch_at = EXCLUDED.last_fetch_at, fetch_status = EXCLUDED.fetch_status, fetch_error = EXCLUDED.fetch_error,
		    default_ref = COALESCE(EXCLUDED.default_ref, repo_git_state.default_ref),
		    default_tip_sha = COALESCE(EXCLUDED.default_tip_sha, repo_git_state.default_tip_sha),
		    processed_at = COALESCE(EXCLUDED.processed_at, repo_git_state.processed_at)`,
		repoID, at.UTC(), status, truncate(errText, 500), ref, tip)
	return err
}

// CommitToMeasure is a default-ref commit without a diff measurement.
type CommitToMeasure struct {
	SHA     string
	Parents []string
}

// CommitsWithoutStat pages (by SHA, after the given one) through commits on a ref that still need a diff
// measurement. Earlier errors are retried by a later run.
func CommitsWithoutStat(ctx context.Context, db DB, repoID int64, ref, after, diffConfig string, limit int) ([]CommitToMeasure, error) {
	rows, err := db.Query(ctx, `
		SELECT g.sha, g.parent_shas FROM commit_ref r
		JOIN git_commit g ON g.repo_id = r.repo_id AND g.sha = r.sha
		LEFT JOIN commit_stat s ON s.repo_id = r.repo_id AND s.sha = r.sha
		WHERE r.repo_id = $1 AND r.ref = $2 AND r.removed_at IS NULL AND g.sha > $3
		  AND (s.sha IS NULL OR s.status = 'ERROR' OR s.diff_config <> $5) -- a changed diff policy is re-measured
		ORDER BY g.sha LIMIT $4`, repoID, ref, after, limit, diffConfig)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (CommitToMeasure, error) {
		var c CommitToMeasure
		err := r.Scan(&c.SHA, &c.Parents)
		return c, err
	})
}

// FileStat is one file of a measured diff.
type FileStat struct {
	Path, OldPath, ChangeType string
	Added, Removed            int64
	Binary                    bool
}

// CommitStat is a whole-commit diff measurement.
type CommitStat struct {
	SHA, Status, DiffBase, DiffBaseSHA, DiffConfig, Reason string
	Added, Removed                                         *int64
	Files                                                  []FileStat
}

// SaveCommitStats stores measurements with per-file statistics (idempotent per repository/SHA).
func SaveCommitStats(ctx context.Context, tx pgx.Tx, repoID int64, stats []CommitStat, at time.Time) error {
	if len(stats) == 0 {
		return nil
	}
	shas := make([]string, len(stats))
	for i, s := range stats {
		shas[i] = s.SHA
	}
	if _, err := tx.Exec(ctx, `DELETE FROM commit_stat WHERE repo_id = $1 AND sha = ANY($2)`, repoID, shas); err != nil { // file rows cascade
		return err
	}
	var srows, frows [][]any
	for _, s := range stats {
		var n any
		if s.Status == "MEASURED" {
			n = len(s.Files)
		}
		srows = append(srows, []any{repoID, s.SHA, s.Status, s.DiffBase, s.DiffBaseSHA, s.Added, s.Removed, n, s.DiffConfig, truncate(s.Reason, 300), at.UTC()})
		seen := map[string]bool{}
		for _, f := range s.Files {
			if seen[f.Path] {
				continue
			}
			seen[f.Path] = true
			frows = append(frows, []any{repoID, s.SHA, f.Path, f.OldPath, f.ChangeType, f.Added, f.Removed, f.Binary})
		}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"commit_stat"}, []string{"repo_id", "sha", "status", "diff_base", "diff_base_sha",
		"total_added", "total_removed", "file_count", "diff_config", "reason", "measured_at"}, pgx.CopyFromRows(srows)); err != nil {
		return fmt.Errorf("storage: commit stats: %w", err)
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"commit_file_stat"}, []string{"repo_id", "sha", "path", "old_path", "change_type",
		"added", "removed", "is_binary"}, pgx.CopyFromRows(frows)); err != nil {
		return fmt.Errorf("storage: commit file stats: %w", err)
	}
	return nil
}

// PRToMeasure is a completed PR without a usable LOC measurement.
type PRToMeasure struct {
	ID                                    int64
	Number                                int64
	Strategy, TargetSHA, MergeSHA, Target string
}

// PRsWithoutLOC lists completed PRs whose integrated diff has not been measured (unavailable ones are retried,
// because a later fetch may bring the commits).
func PRsWithoutLOC(ctx context.Context, db DB, repoID int64, afterID int64, diffConfig string, limit int) ([]PRToMeasure, error) {
	rows, err := db.Query(ctx, `
		SELECT p.id, p.pr_number, p.merge_strategy, p.last_merge_target_sha, p.last_merge_commit_sha, p.target_ref
		FROM pull_request p LEFT JOIN pr_loc l ON l.pull_request_id = p.id
		WHERE p.repo_id = $1 AND p.status = 'completed' AND p.id > $2
		  AND (l.pull_request_id IS NULL OR l.status IN ('UNAVAILABLE','ERROR') OR l.diff_config <> $4)
		ORDER BY p.id LIMIT $3`, repoID, afterID, limit, diffConfig)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (PRToMeasure, error) {
		var p PRToMeasure
		err := r.Scan(&p.ID, &p.Number, &p.Strategy, &p.TargetSHA, &p.MergeSHA, &p.Target)
		return p, err
	})
}

// PRLOC is the integrated-diff measurement of a PR.
type PRLOC struct {
	PRID                                                 int64
	Status, BaseSHA, HeadSHA, Method, DiffConfig, Reason string
	Added, Removed                                       *int64
	Files                                                []FileStat
}

// SavePRLOC stores the measurement and its per-file statistics.
func SavePRLOC(ctx context.Context, tx pgx.Tx, l PRLOC, at time.Time) error {
	if _, err := tx.Exec(ctx, `DELETE FROM pr_loc WHERE pull_request_id = $1`, l.PRID); err != nil {
		return err
	}
	var n any
	if l.Status == "MEASURED" {
		n = len(l.Files)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO pr_loc (pull_request_id, status, base_sha, head_sha, method, added, removed, file_count, diff_config, reason, measured_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, l.PRID, l.Status, l.BaseSHA, l.HeadSHA, l.Method, l.Added, l.Removed, n, l.DiffConfig,
		truncate(l.Reason, 300), at.UTC()); err != nil {
		return fmt.Errorf("storage: pr loc: %w", err)
	}
	var rows [][]any
	seen := map[string]bool{}
	for _, f := range l.Files {
		if seen[f.Path] {
			continue
		}
		seen[f.Path] = true
		rows = append(rows, []any{l.PRID, f.Path, f.OldPath, f.ChangeType, f.Added, f.Removed, f.Binary})
	}
	_, err := tx.CopyFrom(ctx, pgx.Identifier{"pr_file_stat"}, []string{"pull_request_id", "path", "old_path", "change_type", "added",
		"removed", "is_binary"}, pgx.CopyFromRows(rows))
	return err
}

// ---------------------------------------------------------------- JIRA

// JiraProject is a visible project.
type JiraProject struct{ ID, Key, Name, TypeKey, Style string }

// SaveJiraProjects upserts the visible projects, keeps key history, and flags projects that a complete listing
// no longer returns as INACCESSIBLE. It returns the ids that are new or became accessible again (these owe an
// inception backfill).
func SaveJiraProjects(ctx context.Context, tx pgx.Tx, site string, projects []JiraProject, at time.Time) (owed []string, err error) {
	var ids []string
	for _, p := range projects {
		ids = append(ids, p.ID)
		var backfilled *time.Time
		var prevStatus *string
		err := tx.QueryRow(ctx, `SELECT status, backfill_cutoff FROM jira_project WHERE site = $1 AND project_id = $2`, site, p.ID).
			Scan(&prevStatus, &backfilled)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if prevStatus == nil || *prevStatus == "INACCESSIBLE" || backfilled == nil {
			owed = append(owed, p.ID)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO jira_project (site, project_id, key, name, type_key, style, status, first_seen_at, last_seen_at)
			VALUES ($1,$2,$3,$4,$5,$6,'ACTIVE',$7,$7)
			ON CONFLICT (site, project_id) DO UPDATE
			SET key = EXCLUDED.key, name = EXCLUDED.name, type_key = EXCLUDED.type_key, style = EXCLUDED.style, status = 'ACTIVE',
			    last_seen_at = GREATEST(jira_project.last_seen_at, EXCLUDED.last_seen_at),
			    backfill_cutoff = CASE WHEN jira_project.status = 'INACCESSIBLE' THEN NULL ELSE jira_project.backfill_cutoff END`,
			site, p.ID, p.Key, p.Name, p.TypeKey, p.Style, at.UTC()); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO jira_project_key (site, project_id, key, first_seen_at, last_seen_at) VALUES ($1,$2,$3,$4,$4)
			ON CONFLICT (site, project_id, key) DO UPDATE SET last_seen_at = GREATEST(jira_project_key.last_seen_at, EXCLUDED.last_seen_at)`,
			site, p.ID, p.Key, at.UTC()); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE jira_project SET status = 'INACCESSIBLE' WHERE site = $1 AND NOT (project_id = ANY(COALESCE($2::text[], '{}'))) AND status = 'ACTIVE'`,
		site, ids); err != nil {
		return nil, err
	}
	sort.Strings(owed)
	return owed, nil
}

// JiraIssue is the normalised state of one issue (no summary/description/comments).
type JiraIssue struct {
	Site, ID, Key, ProjectID             string
	IssueTypeID, IssueTypeName           string
	IsBug                                bool
	StatusID, StatusName, StatusCategory string
	ResolutionID, ResolutionName         string
	ResolutionAt                         *time.Time
	CreatedAt, UpdatedAt                 time.Time
	PriorityID, PriorityName             string
	Labels                               []string
	ModuleIDs                            []string // nil = module field absent/unknown; empty = present, no value
	ModuleKnown                          bool
	AssigneeID                           string
	HistoryStatus                        string // COMPLETE | TRUNCATED | MISSING
	Scope                                string
	Changes                              []JiraChange
}

// JiraChange is one retained changelog item.
type JiraChange struct {
	ChangelogID                           string
	Seq                                   int
	At                                    time.Time
	Field, From, To, FromString, ToString string
}

// SaveJiraIssue upserts an issue and replaces its retained history, unless a newer source state is stored
// (source updated time, then observation time). It returns whether the observation was applied.
func SaveJiraIssue(ctx context.Context, tx pgx.Tx, i JiraIssue, observedAt time.Time) (bool, error) {
	var labels any // NULL = unknown
	if i.Labels != nil {
		labels = i.Labels
	}
	var modules any
	if i.ModuleKnown {
		m := i.ModuleIDs
		if m == nil {
			m = []string{}
		}
		modules = m
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO jira_issue (site, issue_id, key, project_id, issue_type_id, issue_type_name, is_bug, status_id, status_name,
		                        status_category, resolution_id, resolution_name, resolution_at, created_at, source_updated_at,
		                        priority_id, priority_name, labels, module_ids, assignee_id, history_status, in_scope, scope_note,
		                        scopes, observed_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,true,'',ARRAY[$22]::text[],$23)
		ON CONFLICT (site, issue_id) DO UPDATE
		SET key = EXCLUDED.key, project_id = EXCLUDED.project_id, issue_type_id = EXCLUDED.issue_type_id,
		    issue_type_name = EXCLUDED.issue_type_name, is_bug = EXCLUDED.is_bug, status_id = EXCLUDED.status_id,
		    status_name = EXCLUDED.status_name, status_category = EXCLUDED.status_category, resolution_id = EXCLUDED.resolution_id,
		    resolution_name = EXCLUDED.resolution_name, resolution_at = EXCLUDED.resolution_at, created_at = EXCLUDED.created_at,
		    source_updated_at = EXCLUDED.source_updated_at, priority_id = EXCLUDED.priority_id, priority_name = EXCLUDED.priority_name,
		    labels = EXCLUDED.labels, module_ids = EXCLUDED.module_ids, assignee_id = EXCLUDED.assignee_id,
		    history_status = EXCLUDED.history_status, in_scope = true, scope_note = '',
		    scopes = (SELECT array_agg(DISTINCT s ORDER BY s) FROM unnest(jira_issue.scopes || EXCLUDED.scopes) s),
		    observed_at = EXCLUDED.observed_at
		WHERE (jira_issue.source_updated_at, jira_issue.observed_at) <= (EXCLUDED.source_updated_at, EXCLUDED.observed_at)`,
		i.Site, i.ID, i.Key, i.ProjectID, i.IssueTypeID, i.IssueTypeName, i.IsBug, i.StatusID, i.StatusName, i.StatusCategory,
		i.ResolutionID, i.ResolutionName, i.ResolutionAt, i.CreatedAt.UTC(), i.UpdatedAt.UTC(), i.PriorityID, i.PriorityName,
		labels, modules, i.AssigneeID, i.HistoryStatus, i.Scope, observedAt.UTC())
	if err != nil {
		return false, fmt.Errorf("storage: upsert issue %s: %w", i.Key, err)
	}
	if tag.RowsAffected() == 0 {
		// Older observation: only remember that this scope also returned the issue.
		_, err := tx.Exec(ctx, `UPDATE jira_issue SET scopes = (SELECT array_agg(DISTINCT s ORDER BY s) FROM unnest(scopes || ARRAY[$3]::text[]) s)
			WHERE site = $1 AND issue_id = $2`, i.Site, i.ID, i.Scope)
		return false, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO jira_issue_key (site, issue_id, key, first_seen_at, last_seen_at) VALUES ($1,$2,$3,$4,$4)
		ON CONFLICT (site, issue_id, key) DO UPDATE SET last_seen_at = GREATEST(jira_issue_key.last_seen_at, EXCLUDED.last_seen_at)`,
		i.Site, i.ID, i.Key, observedAt.UTC()); err != nil {
		return false, err
	}
	if i.HistoryStatus == "MISSING" {
		return true, nil // keep whatever history an earlier observation stored
	}
	if _, err := tx.Exec(ctx, `DELETE FROM jira_change WHERE site = $1 AND issue_id = $2`, i.Site, i.ID); err != nil {
		return false, err
	}
	rows := make([][]any, 0, len(i.Changes))
	for _, c := range i.Changes {
		rows = append(rows, []any{i.Site, i.ID, c.ChangelogID, c.Seq, c.At.UTC(), c.Field, c.From, c.To, c.FromString, c.ToString})
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"jira_change"}, []string{"site", "issue_id", "changelog_id", "item_seq", "at", "field",
		"from_value", "to_value", "from_string", "to_string"}, pgx.CopyFromRows(rows)); err != nil {
		return false, fmt.Errorf("storage: issue history %s: %w", i.Key, err)
	}
	// Remember every status seen in this project (drives the "unclassified status" flag).
	statuses := map[string]string{i.StatusID: "issue"}
	for _, c := range i.Changes {
		if c.Field == "status" {
			for _, id := range []string{c.From, c.To} {
				if _, ok := statuses[id]; !ok {
					statuses[id] = "changelog"
				}
			}
		}
	}
	for id, origin := range statuses {
		if id == "" || !i.IsBug {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO jira_project_status (site, project_id, status_id, origin, first_seen_at) VALUES ($1,$2,$3,$4,$5)
			ON CONFLICT DO NOTHING`, i.Site, i.ProjectID, id, origin, observedAt.UTC()); err != nil {
			return false, err
		}
	}
	return true, nil
}

// SaveJiraOptions remembers the display names of select-list options (module names, automation values).
func SaveJiraOptions(ctx context.Context, db DB, site, fieldID string, names map[string]string, at time.Time) error {
	for id, value := range names {
		if id == "" {
			continue
		}
		if _, err := db.Exec(ctx, `INSERT INTO jira_option (site, field_id, option_id, value, observed_at) VALUES ($1,$2,$3,$4,$5)
			ON CONFLICT (site, field_id, option_id) DO UPDATE SET value = EXCLUDED.value, observed_at = EXCLUDED.observed_at
			WHERE jira_option.observed_at <= EXCLUDED.observed_at AND jira_option.value <> EXCLUDED.value`, site, fieldID, id, value, at.UTC()); err != nil {
			return err
		}
	}
	return nil
}

// MarkJiraIssueOutOfScope records that an issue left a configured search. scope "" means it is gone for every scope
// (deleted or no longer visible). Otherwise only that scope is removed: an issue still matched by another scope
// (for example the site-wide search) stays in scope and keeps counting there.
func MarkJiraIssueOutOfScope(ctx context.Context, db DB, site, issueID, scope, note string, at time.Time) error {
	if scope == "" {
		_, err := db.Exec(ctx, `UPDATE jira_issue SET in_scope = false, scopes = '{}', scope_note = $3, observed_at = $4 WHERE site = $1 AND issue_id = $2`,
			site, issueID, truncate(note, 200), at.UTC())
		return err
	}
	_, err := db.Exec(ctx, `
		UPDATE jira_issue SET scopes = array_remove(scopes, $3), in_scope = cardinality(array_remove(scopes, $3)) > 0,
		       scope_note = CASE WHEN cardinality(array_remove(scopes, $3)) > 0 THEN scope_note ELSE $4 END, observed_at = $5
		WHERE site = $1 AND issue_id = $2`, site, issueID, scope, truncate(note, 200), at.UTC())
	return err
}

// SaveJiraMetadata upserts statuses and resolutions.
func SaveJiraMetadata(ctx context.Context, tx pgx.Tx, site string, statuses [][4]string, resolutions [][2]string, at time.Time) error {
	for _, s := range statuses { // id, name, category, scope project
		if _, err := tx.Exec(ctx, `INSERT INTO jira_status (site, status_id, name, category_key, scope_project_id, observed_at)
			VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (site, status_id) DO UPDATE
			SET name = EXCLUDED.name, category_key = EXCLUDED.category_key, scope_project_id = EXCLUDED.scope_project_id, observed_at = EXCLUDED.observed_at`,
			site, s[0], s[1], s[2], s[3], at.UTC()); err != nil {
			return err
		}
	}
	for _, r := range resolutions {
		if _, err := tx.Exec(ctx, `INSERT INTO jira_resolution (site, resolution_id, name, observed_at, first_seen_at) VALUES ($1,$2,$3,$4,$4)
			ON CONFLICT (site, resolution_id) DO UPDATE SET name = EXCLUDED.name, observed_at = EXCLUDED.observed_at`, site, r[0], r[1], at.UTC()); err != nil {
			return err
		}
	}
	return nil
}

// StatusConfigRow is one version of a project's status classification.
type StatusConfigRow struct {
	ID                                                    int64
	Site, ProjectID                                       string
	Version                                               int
	State, Origin                                         string
	Pausing, Terminal, ExcludedStatus, ExcludedResolution []string
}

// CurrentStatusConfig returns the APPROVED config of a project, else its latest PROPOSED one, else nil.
func CurrentStatusConfig(ctx context.Context, db DB, site, projectID string) (*StatusConfigRow, error) {
	c := &StatusConfigRow{Site: site, ProjectID: projectID}
	err := db.QueryRow(ctx, `
		SELECT id, version, state, origin, pausing_status_ids, terminal_status_ids, excluded_status_ids, excluded_resolution_ids
		FROM jira_status_config WHERE site = $1 AND project_id = $2 AND state IN ('APPROVED','PROPOSED')
		ORDER BY (state = 'APPROVED') DESC, version DESC LIMIT 1`, site, projectID).
		Scan(&c.ID, &c.Version, &c.State, &c.Origin, &c.Pausing, &c.Terminal, &c.ExcludedStatus, &c.ExcludedResolution)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

func sameSet(a, b []string) bool {
	x, y := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	return strings.Join(x, ",") == strings.Join(y, ",")
}

// ReapproveStatusConfig refreshes the approval instant of an unchanged APPROVED mapping. Statuses and resolutions
// first seen since the previous approval thereby count as reviewed by the operator (classified as shown).
func ReapproveStatusConfig(ctx context.Context, tx pgx.Tx, site, projectID, actor string) (bool, error) {
	tag, err := tx.Exec(ctx, `UPDATE jira_status_config SET approved_at = now(), approved_by = $3
		WHERE site = $1 AND project_id = $2 AND state = 'APPROVED'`, site, projectID, actor)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	return true, Audit(ctx, tx, actor, "jira_status_config.reapproved", site+"/"+projectID, map[string]any{})
}

// PutStatusConfig stores a new version of a project's classification when it differs from the current one.
// state is PROPOSED (heuristic) or APPROVED (explicit config / operator); approving supersedes older versions.
func PutStatusConfig(ctx context.Context, tx pgx.Tx, c StatusConfigRow, actor string) (changed bool, err error) {
	cur, err := CurrentStatusConfig(ctx, tx, c.Site, c.ProjectID)
	if err != nil {
		return false, err
	}
	if cur != nil && cur.State == c.State && sameSet(cur.Pausing, c.Pausing) && sameSet(cur.Terminal, c.Terminal) &&
		sameSet(cur.ExcludedStatus, c.ExcludedStatus) && sameSet(cur.ExcludedResolution, c.ExcludedResolution) {
		return false, nil
	}
	if cur != nil && cur.State == "APPROVED" && c.State == "PROPOSED" {
		return false, nil // never replace an approved mapping with a heuristic
	}
	var version int
	if err = tx.QueryRow(ctx, `SELECT COALESCE(max(version),0)+1 FROM jira_status_config WHERE site = $1 AND project_id = $2`, c.Site, c.ProjectID).Scan(&version); err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `UPDATE jira_status_config SET state = 'SUPERSEDED' WHERE site = $1 AND project_id = $2 AND state IN ('APPROVED','PROPOSED')`,
		c.Site, c.ProjectID); err != nil {
		return false, err
	}
	var by, at any
	if c.State == "APPROVED" {
		by, at = actor, time.Now().UTC()
	}
	nz := func(s []string) []string {
		if s == nil {
			return []string{}
		}
		return s
	}
	if _, err = tx.Exec(ctx, `INSERT INTO jira_status_config (site, project_id, version, state, pausing_status_ids, terminal_status_ids,
		excluded_status_ids, excluded_resolution_ids, origin, approved_by, approved_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		c.Site, c.ProjectID, version, c.State, nz(c.Pausing), nz(c.Terminal), nz(c.ExcludedStatus), nz(c.ExcludedResolution), c.Origin, by, at); err != nil {
		return false, err
	}
	return true, Audit(ctx, tx, actor, "jira_status_config."+strings.ToLower(c.State), c.Site+"/"+c.ProjectID,
		map[string]any{"version": version, "origin": c.Origin})
}

// ---------------------------------------------------------------- QA inventory

// TestCase is one QA test case observation.
type TestCase struct {
	Site, ID, Key, ProjectID              string
	StatusID, StatusName                  string
	ModuleIDs                             []string
	ModuleKnown                           bool
	AutomationFieldID, OptionID, RawValue string
	CreatedAt, UpdatedAt                  time.Time
}

// SaveTestCase upserts the inventory row and appends a dated observation when its classification-relevant
// state changed (history starts at the first observation).
func SaveTestCase(ctx context.Context, tx pgx.Tx, t TestCase, observedAt time.Time) error {
	var modules any
	if t.ModuleKnown {
		m := append([]string(nil), t.ModuleIDs...)
		sort.Strings(m)
		if m == nil {
			m = []string{}
		}
		modules = m
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%v|%s|%s|true", t.StatusID, modules, t.OptionID, t.RawValue)))
	hash := hex.EncodeToString(sum[:8])
	tag, err := tx.Exec(ctx, `
		INSERT INTO qa_test_case (site, issue_id, key, project_id, status_id, status_name, module_ids, automation_field_id,
		                          automation_option_id, automation_raw, created_at, source_updated_at, in_scope, first_observed_at, observed_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,true,$13,$13)
		ON CONFLICT (site, issue_id) DO UPDATE
		SET key = EXCLUDED.key, project_id = EXCLUDED.project_id, status_id = EXCLUDED.status_id, status_name = EXCLUDED.status_name,
		    module_ids = EXCLUDED.module_ids, automation_field_id = EXCLUDED.automation_field_id,
		    automation_option_id = EXCLUDED.automation_option_id, automation_raw = EXCLUDED.automation_raw,
		    source_updated_at = EXCLUDED.source_updated_at, in_scope = true, observed_at = EXCLUDED.observed_at
		WHERE (qa_test_case.source_updated_at, qa_test_case.observed_at) <= (EXCLUDED.source_updated_at, EXCLUDED.observed_at)`,
		t.Site, t.ID, t.Key, t.ProjectID, t.StatusID, t.StatusName, modules, t.AutomationFieldID, t.OptionID, t.RawValue,
		t.CreatedAt.UTC(), t.UpdatedAt.UTC(), observedAt.UTC())
	if err != nil {
		return fmt.Errorf("storage: test case %s: %w", t.Key, err)
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	var last string
	err = tx.QueryRow(ctx, `SELECT state_hash FROM qa_test_case_obs WHERE site = $1 AND issue_id = $2 ORDER BY observed_at DESC LIMIT 1`, t.Site, t.ID).Scan(&last)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if last == hash {
		return nil
	}
	_, err = tx.Exec(ctx, `INSERT INTO qa_test_case_obs (site, issue_id, observed_at, state_hash, status_id, module_ids, automation_option_id, automation_raw, in_scope)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,true) ON CONFLICT DO NOTHING`, t.Site, t.ID, observedAt.UTC(), hash, t.StatusID, modules, t.OptionID, t.RawValue)
	return err
}

// MarkTestCaseOutOfScope records deactivation by leaving the configured inventory (deleted, moved, type changed).
func MarkTestCaseOutOfScope(ctx context.Context, tx pgx.Tx, site, issueID string, at time.Time) error {
	tag, err := tx.Exec(ctx, `UPDATE qa_test_case SET in_scope = false, observed_at = $3 WHERE site = $1 AND issue_id = $2 AND in_scope`, site, issueID, at.UTC())
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO qa_test_case_obs (site, issue_id, observed_at, state_hash, in_scope) VALUES ($1,$2,$3,'out-of-scope',false)
		ON CONFLICT DO NOTHING`, site, issueID, at.UTC())
	return err
}
