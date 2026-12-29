# Architecture and schema

How the pieces fit, what is stored where, and which key protects every table against duplicates and stale
writes. Table and column names are those of `migrations/*.sql`; the upsert rules are the `ON CONFLICT` clauses in
`internal/storage`. Collection behaviour is described in [`collection-and-recovery.md`](collection-and-recovery.md),
metric definitions in [`metrics/README.md`](metrics/README.md).

## 1. Components and data flow

```
 Microsoft Graph     Azure DevOps (one project)       JIRA site          SonarQube*      feed file*
   GET                GET            git fetch         GET + read POST     GET             local read
    │                  │                │                   │               │                 │
 internal/graph    internal/ado    internal/gitx       internal/jira    internal/sonar   internal/collect
    └────────┬─────────┘          (bare clones,            │               │
             │                     git over HTTPS)         │               │
     internal/httpx ◄──────────────────────────────────────┴───────────────┘
     (host allowlist · read-only guard · pacing · retries · statistics)
             │
     internal/collect   work-unit handlers: one implementation for backfill, sync, repair, discover
             │ driven by
     internal/orchestrator   runs · work units · leases · run locks · checkpoints · progress
             │ one database transaction per durable step
             ▼
     PostgreSQL   layer 1 raw_payload │ layer 2 normalised entities │ control tables
             │
     internal/metrics   Recompute: offline, one repeatable-read transaction, publish
             ▼
     PostgreSQL   layer 3 metric_run + m_* facts (exactly one PUBLISHED run)
             ▼
     internal/web   read-only JSON and CSV endpoints + embedded dashboard (loopback by default)

 * optional sources; not configured yet (see decisions-and-blockers.md)
```

| Component | Role |
|---|---|
| `cmd/scraper` | CLI; the only entry point. Parses flags, loads the configuration, opens the database, calls `internal/app`. |
| `internal/app` | Builds the clients that are configured and have credentials; a source that cannot be built is recorded with its reason and skipped, never treated as zero activity. Starts or resumes runs. |
| Source clients | `graph`, `ado`, `jira`, `sonar` decode only the fields the platform keeps. All go through `httpx`. `gitx` runs the native Git CLI against bare clones. |
| `internal/collect` | Handlers for each unit kind; planning of units per scope; validation and checkpoint hand-over. Handlers read from sources and write to PostgreSQL, nothing else. |
| `internal/orchestrator` | Durable execution: claims units with leases, retries, enforces stage order, holds run locks, moves checkpoints. |
| `internal/storage` | Bootstrap, migrations, idempotent upserts with stale-observation guards, raw layer, coverage, audit. |
| `internal/metrics` | Deterministic derivation of facts from layer 2, publication, and in-memory roll-ups for the dashboard. |
| `internal/web` | Serves the published run. It never calls a source system and never writes metric data. |

Collection and calculation are separate: extraction never increments a total. Every displayed number is a fold
over the facts of one published metric run.

## 2. Data layers

Timestamps are `timestamptz` and handled as UTC instants (the connection sets `timezone=UTC`). Counts and
durations are stored as integers; averages and rates are computed when a view is built.

### 2.1 Control tables (`0001_core.sql`, `0005_…sql`)

| Table | Key | Write rule |
|---|---|---|
| `schema_migrations` | `name` | one row per applied migration with its SHA-256 checksum |
| `sync_run` | `id` | one row per run: mode, status, fixed `cutoff`, optional window, sources, configuration hash |
| `work_unit` | `id`; unique `(run_id, kind, scope_key)` | planning is `ON CONFLICT DO NOTHING`, so re-planning never duplicates a unit |
| `checkpoint` | `(source, scope_key, stream)` | `high_water = GREATEST(existing, run cutoff)`: only forward, only inside the fenced hand-over transaction. `retired_at` / `retired_reason` (`0005_…sql`) are set by a completed discovery for scopes that are no longer collected and cleared when the scope returns or its mark advances; the row is never deleted |
| `scope_lock` | `scope_key` | taken over only `WHERE expires_at < now() OR owner = <same owner>`; fencing `token` from a sequence |
| `coverage` | `(source, scope_key, stream)` | upsert; `data_through = GREATEST(new, existing)` never moves backwards, and a failed attempt keeps the previous `last_success_at` (`COALESCE`) |
| `discovery_snapshot` | `id` | append-only: what repository / project listing returned, per run |
| `audit_log` | `id` | append-only: operator actions that change interpretation |

