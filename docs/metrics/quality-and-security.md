# Quality and security: QA automation, repository analyses, security feed, Veracode PR findings

Part of the [metric catalogue](README.md). Metric version `ee-metrics-1.0.0`. Bug measures are on
[bug-timing.md](bug-timing.md).

## Purpose

Four independent families, all restricted to initiative, team, repository or organisation scope — never an
individual (`quality and security measures exist only at initiative, team, repository or organisation scope`).
A personal view carries neither the quality block nor any Quality or Security row in its comparison table
(`Dataset.Scope`; asserted by `TestBugMeasuresByInitiativeTeamAndSite`):

| Family | Question | Source |
|---|---|---|
| QA suite and automation | how many active test cases exist and how many are automated? | JIRA QA inventory (snapshot observations) |
| Repository analyses | code coverage, unit tests and pass rate of the repositories a scope works in | SonarQube analyses mapped to repositories |
| Security summary | open vulnerabilities, dependency alerts, exposed secrets, time to fix | approved lifecycle findings feed |
| New Veracode findings on a PR | what did the scan of the final PR revision detect that the target baseline did not have? | Veracode Pipeline Scan artifacts of existing Azure Pipelines runs |

QA test-case **automation coverage** and repository **code coverage** are different measures and are never mixed.

## Formula

```
automated     = UI + API                      automatable = automated + pending
automation coverage      = 100 × automated / automatable
classification coverage  = (active − unset − unmapped) / active

weighted coverage (scope) = Σ_r coverage_r × commits_r / Σ_r commits_r     over touched repositories r reporting coverage
weighted pass rate        = same with pass_r;   unit tests = Σ_r tests_r over repositories reporting a test count
commits_r                 = counted commits of the scope in repository r during the selected period

open(finding, t)   = detected_at ≤ t (or unknown) AND (fixed_at > t  if fixed_at is known,  else status = "open")
mean time to fix   = Σ (fixed_at − detected_at) / N   over non-secret findings with both dates and period start ≤ fixed_at ≤ t
t                  = end of the selected period, capped by the reporting cutoff

new findings (PR)  = | findings(final PR scan) − findings(scan of the exact target commit) |   matched by fingerprint
```

## Inputs (source fields)

| Family | Normalised fields → derived |
|---|---|
| QA | `qa_test_case_obs.(observed_at, status_id, module_ids, automation_option_id, in_scope)`, `qa_test_case.key`; `qa.inactive_status_ids`, `qa.automation_map`; `teams[].qa_module_ids` → `m_test_case.(active, class, module_ids, observed_at)` |
| Analyses | `sonar_analysis.(source, project_key, branch, analysis_id, analysed_at, coverage_pct, tests, test_success_pct, lines_to_cover, uncovered_lines, test_failures, test_errors)`, `sonar_project_map.(repo_id, effective_from, effective_to)` → `m_analysis.*`; weights from `m_commit` |
| Security | `security_finding.(source, finding_id, repo_id, category, severity, status, detected_at, fixed_at, first_observed_at)`, `security_feed.(source, scope_key, categories, observed_at, complete)` → `m_finding.*`, `metric_run.context.feeds` |
| Veracode | `ci_scan.(build_id, pr_number, scanned_sha, parent_shas, scan_complete, evidence_status, config_sig, finished_at, artifact_hash, baseline_artifact_hash, build_result)`, `ci_scan_finding.(fingerprint, ordinal, severity, native_new)`, `pull_request.(last_merge_source_sha, last_merge_target_sha)`, `pr_iteration.(common_sha, target_sha)` → `m_pr_scan.(status, reason, method, subset, pr_scan_sha, baseline_sha, new_total, new_by_severity)` |

## Algorithm

### A. QA inventory (`builder.buildTests`, `ClassifyAutomation`, `Dataset.QAOfTeams`, `NewQAView`)

1. Per test case take the latest observation at or before the cutoff. Observations are stamped with the cutoff
   of the run that saw them; history starts at the first observation (earlier cutoffs have no inventory).
2. `active` = still in the inventory scope and status not in `qa.inactive_status_ids`.
3. Class from the raw option id of the automation field: empty → `UNSET`; listed in `qa.automation_map` under
   `U` (UI automated), `A` (API automated), `P` (pending automation) or `N` (not feasible) → that class; any
   other value → `UNMAPPED`.
4. A team's suite = distinct active cases with a module among the team's QA modules effective at the cutoff; a
   case in two mapped modules counts once, also at a common ancestor. The whole inventory ignores modules.
