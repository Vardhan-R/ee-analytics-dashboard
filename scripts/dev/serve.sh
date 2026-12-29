#!/usr/bin/env bash
# Run the dashboard locally against a chosen data source.
#
#   scripts/dev/serve.sh [mirror|remote|local|lite]      (default: mirror)
#
#   mirror  local copy of the authoritative remote database (refresh: scripts/dev/db-pull.sh)
#   remote  the authoritative remote database itself, live, through an SSH tunnel, in READ-ONLY sessions
#   local   this laptop's own collection database (engineering_excellence; partial)
#   lite    the database of the narrowed ee-analytics-lite copy (engineering_excellence_lite; Jul-Dec 2026)
#
# The configuration is ./config.yaml when present, else config.example.yaml (the dashboard needs no credentials).
# EE_LISTEN=127.0.0.1:8790 runs it on another address (for example a second instance next to the first).
set -euo pipefail
. "$(dirname "$0")/common.sh"

MODE="${1:-mirror}"
cd "$ROOT"
find_pg_tools

CONFIG="config.yaml"
[ -f "$CONFIG" ] || CONFIG="config.example.yaml"
if [ -n "${EE_LISTEN:-}" ]; then
  TMPCFG="$(mktemp "${TMPDIR:-/tmp}/ee-config.XXXXXX")"
  sed -E "s|^  listen: .*|  listen: \"$EE_LISTEN\"|" "$CONFIG" > "$TMPCFG"
  CONFIG="$TMPCFG"
fi

case "$MODE" in
  mirror | local | lite)
    case "$MODE" in mirror) DB="$EE_MIRROR_DB";; local) DB="$EE_LOCAL_DB";; lite) DB="$EE_LITE_DB";; esac
    local_db_exists "$DB" || die "local database $DB does not exist$( [ "$MODE" = mirror ] && echo ': run scripts/dev/db-pull.sh first')"
    DSN="$EE_LOCAL_PG/$DB"
    WHERE="local database $DB"
    ;;
  remote)
    trap 'ssh_stop; [ -n "${TMPCFG:-}" ] && rm -f "$TMPCFG"' EXIT
    note "opening SSH tunnel 127.0.0.1:$EE_TUNNEL_PORT -> $EE_REMOTE_SSH:127.0.0.1:$EE_REMOTE_PG_PORT"
    ssh_start
    ssh "${SSH_OPTS[@]}" -O forward -L "127.0.0.1:$EE_TUNNEL_PORT:127.0.0.1:$EE_REMOTE_PG_PORT" "$EE_REMOTE_SSH" >/dev/null ||
      die "cannot forward port $EE_TUNNEL_PORT (in use?)"
    PW="$(rssh "sed -n 's/^POSTGRES_PASSWORD=//p' $EE_REMOTE_PG_ENV")"
    [ -n "$PW" ] || die "could not read the database password from $EE_REMOTE_PG_ENV on the VM"
    PW_ENC="$(printf '%s' "$PW" | python3 -c 'import sys, urllib.parse; print(urllib.parse.quote(sys.stdin.read(), safe=""))')"
    unset PW
    # default_transaction_read_only is a server-side setting applied to every session of this process: any
    # INSERT/UPDATE/DELETE/DDL is refused by the remote server itself.
    DSN="postgresql://$EE_REMOTE_DB_USER:$PW_ENC@127.0.0.1:$EE_TUNNEL_PORT/$EE_REMOTE_DB?default_transaction_read_only=on&application_name=ee-analytics-dev-readonly"
    WHERE="REMOTE database $EE_REMOTE_DB (live, read-only)"
    ;;
  *) die "unknown mode '$MODE' (mirror|remote|local|lite)";;
esac

note "building bin/scraper"
make -s build
note "serving $WHERE with $CONFIG (Ctrl-C to stop)"
if [ "$MODE" = remote ]; then
  # Not exec: the trap must close the tunnel when the server stops.
  ENGINEERING_EXCELLENCE_DATABASE_URL="$DSN" ./bin/scraper --config "$CONFIG" serve
else
  [ -n "${TMPCFG:-}" ] && trap 'rm -f "$TMPCFG"' EXIT
  ENGINEERING_EXCELLENCE_DATABASE_URL="$DSN" ./bin/scraper --config "$CONFIG" serve
fi
