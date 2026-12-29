# Engineering activity analytics (`ee-analytics`)

A read-only analytics platform written in Go. It discovers everyone reporting (recursively) to one executive
through Microsoft Graph, collects pull-request, review and commit activity from one Azure DevOps project and bug
and QA data from JIRA into PostgreSQL, derives metrics offline and serves a local dashboard. Nothing is ever
written to a source system.

**Status:** implemented, fixture-tested and validated on a small live slice; ready for an operator-controlled
first run, **not production-certified**. Decisions, departures, open blockers and exactly what was tested are in
[`docs/decisions-and-blockers.md`](docs/decisions-and-blockers.md).

**Local development (dashboard against the full dataset).** The authoritative data is in the analytics VM's
database. On a laptop:

```sh
make build && make db-pull && make serve-mirror     # verified local copy, then http://127.0.0.1:8787
make serve-remote                                   # or: live, read-only, through an SSH tunnel
```

Data sources, refreshing the copy and how the remote stays read-only:
[`docs/development.md`](docs/development.md).

## Prerequisites

Check what is installed before installing anything: `command -v go git psql az; go version; git --version`.

| Tool | Version used | Install (Homebrew first) | Needed for |
|---|---|---|---|
| Go | 1.27.4 | `brew install go` | building and testing |
| PostgreSQL | 18.7 | `brew install postgresql@18 && brew services start postgresql@18`, or Postgres.app | the database (loopback, local role) |
| git | 2.50.1 (2.31 is the minimum the code accepts) | Xcode Command Line Tools (`xcode-select --install`) or `brew install git` | line counts from bare clones |
| Azure CLI | any current | `brew install azure-cli`, then `az login` | only when Graph uses the CLI token (`graph_use_az_cli: true`) |

Nothing else is needed: no global packages, no `sudo`, no front-end toolchain (the dashboard assets are embedded
in the binary). `go build` downloads two pinned direct dependencies (`pgx`, `yaml.v3`; see `go.mod`/`go.sum`).
Node 24 and Chrome are used only by the optional `make ui-test`. Postgres.app keeps its client tools outside
`PATH` (`/Applications/Postgres.app/Contents/Versions/<version>/bin`); the scraper does not need them.

## Credentials and environment

The configuration file contains **names** of environment variables, never values. Two credentials are expected
in `~/.zshrc` under the names `ADO_PAT` (Azure DevOps personal access token) and `JIRA_API_TOKEN`.

- **Preferred:** open a terminal (its shell has already loaded `~/.zshrc`) and start the scraper from it.
  `./bin/scraper doctor` reports `ADO_PAT is set` / `is not set` — presence only, never a value.
- **Alternative:** `scripts/run-with-env.zsh <command>`. It *sources* `~/.zshrc` (which may contain arbitrary
  commands, so use it only knowing what your profile does), with tracing off and output discarded, checks the two
  variables by name and `exec`s the scraper. Read the header of the script first.
- **Never** echo the variables, dump the environment (`env`, `printenv`, `set`), copy `~/.zshrc`, or put a secret
  into an argument, the configuration file or a URL. The scraper refuses a configuration value that is not a
  plain variable name.
- **Microsoft Graph:** run `az login` once. The scraper itself runs the fixed command
  `az account get-access-token --resource-type ms-graph --output json`, never prints the token and re-acquires it
  when it expires. This is interactive only; unattended runs need the application identity
  (`graph_tenant_id_env`, `graph_client_id_env`, `graph_client_secret_env`).
- **Database:** `postgresql://127.0.0.1:5432/engineering_excellence` with the local role. Set
  `ENGINEERING_EXCELLENCE_DATABASE_URL` to override it (use this, not the file, if the URL carries a password).

Details: [`docs/security.md`](docs/security.md).

## Quickstart

Run from the project directory, in this order.

