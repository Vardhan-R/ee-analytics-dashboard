# Operations runbook

Day-to-day operation, the manual interpretation steps, backup, upgrade, tuning and troubleshooting. Recovery
mechanics (resume, locks, repair windows) are in [`collection-and-recovery.md`](collection-and-recovery.md);
access control and retention in [`security.md`](security.md). Commands assume the project directory and a shell
that has the credentials loaded (README, "Credentials and environment").

## 1. First run checklist

1. `make build`, `cp -n config.example.yaml config.yaml`, review the file. Placeholders in `<angle brackets>`
   disable their feature; open inputs are listed in [`decisions-and-blockers.md`](decisions-and-blockers.md).
2. `./bin/scraper doctor` — no `FAIL` line. `WARN` lines for SonarQube, the security feed and the Azure CLI
   token are expected today.
3. `./bin/scraper bootstrap` — creates the database when absent, applies migrations.
4. `./bin/scraper discover` — hierarchy, repositories and JIRA projects, no history. Check `scraper status`.
5. `./bin/scraper probe --days 14` — bounded live run into `<db>_probe`; inspect it with the two commands it
   prints. It leaves the operator database untouched.
6. `./bin/scraper backfill --plan` — read the scope and the estimates (requests, bytes to clone).
7. **Approval to start the full backfill** (blocker 9). Then `./bin/scraper backfill`; it can be interrupted with
   Ctrl-C and continued with `./bin/scraper backfill --resume` as often as needed.
8. `./bin/scraper branch list` — review repositories whose inference is `TIE`, `SMALL_SAMPLE` or `EMPTY` (section 6).
9. Approve JIRA status mappings (section 5), review identities (`scraper identity list`), then
   `./bin/scraper recompute`.
10. `./bin/scraper serve` and open `http://127.0.0.1:8787`.

## 2. Weekly sync

```sh
./bin/scraper sync --plan      # optional: what would be fetched
./bin/scraper sync             # all sources; publishes a metric run for the run's cutoff at the end
echo $?                        # 0 ok · 1 error · 2 partial (scopes failed or a configured source was skipped) · 3 interrupted
./bin/scraper status
```

- A scope that failed keeps its checkpoint and is retried by the next sync; nothing has to be cleaned up.
- A configured source that cannot be collected (typically a credential missing in a scheduled job) is printed as
  `skipped <source>: <reason>` and turns the exit status into 2 even when every planned unit succeeded.
- `./bin/scraper sync --source jira` refreshes one source (others: `graph`, `ado`, `sonar`, `security`).
- Full inventories are reconciled automatically every `collection.reconcile_every_days` (28). On demand:
  `sync --reconcile`; `sync --reconcile-deep` also re-reads the review history of every pull request.
- Azure Pipelines keeps pull-request runs about 30 days (`api-findings.md`), so scan evidence that is not
  collected within that time is lost: avoid gaps of more than about four weeks between syncs.

## 3. Scheduler examples (not installed)

Nothing in this project installs or enables a recurring job. The files in `scripts/schedule/` are examples;
**enabling any of them needs operator approval** (blocker 9), and replacing their placeholders.

| File | For | Secrets | Exit status |
|---|---|---|---|
| `com.example.ee-analytics.sync.plist` | launchd user agent on the operator's Mac, Mondays 02:15 local time | via `scripts/run-with-env.zsh` (sources `~/.zshrc`; own workstation only) | a non-zero status is written to the error log and returned to launchd |
| `crontab.example` | cron on an approved host, Mondays 02:15 host time | same launcher, or a wrapper fed by the secret store | a non-zero status appends a line to the log |
| `azure-pipelines.sync.yml` | Azure Pipelines schedule (UTC) on a self-hosted agent | variable group linked to Key Vault, mapped into the step's environment | 2 → warning and "succeeded with issues"; 1 and 3 → failed job |

All three call `scraper sync --quiet` and check its exit status. Unattended runs need the Graph application
identity; the Azure CLI token only works while an interactive `az login` is valid. A scheduled agent also needs
a persistent `git.data_dir` and network access to the database.

## 4. Monitoring

**`GET /healthz`** — no authentication, no metric values.

| HTTP | Body | Meaning |
|---:|---|---|
| 200 | `{"status":"ok","metric_run":N,"cutoff":"…","data_through":"…","age_hours":H,"published_at":"…"}` | metrics are published and every scope was refreshed within 9 days |
| 503 | `{"status":"stale",…,"detail":"at least one source scope has not been refreshed within the weekly schedule"}` | the scope that is furthest behind is more than 9 days old |
| 503 | `{"status":"no-data","detail":"no published metric run"}` | nothing published yet, or the database is unreachable |

