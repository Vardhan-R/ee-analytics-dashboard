package collect

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"ee-analytics/internal/ado"
	"ee-analytics/internal/config"
	"ee-analytics/internal/graph"
	"ee-analytics/internal/httpx"
	"ee-analytics/internal/metrics"
	"ee-analytics/internal/orchestrator"
	"ee-analytics/internal/storage"
)

// ---------------------------------------------------------------- organisation (Microsoft Graph)

type rawPerson struct {
	ID      string `json:"id"`
	Manager string `json:"manager,omitempty"`
	Depth   int    `json:"depth"`
	Name    string `json:"name"`
	Title   string `json:"title"`
	Mail    string `json:"mail"`
	UPN     string `json:"upn"`
	Enabled *bool  `json:"enabled,omitempty"`
}

func (d *Deps) tenant() string {
	if t := strings.TrimSpace(d.Cfg.Organisation.TenantID); t != "" && !config.IsPlaceholder(t) {
		return strings.ToLower(t)
	}
	return "default"
}

// handleOrg takes a full hierarchy snapshot: every descendant of the root, traversing through managers
// regardless of their activity. A partial traversal (missing permission on a subtree) is stored as an
// incomplete snapshot and never replaces a complete one for metrics.
func (d *Deps) handleOrg(ctx context.Context, uc *orchestrator.UnitContext) error {
	root := strings.TrimSpace(d.Cfg.Organisation.EVPEmailOrObjectID)
	if config.IsPlaceholder(root) {
		return orchestrator.Permanent(errors.New("organisation.evp_email_or_object_id is not configured (verified e-mail/UPN or Entra object id required)"))
	}
	h, err := d.Graph.Traverse(ctx, root, graph.TraverseOptions{MaxConcurrent: 4, MaxNodes: d.Cfg.Organisation.MaxPeople})
	if err != nil {
		return fmt.Errorf("hierarchy traversal: %w", err)
	}
	// organisation.forced_members: attach these people, with their own subtrees, under the configured manager (the
	// root when none is configured or the manager is not in the tree). Someone already in the tree stays under their
	// real manager.
	seen := map[string]bool{strings.ToLower(h.Root.ID): true}
	for _, n := range h.Nodes {
		seen[strings.ToLower(n.User.ID)] = true
	}
	for _, f := range d.Cfg.Organisation.ForcedMembers {
		person := strings.TrimSpace(f.Person)
		if person == "" {
			continue
		}
		x, err := d.Graph.Traverse(ctx, person, graph.TraverseOptions{MaxConcurrent: 4, MaxNodes: d.Cfg.Organisation.MaxPeople})
		if err != nil {
			return fmt.Errorf("forced member %s: %w", person, err)
		}
		if seen[strings.ToLower(x.Root.ID)] {
			continue // already in the tree under their real manager
		}
		managerID, depth := h.Root.ID, 1
		if m := strings.TrimSpace(f.Manager); m != "" {
			if id, mdepth, ok := findInHierarchy(h, m); ok {
				managerID, depth = id, mdepth+1
			} else {
				h.Anomalies = append(h.Anomalies, graph.Anomaly{Kind: "forced_manager_missing", SubjectID: x.Root.ID, ManagerID: h.Root.ID,
					Detail: "forced member's configured manager is not in the tree; attached under the root"})
			}
		}
		seen[strings.ToLower(x.Root.ID)] = true
		h.Nodes = append(h.Nodes, graph.Node{User: x.Root, ManagerID: managerID, Depth: depth})
		for _, n := range x.Nodes {
			if !seen[strings.ToLower(n.User.ID)] {
				seen[strings.ToLower(n.User.ID)] = true
				n.Depth += depth
				h.Nodes = append(h.Nodes, n)
			}
		}
		h.Anomalies = append(h.Anomalies, x.Anomalies...)
		h.Complete = h.Complete && x.Complete
	}
	at := d.now()
	people := []storage.Person{{ObjectID: h.Root.ID, DisplayName: h.Root.DisplayName, JobTitle: h.Root.JobTitle, Mail: h.Root.Mail,
		UPN: h.Root.UPN, UserType: h.Root.UserType, AccountEnabled: h.Root.AccountEnabled}}
	raw := []rawPerson{{ID: h.Root.ID, Name: h.Root.DisplayName, Title: h.Root.JobTitle, Mail: h.Root.Mail, UPN: h.Root.UPN, Enabled: h.Root.AccountEnabled}}
	for _, n := range h.Nodes {
		people = append(people, storage.Person{ObjectID: n.User.ID, DisplayName: n.User.DisplayName, JobTitle: n.User.JobTitle,
			Mail: n.User.Mail, UPN: n.User.UPN, UserType: n.User.UserType, AccountEnabled: n.User.AccountEnabled,
			ManagerObjectID: n.ManagerID, Depth: n.Depth})
		raw = append(raw, rawPerson{ID: n.User.ID, Manager: n.ManagerID, Depth: n.Depth, Name: n.User.DisplayName, Title: n.User.JobTitle,
			Mail: n.User.Mail, UPN: n.User.UPN, Enabled: n.User.AccountEnabled})
	}
	status, detail := "OK", fmt.Sprintf("%d people under the root; %d anomalies", len(h.Nodes), len(h.Anomalies))
	if !h.Complete {
		status = "PARTIAL"
		detail = "traversal incomplete (a subtree could not be read): " + detail
	}
	n := int64(len(h.Nodes))
	return uc.Complete(ctx, progress{Items: n}, func(tx pgx.Tx) error {
		// The snapshot is stamped with the run cutoff: it is the membership "as of" that cutoff (Graph offers no
		// historical view), which is what a later recompute for the same cutoff must select.
		if _, err := storage.SaveOrgSnapshot(ctx, tx, d.tenant(), people, h.Complete, h.Anomalies, uc.Run.Cutoff, uc.Run.ID); err != nil {
			return err
		}
		if err := storage.PutRaw(ctx, tx, storage.Raw{Source: SrcGraph, EntityKind: "hierarchy", EntityKey: strings.ToLower(h.Root.ID),
			Endpoint: "users/{id}/directReports", SchemaVersion: 1, Payload: raw, ObservedAt: at, RunID: uc.Run.ID}); err != nil {
			return err
		}
		return storage.PutCoverage(ctx, tx, storage.Coverage{Source: SrcGraph, ScopeKey: "org", Stream: StreamOrg, Label: "Organisation hierarchy",
			Status: status, Detail: detail, DataThrough: &at, Success: h.Complete, At: at, SampleSize: &n, Gaps: int64(len(h.Anomalies)), RunID: uc.Run.ID})
	})
}