5. Derive automated, automatable, coverage and classified. Unset and unmapped cases stay in the total.

### B. Repository analyses (`buildQualityFeeds`, `LatestAnalysis`, `RepoQualityAt`, `WeightedRepoQuality`)

1. Freeze every analysis dated at or before the cutoff whose SonarQube project/branch is mapped to a repository
   at the analysis date. SonarQube measures: `coverage` → coverage %, `tests` → unit tests,
   `test_success_density` → pass rate.
2. As-of selection: per repository the latest analysis at or before the end of the selected period (capped by
   the cutoff). An analysis dated later is never used.
3. Per repository each field is a value or N/A (`no analysis for this repository at this date`;
   `measure not reported by the analysis`).
4. For a scope: every repository with at least one counted commit of the scope in the period is *touched*; a
   touched repository with an applicable analysis is *reporting*. Weight = the scope's counted commits there.
   A repository without the measure does not enter the denominator. N = repositories reporting that measure.

### C. Security summary (`buildQualityFeeds`, `Dataset.SummariseSecurity`)

1. A feed is an approved JSON export declared in `security.feeds` with the categories it covers (`sast`,
   `dependency`, `secret`). Findings whose first observation is at or before the cutoff are frozen with the run,
   as is the latest observation of each feed. Secret findings keep metadata only.
2. Scope: all findings at organisation level (and on the Initiatives view without a repository filter);
   otherwise findings of the selected repositories — for a subtree, the repositories it committed to in the period.
3. Count distinct findings open at `t`: `sast` with severity `critical` or `high`; all `dependency`; all `secret`.
4. Average detection → fix over non-secret findings fixed in the period with both dates.
5. A category that no feed observation covers is N/A — a different state from a measured zero.

### D. New Veracode findings on a PR (`collect.readScan`, `veracode.Parse`, `buildScans`, `ComparePRScan`)

Evidence (collection, read-only): completed builds whose definition name matches
`security.veracode_ci.definition_name_pattern` are read; the scanned commit is the build's source version and
its parents come from the commit (`[target, source head]` for a proposed-merge build). Completion is taken from
`scan_status` in `results.json` (`SUCCESS`), independent of the build result, so a completed scan behind a failed
policy gate counts as completed. Evidence status: `OK`, `NO_ARTIFACT`, `EXPIRED`, `UNPARSEABLE`, `INCOMPLETE_SCAN`.

**Fingerprint** (`internal/veracode/veracode.go`): SHA-256 (first 16 bytes) of
`cwe | procedure_hash | prototype_hash | flaw_hash | flaw_hash_ordinal | cause_hash | cause_hash_ordinal` from the
finding's `flaw_match` — the data Veracode's own baseline comparison matches on. Scan-local issue ids, file names,
line numbers and the `*_count` fields are not part of the identity. A finding without `flaw_match` data has no
fingerprint. Identical fingerprints inside one scan are numbered (`ordinal`) so repeats compare as a multiset.
Two scans are comparable when their `config_sig` (scan type, analysed modules, measured subset) is equal.

Comparison, once per qualifying PR:

1. Candidates: scans of the repository for this PR number that completed and finished at or before the PR's
   completion (and before the cutoff). None → `no completed scan of this PR available at completion`.
2. Keep scans of the **final** source revision (`last_merge_source_sha`): a proposed-merge build whose second
   parent is that revision, or a source-head build of exactly that commit. None →
   `latest completed scan covers an earlier PR revision, not the final one`.
3. Prefer proposed-merge builds; among them take the latest by finish time, then build id. Reruns therefore
   yield one comparison.
4. Findings artifact missing or unreadable → `scan result artifact missing or unreadable (totals alone are not comparable)`.
5. Required baseline commit: the first parent of the scanned merge commit; for a source-head build the PR's
   recorded target commit, usable only when it is already an ancestor of the head (last iteration's common commit
   equals its target commit) — else `source-head scan: target commit is not an ancestor of the scanned head`.
6. **Native baseline**: when the scan ran with a baseline file whose hash equals the stored result artifact of a
   scan of exactly that commit, and every finding carries the native new/existing flag, count the findings
   flagged new. Method `native_baseline`, subset `baseline-and-policy filtered (native)`.
7. **Fingerprint match** otherwise: the latest complete scan with usable evidence whose scanned commit equals the
   baseline commit. None → `no completed scan of the exact target commit`. A later branch tip, an earlier PR
   revision or another PR's merge commit never stands in.
