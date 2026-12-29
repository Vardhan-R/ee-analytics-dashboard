#!/usr/bin/env bash
# Shared settings for the developer data-source scripts (db-pull.sh, serve.sh). Sourced, not executed.
#
# Every value can be overridden from the environment. Nothing here is a secret: the remote database password is
# read over SSH at run time (serve.sh remote) and only ever held in the environment of the dashboard process.

# ---- remote (authoritative) instance
: "${EE_REMOTE_SSH:=serverapprunner@10.226.22.73}"     # SSH login of the analytics VM
: "${EE_REMOTE_CONTAINER:=ee-analytics-db}"           # PostgreSQL container on the VM (podman, rootless)
: "${EE_REMOTE_DB:=engineering_excellence}"           # authoritative database
: "${EE_REMOTE_DB_USER:=ee}"
: "${EE_REMOTE_PG_PORT:=5434}"                        # container port, published on the VM's loopback only
: "${EE_REMOTE_PG_ENV:=/opt/ee-analytics/pg.env}"     # file on the VM holding POSTGRES_PASSWORD (mode 600)
: "${EE_TUNNEL_PORT:=15434}"                          # local end of the SSH tunnel (serve.sh remote)

# ---- local PostgreSQL
: "${EE_LOCAL_PG:=postgresql://127.0.0.1:5432}"       # server URL without database name
: "${EE_MIRROR_DB:=engineering_excellence_mirror}"    # local copy of the remote database (db-pull.sh)
: "${EE_LOCAL_DB:=engineering_excellence}"            # this laptop's own collection database (serve.sh local)
: "${EE_LITE_DB:=engineering_excellence_lite}"        # database of the narrowed lite copy (serve.sh lite)

# Databases db-pull.sh must never replace, whatever EE_MIRROR_DB says.
EE_PROTECTED_DBS="engineering_excellence engineering_excellence_lite engineering_excellence_demo engineering_excellence_probe postgres"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

die() { echo "error: $*" >&2; exit 1; }
note() { echo "==> $*" >&2; }

# PostgreSQL client tools: PATH first, then Postgres.app (newest version).
find_pg_tools() {
  if ! command -v pg_restore >/dev/null 2>&1; then
    local d
    for d in $(ls -d /Applications/Postgres.app/Contents/Versions/*/bin 2>/dev/null | sort -t/ -k6 -n -r); do
      [ -x "$d/pg_restore" ] && { PATH="$d:$PATH"; export PATH; break; }
    done
  fi
  command -v psql >/dev/null 2>&1 && command -v pg_restore >/dev/null 2>&1 && command -v createdb >/dev/null 2>&1 ||
    die "PostgreSQL client tools (psql, pg_restore, createdb) not found; install Postgres.app or add them to PATH"
}

# psql against a local database: lpsql <db> [psql args...]
lpsql() { local db="$1"; shift; PGOPTIONS="-c client_min_messages=warning" psql "$EE_LOCAL_PG/$db" -X -v ON_ERROR_STOP=1 -q "$@"; }

local_db_exists() {
  [ "$(lpsql postgres -Atc "select count(*) from pg_database where datname = '$1'")" = 1 ]
}

# One SSH connection per script run (one password prompt), closed on exit.
ssh_start() {
  SSH_DIR="$(mktemp -d "${TMPDIR:-/tmp}/ee-ssh.XXXXXX")"
  chmod 700 "$SSH_DIR"
  SSH_OPTS=(-o ControlMaster=auto -o "ControlPath=$SSH_DIR/cm" -o ControlPersist=15m -o ConnectTimeout=20)
  ssh "${SSH_OPTS[@]}" -o ControlMaster=yes -f -N "$EE_REMOTE_SSH" || die "cannot open SSH to $EE_REMOTE_SSH"
}
ssh_stop() {
  [ -n "${SSH_DIR:-}" ] || return 0
  ssh -o "ControlPath=$SSH_DIR/cm" -O exit "$EE_REMOTE_SSH" >/dev/null 2>&1 || true
  rm -rf "$SSH_DIR"
}
rssh() { ssh "${SSH_OPTS[@]}" "$EE_REMOTE_SSH" "$@"; }

# Read-only SQL on the remote database, executed inside the container (psql -At).
rpsql() { rssh "podman exec -i $EE_REMOTE_CONTAINER psql -X -q -At -U $EE_REMOTE_DB_USER -d $EE_REMOTE_DB -v ON_ERROR_STOP=1 -c \"SET default_transaction_read_only = on\" -c \"$1\""; }

# Exact row count of every public table, one "table|count" line each (a single read-only query).
COUNTS_SQL="select table_name || '|' || (xpath('/row/c/text()', query_to_xml(format('select count(*) as c from public.%I', table_name), false, true, '')))[1]::text from information_schema.tables where table_schema = 'public' and table_type = 'BASE TABLE' order by table_name"