// ---------------------------------------------------------------- repository discovery

type repoParams struct {
	RepoID    int64      `json:"repo_id"`
	ADORepoID string     `json:"ado_repo_id"`
	Name      string     `json:"name"`
	Full      bool       `json:"full"`            // list every PR of the repository (backfill, new scope, reconcile)
	Reconcile bool       `json:"reconcile"`       // full listing that re-fetches detail only where something changed
	Since     *time.Time `json:"since,omitempty"` // incremental lower bound (checkpoint − overlap)
	From      *time.Time `json:"from,omitempty"`  // explicit repair window
	To        *time.Time `json:"to,omitempty"`
}

func repoScope(adoRepoID string) string { return "repo:" + adoRepoID }

// scanChainPrefix names the per-repository chain of the pipeline-scan unit (independent of the repository chain).
const scanChainPrefix = "ado:scans:"

// handleADORepos rediscovers every accessible repository of the configured project (never other
// projects) and plans the per-repository chain. A repository without a completed backfill gets an
// inception backfill even during a weekly sync; it is never initialised at the current checkpoint.
func (d *Deps) handleADORepos(ctx context.Context, uc *orchestrator.UnitContext) error {
	repos, err := d.ADO.ListRepositories(ctx)
	if err != nil {
		return fmt.Errorf("list repositories: %w", err)
	}
	at := d.now()
	sort.Slice(repos, func(i, j int) bool { return repos[i].ID < repos[j].ID })
	type item struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		State string `json:"state"`
	}
	var items []item
	var seen []string
	var live []string // scopes that still exist and are collected: everything else no longer has a refreshable checkpoint
	var kids []orchestrator.NewUnit
	project := d.Cfg.ADO.Project
	run := uc.Run
	err = uc.Complete(ctx, progress{Items: int64(len(repos))}, func(tx pgx.Tx) error {
		for _, r := range repos {
			if !strings.EqualFold(r.ProjectName, project) {
				continue // defensive: never expand to another project
			}
			seen = append(seen, strings.ToLower(r.ID)) // listed ⇒ still exists and is accessible, even when excluded by config
			if !d.repoAllowed(r.Name) {
				continue
			}
			status, detail := "ACTIVE", ""
			switch {
			case r.IsDisabled:
				status, detail = "DISABLED", "repository is disabled in Azure DevOps"
			case r.DefaultBranch == "":
				status, detail = "EMPTY", "no default branch (empty repository)"
			}
			id, err := storage.UpsertRepo(ctx, tx, storage.Repo{Org: d.ADOOrg, ProjectID: r.ProjectID, ProjectName: r.ProjectName,
				ADORepoID: strings.ToLower(r.ID), Name: r.Name, DefaultRef: r.DefaultBranch, SizeBytes: r.Size, WebURL: r.WebURL,
				RemoteURL: r.RemoteURL, Status: status, StatusDetail: detail}, at)
			if err != nil {
				return err
			}
			rid := strings.ToLower(r.ID)
			items = append(items, item{ID: rid, Name: r.Name, State: status})
			if status == "DISABLED" {
				if err := storage.PutCoverage(ctx, tx, storage.Coverage{Source: SrcADO, ScopeKey: repoScope(rid), Stream: StreamPRs, Label: r.Name,
					Status: "INACCESSIBLE", Detail: detail, At: at, RunID: run.ID}); err != nil {
					return err
				}
				continue
			}
			live = append(live, repoScope(rid))
			p := repoParams{RepoID: id, ADORepoID: rid, Name: r.Name}
			cp, err := orchestrator.GetCheckpoint(ctx, tx, SrcADO, repoScope(rid), StreamPRs)
			if err != nil {
				return err
			}
			switch {
			case run.WindowFrom != nil || run.WindowTo != nil:
				p.From, p.To = run.WindowFrom, run.WindowTo
			case run.Mode == orchestrator.ModeBackfill || cp == nil:
				p.Full = true
			case run.Reconcile || cp.LastReconciledAt == nil ||
				run.Cutoff.Sub(*cp.LastReconciledAt) >= time.Duration(d.Cfg.Collection.ReconcileDays)*24*time.Hour:
				// Periodic reconciliation: re-list everything; re-fetch detail where the PR changed (or all with a deep reconcile).
				p.Full, p.Reconcile = true, !deepReconcile(run)
			default:
				since := cp.HighWater.Add(-d.Cfg.Overlap())
				p.Since = &since
			}
			chain := "ado:" + repoScope(rid)
			if run.Mode == orchestrator.ModeDiscover || run.Mode == orchestrator.ModeProbe {
				continue
			}
			kids = append(kids,
				unit(stPRMeta, KindADOPRs, SrcADO, chain, rid, p),
				unit(stBranch, KindADOBranch, SrcADO, chain, rid, p),
				unit(stDetail, KindADODetail, SrcADO, chain, rid, p))
			if status == "ACTIVE" {
				kids = append(kids, unit(stGit, KindGit, SrcADO, chain, rid, p))
				if d.Cfg.Security.VeracodeCI.Enabled {
					// Scan evidence comes from the pipeline API only, so it has its own chain: a clone or a review
					// history that keeps failing must not stop it (pull-request runs expire after about 30 days).
					kids = append(kids, unit(stScans, KindCIScans, SrcADO, scanChainPrefix+rid, rid, p))
				}
			}
		}
		if _, err := storage.MarkReposNotListed(ctx, tx, d.ADOOrg, project, seen, at); err != nil {
			return err
		}
		// The listing is complete here, so a checkpoint of a repository that is gone, disabled or excluded by the
		// configuration is retired (kept, but no longer judged for freshness). A probe sees a narrowed scope and
		// must not conclude anything about the rest.
		if run.Mode != orchestrator.ModeProbe {
			if _, err := orchestrator.RetireCheckpoints(ctx, tx, SrcADO, "repo:", live,
				"repository is no longer collected (deleted, disabled, inaccessible or excluded by configuration)", at); err != nil {
				return err
			}
		}
		if err := storage.SaveDiscoverySnapshot(ctx, tx, SrcADO, d.ADOOrg+"/"+project, at, run.ID, true, items, len(items)); err != nil {
			return err
		}
		n := int64(len(items))
		if err := storage.PutCoverage(ctx, tx, storage.Coverage{Source: SrcADO, ScopeKey: "project:" + project, Stream: "repositories",
			Label: "Repository discovery (" + project + ")", Status: "OK", DataThrough: &at, Success: true, At: at, SampleSize: &n, RunID: run.ID}); err != nil {
			return err
		}
		return uc.Spawn(ctx, tx, kids)
	})
	return err
}

