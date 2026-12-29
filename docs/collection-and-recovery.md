# Collection and recovery

How data is collected, what a checkpoint means, what happens when something fails or is interrupted, and how to
inspect, resume, repair and abandon work. All run modes use the same handlers (`internal/collect`) on the same
engine (`internal/orchestrator`); they differ only in what is planned. Schema and stage model:
[`architecture.md`](architecture.md).

## 1. Run modes

| Command | Stored mode | What it plans | Moves checkpoints |
|---|---|---|---|
| `scraper discover` | `discover` | Hierarchy snapshot, repository listing, JIRA project/status/resolution/field metadata, status-mapping proposals. No pull-request, commit or issue history, no SonarQube or feed units, no metrics. | no |
| `scraper backfill` | `backfill` | Everything from inception up to the cutoff, for every scope. Refused while an earlier backfill is unfinished. | yes, per completed scope |
| `scraper backfill --resume` | `backfill` | The newest unfinished backfill, with its original cutoff. | yes |
| `scraper sync` | `sync` | Per scope: an incremental window if the scope has a checkpoint, otherwise that scope's own inception backfill. `sync --resume` continues the newest unfinished sync. | yes, per completed scope |
| `scraper backfill --from D --to D` | `repair` | The explicit window only (section 10). | **never** |
| `scraper probe` | `repair`, in the separate database `<db>_probe` | The last `--days` days of the seed repository, a hierarchy capped at `--max-people`, scans of `--scan-days` days. The clone directory is the real one, so the seed clone is reused later. | never |
| `scraper backfill --plan`, `sync --plan` | — | Dry run: a handful of read-only discovery requests, an estimate per source, warnings about held locks. Nothing is written. | no |