```sh
make build                                 # → bin/scraper
cp -n config.example.yaml config.yaml      # git-ignored; -n keeps an existing file
./bin/scraper doctor                       # tools, configuration, credentials (presence), database, 1–2 read-only requests per source
./bin/scraper bootstrap                    # creates the database if absent, applies migrations; never destructive
./bin/scraper discover                     # snapshots hierarchy, repositories and JIRA projects; no history
./bin/scraper probe --days 14              # bounded live end-to-end check into the separate "<db>_probe" database
./bin/scraper backfill --plan              # dry run: scope and cost, nothing written
```

**Operator decision.** The inception backfill is long (API discovery counted 169 repositories, ≈ 26 GB of
clones and ≈ 14.5 k bugs) and has not been run yet. Start it only when approved:

```sh
./bin/scraper backfill                     # all history up to a fixed cutoff (the start time, UTC)
./bin/scraper backfill --resume            # after Ctrl-C or failures: same cutoff, completed work is skipped
./bin/scraper jira statuses                # projects and the state of their status mapping
./bin/scraper jira statuses --project KEY  # inspect the proposed mapping of one project
./bin/scraper jira approve --project KEY   # approve it (audited); bug durations are incomplete until then
./bin/scraper recompute                    # apply approvals and overrides; publishes a new metric run
./bin/scraper serve                        # dashboard on http://127.0.0.1:8787 (loopback only)
./bin/scraper sync                         # weekly incremental refresh; publishes metrics at the end
```

`backfill` and `sync` also publish metrics at the end of the run; `recompute` is needed only after changing an
interpretation (status mapping, contribution branch, identity mapping, team configuration).
Runbook, scheduling and troubleshooting: [`docs/operations.md`](docs/operations.md).

## Synthetic demo

```sh
./bin/scraper demo        # or: make demo
```

Writes an invented organisation (≈ 45 people, 6 repositories, 14 months) into the separate database
`<database>_demo` and prints the command to serve it
(`ENGINEERING_EXCELLENCE_DATABASE_URL=…_demo ./bin/scraper serve`). No source system is contacted and no
credential is needed. Running it again keeps the existing demo data and recomputes its metrics at the same cutoff.

## Command reference

`scraper [global flags] <command> [flags]` — global flags come before the command, command flags after it.
`./bin/scraper help` prints the built-in usage text, which is the authority for commands and flags.

| Command | Flags | Purpose |
|---|---|---|
| `doctor` | `--offline` (skip the source access checks) | tools, configuration, credential presence, database, source access |
| `bootstrap` | | create the database if absent, apply pending migrations |
| `status` | | last runs, stage progress, failed units, checkpoints, published metrics, coverage |
| `version`, `help` | | binary and metric version; usage text (neither needs a configuration file) |
| `discover` | `--source S`, `--quiet` | snapshot hierarchy, repositories, JIRA scope; no history is fetched (other collection flags are refused) |
| `probe` | `--days N` (1–60, default 14), `--max-people N` (40), `--scan-days N` (3) | bounded live check of the seed repository into `<db>_probe` |
| `backfill` | `--plan`, `--resume`, `--from D --to D`, `--source S`, `--quiet` | inception backfill; dry run; resume; repair window; no progress display |
| `sync` | `--plan`, `--source S`, `--reconcile`, `--reconcile-deep`, `--resume`, `--quiet` | incremental sync per scope; dry run; reconciliation; resume |
| `recompute` | `--cutoff T` (default now) | derive and publish metrics offline |
| `serve` | | dashboard (address and roles from `web:` in the configuration) |
| `branch list` | | repositories, default ref, contribution branch, inference evidence |
| `branch set` | `--repo NAME_OR_ID --ref refs/heads/X [--from DATE] --reason TEXT` | audited contribution-branch override |
| `jira statuses` | `[--project KEY]` | all projects with their mapping state, or the statuses and mapping of one project |
| `jira approve` | `--project KEY [--pausing IDS --terminal IDS --excluded-status IDS --excluded-resolution IDS]` | approve a status mapping (audited); a list that is not given keeps its current value, unchanged values re-approve |
| `identity list` | `--class UNMATCHED\|AMBIGUOUS\|OUTSIDE` | identities needing review in the published run |
| `identity map` / `bot` / `external` | `--id N` (`map` also `--person EMAIL_OR_OBJECT_ID`) | audited identity mapping |
| `runs abandon ID` | | give up an unfinished run |
| `unlock` | `--force` | release expired run locks (`--force`: all) |
| `demo` | | synthetic data into the separate `<db>_demo` database |

