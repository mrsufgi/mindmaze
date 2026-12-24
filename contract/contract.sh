#!/usr/bin/env bash
# Starts Postgres, the claude-mem sync service and the server under test, and runs the claude-mem client against them.
set -euo pipefail

export MINDMAZE=${MINDMAZE:-mindmaze} MINDMAZE_DATABASE=mindmaze
export CMEM_PRO_ORIGIN=http://127.0.0.1:8443
CMEM_INTERNAL_PROJECTOR_SECRET=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
export CMEM_INTERNAL_PROJECTOR_SECRET

wait_for() {
  for _ in {1..150}; do
    if "$@" > /dev/null 2>&1; then return; fi
    sleep 0.2
  done
  echo "timed out: $*" >&2
  exit 1
}

install -d -o postgres -g postgres /run/postgresql /data
runuser --user postgres -- "$PGBIN/initdb" --pgdata=/data/pg --auth=trust --encoding=UTF8 --locale=C.UTF-8 --no-sync > /dev/null
runuser --user postgres -- "$PGBIN/postgres" -D /data/pg -c listen_addresses=127.0.0.1 -c fsync=off &
wait_for runuser --user postgres -- pg_isready
for name in sync-api mindmaze; do
  runuser --user postgres -- createuser "$name"
  runuser --user postgres -- createdb --owner="$name" "$name"
done
runuser --user postgres -- psql --quiet --dbname=mindmaze --command='CREATE EXTENSION vector'

export DATABASE_URL=postgres://mindmaze@127.0.0.1:5432/mindmaze PUBLIC_URL=$CMEM_PRO_ORIGIN
HOST=127.0.0.1 PORT=8787 "$MINDMAZE" serve &
DATABASE_URL=postgres://sync-api@127.0.0.1:5432/sync-api HOST=127.0.0.1 PORT=8080 AUTH_CACHE_TTL_SECONDS=60 \
  TOKEN_VERIFY_URL=http://127.0.0.1:8787/internal/verify INTERNAL_PROJECTOR_URL=http://127.0.0.1:8787/internal/project \
  bun /opt/sync/src/index.ts &
bun /opt/contract/address.ts &
wait_for curl --fail "$CMEM_PRO_ORIGIN/healthz"
wait_for curl --fail http://127.0.0.1:8080/health

export HOME=/tmp/home CLAUDE_MEM_DATA_DIR=/tmp/home/data DO_NOT_TRACK=1 CLAUDE_MEM_TELEMETRY=0
mkdir -p "$CLAUDE_MEM_DATA_DIR"
exec bun /opt/contract/client.mjs