Every mode except `discover` ends with the `metrics` stage. A backfill or sync publishes metrics for its own
cutoff — unless a newer cutoff is already published (a resumed old run), which is then kept. A run that does
not advance checkpoints (explicit window, probe) recomputes at the already published cutoff: it re-read old
data, it did not bring the sources up to now. (With nothing published yet, as in a fresh probe database, the
run's own cutoff is used.) The published cutoff therefore never moves backwards.

`--source` restricts a run to some sources; an explicitly requested source that cannot be collected is an
error. In a run over all sources an unavailable source is skipped with a warning and published as coverage
`UNAVAILABLE`; if that source is *configured* (Azure DevOps, JIRA, Graph, or SonarQube when enabled) but lacks,
for example, its credential, the run prints `skipped <source>: <reason>` and exits with status **2** even when
every planned unit succeeded. `discover` and `probe` are exempt from this rule.

A `sync` on a database without checkpoints performs inception backfills for every scope. Use `backfill` for
the first run anyway: only `backfill` is protected against starting a second one by mistake.

## 2. The fixed cutoff

The cutoff is the UTC start time of the run, truncated to the second. It is stored in `sync_run.cutoff`,
reused unchanged by `--resume`, and applied everywhere:

- pull requests and issues created at or after the cutoff are left for the next run; scan runs that finished
  after it and SonarQube analyses dated after it are ignored;
- hierarchy snapshots and QA inventory observations are stamped with the cutoff, because Graph and JIRA offer no
  "as of" view: the snapshot taken by the run with cutoff C is the state as of C;
- a completed scope's checkpoint is set to the cutoff, and a backfill or sync computes its metric run for it.

Remote systems return current state, not state as of the cutoff. A pull request or issue changed while a
long backfill is running is stored as observed; the next sync (overlap) or reconciliation corrects it.

## 3. Work units

A unit is the smallest durable, retryable piece of work. Its identity is `(run, kind, scope_key)`.

| Source | Unit | Granularity (`scope_key`) | Durable steps inside the unit |
|---|---|---|---|
| Graph | `org.snapshot` | one per run | whole snapshot in one transaction |
| Azure DevOps | `ado.repos` | one per run | whole listing; spawns the per-repository chain |
| | `ado.prs` | repository | one transaction per list page |
| | `ado.branch` | repository | one |
| | `ado.pr_detail` | repository | one transaction per pull request; progress saved every 25 |
| | `git.sync` | repository | commit batches, statistics in batches of 200 commits / 100 pull requests |
| | `ado.ci_scans` | repository | one transaction per build |
| | `ado.identities` | one per run (barrier) | batches of 500 identities |
| JIRA | `jira.discover` | one per run | metadata; spawns the per-scope units |
| | `jira.issues` (backfill) | bug scope × creation window: `<scope>:created:<date>`; `<scope>:all` for an empty scope | one transaction per search page (issues + changelogs) |
| | `jira.issues` (sync) | bug scope: `<scope>:updated`; `<scope>:project:<id>` for a newly visible project | same |
| | `jira.issues` (repair) | `<scope>:repair` | same |
| | `jira.reconcile` | scope: `<scope>:reconcile` | per issue / per batch of 50 |
| | `jira.tests` | QA scope `qa`, same windowing as bugs | one transaction per search page |
| | `jira.status_config` | one per run (barrier) | one |
| SonarQube | `sonar.project` | `<project key>@<branch>` | one |
| Security feed | `security.feed` | feed `source` | one |
| all | `handover`, `metrics` | one per run (barriers) | one |

Creation windows are `collection.jira_window_days` long (default 31), starting at the first day of the month
in which the scope's oldest issue was created and ending at the cutoff. Every window search is ordered
`created ASC, key ASC` so that paging is stable; a trailing `ORDER BY` in a configured search is removed
first. A repository that is disabled gets no units (coverage `INACCESSIBLE`); an empty repository (no default
branch) gets no `git.sync` or `ado.ci_scans` (commit coverage `EMPTY`). At most `git.max_concurrent` (default
2) `git.sync` units clone, fetch and diff at the same time; the others wait for a slot. `ado.ci_scans` runs in
its own chain (`ado:scans:<repository id>`): it reads the pipeline API only, so a clone or a review history
that keeps failing does not stop scan evidence from being collected before the pull-request runs expire.

**Clones.** Git cannot resume an interrupted fetch: a retry downloads everything again. A fetch is therefore
stopped only when it shows no progress for `git.fetch_stall_minutes` (default 10), under an overall cap of
`git.fetch_timeout_minutes` (default 360); a fixed limit shorter than the download time of the largest
repository would fail it forever. Before each fetch, temporary packs left by unfinished fetches and untouched for
30 minutes are deleted. Clones keep their refs in a reftable (git 2.46 or later; older clones are converted on
their next fetch), because branch names that differ only in case (`Test` and `test/x`) collide as loose ref
files on a case-insensitive file system such as macOS.

Re-running a step is safe: every write is an upsert on a stable key with a stale-observation guard, and
`ado.pr_detail` skips pull requests it already fetched in this run. A JIRA search cursor does not survive a
restart; if it expires the unit fails and its bounded window is replayed from the start.

## 4. Incremental windows

Each scope has its own high-water mark in `checkpoint (source, scope_key, stream)`. A sync covers
`[last successful cutoff − overlap, this run's cutoff)`; `collection.overlap_hours` defaults to 24.

| Stream | Scope | Incremental rule |
|---|---|---|
| Pull requests (`pull-requests`) | `repo:<repository id>` | Three listings, all targets and statuses: closed since `high_water − overlap`; created within the last `pr_refetch_days` (default 90); every active pull request. All listed pull requests get their review history re-fetched. Azure DevOps has no "updated since" filter. |
| Commits (`commits`) | `repo:<repository id>` | Not time-based: `repo_git_state.default_tip_sha` is the last fully processed tip. If it is an ancestor of the new tip only new commits are read; otherwise everything is re-enumerated and reachability reconciled (section 6). Has coverage but no checkpoint row of its own. |
| CI scans (`ci-scans`) | `repo:<repository id>` | Runs of the last `security.veracode_ci.lookback_days` (default 35) before the cutoff; builds already stored with usable evidence are skipped. |
| Bugs (`issues`) | scope name, e.g. `site-bugs`, `project-<id>` | JQL `updated >= high_water − overlap AND updated < cutoff`, plus the full changelog of every returned issue. |
| QA cases (`test-cases`) | `qa` | Same `updated` window. |
| Hierarchy, repository list, JIRA projects | — | Full snapshot on every run; no checkpoint. |
| SonarQube analyses, feed files | — | Complete history / whole file on every run (upserts). |

**JQL precision and time zone.** JQL date literals have minute precision and are interpreted in the time zone of
the authenticated account (the probe account uses `America/New_York`). The scraper reads that zone once per
run, renders both bounds in it, truncates the lower bound to the minute and pushes the upper bound one minute
later, so consecutive windows overlap slightly and never leave a gap. Stored instants are UTC. An account time
zone this machine does not know fails the JIRA units with a clear message.

## 5. Checkpoints and hand-over

The `handover` unit runs after every collection unit is terminal. For each scope (one repository, one JIRA
scope) it publishes coverage and, in the same transaction, decides about the checkpoint:

- **Only after complete success.** A JIRA scope's checkpoint moves only when *every* unit of its chain
  completed. A repository's pull-request checkpoint depends on its listing, branch-inference and review-history
  units only: a clone or scan unit that keeps failing is reported in the `commits` / `ci-scans` coverage and
  retried, but does not force a full re-listing of every pull request on each sync.
- **To the run cutoff.** Never the time of an attempt, never the newest timestamp seen in the data.
- **Only forward.** `high_water = GREATEST(existing, cutoff)`.
- **Backfill hand-over at the original cutoff.** A scope's first completed backfill creates its checkpoint with
  `high_water = backfill_cutoff =` the cutoff the backfill *started* with, not its finish time, even after
  several resumes. The first sync therefore covers `backfill cutoff − overlap` onward.
- **Sync never creates a mark for a scope it did not fully backfill.** Without a checkpoint row a scope is
  planned as an inception backfill, and the row is created when that completes.
- **Fenced.** The update first verifies that this run still holds the source's run lock (section 9).
- **Repair windows, discovery and probes never move a checkpoint** (`Run.AdvancesCheckpoints`).

A scope that failed keeps its previous checkpoint and is reported `FAILED` or `PARTIAL` in coverage — never as
empty — while other scopes advance. The next sync retries it from its last successful cutoff. In coverage,
`data_through` and `last_success_at` of the pull-request and JIRA streams are refreshed only by a run that
advances checkpoints, and `data_through` never moves backwards; a repair window does not make a scope look
fresher than it is. The commit stream is refreshed only when the `git.sync` unit of that repository completed
in the run (a fetch always brings every ref, whatever the run mode); when it failed or did not run, the stream
is `PARTIAL` with "clone not refreshed in this run" and keeps its previous `data_through`.

**Retired checkpoints.** A completed repository or JIRA discovery marks the checkpoint of every scope that is
no longer collected (repository deleted, disabled, no longer listed or excluded by configuration; JIRA search
no longer configured or no longer visible) with `retired_at` and a reason. The row and its high-water mark are
kept, so a scope that returns continues from where it stopped and becomes live again; a retired checkpoint is
only left out of the `/healthz` freshness judgement. A probe writes to its own database, so it cannot retire a
checkpoint of the operator database.

## 6. New scopes, late updates and reconciliation

**New scopes.** Repositories and JIRA scope are rediscovered on every run.

- A repository without a checkpoint (new, or never completely backfilled) gets a full listing of all its pull
  requests, and its clone is created if it does not exist yet, even during a weekly sync. It is never
  initialised at the current weekly checkpoint.
- A configured JIRA scope without a checkpoint is backfilled by creation windows from its oldest issue.
- A JIRA project that became visible (new project id, or one that was `INACCESSIBLE`) is already matched by a
  site-wide search, but its old issues were not "updated" recently. The sync adds a unit
  `<scope>:project:<id>` that collects all of its bugs without a time bound and then records
  `jira_project.backfill_cutoff`.
- A seed issue or additional project key that no longer exists or is no longer visible is reported as an
  `INACCESSIBLE` scope in coverage (`seed:<KEY>`, `project:<KEY>`); the other scopes are collected as usual.

**Pull requests changed late.** A comment or vote on an old pull request cannot be found by timestamp.

| Mechanism | When | Effect |
|---|---|---|
| Rolling re-fetch | every sync | review history of all pull requests created in the last `pr_refetch_days`, closed since the checkpoint, or active |
| Reconciliation | automatically when the scope's `last_reconciled_at` is older than `collection.reconcile_every_days` (default 28), or `scraper sync --reconcile` | complete re-listing of every pull request; review history re-fetched only where status, close time, merge/source commit or a reviewer's vote changed, where history is not complete, or inside the rolling window |
| Deep reconciliation | `scraper sync --reconcile-deep` | complete re-listing and review history of **every** pull request |

Limitation: a comment added to a completed pull request older than the rolling window, without any change to
its metadata or votes, is picked up only by a deep reconciliation. Metrics are recomputed from stored facts at the end of
the run, so late reviews land in the correct opening-month cohort.

**JIRA reconciliation** (`jira.reconcile`, same cadence or `--reconcile`) lists the complete id inventory of a
scope and compares it with what is stored:

- stored but no longer returned → the issue is re-read. HTTP 404 means *deleted or no longer accessible* (JIRA
  does not distinguish them): the issue leaves every scope, `in_scope` becomes false and it stops counting.
  Still visible means it left *this* search: the fresh state is stored and the issue is removed from this scope
  only. It stays in scope, and keeps counting, while another scope (for example the site-wide search) still
  returns it; otherwise `in_scope` becomes false with a note such as `issue type changed to …`. The row and
  its history always stay. QA cases are marked out of scope with a dated observation.
- returned but not stored (late arrivals, indexing delays) → fetched in batches of 50 through the normal path.
- if the listing itself fails, nothing is changed: a partial listing is never read as a complete inventory.

An inception backfill by creation windows counts as a reconciliation.

**Git reachability.** `git fetch --prune --force` updates the bare clone. If the previously processed tip is no
longer an ancestor of the integration branch (force-push), or the integration branch changed (a new or overridden
contribution branch, or a new default ref where none is known), all commits reachable from the new tip are
enumerated and memberships that are no longer reachable get `commit_ref.removed_at`; they stop
counting. The clone is never garbage-collected, so such commits stay available for pull-request diffs. Line
statistics are computed once per commit; `UNAVAILABLE` pull-request diffs are retried on later runs because a
later fetch may bring the commits.

## 7. Failure handling

| Layer | Behaviour |
|---|---|
| HTTP request | Up to 5 retries for network errors and HTTP 408, 429, 500, 502, 503, 504, with jittered exponential backoff from 0.5 s, capped at 2 min; `Retry-After` and `X-RateLimit-Delay` are honoured. Not retried: every other 4xx (including 401/403), redirects, responses over the size limit, hosts outside the allowlist, missing credentials. |
| Work unit | A failed unit is retried after 5 s, 10 s, 20 s … (cap 5 min) up to `collection.max_attempts` (default 5). **Permanent** errors exhaust the attempts at once: HTTP 400, 401, 403, 405, 422, missing credential, refused host or redirect, invalid Git remote or argument, unreadable hierarchy root, invalid configuration. An expired JIRA cursor is not permanent. |
| Scope | A chain stops at its first exhausted unit; all other chains continue. |
| Barriers | `identities`, `jira-config`, `validate-handover` and `metrics` run once everything below is terminal, so coverage and metrics are published for what succeeded. |
| Run | `COMPLETED` → exit 0, or exit **2** when a configured source was skipped (section 1). Some units completed and some failed or did not run → `PARTIAL`, exit **2**. Nothing completed, or the engine itself failed (for example the run lock was lost) → `FAILED`, exit 1. If planning fails the run is marked `CANCELLED` and its locks are released at once. |

Not-found answers are data, not failures: a pull request whose history the API no longer serves is stored with
`detail_status = UNAVAILABLE`, expired scan artifacts as evidence status `EXPIRED`, a missing commit as LOC
`UNAVAILABLE`. Unknown is never stored as zero.

The summary printed at the end lists each failed unit with its sanitised error; `scraper status` shows the same
later. A partial `sync` needs no special action: the failed scopes are retried from their checkpoints by the
next sync. A partial `backfill` must be finished with `--resume` (or abandoned) before another backfill starts.

## 8. Interruption and resume

On SIGINT (Ctrl-C) or SIGTERM the engine stops admitting units. Units in flight get 20 seconds to finish;
after that their contexts are cancelled, uncommitted work rolls back and they return to `PENDING` without
losing an attempt. Progress that was checkpointed stays. The run is stored as `PARTIAL`, its locks are
released and the exit status is **3**. The summary says how to go on: `--resume` for a backfill or sync, "run
the same command again" for an explicit window, a discovery or a probe.

```sh
./bin/scraper backfill --resume     # newest unfinished backfill, ORIGINAL cutoff
./bin/scraper sync --resume         # same for a sync; or simply start a new sync
```

Resume takes the run's locks again, skips completed units, gives every unfinished unit (failed, or pending after
failed attempts) a fresh set of attempts and
re-arms completed barrier units whenever anything below them is redone, lower barriers included. If newer
metrics were published in the meantime, the resumed run recomputes at that newer cutoff instead of superseding
it with its own older one. `--resume` cannot be combined with `--from/--to`: an interrupted repair or probe is
not resumed — run the same command again, which is idempotent.

