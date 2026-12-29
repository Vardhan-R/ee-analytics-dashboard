# Review iterations (comment-based feedback rounds)

Part of the [metric catalogue](README.md). Metric version `ee-metrics-1.0.0`.

## Purpose

For each qualifying PR, count for every human commenter other than the PR creator the number of distinct
**material revision rounds** on which that person gave feedback. It is a comment-based feedback-cycle measure —
not a count of formal reviews, approvals, commits, pushes or review effort. The dashboard columns are
`Average review iterations` and `Average maximum review iterations`.

**Interpretation caveat.** Low counts are not inherently better. A PR with zero iterations may have been
approved without written feedback, discussed elsewhere, or simply be small; review policies and review styles
differ between teams and repositories. The measure never says whether an approval was warranted.

## Formula

```
epoch(revision)  = material revision epoch of a pushed revision (1-based, see algorithm B)
R_c              = number of distinct epochs on which commenter c opened at least one qualifying thread
C                = set of commenters with at least one qualifying thread

per PR:   mean(R_c) = Σ R_c / |C|          max(R_c)            (both 0 when C is empty and history is known)
per row:  Average review iterations          = Σ over PRs of mean(R_c) / number of PRs with known history
          Average maximum review iterations  = Σ over PRs of max(R_c)  / number of PRs with known history
```

Every PR weighs the same, whatever its size or number of commenters; monthly averages are never averaged again.

## Inputs (source fields)

| Field | Use |
|---|---|
| `m_pr.qualifying` (see [branch-selection.md](branch-selection.md)) | population |
| `pull_request.detail_status` | `COMPLETE` = review history fetched; otherwise the PR is unknown |
| `pr_iteration.(iteration_id, created_at, source_sha, target_sha, content_sig, sig_status)` | pushed revisions and their content signature |
| `pr_thread.(thread_id, thread_type, is_deleted, iter_second)` | human threads and the iteration context at thread creation |
| `pr_comment.(comment_id, parent_comment_id, comment_type, is_deleted, author_identity_id, published_at)` | the thread opener |
| identity classification (`m_actor`) | humans vs bots/groups; the creator |

Derived: `m_pr.(review_status, commenters, rounds_sum, rounds_max, material_revisions)` and one
`m_pr_commenter.(rounds, threads, by_context, by_time, ambiguous)` row per commenter. The per-PR mean is
`rounds_sum / commenters`, computed when the run is loaded.

The **content signature** of a revision is built at collection (`collect.contentSignature`): the SHA-256 (first
16 bytes) of the sorted list of `path`, change type, resulting blob id and original path from the Azure DevOps
iteration-changes API. It is fetched for PRs that qualify at collection time (`collection.signature_scope:
qualifying`; `all` fetches it for every PR), only when the PR has more than one iteration, and is `TOO_LARGE`
(unknown) above `metrics.signature_max_files` (5,000) changed files.

## Algorithm

### A. Qualifying feedback (`builder.buildRepoPRs`)

1. Take the PR's human discussion threads (`thread_type = ''`) that are not deleted.
2. In each thread find the comment with the lowest id. It is a **qualifying new thread** when it has no parent
   comment, is not deleted, has `comment_type = 'text'`, was published at or before the cutoff, and its author is
   a human (not `BOT` / `GROUP`) whose actor key differs from the creator's.
3. The feedback carries the thread's iteration context (`iter_second`) when present; general (PR-level) threads
   have none.
4. Everything else is not qualifying feedback: replies, votes and approvals, vote resets, system threads, bot
   comments, the creator's own threads, deleted threads/comments, comment edits.

### B. Material revision epochs (`MaterialEpochs`)

1. Sort the revisions (those created at or before the cutoff) by iteration id. The first revision is epoch 1.
2. For each later revision compare with the **immediately preceding** revision:
   - both signatures known → material if and only if the signatures differ;
   - otherwise, same source commit → not material (target-only change);
   - otherwise → treated as material and the PR is flagged low-confidence (conservative fallback).
3. A material revision starts a new epoch; a non-material one stays in the current epoch.

Consequences: empty pushes, message-only amends and rebases with equivalent content do not create rounds; a
genuine revert to earlier content is a new epoch (no global de-duplication of signatures); a moved target alone
never creates a round.

