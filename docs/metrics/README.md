# Metric catalogue

Metric version `ee-metrics-1.0.0` · commit LOC policy `commit-loc-v1` · bot rules `bots-v1` · diff configuration `git-numstat-v1`.

This catalogue describes what the code **computes**. The authoritative definitions are the Go functions in
`internal/metrics` and the tests that pin them; where this text and the code disagree, the code wins and the
text is a defect. Every number on the dashboard and in a CSV export is derived offline from the normalised
tables (layer 2) into the `m_*` fact tables (layer 3) by `scraper recompute`, then folded in memory.

Detail pages (formula, inputs, algorithm, version, assumptions, inclusion/exclusion, attribution, missing data,
worked examples, limitations, code and tests):

| Page | Covers |
|---|---|
| [branch-selection.md](branch-selection.md) | contribution branch (where commits, LOC and merges are measured) vs default ref, inference, overrides, what a qualifying PR is |
| [pr-counts.md](pr-counts.md) | PRs authored / completed / merged, cycle time, reviewer–PR participation, reviewed revisions |
| [loc.md](loc.md) | qualifying-PR LOC and filtered commit LOC (two series that are never summed) |
| [review-iterations.md](review-iterations.md) | comment-based review iterations `R_c`, material revision epochs |
| [bug-timing.md](bug-timing.md) | bug timer, eligibility, flows, reopen and QA detection, team mapping, status-mapping approval |
| [quality-and-security.md](quality-and-security.md) | QA automation, repository analyses, security feed, new Veracode findings on a PR |
| [activity-rollups.md](activity-rollups.md) | cells, person-months, active people, organisation baseline, personal metric groups, identities |

## How to read the tables

- **Key** is the JSON field of the API (`/api/scope`, `/api/month`, `/api/prs`, `/api/initiatives`). The CSV exports
  (`/export.csv?view=team|monthly|repos|prs|initiatives|coverage|outside`, `internal/web/export.go`) carry the same
  measures under the same filters; columns named differently from the key are `loc_net` (= `added − removed`),
  `loc_measured_commits` (`loc_measured`), `review_participations` (`participations`),
  `revisions_per_reviewed_pr`, `net_loc_per_active_person_month`, `median_cycle_seconds`,
  `code_coverage_pct` / `test_pass_pct`, and in the PR export `qualifying_prs`, `pr_loc_added/removed/net`,
  `prs_with_loc` (`loc_measured`), `prs_with_review_history` (`review_known`).
- **Kind**: *flow* = events bucketed by UTC month (the dashboard tags the monthly series "monthly flow" and the
  period total "cumulative"); *inventory* = state as of an instant (tagged "as of"); *rate* = ratio, mean or
  median recomputed from pooled observations; *count of people/repositories* = distinct count over the selection.
- **Missing data** quotes the reason string carried in `Num.NA` (`internal/metrics/rollup.go`). A value that is not
  available is never rendered as zero; CSV exports print `N/A` — also for the LOC sums of a team, month, outside
  or PR-contribution row in which nothing has line statistics — and `restricted` for values withheld from the
  viewer role.
- **Source → derived**: normalised `table.column` → fact `m_*.column`. Functions live in `internal/metrics`
  unless a package is named. Tests: `algo_test.go` and `scenario_test.go` in `internal/metrics`,
  `e2e_test.go` and `ci_test.go` in `internal/app`.

## Delivery / Velocity