Freshness is judged on the sources, not on the metrics: `data_through` is the **oldest** incremental checkpoint
(`min(high_water)`) and `age_hours` is measured from it, so recomputing or repairing an old window does not
make stale data look fresh. Without any live checkpoint (demo, probe database) the metric cutoff is used. One
scope that keeps failing turns the endpoint stale.

A scope that is no longer collected does not: when repository or JIRA discovery completes, the checkpoint of a
repository that is deleted, disabled, no longer listed or excluded by the configuration, and of a JIRA search
that is no longer configured or no longer visible, is marked **retired** (`checkpoint.retired_at`,
`retired_reason`, migration `0005`). A retired checkpoint keeps its row and its high-water mark and is left out
of the health judgement; `scraper status` counts it separately. When the scope is collected again the next sync
continues from the old mark and the marker is cleared. Discovery must succeed for this to happen: while
discovery fails nothing is retired, and old marks keep counting. The endpoint exists only while `scraper serve`
runs.
`SELECT source, scope_key, stream, high_water, retired_at, retired_reason FROM checkpoint ORDER BY high_water LIMIT 5;`

**Exit status** of `sync`/`backfill`: alert on anything but 0; treat 2 as "data partly stale or a source
skipped", 1 and 3 as "no refresh happened or it did not finish".

**`scraper status`** — runs with unit counts, stage progress and failed units of the latest run, checkpoints,
the published run and its coverage summary by source and stream: `SCOPES`, `OK` (includes verified-empty
scopes), `PARTIAL`, `FAILED` (includes inaccessible), `UNAVAILABLE`, `DATA THROUGH` (the oldest), `SAMPLE`, `GAPS`.

