#!/usr/bin/env bash
# Refresh the local mirror of the authoritative remote database.
#
#   scripts/dev/db-pull.sh            # dump the remote database and replace the local mirror (after verification)
#   scripts/dev/db-pull.sh --restore FILE.dump   # re-create the mirror from a dump fetched earlier (no SSH)
#
# Read-only towards the remote: the dump runs inside the VM's PostgreSQL container (pg_dump uses one read-only
# snapshot) and the row counts are taken with a read-only query. Nothing is written on the VM.
#
# Locally: the dump is restored into "<mirror>_staging", checked (schema migrations, published metric run and the
# exact row count of every table must equal the remote), and only then swapped in. The previous mirror is kept as
# "<mirror>_previous" until the next successful pull. Other local databases are never touched.
set -euo pipefail
. "$(dirname "$0")/common.sh"

RESTORE_ONLY=""
if [ "${1:-}" = "--restore" ]; then
  RESTORE_ONLY="${2:-}"
  [ -f "$RESTORE_ONLY" ] || die "--restore needs an existing dump file"
fi

find_pg_tools
for p in $EE_PROTECTED_DBS; do
  case "$EE_MIRROR_DB" in "$p" | "${p}_staging" | "${p}_previous") die "EE_MIRROR_DB=$EE_MIRROR_DB would overwrite a protected database";; esac
done
STAGING="${EE_MIRROR_DB}_staging"
PREVIOUS="${EE_MIRROR_DB}_previous"
DUMPS="$ROOT/var/db"
mkdir -p "$DUMPS"
chmod 700 "$ROOT/var" "$DUMPS" 2>/dev/null || true

lpsql postgres -Atc 'select 1' >/dev/null || die "local PostgreSQL not reachable at $EE_LOCAL_PG"
busy=$(lpsql postgres -Atc "select count(*) from pg_stat_activity where datname = '$EE_MIRROR_DB'")
[ "$busy" = 0 ] || die "$busy connection(s) to $EE_MIRROR_DB (is a dashboard running on the mirror?): stop it first"

REMOTE_COUNTS="$DUMPS/remote-counts.txt"
if [ -z "$RESTORE_ONLY" ]; then
  trap ssh_stop EXIT
  note "connecting to $EE_REMOTE_SSH"
  ssh_start
  note "remote schema and published metrics"
  rpsql "select name from schema_migrations order by name" > "$DUMPS/remote-migrations.txt"
  rpsql "select coalesce(max(id), 0) from metric_run where status = 'PUBLISHED'" > "$DUMPS/remote-published.txt"
  echo "    migrations: $(wc -l < "$DUMPS/remote-migrations.txt" | tr -d ' '), published metric run: $(cat "$DUMPS/remote-published.txt")"
  stamp=$(date -u +%Y%m%dT%H%M%SZ)
  DUMP="$DUMPS/remote-$stamp.dump"
  note "dumping $EE_REMOTE_DB inside $EE_REMOTE_CONTAINER (read-only snapshot) -> $DUMP"
  start=$(date +%s)
  rssh "podman exec $EE_REMOTE_CONTAINER pg_dump -U $EE_REMOTE_DB_USER -d $EE_REMOTE_DB --format=custom --compress=6 --no-owner --no-privileges" > "$DUMP.partial"
  mv "$DUMP.partial" "$DUMP"
  chmod 600 "$DUMP"
  echo "    $(du -h "$DUMP" | cut -f1) in $(( $(date +%s) - start ))s"
  note "remote row counts (taken after the dump; a difference means the remote changed meanwhile)"
  rpsql "$COUNTS_SQL" > "$REMOTE_COUNTS"
  ssh_stop
  trap - EXIT
else
  DUMP="$RESTORE_ONLY"
  [ -f "$REMOTE_COUNTS" ] || die "no $REMOTE_COUNTS to verify against; run a full pull instead"
fi

pg_restore --list "$DUMP" > /dev/null || die "dump file $DUMP is not readable"
note "restoring into $STAGING"
lpsql postgres -c "drop database if exists \"$STAGING\""
lpsql postgres -c "create database \"$STAGING\""
pg_restore --dbname="$EE_LOCAL_PG/$STAGING" --no-owner --no-privileges --exit-on-error --jobs=4 "$DUMP"
lpsql "$STAGING" -c "analyze"

note "verifying $STAGING against the remote"
lpsql "$STAGING" -Atc "select name from schema_migrations order by name" > "$DUMPS/local-migrations.txt"
lpsql "$STAGING" -Atc "$COUNTS_SQL" > "$DUMPS/local-counts.txt"
ok=1
if [ -z "$RESTORE_ONLY" ]; then
  cmp -s "$DUMPS/remote-migrations.txt" "$DUMPS/local-migrations.txt" || { echo "    schema migrations differ"; ok=0; }
  [ "$(lpsql "$STAGING" -Atc "select coalesce(max(id), 0) from metric_run where status = 'PUBLISHED'")" = "$(cat "$DUMPS/remote-published.txt")" ] ||
    { echo "    published metric run differs"; ok=0; }
fi
if ! diff "$REMOTE_COUNTS" "$DUMPS/local-counts.txt" > "$DUMPS/count-diff.txt"; then
  echo "    row counts differ (table|count; < remote, > local):"; sed 's/^/      /' "$DUMPS/count-diff.txt"; ok=0
fi
if [ "$ok" != 1 ] && [ "${EE_PULL_ACCEPT_DRIFT:-}" != 1 ]; then
  die "verification failed: $STAGING kept for inspection, $EE_MIRROR_DB unchanged (EE_PULL_ACCEPT_DRIFT=1 to accept a remote that changed during the pull)"
fi
echo "    $(wc -l < "$DUMPS/local-counts.txt" | tr -d ' ') tables, identical row counts$( [ -z "$RESTORE_ONLY" ] && echo ', same migrations and published run')"

note "swapping $STAGING -> $EE_MIRROR_DB (previous copy kept as $PREVIOUS)"
lpsql postgres -c "drop database if exists \"$PREVIOUS\""
if local_db_exists "$EE_MIRROR_DB"; then
  lpsql postgres -c "alter database \"$EE_MIRROR_DB\" rename to \"$PREVIOUS\""
fi
lpsql postgres -c "alter database \"$STAGING\" rename to \"$EE_MIRROR_DB\""

# keep the two newest dumps
ls -1t "$DUMPS"/remote-*.dump 2>/dev/null | tail -n +3 | while read -r old; do rm -f "$old"; done
note "done: $EE_MIRROR_DB is a verified copy of $EE_REMOTE_DB ($(lpsql "$EE_MIRROR_DB" -Atc "select pg_size_pretty(pg_database_size(current_database()))"))"