| Measure (key) | Unit · kind · bucket | Numerator / denominator | Attribution | Missing data | Source → derived | Computed by | Pinned by |
|---|---|---|---|---|---|---|---|
| Commits (`commits`) | commits · flow · month of author time | integration-branch (contribution branch, else default ref) commits with `counted = true` (one per repository/SHA, non-merge, human author) / — | commit author (verified identity); subtree = sum of members | measured `0`; missing collection shows under Sources and as personal group `unknown` | `commit_ref.(ref, removed_at)`, `git_commit.(sha, parent_shas, author_identity_id, author_at)` → `m_commit.(counted, skip_reason, month)` | `builder.buildCommits`, `accumulator.add` | `TestSubtreeRollupReconciles` (9), `TestEndToEndBackfillSyncAndRecovery` (6) |
| People committing (`commit_people`) | people · distinct count · period or month | distinct actors with ≥ 1 counted commit / — | selection | `0` | `m_commit.actor_key` | `accumulator.finish` | `TestSubtreeRollupReconciles` (4) |
| Active person-months (`person_months`) | person-months · count · period | distinct (person, month) pairs with ≥ 1 counted commit / — | selection | `0` | `m_commit.(actor_key, month)` | `accumulator.add/finish` | `TestSubtreeRollupReconciles` (7) |
| Commits per active person-month (`rates.commits_per_pm`) | commits · rate | `commits` / `person_months` | selection | `no commit-active person-months in this selection` | as above | `Agg.computeRates` | `TestSubtreeRollupReconciles` |
| Commit LOC added, removed, net (`added`, `removed`, `added − removed`) | lines · flow · month of author time | filtered text lines of commits with `loc_status = MEASURED`; sample = `loc_measured` | commit author | dashboard `no commit in this selection has line statistics`, CSV `N/A`, when commits > 0 and none measured (the JSON fields stay integers); otherwise a partial total with its coverage | `commit_stat.status`, `commit_file_stat.(path, added, removed, is_binary)` → `m_commit.(loc_status, added, removed, raw_added, raw_removed, exclusions)` | `LOCPolicy.Filter`, `buildCommits` | `TestCommitLOCPolicy`, `TestSubtreeRollupReconciles` (+30202 −20079) |
| Commit LOC per active person-month (`rates.net_per_pm`, `added_per_pm`, `removed_per_pm`) | lines · rate | Σ lines / `person_months` | selection | `no commit-active person-months in this selection`; `no commit in this selection has line statistics` | as above | `Agg.computeRates` | `TestSubtreeRollupReconciles` (10123 / 7) |
| Line-statistics coverage (`rates.loc_coverage_pct`, `loc_measured`, `loc_oversize`, `loc_unavailable`) | % · rate | 100 × `loc_measured` / `commits` | selection | `no eligible commits` | `m_commit.loc_status` | `Agg.computeRates` | `TestSubtreeRollupReconciles` (7 / 9; 1 oversize, 1 unavailable) |
| Churn share of a repository (`repos[].churn_share_pct`) | % · rate | 100 × (added + removed in the repository) / (added + removed in the selection) | repository within the selection | `no measured churn in this selection` | `m_commit.(added, removed, repo_id)` | `Dataset.repoRows` | `TestSubtreeRollupReconciles` (50,251 of 50,281 changed lines = 99.94 %; shares sum to 100) |
| PRs authored (`prs_authored`) | PRs · flow · opening month | PRs created before the cutoff, any status, any target / — | PR creator | `0` | `pull_request.(creator_identity_id, created_at)` → `m_pr.(actor_key, open_month)` | `builder.buildRepoPRs`, `Dataset.loadFacts` | `TestSubtreeRollupReconciles` (7) |
| PRs completed (`prs_completed`) | PRs · flow · completion month | PRs with status `completed` and `closed_at ≤ cutoff`, any target / — | PR creator | `0` | `pull_request.(status, closed_at)` → `m_pr.(completed, close_month)` | same | `TestSubtreeRollupReconciles` (6) |
| PRs merged into the contribution branch (`prs_merged`) | PRs · flow · completion month (proxy for integration time) | completed PRs that target the integration branch effective at completion (contribution branch, else default ref) and whose merge commit is verified on it / — | PR creator | not merged with evidence `unverified:…` (never guessed) | `pull_request.(target_ref, last_merge_commit_sha)`, `repo_default_ref`, `commit_ref` → `m_pr.(merged, merge_evidence)` | `buildRepoPRs`, `defaultRefAt` | `TestReviewDefinitionsAndPRContributions`, `TestEndToEndBackfillSyncAndRecovery` (2) |
| PRs completed per active person (`rates.completed_per_active`) | PRs · rate | `prs_completed` / `active_people` | selection | `nobody committed or reviewed in this selection` | as above | `Agg.computeRates` | `TestSubtreeRollupReconciles` (6 / 6) |
| Median PR cycle time (`rates.cycle_median_seconds`) | seconds (shown as a duration) · rate · completion month | median of `closed_at − created_at` over the pooled completed PRs; N = samples | PR creator | `no completed PRs` | `pull_request.(created_at, closed_at)` → `m_pr.cycle_seconds` | `MedianInt64`, `Agg.computeRates` | `TestSubtreeRollupReconciles` (2 days, n = 6), `TestMedianRatioAndRelativeDiff` |

