# PR counts, cycle time, review participation and reviewed revisions

Part of the [metric catalogue](README.md). Metric version `ee-metrics-1.0.0`.

## Purpose

The report-scope PR series describe pull-request activity on **every** PR of an approved repository, whatever its
target branch: how many PRs were opened, completed and verifiably merged into the contribution branch, how long they
took, who took part in reviewing them, and how many pushed revisions received feedback. They are independent of
the qualifying-PR measures ([loc.md](loc.md), [review-iterations.md](review-iterations.md)), which use the
contribution branch.

## Formula

```
prs_authored(month)   = count of PRs with open_month = month
prs_completed(month)  = count of PRs with completed and close_month = month
prs_merged(month)     = count of completed PRs with merged and close_month = month
cycle_seconds(PR)     = closed_at − created_at                       (whole seconds)
median cycle time     = median of cycle_seconds over the pooled completed PRs of the selection

participations        = count of distinct (reviewer, PR) pairs with a comment or a vote
approvals             = count of those pairs with a vote ≥ approval_min_vote
comments              = count of text comments written by reviewers (replies included)
                        — all three bucketed by the PR's OPENING month

reviewed_revisions(PR)      = count of distinct pushed revisions that received a non-author human comment or vote
revisions per reviewed PR   = Σ reviewed_revisions / reviewed PRs        (completion month)
one-revision share          = 100 × reviewed PRs with exactly 1 reviewed revision / reviewed PRs
reviewed PRs                = completed PRs with complete feedback history and reviewed_revisions ≥ 1
```

## Inputs (source fields)

| Normalised field | Use |
|---|---|
| `pull_request.(creator_identity_id, created_at, status, closed_at, target_ref, last_merge_commit_sha, detail_status)` | counts, months, merge evidence, history availability |
| `repo_default_ref.(ref, effective_from, effective_to)`, `repo.default_ref` | default ref effective at completion |
| `commit_ref.(ref, sha, removed_at)` | set of commits reachable from the integration branch (merge verification) |
| `pr_iteration.(iteration_id, created_at)` | pushed revisions |
| `pr_thread.(thread_id, thread_type, is_deleted, published_at, iter_second, vote_result, actor_identity_id)` | human threads, vote events, iteration context |
| `pr_comment.(comment_id, parent_comment_id, comment_type, is_deleted, author_identity_id, published_at)` | review comments |
| `pr_reviewer.(identity_id, vote, is_container)` | standing votes (fallback when vote events are not observable) |
| `metrics.approval_min_vote` (default 5) | lowest vote counted as an approval |

Derived: `m_pr.(status, open_month, close_month, completed, cycle_seconds, merged, merge_evidence,
reviewed_revisions, revision_by_time, revision_status)` and `m_pr_review.(approved, comments, vote_events,
vote_source)`.

## Algorithm (`builder.buildRepoPRs`, `ReviewedRevisions`, `ComputeParticipation`)

1. **Scope.** Every PR of the repository with `created_at < cutoff`, all targets and statuses.
2. **State as of the cutoff.** If `closed_at > cutoff` the PR is treated as `active` with no close time.
   `completed` = status `completed` and a close time. `cycle_seconds` and `close_month` exist only when completed.
3. **Feedback evidence** (shared by participation and reviewed revisions). A person counts when their identity is
   human (not classified `BOT` or `GROUP`) and their actor key differs from the creator's.
   - Deleted threads are skipped.
   - Human discussion threads (`thread_type = ''`): every comment that is not deleted, has `comment_type = 'text'`
     and was published at or before the cutoff is one comment. The comment with the lowest id is the thread
     opener when it has no parent; it carries the thread's iteration context (`iter_second`).
   - `VoteUpdate` threads with a non-zero vote published at or before the cutoff are vote events (value and time).
     A vote of 0 (reset) is not evidence. All other system threads (pushes, policy and reviewer updates) are ignored.
4. **Participation.** Per reviewer and PR: number of comments, number of vote events, and `approved` when any
   vote event is ≥ `approval_min_vote`. `vote_source` = `events` when a vote event exists, else `none`.
5. **Reviewer-state fallback.** For each non-container reviewer with a standing vote ≠ 0 and no observed vote
   event: the participation is recorded (`vote_source = reviewer_state`, approved when the standing vote is
   ≥ `approval_min_vote`) and the PR is flagged as having missing vote history.
