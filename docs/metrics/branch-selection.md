# Branch selection: default ref, contribution branch and qualifying PRs

Part of the [metric catalogue](README.md). Metric version `ee-metrics-1.0.0`.

## Purpose

Each repository has two refs with different jobs. They are frequently different in practice (the live probe found
a default ref `refs/heads/master` next to a contribution branch `refs/heads/development`).

| Ref | What it defines | Where it comes from |
|---|---|---|
| **Contribution branch** | everything measured: commits, filtered commit LOC and "merged" evidence (the *integration branch*), plus qualifying PRs and everything derived from them (qualifying-PR LOC, review iterations, new Veracode findings on a PR) | inferred once from PR targets, or set by the operator (`contribution_branch`, effective-dated) |
| **Default ref** | the fallback integration branch of a repository without a contribution branch; a tie-breaker for inference | Azure DevOps repository setting (`repo.default_ref`, history in `repo_default_ref`) |

Teams integrate into a development branch and release into the default branch only occasionally, so commits and
merges are measured where the work lands: `storage.IntegrationRef` returns the current contribution branch, else the
default ref. The default ref is only supporting evidence for the contribution branch (a tie-breaker); it never
defines it.

## Formula

```
contribution_ref(repo)   = the target ref with the most completed PRs in the repository (all authors)
contribution_ref(repo,t) = the setting effective at instant t (latest effective_from wins)
qualifying(PR)           = completed(PR, cutoff) AND target_ref(PR) = contribution_ref(repo, closed_at(PR))
```

## Inputs (source fields)

| Field | Use |
|---|---|
| `pull_request.status`, `pull_request.target_ref` (full ref names) | inference distribution: count of completed PRs per target |
| `pull_request.closed_at`, `pull_request.created_at` | completion as of the cutoff; instant at which the setting is looked up |
| `repo.default_ref` | tie-breaker only |
| `contribution_branch.(ref, effective_from, effective_to, origin, reason, created_by)` | the persisted settings (`origin` = `inferred` or `manual`) |
| `branch_inference.(at, status, inferred_ref, sample, distribution, default_ref, applied, note)` | evidence of every inference attempt |
| `metrics.branch_small_sample` (default 5) | threshold for the `SMALL_SAMPLE` flag |

Derived: `m_pr.(qualifying, qualify_note, contribution_ref)`; `metric_run.context.repos[]` freezes the default ref,
the settings and the latest inference with the run.

## Algorithm

### A. Inference (`collect.handleADOBranch` → `metrics.InferContributionBranch`)

1. The branch stage runs per repository after its PR metadata (all targets, all statuses) has been listed. If the
   repository already has a setting and the run is not a complete listing (backfill, newly discovered repository
   or reconciliation), nothing is inferred (`contribution branch already configured`).
2. Count completed PRs per full target ref name over **all** authors:
   `SELECT target_ref, count(*) FROM pull_request WHERE repo_id = ? AND status = 'completed' GROUP BY target_ref`.
3. Drop empty ref names and non-positive counts. Sort by count descending, then full ref name ascending. This is
   the stored distribution; the sample is the sum of counts.
4. Sample 0 → status `EMPTY`, no ref, note `no completed pull requests; configure the contribution branch manually`.
5. Take the first entry. If other refs have the same count → status `TIE`: the repository's default ref wins when
   it is one of the tied refs, otherwise the lexicographically smallest full ref name; note
   `tie between most frequent targets; review and override if wrong`.
6. Otherwise, if the sample is below `branch_small_sample` → status `SMALL_SAMPLE`, note
   `few completed pull requests; review and override if wrong`. (A tie is tested first, so a tied small sample is `TIE`.)
7. Otherwise status `OK`.
8. Always insert a `branch_inference` row. Insert a `contribution_branch` row (`origin = 'inferred'`,
   reason `most frequent target of completed PRs (<STATUS>)`, effective since inception) **only** when the
   repository has no setting at all and a ref was inferred (`applied = true`). An existing setting — inferred
   earlier or manual — is never replaced; a later backfill only records the fresh distribution as evidence.

### B. Selection at an instant (`metrics.ContributionRefAt`)

1. Keep the settings with `effective_from ≤ t` (or no start) and `t < effective_to` (or no end).
2. Of those, the one with the latest `effective_from` wins. None → not configured.

### C. Qualifying PR (`builder.buildRepoPRs`)

1. A PR whose `closed_at` is after the cutoff is treated as `active` (still open as of the cutoff).
2. `completed` = status `completed` and a known `closed_at`.
3. Look up the contribution branch at `closed_at` (at the cutoff for a PR that is not closed).
4. Set `qualify_note`: `not completed`; `no contribution branch configured for this repository`;
   `targets <target>, contribution branch is <ref>`; or empty when the PR qualifies.

### D. Manual override (operator)

```sh
scraper branch list
scraper branch set --repo NAME --ref refs/heads/X --reason "why"                    # replaces the whole history
scraper branch set --repo NAME --ref refs/heads/X --from 2026-02-15 --reason "why"  # effective-dated change
scraper recompute                                                                   # nothing changes before this
```

`storage.SetContributionBranch`: the ref must start with `refs/`. Without `--from`, every existing setting of the
repository is deleted and one manual setting since inception is inserted. With `--from`, settings starting at or
after that instant are deleted, the open setting is closed at that instant and a new manual setting starts there.
Every change writes an `audit_log` row (`contribution_branch.set`). `--repo` accepts the repository name or its
Azure DevOps id; `--from` is a UTC date or RFC 3339 instant.

## Version