## Collaboration

| Measure (key) | Unit · kind · bucket | Numerator / denominator | Attribution | Missing data | Source → derived | Computed by | Pinned by |
|---|---|---|---|---|---|---|---|
| Review participations (`participations`) | reviewer–PR pairs · flow · PR **opening** month | distinct (reviewer, PR) pairs with a comment or vote by a human other than the creator, up to the cutoff / — | reviewer | `0`; missing review history → personal group `unknown` | `pr_thread.(thread_type, is_deleted, published_at, vote_result, actor_identity_id)`, `pr_comment.(comment_type, is_deleted, author_identity_id, published_at)`, `pr_reviewer.(vote, is_container)` → `m_pr_review.*` | `ComputeParticipation`, `buildRepoPRs` | `TestReviewedRevisionsVersusCommentRounds`, `TestSubtreeRollupReconciles` (7) |
| Approvals given (`approvals`) | PRs approved · flow · opening month | participations with a vote ≥ `approval_min_vote` (5) / — | reviewer | as above | `pr_thread.vote_result`, `pr_reviewer.vote` → `m_pr_review.(approved, vote_source)` | same | `TestSubtreeRollupReconciles` (4) |
| Review comments written (`comments`) | comments · flow · opening month | text comments by the reviewer, replies included, edits not re-counted / — | reviewer | as above | `pr_comment.*` → `m_pr_review.comments` | same | `TestSubtreeRollupReconciles` (4), e2e late reply (2 → 3) |
| Participations, approvals, comments per active person (`rates.reviews_per_active`, `approvals_per_active`, `comments_per_active`) | per person · rate | measure / `active_people` | selection | `nobody committed or reviewed in this selection` | as above | `Agg.computeRates` | `TestSubtreeRollupReconciles` |
| Revisions per reviewed PR (`rates.revisions_per_pr`; `reviewed_prs`, `revision_sum`, `revision_incomplete`) | revisions · rate · completion month | Σ reviewed revisions / completed PRs with ≥ 1 reviewed revision and complete feedback history | PR creator | `no completed PR with a reviewed revision`; PRs with incomplete history are counted in `revision_incomplete` and left out | `pr_iteration.(iteration_id, created_at)`, `pr_thread.iter_second`, feedback as above → `m_pr.(reviewed_revisions, revision_by_time, revision_status)` (`revision_by_time` = feedback events placed by publication time; attribution confidence, stored only) | `ReviewedRevisions`, `buildRepoPRs` | `TestSubtreeRollupReconciles` (4 / 3; 2 incomplete) |
| One-revision share (`rates.one_revision_pct`) | % · rate · completion month | 100 × reviewed PRs with exactly one reviewed revision / reviewed PRs | PR creator | `no completed PR with a reviewed revision` | as above | `Agg.computeRates` | `TestSubtreeRollupReconciles` (2 / 3) |
| Average review iterations, Average maximum review iterations (`rates.avg_review_iterations`, `avg_max_review_iterations`) | rounds · rate · completion month | Σ per-PR mean(R_c), Σ per-PR max(R_c) / qualifying PRs with known history (`qual_review_known`) | PR creator | `no qualifying PRs`; `review history unavailable` | see PR contributions | `ComputeReviewRounds`, `Agg.computeRates` | `TestSection8Examples`, `TestSubtreeRollupReconciles` (0.5, n = 4) |

## Activity

