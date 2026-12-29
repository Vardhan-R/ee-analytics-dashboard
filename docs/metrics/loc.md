# Lines of code: qualifying-PR LOC and filtered commit LOC

Part of the [metric catalogue](README.md). Metric version `ee-metrics-1.0.0`, commit LOC policy `commit-loc-v1`,
diff configuration `git-numstat-v1`.

## Purpose

Two **separate** line-count series exist. They are shown in separately labelled views and are never added together.

| | Qualifying-PR LOC | Filtered commit LOC |
|---|---|---|
| Question | how large was the integrated change of each reviewed PR? | how much text changed on the contribution branch, month by month? |
| Unit of work | completed PR into the contribution branch | human, non-merge commit reachable from the integration branch: the contribution branch, else the default ref (direct pushes included) |
| Diff | one diff per PR: target before → target after integration, chosen per merge strategy | one diff per commit: first parent (empty tree for a root commit) → commit |
| Files | all text files (source, tests, generated, lockfiles …) | text files minus vendored, lockfile, minified and generated paths; whole commit dropped above 50,000 raw lines |
| Attribution | PR creator, completion month | commit author, UTC month of the author time |
| Shown as | PR contributions table | delivery trend, tree, comparison, repositories |

Why never summed: the commits of a merged PR are themselves on the contribution branch,
so the same lines appear in both series. In the end-to-end fixture PR 1 integrates +22 −0 while its two branch
commits are counted as +20 and +3 −1 in the commit series.

## Formula

```
net = added − removed                                   (signed; negative values are kept)

PR LOC(person)      = Σ added, Σ removed over qualifying PRs with loc_status = MEASURED
PR LOC coverage     = qualifying PRs with MEASURED / qualifying PRs

commit raw lines    = Σ added + Σ removed over the commit's TEXT files, before path exclusions
oversize(commit)    = commit raw lines > oversize_threshold (50,000)
commit LOC(commit)  = Σ added, Σ removed over text files not excluded by path     (only when not oversize)
line-stat coverage  = 100 × commits MEASURED / counted commits
LOC per active person-month = Σ lines / person-months
```

## Inputs (source fields)

| Field | Use |
|---|---|
| `git_commit.(sha, parent_shas, author_identity_id, author_at)`, `commit_ref.(ref, removed_at)` | commits on the integration branch, merge detection, author, month |
| `commit_stat.(status, diff_base, diff_base_sha, diff_config, reason)` | measurement status and provenance (`first-parent` / `empty-tree`) |
| `commit_file_stat.(path, old_path, change_type, added, removed, is_binary)` | per-file line statistics the policy is applied to |
| `pull_request.(merge_strategy, last_merge_target_sha, last_merge_commit_sha)` | integrated before/after commits |
| `pr_loc.(status, base_sha, head_sha, method, added, removed, file_count, diff_config, reason)`, `pr_file_stat.*` | PR measurement and per-file detail |
| `metrics.commit_loc.*` | policy: version, threshold, lockfile names, vendored / minified / generated patterns |

Derived: `m_commit.(counted, skip_reason, loc_status, added, removed, raw_added, raw_removed, exclusions)` and
`m_pr.(loc_status, loc_added, loc_removed, loc_files)`.

There is no line-level API in Azure DevOps: `changeCounts` on commits and diffs are numbers of **files**
(`Add` / `Edit` / `Delete`), and iteration changes list file entries only (`docs/api-findings.md` §3). File counts
are never used as LOC. All line counts come from the operator-approved native Git fallback: bare clones and

```
git diff-tree -r -M50% -l1000 --diff-algorithm=myers --no-ext-diff --no-textconv --no-abbrev -z --raw --numstat --end-of-options <base> <head>
```

## Algorithm

### A. Measuring a diff (`gitx.DiffTrees`, at collection)

1. One record per changed path with change type (`A`, `M`, `D`, `R`, `T` …) and added/removed lines.
2. **Renames**: detected at 50 % similarity, no copy detection. A pure rename is 0 lines; a rename with edits
   counts only the edited lines, under the new path.
3. **Binary files**: numstat reports `-`; stored with `is_binary = true` and 0 lines.
4. **Submodule pointers**: git's one-line pseudo file is removed, so pointer changes are 0 lines. Mode-only
   changes are 0 lines.
5. A missing commit gives `ErrCommitUnavailable`; nothing in the repository is executed (no hooks, filters or
   external diff).

### B. Qualifying-PR LOC (`metrics.PlanPRDiff`, `collect.measurePR`)

Measured for every completed PR of every target, so a branch-rule change needs no recollection.