8. Different `config_sig` → `PR and baseline scans are not comparable (different scan type, modules or rules)`.
9. A missing fingerprint or a duplicate fingerprint/ordinal in either scan →
   `finding identities are ambiguous (duplicate fingerprints)`.
10. New = findings of the PR scan absent from the baseline. Identity is matched first and the result is grouped
    by the **PR-scan** severity (5 `very_high`, 4 `high`, 3 `medium`, 2 `low`, 1 `very_low`, else
    `informational`), so a severity change on an existing finding is not new. Method `fingerprint`, subset `all findings`.
11. Store `COMPARED` with totals, or `NA` with the reason, plus both scan ids and SHAs for the drill-down.

Aggregation: usable comparisons and new findings are added to the PR creator's cell in the completion month
(`scan_compared`, `scan_new`); the Initiatives view lists per repository and in total: qualifying PRs, PRs with
a usable comparison, new findings by severity and the count of each N/A reason.

The comparison is evidence about a PR only. It never opens or closes a branch finding: open vulnerabilities and
fix durations come exclusively from the lifecycle feed, and a finding absent from a PR scan is not a fix.

## Version

`ee-metrics-1.0.0`. `qa.*` (automation map, inactive statuses, automation field) and `teams` are in the
configuration hash. SonarQube mappings, feed declarations and Veracode settings act at collection time.

## Assumptions

- The automation field is a single-select whose option ids are stable; the operator verified the mapping.
- A SonarQube project/branch maps to one repository at a time (effective-dated).
- Feed dates are trustworthy: openness at an earlier instant is reconstructed from `detected_at` / `fixed_at`.
- `flaw_match` identifies the same flaw across scans of the same application, scan type and modules (live check:
  mean Jaccard overlap 0.997 over 320 same-PR scan pairs, `docs/api-findings.md` §7).

## Inclusion / exclusion

| Family | Included | Excluded |
|---|---|---|
| QA | active cases of the configured inventory, unset and unmapped ones in the total | inactive statuses; cases that left the scope; cases first observed after the cutoff |
| Analyses | analyses at or before the as-of instant of mapped repositories | later analyses; repositories the scope did not commit to in the period |
| Security | distinct findings by source and finding id | categories no feed covers; secrets from the fix-time mean; findings without a repository from repository-restricted scopes |
| Veracode | qualifying PRs; complete scans available at completion | scans of earlier revisions, later branch tips, unrelated commits; incomplete scans; non-qualifying PRs |

## Attribution

QA → team via QA module ids, or the whole inventory. Analyses → repository; a scope's value is weighted by its
own commits. Security → repository set of the scope, organisation or a repository filter. Veracode → repository
and, through the PR creator's cell, subtree and completion month. Teams roll up through the hierarchy by the
position of their lead, who never receives quality data as a person.

## Missing data

| Measure | N/A reason |
|---|---|
| Automation coverage | `QA inventory not collected for this cutoff`; `no automatable test case (automated + pending = 0)`; `no team scope is mapped to this subtree` |
| Repository coverage, tests, pass rate | `no analysis for this repository at this date`; `measure not reported by the analysis` |
| Weighted coverage, pass rate, unit tests | `no touched repository reports this measure` |
| Open critical and high | `no approved feed covers vulnerability (SAST) findings` |
| Dependency alerts / secrets | `no approved feed covers dependency findings` / `no approved feed covers secret findings` |
| Mean time to fix | `no approved feed covers vulnerability findings` (neither SAST nor dependency covered); `no finding with known detection and fix dates was fixed in this period` |
| New Veracode findings | one of the seven reasons in D, or `no scan evidence collected` |

A valid comparison with no new findings, and a covered category with no open finding, are measured zeros.

## Worked examples

