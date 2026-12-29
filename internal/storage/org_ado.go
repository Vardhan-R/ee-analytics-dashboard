package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ---------------------------------------------------------------- identities

// Identity is a source actor (ADO identity, git author e-mail, JIRA account).
type Identity struct {
	Source, Scope, ExternalID string
	DisplayName, UniqueName   string
	Descriptor                string
	IsContainer               bool
	SeenAt                    time.Time
}

// UpsertIdentity registers an actor and returns its id. It is a single idempotent statement, safe to
// run outside a unit transaction (identities are an append-only dimension).
func UpsertIdentity(ctx context.Context, db DB, i Identity) (int64, error) {
	if i.ExternalID == "" {
		return 0, errors.New("storage: identity without external id")
	}
	status := "PENDING"
	if i.Source != "ado" {
		status = "NOT_APPLICABLE"
	}
	var id int64
	err := db.QueryRow(ctx, `
		INSERT INTO identity (source, scope, external_id, display_name, unique_name, descriptor, is_container,
		                      resolve_status, first_seen_at, last_seen_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9)
		ON CONFLICT (source, scope, external_id) DO UPDATE
		SET display_name = CASE WHEN EXCLUDED.display_name <> '' THEN EXCLUDED.display_name ELSE identity.display_name END,
		    unique_name  = CASE WHEN EXCLUDED.unique_name  <> '' THEN EXCLUDED.unique_name  ELSE identity.unique_name  END,
		    descriptor   = CASE WHEN EXCLUDED.descriptor   <> '' THEN EXCLUDED.descriptor   ELSE identity.descriptor   END,
		    is_container = identity.is_container OR EXCLUDED.is_container,
		    first_seen_at = LEAST(identity.first_seen_at, EXCLUDED.first_seen_at),
		    last_seen_at  = GREATEST(identity.last_seen_at, EXCLUDED.last_seen_at)
		RETURNING id`,
		i.Source, i.Scope, i.ExternalID, i.DisplayName, i.UniqueName, i.Descriptor, i.IsContainer, status, i.SeenAt.UTC()).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("storage: upsert identity: %w", err)
	}
	return id, nil
}

// IdentityCache memoises identity ids for one unit of work.
type IdentityCache struct {
	db    DB
	ids   map[string]int64
	SeenA time.Time
}

// NewIdentityCache builds a cache writing through db.
func NewIdentityCache(db DB, seenAt time.Time) *IdentityCache {
	return &IdentityCache{db: db, ids: map[string]int64{}, SeenA: seenAt}
}

// ID returns the identity id, inserting it on first use. A blank external id yields nil (unknown actor).
func (c *IdentityCache) ID(ctx context.Context, i Identity) (*int64, error) {
	if i.ExternalID == "" {
		return nil, nil
	}
	key := i.Source + "\x00" + i.Scope + "\x00" + i.ExternalID
	if id, ok := c.ids[key]; ok {
		return &id, nil
	}
	i.SeenAt = c.SeenA
	id, err := UpsertIdentity(ctx, c.db, i)
	if err != nil {
		return nil, err
	}
	c.ids[key] = id
	return &id, nil
}

