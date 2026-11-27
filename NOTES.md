# NOTES

## Step 0 findings (verified against Flagsmith 2.295.2, Thu Nov 26 2026)

**Images:** `docker.flagsmith.com/flagsmith/flagsmith:2.295.2` (also `flagsmith/flagsmith:2.295.2` on Docker Hub) is multi-arch and runs natively on arm64. `postgres:15.5-alpine` is multi-arch too. Upstream compose (`Flagsmith/flagsmith@v2.295.2/docker-compose.yml`) has services `postgres`, `migrate-db` (command `migrate`), `flagsmith` (command `serve`, port 8000) and `flagsmith-task-processor` (command `run-task-processor`). Env: `EXPERIMENTATION_ENABLED=true`, `TASK_RUN_METHOD=TASK_PROCESSOR`, `USE_POSTGRES_FOR_ANALYTICS=true`, `DATABASE_URL`, `DJANGO_SECRET_KEY`, `WAREHOUSE_CREDENTIALS_SECRET`, `FLAGSMITH_DOMAIN`, `DJANGO_ALLOWED_HOSTS=*`.
Health: `GET /health/readiness`, `/health/liveness` (the API returns the SPA HTML for a few seconds right after start).
OpenAPI: `GET /api/v1/swagger.json` (Swagger UI at `/api/v1/docs/`).

**Everything below is scriptable, no UI clicks.** `B=http://localhost:8000/api/v1`, auth header `Authorization: Token <key>`.

| Step | Call |
|---|---|
| First admin user | `POST $B/auth/users/` `{"email","first_name","last_name","password","re_password"}`. Returns `key`. Open registration works on a fresh stack. |
| Login (idempotent re-run) | `POST $B/auth/login/` `{"email","password"}` returns `{"key"}`. This is the Admin API token (`Authorization: Token ...`). |
| Org | `POST $B/organisations/` `{"name"}` |
| Project | `POST $B/projects/` `{"name","organisation":<id>}` |
| Environment | `POST $B/environments/` `{"name","project":<id>}`. Response `api_key` is the **environment key** (SDK key); it is also the `{environment_api_key}` in URL paths. |
| Warehouse | `POST $B/environments/{ek}/warehouse-connections/` `{"warehouse_type":"flagsmith","name":"Flagsmith database"}` returns status `created`. **See open issue 1.** |
| MV flag | `POST $B/projects/{pid}/features/` `{"name":"checkout_redesign","type":"MULTIVARIATE","default_enabled":true,"initial_value":"control","multivariate_options":[{"type":"unicode","string_value":"redesign","default_percentage_allocation":50}]}` |
| Boolean flag | `POST $B/projects/{pid}/features/` `{"name":"tripwire_enabled","default_enabled":true}` |
| Metric | `POST $B/environments/{ek}/experiment-metrics/` `{"name":"purchase","aggregation":"count","direction":"up","definition":{"version":1,"event":"purchase"}}`. Enums: aggregation `count\|sum\|mean\|occurrence`, direction `up\|down\|informational`. |
| Experiment | `POST $B/environments/{ek}/experiments/` `{"feature":<fid>,"name","hypothesis","metrics":[{"metric":"<metric id as string>","expected_direction":"increase"}],"experiment_rollout":{"enabled":true,"rollout_percentage":100,"feature_state_value":{"type":"string","value":"control"},"multivariate_feature_state_values":[{"multivariate_feature_option":<opt id>,"percentage_allocation":50}]}}`. `experiment_rollout` is required. |
| Start experiment | `POST $B/environments/{ek}/experiments/{id}/start/`. Also `/pause/`, `/complete/`, `/rollout/`, `/results/`, `/results/refresh/`, `/exposures/`. **See open issue 2.** |
| Tag | `POST $B/projects/{pid}/tags/` `{"label":"tripwire:compromised","color":"#EF4444","project":<pid>}`, then `PATCH $B/projects/{pid}/features/{fid}/` `{"tags":[<tag ids>]}` (replaces the tag list, so read existing tags first and merge). |