Global flags: `--config FILE` (default `$EE_CONFIG`, else `./config.yaml`), `--log-format text|json` (logs go to
stderr), `--verbose`. Sources for `--source` (comma-separated): `graph`, `ado`, `jira`, `sonar`, `security`.
Dates: `YYYY-MM-DD` (00:00 UTC) or RFC 3339.

| Exit status | Meaning |
|---:|---|
| 0 | success |
| 1 | error (bad usage or configuration, database, run lock held, failed run) |
| 2 | partial: the run finished but some scopes failed, or a configured source was skipped (for example a missing credential) |
| 3 | interrupted (SIGINT/SIGTERM); resumable |

## Build and test

| Target | Does | Needs PostgreSQL |
|---|---|---|
| `make build` | static binary `bin/scraper` (`CGO_ENABLED=0`, `-trimpath`, version from `git describe`, else `dev`) | no |
| `make fmt-check` | fails when `gofmt -l .` lists a file | no |
| `make vet` | `go vet ./...` | no |
| `make test` | `go test ./...` | yes, for the database-backed tests |
| `make race` | `go test -race ./...` | yes |
| `make check` | `fmt-check` + `vet` + `race` + `build` | yes |
| `make ui-test` | `node scripts/ui-test.mjs`: headless Chrome against a running dashboard | a served demo database |
| `make demo` | builds, then `scraper demo` | yes |
| `make clean` | removes `bin/` and `coverage.out` | no |
| `make db-pull` | refreshes the local mirror of the remote database (`scripts/dev/db-pull.sh`) | yes, local |
| `make serve-mirror` / `serve-remote` / `serve-local` / `serve-lite` | dashboard against the chosen data source (`scripts/dev/serve.sh`) | yes |

Database-backed tests never touch the operator database: each creates and drops a throw-away `ee_test_*`
database through the server's maintenance database.

| Variable | Default | Effect |
|---|---|---|
| `EE_TEST_DATABASE_URL` | `postgresql://127.0.0.1:5432/postgres` | maintenance connection used to create and drop test databases |
| `EE_TEST_REQUIRE_DB` | unset | `1` turns "server unreachable" from a skip into a failure (use it in CI) |
| `EE_UI_BASE`, `CHROME_BIN` | `http://127.0.0.1:8791`, Google Chrome | dashboard address and browser for `make ui-test` |

Without a reachable server those tests are skipped and say so. The fresh-instance bootstrap test starts its own
temporary cluster and is skipped when `initdb`/`pg_ctl` cannot be found. No test contacts a corporate system.
For the UI test serve the demo database and point the test at it, e.g.
`EE_UI_BASE=http://127.0.0.1:8787 make ui-test`.

## Repository layout