After a crash or `kill -9` nothing was cleaned up: the run still says `RUNNING` and its locks and unit leases
are alive until they expire (`collection.lease_seconds`, default 300). Then `--resume` works as above; units
that were in flight are reclaimed when their lease expires.

## 9. Leases, fencing and run locks

**Unit leases.** Claiming a unit increments its `lease_token` and sets `lease_expires_at`; a heartbeat extends
it every third of the lease. A unit whose lease expired (worker gone) can be claimed again if it has attempts
left, otherwise it is failed with `lease expired (worker lost) and attempts exhausted`. Every durable step
begins with `SELECT … WHERE id = … AND lease_token = … AND status = 'RUNNING' FOR UPDATE`; a worker that lost
its lease gets `lease lost`, its transaction is rolled back and it can never mark the unit done. Claims use
`FOR UPDATE SKIP LOCKED`.

**Run locks.** A run holds one row in `scope_lock` per selected source (`source:graph`, `source:ado`,
`source:jira`, `source:sonar`, `source:security`; all five when `--source` is not given), acquired all-or-none
in the transaction that creates the run. Each has a fencing token and expires after the lease time unless the
run's heartbeat renews it. A second run over the same source fails immediately:

```
orchestrator: scope locked by another run: source:ado is held by run 12 (owner host:pid:…) until 2026-…Z; …
```