### Core Tripwire action: change variant allocation
`GET $B/environments/{ek}/featurestates/?feature=<fid>` returns the feature state with `multivariate_feature_state_values: [{id, multivariate_feature_option, percentage_allocation}]`.
**Working call:** `PUT $B/environments/{ek}/featurestates/{fs_id}/` with the full body `{"feature":<fid>,"environment":<envid>,"enabled":true,"feature_state_value":"control","multivariate_feature_state_values":[{"id":<mv value id>,"multivariate_feature_option":<opt id>,"percentage_allocation":0}]}`.
Gotchas: the **`id` of the mv value is required** (without it: 400 "already exists"). `PATCH` on the same URL returns 200 but silently does nothing. `PUT /features/featurestates/{id}/` wants `feature_state_value` as a dict `{"type":"unicode","string_value":..}`.
Effect is **immediate**: `GET $B/identities/?identifier=x` with `X-Environment-Key` served `control` to all 10 test identities right after setting redesign to 0. It also works while the experiment is `running`.
Model: "control" is the flag's base value (`initial_value`) and gets the remainder of the percentage. Only non-control variants are MV options. Setting the redesign option to 0 means control absorbs 100%.

### Events
`POST $B/events/` with header `X-Environment-Key: <ek>` and body `{"events":[{"event":"purchase","feature_name":"checkout_redesign","identifier":"user-1","timestamp":<unix MILLISECONDS int>,"value":1,"traits":{},"metadata":{}}]}`. Required: `event`, `timestamp`. Success is 202. Table: `experimentation_sdkexperimentationevent`.

### Guardrails
Experiments only have `metrics` with `expected_direction` (`increase|decrease|not_increase|not_decrease`). **No guardrail or auto-stop** field exists in the 2.295.2 schema, so the pitch stands. (There is `pause` and `complete` and `rollout` with decision `control|variant|disable`, but they are manual calls. Worth mentioning in the README as the nearest feature.)

## Open issues (as of end of Step 0)
1. **Events rejected: `404 "This environment does not store events in Flagsmith."`** The `flagsmith` warehouse connection stays `status: "pending_connection"` even after `POST .../warehouse-connections/{id}/test-warehouse-connection/`; the task processor logs show nothing. Need to find what flips it to connected (maybe a task-processor job, a config field, or an env var) or whether the dashboard does something different.
2. **Starting an experiment sets the redesign option's `percentage_allocation` to 0.0** (the response shows `default_percentage_allocation: 0.0`). A later `PUT` back to 50 sticks while running. So bootstrap must re-assert 50/50 after `start`.

## Environment notes
- Host Node is broken (missing `libsimdjson.30.dylib`); everything Node runs in containers.
- Docker Desktop was not running at the start; it was launched with `open -a Docker`.
- Go 1.27.4 on host, arm64.

## Flagsmith feedback
- Metric `definition` is untyped in the OpenAPI schema; the only way to discover the shape (`{"version":1,"event":...}`) was trial-and-error on validation messages.
- `PATCH /environments/{ek}/featurestates/{id}/` returns 200 and ignores `multivariate_feature_state_values` silently.
- The mv value `id` is required on PUT, otherwise the error is a confusing uniqueness violation.
- Starting an experiment resets the variant allocation to 0.
- The warehouse connection stays `pending_connection` with no status detail.
- API serves the SPA HTML for several seconds after the container reports started.
- Go SDK (`flagsmith-go-client/v5` v5.7.0): `WithBaseURL` must end with `/` (it concatenates `flags/`), otherwise you get a confusing 404; with no default handler a failed or missing flag returns an error rather than a silent `false`, which is what lets Tripwire fail safe. Requires Go 1.25 (bumps `go.mod`), and pulls in resty. Request timeout is configurable but the init log line still prints the 10s default; `WithRequestTimeout` panics if combined with a custom HTTP client. The SDK evaluates environment flags remotely with only the env key, which is perfect for a kill switch.
- `GET /projects/{id}/features/?search=` is a substring match (searching `checkout_redesign` also returns `checkout_redesign_v2`), so exact-name matching must be done client side. The `featurestates/?feature=` list can also include segment/identity overrides.

## Tripwire-core notes

Statistics (for README reuse), implemented in `tripwire/internal/decide`:
- Each arm's true error rate gets a uniform-prior Beta posterior: `p ~ Beta(1 + errors, 1 + successes)`, where `successes = total - errors`, over the last `window`.
- Tripwire estimates `P(p_variant > p_control)` by Monte Carlo (20,000 draws; Beta sampled as `X/(X+Y)` with Marsaglia-Tsang Gamma draws; seeded RNG in tests).
- A check is a *breach* iff `P >= threshold` (default 0.95) and, if `min_relative_increase` is set, `(rate_variant - rate_control) / rate_control >= min_relative_increase`.
- Action needs `consecutive_checks` breaches in a row (default 2); a clean check or a below-`min_samples_per_variant` check resets the streak. After acting, the (experiment, variant) is in `cooldown`.
- Shared outages: if control and variant fail equally, `P` is about 0.5, far below 0.95, so nothing is pulled. That is why Tripwire compares against control instead of using an absolute error threshold.
- Prometheus rejects Go's `2m0s`; `source.FormatWindow` renders windows as whole seconds (`120s`). Empty or NaN query results count as 0 samples (so they are skipped, not errors).
- Packages use `math/rand/v2` (`*rand.Rand`, e.g. `rand.New(rand.NewPCG(seed1, seed2))`).