// PendingADOIdentities lists ADO identity GUIDs that still need resolution through the identity service.
func PendingADOIdentities(ctx context.Context, db DB, org string, limit int) ([]string, error) {
	rows, err := db.Query(ctx, `SELECT external_id FROM identity WHERE source = 'ado' AND scope = $1 AND resolve_status = 'PENDING'
		ORDER BY id LIMIT $2`, org, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ResolvedIdentity carries the verified directory attributes of an ADO identity.
type ResolvedIdentity struct {
	ExternalID, EntraObjectID, TenantID, Mail, Account, SchemaClass, DisplayName string
	IsContainer, Found                                                           bool
}

// SaveResolvedIdentity stores the outcome of an identity lookup.
func SaveResolvedIdentity(ctx context.Context, db DB, org string, r ResolvedIdentity, at time.Time) error {
	status := "RESOLVED"
	if !r.Found {
		status = "NOT_FOUND"
	}
	unique := r.Mail
	if unique == "" {
		unique = r.Account
	}
	_, err := db.Exec(ctx, `
		UPDATE identity SET resolve_status = $3, resolved_at = $4,
		       entra_object_id = NULLIF($5,''), tenant_id = NULLIF($6,''), schema_class = $7,
		       is_container = is_container OR $8,
		       unique_name  = CASE WHEN $9 <> '' THEN $9 ELSE unique_name END,
		       display_name = CASE WHEN $10 <> '' THEN $10 ELSE display_name END
		WHERE source = 'ado' AND scope = $1 AND external_id = $2`,
		org, r.ExternalID, status, at.UTC(), strings.ToLower(r.EntraObjectID), strings.ToLower(r.TenantID), r.SchemaClass,
		r.IsContainer, unique, r.DisplayName)
	return err
}

// ---------------------------------------------------------------- organisation

// Person is a directory user.
type Person struct {
	TenantID, ObjectID               string
	DisplayName, JobTitle, Mail, UPN string
	UserType                         string
	AccountEnabled                   *bool
	ManagerObjectID                  string // "" for the root
	Depth                            int
}

// SaveOrgSnapshot upserts people and stores one hierarchy snapshot (root at depth 0).
func SaveOrgSnapshot(ctx context.Context, tx pgx.Tx, tenant string, people []Person, complete bool, anomalies any, takenAt time.Time, runID int64) (int64, error) {
	if len(people) == 0 || people[0].Depth != 0 {
		return 0, errors.New("storage: snapshot must start with the root at depth 0")
	}
	ids := map[string]int64{}
	for _, p := range people {
		var id int64
		err := tx.QueryRow(ctx, `
			INSERT INTO person (tenant_id, object_id, display_name, job_title, mail, upn, user_type, account_enabled,
			                    first_seen_at, last_seen_at, observed_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9,$9)
			ON CONFLICT (tenant_id, object_id) DO UPDATE
			SET display_name = EXCLUDED.display_name, job_title = EXCLUDED.job_title, mail = EXCLUDED.mail, upn = EXCLUDED.upn,
			    user_type = EXCLUDED.user_type, account_enabled = EXCLUDED.account_enabled,
			    last_seen_at = GREATEST(person.last_seen_at, EXCLUDED.last_seen_at), observed_at = EXCLUDED.observed_at
			WHERE person.observed_at <= EXCLUDED.observed_at
			RETURNING id`,
			tenant, strings.ToLower(p.ObjectID), p.DisplayName, p.JobTitle, p.Mail, p.UPN, p.UserType, p.AccountEnabled, takenAt.UTC()).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) { // a newer observation already exists: keep it, just look the id up
			err = tx.QueryRow(ctx, `SELECT id FROM person WHERE tenant_id = $1 AND object_id = $2`, tenant, strings.ToLower(p.ObjectID)).Scan(&id)
		}
		if err != nil {
			return 0, fmt.Errorf("storage: upsert person: %w", err)
		}
		ids[strings.ToLower(p.ObjectID)] = id
	}
	an, err := json.Marshal(anomalies)
	if err != nil {
		return 0, err
	}
	if anomalies == nil {
		an = []byte("[]")
	}
	var run any
	if runID != 0 {
		run = runID
	}
	var snap int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO org_snapshot (tenant_id, root_person_id, taken_at, run_id, complete, person_count, anomalies)
		VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
		tenant, ids[strings.ToLower(people[0].ObjectID)], takenAt.UTC(), run, complete, len(people)-1, an).Scan(&snap); err != nil {
		return 0, err
	}
	rows := make([][]any, 0, len(people))
	for _, p := range people {
		var mgr any
		if p.ManagerObjectID != "" {
			m, ok := ids[strings.ToLower(p.ManagerObjectID)]
			if !ok {
				return 0, fmt.Errorf("storage: manager %s of %s is not part of the snapshot", p.ManagerObjectID, p.ObjectID)
			}
			mgr = m
		}
		rows = append(rows, []any{snap, ids[strings.ToLower(p.ObjectID)], mgr, p.Depth})
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"org_member"}, []string{"snapshot_id", "person_id", "manager_person_id", "depth"},
		pgx.CopyFromRows(rows)); err != nil {
		return 0, fmt.Errorf("storage: org members: %w", err)
	}
	return snap, nil
}

