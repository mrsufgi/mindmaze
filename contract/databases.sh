#!/usr/bin/env bash
# databases.sh save | databases.sh restore same-epoch|new-epoch: puts both databases back to the saved moment, as a
# restored backup does. new-epoch then does what an operator must do after a real restore: a client that sees a new
# epoch uploads its own notes again, also those the backup missed.
set -euo pipefail

as_postgres() { runuser --user postgres -- "$@"; }

for name in sync-api mindmaze; do
  if [[ $1 == save ]]; then
    as_postgres pg_dump --format=custom --file="/tmp/$name.dump" "$name"
  else
    as_postgres pg_restore --clean --if-exists --single-transaction --dbname="$name" "/tmp/$name.dump"
  fi
done
if [[ ${2-} == new-epoch ]]; then
  epoch=$(od -An -N7 -tu8 /dev/urandom | tr -d ' \n')
  as_postgres psql --quiet --dbname=sync-api --command="UPDATE sync_users SET epoch = '$epoch'"
  # An invite used just before the loss would work again.
  as_postgres psql --quiet --dbname=mindmaze --command="UPDATE checkpoint SET epoch = '$epoch'" \
    --command='DELETE FROM invite WHERE used_at IS NULL'
fi