6. **Reviewed revisions** (completed PRs only; otherwise `revision_status = NOT_COMPLETED`):
   - history not fetched → `INCOMPLETE:review history unavailable`;
   - missing vote history → `INCOMPLETE:vote history missing (vote cannot be assigned to a revision)`;
   - feedback exists but the PR has no revision rows → `INCOMPLETE:no revision data`;
   - otherwise each piece of feedback is placed on one revision — thread openers by their iteration context when
     it names a known revision, replies and votes (and openers without context) on the latest revision created at
     or before the publication time (the first revision if earlier) — and the distinct revisions are counted:
     `revision_status = COMPLETE`. Several reviewers on one revision count once; no feedback gives 0. The number
     of feedback events placed by publication time rather than by context is stored as `revision_by_time`
     (attribution confidence; persisted with the fact, not shown on the dashboard).
7. **Merged.** For completed PRs, take the integration branch effective at completion: the contribution branch
   (`contribution_branch`, effective-dated), else the default ref (`repo_default_ref`; instants before the first
   observation use the earliest known value). The merge commit is checked against the commits reachable from the
   integration branch. Evidence strings:

   | `merge_evidence` | Meaning |
   |---|---|
   | `not_completed` | PR not completed as of the cutoff |
   | `target_is_not_integration_branch` | completed into another branch (or the repository has no default ref) |
   | `unverified:commit_history_unavailable` | no commit history collected for the repository |
   | `unverified:merge_commit_not_on_integration_branch` | merge commit missing or not reachable from the integration branch |
   | `merge_commit_on_integration_branch (time = completion)` | **merged**: target is the integration branch and the merge commit is on it |

8. **Month attribution** (`Dataset.loadFacts`): authored → opening month; completed, merged, cycle time and
   reviewed revisions → completion month; each `m_pr_review` row → the reviewer's cell in the PR's opening month
   and repository.
9. **Rates** (`Agg.computeRates`): pooled over the selection; see the catalogue for denominators and N/A reasons.

## Version

`ee-metrics-1.0.0`. `approval_min_vote` and the bot rules (`bots-v1`) are part of the configuration hash.

## Assumptions

- Azure DevOps vote values: 10 approved, 5 approved with suggestions, −5 waiting for the author, −10 rejected.
  With the default threshold 5, "approved with suggestions" is an approval.
- The completion time is an acceptable proxy for the integration time of a merged PR (documented, not measured).
- The iteration context stored with a thread is the context at thread creation (verified live, see
  `docs/decisions-and-blockers.md` §2.5).

## Inclusion / exclusion

| Included | Excluded |
|---|---|
| PRs of every status in *authored* (active, abandoned, completed, drafts) | PRs created at or after the cutoff |
| Completed PRs of every target branch in *completed*, cycle time and reviewed revisions | abandoned and active PRs in *completed* |
| Comments on PRs of any status in participation; replies; several comments per PR | the PR creator's own comments and votes; bots and group identities; system messages; deleted threads and comments; comments whose type is not `text`; edits (a comment is one row however often it is edited) |
| Negative votes (−5, −10) as review evidence | vote resets (0); group (container) reviewers |

Completed, merged and qualifying are distinct populations: a PR can be in several, and the counters are never added.

## Attribution

| Measure | Person | Month |
|---|---|---|
| Authored | PR creator | opening |
| Completed, merged, cycle time, reviewed revisions, one-revision share | PR creator | completion |
| Participations, approvals, comments | reviewer | the PR's **opening** month, including feedback given later up to the cutoff |

Group totals of participation are reviewer–PR pairs: a PR reviewed by three people adds three. Late feedback
changes the cohort of the opening month; each recompute rebuilds all months.

## Missing data

| Situation | Treatment |
|---|---|
| Review history not retrievable (`detail_status ≠ COMPLETE`) | reviewed revisions unknown (`revision_incomplete`); participation only from the reviewer-state fallback; the repository's coverage row carries the gap and empty personal review groups become `unknown` |
| Standing vote without a vote event | participation and approval counted; reviewed revisions of that PR incomplete until its history is fetched again (a reconciliation re-fetches PRs whose reviewer votes changed) |
| Commit history unavailable | completed is counted, merged is not (`unverified:…`) |
| Empty denominators | `no completed PRs`; `no completed PR with a reviewed revision`; `nobody committed or reviewed in this selection` |

## Worked examples

**The two review definitions** (`TestReviewedRevisionsVersusCommentRounds`). Revisions pushed at minutes 0, 10, 20:

| Feedback | Reviewed revisions | Comment-based iterations |
|---|---:|---:|
| one approval vote at minute 12 | 1 (placed on revision 2 by time) | no commenter, mean 0, max 0 |
| thread by A on revision 1 (context), vote −5 by B at minute 3, reply by C at minute 12 | 2 (revisions 1 and 2; revision 3 is an unreviewed push; two placed by time) | — |
| no feedback | 0, assignable | — |
| a vote but no revision rows | unassignable → incomplete | — |