### C. Placing feedback on a revision (`Epochs.locate`)

1. **By context**: if the thread has an iteration context and that iteration is a known revision, use it. A
   delayed comment on an old revision stays on that revision.
2. **By time** otherwise: the latest revision created at or before the publication time (the first revision when
   the comment precedes all). A publication time equal to a revision's creation time is flagged ambiguous.
3. With no revision data at all, everything is epoch 1.

### D. Counting (`ComputeReviewRounds`)

1. Per commenter collect the set of epochs of their qualifying threads; `R_c` is its size. Several threads on
   one epoch count once; a commenter who first comments on a later epoch starts at one.
2. Record per commenter: threads, how many were placed by context and by time, and `ambiguous` (a timestamp tie
   or a low-confidence epoch boundary).
3. Per PR: `commenters = |C|`, `rounds_sum = Σ R_c`, `rounds_max = max R_c`, `material_revisions` = number of
   epochs, `review_status = COMPLETE`. If the review history was not fetched: `review_status = UNAVAILABLE` and all
   four values are `NULL`.

### E. Averages (`Dataset.loadFacts`, `Agg.computeRates`)

1. A qualifying PR with `review_status = COMPLETE` adds 1 to `qual_review_known`, its mean (0 when nobody
   commented) to the mean sum and its max to the max sum, in the creator's cell of the completion month.
2. `Average review iterations = mean sum / qual_review_known`; `Average maximum review iterations = max sum /
   qual_review_known`. N/A reasons: `no qualifying PRs`; `review history unavailable` (qualifying PRs exist but
   none has known history).

## Version

`ee-metrics-1.0.0`. V1 proxy: *new human threads only*. A later rule (for example counting substantive replies)
must bump the metric version. Bot rules `bots-v1` and `metrics.signature_max_files` are in the configuration hash.

## Assumptions

- Opening a new thread is a reasonable deterministic stand-in for "gave feedback on this revision"; no semantic
  classifier is used.
- The Azure DevOps iteration context of a thread is the context at creation; it is validated against the known
  revisions of the PR and ignored when it does not name one.
- Equal content signatures mean equal PR content. The signature covers changed paths and resulting blobs, so it
  is independent of commit ids and messages.

## Inclusion / exclusion

| Counts | Does not count |
|---|---|
| a new thread opened by any human other than the creator — official reviewer or not; file-level and general threads | approvals and all other votes (an approval contributes zero whether or not a push follows) |
| one round per commenter and material epoch | replies to existing threads, including substantive ones; acknowledgements |
| delayed comments, on the revision of their context | the creator's own threads; bots, service accounts and group identities |
| | system events, automatic vote resets, comment edits, deleted threads and comments |
| | PRs that do not qualify (active, abandoned, other target branches) |

## Attribution

The measures belong to the **PR creator** (not to the commenters), in the PR's completion month. Per-commenter
values are kept as evidence for the drill-down only. Personal views show the columns only when the person's PR
group is visible ([activity-rollups.md](activity-rollups.md)).

## Missing data

| Situation | Per PR | In averages |
|---|---|---|
| History fetched, nobody commented | mean 0, max 0 (measured zeros) | counted with 0 |
| History unavailable | `review_status = UNAVAILABLE`, mean `review history unavailable` | not in the denominator; `review_known` shows the sample |
| No qualifying PR in the row | — | `no qualifying PRs` |
| Signature unknown and source commit changed | counted as material, commenter rows flagged `ambiguous` | included |

## Worked examples

Single commenter; `P` = material push or initial revision, `C` = qualifying comment(s), `A` = approval
(`TestSection8Examples`):

| Sequence | Result | Why |
|---|---:|---|
| `PA` | 0 | the approver is not a commenter: no commenters, mean 0, max 0 |
| `PCA` | 1 | |
| `PCPA` | 1 | the second push received no comment |
| `PCPCPA` | 2 | |
| `PPPCCCPA` | 1 | three comments on the same epoch count once |
| `PPCCPPPCCPA` | 2 | pushes without intervening feedback add nothing |
| `PCCCCA` | 1 | |

