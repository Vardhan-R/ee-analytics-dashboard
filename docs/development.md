# Local development against the authoritative data

This repository (`ee-analytics-dashboard`) is the single canonical codebase. The authoritative data lives in the
PostgreSQL database of the analytics VM, where the full backfill and syncs run. This page explains how to build
and run the dashboard on a laptop against that data without any risk of changing it.

## Quick start

```sh
make build                     # bin/scraper (needs Go only)
make db-pull                   # local copy of the remote database (asks for the VM's SSH password once)
make serve-mirror              # dashboard on http://127.0.0.1:8787 against that copy
```

Prerequisites: Go (version in `go.mod`), PostgreSQL 16+ client tools and a local server (Postgres.app is found
automatically), SSH access to the VM (`serverapprunner@10.226.22.73`), `python3` (used only to URL-encode a
password in `serve-remote`).

## Data sources

| Source | Command | Database | Use it for |
|---|---|---|---|
| **mirror** (default) | `make serve-mirror` or `scripts/dev/serve.sh mirror` | local `engineering_excellence_mirror`, a verified copy of the remote | everyday development: fast, offline, any experiment is harmless |
| **remote** | `make serve-remote` or `scripts/dev/serve.sh remote` | the VM's `engineering_excellence`, live, through an SSH tunnel, **read-only sessions** | checking today's state without pulling a copy |
| local | `make serve-local` | local `engineering_excellence` | the laptop's own, partial collection from November (kept as it was) |
| lite | `make serve-lite` | local `engineering_excellence_lite` | the narrowed July–December 2026 data of the former lite copy |

`make serve SOURCE=remote` is equivalent to `make serve-remote`. The dashboard always listens on the address in
the configuration (`127.0.0.1:8787` in `config.example.yaml`); `EE_LISTEN=127.0.0.1:8790 make serve-remote` runs a
second instance next to the first. Node IDs, repository IDs and URLs such as
`/classic#/org?node=237&from=2026-07&metric=commits&repo=80` are the same as on the VM for both `mirror` and
`remote`, because the mirror is a copy with the same keys.

The configuration file is `./config.yaml` when present, otherwise `config.example.yaml`. Serving the dashboard
needs no source credentials; the database is chosen only through `ENGINEERING_EXCELLENCE_DATABASE_URL`, which the
scripts set.

## Refreshing the mirror

```sh
make db-pull                                     # = scripts/dev/db-pull.sh
scripts/dev/db-pull.sh --restore var/db/remote-<stamp>.dump   # rebuild the mirror from a dump fetched earlier
```

What `db-pull` does, in order:

1. Opens one SSH connection to the VM (one password prompt).
2. Reads the remote schema migrations and the published metric run (read-only queries).
3. Runs `pg_dump` **inside the VM's database container**: a single read-only snapshot. The dump streams to
   `var/db/remote-<UTC stamp>.dump` on the laptop (git-ignored, mode 600). Nothing is written on the VM.
4. Reads the exact row count of every remote table.
5. Restores the dump into `engineering_excellence_mirror_staging` and compares it with the remote: the same
   migrations, the same published metric run and identical row counts for every table. If anything differs, the
   staging database is kept for inspection and the current mirror is left unchanged. A difference means the remote
   changed during the pull, for example because a sync was running; pull again later, or accept it with
   `EE_PULL_ACCEPT_DRIFT=1`.
6. Swaps the staging database in. The previous mirror stays as `engineering_excellence_mirror_previous` until the
   next successful pull. The two newest dumps are kept.

Stop any dashboard serving the mirror before pulling; the swap needs the database to be unused. A pull takes a
minute or two: on 2026-12-29 the dump was 224 MB (2.6 GB database) and the whole pull took 76 s.

Refresh after each sync on the VM. Syncs run there, not on the laptop.

## How the remote stays safe