// deepReconcile reports whether the run asked to re-fetch the detail of every PR during reconciliation.
func deepReconcile(run *orchestrator.Run) bool {
	var p struct {
		Deep bool `json:"deep_reconcile"`
	}
	_ = json.Unmarshal(run.Params, &p)
	return p.Deep
}

// ---------------------------------------------------------------- pull request metadata

func (d *Deps) adoIdentity(ref ado.IdentityRef) storage.Identity {
	return storage.Identity{Source: "ado", Scope: d.ADOOrg, ExternalID: strings.ToLower(ref.ID), DisplayName: ref.DisplayName,
		UniqueName: ref.UniqueName, Descriptor: ref.Descriptor, IsContainer: ref.IsContainer}
}

// lockedCache makes an identity cache safe for the detail workers.
type lockedCache struct {
	mu sync.Mutex
	c  *storage.IdentityCache
}

func (l *lockedCache) id(ctx context.Context, i storage.Identity) (*int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.c.ID(ctx, i)
}

func (d *Deps) toStoragePR(ctx context.Context, cache *lockedCache, repoID int64, p ado.PullRequest) (storage.PullRequest, error) {
	out := storage.PullRequest{RepoID: repoID, Number: p.ID, Status: p.Status, IsDraft: p.IsDraft, CreatedAt: p.CreationDate,
		ClosedAt: p.ClosedDate, SourceRef: p.SourceRefName, TargetRef: p.TargetRefName, MergeStatus: p.MergeStatus,
		MergeStrategy: p.MergeStrategy, LastMergeSourceSHA: p.LastMergeSourceCommit, LastMergeTargetSHA: p.LastMergeTargetCommit,
		LastMergeCommitSHA: p.LastMergeCommit}
	var err error
	if out.CreatorID, err = cache.id(ctx, d.adoIdentity(p.CreatedBy)); err != nil {
		return out, err
	}
	if p.ClosedBy != nil {
		if out.ClosedByID, err = cache.id(ctx, d.adoIdentity(*p.ClosedBy)); err != nil {
			return out, err
		}
	}
	for _, r := range p.Reviewers {
		id, err := cache.id(ctx, d.adoIdentity(r.IdentityRef))
		if err != nil {
			return out, err
		}
		if id == nil {
			continue
		}
		out.Reviewers = append(out.Reviewers, storage.PRReviewer{IdentityID: *id, Vote: r.Vote, IsRequired: r.IsRequired,
			IsContainer: r.IsContainer, HasDeclined: r.HasDeclined})
	}
	return out, nil
}