### 2.2 Layer 1 — raw observations

| Table | Key | Write rule |
|---|---|---|
| `raw_payload` | unique `(source, entity_kind, entity_key, content_hash)` | identical content only bumps `observations` and `last_observed_at = GREATEST(…)`; changed content is a new row, so earlier states are kept |

Stored per row: source, entity kind and key, endpoint category, schema version, SHA-256 of the canonical JSON,
first and last observation time, first and last run. Entity kinds written today: `hierarchy` (Graph),
`pull_request` and `pr_detail` (Azure DevOps), `issue` (JIRA). The payload is the client struct, which never
contains titles, descriptions, comment bodies or summaries; every string value is additionally passed through
the redactor before hashing. Commits, QA test cases, scan evidence, SonarQube analyses and feed findings have no
raw row: their normalised tables are the record (the bare clone is the reproducible source for commits).

### 2.3 Layer 2 — normalised entities (`0002_sources.sql`, `0004_…sql`)

"Guard" is the condition that stops an older observation from overwriting a newer one when backfill, sync and
repair touch the same entity.

**Organisation and identity**

| Table | Key | Upsert and guard |
|---|---|---|
| `person` | unique `(tenant_id, object_id)` | update only `WHERE person.observed_at <= EXCLUDED.observed_at` |
| `org_snapshot` | `id` | append-only; one per hierarchy traversal, stamped with the run cutoff, flagged `complete` or not |
| `org_member` | `(snapshot_id, person_id)` | inserted with its snapshot; root at depth 0 |
| `identity` | unique `(source, scope, external_id)` | merge: non-empty names win, `first_seen_at = LEAST`, `last_seen_at = GREATEST` |
| `identity_mapping` | `id` | operator mappings, effective-dated; the open one is closed before a new one is inserted |

**Azure DevOps and Git**

| Table | Key | Upsert and guard |
|---|---|---|
| `repo` | unique `(org, ado_repo_id)` | update only `WHERE repo.observed_at <= EXCLUDED.observed_at` |
| `repo_default_ref` | `(repo_id, effective_from)` | effective-dated history of the default ref, from first observation |
| `contribution_branch` | `id` | effective-dated setting; inferred once or set manually, never re-inferred silently |
| `branch_inference` | `id` | append-only evidence of every inference (target distribution, sample, status) |
| `pull_request` | unique `(repo_id, pr_number)` | update only `WHERE pull_request.observed_at <= EXCLUDED.observed_at` |
| `pr_reviewer` | `(pull_request_id, identity_id)` | replaced with each applied pull-request observation |
| `pr_iteration`, `pr_thread`, `pr_comment` | `(pull_request_id, iteration_id)`, `(pull_request_id, thread_id)`, `(pull_request_id, thread_id, comment_id)` | replaced as one set per pull request, only when `detail_observed_at IS NULL OR detail_observed_at <= new` |
| `repo_git_state` | `repo_id` | last fetch outcome and last fully processed integration-branch tip (column names say `default_ref`) |
| `git_commit` | `(repo_id, sha)` | immutable; a conflict only fills a missing author identity |
| `commit_ref` | `(repo_id, ref, sha)` | re-observed membership clears `removed_at`; reconciliation sets it |
| `commit_stat`, `commit_file_stat` | `(repo_id, sha)`, `(repo_id, sha, path)` | replaced per SHA; measured only when missing or previously `ERROR` |
| `pr_loc`, `pr_file_stat` | `pull_request_id`, `(pull_request_id, path)` | replaced per pull request; re-measured only when missing, `UNAVAILABLE` or `ERROR` |
| `ci_scan` | unique `(source, repo_id, build_id)` | update only `WHERE ci_scan.evidence_status <> 'OK' OR EXCLUDED.evidence_status = 'OK'`: usable evidence is never replaced by a poorer later observation |
| `ci_scan_finding` | `(ci_scan_id, fingerprint, ordinal)` | replaced with its scan |

**JIRA and QA**