| Measure (key) | Unit · kind · bucket | Numerator / denominator | Attribution | Missing data | Source → derived | Computed by | Pinned by |
|---|---|---|---|---|---|---|---|
| Headcount (`headcount`, tree `descendants`) | people · inventory · organisation snapshot pinned by the run | everyone below the node at every level (1 for a personal view) / — | node | no snapshot: every contributor is unmatched (run note) | `org_member.(person_id, manager_person_id, depth)` of `metric_run.org_snapshot_id` | `Dataset.loadTree`, `Dataset.headcount` | `TestSubtreeRollupReconciles` (10; organisation 13) |
| People committing or reviewing (`active_people`; `review_people`) | people · distinct count · period | distinct actors with a counted commit or a review participation / — | selection | `0` | `m_commit`, `m_pr_review` | `accumulator.finish` | `TestSubtreeRollupReconciles` (6; reviewers 5) |
| Repositories touched; active / discovered (`repos_touched`, `repos_active`, `repos_discovered`) | repositories · distinct count · period | repositories with a counted commit or a participation by the selection / every repository of the run (`metric_run.context.repos`) | selection | `0` | `m_commit.repo_id`, `m_pr.repo_id` | `accumulator.finish`, `Dataset.Scope` | `TestSubtreeRollupReconciles` (2) |
| Months with commits (`months_with_commits`) | months · distinct count · period | distinct months with ≥ 1 counted commit / — | selection | `0` | `m_commit.month` | `accumulator.finish` | `TestSubtreeRollupReconciles` (3) |
| Repository row (`repos[]`: `commits`, `prs_merged`, `prs_completed`, `participations`, `people`, `series`) | counts · flow · as the measure | the measures above restricted to one repository; `people` = distinct people committing or reviewing there | repository within the selection | row absent when the selection has no commit, PR or participation there | cells | `Dataset.repoRows` | `TestSubtreeRollupReconciles` (alpha: 8 commits, 6 people) |
| Tree rate (`/api/tree` `net_per_pm`) and state (`activity`) | lines per person-month · rate; `active` / `review_only` / `none` | net commit LOC / person-months of the node's subtree, own work included | node | `no commit-active person-months`; `no commit with line statistics` | cells | `Dataset.Tree` | `TestPersonalMetricGroups` (roster of 14) |
| Comparison rows (`compare[]`: `selected`, `org`, `diff_pct`) | as the measure; difference in % | 100 × (selected − organisation) / organisation, same filter and policy | selection vs whole in-scope subtree | `selected value not available`; `organisation baseline not available`; `organisation baseline is zero`; counts: `absolute count (not a comparable rate)` | — (Quality and Security rows exist for subtree views only, never for a personal view) | `CompareActivity`, `diff`, `RelativeDiffPct`, `Dataset.Scope` | `TestSubtreeRollupReconciles`, `TestMedianRatioAndRelativeDiff`, `TestBugMeasuresByInitiativeTeamAndSite` |
| Personal metric groups (`groups[]`: `commits`, `prs`, `reviews`) | state `visible` / `hidden` / `unknown`, coverage `complete` / `partial` | see [activity-rollups.md](activity-rollups.md) | person | `coverage partial — …`; ambiguous identity; root rule | `metric_run.context.coverage`, `m_actor.candidates` | `Dataset.PersonalGroups`, `streamCoverage` | `TestPersonalMetricGroups` |

## PR contributions (qualifying PRs)