// handleADOPRs lists pull-request metadata for one repository across ALL target branches and statuses.
//
// Backfill/new scope/reconcile: the complete list. Incremental: PRs created inside the rolling re-fetch
// window, PRs closed since the checkpoint minus overlap, and every active PR. Azure DevOps has no
// "updated since" filter, so late edits to older PRs are only caught by the periodic reconcile.
// Every listed PR is scheduled for a detail (re-)fetch by this run.
func (d *Deps) handleADOPRs(ctx context.Context, uc *orchestrator.UnitContext) error {
	var p repoParams
	if err := uc.Params(&p); err != nil {
		return orchestrator.Permanent(err)
	}
	cutoff := uc.Run.Cutoff
	var queries []ado.PRQuery
	switch {
	case p.From != nil || p.To != nil:
		queries = []ado.PRQuery{
			{Status: "all", TimeRangeType: "created", MinTime: p.From, MaxTime: p.To},
			{Status: "all", TimeRangeType: "closed", MinTime: p.From, MaxTime: p.To},
		}
	case p.Full:
		queries = []ado.PRQuery{{Status: "all"}}
	default:
		refetch := cutoff.AddDate(0, 0, -d.Cfg.Collection.PRRefetchDays)
		queries = []ado.PRQuery{
			{Status: "all", TimeRangeType: "created", MinTime: &refetch},
			{Status: "all", TimeRangeType: "closed", MinTime: p.Since},
			{Status: "active"},
		}
	}
	cache := &lockedCache{c: storage.NewIdentityCache(d.Store.Pool, d.now())}
	due := storage.DetailDue{Run: uc.Run.ID, OnlyIfChanged: p.Reconcile, RefetchSince: cutoff.AddDate(0, 0, -d.Cfg.Collection.PRRefetchDays)}
	var total int64
	for _, q := range queries {
		err := d.ADO.ListPullRequests(ctx, p.ADORepoID, q, func(page []ado.PullRequest) error {
			at := d.now()
			rows := make([]storage.PullRequest, 0, len(page))
			keep := make([]ado.PullRequest, 0, len(page))
			for _, pr := range page {
				if !pr.CreationDate.Before(cutoff) {
					continue // created after the fixed run cutoff: left for the next run
				}
				row, err := d.toStoragePR(ctx, cache, p.RepoID, pr)
				if err != nil {
					return err
				}
				rows = append(rows, row)
				keep = append(keep, pr)
			}
			total += int64(len(rows))
			return uc.Checkpoint(ctx, progress{Items: total}, func(tx pgx.Tx) error {
				for i, row := range rows {
					if _, _, err := storage.UpsertPullRequest(ctx, tx, row, at, due); err != nil {
						return err
					}
					if err := storage.PutRaw(ctx, tx, storage.Raw{Source: SrcADO, EntityKind: "pull_request",
						EntityKey: fmt.Sprintf("%s/%d", p.ADORepoID, row.Number), Endpoint: "git/pullrequests", SchemaVersion: 1,
						Payload: keep[i], ObservedAt: at, RunID: uc.Run.ID}); err != nil {
						return err
					}
				}
				return nil
			})
		})
		if err != nil {
			return fmt.Errorf("list pull requests of %s: %w", p.Name, err)
		}
	}
	return uc.Complete(ctx, progress{Items: total}, nil)
}

