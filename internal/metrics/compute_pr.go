package metrics

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/storage"
)

type prRow struct {
	id, number                             int64
	status                                 string
	creator                                *int64
	created                                time.Time
	closed                                 *time.Time
	target, mergeSHA, sourceSHA, targetSHA string
	detail                                 string
}

type threadRow struct {
	id         int64
	published  time.Time
	typ        string
	deleted    bool
	iterSecond *int
	vote       *int
	actor      *int64
	comments   []commentRow
}

type commentRow struct {
	id, parent int
	author     *int64
	typ        string
	published  time.Time
	deleted    bool
}

type reviewerRow struct {
	identity  int64
	vote      int
	container bool
}

type locRow struct {
	status         string
	added, removed *int64
	files          *int
}

type refPeriod struct {
	ref  string
	from time.Time
	to   *time.Time
}

// defaultRefAt returns the default ref effective at an instant (history starts at the first observation;
// earlier instants use the earliest known value).
func defaultRefAt(hist []refPeriod, current string, at time.Time) string {
	for _, p := range hist {
		if !at.Before(p.from) && (p.to == nil || at.Before(*p.to)) {
			return p.ref
		}
	}
	if len(hist) > 0 && at.Before(hist[0].from) {
		return hist[0].ref
	}
	return current
}

// buildPRs derives, for every pull request created before the cutoff:
//   - report measures (all targets): authored/completed/merged evidence, cycle time, reviewer–PR
//     participation, reviewed revisions;
//   - qualifying-PR measures (completed PRs into the contribution branch applicable at completion):
//     LOC of the integrated change and the comment-based review iteration counts.
//
// State after the cutoff is ignored where the stored data allows: a PR closed after the cutoff is treated
// as still open, and feedback published after the cutoff is not counted.
func (b *builder) buildPRs(ctx context.Context) error {
	repos, err := b.repos(ctx)
	if err != nil {
		return err
	}
	for _, repo := range repos {
		if err := b.buildRepoPRs(ctx, repo); err != nil {
			return fmt.Errorf("repository %s: %w", repo.Name, err)
		}
	}
	return nil
}