`ee-metrics-1.0.0`. `metrics.branch_small_sample` is part of the configuration hash. The settings themselves are
data: they are recorded with each run in `metric_run.context.repos[].contribution` and per PR in
`m_pr.contribution_ref`, so a published run remains explainable after a later override.

## Assumptions

- The most frequent target of completed PRs is where reviewed work lands; stacked PRs (feature → feature) and
  promotion PRs (development → release/main) are in the minority.
- One contribution branch per repository at any instant.
- Full ref names are compared (`refs/heads/main` ≠ `main`).

## Inclusion / exclusion

- Included in the inference: every completed PR of the repository, whoever authored it and whenever it completed.
- Excluded from qualifying-PR metrics: active and abandoned PRs; PRs targeting any other branch (feature, stacked,
  release, the default ref when it is not the contribution branch); direct pushes (they have no PR).
- Not excluded: cherry-picks and backports that themselves target the contribution branch — the rule reduces
  double counting of stacked and promotion PRs but does not de-duplicate equivalent content.
- Raw PR metadata, review history and integrated diffs are kept for non-qualifying PRs too, so a changed rule is
  applied by a recompute without recollection (see the limitation on content signatures).

## Attribution

Repository level. The rule decides which PRs count; the PR creator then receives the PR's LOC and review-iteration
measures in the completion month.

## Missing data

| Situation | Result |
|---|---|
| Repository without completed PRs (`EMPTY`) | no contribution branch; every PR has `qualify_note = no contribution branch configured for this repository`; averages show `no qualifying PRs` |
| Tie or small sample | applied deterministically, flagged in `branch_inference.status` and on the branch inspection view for review |
| Repository without a default ref (empty repository) | no commit facts; inference still works from PR targets |

## Worked examples

| Case | Input | Result | Test |
|---|---|---|---|
| Majority with stacked and promotion PRs | development 120, main 14, release/1.2 9, feature/stack-a 3, feature/stack-b 2; default ref main | `OK`, `refs/heads/development`, sample 148 | `TestBranchInference` |
| Tie, default ref among the tied | b 10, a 10, c 1; default ref b | `TIE`, `refs/heads/b` | `TestBranchInference` |
| Tie, default ref not tied | b 10, a 10; default ref zzz | `TIE`, `refs/heads/a` (identical in 20 repeated runs) | `TestBranchInference` |
| Small sample | main 2, dev 1; threshold 5 | `SMALL_SAMPLE`, `refs/heads/main` | `TestBranchInference` |
| Empty repository | no completed PRs | `EMPTY`, no ref | `TestBranchInference` |
| Effective dates | development until T, main from T | T − 1 min → development; T → main; no settings → not configured | `TestContributionRefAtEffectiveDates` |
| Override layered on an open inferred setting | development (open), release from minute 500 | minute 600 → release; minute 100 → development | `TestContributionRefAtEffectiveDates` |
| End to end | repository `ui`: 2 completed PRs into development, 1 into master; default ref master | contribution branch `refs/heads/development`, status `SMALL_SAMPLE`; the master PR does not qualify | `TestEndToEndBackfillSyncAndRecovery` |
| Explicit recompute | repository `beta` (contribution branch develop, default ref main) overridden to main from 15 February | published metrics unchanged until `recompute`; afterwards PR 3 (develop, completed 6 February) still qualifies and PR 4 (main, completed 20 February) qualifies too: the creator's qualifying PRs go from 1 to 2 and PR LOC added to 40; one audit row; two settings, the second `manual` | `TestBranchOverrideAndMembershipChange` |

## Limitations

- The inference counts PRs by their **current stored status**, not as of a cutoff; it is not repeated by weekly
  syncs. If the team's workflow changes, the operator must set an effective-dated override.
- Ties and small samples are applied automatically (deterministically) rather than left unset; they are only
  flagged. Review the `TIE` / `SMALL_SAMPLE` rows of `scraper branch list`.
- Per-iteration content signatures (used to detect material revisions) are fetched only for PRs that qualify at
  collection time (`collection.signature_scope: qualifying`). PRs that start to qualify after an override use the
  conservative fallback (flagged low-confidence, see [review-iterations.md](review-iterations.md)) until their
  review history is fetched again (rolling re-fetch window, `scraper sync --reconcile-deep`, or
  `signature_scope: all`).
- "Merged" is evaluated against the integration branch (the contribution branch, else the default ref); a
  qualifying PR whose merge commit is on that branch is merged (see [pr-counts.md](pr-counts.md)).

## Where in the code / tests

| Topic | Code | Tests |
|---|---|---|
| Inference | `internal/metrics/branch.go` `InferContributionBranch`; `internal/collect/org_ado.go` `handleADOBranch`; `internal/storage/org_ado.go` `CompletedPRTargets`, `SaveBranchInference` | `algo_test.go` `TestBranchInference`; `e2e_test.go` `TestEndToEndBackfillSyncAndRecovery` |
| Effective-dated selection | `internal/metrics/branch.go` `ContributionRefAt` | `algo_test.go` `TestContributionRefAtEffectiveDates` |
| Qualifying rule | `internal/metrics/compute_pr.go` `buildRepoPRs` | `scenario_test.go` `TestReviewDefinitionsAndPRContributions` |
| Override and audit | `internal/storage/org_ado.go` `SetContributionBranch`; `cmd/scraper/admin.go` `branch` | `scenario_test.go` `TestBranchOverrideAndMembershipChange` |
| Inspection view | `internal/metrics/views_tables.go` `Branches` (`/api/branches`) | `scenario_test.go` `TestBranchOverrideAndMembershipChange` |