// ---------------------------------------------------------------- contribution branch inference

// handleADOBranch infers the contribution branch once, from the targets of all completed PRs. An
// existing setting (inferred earlier or set manually) is never silently replaced; during a backfill
// the fresh distribution is still recorded as evidence.
func (d *Deps) handleADOBranch(ctx context.Context, uc *orchestrator.UnitContext) error {
	var p repoParams
	if err := uc.Params(&p); err != nil {
		return orchestrator.Permanent(err)
	}
	settings, err := storage.BranchSettings(ctx, d.Store.Pool, p.RepoID)
	if err != nil {
		return err
	}
	if len(settings) > 0 && !p.Full {
		return uc.Complete(ctx, progress{Note: "contribution branch already configured"}, nil)
	}
	repo, err := storage.GetRepo(ctx, d.Store.Pool, p.RepoID)
	if err != nil {
		return err
	}
	counts, err := storage.CompletedPRTargets(ctx, d.Store.Pool, p.RepoID)
	if err != nil {
		return err
	}
	inf := metrics.InferContributionBranch(counts, d.Cfg.Metrics.BranchSmallSample, repo.DefaultRef)
	at := d.now()
	return uc.Complete(ctx, progress{Items: int64(inf.Sample), Note: inf.Status}, func(tx pgx.Tx) error {
		_, err := storage.SaveBranchInference(ctx, tx, p.RepoID, uc.Run.ID, at, inf.Status, inf.Ref, inf.Sample, inf.Distribution,
			repo.DefaultRef, inf.Note, len(settings) == 0)
		return err
	})
}

