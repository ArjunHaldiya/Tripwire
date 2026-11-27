#!/usr/bin/env bash
# End-to-end proof for Tripwire. Brings up a COMPLETE, isolated copy of the stack (own compose
# project, own host ports, own volumes), breaks a variant for real, and checks that Tripwire acts
# (or correctly does NOT act) through the real Flagsmith flag. ~10 minutes; --quick is ~3.
#
#   bash scripts/e2e.sh            full run: pull, shared outage, kill switch, dry run
#   bash scripts/e2e.sh --quick    only stack sanity + the pull (steps 0 and 1)
#   KEEP=1 bash scripts/e2e.sh     leave the e2e stack running afterwards (for poking around)
#
# Knobs (env): COMPOSE_PROJECT (default tripwire-e2e), FLAGSMITH_PORT (8200), DEMO_APP_PORT (3201),
# PROMETHEUS_PORT (9290). It refuses to touch the demo stack ("tripwire") or Track 1 ("tripwire-track1").
# Needs: docker compose, curl, python3 (only for tiny JSON reads). bash 3.2 + BSD tools safe.
set -uo pipefail
cd "$(dirname "$0")/.."
ROOT=$(pwd)

QUICK=0; [ "${1:-}" = "--quick" ] && QUICK=1
P=${COMPOSE_PROJECT:-tripwire-e2e}
case $P in tripwire|tripwire-track1) echo "refusing to run against the live stack '$P'" >&2; exit 2;; esac
export FLAGSMITH_PORT=${FLAGSMITH_PORT:-8200} DEMO_APP_PORT=${DEMO_APP_PORT:-3201} PROMETHEUS_PORT=${PROMETHEUS_PORT:-9290}

EK=${FLAGSMITH_ENV_KEY:-tripwire-demo-env-key}                                   # fixed demo keys, see NOTES.md
TOKEN=${FLAGSMITH_ADMIN_TOKEN:-0123456789abcdef0123456789abcdef01234567}
FS=http://localhost:$FLAGSMITH_PORT
API=$FS/api/v1
APP=http://localhost:$DEMO_APP_PORT
E2E_DIR=$ROOT/.e2e                      # scratch: dry-run config copy + failure logs (gitignore this dir)
mkdir -p "$E2E_DIR"; rm -f "$E2E_DIR/e2e-logs.txt"   # no stale logs from an earlier failed run

# docker compose against the isolated project; the e2e override lets us swap Tripwire's config.
dc() { docker compose -p "$P" -f docker-compose.yml -f docker-compose.e2e.yml "$@"; }

# --- timings derived from tripwire.yaml (so retuning the demo does not break the test) -----------
dur_s() { case $1 in *m) echo $(( ${1%m} * 60 ));; *s) echo "${1%s}";; *) echo "$1";; esac; }
INTERVAL=$(dur_s "$(sed -n 's/^interval: *\([0-9a-z]*\).*/\1/p' tripwire.yaml | head -1)"); INTERVAL=${INTERVAL:-15}
WINDOW=$(dur_s "$(sed -n 's/^ *window: *\([0-9a-z]*\).*/\1/p' tripwire.yaml | head -1)"); WINDOW=${WINDOW:-60}
CHECKS=$(sed -n 's/^ *consecutive_checks: *\([0-9]*\).*/\1/p' tripwire.yaml | head -1); CHECKS=${CHECKS:-2}
PULL_MAX=120                        # the pull must land within this; ~45s is typical, <=90 is the target
DRAIN=$(( WINDOW + INTERVAL ))      # time for injected errors to age out of Tripwire's window