// ---------------------------------------------------------------- repositories

// Repo is an ADO repository row.
type Repo struct {
	ID                                           int64
	Org, ProjectID, ProjectName, ADORepoID, Name string
	DefaultRef                                   string // "" = none
	SizeBytes                                    int64
	WebURL, RemoteURL                            string
	Status, StatusDetail                         string
}

// UpsertRepo stores a discovered repository and keeps the effective-dated default ref history.
func UpsertRepo(ctx context.Context, tx pgx.Tx, r Repo, observedAt time.Time) (int64, error) {
	var defRef any
	if r.DefaultRef != "" {
		defRef = r.DefaultRef
	}
	var id int64
	err := tx.QueryRow(ctx, `
		INSERT INTO repo (org, project_id, project_name, ado_repo_id, name, default_ref, size_bytes, web_url, remote_url,
		                  status, status_detail, first_seen_at, last_seen_at, observed_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$12,$12)
		ON CONFLICT (org, ado_repo_id) DO UPDATE
		SET project_id = EXCLUDED.project_id, project_name = EXCLUDED.project_name, name = EXCLUDED.name,
		    default_ref = EXCLUDED.default_ref, size_bytes = EXCLUDED.size_bytes, web_url = EXCLUDED.web_url,
		    remote_url = EXCLUDED.remote_url, status = EXCLUDED.status, status_detail = EXCLUDED.status_detail,
		    last_seen_at = GREATEST(repo.last_seen_at, EXCLUDED.last_seen_at), observed_at = EXCLUDED.observed_at
		WHERE repo.observed_at <= EXCLUDED.observed_at
		RETURNING id`,
		r.Org, r.ProjectID, r.ProjectName, r.ADORepoID, r.Name, defRef, r.SizeBytes, r.WebURL, r.RemoteURL,
		r.Status, r.StatusDetail, observedAt.UTC()).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `SELECT id FROM repo WHERE org = $1 AND ado_repo_id = $2`, r.Org, r.ADORepoID).Scan(&id)
		return id, err // stale observation: nothing else to record
	}
	if err != nil {
		return 0, fmt.Errorf("storage: upsert repo %s: %w", r.Name, err)
	}
	if r.DefaultRef != "" {
		var cur string
		err := tx.QueryRow(ctx, `SELECT ref FROM repo_default_ref WHERE repo_id = $1 AND effective_to IS NULL`, id).Scan(&cur)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			_, err = tx.Exec(ctx, `INSERT INTO repo_default_ref (repo_id, ref, effective_from) VALUES ($1,$2,$3)
				ON CONFLICT DO NOTHING`, id, r.DefaultRef, observedAt.UTC())
		case err == nil && cur != r.DefaultRef:
			if _, err = tx.Exec(ctx, `UPDATE repo_default_ref SET effective_to = $2 WHERE repo_id = $1 AND effective_to IS NULL`, id, observedAt.UTC()); err == nil {
				_, err = tx.Exec(ctx, `INSERT INTO repo_default_ref (repo_id, ref, effective_from) VALUES ($1,$2,$3)
					ON CONFLICT DO NOTHING`, id, r.DefaultRef, observedAt.UTC())
			}
		}
		if err != nil {
			return 0, err
		}
	}
	return id, nil
}