| Measure (key) | Unit · kind · bucket | Numerator / denominator | Attribution | Missing data | Source → derived | Computed by | Pinned by |
|---|---|---|---|---|---|---|---|
| Qualifying completed PRs (`qual_prs`) | PRs · flow · completion month | completed PRs whose target is the contribution branch applicable at completion / — | PR creator | row absent when zero; `qualify_note` explains each non-qualifying PR | `pull_request.(status, closed_at, target_ref)`, `contribution_branch.(ref, effective_from, effective_to)` → `m_pr.(qualifying, qualify_note, contribution_ref)` | `ContributionRefAt`, `buildRepoPRs` | `TestReviewDefinitionsAndPRContributions`, `TestBranchOverrideAndMembershipChange` |
| PR LOC added, removed, net (`loc_added`, `loc_removed`, `loc_net`); PRs with LOC (`loc_measured`), coverage (`rates.qual_loc_coverage_pct`) | lines · flow · completion month | integrated diff of each qualifying PR with `loc_status = MEASURED`, all text files / coverage = `loc_measured` / `qual_prs` | PR creator | unknown LOC is left out of the sum (never zero) and lowers the coverage; a row with no measured PR shows N/A (dashboard and CSV); `no qualifying PRs` | `pull_request.(merge_strategy, last_merge_target_sha, last_merge_commit_sha)`, `pr_loc.(status, added, removed, method, base_sha, head_sha, diff_config)`, `pr_file_stat.*` → `m_pr.(loc_status, loc_added, loc_removed, loc_files)` | `PlanPRDiff`, `collect.measurePR`, `gitx.DiffTrees` | `TestPlanPRDiff`, `gitx.TestIntegrationStrategies`, e2e (+22 −0; +7 −7) |
| Average review iterations (`avg_review_iterations`) | rounds · rate | Σ over PRs of mean(R_c) / qualifying PRs with known history (`review_known`) — equal PR weighting | PR creator | `no qualifying PRs`; `review history unavailable` | `pr_iteration.(iteration_id, created_at, source_sha, content_sig, sig_status)`, `pr_thread.iter_second`, first comment of each human thread → `m_pr.(review_status, commenters, rounds_sum, rounds_max, material_revisions)`, `m_pr_commenter.*` | `MaterialEpochs`, `ComputeReviewRounds` | `TestSection8Examples`, `TestMeanAndMaxAcrossCommenters`, `TestReviewDefinitionsAndPRContributions` |
| Average maximum review iterations (`avg_max_review_iterations`) | rounds · rate | Σ over PRs of max(R_c) / `review_known` | PR creator | as above | as above | same | same |
| PR drill-down (`/api/pr-detail`: `commenters`, `mean_iterations`, `max_iterations`, `material_revisions`, `rounds[]`, `loc_status`, `scan`) | per PR | per-PR facts and per-commenter `R_c` with threads, attribution by context / by time, ambiguity | PR; commenter | `review history unavailable`; LOC status `AMBIGUOUS` / `UNAVAILABLE` / `ERROR` | `m_pr`, `m_pr_commenter`, `m_pr_scan` | `Dataset.PRDetails` | `TestReviewDefinitionsAndPRContributions` |

## Initiatives and bugs (initiative, mapped team or site — never a person)