# --- tiny test framework -----------------------------------------------------------------------
NAMES=(); RESULTS=(); DETAILS=(); FAILED=0
say()  { printf '\n== %s\n' "$*"; }
ok()   { printf '  PASS  %s  (%s)\n' "$1" "$2"; NAMES+=("$1"); RESULTS+=(PASS); DETAILS+=("$2"); }
bad()  { printf '  FAIL  %s  (%s)\n' "$1" "$2"; NAMES+=("$1"); RESULTS+=(FAIL); DETAILS+=("$2"); FAILED=1; }
check() { if [ "$2" = 1 ]; then ok "$1" "$3"; else bad "$1" "$3"; fi; }   # check NAME 1|0 DETAIL

summary() {
  printf '\n%-44s %-5s %s\n' STEP RESULT DETAIL; printf '%s\n' "------------------------------------------------------------------------------"
  i=0; while [ $i -lt ${#NAMES[@]} ]; do printf '%-44s %-5s %s\n' "${NAMES[$i]}" "${RESULTS[$i]}" "${DETAILS[$i]}"; i=$((i+1)); done
  printf '\ne2e: %s in %ss\n' "$([ $FAILED = 0 ] && echo PASSED || echo FAILED)" "$SECONDS"
}

cleanup() {
  code=$?
  if [ $FAILED != 0 ] || [ $code != 0 ]; then
    echo; echo "== failure: last 80 log lines of tripwire / demo-app / bootstrap"
    dc logs --no-color --tail 80 tripwire demo-app bootstrap 2>&1
    dc logs --no-color > "$E2E_DIR/e2e-logs.txt" 2>&1 && echo "(full logs: $E2E_DIR/e2e-logs.txt)"
  fi
  if [ "${KEEP:-0}" = 1 ]; then echo "KEEP=1: stack left running (project $P, dashboard $FS, demo-app $APP)"
  else dc down -v --remove-orphans >/dev/null 2>&1; fi
  rm -f "$E2E_DIR/tripwire.dry.yaml"
  exit $code
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# --- helpers -----------------------------------------------------------------------------------
# probe N: ask Flagsmith what N fresh identities get. Sets PR (redesign), PC (control), PERR (failed calls).
# One identity = one GET with the environment key, exactly what an SDK does; the redesign flag value
# is the only feature_state_value equal to "redesign" in the response.
probe() {
  PR=0; PC=0; PERR=0; i=1
  while [ $i -le "$1" ]; do
    r=$(curl -sf --max-time 5 "$API/identities/?identifier=e2e-probe-$i" -H "X-Environment-Key: $EK") || { PERR=$((PERR+1)); i=$((i+1)); continue; }
    if   echo "$r" | grep -Eq '"feature_state_value": ?"redesign"'; then PR=$((PR+1))
    elif echo "$r" | grep -Eq '"feature_state_value": ?"control"';  then PC=$((PC+1)); fi
    i=$((i+1))
  done
}
inject() { curl -sf -X POST "$APP/admin/inject?variant=$1&rate=$2" >/dev/null; }   # inject VARIANT RATE
heal()   { curl -sf -X POST "$APP/admin/heal" >/dev/null; }
audit()  { dc exec -T tripwire cat /data/audit.jsonl 2>/dev/null; }
audit_lines() { audit | wc -l | tr -d ' '; }
audit_since() { audit | tail -n +$(( $1 + 1 )); }                 # audit lines written after line count $1
now_utc() { date -u +%Y-%m-%dT%H:%M:%SZ; }
# Tripwire log lines (plain text) written after timestamp $1.
logs_since() { dc logs --no-color --since "$1" tripwire 2>&1; }
until_true() {                                                    # until_true SECS CMD...: poll CMD every 3s
  t=$1; shift; s=$SECONDS
  while ! "$@"; do [ $((SECONDS - s)) -ge "$t" ] && return 1; sleep 3; done
}
# Flagsmith Admin API reads/writes via python (urllib). $1 is python code that can call req(method, path, body).
api_py() {
  FSAPI=$API TOKEN=$TOKEN EK=$EK python3 -I -c '
import json, os, urllib.request
def req(method, path, body=None):
    r = urllib.request.Request(os.environ["FSAPI"] + path, method=method,
        data=None if body is None else json.dumps(body).encode(),
        headers={"Authorization": "Token " + os.environ["TOKEN"], "Content-Type": "application/json"})
    return json.load(urllib.request.urlopen(r, timeout=10))
def L(x): return x if isinstance(x, list) else x["results"]
EK = os.environ["EK"]
pid = [p for p in req("GET", "/projects/") if p["name"] == "Tripwire Demo"][0]["id"]
def feature(name): return [f for f in L(req("GET", "/projects/%d/features/?page_size=100" % pid)) if f["name"] == name][0]
'"$1"
}
feature_tags() {   # labels of the tags on checkout_redesign
  api_py 'tags = {t["id"]: t["label"] for t in L(req("GET", "/projects/%d/tags/" % pid))}
print(" ".join(tags.get(i, "?") for i in feature("checkout_redesign")["tags"]))'
}
set_kill_switch() {   # set_kill_switch True|False: toggle the tripwire_enabled flag in this environment
  api_py 'fid = feature("tripwire_enabled")["id"]
sid = L(req("GET", "/environments/%s/featurestates/?feature=%d" % (EK, fid)))[0]["id"]
req("PATCH", "/environments/%s/featurestates/%d/" % (EK, sid), {"enabled": '"$1"'})' >/dev/null
}
tagged()      { feature_tags | grep -q 'tripwire:compromised'; }
pull_logged() { audit | grep '"action":"breach"' | grep -q '"pulled":true'; }

# =================================================================================================
say "0. bring up the isolated stack (project $P: flagsmith :$FLAGSMITH_PORT, demo-app :$DEMO_APP_PORT, prometheus :$PROMETHEUS_PORT)"
echo "timings from tripwire.yaml: interval=${INTERVAL}s window=${WINDOW}s consecutive_checks=${CHECKS}"
if dc up -d --build >"$E2E_DIR/up.log" 2>&1; then ok "stack up (docker compose up -d --build)" "all services started"
else tail -20 "$E2E_DIR/up.log"; bad "stack up (docker compose up -d --build)" "see $E2E_DIR/up.log"; exit 1; fi

up_ready() { curl -sf --max-time 3 "$APP/healthz" >/dev/null && curl -sf --max-time 3 "$FS/health/readiness" >/dev/null; }
until_true 120 up_ready && ok "demo-app /healthz + Flagsmith readiness" "both answer" || { bad "demo-app /healthz + Flagsmith readiness" "timeout"; exit 1; }
bx=$(docker inspect -f '{{.State.ExitCode}}' "$(dc ps -aq bootstrap)" 2>/dev/null)
check "bootstrap finished cleanly" "$([ "$bx" = 0 ] && echo 1 || echo 0)" "exit code $bx"

probe 40
check "both variants served (40 probes)" "$([ "$PERR" = 0 ] && [ "$PR" -ge 10 ] && [ "$PR" -le 30 ] && echo 1 || echo 0)" "redesign=$PR control=$PC errors=$PERR (want redesign 10..30)"

metrics_ok() { m=$(curl -sf "$APP/metrics") && echo "$m" | grep -Eq 'app_requests_total\{variant="control"\} [1-9]' &&
  echo "$m" | grep -Eq 'app_requests_total\{variant="redesign"\} [1-9]'; }
until_true 90 metrics_ok && ok "demo-app metrics non-zero for both variants" "app_requests_total{variant=...}" || bad "demo-app metrics non-zero for both variants" "traffic not flowing?"

code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$API/events/" -H 'Content-Type: application/json' -H "X-Environment-Key: $EK" \
  -d "{\"events\":[{\"event\":\"e2e_check\",\"identifier\":\"e2e\",\"timestamp\":$(( $(date +%s) * 1000 ))}]}")
check "events API accepts events" "$([ "$code" = 202 ] && echo 1 || echo 0)" "HTTP $code (want 202)"
events_ok() { n=$(dc exec -T postgres psql -U postgres -d flagsmith -Atc "select count(*) from experimentation_sdkexperimentationevent where event='purchase'" 2>/dev/null); [ "${n:-0}" -gt 0 ] 2>/dev/null; }
until_true 90 events_ok && ok "purchase events landed in Flagsmith's Postgres" "experimentation_sdkexperimentationevent" || bad "purchase events landed in Flagsmith's Postgres" "none after 90s"

# =================================================================================================
say "1. PULL: 40% errors in redesign -> Tripwire pulls it through the Flagsmith flag"
base=$(audit_lines)
inject redesign 0.4 || bad "inject errors" "demo-app /admin/inject failed"
start=$SECONDS; pulled=0
while [ $((SECONDS - start)) -lt $PULL_MAX ]; do
  probe 40
  if [ "$PERR" = 0 ] && [ "$PR" = 0 ] && [ "$PC" = 40 ]; then pulled=1; break; fi
  sleep 3
done
PULL_SECS=$((SECONDS - start))
check "redesign pulled to 0% (0/40 probes served redesign)" "$pulled" "took ${PULL_SECS}s (limit ${PULL_MAX}s, target <= 90s)"
[ "$pulled" = 1 ] && [ "$PULL_SECS" -gt 90 ] && echo "  note: pull slower than the 90s target"
until_true 30 tagged; check "feature tagged tripwire:compromised" "$([ $? = 0 ] && echo 1 || echo 0)" "tags: $(feature_tags)"
until_true 30 pull_logged; check "audit log has breach line with pulled:true" "$([ $? = 0 ] && echo 1 || echo 0)" "$(audit_since "$base" | grep -c '"action":"breach"') breach lines since start"
heal
# Let the injected errors age out of Tripwire's window BEFORE restoring: restoring earlier would let the
# stale errors (plus fresh redesign traffic) trigger a second, legitimate pull (seen in the first e2e run).
echo "  healed; waiting ${DRAIN}s for the errors to leave Tripwire's window before restoring..."; sleep "$DRAIN"
# Restore 50/50 the documented way (bootstrap re-sets the experiment rollout), restart Tripwire so its streaks reset.
dc run --rm bootstrap >"$E2E_DIR/restore.log" 2>&1 || tail -5 "$E2E_DIR/restore.log"
dc restart tripwire >/dev/null 2>&1
restored() { probe 40; [ "$PERR" = 0 ] && [ "$PR" -ge 10 ] && [ "$PR" -le 30 ]; }
until_true 30 restored; check "~50% served again after heal + bootstrap restore" "$([ $? = 0 ] && echo 1 || echo 0)" "redesign=$PR control=$PC of 40"

if [ $QUICK = 1 ]; then summary; [ $FAILED = 0 ]; exit $?; fi

# =================================================================================================
say "2. SHARED OUTAGE: both variants fail equally -> Tripwire must NOT pull"
sleep "$INTERVAL"   # let Tripwire see a couple of clean checks first
mark=$(now_utc); base=$(audit_lines); probe 40; before=$PR
inject redesign 0.4; inject control 0.4
wait2=$(( PULL_SECS + 40 )); [ $wait2 -lt $(( WINDOW + CHECKS * INTERVAL + 10 )) ] && wait2=$(( WINDOW + CHECKS * INTERVAL + 10 ))
echo "  both variants at 40% errors; observing ${wait2}s (a normal pull takes ${PULL_SECS}s)..."; sleep "$wait2"
probe 40
check "redesign still served during shared outage" "$([ "$PERR" = 0 ] && [ "$PR" -ge 10 ] && echo 1 || echo 0)" "redesign=$PR/40 (before: $before)"
check "no PULLED in Tripwire log / audit" "$(! logs_since "$mark" | grep -q PULLED && ! audit_since "$base" | grep -q '"pulled":true' && echo 1 || echo 0)" "no breach acted on"
# Prove the outage was really visible to Tripwire: both error rates > 20% in some audit line.
seen=$(audit_since "$base" | python3 -I -c '
import json, sys
n = 0
for l in sys.stdin:
    try: e = json.loads(l)
    except ValueError: continue
    if e.get("control_rate", 0) > 0.2 and e.get("variant_rate", 0) > 0.2: n += 1
print(n)')
check "Tripwire saw both rates > 20% (and still did not act)" "$([ "${seen:-0}" -gt 0 ] && echo 1 || echo 0)" "$seen audit lines with both rates high"
heal

# =================================================================================================
say "3. KILL SWITCH: tripwire_enabled=false -> no pull even with a broken variant"
set_kill_switch False && ok "tripwire_enabled set to false (Admin API)" "PATCH featurestate" || bad "tripwire_enabled set to false (Admin API)" "PATCH failed"
mark=$(now_utc); base=$(audit_lines)
inject redesign 0.4
wait3=$(( PULL_SECS + 30 )); [ $wait3 -lt $(( WINDOW + CHECKS * INTERVAL )) ] && wait3=$(( WINDOW + CHECKS * INTERVAL ))
echo "  redesign at 40% errors, kill switch off; observing ${wait3}s..."; sleep "$wait3"
probe 40
check "redesign still served with kill switch off" "$([ "$PERR" = 0 ] && [ "$PR" -ge 10 ] && echo 1 || echo 0)" "redesign=$PR/40"
check "log says 'kill switch off'" "$(logs_since "$mark" | grep -q 'kill switch off' && echo 1 || echo 0)" "Tripwire skipped its ticks"
check "no pull in audit while switch off" "$(! audit_since "$base" | grep -q '"pulled":true' && echo 1 || echo 0)" "no pulled:true lines"
heal
echo "  letting the window drain (${DRAIN}s, switch still off) before re-enabling..."; sleep "$DRAIN"
set_kill_switch True && ok "tripwire_enabled set back to true" "PATCH featurestate" || bad "tripwire_enabled set back to true" "PATCH failed"

# =================================================================================================
say "4. DRY RUN: mode dry_run -> breach is logged but the variant stays served"
# Copy tripwire.yaml with `mode: enforce` -> `mode: dry_run` (BSD/GNU safe) and mount it via the override.
sed 's/^\( *mode:\) *enforce.*/\1 dry_run/' tripwire.yaml > "$E2E_DIR/tripwire.dry.yaml"
grep -q 'mode: dry_run' "$E2E_DIR/tripwire.dry.yaml" || bad "dry-run config generated" "no 'mode: enforce' line found in tripwire.yaml"
export TRIPWIRE_CONFIG="$E2E_DIR/tripwire.dry.yaml"
dc up -d --no-deps --force-recreate tripwire >/dev/null 2>&1
base=$(audit_lines)
inject redesign 0.4
dry_breach() { audit_since "$base" | grep '"action":"breach"' | grep -q '"mode":"dry_run"'; }
dstart=$SECONDS
until_true "$PULL_MAX" dry_breach; check "audit has a breach line with mode dry_run" "$([ $? = 0 ] && echo 1 || echo 0)" "after $((SECONDS - dstart))s"
sleep "$INTERVAL"; probe 40
check "redesign still served after dry-run breach" "$([ "$PERR" = 0 ] && [ "$PR" -ge 10 ] && echo 1 || echo 0)" "redesign=$PR/40"
check "dry run never set pulled:true" "$(! audit_since "$base" | grep -q '"pulled":true' && echo 1 || echo 0)" "nothing acted on"
heal
unset TRIPWIRE_CONFIG
dc up -d --no-deps --force-recreate tripwire >/dev/null 2>&1   # back to the real (enforce) config

summary
[ $FAILED = 0 ]