## Traffic notes

`traffic/src/traffic.js`: zero-dependency Node 20 load generator (image `traffic/Dockerfile`). Hits `GET /checkout?user=user-N` (random identity among `IDENTITIES`), reads `X-Variant`, and on a 200 may `POST /purchase?user=...`.

Knobs (env, defaults): `TARGET_URL=http://demo-app:3000`, `RPS=20`, `IDENTITIES=1000`, `P_PURCHASE_CONTROL=0.10`, `P_PURCHASE_REDESIGN=0.13`, `DURATION_SECONDS=0` (forever), `WAIT_FOR_TARGET=true` (polls `/healthz` up to 120s).

- Conversion model: each identity gets one fixed random roll; it buys iff roll < p(variant it is served) and only once per run. So true per-identity rates are exactly 10% / 13%. Restarting the generator resets this (identities can buy again in the experiment).
- Expected counts at the default 20 RPS (about 10 per variant per second): about 1200 checkout requests per variant per 2m window (about 600 per variant per 1m). That is 6x the default `min_samples_per_variant: 200`, so Tripwire has enough samples after about 25s. At 50 RPS: about 3000 per variant per 2m.
- With 1000 identities (about 500 per variant) distinct purchasers saturate near 50 control / 65 redesign after a few minutes; raise `IDENTITIES` (e.g. 5000) for a longer-running Track 1 experiment with more unique exposures.
- Measured against a mock app: 20 RPS target gave 19.9-20.1 achieved, 50 RPS gave 49.9-50.1; variant split about 50/50; purchase rate about 10% / 13% of unique identities (noisy with few hundred identities). Target down: counts network errors, backs off up to 2s, never crashes. SIGTERM exits immediately with a final stats line.
- Stats line every 10s: requests, rps, 5xx, neterr, per-variant counts, purchases (purchasers/unique identities per variant).

## Tripwire-glue notes

Files: `tripwire/internal/flagsmith/` (Admin API client + tests), `tripwire/cmd/tripwire/{main,loop}.go` (+ `loop_test.go`), `tripwire/Dockerfile`, `tripwire.yaml`.

