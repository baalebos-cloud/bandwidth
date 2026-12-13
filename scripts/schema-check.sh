#!/usr/bin/env bash
# Fails if db/schema.sql (the human-readable snapshot) drifts from the
# schema that control-plane/migrations produce. Runs entirely inside the
# compose Postgres container, so host tool versions don't matter.
set -euo pipefail
cd "$(dirname "$0")/.."
COMPOSE="${COMPOSE:-docker compose}"
PGUSER_=bandwidth
PW="${POSTGRES_PASSWORD:-bandwidth_local_only}"

$COMPOSE up -d --wait postgres
psql_() { $COMPOSE exec -T postgres psql -v ON_ERROR_STOP=1 -q -U "$PGUSER_" "$@"; }

for db in schema_check_snapshot schema_check_migrated; do
  psql_ -d postgres -c "DROP DATABASE IF EXISTS $db;" -c "CREATE DATABASE $db;"
done

psql_ -d schema_check_snapshot -c "CREATE EXTENSION IF NOT EXISTS pgcrypto;"
psql_ -d schema_check_snapshot < db/schema.sql
$COMPOSE run --rm -e DATABASE_URL="postgres://$PGUSER_:$PW@postgres:5432/schema_check_migrated?sslmode=disable" migrate >/dev/null

dump() {
  $COMPOSE exec -T postgres pg_dump -U "$PGUSER_" -d "$1" --schema-only --no-owner --no-privileges \
    --exclude-table=schema_migrations | grep -vE '^(--|SET |SELECT pg_catalog|\\(un)?restrict )' | sed '/^$/d'
}
if diff -u <(dump schema_check_snapshot) <(dump schema_check_migrated); then
  echo "schema-check: db/schema.sql matches the migrations"
else
  echo "schema-check: FAILED. db/schema.sql and control-plane/migrations disagree (diff above)."
  echo "Add a migration for your change AND update db/schema.sql to match."
  exit 1
fi