// ---------------------------------------------------------------- pull request detail

func contentSignature(changes []ado.IterationChange) string {
	lines := make([]string, 0, len(changes))
	for _, c := range changes {
		lines = append(lines, c.Path+"\x00"+c.ChangeType+"\x00"+c.ObjectID+"\x00"+c.OriginalPath)
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:16])
}

func refAt(settings []storage.BranchSetting, at time.Time) (string, bool) {
	cfgs := make([]metrics.BranchConfig, 0, len(settings))
	for _, s := range settings {
		c := metrics.BranchConfig{Ref: s.Ref, EffectiveTo: s.EffectiveTo}
		if s.EffectiveFrom != nil {
			c.EffectiveFrom = *s.EffectiveFrom
		}
		cfgs = append(cfgs, c)
	}
	return metrics.ContributionRefAt(cfgs, at)
}

type rawDetail struct {
	Iterations []ado.Iteration `json:"iterations"`
	Threads    []ado.Thread    `json:"threads"`
}

// fetchDetail reads iterations, threads and (when needed) per-iteration content signatures of one PR.
func (d *Deps) fetchDetail(ctx context.Context, cache *lockedCache, adoRepoID string, pr storage.PRDue, wantSig bool) ([]storage.PRIteration, []storage.PRThread, rawDetail, error) {
	var raw rawDetail
	its, err := d.ADO.ListIterations(ctx, adoRepoID, pr.Number)
	if err != nil {
		return nil, nil, raw, err
	}
	threads, err := d.ADO.ListThreads(ctx, adoRepoID, pr.Number)
	if err != nil {
		return nil, nil, raw, err
	}
	raw = rawDetail{Iterations: its, Threads: threads}
	outIts := make([]storage.PRIteration, 0, len(its))
	for _, it := range its {
		row := storage.PRIteration{ID: it.ID, CreatedAt: it.CreatedDate, Reason: it.Reason, SourceSHA: it.SourceCommit,
			TargetSHA: it.TargetCommit, CommonSHA: it.CommonCommit, SigStatus: "UNKNOWN"}
		if row.AuthorID, err = cache.id(ctx, d.adoIdentity(it.Author)); err != nil {
			return nil, nil, raw, err
		}
		// Signatures are only needed to tell material pushes apart, i.e. when there are several revisions.
		if wantSig && len(its) > 1 {
			changes, cerr := d.ADO.ListIterationChanges(ctx, adoRepoID, pr.Number, it.ID, 0)
			switch {
			case cerr == nil && len(changes) > d.Cfg.Metrics.SignatureMaxFiles:
				n := len(changes)
				row.SigStatus, row.ChangeCount = "TOO_LARGE", &n
			case cerr == nil:
				sig, n := contentSignature(changes), len(changes)
				row.ContentSig, row.SigStatus, row.ChangeCount = &sig, "OK", &n
			case httpx.IsNotFound(cerr):
				// iteration content no longer retrievable: equivalence unknown (conservative fallback applies)
			default:
				return nil, nil, raw, cerr
			}
		}
		outIts = append(outIts, row)
	}
	outThreads := make([]storage.PRThread, 0, len(threads))
	for _, t := range threads {
		row := storage.PRThread{ID: t.ID, PublishedAt: t.PublishedDate, ThreadType: t.ThreadType, Status: t.Status, IsDeleted: t.IsDeleted,
			HasFileContext: t.HasFileContext, IterFirst: t.IterFirst, IterSecond: t.IterSecond, OrigIterFirst: t.OrigIterFirst,
			OrigIterSecond: t.OrigIterSecond, ChangeTrackingID: t.ChangeTrackingID, VoteResult: t.VoteResult, RefNewHeadSHA: t.RefNewHeadCommit}
		if !t.LastUpdatedDate.IsZero() {
			u := t.LastUpdatedDate
			row.LastUpdatedAt = &u
		}
		actor := t.VotedBy
		if actor == nil {
			actor = t.RefUpdatedBy
		}
		if actor != nil {
			if row.ActorID, err = cache.id(ctx, d.adoIdentity(*actor)); err != nil {
				return nil, nil, raw, err
			}
		}
		for _, c := range t.Comments {
			cr := storage.PRComment{ID: c.ID, ParentID: c.ParentID, Type: c.Type, PublishedAt: c.PublishedDate, IsDeleted: c.IsDeleted,
				ContentLength: c.ContentLength}
			if !c.LastUpdatedDate.IsZero() {
				u := c.LastUpdatedDate
				cr.LastUpdatedAt = &u
			}
			if !c.LastContentUpdatedDate.IsZero() {
				u := c.LastContentUpdatedDate
				cr.LastContentUpdateAt = &u
			}
			if cr.AuthorID, err = cache.id(ctx, d.adoIdentity(c.Author)); err != nil {
				return nil, nil, raw, err
			}
			row.Comments = append(row.Comments, cr)
		}
		outThreads = append(outThreads, row)
	}
	return outIts, outThreads, raw, nil
}

