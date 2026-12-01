#!/usr/bin/env bash
# SAML SSO end to end against a real Keycloak (no mocks). See README.md.
#
# Starts its own Postgres and Keycloak containers, builds and runs the
# gateway binary from this checkout on the host, creates the tenant and the
# console user with the gateway CLI, then drives the browser flow with
# flow.py. Tears everything down on exit (KEEP=1 keeps the containers).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
HERE="$ROOT/test/e2e/saml-keycloak"

KC_PORT="${KC_PORT:-18180}"
PG_PORT="${PG_PORT:-18432}"
GW_MCP_PORT="${GW_MCP_PORT:-28080}"
GW_API_PORT="${GW_API_PORT:-28081}"
GW_LLM_PORT="${GW_LLM_PORT:-28082}"
KC_IMAGE="${KC_IMAGE:-quay.io/keycloak/keycloak:26.3.3}"
PG_IMAGE="${PG_IMAGE:-postgres:16-alpine}"
NAME="${NAME:-gw-saml-e2e}"
TENANT="${TENANT:-saml-local}"
PROVIDER="keycloak"
KEEP="${KEEP:-0}"

WORK="$(mktemp -d "${TMPDIR:-/tmp}/gw-saml-e2e.XXXXXX")"
chmod 700 "$WORK"
GW_LOG="$WORK/gateway.log"
GW_PID=""

cleanup() {
  status=$?
  if [ -n "$GW_PID" ]; then kill "$GW_PID" 2>/dev/null || true; wait "$GW_PID" 2>/dev/null || true; fi
  if [ "$KEEP" != "1" ]; then
    docker rm -f "$NAME-kc" "$NAME-pg" >/dev/null 2>&1 || true
  else
    echo "KEEP=1: containers $NAME-kc and $NAME-pg left running"
  fi
  if [ "$status" -ne 0 ] && [ -f "$GW_LOG" ]; then
    echo "--- last 40 gateway log lines ---"; tail -n 40 "$GW_LOG"
  fi
  rm -rf "$WORK"
  exit "$status"
}
trap cleanup EXIT INT TERM

for p in "$KC_PORT" "$PG_PORT" "$GW_MCP_PORT" "$GW_API_PORT" "$GW_LLM_PORT"; do
  if lsof -nP -iTCP:"$p" -sTCP:LISTEN >/dev/null 2>&1; then
    echo "port $p is already in use; set the matching *_PORT variable" >&2; exit 2
  fi
done

rand() { openssl rand -hex 16; }
PG_PASSWORD="$(rand)"
export KC_ADMIN_PASSWORD="$(rand)"
export KC_USER_PASSWORD="Kc-$(rand)"
export GW_USER_NEW_PASSWORD="Gw-$(rand)"

echo "== containers"
docker run -d --rm --name "$NAME-pg" -p "127.0.0.1:$PG_PORT:5432" \
  -e POSTGRES_USER=gateway -e POSTGRES_PASSWORD="$PG_PASSWORD" -e POSTGRES_DB=gateway "$PG_IMAGE" >/dev/null
docker run -d --rm --name "$NAME-kc" -m 1200m -p "127.0.0.1:$KC_PORT:8080" \
  -e KC_BOOTSTRAP_ADMIN_USERNAME=admin -e KC_BOOTSTRAP_ADMIN_PASSWORD="$KC_ADMIN_PASSWORD" \
  "$KC_IMAGE" start-dev >/dev/null

echo "== build"
(cd "$ROOT" && make build-go-only >/dev/null)
GW_BIN="$ROOT/bin/gateway"

wait_for() { # name, command...
  local name="$1"; shift
  for _ in $(seq 1 90); do "$@" >/dev/null 2>&1 && return 0; sleep 2; done
  echo "$name never became ready" >&2; return 1
}
wait_for postgres docker exec "$NAME-pg" pg_isready -U gateway -d gateway
wait_for keycloak curl -sf "http://localhost:$KC_PORT/realms/master"

# Keycloak is addressed as "localhost" and the gateway as "127.0.0.1", so
# the two keep separate cookies, as two sites do in a browser.
export KC_URL="http://localhost:$KC_PORT"
export KC_REALM="gw-saml-$(openssl rand -hex 4)"
export GW_URL="http://127.0.0.1:$GW_API_PORT"
export GW_TENANT="$TENANT" SAML_PROVIDER="$PROVIDER" GW_LOG

echo "== keycloak realm"
python3 -I "$HERE/flow.py" realm

# Gateway environment (also used by the CLI subcommands).
export GATEWAY_DATABASE_HOST=127.0.0.1 GATEWAY_DATABASE_PORT="$PG_PORT" GATEWAY_DATABASE_USER=gateway
export GATEWAY_DATABASE_PASSWORD="$PG_PASSWORD" GATEWAY_DATABASE_DATABASE=gateway GATEWAY_DATABASE_SSL_MODE=disable
export GATEWAY_DATABASE_MIGRATE=true
export GATEWAY_MASTER_KEY="$("$GW_BIN" secrets genkey 2>/dev/null)"
export GATEWAY_MCP_ADDRESS="127.0.0.1:$GW_MCP_PORT" GATEWAY_API_ADDRESS="127.0.0.1:$GW_API_PORT"
export GATEWAY_LLM_PROXY_ADDRESS="127.0.0.1:$GW_LLM_PORT" GATEWAY_METRICS_DRIVER=none
export GATEWAY_SINKS_STDOUT_ENABLED=false
# The IdP runs on this machine: open the egress guard for loopback only.
export GATEWAY_EGRESS_ALLOWED_CIDRS="127.0.0.0/8,::1/128"
export GATEWAY_AUTH_SAML_PROVIDERS="$(python3 -I -c '
import json, os
gw, kc, realm = os.environ["GW_URL"], os.environ["KC_URL"], os.environ["KC_REALM"]
print(json.dumps([{
  "name": "keycloak", "display_name": "Keycloak SAML",
  "idp_metadata_url": kc + "/realms/" + realm + "/protocol/saml/descriptor",
  "acs_url": gw + "/api/v1/auth/saml/keycloak/acs",
  "tenant": os.environ["GW_TENANT"], "allowed_email_domains": ["example.com"],
  "provision": "existing", "trust_email_attribute": True,
}]))')"

echo "== tenant and console user"
"$GW_BIN" bootstrap-key -tenant "$TENANT" -platform >"$WORK/admin.key" 2>"$WORK/bootstrap.err" \
  || { cat "$WORK/bootstrap.err" >&2; exit 1; }
"$GW_BIN" create-user -tenant "$TENANT" -username alice@example.com -role admin \
  >"$WORK/temp.pw" 2>"$WORK/create-user.err" || { cat "$WORK/create-user.err" >&2; exit 1; }
GW_ADMIN_KEY="$(cat "$WORK/admin.key")"; GW_USER_TEMP_PASSWORD="$(cat "$WORK/temp.pw")"
export GW_ADMIN_KEY GW_USER_TEMP_PASSWORD
echo "tenant $TENANT, admin alice@example.com (password user)"

echo "== gateway"
"$GW_BIN" >"$GW_LOG" 2>&1 &
GW_PID=$!
wait_for gateway curl -sf "$GW_URL/api/v1/health"

echo "== flow"
python3 -I "$HERE/flow.py" run
