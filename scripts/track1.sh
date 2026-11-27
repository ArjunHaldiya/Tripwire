#!/usr/bin/env bash
# Long-running Track 1 experiment: a second, independent copy of the stack (compose project
# "tripwire-track1") that runs next to the demo stack without clashing.
#   - own volumes/containers, host ports Flagsmith 8100, demo-app 3101
#   - NO tripwire and NO prometheus services: nothing ever pulls or breaks a variant
#   - traffic: 15 RPS over 50000 identities, purchase 10% (control) vs 13% (redesign)
#   - restart: unless-stopped, so it survives Docker restarts
# Usage: scripts/track1.sh up|down|status|logs [service]|results|refresh
# Results are computed on demand (POST .../results/refresh/, at most once per 5 min), not on a schedule,
# so run `refresh` before `results` (the dashboard's Experiments page triggers it too).
set -euo pipefail
cd "$(dirname "$0")/.."

export FLAGSMITH_PORT=8100 DEMO_APP_PORT=3101 PROMETHEUS_PORT=9190
export RPS=15 IDENTITIES=50000 P_PURCHASE_CONTROL=0.10 P_PURCHASE_REDESIGN=0.13
dc() { docker compose -p tripwire-track1 -f docker-compose.yml -f docker-compose.track1.yml "$@"; }
SERVICES="postgres migrate-db flagsmith flagsmith-task-processor bootstrap demo-app traffic"
PSQL() { dc exec -T postgres psql -U postgres -d flagsmith "$@"; }

case "${1:-}" in
  up)     dc up -d --build $SERVICES
          echo "Flagsmith dashboard: http://localhost:8100  demo-app: http://localhost:3101" ;;
  down)   dc down ;;   # keeps volumes (data survives). Add -v by hand to wipe the experiment.
  status) dc ps --format 'table {{.Service}}\t{{.Status}}'
          PSQL -c "select event, value, count(*), count(distinct identifier) as identities from experimentation_sdkexperimentationevent where event in ('\$flag_exposure','purchase') group by 1,2 order by 1,2" ;;
  logs)   shift; dc logs --tail 20 "$@" ;;
  results) curl -s "http://localhost:8100/api/v1/environments/${FLAGSMITH_ENV_KEY:-tripwire-demo-env-key}/experiments/1/results/" \
             -H "Authorization: Token ${FLAGSMITH_ADMIN_TOKEN:-0123456789abcdef0123456789abcdef01234567}" ;;
  refresh) curl -s -o /dev/null -w 'refresh HTTP %{http_code}\n' -X POST "http://localhost:8100/api/v1/environments/${FLAGSMITH_ENV_KEY:-tripwire-demo-env-key}/experiments/1/results/refresh/" \
             -H "Authorization: Token ${FLAGSMITH_ADMIN_TOKEN:-0123456789abcdef0123456789abcdef01234567}" -H 'Content-Type: application/json' -d '{}' ;;
  *) echo "usage: $0 up|down|status|logs [service]|results|refresh" >&2; exit 2 ;;
esac