// handleADODetail fetches review history (iterations, threads, comments, vote events) for every PR this
// run scheduled. Each PR is persisted in its own transaction, so a retry or resume skips what is
// already stored. A PR whose history the API no longer serves is marked UNAVAILABLE (unknown, not zero).
func (d *Deps) handleADODetail(ctx context.Context, uc *orchestrator.UnitContext) error {
	var p repoParams
	if err := uc.Params(&p); err != nil {
		return orchestrator.Permanent(err)
	}
	due, err := storage.PRsDueForDetail(ctx, d.Store.Pool, p.RepoID, uc.Run.ID, uc.Run.StartedAt)
	if err != nil {
		return err
	}
	settings, err := storage.BranchSettings(ctx, d.Store.Pool, p.RepoID)
	if err != nil {
		return err
	}
	cache := &lockedCache{c: storage.NewIdentityCache(d.Store.Pool, d.now())}
	var done atomic.Int64
	g, gctx := errgroup.WithContext(ctx)
	workers := d.Cfg.Collection.DetailWorkers
	if workers < 1 {
		workers = 1
	}
	g.SetLimit(workers)
	for _, pr := range due {
		pr := pr
		g.Go(func() error {
			wantSig := d.Cfg.Collection.SignatureScope == "all"
			if !wantSig && pr.Status == "completed" && pr.ClosedAt != nil {
				if ref, ok := refAt(settings, *pr.ClosedAt); ok && ref == pr.TargetRef {
					wantSig = true
				}
			}
			its, threads, raw, err := d.fetchDetail(gctx, cache, p.ADORepoID, pr, wantSig)
			at := d.now()
			if err != nil {
				if httpx.IsNotFound(err) {
					return storage.MarkPRDetailUnavailable(gctx, d.Store.Pool, pr.ID, "review history not available from the API (HTTP 404)", at)
				}
				return fmt.Errorf("detail of PR %d: %w", pr.Number, err)
			}
			// The list endpoint omits the completing actor; the single-PR read supplies it (once per completed PR).
			var closedBy *int64
			if pr.Status == "completed" && !pr.HasClosedBy {
				full, gerr := d.ADO.GetPullRequest(gctx, p.ADORepoID, pr.Number)
				switch {
				case gerr == nil && full.ClosedBy != nil:
					if closedBy, err = cache.id(gctx, d.adoIdentity(*full.ClosedBy)); err != nil {
						return err
					}
				case gerr != nil && !httpx.IsNotFound(gerr):
					return fmt.Errorf("completing actor of PR %d: %w", pr.Number, gerr)
				}
			}
			err = d.Store.Tx(gctx, func(tx pgx.Tx) error {
				if closedBy != nil {
					if _, err := tx.Exec(gctx, `UPDATE pull_request SET closed_by_identity_id = $2 WHERE id = $1`, pr.ID, *closedBy); err != nil {
						return err
					}
				}
				applied, err := storage.SavePRDetail(gctx, tx, pr.ID, its, threads, at)
				if err != nil || !applied {
					return err
				}
				return storage.PutRaw(gctx, tx, storage.Raw{Source: SrcADO, EntityKind: "pr_detail",
					EntityKey: fmt.Sprintf("%s/%d", p.ADORepoID, pr.Number), Endpoint: "git/pullrequests/{id}/iterations+threads",
					SchemaVersion: 1, Payload: raw, ObservedAt: at, RunID: uc.Run.ID})
			})
			if err != nil {
				return fmt.Errorf("store detail of PR %d: %w", pr.Number, err)
			}
			if n := done.Add(1); n%25 == 0 {
				_ = uc.Checkpoint(gctx, progress{Items: n}, nil)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	return uc.Complete(ctx, progress{Items: done.Load()}, nil)
}

// ---------------------------------------------------------------- identity resolution

// handleIdentities resolves ADO identity GUIDs to Entra object ids through the ADO identity service.
// This is the verified basis for mapping ADO actors to people; display names are never used.
func (d *Deps) handleIdentities(ctx context.Context, uc *orchestrator.UnitContext) error {
	var total int64
	for {
		ids, err := storage.PendingADOIdentities(ctx, d.Store.Pool, d.ADOOrg, 500)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			break
		}
		resolved, err := d.ADO.ResolveIdentities(ctx, ids)
		if err != nil {
			return fmt.Errorf("resolve identities: %w", err)
		}
		found := map[string]ado.Identity{}
		for _, r := range resolved {
			found[strings.ToLower(r.ID)] = r
		}
		at := d.now()
		err = uc.Checkpoint(ctx, progress{Items: total + int64(len(ids))}, func(tx pgx.Tx) error {
			for _, id := range ids {
				r, ok := found[id]
				res := storage.ResolvedIdentity{ExternalID: id, Found: ok}
				if ok {
					res.EntraObjectID, res.TenantID, res.Mail, res.Account = r.EntraObjectID, r.TenantID, r.Mail, r.Account
					res.SchemaClass, res.DisplayName, res.IsContainer = r.SchemaClass, r.DisplayName, r.IsContainer
				}
				if err := storage.SaveResolvedIdentity(ctx, tx, d.ADOOrg, res, at); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		total += int64(len(ids))
	}
	return uc.Complete(ctx, progress{Items: total}, nil)
}

// findInHierarchy finds a person of a traversal (root included) by Entra object id, mail or UPN (case-insensitive)
// and returns their object id and depth.
func findInHierarchy(h *graph.Hierarchy, who string) (string, int, bool) {
	match := func(u graph.User) bool {
		return strings.EqualFold(u.ID, who) || (u.Mail != "" && strings.EqualFold(u.Mail, who)) || (u.UPN != "" && strings.EqualFold(u.UPN, who))
	}
	if match(h.Root) {
		return h.Root.ID, 0, true
	}
	for _, n := range h.Nodes {
		if match(n.User) {
			return n.User.ID, n.Depth, true
		}
	}
	return "", 0, false
}
