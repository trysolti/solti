#!/usr/bin/env bash
# run-integration.sh — bootstrap + server integration tests against a
# disposable postgres:18 container (solti-oss spec §5/§6; G-BOOT).
# Boots the container, waits for readiness, runs the integration-tagged
# Go tests, and ALWAYS cleans the container up (even on test failure).

set -euo pipefail

CONTAINER=solti-int-pg-$$
REDIS=solti-int-redis-$$
PORT=${SOLTI_INT_PG_PORT:-15432}
REDIS_PORT=${SOLTI_INT_REDIS_PORT:-16379}
DSN="postgres://postgres:postgres@127.0.0.1:${PORT}/solti?sslmode=disable"
REDIS_ADDR="redis://127.0.0.1:${REDIS_PORT}/"

cleanup() {
  docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  docker rm -f "$REDIS" >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "run-integration: starting $CONTAINER (postgres:18 on 127.0.0.1:$PORT)"
docker run -d --rm --name "$CONTAINER" \
  -e POSTGRES_PASSWORD=postgres \
  -e POSTGRES_DB=solti \
  -p "127.0.0.1:${PORT}:5432" \
  postgres:18 >/dev/null

echo "run-integration: starting $REDIS (redis:8-alpine on 127.0.0.1:$REDIS_PORT — §8/§10.2)"
docker run -d --rm --name "$REDIS" \
  -p "127.0.0.1:${REDIS_PORT}:6379" \
  redis:8-alpine >/dev/null

echo "run-integration: waiting for postgres readiness"
for i in $(seq 1 60); do
  if docker exec "$CONTAINER" pg_isready -U postgres -d solti >/dev/null 2>&1; then
    break
  fi
  if [ "$i" -eq 60 ]; then
    echo "run-integration: postgres did not become ready in time" >&2
    exit 1
  fi
  sleep 0.5
done

echo "run-integration: waiting for redis readiness"
for i in $(seq 1 60); do
  if docker exec "$REDIS" redis-cli ping >/dev/null 2>&1; then
    break
  fi
  if [ "$i" -eq 60 ]; then
    echo "run-integration: redis did not become ready in time" >&2
    exit 1
  fi
  sleep 0.5
done

echo "run-integration: running integration tests"
cd "$(git rev-parse --show-toplevel)"
# -p 1: the PG-backed packages migrate/truncate the same database — run
# sequentially to avoid DDL races (pg_type duplicate key on concurrent
# CREATE EXTENSION).
SOLTI_TEST_BOOTSTRAP_DSN="$DSN" SOLTI_TEST_REDIS_ADDR="$REDIS_ADDR" \
  go test -tags=integration -count=1 -p 1 \
  ./api/internal/auth/... ./api/internal/bootstrap/... ./api/internal/server/... \
  ./scheduler/loop/... ./session-gateway/... "$@"
