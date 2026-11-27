#!/usr/bin/env bash
# Tripwire bootstrap: builds everything the demo needs inside a fresh self-hosted Flagsmith,
# using only the Admin API (zero clicks). Idempotent: safe to re-run; every step is
# "find it, else create it". Runs as the `bootstrap` compose service (bash+curl+jq+psql image).
#   Re-run by hand (also restores 50/50 after Tripwire pulled a variant):
#     docker compose run --rm bootstrap
#
# Two non-obvious things this script has to know (both found by reading Flagsmith 2.295.2 source):
#  1. "Store events in the Flagsmith database" is a *postgres* warehouse connection with
#     config {"source":"flagsmith_database"}. The warehouse_type "flagsmith" (what the name
#     suggests) stays "pending_connection" forever and the events endpoint answers
#     404 "This environment does not store events in Flagsmith."
#  2. Starting an experiment zeroes the variant's allocation, so we PUT 50/50 back afterwards.
set -euo pipefail

FS=${FLAGSMITH_URL:-http://flagsmith:8000}
API=$FS/api/v1
EK=${FLAGSMITH_ENV_KEY:?FLAGSMITH_ENV_KEY required}
TOKEN=${FLAGSMITH_ADMIN_TOKEN:?FLAGSMITH_ADMIN_TOKEN required}
EMAIL=${ADMIN_EMAIL:-admin@tripwire.local}
PASSWORD=${ADMIN_PASSWORD:-Tripwire-demo-1}

say() { printf '[bootstrap] %s\n' "$*"; }
die() { printf '[bootstrap] ERROR: %s\n' "$*" >&2; exit 1; }

# Some list endpoints return a bare array, others {"results":[...]}. jq: use `L[]` to iterate either.
JQ_L='def L: if type=="array" then . else .results end;'

# call METHOD URL [JSON_BODY] [extra curl args...]: prints the response body, dies on HTTP >= 400.
# Auth: the admin token for Admin API calls; pass -H "X-Environment-Key: .." for SDK calls.
call() {
  local method=$1 url=$2 body=${3:-} out code
  [ $# -ge 3 ] && shift 3 || shift 2
  out=$(mktemp)
  if [ -n "$body" ]; then
    code=$(curl -sS -o "$out" -w '%{http_code}' -X "$method" "$url" -H 'Content-Type: application/json' \
      -H "Authorization: Token $TOKEN" "$@" -d "$body")
  else
    code=$(curl -sS -o "$out" -w '%{http_code}' -X "$method" "$url" -H "Authorization: Token $TOKEN" "$@")
  fi
  if [ "$code" -ge 400 ]; then
    cat "$out" >&2; echo >&2
    rm -f "$out"; die "$method $url -> HTTP $code"
  fi
  cat "$out"; rm -f "$out"
}

# --- 0. wait for Flagsmith (the API serves SPA HTML for a few seconds after start) ------------
say "waiting for Flagsmith at $FS"
for i in $(seq 1 90); do
  if curl -sf "$FS/health/readiness" >/dev/null 2>&1 &&
     curl -s "$API/projects/" | jq -e . >/dev/null 2>&1; then break; fi
  [ "$i" = 90 ] && die "Flagsmith did not become ready"
  sleep 2
done

# --- 1. admin user + a fixed admin token -------------------------------------------------------
# Register (open registration works on a fresh stack); on re-runs registration fails, so log in.
# Then pin the token's value to $FLAGSMITH_ADMIN_TOKEN so every container knows it up front.
reg=$(jq -n --arg e "$EMAIL" --arg p "$PASSWORD" \
  '{email:$e,first_name:"Tripwire",last_name:"Admin",password:$p,re_password:$p}')
curl -s -o /dev/null -X POST "$API/auth/users/" -H 'Content-Type: application/json' -d "$reg" || true
login=$(jq -n --arg e "$EMAIL" --arg p "$PASSWORD" '{email:$e,password:$p}')
login_resp=$(curl -s -X POST "$API/auth/login/" -H 'Content-Type: application/json' -d "$login")
generated=$(echo "$login_resp" | jq -r '.key // empty')
[ -n "$generated" ] || die "cannot register or log in as $EMAIL (wrong ADMIN_PASSWORD for an existing stack? run scripts/reset.sh). Response: $login_resp"
if [ "$generated" != "$TOKEN" ]; then
  # (psql only interpolates :'var' for stdin, not -c; both values are hex so quoting is safe)
  echo "UPDATE authtoken_token SET key = :'k' WHERE key = :'old'" |
    psql -q -v ON_ERROR_STOP=1 -v k="$TOKEN" -v old="$generated"
  say "admin token pinned to FLAGSMITH_ADMIN_TOKEN"
fi
call GET "$API/organisations/" >/dev/null   # proves the pinned token works

# --- 2. organisation, project, environment ----------------------------------------------------
ORG=$(call GET "$API/organisations/" | jq '[.results[] | select(.name=="Tripwire")][0].id // empty')
[ -n "$ORG" ] || ORG=$(call POST "$API/organisations/" '{"name":"Tripwire"}' | jq .id)
say "organisation $ORG"

PROJ=$(call GET "$API/projects/?organisation=$ORG" | jq '[.[] | select(.name=="Tripwire Demo")][0].id // empty')
[ -n "$PROJ" ] || PROJ=$(call POST "$API/projects/" "{\"name\":\"Tripwire Demo\",\"organisation\":$ORG}" | jq .id)
say "project $PROJ"

# The environment is created with api_key = $EK, which makes the SDK key deterministic.
if ! ENVJSON=$(call GET "$API/environments/$EK/" 2>/dev/null); then
  ENVJSON=$(call POST "$API/environments/" \
    "$(jq -n --arg k "$EK" --argjson p "$PROJ" '{name:"Production",project:$p,api_key:$k}')")
fi
ENVID=$(echo "$ENVJSON" | jq .id)
say "environment $ENVID (key $EK)"

# --- 3. warehouse: events stored in Flagsmith's own Postgres (see note 1 above) ----------------
if [ "$(call GET "$API/environments/$EK/warehouse-connections/" | jq "$JQ_L"' [L[] | select(.config.source=="flagsmith_database")] | length')" = 0 ]; then
  call POST "$API/environments/$EK/warehouse-connections/" \
    '{"warehouse_type":"postgres","config":{"source":"flagsmith_database"}}' >/dev/null
fi
say "warehouse: Flagsmith database"

# --- 4. flags ----------------------------------------------------------------------------------
feature_id() { call GET "$API/projects/$PROJ/features/?page_size=100" | jq --arg n "$1" '[.results[] | select(.name==$n)][0].id // empty'; }

FID=$(feature_id checkout_redesign)
if [ -z "$FID" ]; then
  # Base value "control" + one option "redesign" at 50%: control is the remainder (50%).
  FID=$(call POST "$API/projects/$PROJ/features/" '{"name":"checkout_redesign","type":"MULTIVARIATE","default_enabled":true,"initial_value":"control","multivariate_options":[{"type":"unicode","string_value":"redesign","default_percentage_allocation":50,"key":"redesign"}]}' | jq .id)
fi
say "flag checkout_redesign $FID"

if [ -z "$(feature_id tripwire_enabled)" ]; then
  call POST "$API/projects/$PROJ/features/" '{"name":"tripwire_enabled","default_enabled":true}' >/dev/null
fi
say "flag tripwire_enabled"

# --- 5. metric + experiment --------------------------------------------------------------------
MID=$(call GET "$API/environments/$EK/experiment-metrics/" | jq "$JQ_L"' [L[] | select(.name=="purchase")][0].id // empty')
if [ -z "$MID" ]; then
  MID=$(call POST "$API/environments/$EK/experiment-metrics/" \
    '{"name":"purchase","aggregation":"count","direction":"up","definition":{"version":1,"event":"purchase"}}' | jq .id)
fi
say "metric purchase $MID"

OPT=$(call GET "$API/projects/$PROJ/features/$FID/" | jq '.multivariate_options[] | select(.string_value=="redesign") | .id')
# The SDKs only emit the $flag_exposure event when the served option has a `key`. Creating the
# option with "key" is ignored by the API, so set it afterwards (PUT; PATCH returns 500).
if [ "$(call GET "$API/projects/$PROJ/features/$FID/mv-options/$OPT/" | jq -r '.key // empty')" != redesign ]; then
  call PUT "$API/projects/$PROJ/features/$FID/mv-options/$OPT/" \
    "{\"feature\":$FID,\"type\":\"unicode\",\"string_value\":\"redesign\",\"default_percentage_allocation\":50,\"key\":\"redesign\"}" >/dev/null
  say "mv option redesign: key set (needed for exposure events)"
fi
XID=$(call GET "$API/environments/$EK/experiments/" | jq "$JQ_L"' [L[] | select(.name=="checkout_redesign_test")][0].id // empty')
if [ -z "$XID" ]; then
  XID=$(call POST "$API/environments/$EK/experiments/" "$(jq -n --argjson f "$FID" --arg m "$MID" --argjson o "$OPT" '{
    feature:$f, name:"checkout_redesign_test",
    hypothesis:"The redesigned checkout lifts purchase rate from 10% to 13%",
    metrics:[{metric:$m, expected_direction:"increase"}],
    experiment_rollout:{enabled:true, rollout_percentage:100,
      feature_state_value:{type:"string",value:"control"},
      multivariate_feature_state_values:[{multivariate_feature_option:$o, percentage_allocation:50}]}}')" | jq .id)
fi
STATUS=$(call GET "$API/environments/$EK/experiments/$XID/" | jq -r .status)
if [ "$STATUS" != "running" ]; then
  call POST "$API/environments/$EK/experiments/$XID/start/" '{}' >/dev/null
fi
say "experiment checkout_redesign_test $XID (running)"

# --- 6. assert 50/50 ----------------------------------------------------------------------------
# Once an experiment is running, the LIVE split is held by the experiment rollout, not by the
# environment-default feature state (starting the experiment also zeroes the allocation).
# So the rollout PATCH is what really pulls or restores a variant; Tripwire uses the same call.
call PATCH "$API/environments/$EK/experiments/$XID/rollout/" "$(jq -n --argjson o "$OPT" '{
  enabled:true, rollout_percentage:100, feature_state_value:{type:"string",value:"control"},
  multivariate_feature_state_values:[{multivariate_feature_option:$o, percentage_allocation:50}]}')" >/dev/null
# Keep the environment-default feature state in agreement (PUT needs the mv value id; PATCH does nothing).
FS_JSON=$(call GET "$API/environments/$EK/featurestates/?feature=$FID" | jq "$JQ_L"' L[0]')
FSID=$(echo "$FS_JSON" | jq .id)
BODY=$(echo "$FS_JSON" | jq --argjson f "$FID" --argjson e "$ENVID" '{
  feature:$f, environment:$e, enabled:true, feature_state_value:"control",
  multivariate_feature_state_values:[.multivariate_feature_state_values[] | {id, multivariate_feature_option, percentage_allocation:50}]}')
call PUT "$API/environments/$EK/featurestates/$FSID/" "$BODY" >/dev/null
say "checkout_redesign allocation set to control 50 / redesign 50 (experiment rollout + default)"

# --- 7. verify the SERVED split (what SDK users actually get), not the stored config -------------
c=0; r=0
for i in $(seq 1 60); do
  v=$(curl -s "$API/identities/?identifier=probe-$i" -H "X-Environment-Key: $EK" |
      jq -r '.flags[] | select(.feature.name=="checkout_redesign") | .feature_state_value')
  case $v in control) c=$((c+1));; redesign) r=$((r+1));; esac
done
say "served split over 60 identities: control=$c redesign=$r"
[ "$r" -ge 15 ] && [ "$r" -le 45 ] || die "expected roughly 50/50 served (got redesign=$r of 60)"

# SDK events endpoint must accept events (timestamp is in MILLISECONDS).
ts=$(( $(date +%s) * 1000 ))
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$API/events/" -H 'Content-Type: application/json' \
  -H "X-Environment-Key: $EK" \
  -d "{\"events\":[{\"event\":\"bootstrap_check\",\"identifier\":\"bootstrap\",\"timestamp\":$ts}]}")
[ "$code" = 202 ] || die "events endpoint returned HTTP $code (expected 202)"
say "events endpoint accepts events (202)"
say "done. Dashboard: ${DASHBOARD_URL:-http://localhost:8000}  login $EMAIL / $PASSWORD"