- **Flagsmith Go SDK:** `github.com/Flagsmith/flagsmith-go-client/v5` v5.7.0 (v6/v7 do not exist). It forces `go 1.25.0` in `go.mod`, so the Dockerfile uses `golang:1.25-alpine` (verified: builds natively on arm64, final image `alpine:3.20` + ca-certificates).
- **Kill switch:** the loop calls `GetEnvironmentFlags` (remote evaluation, 5s timeout) every tick and reads `tripwire_enabled`. Flag off => `kill switch off, skipping`. SDK error or missing flag => warning and skip (fail safe). Tested for real: disabled the flag via the Admin API and the loop skipped.
- **Loop:** one audit line per (variant, guardrail) per tick, including skips and cooldowns. Variants already at 0% are skipped and their state dropped (so after a manual restore the streak starts from zero). Enforce: `PullVariant` (PUT with mv value id, then re-GET to confirm), then `TagFeature` (`tripwire:compromised`, created if missing, existing tags merged), audit, webhook, and cooldown is applied to every variant of that experiment. If the pull fails: audit with `error`, streak is set to `consecutive_checks-1` and cooldown cleared, so it retries on the next tick. A tag failure after a successful pull is logged and recorded in the audit `error` but the pull still counts.
- **Restore:** `docker compose exec tripwire /app/tripwire restore checkout_redesign redesign 50` (same config + env). It leaves the `tripwire:compromised` tag on purpose; a human clears it.
- **Real-Flagsmith test (throwaway 2.295.2 on :18100, fake Prometheus):** 2 ticks 15s apart gave `breach_pending` then `breach`, PUT took ~0.2s, the allocation read back as 0.0, all 6 test identities got `control`, tag `tripwire:compromised` (#EF4444) was created and attached, `restore ... 50` put it back to 50.0, unknown variant and bad pct give clean errors.
- **Demo timing (`tripwire.yaml`):** `interval: 15s`, `window: 1m`, `min_samples_per_variant: 200`, `consecutive_checks: 2`. At 20 RPS (~10 req/s per variant) 200 samples fill in ~20s. After "inject", the first check inside the window already shows a large gap (breach 1), the second check 15s later pulls: expect ~15-45s depending on tick alignment and Prometheus scrape lag. Not yet measured against the real demo-app + Prometheus (only against a fake source).
- `FLAGSMITH_ADMIN_TOKEN` and `FLAGSMITH_ENV_KEY` must be set in the tripwire container (compose + `.env`); otherwise it exits with a clear message and compose should restart it. The audit log directory (`/data`) needs a volume.

## Demo-app notes (written by demo-app agent; early findings, verified on Flagsmith 2.295.2)
- **FIX for open issue 1 (events 404 / warehouse pending):** create the warehouse connection with `{"warehouse_type":"postgres","name":"Flagsmith database","config":{"source":"flagsmith_database"}}` (NOT `warehouse_type: flagsmith`). Status becomes `connected` immediately and `POST /events/` returns 202. The `flagsmith` type does not accept config and leaves `config: null`, which the events view treats as "does not store events in Flagsmith".
- **Event `timestamp` is epoch MILLISECONDS**, not seconds (seconds -> 400 "Timestamp must be after 2020-01-01"). Correction to the Events section above.
- **Variant labels needed for exposures:** the Node SDK only records an exposure when `flag.variant` is set. The redesign MV option has `key: null` after creation, so `variant` is empty and no exposure is sent. Set the label: `PUT $B/projects/{pid}/features/{fid}/mv-options/{opt_id}/` with `{"feature":<fid>,"type":"unicode","string_value":"redesign","default_percentage_allocation":50,"key":"redesign"}` (PATCH returns 500; `PATCH /features/{fid}/` with options silently ignores `key`). Maybe `key` can also be passed on feature creation (untested).

## Infra notes
**Issue 1 SOLVED (events 404).** The warehouse type is NOT `flagsmith`. "Flagsmith database" is `{"warehouse_type":"postgres","config":{"source":"flagsmith_database"}}`; it is created straight to `status: connected`. The events view (`experimentation/views.py`) only accepts events when the env's connection config equals `{"source":"flagsmith_database"}`. The `flagsmith` type is a different, ClickHouse-backed (`EXPERIMENTATION_CLICKHOUSE_URL`) managed warehouse and stays `pending_connection` until it receives an event it can never receive. Also: event `timestamp` is **milliseconds** (the earlier note said seconds; seconds are rejected as "before 2020-01-01"). Verified: POST /events/ returns 202 and rows appear in `experimentation_sdkexperimentationevent`; the demo stack shows `$flag_exposure` and `purchase` rows landing.
**Issue 2 handled.** bootstrap starts the experiment, then PUTs 50/50 back (recipe above) every run, and checks 24 identities get both variants (15/9 split, deterministic hashing).

**Key delivery design (fewest moving parts).** Keys are FIXED, not generated. `bootstrap` creates the environment with `api_key=$FLAGSMITH_ENV_KEY` (the field is writable on `POST /environments/`) and pins the admin user's DRF token to `$FLAGSMITH_ADMIN_TOKEN` with one `UPDATE authtoken_token` over psql (there is no API to choose a token). Defaults live in `docker-compose.yml` as `${VAR:-default}` and in `.env.example`, so no `.env` is needed and nothing is rewritten after the fact. `bootstrap` is a compose one-shot service (scripts/Dockerfile.bootstrap = alpine+bash+curl+jq+psql running scripts/bootstrap.sh); demo-app, tripwire depend on it with `service_completed_successfully`, traffic on demo-app healthy. One command: `docker compose up -d --build`. Cold start from empty volumes to bootstrap done: ~38s with images cached (first run adds image pulls/builds).
- Re-run / restore after a pull: `docker compose run --rm bootstrap` (idempotent; resets redesign to 50%, does NOT remove the `tripwire:compromised` tag or the cooldown; restart tripwire to clear cooldown: `docker compose restart tripwire`).
- Clean slate: `scripts/reset.sh` (down -v).
- Dashboard login: admin@tripwire.local / Tripwire-demo-1 (ADMIN_EMAIL / ADMIN_PASSWORD).
- Host ports are `FLAGSMITH_PORT` (8000), `DEMO_APP_PORT` (3001; container port stays 3000), `PROMETHEUS_PORT` (9090).
- Verified e2e: traffic ~20 rps, ~50/50 split, events in Flagsmith, injected 40% errors into redesign, Tripwire pulled it to 0% about 45s later (enforce), tagged it. All images multi-arch, native arm64, no platform overrides. Memory at idle: flagsmith ~580MB, task-processor ~285MB, postgres ~95MB, the rest <60MB each.
- tripwire.yaml header comment still says bootstrap writes keys to .env; it does not (keys are fixed env vars). Lead/tripwire owner may want to reword.
- Flagsmith API list endpoints are inconsistent: some return `{"results":[...]}`, others (projects, warehouse-connections) a bare array. bootstrap handles both.

## Flagsmith feedback (infra additions)
- Docs/UI say "Flagsmith database" but the API wants `warehouse_type: postgres` + `config.source: flagsmith_database`; the `flagsmith` warehouse type is a trap (stays `pending_connection`, no hint in `status_detail`). The self-hosted docs never mention the API shape.
- Event `timestamp` is milliseconds, the schema just says integer; a seconds value gives a validation error that looks like a date problem.
- No supported way to create an Admin API token non-interactively with a chosen value; we had to UPDATE the authtoken table. Environment `api_key` being settable on create was a helpful discovery (not documented).
- List endpoints mix bare arrays and paginated `{results}` objects.
- **CRITICAL for Tripwire's core action: once an experiment is `running`, `PUT /environments/{ek}/featurestates/{id}/` on the flag's environment-default state NO LONGER changes what users get.** Starting the experiment creates a *system segment override* (`feature_segment` set, segment `experiment-<id>-rollout`) that carries the live split and wins over the default (identities show `reason: TARGETING_MATCH; segment=experiment-1-rollout`). That override cannot be edited directly (`PUT /features/featurestates/{id}/` returns 409 `system_segment_modification`: "Change this one through experiment instead"; `PATCH /experiments/{id}/` returns 400 "use the rollout endpoint"). **Working call (verified):** `PATCH /environments/{ek}/experiments/{exp_id}/rollout/` with the FULL body `{"enabled":true,"rollout_percentage":100,"feature_state_value":{"type":"string","value":"control"},"multivariate_feature_state_values":[{"multivariate_feature_option":<opt id>,"percentage_allocation":0}]}` (200; omitting `enabled`/`rollout_percentage`/`feature_state_value` gives 400 "required"). Same call with 50 restores. GET the experiment first and echo its `experiment_rollout` back with the percentage changed. Also: after `start`, the env-default state's allocation shows 0.0 and the live 50/50 is in the segment override, so no "re-assert 50" PUT is needed (open issue 2 is moot if you only use `/rollout/`).

### Demo-app: how it works and what was measured
- **SDK:** `@flagsmith/nodejs` 9.5.0 (package renamed from `flagsmith-nodejs`; the old name's last version, 8.1.2, has NO events/experiment support). Remote evaluation (`getIdentityFlags`), because local evaluation drops experiment metadata and records no exposures. SDK is used for evaluation, exposure and conversion events (`enableEvents: true`).
- **Event shapes (as sent by the SDK, verified in `experimentation_sdkexperimentationevent`):** exposure = `{"event":"$flag_exposure","feature_name":"checkout_redesign","identifier":<user>,"value":"control|redesign","metadata":{"experiment_id":1,"sdk_version":"9.5.0"},"timestamp":<epoch ms>}`; conversion = `{"event":"purchase","feature_name":null,"identifier":<user>,"value":"1","metadata":{"variant":...}}`. Exposure is only recorded when `flag.experiment.inExperiment` and `flag.variant` (the MV option `key`) are set. Exposures and conversions are joined per identity by Flagsmith; the event name must equal the metric's event name (`purchase`). Events with timestamp older than 10 days or >24h in the future are rejected. SDK batches and flushes every 2s here (default 10s), drops on 4xx, retries 5xx.
- **SDK posts to `<eventsApiUrl>v1/events` with no trailing slash**; Flagsmith serves `/api/v1/events/`. The app wraps `fetch` to add the slash (not verified whether Django would redirect without it). `eventsApiUrl` for self-hosted must be `http://flagsmith:8000/api/` (note: without `v1`).
- **Latency of Tripwire's action reaching users:** per-identity flag cache TTL is 4s (`CACHE_TTL_MS`). Measured on a throwaway Flagsmith: after `PATCH .../experiments/1/rollout/` set redesign to 0, all 60 test identities were served `control` within 4.4s (worst case, cache warm); restoring to 50 took 3.6s. The Flagsmith side applies the change immediately.
- Load: ~250 req/s from 8 parallel curls, p50 3 ms, p99 200 ms (first-hit remote evals), 40 MiB RAM. If Flagsmith is unreachable the app falls back to `control` (a request takes ~5s while Flagsmith hangs, 2s timeout x retry) and never crashes; SDK warnings/errors are throttled to one log line per 30s.
- Env: `FLAGSMITH_ENV_KEY` (required, exits 1 otherwise), `FLAGSMITH_API_URL` (default `http://flagsmith:8000/api/v1`), `FLAGSMITH_EVENTS_URL` (optional), `CACHE_TTL_MS` (default 4000), `PORT` (3000).
- Metrics note: prom-client's `.labels(v)` does NOT create the series; pre-initialise with `.inc({variant}, 0)`.

### Flagsmith feedback (demo-app additions)
- Events pipeline docs: `docs.flagsmith.com/experimentation/run-an-experiment` documents the Node SDK well, but nothing says that a self-hosted instance needs a warehouse connection of type `postgres` with `config.source=flagsmith_database`; creating one with type `flagsmith` silently yields a connection that rejects all events with a misleading 404.
- The Node package rename (`flagsmith-nodejs` -> `@flagsmith/nodejs`, events only in 9.1+) is easy to miss: `npm install flagsmith-nodejs` installs a version without experimentation.
- Exposures silently vanish when the MV option has no `key` label; the API happily creates options without one and the docs only mention it in a "missing data" list.
- `timestamp` is documented as an integer only; it is epoch milliseconds and the error for seconds ("must be after 2020-01-01") is not obvious.
- Changing a running experiment's split is only possible via `PATCH .../experiments/{id}/rollout/` (full body required); the flag's own feature state silently stops mattering, and the 409/400 messages that point you there are the only discoverability.

### Correction: allocation changes while an experiment is running (Tripwire-glue)
The feature-state PUT described above is **not enough** once an experiment is `running` or `paused`: it reads back 0.0 but users are still served the old split, because the live split is held by the experiment rollout. `internal/flagsmith` now looks for a running/paused experiment on the flag (`GET /environments/{ek}/experiments/`, exact feature id, then `GET .../experiments/{id}/`) and, if found, reads and writes the allocation through `PATCH /environments/{ek}/experiments/{id}/rollout/` with the full rollout body (`enabled`, `rollout_percentage`, `feature_state_value`, `multivariate_feature_state_values` with only the target option changed). The `audience` object that GET returns must be omitted (PATCH rejects it with `audience.segment_ids required`). Confirmation re-reads the rollout. The feature-state PUT remains only as the fallback for flags without an experiment. `Variants()` reports the rollout allocation, so the loop's "already at 0%" skip works, and `tripwire restore` uses the same path. Live check on the demo stack (60 probe identities): 29/60 redesign before, 0/60 after pull, 29/60 after restore to 50. Flagsmith feedback: an environment-level feature state edit silently has no effect on served flags while an experiment is running.

### Infra notes: CORRECTIONS (supersede earlier claims)
- **The live split of a running experiment is held by the experiment rollout, not the environment-default feature state.** My earlier "pull verified" check read the default featurestate (0.0) while users were still served redesign. The call that really pulls/restores a variant is `PATCH {api}/environments/{ek}/experiments/{id}/rollout/` with the full body `{"enabled":true,"rollout_percentage":100,"feature_state_value":{"type":"string","value":"control"},"multivariate_feature_state_values":[{"multivariate_feature_option":<opt id>,"percentage_allocation":50}]}`. bootstrap now asserts 50/50 through this PATCH (plus the default featurestate PUT so they agree) on every run, starts the experiment only if it is not already running, and verifies by sampling `GET /identities/?identifier=probe-N` over 60 identities (served split, e.g. control=39 redesign=21). So `docker compose run --rm bootstrap` is a real restore after a Tripwire pull.
- **MV option `key`.** The SDK only sends `$flag_exposure` when the served option has a `key`. Passing `"key"` in `multivariate_options` at feature creation is accepted but ignored (key stays null), so bootstrap sets it afterwards with `PUT /projects/{pid}/features/{fid}/mv-options/{opt}/` (PATCH 500s). Before the fix: exposures in the table were control 4102, redesign 0. After (about 1 min of traffic): redesign 662, control 5178 (counts are cumulative; redesign only started after the fix).
- Flagsmith feedback: `key` silently ignored on feature create; PATCH on mv-options 500s; default featurestate and experiment rollout are two separate sources of truth for a running experiment with no hint in the API.

## Latency guardrail notes
- **What was added:** a second guardrail `slow_requests` on `checkout_redesign`, fed by a new demo-app histogram `app_request_duration_seconds{variant}` (buckets 0.025 ... 5 s, `0.5` is a boundary on purpose). "Errors" = requests slower than 500 ms = `_count - _bucket{le="0.5"}`, "total" = `_count`, so the decision code (`internal/decide`) is unchanged: same Beta posteriors, same threshold. The `Reason`/audit text still says "error rate" in the numbers part (decide.go untouched), but now always starts with the guardrail name, e.g. `slow_requests: P(worse)=1.000, error rate control 0.00% vs variant 46.27%; ...`.
- **Demo-app API:** `POST /admin/inject?variant=redesign&delay_ms=800&delay_rate=1` delays that fraction of the variant's /checkout requests (errors untouched unless `rate=` is also given); `rate=0.4` alone behaves exactly as before; `/admin/heal` clears both; `/admin/state` has a new `latency` object. Home page has an "Inject latency into redesign" button (800 ms). The histogram observes 200s and 500s.
- **Loop semantics (`tripwire/cmd/tripwire/loop.go`):** decide.State was already keyed `variant/guardrail`; now (a) a breach on ANY guardrail pulls the variant, (b) after a pull the experiment stops evaluating for that tick (the `variants` list is stale; otherwise the second guardrail would pull again) and cooldown is set for every (variant, guardrail) key, (c) a failing guardrail query is audited (`action: "error"`, `error: ...`) and only skips that guardrail. New tests in `loop_test.go` cover: latency alone pulls, error alone pulls, streaks not shared between guardrails, healthy on both, query error on one does not block the other, cooldown covers both.
- **Measured on the live stack (20 RPS, 1m window, 15s interval):** latency-only injection (800 ms, no errors) -> redesign pulled after **32 s**, audit line `guardrail: slow_requests`, probe identities served redesign 14/30 -> 0/30. Error-only injection (rate 0.4) -> pulled after **24 s**, audit line `guardrail: error_rate`, 0/30. Both restored with `docker compose run --rm bootstrap` + `docker compose restart tripwire`, back at 14/30 (bootstrap's own 60-identity sample: 39/21).
- **RPS:** the traffic generator is open-loop with a 200 in-flight cap; 800 ms delay on ~10 req/s of redesign traffic adds only ~8 in-flight requests, so the ~20 RPS holds (during the latency run Prometheus showed ~600 requests per variant per 1m window, i.e. ~10/s each).
- **Gotcha for the demo/restore:** the guardrail window (1m) still contains the broken requests after `heal`. If you restore the variant and restart Tripwire (which clears the cooldown) inside that minute, Tripwire pulls it again on the stale data (we hit this once). Wait ~1 min after heal before restoring, or do not restart Tripwire (the 10m cooldown then holds).
- **Prometheus friction:** none blocking. Histogram buckets are cumulative, so "slower than X" is `_count - _bucket{le="X"}`, and `X` must exactly equal a bucket boundary (`le="0.5"`), otherwise the query returns nothing. prom-client: use `histogram.zero({variant})` to pre-create the series.

## E2E notes
- `scripts/e2e.sh` (+ `docker-compose.e2e.yml`, `.github/workflows/ci.yml`) is the automated proof. It runs an isolated compose project (`tripwire-e2e`, host ports Flagsmith 8200 / demo-app 3201 / Prometheus 9290; refuses to run against `tripwire` or `tripwire-track1`), breaks a variant for real, and asserts the outcome. `--quick` = steps 0+1 only; `KEEP=1` leaves the stack up; scratch files and failure logs go to `.e2e/` (add it to `.gitignore`).
- Steps: 0 stack sanity (both variants served, metrics, events in Postgres) / 1 pull (probes 40 identities via the Flagsmith identities API until 0 get redesign, tag `tripwire:compromised`, audit breach `pulled:true`, restore) / 2 shared outage (both variants 40% errors, no pull) / 3 kill switch (`tripwire_enabled=false` via Admin API, no pull, log says "kill switch off") / 4 dry run (config copy with `mode: dry_run` mounted through the override file, breach logged, variant still served).
- Waits are derived from `interval` and `window` in `tripwire.yaml`. Assertions grep the audit log for `"action":"breach"` / `"pulled":true`, so they do not depend on guardrail names or count.
- Finding: restoring a pulled variant immediately after `heal` makes Tripwire pull it AGAIN about 50s later, because the injected errors are still inside the 1m window and the restored variant has fresh traffic again. This is correct behaviour (the data really shows errors), but for the demo: after `heal`, wait one window (~1 min) before restoring, or restore with the kill switch off. The e2e script waits `window + interval` after healing for exactly this reason.
- CI cannot be run locally; `.github/workflows/ci.yml` was checked with actionlint (rhysd/actionlint in Docker) and its Go/Node commands were run locally.

## Simulate notes

`tripwire simulate [-sweep] [-json] [-runs N] [-draws N] [-seed N] [-threshold X -consecutive N -window D ...]` replays the real `decide.Evaluate` on simulated traffic (package `tripwire/internal/simulate`, CLI in `cmd/tripwire/simulate.go`). No env vars, Flagsmith or Prometheus needed. Model: 15s steps, Poisson requests per arm per step (10 req/s per arm = the demo's 20 RPS split in two), Binomial errors, SLIDING 1m window (consecutive checks are correlated like production), window full of healthy traffic at t=0, incident starts at t=0, run ends at first pull, 2000 runs/scenario, 2000 Monte Carlo draws/check (production 20000), seed 1. Runtime on an Apple Silicon Mac (10 cores): 16s default, 93s with `-sweep` (1000 runs per sweep cell), 50s at threshold 0.999 (more runs go the full hour).

**Finding: the demo defaults (threshold 0.95, consecutive_checks 2, 1m window) false-pull a healthy variant ~95% of the time within an hour.** Per check, P(worse) >= 0.95 happens ~4.4-5% of the time on identical arms (verified by a test), but checking every 15s on a sliding window is a sequential test with ~240 looks, so it eventually crosses. A shared outage is also pulled in ~95% of runs: P(worse) is ~0.5 on average, yet it wanders. `min_relative_increase` does not help the no-effect case (a significant P already implies a large relative gap at 2% base rate) but does stop shared-outage pulls (0% at 0.5). Raising the threshold and the streak fixes it.

Default settings (0.95 x 2), 2000 runs each:

| scenario | pulled within 1h | pulls/24h | median time to pull | p95 |
|---|---|---|---|---|
| no effect (2% vs 2%) | 94.8% | 71.0 | 13m15s | 48m15s |
| demo effect (1% -> 20%) | 100% | n/a | 30s | 30s |
| subtle (2% -> 4%) | 100% | n/a | 1m15s | 3m15s |
| shared outage (both 40%) | 95.3% | 73.4 | 13m15s | 46m30s |

Recommended settings (threshold 0.999, consecutive_checks 3), 2000 runs each:

| scenario | pulled within 1h | pulls/24h | median | p95 |
|---|---|---|---|---|
| no effect | 1.0% | 0.24 | 33m0s | 54m0s |
| demo effect | 100% | n/a | 45s | 45s |
| subtle | 99.8% | n/a | 7m45s | 31m15s |
| shared outage | 1.8% | 0.45 | 34m15s | 58m15s |

Sweep (no-effect false-pull rate within 1h; demo effect detection; 1000 runs per cell, all demo medians are consecutive_checks x 15s):

| threshold | consec | false pulls/hour | pulls/24h | demo detected | demo median |
|---|---|---|---|---|---|
| 0.90 | 1 | 100.0% | inf | 100% | 15s |
| 0.90 | 2 | 99.7% | 139.4 | 100% | 30s |
| 0.90 | 3 | 96.0% | 77.3 | 100% | 45s |
| 0.95 | 1 | 99.8% | 149.2 | 100% | 15s |
| 0.95 | 2 | 94.6% | 70.1 | 100% | 30s |
| 0.95 | 3 | 74.0% | 32.3 | 100% | 45s |
| 0.99 | 1 | 78.1% | 36.5 | 100% | 15s |
| 0.99 | 2 | 37.5% | 11.3 | 100% | 30s |
| 0.99 | 3 | 13.1% | 3.4 | 100% | 45s |
| 0.999 | 1 | 22.1% | 6.0 | 100% | 15s |
| 0.999 | 2 | 4.0% | 1.0 | 100% | 30s |
| 0.999 | 3 | 1.0% | 0.24 | 100% | 45s |

Other points: 0.999 x 4 gave 0.0% false pulls but the demo pull takes 1m (borderline vs the 60s goal) and a subtle 2%->4% effect takes ~12m median. A 2m window at 0.999 x 3 gave 2.9% false pulls (no gain). Tests (`go test ./... -race`) assert the recommended settings: false pulls < 5%/h (observed 3.3% at 1000 draws, 150 runs), demo effect >95% detected with median < 2m (45s), shared outage < 5% (0.7%), plus a single-check calibration test (4.4% at threshold 0.95, theory ~5%) and sampler moment checks. Caveats: constant independent error rates, Poisson traffic, Monte Carlo draws reduced to 2000; real traffic is burstier so false pulls will be higher than shown. Sweep `pulls/24h` is a constant-hazard conversion of the within-horizon rate and is a lower bound when rate is near 100%.