| Measure (key) | Unit · kind · bucket | Numerator / denominator | Attribution | Missing data | Source → derived | Computed by | Pinned by |
|---|---|---|---|---|---|---|---|
| Raw bugs (`raw`) | bugs · inventory · cutoff | distinct bugs (stable issue id) created before the cutoff / — | current project; mapped team; site | `0` | `jira_issue.(issue_id, project_id, is_bug, in_scope, created_at)` → `m_bug` | `builder.buildBugs`, `Dataset.SummariseBugs` | `TestBugMeasuresByInitiativeTeamAndSite` (8) |
| Eligible resolved / unresolved (`eligible_resolved`, `eligible_unresolved`), excluded (`excluded`, `excluded_by`), incomplete (`incomplete`, `incomplete_by`) | bugs · inventory · cutoff | by terminal status, exclusion and duration completeness as of the cutoff | as above | reasons listed per group | `jira_issue.(status_id, resolution_id, history_status)`, `jira_change.*`, `jira_status_config.*`, `jira_project_status.first_seen_at`, `jira_resolution.first_seen_at` → `m_bug.(state, eligible, exclusion, duration_status, incomplete_reason)` | `ComputeBug` | same (2 / 4 / 2 / 2); `TestUnknownResolutionIsFlagged` |
| Average resolved running time (`resolved_mean_running_seconds`) | seconds · rate · resolution month in the period | Σ running time / eligible resolved bugs with complete duration resolved in the period (N) | as above | `no eligible resolved bug with a complete duration in this selection` | → `m_bug.(running_seconds, resolved_at)` | `ComputeBug`, `SummariseBugs` | `TestBugSevenOfElevenDays`, scenario (7 days, n = 1) |
| Average ongoing running time (`ongoing_mean_running_seconds`) | seconds · rate · cutoff | Σ running time accrued to the cutoff / eligible unresolved bugs with complete duration (N) | as above | `no eligible unresolved bug with a complete duration` | → `m_bug.running_seconds` | same | scenario (n = 3) |
| Median elapsed resolution time (`median_elapsed_seconds`) | seconds · rate · resolution month in the period | median of creation → effective resolution over eligible resolutions in the period with complete duration data (N) | as above | `no eligible resolution with a complete history in this selection` | → `m_bug.(elapsed_seconds, resolved_at, duration_status)` | `MedianInt64`, `SummariseBugs` | scenario (11 days, n = 1; a truncated history is left out) |
| Raised, resolved, open at cutoff (`raised`, `resolved`, `open_at_cutoff`, `monthly[]`) | bugs · flow (creation month; resolution month) and inventory (cutoff) | eligible bugs created / effectively resolved in the period; eligible unresolved at the cutoff including older bugs | as above | `0` | → `m_bug.(created_at, resolved_at, state)` | `SummariseBugs` | scenario (6 / 2 / 4; period 5 / 4) |
| Reopened (`reopened` / `reopen_known`), QA-detected (`qa_detected` / `qa_known`) | bugs · inventory · cutoff | eligible bugs with ≥ 1 terminal → non-terminal transition / eligible bugs with complete history; eligible bugs carrying a QA label / eligible bugs with known labels | as above | unknown fields are outside the denominator | `jira_change` (`status`, `labels`), `jira_issue.labels` → `m_bug.(reopen_count, qa_detected)` | `ComputeBug`, `SetAsOf` | scenario (1 / 5; 2 / 5) |
| Bug drill-down (`/api/bugs`: `state`, `status`, `priority`, `eligible`, `exclusion`, `complete`, `incomplete_reason`, `running_seconds`, `elapsed_seconds`, `reopens`, `qa_detected`, `modules`) | per bug · inventory · cutoff | the fact row of each bug, newest first | project, team or site | `null` running time when incomplete; `null` reopens / QA flag when unknown | `m_bug.*` | `Dataset.BugList` | scenario (7-day / 11-day bug; reopened bug is `ONGOING`) |

## QA suite and automation (mapped team or whole inventory)

| Measure (key) | Unit · kind · bucket | Numerator / denominator | Attribution | Missing data | Source → derived | Computed by | Pinned by |
|---|---|---|---|---|---|---|---|
| Active cases and classes (`active`, `ui`, `api`, `pending`, `not_feasible`, `unset`, `unmapped`) | test cases · inventory · cutoff | distinct active cases by class U / A / P / N / UNSET / UNMAPPED | QA modules mapped to the team; whole inventory | inventory not observed at or before the cutoff: no rows | `qa_test_case_obs.(observed_at, status_id, module_ids, automation_option_id, in_scope)` → `m_test_case.(active, class, module_ids)` | `ClassifyAutomation`, `builder.buildTests`, `Dataset.QAOfTeams` | `TestQAAutomationClassesAndCoverage`, `TestQAAnalysesAndSecurity` |
| Automated, automatable, automation coverage (`automated`, `automatable`, `coverage_pct`), classification coverage (`classified`) | cases; % · rate · cutoff | automated = U + A; automatable = automated + P; coverage = 100 × automated / automatable; classified = active − unset − unmapped | as above | `QA inventory not collected for this cutoff`; `no automatable test case (automated + pending = 0)`; `no team scope is mapped to this subtree` | as above | `QASummary`, `NewQAView` | same (8 cases, 3 / 6 = 50 %) |

## Repository analyses (repository; commit-weighted for a scope)