1. Plan from the PR's merge metadata. Missing merge or target commit → `AMBIGUOUS`
   (`merge commit or target commit not recorded`); identical commits → `AMBIGUOUS`
   (`merge commit equals target commit (nothing integrated)`).

   | `merge_strategy` | Base → head | Method | Check |
   |---|---|---|---|
   | `noFastForward`, `rebaseMerge`, or not recorded | `last_merge_target_sha` → `last_merge_commit_sha` | `merge-commit:first-parent` | base is the first parent of head |
   | `squash` | same | `squash:parent` | base is the first (and only) parent of head |
   | `rebase` | same | `rebase:ancestor` | base is an ancestor of head |
   | anything else | — | — | `AMBIGUOUS` (`unsupported merge strategy <name>`) |

2. Read the head commit. Not in the clone → `UNAVAILABLE`
   (`merge commit not present in the clone (target branch deleted or history rewritten)`); not a valid object id → `AMBIGUOUS`.
3. First-parent check. When the first parent of the head equals the recorded target commit, that is the base.
   Otherwise (the target moved between the last merge attempt and completion): no parent → `AMBIGUOUS`
   (`merge commit has no parent`); a strategy other than `squash` whose head has a single parent → `AMBIGUOUS`
   (`recorded target commit is not the parent of the recorded merge commit, which is not a merge`), because
   that parent is not known to be the integration base; a true merge commit (two or more parents) or a squash
   commit → the **actual first parent** becomes the base and the method gets the suffix `+actual-first-parent`.
   A `squash` whose commit does not have exactly one parent → `AMBIGUOUS`
   (`squash strategy recorded but the commit is a merge`).
4. Ancestor check (`rebase`): target missing → `UNAVAILABLE`; not an ancestor → `AMBIGUOUS`
   (`recorded target commit is not an ancestor of the rebased head`).
5. Diff base → head with A. Success → `MEASURED` with totals and per-file rows; base missing → `UNAVAILABLE`;
   any other failure → `ERROR`. Later runs measure again every PR that is `UNAVAILABLE` or `ERROR`, or whose
   stored `diff_config` differs from the current diff configuration version (`storage.PRsWithoutLOC`).
6. At recompute (`buildRepoPRs`): a completed PR takes its `pr_loc` status (`UNAVAILABLE` when there is no row);
   line counts are carried only for `MEASURED`. Only qualifying PRs enter `qual_added`, `qual_removed` and
   `qual_loc_measured`.

### C. Filtered commit LOC (`collect.handleGit`, `builder.buildCommits`, `LOCPolicy.Filter`)

1. Enumerate every commit reachable from the tip of the integration branch (`storage.IntegrationRef`: the current
   contribution branch, else the default ref; all parents, not first-parent only) and keep reachability reconciled
   after force-pushes or a change of that branch. Each repository/SHA exists once.
2. Measure each commit against its first parent, or the empty tree for a root commit (`commit_stat`). Commits
   without a statistic, with status `ERROR`, or measured under another diff configuration version are
   (re-)measured (`storage.CommitsWithoutStat`).
3. At recompute keep commits with `author_at < cutoff`. `counted` is false for a merge commit (more than one
   parent, `skip_reason = merge`) and for a bot or group identity (`skip_reason = bot`); such commits get
   `loc_status = NOT_COUNTED`. Commit volume is decided here, before and independently of any LOC rule.
4. For a counted commit without a `MEASURED` statistic → `loc_status = UNAVAILABLE` (lines unknown).
5. Otherwise apply the policy to the commit's files, in this order:
   1. a binary file is recorded under `binary` (file count only) and contributes nothing, not even to the threshold;
   2. every text file adds to `raw_added` / `raw_removed` — **including** files excluded in the next step;
   3. classify the cleaned path, first match wins: `vendored` → `lockfile` (lower-cased base name) → `minified`
      → `generated`; an excluded file is totalled under its reason in `exclusions`;
   4. remaining files add to `added` / `removed`.
6. If `raw_added + raw_removed > threshold` the commit is `OVERSIZE`: its lines are dropped entirely (exactly
   50,000 stays, 50,001 goes). It remains a counted commit. Otherwise `MEASURED`.
7. Cells sum `added` / `removed` of `MEASURED` commits and count `loc_measured`, `loc_oversize`, `loc_unavailable`.

Default policy `commit-loc-v1` (`config.Default`; regular expressions on the path):

