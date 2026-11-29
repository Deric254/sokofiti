#!/usr/bin/env bash
# End-to-end smoke test against the running local stack (start it first: make up, or the core services).
# Exercises the real path a user takes: signed event -> ingest -> log -> materializer -> SQL, then
# OTP signup, an authenticated read, refresh-token rotation, and a rejected bad event.
# Set EXTENDED=1 to also check the scheduler and analytics health endpoints.
set -euo pipefail
cd "$(dirname "$0")/.."

API=${API:-http://localhost:8082}
INGEST=${INGEST:-http://localhost:8080}
MAT=${MAT:-http://localhost:8081}

fail() { echo "SMOKE FAIL: $*" >&2; exit 1; }
step() { echo "--- $*"; }

wait_for() { # url label tries
  local i
  for i in $(seq 1 "${3:-60}"); do
    if curl -fsS -o /dev/null "$1" 2>/dev/null; then echo "ok: $2"; return 0; fi
    sleep 2
  done
  fail "$2 did not become ready ($1)"
}

set -a; . ./.env; set +a

step "services answer"
wait_for "$INGEST/readyz" "ingest"
wait_for "$API/readyz" "api"
if [ "${EXTENDED:-0}" = "1" ]; then
  wait_for "http://localhost:8084/healthz" "scheduler"
  wait_for "http://localhost:8085/healthz" "analytics"
fi

step "a signed event reaches derived state"
ID=$(python3 -c 'import uuid; print(uuid.uuid4())')
PHONE_EV="+2547$(printf '%08d' $(( (RANDOM * 32768 + RANDOM) % 100000000 )))"
EV=$(cd backend && go run ./cmd/sokotool sign user.created "$ID" "{\"phone\":\"$PHONE_EV\",\"display_name\":\"Smoke\"}")
code=$(curl -s -o /dev/null -w '%{http_code}' -XPOST "$INGEST/v1/events" -H 'Content-Type: application/json' -d "$EV")
[ "$code" = "202" ] || fail "ingest answered $code to a valid signed event, want 202"
for _ in $(seq 1 30); do
  code=$(curl -s -o /dev/null -w '%{http_code}' "$MAT/v1/state/users/$ID" -H "Authorization: Bearer $INTERNAL_API_TOKEN")
  [ "$code" = "200" ] && break
  sleep 1
done
[ "$code" = "200" ] || fail "materializer never produced the user (last status $code)"
echo "ok: event applied"

step "a bad event is rejected"
code=$(curl -s -o /dev/null -w '%{http_code}' -XPOST "$INGEST/v1/events" -H 'Content-Type: application/json' -d '{}')
case "$code" in 4??) echo "ok: rejected with $code" ;; *) fail "ingest answered $code to an empty event, want 4xx" ;; esac

step "OTP signup, authenticated read, refresh"
PHONE="0791$(printf '%06d' $(( (RANDOM * 32768 + RANDOM) % 1000000 )))"
code=$(curl -s -o /dev/null -w '%{http_code}' -XPOST "$API/v1/auth/otp" -H 'Content-Type: application/json' -d "{\"phone\":\"$PHONE\"}")
[ "$code" = "202" ] || fail "otp request answered $code, want 202"
OTP=""
for _ in $(seq 1 15); do
  OTP=$(docker compose logs api --since 2m 2>&1 | grep -o 'Your SokoFiti code is [0-9]\{6\}' | tail -1 | grep -o '[0-9]\{6\}' || true)
  [ -n "$OTP" ] && break
  sleep 1
done
[ -n "$OTP" ] || fail "no OTP appeared in the api log"
SIGNUP=$(curl -sS -w '\n%{http_code}' -XPOST "$API/v1/auth/signup" -H 'Content-Type: application/json' \
  -d "{\"phone\":\"$PHONE\",\"code\":\"$OTP\",\"display_name\":\"Smoke Test\",\"accept_terms\":true}")
code=$(printf '%s' "$SIGNUP" | tail -n1)
[ "$code" = "201" ] || fail "signup answered $code, want 201: $(printf '%s' "$SIGNUP" | head -n -1)"
BODY=$(printf '%s' "$SIGNUP" | head -n -1)
ACCESS=$(printf '%s' "$BODY" | python3 -c 'import sys,json; print(json.load(sys.stdin)["tokens"]["access_token"])')
REFRESH=$(printf '%s' "$BODY" | python3 -c 'import sys,json; print(json.load(sys.stdin)["tokens"]["refresh_token"])')
for _ in $(seq 1 15); do
  code=$(curl -s -o /dev/null -w '%{http_code}' "$API/v1/auth/me" -H "Authorization: Bearer $ACCESS")
  [ "$code" = "200" ] && break
  sleep 1
done
[ "$code" = "200" ] || fail "/v1/auth/me answered $code with a fresh token, want 200"
code=$(curl -s -o /dev/null -w '%{http_code}' -XPOST "$API/v1/auth/refresh" -H 'Content-Type: application/json' -d "{\"refresh_token\":\"$REFRESH\"}")
[ "$code" = "200" ] || fail "refresh answered $code, want 200"
echo "ok: signup, /me and refresh"

step "every event reached the log (outbox drained) and no event was refused"
pg() { docker compose exec -T postgres psql -U postgres -d sokofiti -Atc "$1"; }
left=""
for _ in $(seq 1 30); do
  left=$(pg "SELECT count(*) FROM outbox WHERE sent_at IS NULL AND dead_at IS NULL" | tr -d '[:space:]')
  [ "$left" = "0" ] && break
  sleep 1
done
[ "$left" = "0" ] || fail "$left outbox event(s) were never published to the log"
dead=$(pg "SELECT count(*) FROM outbox WHERE dead_at IS NOT NULL" | tr -d '[:space:]')
[ "$dead" = "0" ] || fail "$dead outbox event(s) were refused by ingest (see: SELECT id, last_error FROM outbox WHERE dead_at IS NOT NULL)"
echo "ok: outbox drained"

step "database invariants hold"
( cd backend && DATABASE_URL="postgres://postgres:${POSTGRES_PASSWORD}@localhost:5432/sokofiti?sslmode=disable" go run ./cmd/sokotool invariants ) \
  || fail "the invariant checker reported violations (output above)"

echo "SMOKE PASS"