| Measure (key) | Unit · kind · bucket | Numerator / denominator | Attribution | Missing data | Source → derived | Computed by | Pinned by |
|---|---|---|---|---|---|---|---|
| Code coverage, unit tests, pass rate of a repository (`quality.coverage_pct`, `unit_tests`, `pass_pct`, `analysed_at`) | %, tests, % · inventory · end of the selected period (capped by the cutoff) | latest analysis at or before that instant | repository | `no analysis for this repository at this date`; `measure not reported by the analysis` | `sonar_analysis.(analysed_at, coverage_pct, tests, test_success_pct)`, `sonar_project_map.*` → `m_analysis.*` | `builder.buildQualityFeeds`, `Dataset.RepoQualityAt` | `TestQAAnalysesAndSecurity` |
| Commit-weighted coverage and pass rate; unit tests; repositories reporting / touched (`analyses.coverage_pct`, `pass_pct`, `unit_tests`, `repos_reporting`, `repos_touched`, `latest_analysis`, `oldest_analysis`) | %, tests · rate · as above | Σ(value × commits of the scope in the repository) / Σ(commits of repositories reporting the measure); tests = sum over reporting repositories | subtree or organisation | `no touched repository reports this measure` | `m_analysis`, `m_commit` | `WeightedMean`, `Dataset.WeightedRepoQuality` | `TestWeightedCoverage`, `TestQAAnalysesAndSecurity` (70 %, 2 of 3) |

## Security (repository set or organisation)

| Measure (key) | Unit · kind · bucket | Numerator / denominator | Attribution | Missing data | Source → derived | Computed by | Pinned by |
|---|---|---|---|---|---|---|---|
| Open critical and high vulnerabilities (`open_critical_high`) | findings · inventory · end of the selected period | distinct `sast` findings of severity `critical` or `high` open at that instant | repositories of the selection | `no approved feed covers vulnerability (SAST) findings` | `security_finding.(category, severity, status, detected_at, fixed_at, repo_id)`, `security_feed.(categories, observed_at)` → `m_finding.*`, `metric_run.context.feeds` | `Dataset.SummariseSecurity` | `TestQAAnalysesAndSecurity` (2; measured zero for another repository) |
| Open dependency alerts (`open_dependency`) | alerts · inventory | distinct open `dependency` findings | as above | `no approved feed covers dependency findings` | as above | same | same (1) |
| Secrets exposed in code (`secrets_exposed`) | detections · inventory | distinct `secret` findings open at the instant (metadata only) | as above | `no approved feed covers secret findings` | as above | same | same (N/A) |
| Mean time to fix (`mean_time_to_fix_seconds`) | seconds · rate · fix date in the period | Σ(fixed − detected) / non-secret findings fixed in the period with both dates (N) | as above | `no approved feed covers vulnerability findings`; `no finding with known detection and fix dates was fixed in this period` | as above | same | same (30 days, n = 1) |
| New Veracode findings on a PR (`scans[]`, `scan_total`: `new_by_severity`, `compared`, `qual_prs`, `na_reasons`; `Agg.scan_compared`, `scan_new`) | findings; PRs · flow · completion month | findings on the final PR scan that are absent from the baseline of the exact target commit, by PR-scan severity; usable comparisons / qualifying PRs | repository; PR creator's subtree | the seven reasons in [quality-and-security.md](quality-and-security.md), or `no scan evidence collected` | `ci_scan.*`, `ci_scan_finding.(fingerprint, ordinal, severity, native_new)` → `m_pr_scan.*` | `ComparePRScan`, `builder.buildScans`, `Dataset.Initiatives` | `TestComparePRScan`, `TestVeracodeEvidenceFromPipelines` |

Source coverage (`/api/coverage`, CSV `coverage`: status, data through, last successful refresh, sample size, gaps per
source stream) is copied from the `coverage` table into `metric_run.context.coverage` by `builder.buildContext` and
summarised by `Dataset.Coverage`; it is the evidence behind every "partial" indicator.

## Versioning and provenance