| Class | Rule |
|---|---|
| `vendored` | `(^|/)(vendor|node_modules|third_party|third-party|bower_components|Pods)/` |
| `lockfile` | base name is one of `package-lock.json`, `npm-shrinkwrap.json`, `yarn.lock`, `pnpm-lock.yaml`, `bun.lockb`, `bun.lock`, `go.sum`, `Cargo.lock`, `Gemfile.lock`, `composer.lock`, `poetry.lock`, `Pipfile.lock`, `uv.lock`, `packages.lock.json`, `gradle.lockfile`, `Podfile.lock`, `pubspec.lock`, `mix.lock`, `flake.lock` |
| `minified` | `\.min\.(js|css)$`, `[-.]bundle\.js$` |
| `generated` | `(^|/)(dist|build|out|target|bin|obj|coverage|\.next|\.nuxt|__generated__|generated|gen)/`, `\.(pb|pb\.gw)\.go$`, `_pb2(_grpc)?\.py$`, `\.g\.(cs|dart)$`, `\.designer\.cs$`, `\.generated\.[a-z]+$`, `(^|/)[^/]*\.snap$`, `\.(map)$`, `(^|/)swagger\.json$`, `(^|/)openapi\.(json|ya?ml)$` |

## Version

- `metrics.Version` `ee-metrics-1.0.0`; policy `metrics.commit_loc.version` `commit-loc-v1` (recorded in
  `metric_run.context.policy`, part of the configuration hash). The path policy is applied at recompute to stored
  per-file statistics: changing it needs a recompute, not a re-measurement.
- Diff flags `git-numstat-v1` are stored with every measurement (`commit_stat.diff_config`, `pr_loc.diff_config`).
  Bumping `gitx.DiffConfigVersion` makes the next collection run re-measure every commit and PR diff stored
  under the old version; a recompute then picks up the new numbers.

## Assumptions

- The first parent of a merge or squash commit is the target branch before integration (validated on fixture
  repositories for merge, squash, rebase + fast-forward, plain fast-forward and a conflict resolution).
- The author time of a commit is the time of the work; rebases keep it.
- Path patterns identify generated, vendored and minified content well enough for a trend; they are not a
  language-aware classifier.

## Inclusion / exclusion

| | Qualifying-PR LOC | Filtered commit LOC |
|---|---|---|
| Included | every text line of the integrated change, incl. generated files and lockfiles; conflict-resolution lines | text lines of counted commits outside the excluded path classes; direct pushes |
| Excluded | binary content; PRs that do not qualify; unknown measurements | merge commits; bot and group authors; binary, vendored, lockfile, minified, generated files; entire commits above the threshold |

Filtered files leave qualifying-PR LOC intact: the path policy is never applied to `pr_loc`.

## Attribution

- PR LOC: the PR creator receives the whole integrated change, in the completion month; exact authorship is not
  claimed when several people pushed to the PR.
- Commit LOC: the commit author, matched to a person only through a verified identity
  ([activity-rollups.md](activity-rollups.md)); month = UTC month of `author_at`.

## Missing data (unknown is not zero)

| Situation | Stored as | Shown as |
|---|---|---|
| PR diff ambiguous, unavailable or failed | `m_pr.loc_status` ≠ `MEASURED`, counts `NULL` | left out of the sums; coverage `loc_measured` / `qual_prs`; status in the drill-down |
| Commit without line statistics | `loc_status = UNAVAILABLE` | counted as a commit; lowers `loc_coverage_pct`; in `loc_unavailable` |
| Commit above the threshold | `loc_status = OVERSIZE` | counted as a commit; in `loc_oversize`; named in the scope note |
| No commit of the selection measured | — | LOC totals and rates N/A: `no commit in this selection has line statistics` |
| No commit-active person-month | — | `no commit-active person-months in this selection` |
| No qualifying PR | — | `no qualifying PRs` |

A lockfile-only commit is `MEASURED` with 0 filtered lines — a measured zero, not a gap.

The sum fields themselves (`added`, `removed`, `loc_added`, `loc_removed`, `loc_net`) are plain integers in the
JSON API: when nothing was measured they hold 0 and the adjacent coverage field (`loc_measured`) is 0. The
dashboard turns that combination into N/A, and so do the CSV exports of team, monthly, outside and PR-contribution
rows (`internal/web/export.go`: `N/A` when a row has commits but no measured commit, or no qualifying PR with
line counts). The repository export prints the stored sums next to `churn_share_pct`.

## Worked examples