The same test pins participation: A = 2 comments, B = 2 vote events and approved, C = 1 comment.

**Synthetic organisation** (`TestSubtreeRollupReconciles`, `TestReviewDefinitionsAndPRContributions`), one
manager's subtree, inception to cutoff:

| Measure | Value | Why |
|---|---:|---|
| Authored / completed / merged | 7 / 6 / 1 | one PR is still active; only PR 1 targets the default ref with its merge commit on it |
| Merge evidence of PR 2 | `unverified:merge_commit_not_on_default_ref` | completed and merged are distinct evidence |
| Median cycle time | 2 days (n = 6) | pooled 1, 1, 2, 2, 2, 6 days |
| Reviewed PRs / revision sum / one revision / incomplete | 3 / 4 / 2 / 2 | PR 1 has 2 reviewed revisions, PR 2 (vote only) and PR 4 have 1; PR 3 is unreviewed and excluded; PR 7 (missing vote history) and PR 8 (no history) are incomplete |
| Revisions per reviewed PR; one-revision share | 4 / 3 = 1.33; 2 / 3 = 66.7 % | |
| Participations / approvals / comments / reviewers | 7 / 4 / 4 / 5 | PR 1: three reviewers (the author's reply and a bot thread do not count) |
| PR 2: opened 28 January, vote on 1 February, completed 3 February | participation in **January** (drill: 5), completion in **February** (drill: completed 3, participations 1) | opening-month attribution |
| PR 7: standing approval, no vote event | 1 participation, 1 approval, `vote_source = reviewer_state`; revisions incomplete | fallback |

**End to end** (`TestEndToEndBackfillSyncAndRecovery`): authored 5, completed 5, merged 2; participations 3,
approvals 2, comments 2. A reply added in March to a January PR is collected by the rolling re-fetch and counted
in January: comments 2 → 3, participations still 3 (its author had already voted on that PR).

## Limitations

- "Merged" needs the PR to target the integration branch (the contribution branch effective at completion, else the
  default ref). Promotion PRs from the contribution branch into the default ref are not "merged" in this sense.
- The integration-branch commit set is the one of the **current** integration branch as of the last fetch. After the
  contribution branch changes (or is overridden), PRs completed into the previous branch are verified against the new
  one, and the next Git step re-enumerates commits on the new branch; history rewritten before the first fetch is
  invisible.
- PR status, standing votes and thread content are "as observed"; Azure DevOps has no as-of API. Only the close
  time and feedback/revision timestamps are replayed against the cutoff.
- Late feedback on PRs older than `collection.pr_refetch_days` is only seen after a reconciliation
  (`scraper sync --reconcile`), which re-fetches review history where the PR changed, lacks complete history or
  — `storage.UpsertPullRequest` — its reviewer votes differ from the stored ones. That removes most
  "vote history missing" cases; a vote that Azure DevOps reports only as reviewer state remains a fallback.
- Comments of an unknown type are not counted (possible under-count). Substance is not judged: a one-word comment
  counts like a detailed review.
- The reviewer-state fallback has no event time; the participation still lands in the opening month.
- "PRs completed per active person" divides by people who committed or reviewed; a person whose only activity is
  authoring PRs adds to the numerator but not to the denominator.

## Where in the code / tests

| Topic | Code | Tests |
|---|---|---|
| Facts per PR, evidence filters, merged, fallback | `internal/metrics/compute_pr.go` `buildRepoPRs`, `defaultRefAt` | `scenario_test.go` `TestReviewDefinitionsAndPRContributions`, `TestSubtreeRollupReconciles` |
| Reviewed revisions, participation | `internal/metrics/review.go` `ReviewedRevisions`, `ComputeParticipation` | `algo_test.go` `TestReviewedRevisionsVersusCommentRounds` |
| Month attribution, cells | `internal/metrics/dataset.go` `loadFacts` | `scenario_test.go` `TestSubtreeRollupReconciles` (January / February drill) |
| Rates and N/A reasons | `internal/metrics/rollup.go` `computeRates`; `quality.go` `MedianInt64` | `algo_test.go` `TestMedianRatioAndRelativeDiff` |
| As-of cutoff | `compute_pr.go` (closed after cutoff ⇒ open) | `scenario_test.go` `TestRecomputeIsDeterministicOfflineAndVersioned` |
| Collection, late updates | `internal/collect/org_ado.go` `handleADOPRs`, `handleADODetail` | `e2e_test.go` `TestEndToEndBackfillSyncAndRecovery` |