| What | Value now | Where recorded | Changes when |
|---|---|---|---|
| Metric version | `ee-metrics-1.0.0` (`metrics.Version`, `review.go`) | `metric_run.version`, `context.policy.metrics_version` | any rule in `internal/metrics` changes a number |
| Configuration hash | first 8 bytes of SHA-256 over the `metrics` section, `organisation.include_root`, `teams`, `qa`, `jira.module_field_ids`, `jira.qa_detection_labels` (`Config.MetricsHash`) | `metric_run.config_hash` | any of those settings changes |
| Commit LOC policy | `commit-loc-v1`, threshold 50,000 | `context.policy.commit_loc_version`, `oversize_threshold` | path rules or threshold change (operator bumps the version) |
| Bot rules | `bots-v1` | `context.policy.bots_version` | name, e-mail or identity rules change |
| Diff configuration | `git-numstat-v1` (`gitx.DiffConfigVersion`) | `commit_stat.diff_config`, `pr_loc.diff_config` (per measurement, at collection) | `git diff-tree` flags change; measurements stored under another version are re-measured by the next run |
| Status mapping | per project, integer version | `jira_status_config.version` → `m_bug.config_version` | an operator approves a different mapping |
| Branch rules | effective-dated settings | `contribution_branch`, frozen in `context.repos[].contribution` and `m_pr.contribution_ref` | inference on first backfill, or `scraper branch set` |

`metric_run` holds one row per recompute: `version`, `config_hash`, `cutoff`, `org_snapshot_id`, `include_root`,
`status` (`BUILDING` → `PUBLISHED`; the previous run becomes `SUPERSEDED` in the same transaction), `trigger`
(`recompute`, `run:<id>`), `published_at`, `output_digest` and the frozen `context`. The output digest is an MD5
per fact table over ordered rows; identical inputs, configuration and cutoff give an identical digest
(`TestRecomputeIsDeterministicOfflineAndVersioned`). `input_digest` (`builder.inputDigest`) is an MD5 over row
counts and latest observation instants of the normalised input tables, so two runs can also be told apart by
whether their inputs changed. `metrics.keep_published_runs` (5) superseded runs are kept.

A **recompute is required** (and sufficient — no network) after: new collection, a different cutoff
(`scraper recompute --cutoff T`), any change covered by the configuration hash, a status-mapping approval, a branch
override, an identity mapping, or a new metric version. A changed diff configuration version is handled by
the next collection run, which re-measures every commit and PR diff whose stored `diff_config` differs
(`storage.CommitsWithoutStat`, `PRsWithoutLOC`); recompute afterwards.

## General principles

1. **UTC months and one cutoff.** Every bucket is a UTC calendar month; one reporting cutoff applies to every
   fact. Commits authored, PRs and bugs created at or after the cutoff are not part of the run; a PR closed after
   it is treated as open; feedback, revisions and status transitions after it are ignored. The month containing
   the cutoff is labelled month-to-date unless the cutoff falls exactly on a month boundary.
2. **Unknown is not zero.** Unavailable sources, empty denominators and unknown histories yield `N/A` with a
   reason; observed zeros are kept. Coverage counters travel with partial totals.
3. **Pooled observations.** Ratios, means, medians and distinct counts are recomputed from the pooled facts of
   the selection before rounding — never from averaged sub-totals. Roll-ups are folds over additive cells, so
   own work + direct-report subtrees = total.
4. **Negative net LOC is preserved**, as are commits whose additions and deletions offset.
5. **Two LOC series, never summed.** Qualifying-PR LOC (integrated change on the contribution branch, all text
   files) and filtered commit LOC (contribution-branch commits, path exclusions, 50,000-line rule) overlap by construction.
6. **Two review definitions.** Comment-only review iterations (qualifying PRs) and vote-inclusive reviewed
   revisions / participations (all PRs) answer different questions; a vote-only review gives one reviewed
   revision and zero iterations.
7. **No productivity scores, targets or rankings.** Comparisons are neutral: selected value, organisation
   baseline, relative difference. Quality and security measures exist only at initiative, team, repository or
   organisation scope.
8. **Activity measures are proxies.** Counts of commits, lines, PRs and comments describe recorded activity in
   the collected systems; they do not measure effort, value, quality or the work of people whose contribution
   is not recorded there. Low review-iteration counts are not inherently better.