| Table | Key | Upsert and guard |
|---|---|---|
| `jira_project` | `(site, project_id)` | upsert; projects missing from a complete listing become `INACCESSIBLE`; `backfill_cutoff` records the covering backfill |
| `jira_project_key`, `jira_issue_key` | `(site, project_id, key)`, `(site, issue_id, key)` | key history; `last_seen_at = GREATEST` |
| `jira_status`, `jira_resolution` | `(site, status_id)`, `(site, resolution_id)` | metadata snapshot, last write wins; a resolution keeps the `first_seen_at` of its first observation |
| `jira_project_status` | `(site, project_id, status_id)` | `ON CONFLICT DO NOTHING`: keeps when a status was first seen in a project |
| `jira_status_config` | unique `(site, project_id, version)` | versioned; a heuristic proposal never replaces an approved mapping |
| `jira_issue` | `(site, issue_id)` | update only `WHERE (source_updated_at, observed_at) <= (EXCLUDED.source_updated_at, EXCLUDED.observed_at)`; a stale observation only adds its scope name to `scopes` |
| `jira_change` | `(site, issue_id, changelog_id, item_seq)` | replaced as one set with an applied issue observation that carries history |
| `jira_option` | `(site, field_id, option_id)` | update only when the value changed and `observed_at <=` the new one |
| `qa_test_case` | `(site, issue_id)` | same `(source_updated_at, observed_at)` guard as issues |
| `qa_test_case_obs` | `(site, issue_id, observed_at)` | a dated row is appended only when the classification-relevant state changed |

**Teams, SonarQube, security feed**

| Table | Key | Upsert and guard |
|---|---|---|
| `team`, `team_scope` | `key`; unique `(team_id, kind, site, external_id, effective_from)` | replaced from the configuration at hand-over and at `recompute` |
| `sonar_project_map` | `(source, project_key, branch, effective_from)` | effective-dated; a changed mapping closes the old row |
| `sonar_analysis` | `(source, project_key, branch, analysis_id)` | update only `WHERE sonar_analysis.observed_at <= EXCLUDED.observed_at` |
| `security_feed` | `(source, scope_key, observed_at)` | one row per feed observation |
| `security_finding` | `(source, finding_id)` | update only `WHERE security_finding.last_observed_at <= EXCLUDED.last_observed_at` |

Stable identifiers throughout: Entra object id within a tenant, Azure DevOps identity and repository GUIDs within
the organisation, pull request number within a repository, JIRA issue, project, status and option ids within
the site, commit SHA within a repository, analysis id within a SonarQube project, finding id within a feed.

### 2.4 Layer 3 — derived facts (`0003_metrics.sql`, `0004_…sql`)

| Table | Key | Content |
|---|---|---|
| `metric_run` | `id`; partial unique index allowing one `PUBLISHED` row | metric version, configuration hash, cutoff, pinned `org_snapshot_id`, root rule, trigger, `input_digest`, `output_digest`, frozen `context` |
| `m_actor` | `(run_id, identity_id)` | classification of every source identity with its `method` |
| `m_commit` | `(run_id, repo_id, sha)` | integration-branch commits (contribution branch, else default ref): author, month, counted or not, filtered line statistics, exclusions |
| `m_pr` | `(run_id, pull_request_id)` | every pull request: report measures (including `revision_by_time`, the feedback events placed on a revision by publication time) and qualifying-PR measures |
| `m_pr_commenter`, `m_pr_review` | `(run_id, pull_request_id, identity_id)` | review rounds per commenter; reviewer participation |
| `m_bug` | `(run_id, site, issue_id)` | one row per bug: state, eligibility, running and elapsed seconds, completeness |
| `m_test_case` | `(run_id, site, issue_id)` | QA case as of the cutoff with its automation class |
| `m_analysis` | `(run_id, repo_id, source, project_key, branch, analysis_id)` | SonarQube analyses mapped to repositories |
| `m_finding` | `(run_id, source, finding_id)` | lifecycle findings from feeds |
| `m_pr_scan` | `(run_id, pull_request_id)` | one Veracode comparison per qualifying pull request, or N/A with the reason |

All `m_*` rows reference their run with `ON DELETE CASCADE`. Bugs, test cases and findings are never keyed by
person. Subtree, month, repository, initiative and team totals are not stored: they are computed from these
facts when the dashboard asks.