| Example | Numbers | Test |
|---|---|---|
| Path classes | `src/app/main.go` counts; `web/yarn.lock` lockfile; `static/app.min.js` minified; `vendor/github.com/x/y/z.go` vendored; `api/v1/service.pb.go`, `dist/index.js` generated; `src/distribution/plan.go` counts (`dist` only as a whole segment) | `TestCommitLOCPolicy` |
| Filter | `src/a.go` +10 −30, `package-lock.json` +4000 −3900, `logo.png` binary, `vendor/x.go` +500 → filtered +10 −30 (net −20), raw +4510 −3930, exclusions lockfile {1, 4000, 3900}, binary {1 file}, vendored {+500} | `TestCommitLOCPolicy` |
| Threshold | +30,000 −20,000 kept; +30,001 −20,000 dropped; `a.go` +10 with `yarn.lock` +49,995 and a binary → oversize (excluded paths count towards the threshold, binaries do not) | `TestCommitLOCPolicy` |
| Merge strategies | a feature branch changing one file by +10 −3 in two commits measures +10 −3 as merge commit (against the first parent; against the second parent it would be the target's +2 −0), squash, rebase + fast-forward and plain fast-forward; a conflict resolution measures +11 −3 | `gitx.TestIntegrationStrategies` |
| Renames, binaries | pure rename 0 / 0; rename with edit +2 −1; binary added next to text +2 −0; negative net +2 −7 | `gitx.TestDiffTreesExactCounts` |
| Integrated diff vs commit sum | PR 1 (merge commit) +22 −0 although its commits sum to +23 −1; PR 2 (squash) +7 −7; three PRs of a repository without commits are `UNAVAILABLE` with `NULL` counts; qualifying 4 PRs, 2 measured, +29 −7 | `TestEndToEndBackfillSyncAndRecovery` |
| Commit series end to end | 6 counted commits (merge commit excluded), +45 −10, all measured; the lockfile-only direct push counts as a commit with 0 lines | `TestEndToEndBackfillSyncAndRecovery` |
| Subtree with gaps | 9 commits: 7 measured, 1 oversize (50,001 lines), 1 unavailable; +30,202 −20,079; coverage 77.8 %; net per active person-month 10,123 / 7 ≈ 1,446 | `TestSubtreeRollupReconciles` |
| LOC concentration | of the 50,281 measured changed lines (added + removed) one repository carries 50,251 → churn share 99.94 %; the shares of all repository rows sum to 100 % | `TestSubtreeRollupReconciles` |
| Signs and zeros | a commit of +5 −40 keeps its negative net; a commit of +7 −7 is activity with net 0 | `TestSubtreeRollupReconciles`, `TestPersonalMetricGroups` |
| PR coverage | a contributor whose only qualifying PR is unavailable: `qual_prs = 1`, `loc_measured = 0`; the sum fields hold an empty partial total (0) that must be read with its coverage of 0 of 1 | `TestReviewDefinitionsAndPRContributions` |

## Limitations

- Residual noise: configuration files, data exports and generated files that no pattern recognises remain in the
  commit series (the dashboard states this in the scope note).
- LOC per active person-month divides measured lines by **all** commit-active person-months; with partial
  line-stat coverage the rate is a lower bound. It becomes N/A only when no commit is measured.
- Commit membership is that of the current integration branch as of the last fetch; history rewritten before the first
  fetch is invisible, and a recompute at an earlier cutoff filters by author time only.
- An unrecorded merge strategy is planned as a merge commit (older PRs); it is measured only when the head's
  first parent is the recorded target commit or the head is a true merge commit.
- Line counts depend on the diff flags (rename threshold, Myers algorithm); other tools report different numbers.
- Cherry-picks and backports are separate commits/PRs and are counted again.

## Where in the code / tests

| Topic | Code | Tests |
|---|---|---|
| Diff flags and parsing | `internal/gitx/diff.go` `diffTreeArgs`, `DiffTrees`, `parseDiffTree`; `gitx.go` `DiffConfigVersion` | `internal/gitx/diff_test.go`, `integrate_test.go`, `validate_test.go` `TestUnavailableCommit` |
| PR plan and checks | `internal/metrics/loc.go` `PlanPRDiff`; `internal/collect/git_scans.go` `measurePR` | `algo_test.go` `TestPlanPRDiff`; `e2e_test.go` |
| Commit enumeration and diff base | `internal/collect/git_scans.go` `handleGit` | `internal/gitx/log_test.go` `TestForcePushedBranch`; `e2e_test.go` |
| Path policy and threshold | `internal/metrics/loc.go` `Classify`, `Filter`; `internal/config/config.go` `Default` | `algo_test.go` `TestCommitLOCPolicy` |
| Commit facts | `internal/metrics/compute.go` `buildCommits` | `scenario_test.go` `TestSubtreeRollupReconciles` |
| Rates, coverage, scope note | `internal/metrics/rollup.go` `computeRates`; `views.go` `Scope` | `scenario_test.go` |