| Example | Numbers | Test |
|---|---|---|
| Automation classes | 2 UI, 1 API, 3 pending, 1 not feasible, 1 unset → 8 active, automated 3, automatable 6, coverage 50 %, classified 7 of 8; an unknown option id → `UNMAPPED`; empty inventory → coverage N/A | `TestQAAutomationClassesAndCoverage` |
| Team suites | team 1: the 8 cases above (coverage 50 %, n = 6); team 2: 1 case that is also in team 1; their manager: 8 (counted once); whole inventory 9 active, 4 pending; a dropped case and a case first observed after the cutoff are not counted | `TestQAAnalysesAndSecurity` |
| Weighted coverage | repositories with 1 and 3 commits and coverage 40 % and 80 % → 70 %; adding a repository without analysis (weight 10) leaves 70 % with n = 2; no reporting repository → N/A | `TestWeightedCoverage` |
| Scope with a missing repository | 1 commit at 40 %, 3 at 80 %, 1 in a repository without analysis → 70 % (n = 2), reporting 2 of 3 touched; pass rate (90 × 1 + 95 × 3) / 4 = 93.75 %; unit tests 100 + 300 = 400 (n = 2); an analysis dated after the cutoff is ignored | `TestQAAnalysesAndSecurity` |
| As-of selection | period ending in February: the January analysis applies (60 %) → (40 × 1 + 60 × 3) / 4 = 55 %; it reports no test count → unit tests 100 (n = 1) and that repository's tests `measure not reported by the analysis` | same |
| Security at the cutoff | feed covers `sast` and `dependency`: open critical + high 2 (one open, one fixed only after the cutoff), dependency alerts 1, secrets N/A (no feed), mean time to fix 30 days (n = 1) | same |
| Missing feed vs measured zero | a repository without findings: open critical + high 0 (measured), mean time to fix N/A | same |
| Earlier instant | period January: the finding fixed in February is still open (2 open), no fix yet → mean N/A | same |
| A, B vs B, C | target scan has A and B, PR scan has B and C → 1 new (C) although both totals are 2; re-rating B changes nothing; a rerun gives the same single comparison | `TestComparePRScan` |
| N/A cases | incomplete scan or scan finished after completion → no scan; earlier revision → stale; later branch tip → no baseline; missing artifact; different modules → not comparable; duplicate fingerprints → ambiguous; source-head build without ancestry | `TestComparePRScan` |
| Zero and native | identical pair → compared, 0 new; native baseline traced to the target commit → 1 new without a second scan; traced to another commit → not trusted | `TestComparePRScan` |
| From pipeline artifacts | 6 scan runs stored (a lint pipeline is not a scan): 4 `OK`, 1 `NO_ARTIFACT`, 1 `INCOMPLETE_SCAN`; PR 1 compared, 1 new `very_high`, behind a failed policy gate; PR 2 N/A (exact target commit never scanned); coverage 1 of 4 qualifying PRs | `TestVeracodeEvidenceFromPipelines` |
| Branch findings untouched | after the PR comparison the lifecycle feed still has 3 open findings | `TestReviewDefinitionsAndPRContributions` |

## Limitations

- **Live state (2026-11-29):** Zodiac pipelines scan proposed merges of PRs but not the target branch tip, and
  pass no traceable baseline file. Every live comparison is therefore N/A
  (`no completed scan of the exact target commit`) until pipeline owners add such a scan. PR runs are retained
  about 30 days, so older PRs have no evidence at all.
- No SonarQube connection and no security feed are configured yet: analyses and the four security measures show
  N/A with the missing source. Dependency and secret results from CI are not parsed in V1.
- QA automation state has no history before the first observation; `qa.inactive_status_ids` is empty by
  default, so dropped cases count as active until it is set.
- QA and bug inventories are evaluated at the reporting cutoff even when the selected period ends earlier;
  analyses and security use the end of the selected period.
- Finding status, severity and dates are the latest stored values; openness at an earlier instant relies on the
  dates in the feed. A feed marked incomplete still counts as covering its categories.
- Weights are counted commits (measured or not); "touched" here means repositories with commits, whereas
  `repos_touched` in the activity group also includes repositories with review participation only.
- The native method measures Veracode's baseline- and policy-filtered subset; the fingerprint method measures
  all findings. The subset is stored per comparison.

## Where in the code / tests

| Topic | Code | Tests |
|---|---|---|
| QA classes, coverage | `internal/metrics/quality.go`; `compute_quality.go` `buildTests`; `rollup_quality.go` `QAOfTeams`, `NewQAView` | `algo_test.go`, `scenario_test.go` as above |
| Analyses | `compute_quality.go` `buildQualityFeeds`; `rollup_quality.go` `LatestAnalysis`, `RepoQualityAt`, `WeightedRepoQuality`; `quality.go` `WeightedMean` | `TestWeightedCoverage`, `TestQAAnalysesAndSecurity`; `internal/app/quality_test.go` `TestSonarAndSecurityFeedSources` |
| Security summary | `rollup_quality.go` `SummariseSecurity`, `feedCovers`; `internal/collect/finalize.go` `handleSecurityFeed` | `TestQAAnalysesAndSecurity` |
| Veracode | `internal/metrics/scan.go`; `compute_quality.go` `buildScans`; `internal/collect/git_scans.go` `handleCIScans`, `readScan`; `internal/veracode/veracode.go` | `TestComparePRScan`; `ci_test.go`; `internal/veracode/veracode_test.go` |