## 3. Keeping raw and normalised data consistent

There is no replay queue. A raw row and the normalised rows derived from the same response are written in the
**same transaction**:

| Step | One transaction contains |
|---|---|
| Hierarchy | people, snapshot and members; the raw hierarchy; coverage; completion of the unit |
| Pull-request list page | each pull request's metadata; its raw row; the unit's progress |
| Pull-request detail | iterations, threads and comments of one pull request; its raw row (only when the observation was applied) |
| JIRA page | each issue with its retained history; its raw row (only when applied); the unit's progress |
| Hand-over | coverage of every scope; checkpoint advances; team definitions; completion of the unit |

A unit is marked `COMPLETED` in the transaction that persists its final output, and every such transaction first
checks the unit's lease token (section 4). A crash between writing and acknowledging therefore rolls both back
and the unit is retried; the upsert keys make the retry harmless.

## 4. Stage and unit model

A run (`sync_run`) owns work units (`work_unit`). Each unit has a `kind` (which handler), a `stage` with a
numeric order, a `chain` and a `scope_key`.

| Stage | Order | Unit kinds | Chain |
|---|---:|---|---|
| `discovery` | 10 | `org.snapshot`, `ado.repos`, `jira.discover` | `org`, `ado`, `jira` |
| `pr-metadata` | 20 | `ado.prs` | `ado:repo:<repository id>` |
| `jira-issues` | 20 | `jira.issues`, `jira.reconcile` | `jira:<scope>` |
| `qa-inventory` | 20 | `jira.tests` | `jira:qa` |
| `quality-feeds` | 20 | `sonar.project`, `security.feed` | `sonar:<project>@<branch>`, `security:<feed>` |
| `branch-inference` | 30 | `ado.branch` | `ado:repo:<repository id>` |
| `pr-detail` | 40 | `ado.pr_detail` | `ado:repo:<repository id>` |
| `git-loc` | 50 | `git.sync` | `ado:repo:<repository id>` |
| `ci-scans` | 55 | `ado.ci_scans` | `ado:scans:<repository id>` (own chain: independent of the clone and of the review history) |
| `identities` | 60 | `ado.identities` | barrier |
| `jira-config` | 65 | `jira.status_config` | barrier |
| `validate-handover` | 80 | `handover` | barrier |
| `metrics` | 90 | `metrics` | barrier |

- **Chain.** A unit may start only when every unit of the same chain in a lower stage is `COMPLETED`. One
  repository or one JIRA scope is one chain, so a failure blocks only the rest of that chain. Units of one chain
  in the same stage (for example the creation windows of a JIRA scope) run in parallel.
- **Barrier.** A barrier unit waits until every unit in a lower stage is terminal: completed, failed with its
  attempts exhausted, or pending behind such a failure in its own chain. Barriers summarise the run (identity
  resolution, status proposals, coverage and checkpoints, metrics), so they run even when some scopes failed.
- **Discovery spawns work.** `ado.repos` and `jira.discover` insert the per-scope units in the same transaction
  that completes them. Totals therefore grow during discovery; the progress display says so. A `discover` run
  plans only the `discovery` stage and the barriers below `metrics`; no `quality-feeds` unit.
- **Completion.** `UnitContext.Complete` persists output and marks the unit done in one transaction;
  `UnitContext.Checkpoint` persists intermediate output with resumable progress. Both are fenced by the lease
  token. A handler that returns without completing is treated as a failure.

Run status: `COMPLETED` (everything done), `PARTIAL` (something completed, something failed or left),
`FAILED`, `CANCELLED` (abandoned by the operator, or planning failed: the run is cancelled and its locks are
released so that a half-planned run is never mistaken for a complete one). An interrupted run is stored as
`PARTIAL` so that a backfill or sync can be resumed.

## 5. Publishing derived metrics

`recompute` and the `metrics` stage of a run call the same function (`metrics.Recomputer.Recompute`):

1. Open one `REPEATABLE READ` transaction and take an advisory transaction lock, so only one recompute runs
   at a time and every input is read from one consistent snapshot. No network access is involved.