| Path | Protection |
|---|---|
| `db-pull` | `pg_dump` and `SELECT`s only, each in read-only mode (`SET default_transaction_read_only = on` for the queries; `pg_dump` uses a read-only snapshot). |
| `serve-remote` | Every connection is opened with the server setting `default_transaction_read_only=on`, so the VM's PostgreSQL itself refuses any `INSERT`, `UPDATE`, `DELETE` or DDL from this process. `serve` refuses to start against a database with pending migrations, and never applies them. The tunnel exists only while the command runs. |
| Tests | `go test` creates throw-away `ee_test_*` databases on the **local** server (`EE_TEST_DATABASE_URL`, default `127.0.0.1:5432`). Nothing in the test suite knows the remote. |
| Other commands | `bootstrap`, `backfill`, `sync`, `recompute`, `jira approve` and the like use `ENGINEERING_EXCELLENCE_DATABASE_URL`, or the configured URL (local by default). Running them on the laptop changes the mirror or a local database, never the VM. Do not point them at the tunnel. |
| Credentials | The remote database password is read over SSH from `/opt/ee-analytics/pg.env` at run time and kept only in the environment of the dashboard process. It is never written to disk or to the repository. |

To change the authoritative data, run the scraper **on the VM** (`/opt/ee-analytics/ee …`, see
[`operations.md`](operations.md)).

## Environment variables

All are optional; the defaults are in `scripts/dev/common.sh`.

| Variable | Default | Meaning |
|---|---|---|
| `EE_REMOTE_SSH` | `serverapprunner@10.226.22.73` | SSH login of the analytics VM |
| `EE_REMOTE_CONTAINER` | `ee-analytics-db` | PostgreSQL container on the VM |
| `EE_REMOTE_DB`, `EE_REMOTE_DB_USER` | `engineering_excellence`, `ee` | remote database and role |
| `EE_REMOTE_PG_PORT` | `5434` | container port on the VM's loopback |
| `EE_REMOTE_PG_ENV` | `/opt/ee-analytics/pg.env` | file on the VM holding the database password |
| `EE_TUNNEL_PORT` | `15434` | local end of the tunnel (`serve-remote`) |
| `EE_LOCAL_PG` | `postgresql://127.0.0.1:5432` | local server |
| `EE_MIRROR_DB` | `engineering_excellence_mirror` | mirror database; `db-pull` refuses the names of the existing local databases |
| `EE_LOCAL_DB`, `EE_LITE_DB` | `engineering_excellence`, `engineering_excellence_lite` | databases for `serve-local`, `serve-lite` |
| `EE_LISTEN` | from the configuration | dashboard address for one run |
| `EE_PULL_ACCEPT_DRIFT` | unset | `1` swaps in a mirror whose row counts differ from the remote |
| `ENGINEERING_EXCELLENCE_DATABASE_URL` | set by the scripts | database used by `bin/scraper` (the general override, see the README) |

Source credentials (`ADO_PAT`, `JIRA_API_TOKEN`, Azure CLI login) are needed only to **collect**. See the README;
collection is meant to run on the VM.

SSH asks for the VM password on every command. With a key (`ssh-copy-id serverapprunner@10.226.22.73`) it no
longer does; that is your decision, as it adds a key to the VM account.

## The server instance (VM): its own database, same code

The database selection above exists only in the laptop scripts (`scripts/dev/`). The application itself picks its
database exactly as before: `storage.database_url` from the configuration, or `ENGINEERING_EXCELLENCE_DATABASE_URL`
when set. On the VM the wrapper `/opt/ee-analytics/ee` loads `/opt/ee-analytics/ee.env`, which sets that variable to
the local container, and passes `--config /opt/ee-analytics/config.yaml`. So a clone of this repository on the
server always works with the server's own data, without any extra switch. Configuration and secrets stay outside
the repository, in `/opt/ee-analytics/`.

To run the server from a clone of this repository, instead of the copied source in `/opt/ee-analytics/app`:

