#!/usr/bin/env bash
# Tear the whole demo down to a clean slate: containers, volumes (Flagsmith DB, Prometheus data,
# Tripwire audit log). Next `docker compose up -d --build` re-bootstraps from scratch.
set -euo pipefail
cd "$(dirname "$0")/.."
docker compose down -v --remove-orphans
rm -rf data
echo "clean. start again with: docker compose up -d --build"