If a run loses a lock it aborts (`run lock lost (fenced)`) and checkpoint writes are refused. Locks are released
when a run ends, also after an interruption.

```sh
./bin/scraper unlock            # deletes locks that have already expired
./bin/scraper unlock --force    # deletes ALL locks: only when no scraper process is running anywhere
```

Both are recorded in `audit_log` (`locks.release`). After a crash, waiting `lease_seconds` is enough.

## 10. Inspecting, repairing, abandoning

`scraper status` prints the last eight runs with unit counts, the stages of the latest run, up to 15 failed
units with their errors, the number and range of checkpoints, the published metric run and the coverage summary
frozen with it. For more, query the database (`psql "postgresql://127.0.0.1:5432/engineering_excellence"`):

```sql
-- runs
SELECT id, mode, status, cutoff, window_from, window_to, sources, reconcile, started_at, finished_at, error
FROM sync_run ORDER BY id DESC LIMIT 10;

-- units of run 12 by stage and status
SELECT stage, status, count(*) FROM work_unit WHERE run_id = 12
GROUP BY stage, status ORDER BY min(stage_order), status;

-- what is not done in run 12, and why
SELECT id, kind, scope_key, status, attempts, max_attempts, retry_at, lease_expires_at, error
FROM work_unit WHERE run_id = 12 AND status <> 'COMPLETED' ORDER BY stage_order, id;

-- checkpoints, with repository names
SELECT c.source, COALESCE(r.name, c.scope_key) AS scope, c.stream, c.high_water, c.backfill_cutoff, c.last_reconciled_at
FROM checkpoint c LEFT JOIN repo r ON c.scope_key = 'repo:' || r.ado_repo_id ORDER BY 1, 2, 3;

-- live coverage rows that need attention
SELECT source, stream, label, status, detail, data_through, last_success_at, gaps
FROM coverage WHERE status NOT IN ('OK', 'EMPTY') OR gaps > 0 ORDER BY 1, 2, 3;

-- run locks
SELECT scope_key, run_id, owner, acquired_at, expires_at FROM scope_lock;
```

