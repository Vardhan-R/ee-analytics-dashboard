# API findings and feasibility gate

Sanitised record of the bounded, read-only probes run on **2026-11-28/29 (UTC)** before the collectors were
built, plus the documentation-derived rules they confirmed. No response bodies, names, titles, comments or
tokens are reproduced here; only endpoint shapes, field names, counts and limits. Fixtures under `testdata/`
and in the package tests are synthetic.

Probe budget actually used: ≈ 45 ADO requests, ≈ 20 JIRA requests, 4 Graph requests, 3 artifact files
(≈ 50 kB). Nothing was written to any remote system. No repository was cloned by the probe itself (see
[Live validation](#live-validation-performed-with-the-built-binary) for what the built binary did afterwards).

| Source | Reachable | Identity used | Result |
|---|---|---|---|
| Azure DevOps `dpwhotfsonline` / project `Zodiac` | yes | PAT from `ADO_PAT` (HTTP Basic, empty user) | repos, PRs, iterations, threads, commits, identities, builds, artifacts all readable |
| JIRA `dpwzodiac.atlassian.net` | yes | account e-mail + API token from `JIRA_API_TOKEN` (HTTP Basic) | Cloud; search, changelog, metadata readable |
| Microsoft Graph v1.0 | yes | delegated token from `az account get-access-token --resource-type ms-graph` | user lookup and `directReports` paging readable (`User.Read.All` present in the token) |
| SonarQube | not probed | no connection details supplied | adapter implemented and fixture-tested; measures show N/A (source missing) |
| Veracode platform API | not probed | no credentials supplied | PR-scan evidence is read from Azure Pipelines artifacts instead (see §7) |

---

## 1. Microsoft Graph — hierarchy

| Item | Finding |
|---|---|
| Root lookup | `GET /v1.0/users/{object-id or UPN}?$select=id,displayName,jobTitle,mail,userPrincipalName,accountEnabled,userType` → 200. The configured EVP address resolves to one enabled `Member` user. |
| Direct reports | `GET /v1.0/users/{id}/directReports?$select=…&$top=N` → `value[]` of directory objects with `@odata.type` (`#microsoft.graph.user`; `#microsoft.graph.orgContact` is possible and is recorded as a non-user anomaly, never traversed). |
| Pagination | `@odata.nextLink` (absolute URL on `graph.microsoft.com`) appeared with `$top=5`; followed only through the allow-listed client. The EVP has 10 direct user reports. |
| Recursion | No server-side transitive `directReports`; breadth-first traversal with a visited set keyed by Entra object ID. `$expand=directReports` is limited to 20 objects and one level, so it is not used. |
| Stable IDs | `id` (Entra object ID) + tenant ID. `mail` and `userPrincipalName` are retained for verified e-mail matching; display names are never used for matching. |
| Permissions seen | Delegated scopes included `User.Read.All` and `Directory.AccessAsUser.All`. For unattended use an **application** identity with `User.Read.All` (application permission, admin-consented) is the recommended replacement; the three env-name settings are still placeholders. |
| Token lifetime | The CLI token expires (≈ 24 h in the probe); the Azure CLI source re-acquires it. A static `graph_access_token_env` is supported for bounded probes only. |
| Limits | No historical manager relationships: membership history exists only from our own weekly snapshots. `accountEnabled` can be null with narrower permission sets. Throttling is 429 + `Retry-After` (honoured by the HTTP layer). |

## 2. Azure DevOps — repositories, pull requests, review history

API version `7.1` on `https://dpwhotfsonline.visualstudio.com/{project}/_apis/...` (legacy host form; the
`dev.azure.com/{org}` form is equivalent and supported). Identity service: `dpwhotfsonline.vssps.visualstudio.com`.

| Item | Finding |
|---|---|
| Repository discovery | `GET /_apis/git/repositories` → **169** repositories in `Zodiac`, none disabled, **14 without `defaultBranch`** (empty). Not paginated. Stable key: repository GUID `id`. `size` sums to ≈ 26 GB. Default refs are heterogeneous (`master`, `main`, `development`, feature branches). |
| PR list | `GET /git/repositories/{id}/pullrequests?searchCriteria.status=all&$top=&$skip=` — `$skip` paging; up to 1000 rows per page accepted. The seed repository returned 664 PRs (569 completed, 85 abandoned, 10 active), oldest 2026-04-02. |
| PR time filters | `searchCriteria.queryTimeRangeType=created|closed` with `minTime`/`maxTime` works (October 2026 closed window → 108 rows, all inside the window). **There is no "updated since" filter** → late edits/comments on old PRs cannot be discovered incrementally by time (see §2.1). |
| PR fields | `pullRequestId, status, isDraft, creationDate, closedDate, sourceRefName, targetRefName, mergeStatus, lastMergeSourceCommit, lastMergeTargetCommit, lastMergeCommit, completionOptions.mergeStrategy, createdBy{id,uniqueName,descriptor}, reviewers[]{id,vote,isRequired,isContainer,hasDeclined}`. `closedBy` only on the single-PR GET. Timestamps are UTC with 7 fractional digits. Titles/descriptions/merge messages are **not stored**. |
| Target branches | In the seed repository 593 of 664 PRs target `refs/heads/development` while the configured default ref is `refs/heads/master` → the default ref and the contribution branch genuinely differ, as the specification anticipates. Merge strategies seen: `noFastForward`, `squash`. |
| Iterations | `GET /pullRequests/{id}/iterations` → `id, createdDate, reason (create/push/…), sourceRefCommit, targetRefCommit, commonRefCommit, author`. Available for historical PRs. A probe PR had 9 iterations; several changed only the target/common commit (target moved). |
| Iteration content | `GET /iterations/{n}/changes` → `changeEntries[]{changeTrackingId, changeType, item{path, objectId, originalObjectId}}` with `nextSkip/nextTop` paging. **Blob IDs are present, line counts are not.** The sorted `(path, changeType, objectId)` list is used as the PR-content signature for material-change detection. |
| Threads | `GET /pullRequests/{id}/threads` returns human and system threads. System threads carry `properties.CodeReviewThreadType` ∈ `VoteUpdate, RefUpdate, ReviewersUpdate, StatusUpdate, PolicyStatusUpdate, AutoCompleteUpdate, ResetAllVotes, ResetMultipleVotes`. `VoteUpdate` threads carry `CodeReviewVoteResult` and `CodeReviewVotedByIdentity` (an index into the thread's `identities` map) with a publication time → **historical vote events are observable**. `RefUpdate` threads carry `CodeReviewRefNewHeadCommit` → pushes are observable. |
| Comments | `comments[]{id, parentCommentId, author{id}, commentType (text/system/codeChange), publishedDate, lastUpdatedDate, lastContentUpdatedDate, isDeleted}`. Only metadata and content length are stored, never bodies. Edits are detectable via `lastContentUpdatedDate` and are not counted as new feedback. |
| Thread iteration context | File-level threads carry `pullRequestThreadContext.iterationContext{firstComparingIteration, secondComparingIteration}` and `changeTrackingId`; when a thread was re-anchored, `trackingCriteria` holds the original context. General (PR-level) threads have **no** iteration context → attributed by publication time, with the method recorded. |
| Votes (current state) | `reviewers[].vote` (10 approved, 5 approved with suggestions, 0 none, −5 waiting, −10 rejected). Group reviewers have `isContainer=true` and are not counted as people. |
| Access to history | All statuses and old PRs were listable; no retention limit observed for PR metadata, iterations or threads. |
| Throttling | No `Retry-After`/`X-RateLimit-*` headers under probe load; both are honoured if they appear. |

### 2.1 Late updates to old PRs

Not discoverable by timestamp. Implemented policy: every sync re-fetches review history for PRs that are active, or
were created/closed within `collection.pr_refetch_days` (default 90). A periodic reconciliation
(`scraper sync --reconcile`, automatically every `collection.reconcile_every_days`) re-lists all PR metadata and
re-fetches review history where the PR's status, close time, merge or source commit, or **reviewer votes** changed,
where history is incomplete, or where the PR is inside the rolling window; `--reconcile-deep` re-fetches every PR.
Limitation: a comment added to an unchanged PR older than the re-fetch window (no vote change) is picked up only by
a deep reconcile.

## 3. Line counts (LOC)

| Check | Result |
|---|---|
| Commit list `changeCounts` | `{Add, Edit, Delete}` — **file** counts. Not accepted as LOC. |
| `GET /git/repositories/{id}/diffs/commits` | `changeCounts` (files), `changes[]{changeType, item{path, objectId}}` — no line statistics. |
| PR iteration changes | file entries only (see §2). |
| Undocumented web data providers (file-diff blocks) | Not an authorised, documented API; one file per call; **not used**. |

**Conclusion:** no authorised ADO REST endpoint supplies line-level added/removed counts. The operator approved
the documented native-Git fallback on 2026-11-29: persistent **bare** clones under the configured data
directory, incremental `git fetch`, `git diff-tree --numstat` with a versioned diff policy
(`git-numstat-v1`), no work tree, no hooks/filters/textconv, credentials passed per process through
environment-based git config (never argv, never the repo config).

Integrated before/after trees per merge strategy (validated by fixture repositories in `internal/gitx`):

| Strategy | Base | Head | Check before measuring |
|---|---|---|---|
| `noFastForward`, `rebaseMerge` (merge commit) | `lastMergeTargetCommit` | `lastMergeCommit` | base is the **first parent** of head |
| `squash` | `lastMergeTargetCommit` | `lastMergeCommit` | base is the only parent of head |
| `rebase` (fast-forward) | `lastMergeTargetCommit` | `lastMergeCommit` | base is an ancestor of head |
| recorded target is not the first parent of the merge commit | **actual first parent** of a true merge commit (≥ 2 parents) or of a squash commit | `lastMergeCommit` | method recorded with the suffix `+actual-first-parent`; a recorded merge strategy whose head has a single parent is `AMBIGUOUS` |
| anything else / commit missing / check fails | — | — | LOC stored as **unknown** with the reason (`AMBIGUOUS` or `UNAVAILABLE`) |

## 4. JIRA

| Item | Finding |
|---|---|
| Deployment | `GET /rest/api/3/serverInfo` → `deploymentType: Cloud`. Data Center detection (`/rest/api/2/serverInfo`) is implemented and mock-tested. |
| Authentication | HTTP Basic with account e-mail + API token; `GET /rest/api/3/myself` OK. Account time zone is **`America/New_York`**: issue timestamps are returned with that offset and **JQL date literals are interpreted in it** → all JQL windows are rendered in the account zone and stored instants are UTC. |
| Search | `POST /rest/api/3/search/jql` (`jql`, `fields`, `maxResults`, `nextPageToken`) → `issues[]`, `nextPageToken`, `isLast`; **no total**. Legacy `/rest/api/3/search` is not used. Tokens are not durable across restarts → a work unit that loses its token replays its bounded time window. |
| Counts | `POST /rest/api/3/search/approximate-count` → `issuetype = Bug` ≈ **14,467** across **43** visible projects (41 software, 2 service desk). Oldest bug created 2025-03-24. |
| Bug issue types | Three types are named `Bug` (one global, two project-scoped); the JQL `issuetype = Bug` covers all of them; the type ID is stored per issue. |
| Statuses | `GET /rest/api/3/status` → 167 statuses (162 distinct names) in 3 categories. Workflows differ by project → per-project classification is required and never assumed. |
| Resolutions | `Done, Won't Do, Duplicate, Cannot Reproduce, Declined`. **In the sampled project the `resolution` field was empty on every bug, including closed ones**; outcomes such as *Duplicate*, *Not a Bug*, *Canceled*, *No Action Required* are modelled as **statuses**. The classification therefore supports excluded **status IDs** as well as excluded resolution IDs, and the effective resolution instant is taken from the changelog transition into a terminal status when `resolutiondate` is empty. |
| Changelog | Per issue: `GET /rest/api/3/issue/{id}/changelog` (paged, `created` as offset string). Bulk: `POST /rest/api/3/changelog/bulkfetch` (≤ 1000 issues, `nextPageToken`, `created` as epoch milliseconds) — used to avoid N+1. Status items carry stable `from`/`to` status IDs. Assignee and label changes are present. |
| Updated-time filter | `updated >= "yyyy-MM-dd HH:mm"` (minute precision, account zone). Sync windows are widened by the configured overlap. |
| Module field | `customfield_10118` "Module" (global multi-select); ≈ 12,761 of 14,467 bugs have a value. A second, project-scoped single-select "Module" exists in one next-gen project (`customfield_11478`) and is configured separately. Option IDs are stable (e.g. the two report teams map to module options, see `docs/identity-and-scope.md`). |
| QA-detection label | `FoundByAutomation` — ≈ 2,222 bugs; a lower-case-initial variant (`foundByAutomation`) also exists → the configured label list is matched case-insensitively and both spellings are recorded. |
| QA test inventory | Project `PQ` ("P&T QA", id 10372), issue type `Test` — ≈ 29,031 issues. Automation field `customfield_10648` "Automated" with options (IDs confirmed by the bounded probe and mapped in the sample config): *API Automated* (10936), *UI Automated* (10937), *Pending Automation* (10938), *Not Feasible* (10939), or unset. Status set of the project: `To Do [QA]`, `In Progress [QA]`, `Done [QA]`, `Dropped [QA]` → the active-case filter is configurable (default: every status except the configured inactive ones). |
| Limits | Search returns only issues visible to the account; a newly visible project appears as a new project ID and is backfilled from inception. Deleted issues are not reported by search → detected by periodic reconciliation of the ID inventory. |

## 5. Commits, merge evidence and activity counters

| Counter (§8.1) | Evidence | Time bucket |
|---|---|---|
| Commits, filtered LOC | bare clone: commits reachable from the repository **default ref** (`rev-list`), parents, author/committer identity and time, per-file numstat against the first parent (empty tree for root commits) | author time, UTC month |
| PRs authored | PR `createdBy`, `creationDate` | creation month |
| PRs completed | PR `status=completed`, `closedDate`, creator | completion month |
| PRs merged | `lastMergeCommit` present in the default-ref membership set of the clone (verified reachability). Time = `closedDate` (completion-time proxy, documented); if the merge commit is not reachable the PR is not counted as merged and the gap is reported | completion month |
| PRs reviewed / approvals / comments | non-author human comments (`commentType=text`, not deleted) and `VoteUpdate` thread events; approvals = vote ≥ 5 from thread events, falling back to current reviewer state when vote threads are missing (flagged) | PR **opening** month |
| Reviewed revisions | iterations (pushes) + feedback events attributed by thread iteration context, else by publication time | completion month |
| Median cycle time | `closedDate − creationDate` | completion month |

Git author e-mail is matched to people only through verified e-mail/UPN equality or an explicit mapping.
ADO identities resolve to Entra object IDs through `GET {vssps}/_apis/identities?identityIds=…`
(`properties["http://schemas.microsoft.com/identity/claims/objectidentifier"]`, tenant in the descriptor) —
this is the primary, verified ADO→person mapping.

## 6. QA, SonarQube and security sources

| Source | Status | Earliest supported cutoff |
|---|---|---|
| JIRA module mapping | available (§4) | issue creation (module changes from changelog) |
| QA inventory | available (§4); **snapshot-only** for automation state — history starts at the first observation | first successful QA sync |
| SonarQube | Pipelines named `*.Sonar_Validation` exist and the `SonarQubePrepare/Analyze/Publish` tasks are installed, so a server exists, but **no URL/token was supplied**. Adapter: `GET /api/project_analyses/search`, `GET /api/measures/search_history` (`coverage, lines_to_cover, uncovered_lines, tests, test_failures, test_errors, test_success_density`). | N/A until configured; then SonarQube's own history depth |
| ADO test runs (alternative) | `GET /_apis/test/runs?buildUri=…` returns `totalTests/passedTests` for the Sonar validation builds (8 shards per run). Not used in V1; recorded as a possible future unit-test source. `GET /_apis/test/codecoverage` returned no data. | — |
| Dependency alerts | Veracode SCA agent results are published per PR build (`veracode-sca-results/sca-scan-results.json`, ≈ 4.6 MB). Not parsed in V1 (no branch inventory / lifecycle) → dependency measure N/A with reason. | — |
| Secrets | A `Gitleaks@3` task runs per PR (`*.Git_Leaks_Validation`), publishes **no artifact**; only pass/fail is observable → secret measure N/A with reason. | — |

## 7. Veracode in Azure Pipelines

| Question | Finding |
|---|---|
| Do Zodiac pipelines run Veracode? | Yes. ≥ 85 definitions match `veracode/security/scan`; the per-repository pattern is `zodiac.<repo>.<repo>.Veracode_Validation` (YAML `veracode/veracode-pr-validation.yaml`). |
| Scan type | **Veracode Pipeline Scan** (static) executed from a Bash task ("Veracode Pipeline Scan (Static Scan)") plus an **SCA agent-based scan**; an "Upload and Scan (Sandbox)" task exists but was skipped in the sampled run. |
| Trigger / revision scanned | `reason=pullRequest`, `sourceBranch=refs/pull/{id}/merge`, `sourceVersion` = the **proposed merge commit**; its parents (target tip, PR head) are read from `GET /git/repositories/{id}/commits/{sha}`. 195 of the last 200 runs of the seed definition were PR runs covering 48 PRs; 5 were CI runs on feature branches. **No scan of the target branch tip (`development`) was found** in that definition. |
| Artifacts | Container artifact `veracode-sast-scan-results` with `results.json` (complete findings), `filtered_results.json` (policy-filtered subset), `results.txt`, an `.xlsx` and the uploaded package (never downloaded). Files are gzip-compressed in the container store. |
| Finding identity | `results.json.findings[]` carry `issue_id` (scan-local), `cwe_id`, `severity`, `files.source_file{file,line,function…}` and **`flaw_match{flaw_hash, flaw_hash_count, flaw_hash_ordinal, cause_hash, cause_hash_count, cause_hash_ordinal, procedure_hash, prototype_hash}`** — the fingerprint Veracode's own baseline comparison uses. The stored fingerprint is the `flaw_match` tuple plus CWE; `issue_id`, file/line and CWE alone are never used as identity. |
| Baseline provenance | The sampled run used a policy file (severity filter 4–5) and **no `--baseline_file`**; `scan_status=SUCCESS`, 22 findings, 0 after the policy filter. No `commit_hash`/`project_ref` is recorded inside `results.json`, so provenance comes from the build record. |
| Completion vs. gate | `scan_status` in `results.json` establishes completion; the build `result` (policy gate) is stored separately. 11 of 200 runs failed and 25 were cancelled. |
| Retention | Project retention: runs 60 days, **pull-request runs 30 days**, artifacts 60 days → PR scan evidence older than ≈ 30 days is gone. The weekly sync must capture scans while they exist; earlier PRs show N/A (`scan evidence expired or never produced`). |
| Consequence for "new findings on a PR" | A usable comparison needs a complete scan of the **exact target commit** the proposed merge was built on (the first parent of the scanned merge commit). The probe found none: of 144 runs in three days, no scan's commit equals any PR scan's target parent. Live comparisons therefore resolve to **N/A (`no completed scan of the exact target commit`)** until pipeline owners add a scan of the contribution branch tip (or pass a traceable `--baseline_file`). A scan of a different commit — a later branch tip, an earlier PR revision, or another PR's synthetic merge commit — is never substituted. The comparison logic, including native-baseline provenance, is implemented and fixture-tested. |
| Fingerprint verification (live) | Across 320 pairs of scans belonging to the same PR the fingerprint sets had a mean Jaccard overlap of 0.997 (311 pairs identical); the one exact re-run of the same target+source pair produced an identical set; none of 2,452 findings lacked `flaw_match` data. This supports using the `flaw_match` tuple + CWE as cross-scan identity for the same application, scan type and modules. |

## 8. Unresolved limitations (carried into `docs/decisions-and-blockers.md`)

1. Graph application identity not provisioned (delegated CLI token only).
2. SonarQube URL/token, Veracode platform credentials, dependency/secret feeds not supplied.
3. No ADO "updated since" for PRs (rolling re-fetch + reconciliation instead).
4. PR-run retention of 30 days bounds Veracode history; no target-branch scans.
5. JIRA `resolution` is not populated in at least one large project; status-based exclusion needs operator
   approval per project.
6. Historical organisation membership exists only from the first snapshot onward.

## Live validation performed with the built binary

See `docs/decisions-and-blockers.md` → "Tests and live probes actually performed" (kept in one place so that
this file stays a description of the APIs).