| Case | Result | Test |
|---|---|---|
| A comments on 3 epochs, B on 2, C on 1, D only approves | commenters 3, Σ 6, mean 2, max 3; D absent | `TestMeanAndMaxAcrossCommenters` |
| Two reviewers overlap on revision 1 (A opens two threads, B one); B replies after a push | Σ 2, max 1: the reply creates no round | `TestSameRevisionCommentsRepliesAndOverlap` |
| Thread posted after revision 3 exists, context = revision 1 | stays on revision 1: 1 round, 2 threads by context | `TestDelayedCommentKeepsHistoricalContextAndMissingContextUsesTime` |
| Same events without context | attributed by time: 2 rounds, 2 threads by time | same |
| First comment on a later epoch | 1 round | same |
| Context naming an unknown iteration | falls back to time | same |
| Three revisions with identical content (amend, equivalent rebase), comments after each | 1 epoch, 1 round | `TestNoOpUpdatesAmendsTargetOnlyAndGenuineRevert` |
| Content X → Y → Z, comments on the first and third | 3 epochs, 2 rounds | same |
| Genuine revert X → Y → X, a comment on each | 3 epochs, 3 rounds | same |
| Same source commit, target moved, signature unknown | 1 epoch, not low-confidence | same |
| Signature unknown, source commit changed | 2 epochs, low-confidence, commenter `ambiguous` | same |
| Qualifying PR 1 of the synthetic organisation: one reviewer opens threads on revisions 1 and 2 (by context); the author replies; a bot opens a thread; two people approve | commenters 1, max 2, mean 2, rounds by context 2 | `TestReviewDefinitionsAndPRContributions` |
| Vote-only PR 2 | commenters 0, mean 0, max 0 — and 1 reviewed revision under the other definition | same |
| PR 8, history not fetched | `UNAVAILABLE`, mean and commenters unknown | same |
| Equal PR weighting: creator with PRs of mean 2 and mean 0 | average 1 (n = 2); average maximum 1 | same |
| Subtree: 5 qualifying PRs, 4 with known history, per-PR means 2, 0, 0, 0 | average 0.5 (n = 4); average maximum 0.5 | `TestSubtreeRollupReconciles` |

## Difference from "reviewed revisions"

| | Review iterations (this page) | Reviewed revisions ([pr-counts.md](pr-counts.md)) |
|---|---|---|
| Population | qualifying PRs | all completed PRs |
| Evidence | new threads only | comments (replies included) and votes |
| Unit | material epochs per commenter | distinct pushed revisions, reviewers pooled |
| Vote-only review | 0 | 1 |

## Limitations

- The proxy can miss substantive replies and can count clarification-only new threads.
- A reviewer answering inside a thread opened by the author is not counted (it is a reply).
- When the first comment of a thread is deleted or not of type `text`, the thread yields no qualifying feedback.
- Signatures are unavailable for PRs outside the signature scope, for very large iterations and when the API no
  longer serves iteration content; the fallback then over-counts epochs after rebases (flagged `ambiguous`).
- Feedback and revisions are cut at the reporting cutoff; thread deletion state is "as observed".
- Attribution goes to the PR creator even when several people pushed to the PR.

## Where in the code / tests

| Topic | Code | Tests |
|---|---|---|
| Epochs, placement, counting | `internal/metrics/review.go` `MaterialEpochs`, `Epochs.locate`, `iterationAt`, `ComputeReviewRounds` | `algo_test.go` tests named above |
| Feedback filters, per-PR facts | `internal/metrics/compute_pr.go` `buildRepoPRs` | `scenario_test.go` `TestReviewDefinitionsAndPRContributions` |
| Averages and N/A reasons | `internal/metrics/dataset.go` `loadFacts`; `rollup.go` `computeRates` | `scenario_test.go` `TestSubtreeRollupReconciles` |
| Table and drill-down | `internal/metrics/views_tables.go` `PRContributions`, `PRDetails` | `scenario_test.go`; `e2e_test.go` (average 0.5 over 4 PRs) |
| Content signature, signature scope | `internal/collect/org_ado.go` `contentSignature`, `fetchDetail`, `handleADODetail` | `e2e_test.go` |
