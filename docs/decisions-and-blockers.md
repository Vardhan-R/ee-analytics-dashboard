# Decisions, departures, blockers and what was actually verified

This file is the honest ledger of the implementation: what was decided and why, where it departs from
the brief, what is blocked on the operator, and exactly which tests and live probes were executed.
It deliberately avoids claiming production readiness — see [Readiness](#readiness).

## 1. Operator decisions recorded (2026-11-29)

| Question | Answer | Effect |
|---|---|---|
| Native Git fallback for LOC (ADO has no line-level API) | Approved for **all** Zodiac repositories | `git.enabled: true`; persistent bare clones under `var/git`; only the seed repository was cloned so far (by the probe) |
| Microsoft Graph authentication | Azure CLI delegated token | `organisation.graph_use_az_cli: true`; application-identity settings stay placeholders |
| SonarQube / Veracode platform / dependency / secret feeds | None available yet | Adapters implemented and fixture-tested; measures display N/A with the missing source |
| Project location | `~/Desktop/engineering-excellence/ee-analytics` | The brief and reference HTML next to it are untouched |

## 2. Design decisions (reversible defaults)

1. **Derived layer = fact tables + in-memory roll-up.** `recompute` writes one row per commit, PR, reviewer–PR,
   commenter–PR, bug, test case, analysis, finding and PR-scan comparison (`m_*` tables) inside one
   repeatable-read transaction and flips the `PUBLISHED` pointer atomically. Subtree/month/repository roll-ups
   are folds over additive cells (actor × month × repository), so "own work + reports = total" holds by
   construction and medians/distinct counts are pooled, never averaged.
2. **Report scope for PR activity = every PR of an approved repository, all targets.** "Merged" is narrower: a
   completed PR that targets the repository's default ref *and* whose merge commit is verified reachable from it;
   the time used is the completion time (documented proxy). A PR promoted to the default ref later through a
   promotion PR is counted as merged only through that promotion PR.
3. **Contribution branch** is inferred once from all completed PR targets; ties and small samples are applied
   deterministically but flagged; empty repositories get none. Weekly syncs never re-infer.
4. **Material revision = PR content signature changed relative to the previous iteration**, where the signature is
   the sorted `(path, change type, resulting blob id, original path)` list from the ADO iteration-changes API.
   Unknown signature + changed source commit ⇒ counted as material and flagged low-confidence; unchanged source
   commit ⇒ never material (target-only change).
5. **Thread iteration context**: `pullRequestThreadContext.iterationContext` is the context at thread creation
   (verified live: threads opened on iteration 2 kept `2/2` after seven later pushes). General threads and votes
   have none and are placed by publication time.
6. **Reviewer participation** counts `text` comments only; comments with an unknown type are not counted
   (documented under-count risk). Approval = vote ≥ 5 (configurable).
7. **JIRA exclusions by status as well as by resolution**, because the probe showed empty `resolution` fields with
   outcomes such as *Duplicate* / *Not a Bug* modelled as statuses. Excluded statuses must be terminal; terminal
   statuses must be timer-pausing (contradictory configuration is rejected).
8. **A status counts as "classified"** when it was already observed in the project at the moment the mapping was
   approved; a status first seen later makes affected bugs incomplete until the operator re-approves.
9. **Snapshots are stamped with the run cutoff** (hierarchy, QA inventory): Graph and JIRA offer no as-of view, so
   "the snapshot taken by the run with cutoff C" is the membership/inventory as of C.
10. **Dashboard roles**: `viewer` (aggregates for groups ≥ `web.min_group_size`), `people` (individuals and
    qualifying-PR tables), `admin` (outside/unmatched contributors). Unauthenticated mode is loopback-only and
    checks the Host header.
11. **Raw layer is minimised by construction**: client structs never contain titles, descriptions, merge messages,
    comment bodies, issue summaries, finding text or file paths of findings. Commits have no raw layer (the bare
    clone is the source and is reproducible).
12. **PR reconciliation** re-lists all PR metadata every `reconcile_every_days` and re-fetches review history only
    where the PR changed, lacks complete history, or is inside the rolling window; `--reconcile-deep` re-fetches
    everything.

13. **Freshness is judged on sources, not on computation.** `/healthz` and coverage "data through" follow the oldest
    successful incremental checkpoint; resuming an old run or repairing an old window never moves the reporting
    cutoff or the freshness forward or backward.
14. **Disclosure control for the `viewer` role**: complementary suppression of team rows (the manager's own work,
    small teams and, if needed, the smallest remaining teams are withheld together), and selections, months,
    repositories and rows produced by fewer than `web.min_group_size` contributors are withheld. Residual risk:
    exact aggregates of nested, individually allowed groups can still be combined; the role is meant for a trusted
    internal audience, not for publication.
15. **A configured source that cannot be collected makes the run partial** (exit status 2), so a scheduled job with a
    missing credential cannot stay green.

**Integration branch (2026-12-29, operator decision).** Commits, filtered commit LOC and "merged" are measured on
each repository's contribution branch (the integration branch; the default ref when no contribution branch is known),
not on the default ref as first built: 93 of 156 non-empty repositories integrate into a branch other than their
default, so default-ref measurement left most work out. The item above describing the default-ref "merged" rule is
superseded; see `docs/metrics/branch-selection.md`.

## 3. Departures from the brief

| Brief | Implementation | Why |
|---|---|---|
| `graph_access_token_env` shown as a `$(az …)` substitution | The setting must be a variable *name*; that literal is read as `graph_use_az_cli: true` and the scraper runs a fixed `az account get-access-token --resource-type ms-graph --output json` itself | Never execute configuration text; no secret in argv or files |
| Brief path `~/Desktop/engineering_excellence_prompt.md` | File found at `~/Desktop/engineering-excellence/engineering_excellence_prompt.md` | Location on disk |
| "Detect deleted scopes" | A repository or issue that disappears is recorded as *inaccessible / deleted or access lost* | Neither ADO listings nor JIRA 404s distinguish deletion from permission loss |
| Dependency alerts and secrets from CI | Not parsed in V1 (N/A with reason) | SCA results exist per PR run only (no branch inventory / lifecycle); Gitleaks publishes no artifact |
| `scraper sync` weekly schedule | Examples only (launchd, cron, Azure Pipelines); nothing installed | A real recurring job needs operator approval |
| Unit tests / pass rate from SonarQube | SonarQube adapter only; ADO test-run API noted as an alternative | No SonarQube details; ADO alternative not requested |
| "Suggested structure" | Adds `internal/{httpx,redact,gitx,collect,veracode,sonar,fixture,testdb,app}`; orchestrator owns its SQL | Single outbound HTTP path, safe Git wrapper, shared collection code, synthetic fixtures |

## 4. Blockers and inputs still needed from the operator

| # | Item | Impact until resolved | How to resolve |
|---|---|---|---|
| 1 | Graph **application identity** (tenant/client/secret env names) | Hierarchy needs an interactive `az login`; unattended weekly runs cannot refresh it | Provision an app registration with application permission `User.Read.All`, set the three env names |
| 2 | **Team leads** for GC-OPS and CT-OPS as verified e-mail/UPN or Entra object id | Team quality cannot be attached to an organisation node (teams still appear on the Initiatives view) | Fill `teams[].lead`; confirm which "(CT OPS)" sub-module options (14193–14196) belong to CT-OPS |
| 3 | **JIRA status mappings** per project | Every bug duration is *incomplete* (counts and flows still work) | `scraper jira statuses --project KEY`, then `scraper jira approve …`, then `scraper recompute` |
| 4 | **SonarQube** base URL, token env name, project↔repository mapping | Code coverage, unit tests, pass rate = N/A | Fill `sonar:` in the config |
| 5 | **Security feed** (open findings with detection/fix dates; dependency; secrets) | Open critical/high, MTTR, dependency alerts, secrets = N/A | Deliver an approved export per `docs/operations.md` or Veracode platform access |
| 6 | **Veracode baseline scans** of the contribution branch | "New findings on a PR" = N/A (`no completed scan of the exact target commit`) for every PR | Pipeline owners: scan the target branch tip in CI, or publish a traceable baseline file |
| 7 | **QA inactive statuses** (e.g. "Dropped [QA]") and module scope of the QA inventory | Dropped cases count as active | Set `qa.inactive_status_ids` / `qa.module_ids` |
| 8 | Corporate **retention and access policy** for raw payloads, clones and the dashboard | Defaults: metadata only, local disk, loopback | Confirm or adjust `docs/security.md` |
| 9 | Approval to run the **full backfill** and to install a **weekly schedule** | No history collected, no recurring refresh | `scraper backfill`, then a scheduler example from `docs/operations.md` |

### Expected cost of the first full backfill (estimate, not measured)

From the probe's per-item costs: PR review history needs 2–3 requests per PR plus one per revision of
multi-revision qualifying PRs (the seed repository averaged ≈ 12 ADO requests per PR in the probe window, most of
them CI-scan reads that are limited to the last 35 days). With `ado.rate_per_second: 6`, 100,000 requests take
≈ 4.6 hours. JIRA needs ≈ 600 requests for ≈ 14.5 k bugs and ≈ 29 k test cases; Graph one request per person.
Cloning needs ≈ 25.5 GiB of disk and transfer. `scraper backfill --plan` prints the current figures; the backfill
is interruptible and resumes without redoing completed work.

## 5. Known limitations

- PR state, votes and thread content are "as observed"; ADO has no as-of API and no updated-since filter for PRs.
  Late comments on PRs older than `pr_refetch_days` appear only after a deep reconcile.
- Organisation history starts at the first snapshot; earlier membership is unknown and current membership is used.
- Commit reachability from the default ref is as of the last fetch; history rewritten before the first fetch is invisible.
- Azure Pipelines keeps pull-request runs ≈ 30 days: scan evidence older than that cannot be recovered.
- JIRA issues deleted or made invisible are indistinguishable (both 404).
- The comment-thread proxy can miss substantive replies and count clarification-only threads; low review-iteration
  counts are not inherently better.
- Filtered commit LOC still contains configuration, data exports and generated files that no rule recognises.
- A person's "no recorded activity" is only shown when coverage for the selected repositories is verified complete;
  one failed repository turns empty groups into "coverage partial".
- JIRA Data Center is supported by the client and tested against a mock only; its offset paging can skip or repeat
  an issue that changes while a window is being read (windows are bounded and re-read on reconciliation). The
  operator's site is Cloud, where paging is cursor-based.
- How many feedback events were placed on a revision by time rather than by thread context is stored per PR
  (`m_pr.revision_by_time`) but not yet shown in the dashboard.
- A completed PR whose recorded target commit is not the parent of its merge commit, and whose merge commit has a
  single parent, is `AMBIGUOUS` (LOC N/A) unless the strategy is `squash` — also when no strategy was recorded.
  The integration base is not known in that case and is not guessed (`docs/metrics/loc.md`).
- Dashboard accessibility was checked for keyboard reachability, labels and contrast in the browser suite, not
  audited against WCAG; the organisation tree is one tab stop navigated with arrow keys.

## 6. Tests and live probes actually performed

### Automated tests (all on this machine: macOS 26.6 arm64, Go 1.27.4, PostgreSQL 18.7, git 2.50.1)

Run with `make check` (gofmt, `go vet ./...`, `go test -race ./...`, build). Database-backed tests create and drop
throw-away `ee_test_*` databases on the local server; the fresh-instance bootstrap test starts its own temporary
PostgreSQL cluster. No test contacts a real corporate system.

Latest result (2026-11-29, final code): `make check` exit 0 — gofmt clean, `go vet` clean, 15 test packages pass
under the race detector: 227 tests and 103 sub-tests, 0 failed, 0 skipped, no `ee_test_*` database left behind.
Browser suite against the embedded dashboard and synthetic demo data: 241 checks passed, 0 failed, at 1280 px and
390 px. One test was found flaky on repeated runs (lease take-over: the "hung" engine could reclaim its own unit
with a spare worker); the engine was correct, the test now models one hung process and passed 60 consecutive
race-detector runs.

| Area | Where |
|---|---|
| HTTP layer: retries, Retry-After, cancellation, host allowlist, redirect refusal, read-only guard, size limit, redaction, missing credentials | `internal/httpx`, `internal/redact`, `internal/auth` |
| Graph hierarchy: pagination, cycles, duplicate edges, non-user objects, missing permissions, truncation, membership change, determinism | `internal/graph` |
| ADO, JIRA (Cloud + Data Center), SonarQube clients; URL parsing; cursor expiry | `internal/ado`, `internal/jira`, `internal/sonar` |
| Git: merge/squash/rebase integrated diffs, renames, binaries, root commits, force-push, unavailable commits, no code execution, credentials only via environment | `internal/gitx` |
| Orchestrator: exactly-once completion, crash between persist and ack, lease reclaim + fencing, bounded retries, permanent errors, independent chains, barrier stages, run locks, checkpoint semantics, interruption and resume | `internal/orchestrator` |
| Metric algorithms: §8 review examples, epochs, delayed/missing context, no-op pushes, reverts, vote-only; bug timer 7d/11d and edge cases; branch inference; LOC policy and 50,000 threshold; Veracode A,B vs B,C and all N/A cases; QA 8/50 %; weighted 70 % | `internal/metrics/algo_test.go` |
| Offline recompute and roll-ups on a synthetic organisation: reconciliation, person-months vs participants, pooled median, baselines, personal metric groups, outside/unmatched, root rule, bugs by initiative/team/site, QA de-duplication, analyses as-of, security N/A vs zero, determinism, provenance, branch override, membership change | `internal/metrics/scenario_test.go` |
| End-to-end collection against mock Graph/ADO/JIRA and a real local Git repository: backfill, idempotent replay, weekly sync, new repository and newly visible project backfilled, cursor expiry, outage isolation, recovery from last successful cutoff, reconciliation, resume with original cutoff, dry-run plan, data minimisation, Veracode artifacts | `internal/app` |
| Storage: stale observations, raw versions, migrations, bootstrap on a fresh instance | `internal/storage` |
| Dashboard backend: loopback/Host checks, roles and redaction, escaping, CSV injection, read-only, health | `internal/web` |
| Dashboard front end in headless Chrome at 1280 px and 390 px | `scripts/ui-test.mjs` (needs a running server with demo data) |

### Live, read-only probes (2026-11-28/29 UTC)

1. **Manual API discovery** (`docs/api-findings.md`): ≈ 45 ADO, ≈ 20 JIRA and 4 Graph requests; three small artifact files.
2. **`scraper doctor`**: configuration, credentials (presence only), database and one or two read-only requests per source.
3. **`scraper probe --days 14 --max-people 40 --scan-days 3`** — the real pipeline end to end into the separate
   database `engineering_excellence_probe`, 4 min 40 s, all 14 work units completed:

   | Source | Requests | Result (counts only) |
   |---|---:|---|
   | Graph | 12 | 40 people (traversal capped on purpose ⇒ snapshot marked partial) |
   | ADO | 925 (141 answered 404 for optional artifact files — since fixed by listing the artifact first) | 169 repositories discovered; seed repository: 43 PRs in the window with complete review history, 188 iterations (120 with content signatures), 847 threads, 75 vote events, 24 identities resolved to Entra object ids, 144 Veracode runs (122 with parsed findings) |
   | Git | — | seed repository cloned (49 MB); 88 default-ref commits, all with line statistics; 27 PR integrated diffs measured (14 merge-commit, 13 squash), none ambiguous |
   | JIRA | 63 | 1,022 bugs updated in the window across projects with complete histories (9,586 status transitions); 2,074 QA test cases; automation options confirmed |

   Outcomes worth knowing: contribution branch of the seed repository inferred as `refs/heads/development`
   (23 of 27 completed PRs) while its default ref is `refs/heads/master`; all 23 Veracode comparisons were N/A
   (22 × no scan of the exact target commit, 1 × stale revision); every bug duration was incomplete because no
   status mapping is approved yet; most ADO actors were "verified outside" because the hierarchy was capped at 40.

### Independent review

After the suite was green, an independent read-only review of the orchestrator, collectors, storage, metrics and
dashboard found nine defects the tests had not caught (viewer-role differencing, resume republishing at an old
cutoff, repair windows marking data fresh, barrier re-arm on resume, site-wide removal of an issue that left one
scope, `ORDER BY` in configured searches, NULL-array listings, non-atomic planning, an unsynchronised progress
write) and three debatable behaviours. All nine were fixed and each has a regression test; the metric documentation
pass separately surfaced and fixed: re-approval of an unchanged status mapping, unflagged unknown resolutions,
unpersisted attribution confidence, quality rows on personal views, the empty input digest, and a median that
included incomplete histories.

The operator-documentation pass compared every document with the code and surfaced four more issues, all fixed with
regression tests: `/healthz` stayed stale forever after a repository was deleted, disabled or excluded or a JIRA
search was removed (checkpoints of such scopes are now *retired* by a completed discovery, migration `0005`, and
revived when the scope returns); commit coverage reported the run cutoff as "data through" even when the clone was
not refreshed in that run; pipeline-scan collection was blocked by a failing clone (it now has its own chain);
`discover` and `sync` accepted flags that did nothing (now refused with an explanation).

**Not performed:** the full inception backfill, any full hierarchy traversal, cloning of the other 168
repositories, any SonarQube/Veracode-platform call, any write to a corporate system, any scheduled job, any
deployment. The operator database `engineering_excellence` has its schema (`scraper bootstrap`, five migrations)
and holds no collected data.

## Readiness

The system is implemented, tested with fixtures and validated on a small live slice. It is **ready for an
operator-controlled first run**, not certified for production: scale (169 repositories, ≈ 26 GB of clones,
≈ 14.5 k bugs, ≈ 29 k test cases), full-history recovery behaviour, unattended authentication, shared-deployment
access control and data correctness against the organisation's own expectations have not been validated at full size.