```sh
# once (keep the current copy until the clone is verified)
cd /opt/ee-analytics
mv app app.copy-$(date +%Y%m%d)
git clone https://github.com/<owner>/ee-analytics-dashboard.git app
app/scripts/server/build.sh          # offline build from vendor/, no make needed
./ee doctor                          # configuration, database and source checks
systemctl --user restart ee-analytics-web

# every update
cd /opt/ee-analytics/app && git pull --ff-only && scripts/server/build.sh && systemctl --user restart ee-analytics-web
```

- The VM cannot reach the Go module proxy, so the dependencies are committed in `vendor/` and
  `scripts/server/build.sh` builds with `GOFLAGS=-mod=vendor GOPROXY=off GOTOOLCHAIN=local`. After changing
  `go.mod`, run `go mod vendor` and commit the result. Otherwise the server build fails.
- `build.sh` keeps the previous binary as `bin/scraper.previous`. To roll back:
  `mv bin/scraper.previous bin/scraper` and restart.
- New schema migrations are applied on the server with `./ee bootstrap` (never destructive). Until then the
  dashboard refuses to start against an older schema and says so.
- The server's `/opt/ee-analytics/config.yaml` is its own: copy `forced_members` and `hidden_display_names` from
  `config.example.yaml` into it so the server shows the same tree. Then run `./ee recompute` for attribution; the
  forced member appears at the next organisation snapshot.
- **First deployment of the contribution-branch rule (commit 2026-12-29).** The data collected before it holds commits
  of each repository's *default* branch only. After deploying, run one sync on the server
  (`./ee sync --source ado,jira`). Its Git step sees that the integration branch differs from the one last processed,
  enumerates and measures the commits of each contribution branch, and the sync then republishes the metrics. Until
  then the published numbers, and a mirror pulled from them, still follow the old default-branch rule. Do not run
  `recompute` on the mirror for this: the mirror has no contribution-branch commits, so "merged" would drop to zero.
- Do not run the `scripts/dev/` commands on the server; they are for laptops. (`serve-remote` would tunnel to
  itself; `db-pull` would copy the database into a second database on the same host.)

## Decisions and limitations

- **Mirror by default, live access as an option.** The mirror is a complete copy: all tables, including raw
  payloads, row counts verified. It is fast, works offline and makes every local experiment harmless. Live access
  answers "what is on the VM right now" without a pull. A shared database user for laptops, or opening PostgreSQL to
  the network, was not considered: the VM's PostgreSQL listens on its loopback only, and the network between the
  laptop and the VM blocks all but a few ports.
- **No read-only database role was created on the VM.** Live access uses the owner role, restricted to read-only
  sessions on the client side. This keeps the remote database exactly as it was. A dedicated `SELECT`-only role on
  the VM would be stronger and is a small, deliberate change to make later.
- **Latency of `serve-remote`.** The first page loads the published metric run over the tunnel (tens of MB); later
  pages are served from memory until a new run is published.
- **The mirror is as current as the last pull.** The dashboard shows the cutoff of the published run in its header.
- **`lite-variant` branch.** The former `ee-analytics-lite` copy differed from main in a narrowed, hard-coded scope:
  `zdc-*` repositories without `zdc-microservice-*`, and history from 2026-07-01. It also measured commits and
  "merged" on the contribution branch, which main now does too. Its narrowed scope stays on the local branch
  `lite-variant`, not merged. That branch
  contains colleagues' e-mail addresses in code and README; do not publish it as is. The lite copy's other
  behaviours are in main: commits, commit LOC and "merged" on the contribution branch (`storage.IntegrationRef`),
  and, as configuration (`docs/identity-and-scope.md`), the forced member (`organisation.forced_members`: Yash
  Singhal under Laxmi Hima Nutulapati) and the hidden service account (`organisation.hidden_display_names`), both set
  in `config.example.yaml`.
- **Former directories.** `../ee-analytics` and `../ee-analytics-lite` and their databases were left untouched. Once
  this setup is confirmed they can be archived. The lite directory's clones (`var/git`) and the main one's (9.8 GB)
  are not needed for the dashboard.