2. Pin the organisation snapshot for the cutoff and insert a `metric_run` row with status `BUILDING`, the metric
   version (`ee-metrics-1.0.0` at the time of writing), the hash of the metric-relevant configuration and the
   trigger (`recompute`, `run:<id>` or `demo`).
3. Write the facts: actors, commits, pull requests, bugs, test cases, analyses and findings, PR scans, context.
4. Compute `output_digest`, an MD5 per fact table over its rows in key order (identical inputs, configuration
   and cutoff give an identical digest), and `input_digest`, a fingerprint of the normalised inputs (row counts
   and latest observation per table), so two runs can be told apart by "did the inputs change" as well.
5. Flip the pointer: the previous `PUBLISHED` run becomes `SUPERSEDED` and the new one `PUBLISHED`, in the same
   transaction. The partial unique index guarantees at most one published run.
6. Prune: superseded runs beyond `metrics.keep_published_runs` (default 5) are deleted; their facts cascade.

Readers never see a half-built run: the transaction commits everything or nothing. The dashboard caches the
published run in memory and reloads it when the published id changes.

The `metrics` stage chooses its cutoff so that the published cutoff never moves backwards: it uses the run's
cutoff, except that a run older than the published cutoff (a resumed old run) and a run that does not advance
checkpoints (explicit window, probe) recompute at the already published cutoff. Only an explicit
`scraper recompute --cutoff` can publish an earlier one.

## 6. Concurrency model

| Level | Bound | Setting |
|---|---|---|
| Work units in flight | worker pool; units are claimed with `FOR UPDATE SKIP LOCKED` | `collection.workers` (default 4) |
| Pull requests inside one `ado.pr_detail` unit | bounded group | `collection.detail_workers` (default 4) |
| HTTP requests per service | semaphore plus request spacing | `ado.max_concurrent` 4 and `ado.rate_per_second` 6; `jira.max_concurrent` 3 and `jira.rate_per_second` 4; Graph fixed at 4 and 8/s; SonarQube fixed at 2 and 4/s |
| Git work (clone, fetch, diff) per repository | slots; a `git.sync` unit waits for one | `git.max_concurrent` (default 2) |
| Graph traversal | 4 workers per hierarchy level, merged in sorted order | fixed |
| Database connections | pool raised to 12 when the driver default or the URL gives fewer than 8 | `pool_max_conns` in the database URL |

Each service has its own client, so a throttled source does not slow the others; all clients share one HTTP
transport with keep-alive connections. Pacing is adaptive: a throttle signal (HTTP 429, or any `Retry-After` /
`X-RateLimit-Delay` header) doubles the spacing between requests (up to 30 s) and holds all workers of that
service until the requested time; each success shrinks the spacing by 10 % back towards the configured rate.
Transient failures are retried with jittered exponential backoff; see
[`collection-and-recovery.md`](collection-and-recovery.md#7-failure-handling).

Run-level exclusivity is per source (`scope_lock`), so a JIRA-only sync can run beside an Azure DevOps backfill
while two runs over the same source cannot overlap.

## 7. What is deliberately not stored

| Not stored | Kept instead |
|---|---|
| Pull-request titles, descriptions, merge messages | ids, status, refs, commit ids, timestamps, merge strategy |
| Comment bodies | comment id, parent, author identity, type, timestamps, deleted flag, content length |
| JIRA summaries, descriptions, comments, unrelated fields | ids, key history, type, status, resolution, priority, labels, modules, assignee id, and changelog items of the fields metrics need |
| Commit messages | SHA, tree, parents, author and committer name, e-mail and time |
| File contents or diffs | per-file path, change type, added and removed line counts, binary flag |
| Finding text, file and line of CI scan findings | fingerprint, ordinal, severity, CWE id |
| The secret of a secret finding | finding id, repository, severity, status, dates; metadata keys that could hold the secret are dropped |
| Scan upload packages | never downloaded |
| Credentials of any kind | names of environment variables only |
| Unrelated directory profile data | display name, job title, e-mail, UPN, user type, account-enabled flag, manager edge |

The bare clones under `git.data_dir` do contain full repository history; they are local working material, not
part of the database. What cannot be recomputed because of this minimisation: anything that needs comment text
or issue text (for example a later semantic classification of review comments). Everything the current metric
version needs is retained. See [`security.md`](security.md#4-data-minimisation).