| Path | Content |
|---|---|
| `cmd/scraper` | the CLI: commands, usage text, doctor, status, audited interpretation commands, demo, probe |
| `internal/app` | wiring of configuration, source clients, orchestrator and metrics; run options, exit codes, run summary |
| `internal/config` | configuration loading, defaults and validation |
| `internal/auth` | credentials by variable name: HTTP Basic, Graph token sources (application identity, token variable, Azure CLI) |
| `internal/httpx` | the single outbound HTTP path: allowlist, read-only guard, pacing, retries, statistics |
| `internal/redact` | secret scrubbing for logs, errors and stored text |
| `internal/graph` | Microsoft Graph client and hierarchy traversal |
| `internal/ado` | Azure DevOps client: repositories, pull requests, iterations, threads, identities, builds, artifacts |
| `internal/jira` | JIRA client (Cloud and Data Center), search, changelog, URL parsing |
| `internal/gitx` | locked-down native Git runner over bare clones (`numstat` line counts) |
| `internal/sonar`, `internal/veracode` | SonarQube client; parser for Veracode Pipeline Scan results |
| `internal/collect` | work-unit handlers shared by backfill, sync, repair and discovery; planning; hand-over |
| `internal/orchestrator` | durable runs and work units: leases, fencing, run locks, checkpoints, progress |
| `internal/storage` | PostgreSQL bootstrap, migration runner, idempotent persistence |
| `internal/metrics` | metric algorithms, offline recompute and publication, roll-ups and dashboard views |
| `internal/web` | dashboard backend, roles, CSV export, embedded static assets |
| `internal/fixture`, `internal/testdb` | synthetic data builders and the demo data set; disposable test databases |
| `migrations` | forward-only SQL migrations, embedded in the binary |
| `scripts` | `run-with-env.zsh` launcher, `schedule/` examples (not installed), `ui-test.mjs`; `dev/` laptop data sources (`db-pull.sh`, `serve.sh`), `server/build.sh` offline build on the VM |
| `vendor` | vendored Go dependencies, committed so that the VM (no module proxy access) can build a clone offline |
| `testdata` | synthetic example files |
| `docs` | documentation (index below) |
| `bin/`, `var/`, `config.yaml` | build output, runtime data (bare clones under `var/git`, mirror dumps under `var/db`), local configuration — all git-ignored |

## Documentation

| Document | Content |
|---|---|
| [`docs/development.md`](docs/development.md) | local development: build, data sources (mirror / live remote, read-only), refreshing the mirror, environment variables |
| [`docs/architecture.md`](docs/architecture.md) | components, data flow, the three data layers and every table with its key, publication of metrics |
| [`docs/api-findings.md`](docs/api-findings.md) | verified API behaviour of Graph, Azure DevOps, JIRA and CI scan artifacts |
| [`docs/identity-and-scope.md`](docs/identity-and-scope.md) | hierarchy discovery, identity classification, ADO and JIRA scope, team mapping |
| [`docs/collection-and-recovery.md`](docs/collection-and-recovery.md) | run modes, work units, checkpoints, reconciliation, failure handling, resume, repair |
| [`docs/security.md`](docs/security.md) | credential handling, outbound controls, data minimisation, dashboard roles, retention |
| [`docs/operations.md`](docs/operations.md) | runbook, scheduler examples, monitoring, manual steps, backup, upgrade, tuning, troubleshooting |
| [`docs/metrics/README.md`](docs/metrics/README.md) | metric overview and the detailed definition of every metric |
| [`docs/decisions-and-blockers.md`](docs/decisions-and-blockers.md) | decisions, departures from the brief, blockers, tests and live probes performed |

## Linux and CI

- **Binary.** `make build` produces a static binary (`CGO_ENABLED=0`); cross-compile with
  `GOOS=linux GOARCH=amd64 make build`. It needs `git` ≥ 2.31 at run time when `git.enabled` is true and `az`
  only for the CLI Graph token.
- **PostgreSQL.** Install it from the distribution's package manager or run it as a container on approved
  infrastructure. Only 18.7 has been exercised; the schema uses nothing newer than identity columns, `jsonb` and
  `ON CONFLICT`, so PostgreSQL 14 or later is expected to work — run `make check` against the target server to
  confirm. Point the scraper at it with `ENGINEERING_EXCELLENCE_DATABASE_URL`.
- **Secrets.** Do not rely on an interactive shell profile. Inject `ADO_PAT`, `JIRA_API_TOKEN` and the database
  URL from the corporate vault or the CI secret store into the process environment; the launcher script is for an
  operator's workstation only.
- **Graph.** Use a service identity: an app registration with the application permission `User.Read.All`, its
  tenant id, client id and secret supplied through the three variables named in the configuration.
- **State.** Keep the database and `git.data_dir` on persistent, approved storage; a fresh agent without the
  clone directory re-downloads every repository.
- **CI checks.** `EE_TEST_REQUIRE_DB=1 make check` with `EE_TEST_DATABASE_URL` pointing at a disposable server.

An Azure Pipelines example for the weekly sync is in `scripts/schedule/` and explained in
[`docs/operations.md`](docs/operations.md); it is an example and is not installed.