// MarkReposNotListed flags repositories of a project that a COMPLETE listing no longer returned.
// Absence cannot distinguish deletion from loss of access, so the state is INACCESSIBLE with a note;
// it is never read as "zero activity".
func MarkReposNotListed(ctx context.Context, tx pgx.Tx, org, project string, seen []string, at time.Time) (int64, error) {
	tag, err := tx.Exec(ctx, `
		UPDATE repo SET status = 'INACCESSIBLE', status_detail = 'no longer listed by the project (deleted or access removed)', observed_at = $4
		WHERE org = $1 AND project_name = $2 AND NOT (ado_repo_id = ANY(COALESCE($3::text[], '{}'))) AND status <> 'INACCESSIBLE' AND observed_at <= $4`,
		org, project, seen, at.UTC())
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// GetRepo loads a repository by internal id.
func GetRepo(ctx context.Context, db DB, id int64) (*Repo, error) {
	r := &Repo{ID: id}
	var def *string
	err := db.QueryRow(ctx, `SELECT org, project_id, project_name, ado_repo_id, name, default_ref, size_bytes, web_url, remote_url, status, status_detail
		FROM repo WHERE id = $1`, id).Scan(&r.Org, &r.ProjectID, &r.ProjectName, &r.ADORepoID, &r.Name, &def, &r.SizeBytes, &r.WebURL,
		&r.RemoteURL, &r.Status, &r.StatusDetail)
	if err != nil {
		return nil, err
	}
	if def != nil {
		r.DefaultRef = *def
	}
	return r, nil
}

// SaveDiscoverySnapshot records what a discovery listing returned.
func SaveDiscoverySnapshot(ctx context.Context, db DB, source, scope string, at time.Time, runID int64, complete bool, items any, count int) error {
	b, err := json.Marshal(items)
	if err != nil {
		return err
	}
	var run any
	if runID != 0 {
		run = runID
	}
	_, err = db.Exec(ctx, `INSERT INTO discovery_snapshot (source, scope, taken_at, run_id, complete, item_count, items)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`, source, scope, at.UTC(), run, complete, count, b)
	return err
}

// ---------------------------------------------------------------- pull requests

// PullRequest is the metadata of one PR (no title, description or merge message).
type PullRequest struct {
	RepoID                                                     int64
	Number                                                     int64
	Status                                                     string
	IsDraft                                                    bool
	CreatorID, ClosedByID                                      *int64
	CreatedAt                                                  time.Time
	ClosedAt                                                   *time.Time
	SourceRef, TargetRef, MergeStatus, MergeStrategy           string
	LastMergeSourceSHA, LastMergeTargetSHA, LastMergeCommitSHA string
	Reviewers                                                  []PRReviewer
}

// PRReviewer is the current reviewer state.
type PRReviewer struct {
	IdentityID                           int64
	Vote                                 int
	IsRequired, IsContainer, HasDeclined bool
}

// DetailDue says when a listed PR is scheduled for a detail (re-)fetch.
type DetailDue struct {
	Run           int64     // run that will fetch the detail; 0 = do not schedule
	OnlyIfChanged bool      // reconcile: schedule only new PRs, PRs whose state changed, PRs without complete detail …
	RefetchSince  time.Time // … and PRs created at or after this instant (rolling re-fetch window)
}

// UpsertPullRequest stores PR metadata unless a newer observation exists and schedules its detail fetch
// according to due. It returns the row id and whether this observation was applied.
func UpsertPullRequest(ctx context.Context, tx pgx.Tx, p PullRequest, observedAt time.Time, due_ DetailDue) (id int64, applied bool, err error) {
	var due any
	if due_.Run != 0 {
		due = due_.Run
	}
	if due_.OnlyIfChanged {
		// A changed reviewer vote means review activity happened: the history is re-fetched even though the PR's own
		// state did not change (otherwise the new standing vote would have no vote event and no time).
		var before string
		if err = tx.QueryRow(ctx, `SELECT COALESCE(string_agg(r.identity_id::text || ':' || r.vote::text, ',' ORDER BY r.identity_id), '')
			FROM pr_reviewer r JOIN pull_request q ON q.id = r.pull_request_id WHERE q.repo_id = $1 AND q.pr_number = $2`, p.RepoID, p.Number).Scan(&before); err != nil {
			return 0, false, err
		}
		votes := map[int64]int{}
		for _, r := range p.Reviewers {
			votes[r.IdentityID] = r.Vote
		}
		ids := make([]int64, 0, len(votes))
		for id := range votes {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		parts := make([]string, 0, len(ids))
		for _, id := range ids {
			parts = append(parts, fmt.Sprintf("%d:%d", id, votes[id]))
		}
		if strings.Join(parts, ",") != before {
			due_.OnlyIfChanged = false
		}
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO pull_request (repo_id, pr_number, status, is_draft, creator_identity_id, closed_by_identity_id, created_at, closed_at,
		                          source_ref, target_ref, merge_status, merge_strategy, last_merge_source_sha, last_merge_target_sha,
		                          last_merge_commit_sha, observed_at, detail_due_run)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
		ON CONFLICT (repo_id, pr_number) DO UPDATE
		SET status = EXCLUDED.status, is_draft = EXCLUDED.is_draft,
		    creator_identity_id = COALESCE(EXCLUDED.creator_identity_id, pull_request.creator_identity_id),
		    closed_by_identity_id = COALESCE(EXCLUDED.closed_by_identity_id, pull_request.closed_by_identity_id),
		    created_at = EXCLUDED.created_at, closed_at = EXCLUDED.closed_at, source_ref = EXCLUDED.source_ref,
		    target_ref = EXCLUDED.target_ref, merge_status = EXCLUDED.merge_status,
		    merge_strategy = CASE WHEN EXCLUDED.merge_strategy <> '' THEN EXCLUDED.merge_strategy ELSE pull_request.merge_strategy END,
		    last_merge_source_sha = EXCLUDED.last_merge_source_sha, last_merge_target_sha = EXCLUDED.last_merge_target_sha,
		    last_merge_commit_sha = EXCLUDED.last_merge_commit_sha, observed_at = EXCLUDED.observed_at,
		    detail_due_run = CASE
		        WHEN EXCLUDED.detail_due_run IS NULL THEN pull_request.detail_due_run
		        WHEN NOT $18 THEN EXCLUDED.detail_due_run
		        WHEN pull_request.status <> EXCLUDED.status OR pull_request.closed_at IS DISTINCT FROM EXCLUDED.closed_at
		          OR pull_request.last_merge_commit_sha <> EXCLUDED.last_merge_commit_sha
		          OR pull_request.last_merge_source_sha <> EXCLUDED.last_merge_source_sha
		          OR pull_request.detail_status <> 'COMPLETE' OR EXCLUDED.created_at >= $19 THEN EXCLUDED.detail_due_run
		        ELSE pull_request.detail_due_run END
		WHERE pull_request.observed_at <= EXCLUDED.observed_at
		RETURNING id`,
		p.RepoID, p.Number, p.Status, p.IsDraft, p.CreatorID, p.ClosedByID, p.CreatedAt.UTC(), p.ClosedAt, p.SourceRef, p.TargetRef,
		p.MergeStatus, p.MergeStrategy, p.LastMergeSourceSHA, p.LastMergeTargetSHA, p.LastMergeCommitSHA, observedAt.UTC(), due,
		due_.OnlyIfChanged, due_.RefetchSince.UTC()).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		// Stale observation: keep the newer state. An unconditional detail request is still honoured.
		if due_.OnlyIfChanged {
			due = nil
		}
		if err = tx.QueryRow(ctx, `UPDATE pull_request SET detail_due_run = COALESCE($3, detail_due_run)
			WHERE repo_id = $1 AND pr_number = $2 RETURNING id`, p.RepoID, p.Number, due).Scan(&id); err != nil {
			return 0, false, err
		}
		return id, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("storage: upsert PR %d: %w", p.Number, err)
	}
	if _, err = tx.Exec(ctx, `DELETE FROM pr_reviewer WHERE pull_request_id = $1`, id); err != nil {
		return 0, false, err
	}
	seen := map[int64]bool{}
	for _, r := range p.Reviewers {
		if seen[r.IdentityID] {
			continue
		}
		seen[r.IdentityID] = true
		if _, err = tx.Exec(ctx, `INSERT INTO pr_reviewer (pull_request_id, identity_id, vote, is_required, is_container, has_declined)
			VALUES ($1,$2,$3,$4,$5,$6)`, id, r.IdentityID, r.Vote, r.IsRequired, r.IsContainer, r.HasDeclined); err != nil {
			return 0, false, err
		}
	}
	return id, true, nil
}

// PRIteration is one pushed revision.
type PRIteration struct {
	ID                                      int
	CreatedAt                               time.Time
	Reason, SourceSHA, TargetSHA, CommonSHA string
	AuthorID                                *int64
	ContentSig                              *string
	SigStatus                               string // OK | UNKNOWN | TOO_LARGE
	ChangeCount                             *int
}

// PRThread is one thread with its comments (metadata only).
type PRThread struct {
	ID                            int64
	PublishedAt                   time.Time
	LastUpdatedAt                 *time.Time
	ThreadType, Status            string
	IsDeleted, HasFileContext     bool
	IterFirst, IterSecond         *int
	OrigIterFirst, OrigIterSecond *int
	ChangeTrackingID              *int
	VoteResult                    *int
	ActorID                       *int64
	RefNewHeadSHA                 string
	Comments                      []PRComment
}

// PRComment is one comment's metadata.
type PRComment struct {
	ID, ParentID                       int
	AuthorID                           *int64
	Type                               string
	PublishedAt                        time.Time
	LastUpdatedAt, LastContentUpdateAt *time.Time
	IsDeleted                          bool
	ContentLength                      int
}

// SavePRDetail replaces the iterations, threads and comments of a PR, unless a newer detail observation
// is already stored (parallel backfill and sync must not regress state).
func SavePRDetail(ctx context.Context, tx pgx.Tx, prID int64, its []PRIteration, threads []PRThread, observedAt time.Time) (applied bool, err error) {
	var maxUpdated *time.Time
	for _, t := range threads {
		u := t.PublishedAt
		if t.LastUpdatedAt != nil && t.LastUpdatedAt.After(u) {
			u = *t.LastUpdatedAt
		}
		if maxUpdated == nil || u.After(*maxUpdated) {
			uu := u
			maxUpdated = &uu
		}
	}
	tag, err := tx.Exec(ctx, `
		UPDATE pull_request SET detail_status = 'COMPLETE', detail_observed_at = $2, detail_error = '', threads_last_updated = $3
		WHERE id = $1 AND (detail_observed_at IS NULL OR detail_observed_at <= $2)`, prID, observedAt.UTC(), maxUpdated)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if _, err = tx.Exec(ctx, `DELETE FROM pr_thread WHERE pull_request_id = $1`, prID); err != nil { // comments cascade
		return false, err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM pr_iteration WHERE pull_request_id = $1`, prID); err != nil {
		return false, err
	}
	itRows := make([][]any, 0, len(its))
	for _, it := range its {
		status := it.SigStatus
		if status == "" {
			status = "UNKNOWN"
		}
		itRows = append(itRows, []any{prID, it.ID, it.CreatedAt.UTC(), it.Reason, it.SourceSHA, it.TargetSHA, it.CommonSHA, it.AuthorID,
			it.ContentSig, status, it.ChangeCount})
	}
	if _, err = tx.CopyFrom(ctx, pgx.Identifier{"pr_iteration"}, []string{"pull_request_id", "iteration_id", "created_at", "reason",
		"source_sha", "target_sha", "common_sha", "author_identity_id", "content_sig", "sig_status", "change_count"}, pgx.CopyFromRows(itRows)); err != nil {
		return false, fmt.Errorf("storage: iterations: %w", err)
	}
	var thRows, cRows [][]any
	for _, t := range threads {
		thRows = append(thRows, []any{prID, t.ID, t.PublishedAt.UTC(), t.LastUpdatedAt, t.ThreadType, t.IsDeleted, t.Status, t.HasFileContext,
			t.IterFirst, t.IterSecond, t.OrigIterFirst, t.OrigIterSecond, t.ChangeTrackingID, t.VoteResult, t.ActorID, t.RefNewHeadSHA})
		for _, c := range t.Comments {
			cRows = append(cRows, []any{prID, t.ID, c.ID, c.ParentID, c.AuthorID, c.Type, c.PublishedAt.UTC(), c.LastUpdatedAt,
				c.LastContentUpdateAt, c.IsDeleted, c.ContentLength})
		}
	}
	if _, err = tx.CopyFrom(ctx, pgx.Identifier{"pr_thread"}, []string{"pull_request_id", "thread_id", "published_at", "last_updated_at",
		"thread_type", "is_deleted", "status", "has_file_context", "iter_first", "iter_second", "orig_iter_first", "orig_iter_second",
		"change_tracking_id", "vote_result", "actor_identity_id", "ref_new_head_sha"}, pgx.CopyFromRows(thRows)); err != nil {
		return false, fmt.Errorf("storage: threads: %w", err)
	}
	if _, err = tx.CopyFrom(ctx, pgx.Identifier{"pr_comment"}, []string{"pull_request_id", "thread_id", "comment_id", "parent_comment_id",
		"author_identity_id", "comment_type", "published_at", "last_updated_at", "last_content_update_at", "is_deleted", "content_length"},
		pgx.CopyFromRows(cRows)); err != nil {
		return false, fmt.Errorf("storage: comments: %w", err)
	}
	return true, nil
}

// MarkPRDetailUnavailable records that review history could not be fetched (unknown, never zero).
func MarkPRDetailUnavailable(ctx context.Context, db DB, prID int64, reason string, at time.Time) error {
	_, err := db.Exec(ctx, `UPDATE pull_request SET detail_status = 'UNAVAILABLE', detail_error = $2, detail_observed_at = $3
		WHERE id = $1 AND (detail_observed_at IS NULL OR detail_observed_at <= $3) AND detail_status <> 'COMPLETE'`,
		prID, truncate(reason, 300), at.UTC())
	return err
}

// PRDue is a PR whose detail must be fetched by the current run.
type PRDue struct {
	ID          int64
	Number      int64
	Status      string
	TargetRef   string
	ClosedAt    *time.Time
	HasClosedBy bool // the completing actor is already stored
}

// PRsDueForDetail lists PRs scheduled by a run that this run has not yet fetched (resume-safe).
func PRsDueForDetail(ctx context.Context, db DB, repoID, runID int64, runStarted time.Time) ([]PRDue, error) {
	rows, err := db.Query(ctx, `
		SELECT id, pr_number, status, target_ref, closed_at, closed_by_identity_id IS NOT NULL FROM pull_request
		WHERE repo_id = $1 AND detail_due_run = $2 AND (detail_observed_at IS NULL OR detail_observed_at < $3)
		ORDER BY pr_number`, repoID, runID, runStarted.UTC())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (PRDue, error) {
		var p PRDue
		err := r.Scan(&p.ID, &p.Number, &p.Status, &p.TargetRef, &p.ClosedAt, &p.HasClosedBy)
		return p, err
	})
}

// ---------------------------------------------------------------- contribution branch

// BranchSetting is one effective-dated contribution branch row.
type BranchSetting struct {
	Ref           string
	EffectiveFrom *time.Time // nil = since inception
	EffectiveTo   *time.Time
	Origin        string
}

// BranchSettings returns the contribution branch history of a repository.
func BranchSettings(ctx context.Context, db DB, repoID int64) ([]BranchSetting, error) {
	rows, err := db.Query(ctx, `SELECT ref, NULLIF(effective_from, '-infinity'), effective_to, origin FROM contribution_branch
		WHERE repo_id = $1 ORDER BY effective_from, id`, repoID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (BranchSetting, error) {
		var b BranchSetting
		err := r.Scan(&b.Ref, &b.EffectiveFrom, &b.EffectiveTo, &b.Origin)
		return b, err
	})
}

// CompletedPRTargets counts completed PRs per target ref (all authors) — the inference evidence.
func CompletedPRTargets(ctx context.Context, db DB, repoID int64) (map[string]int, error) {
	rows, err := db.Query(ctx, `SELECT target_ref, count(*) FROM pull_request WHERE repo_id = $1 AND status = 'completed' GROUP BY target_ref`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var ref string
		var n int
		if err := rows.Scan(&ref, &n); err != nil {
			return nil, err
		}
		out[ref] = n
	}
	return out, rows.Err()
}

// SaveBranchInference records an inference attempt and, when apply is set and no setting exists yet,
// persists it as the contribution branch since inception.
func SaveBranchInference(ctx context.Context, tx pgx.Tx, repoID, runID int64, at time.Time, status, ref string, sample int,
	distribution any, defaultRef, note string, apply bool) (applied bool, err error) {
	dist, err := json.Marshal(distribution)
	if err != nil {
		return false, err
	}
	if apply && ref != "" {
		var n int
		if err = tx.QueryRow(ctx, `SELECT count(*) FROM contribution_branch WHERE repo_id = $1`, repoID).Scan(&n); err != nil {
			return false, err
		}
		if n == 0 {
			if _, err = tx.Exec(ctx, `INSERT INTO contribution_branch (repo_id, ref, origin, reason, created_by)
				VALUES ($1,$2,'inferred',$3,'scraper')`, repoID, ref, "most frequent target of completed PRs ("+status+")"); err != nil {
				return false, err
			}
			applied = true
		}
	}
	var run, inferred, def any
	if runID != 0 {
		run = runID
	}
	if ref != "" {
		inferred = ref
	}
	if defaultRef != "" {
		def = defaultRef
	}
	_, err = tx.Exec(ctx, `INSERT INTO branch_inference (repo_id, run_id, at, status, inferred_ref, sample, distribution, default_ref, applied, note)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, repoID, run, at.UTC(), status, inferred, sample, dist, def, applied, note)
	return applied, err
}

// SetContributionBranch applies a manual, effective-dated override: the currently open setting is closed
// at `from` and a new one starts there. The change is audited; history is recomputed only by an explicit recompute.
func SetContributionBranch(ctx context.Context, tx pgx.Tx, repoID int64, ref string, from *time.Time, reason, actor string) error {
	if !strings.HasPrefix(ref, "refs/") {
		return fmt.Errorf("storage: %q is not a full ref name (expected refs/heads/…)", ref)
	}
	if from == nil {
		// Replace the whole history: the override applies since inception.
		if _, err := tx.Exec(ctx, `DELETE FROM contribution_branch WHERE repo_id = $1`, repoID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO contribution_branch (repo_id, ref, origin, reason, created_by) VALUES ($1,$2,'manual',$3,$4)`,
			repoID, ref, reason, actor); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(ctx, `DELETE FROM contribution_branch WHERE repo_id = $1 AND effective_from >= $2`, repoID, from.UTC()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE contribution_branch SET effective_to = $2 WHERE repo_id = $1 AND (effective_to IS NULL OR effective_to > $2)`,
			repoID, from.UTC()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO contribution_branch (repo_id, ref, effective_from, origin, reason, created_by)
			VALUES ($1,$2,$3,'manual',$4,$5)`, repoID, ref, from.UTC(), reason, actor); err != nil {
			return err
		}
	}
	return Audit(ctx, tx, actor, "contribution_branch.set", fmt.Sprintf("repo:%d", repoID), map[string]any{"ref": ref, "from": from, "reason": reason})
}

// IntegrationRef is the branch commits and merges are measured on: the current contribution branch when one is set
// (inferred or manual), else the default ref. The teams integrate into a development branch and rarely release into
// the default branch, so measuring on the default ref would show almost nothing.
func IntegrationRef(ctx context.Context, db DB, repoID int64, defaultRef string) (string, error) {
	var ref string
	err := db.QueryRow(ctx, `SELECT ref FROM contribution_branch WHERE repo_id = $1 AND effective_to IS NULL
		ORDER BY effective_from DESC, id DESC LIMIT 1`, repoID).Scan(&ref)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && ref == "") {
		return defaultRef, nil
	}
	return ref, err
}