**Repair a window.** Re-collect an explicit period without touching any checkpoint:

```sh
./bin/scraper backfill --from 2026-10-01 --to 2026-10-15 --source jira
./bin/scraper backfill --from 2026-10-01T00:00:00Z --to 2026-10-08T00:00:00Z --source ado
```

`--from` must be before `--to`; either may be given alone. In a repair run: pull requests *created or closed*
in the window are listed and their review history re-fetched; JIRA issues *updated* in the window are
re-collected with full history; scan runs of the window are read; the Git unit fetches and processes whatever is
missing (it is not window-bound); the hierarchy is snapshotted if `graph` is among the sources. At the end
metrics are recomputed at the already published cutoff (the repair does not move it), and the coverage
`data_through` of the repaired scopes is left as it was. The run takes the same run locks as any other.

**Abandon a run.** To give up an unfinished run, for instance a backfill started with the wrong configuration:

```sh
./bin/scraper status              # find the run id
./bin/scraper runs abandon 12
```

The run becomes `CANCELLED`. Collected data is kept and checkpoints are unchanged; the action is audited
(`run.abandon`). It is refused while the run still holds live locks, because a process appears to be working
on it. A new `scraper backfill` then starts from scratch with a new cutoff; stored entities are simply updated.

## 11. Progress display