func (b *builder) buildRepoPRs(ctx context.Context, repo repoRow) error {
	rows, err := b.tx.Query(ctx, `SELECT id, pr_number, status, creator_identity_id, created_at, closed_at, target_ref, last_merge_commit_sha,
		last_merge_source_sha, last_merge_target_sha, detail_status FROM pull_request WHERE repo_id = $1 AND created_at < $2 ORDER BY id`, repo.ID, b.cutoff)
	if err != nil {
		return err
	}
	prs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (prRow, error) {
		var p prRow
		err := r.Scan(&p.id, &p.number, &p.status, &p.creator, &p.created, &p.closed, &p.target, &p.mergeSHA, &p.sourceSHA, &p.targetSHA, &p.detail)
		return p, err
	})
	if err != nil || len(prs) == 0 {
		return err
	}

	revisions := map[int64][]Revision{}
	lastCommon := map[int64][2]string{} // last iteration: common sha, target sha
	irows, err := b.tx.Query(ctx, `SELECT i.pull_request_id, i.iteration_id, i.created_at, i.source_sha, i.target_sha, i.common_sha,
		COALESCE(i.content_sig,''), i.sig_status FROM pr_iteration i JOIN pull_request p ON p.id = i.pull_request_id
		WHERE p.repo_id = $1 ORDER BY i.pull_request_id, i.iteration_id`, repo.ID)
	if err != nil {
		return err
	}
	for irows.Next() {
		var pr int64
		var r Revision
		var common, sig, sigStatus string
		if err := irows.Scan(&pr, &r.ID, &r.At, &r.SourceSHA, &r.TargetSHA, &common, &sig, &sigStatus); err != nil {
			irows.Close()
			return err
		}
		if r.At.After(b.cutoff) {
			continue
		}
		r.ContentSig, r.SigKnown = sig, sigStatus == "OK"
		revisions[pr] = append(revisions[pr], r)
		lastCommon[pr] = [2]string{common, r.TargetSHA}
	}
	irows.Close()
	if err := irows.Err(); err != nil {
		return err
	}

	threads := map[int64][]*threadRow{}
	trows, err := b.tx.Query(ctx, `
		SELECT t.pull_request_id, t.thread_id, t.published_at, t.thread_type, t.is_deleted, t.iter_second, t.vote_result, t.actor_identity_id,
		       c.comment_id, c.parent_comment_id, c.author_identity_id, c.comment_type, c.published_at, c.is_deleted
		FROM pr_thread t JOIN pull_request p ON p.id = t.pull_request_id
		LEFT JOIN pr_comment c ON c.pull_request_id = t.pull_request_id AND c.thread_id = t.thread_id
		WHERE p.repo_id = $1 ORDER BY t.pull_request_id, t.thread_id, c.comment_id`, repo.ID)
	if err != nil {
		return err
	}
	var cur *threadRow
	var curPR int64
	for trows.Next() {
		var pr int64
		var t threadRow
		var cid, cparent *int
		var cauthor *int64
		var ctype *string
		var cpub *time.Time
		var cdel *bool
		if err := trows.Scan(&pr, &t.id, &t.published, &t.typ, &t.deleted, &t.iterSecond, &t.vote, &t.actor,
			&cid, &cparent, &cauthor, &ctype, &cpub, &cdel); err != nil {
			trows.Close()
			return err
		}
		if cur == nil || curPR != pr || cur.id != t.id {
			tt := t
			cur, curPR = &tt, pr
			threads[pr] = append(threads[pr], cur)
		}
		if cid != nil {
			cur.comments = append(cur.comments, commentRow{id: *cid, parent: *cparent, author: cauthor, typ: *ctype, published: *cpub, deleted: *cdel})
		}
	}
	trows.Close()
	if err := trows.Err(); err != nil {
		return err
	}

	reviewers := map[int64][]reviewerRow{}
	rrows, err := b.tx.Query(ctx, `SELECT r.pull_request_id, r.identity_id, r.vote, r.is_container FROM pr_reviewer r
		JOIN pull_request p ON p.id = r.pull_request_id WHERE p.repo_id = $1 ORDER BY r.pull_request_id, r.identity_id`, repo.ID)
	if err != nil {
		return err
	}
	for rrows.Next() {
		var pr int64
		var r reviewerRow
		if err := rrows.Scan(&pr, &r.identity, &r.vote, &r.container); err != nil {
			rrows.Close()
			return err
		}
		reviewers[pr] = append(reviewers[pr], r)
	}
	rrows.Close()

	locs := map[int64]locRow{}
	lrows, err := b.tx.Query(ctx, `SELECT l.pull_request_id, l.status, l.added, l.removed, l.file_count FROM pr_loc l
		JOIN pull_request p ON p.id = l.pull_request_id WHERE p.repo_id = $1`, repo.ID)
	if err != nil {
		return err
	}
	for lrows.Next() {
		var pr int64
		var l locRow
		if err := lrows.Scan(&pr, &l.status, &l.added, &l.removed, &l.files); err != nil {
			lrows.Close()
			return err
		}
		locs[pr] = l
	}
	lrows.Close()

	settings, err := storage.BranchSettings(ctx, b.tx, repo.ID)
	if err != nil {
		return err
	}
	branchCfg := make([]BranchConfig, 0, len(settings))
	for _, s := range settings {
		c := BranchConfig{Ref: s.Ref, EffectiveTo: s.EffectiveTo}
		if s.EffectiveFrom != nil {
			c.EffectiveFrom = *s.EffectiveFrom
		}
		branchCfg = append(branchCfg, c)
	}
	var defHist []refPeriod
	drows, err := b.tx.Query(ctx, `SELECT ref, effective_from, effective_to FROM repo_default_ref WHERE repo_id = $1 ORDER BY effective_from`, repo.ID)
	if err != nil {
		return err
	}
	for drows.Next() {
		var p refPeriod
		if err := drows.Scan(&p.ref, &p.from, &p.to); err != nil {
			drows.Close()
			return err
		}
		defHist = append(defHist, p)
	}
	drows.Close()
	currentDefault := ""
	if repo.DefaultRef != nil {
		currentDefault = *repo.DefaultRef
	}
	onDefault, gitKnown := b.onDefault[repo.ID]

	var prOut, commenterOut, reviewOut [][]any
	for _, p := range prs {
		creator := b.actorOf(p.creator)
		status, closed := p.status, p.closed
		if closed != nil && closed.After(b.cutoff) {
			status, closed = "active", nil // closed after the cutoff: still open as of the cutoff
		}
		completed := status == "completed" && closed != nil
		var cycle *int64
		var closeMonth *time.Time
		if completed {
			s := int64(closed.Sub(p.created) / time.Second)
			cycle = &s
			m := monthOf(*closed)
			closeMonth = &m
		}

		// ---- feedback evidence (humans other than the creator, up to the cutoff)
		detailOK := p.detail == "COMPLETE"
		var all, newThreads []Feedback
		type who struct {
			identity int64
			a        actor
		}
		byActor := map[string]who{}
		note := func(identity *int64) (actor, bool) {
			if identity == nil {
				return actor{}, false
			}
			a := b.actorOf(identity)
			if !a.human() || a.Key == creator.Key {
				return a, false
			}
			if _, ok := byActor[a.Key]; !ok {
				byActor[a.Key] = who{identity: *identity, a: a}
			}
			return a, true
		}
		voters := map[string]bool{}
		for _, t := range threads[p.id] {
			if t.deleted {
				continue
			}
			switch t.typ {
			case "":
				first := -1
				for i, c := range t.comments {
					if first < 0 || c.id < t.comments[first].id {
						first = i
					}
				}
				for i, c := range t.comments {
					if c.deleted || c.typ != "text" || c.published.After(b.cutoff) {
						continue
					}
					a, ok := note(c.author)
					if !ok {
						continue
					}
					f := Feedback{Actor: a.Key, At: c.published, Kind: Comment, ThreadID: t.id}
					if i == first && c.parent == 0 {
						f.NewThread = true
						if t.iterSecond != nil {
							f.Iteration = *t.iterSecond
						}
						newThreads = append(newThreads, f)
					}
					all = append(all, f)
				}
			case "VoteUpdate":
				if t.vote == nil || *t.vote == 0 || t.published.After(b.cutoff) {
					continue // a vote reset is not review evidence
				}
				a, ok := note(t.actor)
				if !ok {
					continue
				}
				voters[a.Key] = true
				all = append(all, Feedback{Actor: a.Key, At: t.published, Kind: Vote, Vote: *t.vote, ThreadID: t.id})
			}
		}

		// ---- participation; current reviewer state fills in when vote events are not observable
		parts := map[string]*Participation{}
		source := map[string]string{}
		for _, part := range ComputeParticipation(all, b.approval) {
			pp := part
			parts[part.Actor] = &pp
			source[part.Actor] = "none"
			if part.VoteEvents > 0 {
				source[part.Actor] = "events"
			}
		}
		missingVoteHistory := false
		for _, rv := range reviewers[p.id] {
			if rv.vote == 0 || rv.container {
				continue
			}
			id := rv.identity
			a, ok := note(&id)
			if !ok || voters[a.Key] {
				continue
			}
			// A standing vote without an observable vote event: the participation is real, its time is unknown.
			missingVoteHistory = true
			pp := parts[a.Key]
			if pp == nil {
				pp = &Participation{Actor: a.Key}
				parts[a.Key] = pp
			}
			if rv.vote >= b.approval {
				pp.Approved = true
			}
			source[a.Key] = "reviewer_state"
		}
		// At least one approving vote by a human other than the creator (the creator is never a participant).
		// Without it a completed PR is left out of the completed / merged counts and of cycle times.
		independentApproval := false
		for _, pp := range parts {
			if pp.Approved {
				independentApproval = true
				break
			}
		}
		keys := make([]string, 0, len(parts))
		for k := range parts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			w, pp := byActor[k], parts[k]
			reviewOut = append(reviewOut, []any{b.runID, p.id, w.identity, k, w.a.Class, w.a.PersonID, pp.Approved, pp.Comments, pp.VoteEvents, source[k]})
		}

		// ---- reviewed revisions (completed PRs)
		var reviewedRevs, revByTime *int
		revStatus := "NOT_COMPLETED"
		if completed {
			switch {
			case !detailOK:
				revStatus = "INCOMPLETE:review history unavailable"
			case missingVoteHistory:
				revStatus = "INCOMPLETE:vote history missing (vote cannot be assigned to a revision)"
			default:
				n, assignable, byTime := ReviewedRevisions(revisions[p.id], all)
				if !assignable {
					revStatus = "INCOMPLETE:no revision data"
				} else {
					reviewedRevs, revByTime, revStatus = &n, &byTime, "COMPLETE"
				}
			}
		}

		// ---- merged into the integration branch (verified reachability of the merge commit): the integration branch
		// is the contribution branch effective at completion (default ref when none is set).
		merged, evidence := false, "not_completed"
		if completed {
			def := defaultRefAt(defHist, currentDefault, *closed)
			if ref, ok := ContributionRefAt(branchCfg, *closed); ok && ref != "" {
				def = ref
			}
			switch {
			case def == "" || p.target != def:
				evidence = "target_is_not_integration_branch"
			case !gitKnown:
				evidence = "unverified:commit_history_unavailable"
			case p.mergeSHA == "" || !onDefault[p.mergeSHA]:
				evidence = "unverified:merge_commit_not_on_integration_branch"
			default:
				merged, evidence = true, "merge_commit_on_integration_branch (time = completion)"
			}
		}

		// ---- qualifying-PR measures
		qualifying, qnote, contribution := false, "", ""
		if ref, ok := ContributionRefAt(branchCfg, closedOr(closed, b.cutoff)); ok {
			contribution = ref
		}
		switch {
		case !completed:
			qnote = "not completed"
		case contribution == "":
			qnote = "no contribution branch configured for this repository"
		case p.target != contribution:
			qnote = "targets " + p.target + ", contribution branch is " + contribution
		default:
			qualifying = true
		}
		locStatus, reviewStatus := "NOT_APPLICABLE", "NOT_APPLICABLE"
		var locAdded, locRemoved *int64
		var locFiles, commenters, roundsSum, roundsMax, material *int
		if completed {
			if l, ok := locs[p.id]; ok {
				locStatus = l.status
				if l.status == "MEASURED" {
					locAdded, locRemoved, locFiles = l.added, l.removed, l.files
				}
			} else {
				locStatus = "UNAVAILABLE"
			}
		}
		if qualifying {
			if detailOK {
				rr := ComputeReviewRounds(revisions[p.id], newThreads)
				n, sum, mx, ep := len(rr.Commenters), rr.Sum, rr.Max, rr.Epochs
				commenters, roundsSum, roundsMax, material, reviewStatus = &n, &sum, &mx, &ep, "COMPLETE"
				for _, c := range rr.Commenters {
					commenterOut = append(commenterOut, []any{b.runID, p.id, byActor[c.Actor].identity, c.Actor, c.Rounds, c.Threads,
						c.ByContext, c.ByTime, c.Ambiguous})
				}
			} else {
				reviewStatus = "UNAVAILABLE"
			}
		}
		prOut = append(prOut, []any{b.runID, p.id, repo.ID, p.number, p.creator, creator.Key, creator.Class, creator.PersonID, status,
			p.created, closed, monthOf(p.created), closeMonth, p.target, completed, cycle, merged, evidence, reviewedRevs, revByTime, revStatus,
			qualifying, qnote, contribution, locStatus, locAdded, locRemoved, locFiles, reviewStatus, commenters, roundsSum, roundsMax, material,
			independentApproval})
	}
	if _, err := b.tx.CopyFrom(ctx, pgx.Identifier{"m_pr"}, []string{"run_id", "pull_request_id", "repo_id", "pr_number", "identity_id",
		"actor_key", "class", "person_id", "status", "created_at", "closed_at", "open_month", "close_month", "target_ref", "completed",
		"cycle_seconds", "merged", "merge_evidence", "reviewed_revisions", "revision_by_time", "revision_status", "qualifying", "qualify_note", "contribution_ref",
		"loc_status", "loc_added", "loc_removed", "loc_files", "review_status", "commenters", "rounds_sum", "rounds_max", "material_revisions",
		"independent_approval"},
		pgx.CopyFromRows(prOut)); err != nil {
		return err
	}
	if _, err := b.tx.CopyFrom(ctx, pgx.Identifier{"m_pr_commenter"}, []string{"run_id", "pull_request_id", "identity_id", "actor_key",
		"rounds", "threads", "by_context", "by_time", "ambiguous"}, pgx.CopyFromRows(commenterOut)); err != nil {
		return err
	}
	_, err = b.tx.CopyFrom(ctx, pgx.Identifier{"m_pr_review"}, []string{"run_id", "pull_request_id", "identity_id", "actor_key", "class",
		"person_id", "approved", "comments", "vote_events", "vote_source"}, pgx.CopyFromRows(reviewOut))
	return err
}

func closedOr(closed *time.Time, fallback time.Time) time.Time {
	if closed != nil {
		return *closed
	}
	return fallback
}