**Coverage table** — one row per source, scope and stream: status (`OK`, `PARTIAL`, `FAILED`, `INACCESSIBLE`,
`EMPTY`, `UNAVAILABLE`, `PENDING`), detail, `data_through`, `last_success_at`, `last_attempt_at`, sample size,
gaps. The dashboard and `scraper status` show the copy frozen into the published metric run; query the live
table with the SQL in [`collection-and-recovery.md`](collection-and-recovery.md#10-inspecting-repairing-abandoning).

**Statistics printed after each run** (standard output, after the summary):

```
run 14 (sync) finished: COMPLETED — units completed 512, failed 0, not run 0
  api     ado    requests=… retries=… throttled=… failed=… avg-latency=… received=… MiB
  api     jira   requests=… retries=… throttled=… failed=… avg-latency=… received=… MiB
  db      statements=… total=… avg=…
```

`retries` counts repeated attempts, `throttled` 429 answers and `Retry-After` hints, `failed` requests that
finally failed. Only services that were called are listed; `skipped <source>: …` lines follow when a
configured source was left out.

**Alert on:** a non-zero exit status; `/healthz` 503; coverage rows that are `FAILED`, `PARTIAL` or
`INACCESSIBLE`, or whose `last_success_at` stops advancing; `throttled` or `retries` rising from run to run; an
unfinished backfill or run locks reported by `scraper doctor`; an approaching expiry of the PAT or JIRA token.

## 5. JIRA status mapping

Bug durations need, per project, the statuses in which the timer **pauses**, the **terminal** statuses, and the
terminal statuses and resolutions that are **excluded** from averages (Duplicate, Not a Bug, Cancelled …).
Workflows differ per project and are never assumed. Until a project's mapping is approved every bug duration of
that project is *incomplete* (counts and flows still work).

```sh
./bin/scraper jira statuses                      # projects, bug counts, mapping state: NONE, PROPOSED, APPROVED
./bin/scraper jira statuses --project PNT        # every status seen in the project, with the current proposal
```

The second command lists status id, name, category, where it was seen, how many bugs are in it now, and whether
the proposal marks it as pausing, terminal or excluded; then the resolutions; then two ready-made commands.
The proposal is a heuristic starting point: category *done* means terminal and pausing; names such as QA,
Review, UAT, Ready for…, Deploy also pause; names such as Duplicate, Cancel, Won't Fix/Do, Not a Bug, Declined,
Invalid, Cannot Reproduce are excluded. Review it against the real workflow.

```sh
./bin/scraper jira approve --project PNT                                   # approve the mapping as shown
./bin/scraper jira approve --project PNT --pausing 10534,10612,10036,10019 \
    --terminal 10036,10019 --excluded-status 10019 --excluded-resolution 10002,10001
./bin/scraper recompute                                                    # apply it to the published metrics
```

- A list that is not given keeps its current value; a flag given with an empty value clears that list. With
  no proposal yet, pass at least `--pausing` and `--terminal`.
- Contradictions are rejected: every terminal status must also pause the timer, every excluded status must be
  terminal.
- A changed mapping becomes a new version, supersedes the previous one and is written to `audit_log`
  (`jira_status_config.approved`, with the operating-system user).
- A status first seen in the project, or a resolution first seen on the site, **after** the approval is
  unclassified: affected bugs become incomplete (`unclassified status <id>`, or `unclassified resolution <id>`
  for resolved bugs) until you inspect and approve again. Approving **unchanged** values is a re-approval: it
  refreshes the approval time (audited as `jira_status_config.reapproved`), so everything seen so far counts
  as classified as shown.
- Alternative: list the mapping under `jira.status_config` in the configuration; the `jira-config` stage
  applies it as approved. An approval made with `scraper jira approve` is newer and wins: the file no longer
  changes that project.
- `recompute` is explicit: nothing changes on the dashboard until it has run (the next sync also publishes).

## 6. Contribution-branch overrides

The contribution branch of a repository is inferred **once**, from the most frequent target of its completed
pull requests, and then persisted. A weekly sync never re-infers it; a later backfill or reconciliation only
records the fresh target distribution as evidence.

`./bin/scraper branch list` shows, per repository: state, default ref, contribution branch (with effective
dates), origin (`inferred` or `manual`), inference status (`OK`, `TIE`, `SMALL_SAMPLE`, `EMPTY`), sample size
and the target distribution.

```sh
# replace the setting for the whole history
./bin/scraper branch set --repo zdc-ops-ui --ref refs/heads/main --reason "team confirmed main is the integration branch"
# change it from a date on; earlier pull requests keep the previous branch
./bin/scraper branch set --repo zdc-ops-ui --ref refs/heads/main --from 2026-07-01 --reason "trunk migration"
./bin/scraper recompute
```

- `--repo` takes the repository name or its Azure DevOps id; `--ref` must be a full ref; `--reason` is mandatory.
- Without `--from` all earlier settings of the repository are replaced. With `--from` the current setting ends
  at that instant and settings starting at or after it are removed.
- The change is written to `audit_log` (`contribution_branch.set`: ref, effective date, reason, user).
- Published metrics stay as they are until `scraper recompute`: historical recomputation is explicit.
- Content signatures of pull-request revisions are fetched only for pull requests that qualified when they were
  collected (`collection.signature_scope: qualifying`). After an override,
  `./bin/scraper sync --source ado --reconcile-deep` re-reads review history under the new setting.

## 7. Recompute with an explicit cutoff

```sh
./bin/scraper recompute                              # cutoff = now
./bin/scraper recompute --cutoff 2026-10-31          # 00:00 UTC of that day
./bin/scraper recompute --cutoff 2026-10-31T23:59:59Z
```

Recompute needs no network. It applies the team definitions from the configuration, pins the organisation
snapshot for the cutoff, derives all facts and publishes them atomically. The output names the metric run, the
metric version, the configuration hash and the cutoff, followed by any notes (for example an incomplete
snapshot). The metric version is compiled into the binary (`scraper version`); the configuration is the file
given by `--config`. Both are stored with the run.

- Facts dated at or after the cutoff are left out. State the sources do not version (votes, threads, pull
  request status) is as last observed; see "Known limitations" in `decisions-and-blockers.md`.
- The dashboard serves the most recently **published** run whatever its cutoff. After publishing a historical
  cutoff, run `scraper recompute` again to return to current data. Only this command can publish an earlier
  cutoff: the metrics stage of a run never moves it backwards (`/healthz` is unaffected; it judges the sources).
- Identical stored data, configuration and cutoff give the same `output_digest`; `input_digest` changes when
  the stored inputs changed:
  `SELECT id, version, cutoff, status, trigger, input_digest, output_digest FROM metric_run ORDER BY id DESC;`

## 8. Security feed file and SonarQube mapping

**Approved security feed.** Lifecycle findings (open vulnerabilities, fix dates, dependency alerts, secret
detections) are imported from a JSON export that stays on company infrastructure. Declare it:

```yaml
security:
  feeds:
    - source: appsec-export            # stable name of the feed; part of every finding's key
      path: var/feeds/findings.json    # relative to the configuration file, or absolute
      categories: [sast, dependency, secret]
```

File format (`FeedFile` / `FeedFinding` in `internal/collect/finalize.go`; `testdata/security-feed.example.json`):

```json
{"observed_at": "2026-11-23T06:00:00Z", "complete": true, "scope": "Zodiac default branches",
 "findings": [
   {"id": "F-1001", "repository": "zdc-ops-ui", "category": "sast", "severity": "high", "status": "fixed",
    "detected_at": "2026-10-02T09:00:00Z", "fixed_at": "2026-10-20T15:30:00Z", "metadata": {"rule": "…"}}]}
```

| Field | Rule |
|---|---|
| `observed_at` | required; when the inventory was taken (RFC 3339 or `YYYY-MM-DD`) |
| `complete` | `false` marks a partial export: coverage `PARTIAL`, never read as "no other findings" |
| `scope` | free label; `org` when empty |
| `findings[].id` | required; stable within the feed |
| `findings[].repository` | Azure DevOps repository id or exact name of a discovered repository; empty = not repository-specific |
| `findings[].category` | `sast`, `dependency` or `secret`, and one of the feed's declared `categories` |
| `findings[].severity` | `critical`, `high`, `medium`, `low`, `info`; empty becomes `unknown` |
| `findings[].status` | `open`, `fixed`, `mitigated`, `dismissed` |
| `findings[].detected_at`, `fixed_at` | optional instants |
| `findings[].metadata` | optional object; for `secret` findings keys containing `secret`, `match`, `value`, `snippet`, `line` or `content` are dropped — never put the secret itself in the file |

The file is read on every run that includes the `security` source (`scraper sync --source security`). A missing
file, invalid JSON, an unknown repository or an undeclared category fails that feed permanently for the run;
other sources continue. History starts at the first observation.

**SonarQube.**

```yaml
sonar:
  enabled: true
  base_url: "https://sonarqube.example.internal"
  token_env: SONARQUBE_TOKEN           # NAME of the variable
  projects:
    - project_key: zodiac.zdc-ops-ui   # SonarQube project key
      branch: ""                       # empty = the project's main branch
      repository: zdc-ops-ui           # Azure DevOps repository id or exact name
```

Each entry is one work unit: the analysis history is stored and the project is bound to the repository (a
changed binding closes the old one with its date). The repository must already be discovered. This adapter is
fixture-tested only; no live server has been contacted.

## 9. Backup and restore

All state that cannot be reproduced is in PostgreSQL: collected history, raw observations, checkpoints, approved
status mappings, branch overrides, identity mappings and the audit log. Back up `config.yaml` with it (it holds
no secret). The clone directory is reproducible from Azure DevOps and need not be backed up. Use client tools
at least as new as the server (Postgres.app: `/Applications/Postgres.app/Contents/Versions/<version>/bin`).

```sh
# backup (consistent snapshot; safe while idle, preferably with no run active)
pg_dump -Fc -f ee-analytics-$(date -u +%Y%m%d).dump "postgresql://127.0.0.1:5432/engineering_excellence"

# restore into a NEW database and verify it
createdb -h 127.0.0.1 -p 5432 engineering_excellence_restore
pg_restore --no-owner -d "postgresql://127.0.0.1:5432/engineering_excellence_restore" ee-analytics-20261129.dump
ENGINEERING_EXCELLENCE_DATABASE_URL=postgresql://127.0.0.1:5432/engineering_excellence_restore ./bin/scraper bootstrap
ENGINEERING_EXCELLENCE_DATABASE_URL=postgresql://127.0.0.1:5432/engineering_excellence_restore ./bin/scraper status
```

Keep using the restored database through `ENGINEERING_EXCELLENCE_DATABASE_URL`, or — deliberately, because it
overwrites the target — restore over the original with `pg_restore --clean --if-exists --no-owner -d <url> <file>`.
The first sync afterwards continues from the restored checkpoints; a clone directory newer than the backup is
fine. Store dumps like the database itself.

## 10. Upgrade

1. Make sure no run is active (`scraper status`; no rows in `scope_lock`) and pause any schedule.
2. Back up the database (section 9).
3. Update the sources, then `make check` (or at least `make build`) and `./bin/scraper version`.
4. `./bin/scraper bootstrap` — applies pending migrations and prints which ones.
5. `./bin/scraper doctor`.
6. `./bin/scraper recompute` when the metric version or metric-relevant configuration changed.

Migrations are embedded in the binary, applied in file-name order, each in its own transaction, serialised by an
advisory lock. They are **forward-only**: there is no down migration; rolling back means restoring the backup
and using the previous binary. Each applied file's SHA-256 is stored in `schema_migrations`; a file changed
after it was applied stops `bootstrap` with `was modified after it was applied; add a new migration instead`.
While migrations are pending, `doctor` reports it and other database commands refuse to run until `bootstrap`.

## 11. Tuning

Change one setting at a time and compare the statistics lines of two runs. Measured so far, on the bounded
probe only (`decisions-and-blockers.md`): 4 min 40 s for 14 units; Azure DevOps 925 requests for 43 pull
requests with full review history and 144 scan runs; JIRA 63 requests for 1,022 bugs and 2,074 test cases;
Graph 12 requests for 40 people; a 49 MB seed clone; no throttling headers from Azure DevOps. Full size is 169
repositories (≈ 26 GB), ≈ 14.5 k bugs and ≈ 29 k test cases and has not been measured; `backfill --plan`
prints the current estimate.

| Setting | Default | Effect and when to change |
|---|---:|---|
| `collection.workers` | 4 | units in parallel (repositories, JIRA windows). Raise when `throttled=0` and the machine is idle; lower to keep a workstation usable. |
| `git.max_concurrent` | 2 | repositories cloned, fetched and diffed at the same time; other Git units wait for a slot. Raise with spare disk, network and CPU. |
| `collection.detail_workers` | 4 | pull requests fetched in parallel inside one repository; still capped by `ado.max_concurrent` |
| `ado.max_concurrent`, `ado.rate_per_second` | 4, 6 | request budget for Azure DevOps. Raise in small steps only while `throttled` stays 0; lower when throttling persists (the client already backs off by itself). |
| `jira.max_concurrent`, `jira.rate_per_second` | 3, 4 | same for JIRA |
| `collection.lease_seconds` | 300 | how long the work of a crashed process stays blocked, and the run-lock lifetime; heartbeats every third of it. Minimum 10. |
| `collection.max_attempts` | 5 | attempts per unit before its scope is reported failed |
| `collection.jira_window_days` | 31 | size of JIRA backfill windows: smaller = more, smaller units (finer resume, cheaper replay after an expired cursor) |
| `collection.overlap_hours` | 24 | how far a sync reaches back before the last successful cutoff |
| `collection.pr_refetch_days` | 90 | rolling window whose pull requests get their review history re-read every sync; the main cost of a weekly sync |
| `collection.reconcile_every_days` | 28 | cadence of full inventory reconciliation |
| `collection.signature_scope` | `qualifying` | `all` fetches content signatures for every multi-revision pull request (many more requests) |
| `git.partial_clone_filter` | empty | `blob:none` or `blob:limit=<n>[k\|m\|g]`: smaller clones, blobs fetched when a diff needs them |
| `git.fetch_timeout_minutes` | 360 | overall cap of one fetch. Git cannot resume an interrupted fetch, so a cap below the download time of the largest repository makes it fail forever |
| `git.fetch_stall_minutes` | 10 | a fetch that shows no progress (no progress output, no growth of the pack directory) for this long is stopped and retried |
| `security.veracode_ci.lookback_days` | 35 | how far back scan runs are read each run |
| `security.veracode_ci.enabled` | true | `false` skips scan collection, also for scan units an unfinished run already planned (switch it off, then `--resume`); scan coverage shows `UNAVAILABLE` and PR comparisons stay N/A |
| `metrics.keep_published_runs` | 5 | superseded metric runs kept for comparison |
| `pool_max_conns` (database URL) | 12 when the driver default is below 8 | raise together with `workers` × `detail_workers` |

`collection.schedule` and `collection.timezone` are informational: the scraper schedules nothing, and
instants, cutoffs and calendar months are always UTC. Graph (4 concurrent, 8 requests/s) and SonarQube (2, 4
requests/s) limits are fixed.

## 12. Troubleshooting

| Symptom | Cause | Action |
|---|---|---|
| `doctor`: `ADO_PAT is not set in this shell`; run: `source will be skipped … is not set`, a `skipped ado: …` line and exit status 2, or `source ado is not available` | the process did not inherit the variable (scheduler, IDE terminal, variable not exported) | start from a terminal that loaded `~/.zshrc`, or use `scripts/run-with-env.zsh`; never paste the value into the configuration |
| `the Azure CLI could not provide a Graph token; run az login`, `az was not found`, or `access token … expired at …` | not logged in, session expired, `az` not on `PATH`, or a static token ran out | `az login`, then `scraper doctor`; unattended: configure the application identity |
| `HTTP 401` / `HTTP 403`; the unit fails without retries | token expired or revoked, missing scope, or no access to the project or site | renew the token with the scopes in `security.md`, check the account's access, then `backfill --resume` or the next sync |
| Hierarchy coverage `PARTIAL`, anomaly `permission_denied` | Graph answered 403 for one manager's reports | grant `User.Read.All`; run `scraper sync --source graph` |
| Azure DevOps: `unexpected content type text/html … credentials may be invalid or expired`, `unexpected redirect refused … HTTP 302`, or `answered 200 with the anonymous identity` | Azure DevOps served its sign-in page (HTTP 203 or a redirect) because the PAT is invalid, expired or for another organisation | create a new PAT, reload the shell, `scraper doctor` |
| Log lines `retrying request … HTTP 429`; `throttled=N` in the statistics | the source is rate limiting | none needed: `Retry-After` is honoured and pacing slows down. If it persists lower `rate_per_second`, `max_concurrent` or `workers` |
| `scope locked by another run: source:… is held by run N … until …` | another run is active, or a crashed run's lock has not expired | wait or check `scraper status`; after a crash wait `lease_seconds` or run `scraper unlock`; `unlock --force` only when no scraper process exists |
| `backfill run N (cutoff …) is unfinished` | an earlier backfill was interrupted or partial | `scraper backfill --resume`, or `scraper runs abandon N` to discard it |
| `no unfinished run to resume` | `--resume` without an interrupted or partial run of that mode | start `scraper backfill` or `scraper sync` |
| `N schema migrations are pending`; `the database does not exist yet` | new binary, or fresh installation | `scraper bootstrap` |
| `migration … was modified after it was applied` | the binary was built from edited migration files | build from the correct sources; add a new migration instead of editing one |
| Dashboard or API: `no published metric run`; `/healthz` 503 `no-data` | nothing has been computed yet | `scraper recompute`, or finish a backfill or sync |
| `/healthz` 503 `stale` | the oldest live checkpoint is more than 9 days old: syncs not running, one scope failing every time, or discovery failing (so that gone scopes are not retired) | `scraper status`; the checkpoint query in section 4; fix the failing scope and `scraper sync` |
| Bug durations are incomplete | no approved status mapping (`status mapping not approved`), a status or resolution first seen after approval (`unclassified status …`, `unclassified resolution …`), or truncated history | section 5; `SELECT incomplete_reason, count(*) FROM m_bug WHERE run_id = (SELECT id FROM metric_run WHERE status = 'PUBLISHED') GROUP BY 1` |
| Everyone is outside or unmatched | no or incomplete hierarchy snapshot (Graph unavailable, capped probe), wrong root, or Azure DevOps identities unresolved (PAT without Identity: Read) | check hierarchy coverage in `scraper status`; `az login` and `scraper sync --source graph`; verify `evp_email_or_object_id`; `scraper identity list`; then `recompute` |
| LOC unavailable | `git.enabled: false` or Git missing/older than 2.31; clone or fetch failed; for single pull requests the merge commit is gone (`UNAVAILABLE`) or the evidence is ambiguous (`AMBIGUOUS`) | `scraper doctor`; coverage stream `commits`; `SELECT status, reason, count(*) FROM pr_loc GROUP BY 1, 2`; `UNAVAILABLE` is retried by every sync. Commits over 50,000 changed lines are excluded by rule, not by error |
| Veracode comparisons all N/A | expected today: no scan of the exact target commit exists, and pull-request runs expire after about 30 days (blocker 6) | pipeline owners must scan the contribution branch or publish a traceable baseline; nothing to fix in the scraper |
| Dashboard `403 unauthenticated mode only serves loopback requests` | the page was opened through a host name, LAN address, tunnel or proxy while `web.auth_mode` is `none` | use `http://127.0.0.1:8787` or `http://localhost:8787`; for other access configure `token` mode behind the approved access layer |
| `invalid configuration: … must be the NAME of an environment variable`, or `field … not found` | a value or command was put where a variable name belongs; a mistyped key | fix `config.yaml`; compare with `config.example.yaml` |
| `web: listen on 127.0.0.1:8787: … address already in use` | another `scraper serve` is running | stop it, or change `web.listen` |