While a run executes, a reporter prints the state read from the database: it shows **committed** work, never
queued work, so it is correct after a restart. Layout (values are illustrative):

```
run 12 (backfill) cutoff 2026-11-29T05:00:00Z | elapsed 1h02m10s | 3.4 units/min
  discovery        done        3/3 | 212 records | last checkpoint 05:00:41Z
  pr-metadata      running     61/169 (denominator grew +169) | 18230 records | failed 0, retrying 1 | last checkpoint 06:01:55Z
```

| Element | Meaning |
|---|---|
| `x/y` | completed units / known units of the stage |
| `(denominator grew +n)` | the total increased since the previous refresh: discovery planned more units |
| `(planning: totals not known yet)` | no unit exists yet |
| stage state | `waiting`, `running`, `in progress`, `done`, `failed`, `empty` |
| `n records` | sum of the item counters reported by the stage's units (repositories, pull requests, issues, commits …) |
| `failed a, retrying b` | units with attempts exhausted / units waiting for a retry |
| `last checkpoint` | time the stage last completed a unit |
| `units/min` | throughput of this process only; work committed before it started is not counted |

In a terminal the block is redrawn every 2 seconds. When standard output is not a terminal (scheduler, pipe)
plain lines are appended every 30 seconds. `--quiet` switches the display off; the final summary is still
printed. Logs go to standard error (`--log-format json` for structured logs). Neither contains secret values.
