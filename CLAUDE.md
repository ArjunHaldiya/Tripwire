# CLAUDE.md — Tripwire

You are building **Tripwire** for the Toggle Wars hackathon (WeMakeDevs x Flagsmith), Track 3: **Build on Open Source Flagsmith** (prize: PS5 + GTA 6). Read this whole file before doing anything. It is the source of truth for scope. If something here conflicts with what you'd like to build, this file wins.

## Hard constraints

- **Submission deadline: Sun Nov 29, 2026, 8:00 PM IST = 6:30 AM PT.** The human's real deadline is **Sat Nov 28, 11:59 PM PT**. Everything must be done, recorded and submitted by then.
- Time is short. Ship the MVP first and polish after. **Never start a stretch item while an MVP item is unfinished or broken.**
- Host machine is a **Mac** (assume Apple Silicon / arm64 unless told otherwise), running Docker Desktop or OrbStack. Everything must run with `docker compose up` from the repo root. Scripts are bash (macOS ships bash 3.2 and BSD tools: avoid GNU-only flags like `sed -i` without a suffix, `readlink -f`, `date -d`; or run scripts inside a container).
- **Every image must run on arm64.** Prefer multi-arch images. If an image is amd64-only, set `platform: linux/amd64` on that service and note it in the README (it will run under Rosetta emulation, slower). Check this in Step 0.
- Keep the stack light enough to run alongside screen recording: no unnecessary services, sensible memory limits, and Prometheus retention of a few hours.
- Flagsmith must be **self-hosted** (Track 3 requires it). Do not use Flagsmith Cloud.
- The human must be able to explain every part to judges. Keep the code small, readable and commented where the logic is non-obvious.

## Submission requirements (from the WeMakeDevs form; build toward these)

- Public GitHub repo.
- README with **setup steps** and a section titled **"How we used Flagsmith"** (list every Flagsmith feature touched: self-hosted Docker, multivariate flags, identities, Experimentation + warehouse, events API, Admin API, Go SDK kill-switch flag, tags).
- Demo video **under 3 minutes** (YouTube or Loom). Aim for 2:45.
- Track 3 answer: how Flagsmith runs (Docker Compose), what was built around it, how another developer reuses it.
- Possibly also **Track 1** (human is confirming that multi-track entries are allowed). Track 1 needs: a clear hypothesis, the variants behind the flag, the traffic split, a metric from real events, results screenshots from Flagsmith's Experimentation UI, and an explanation. **Simulated traffic is allowed.** Because Flagsmith can take hours to process the first events, the long-running experiment must start by **Friday evening PT** at the latest, separate from the Tripwire demo run.
- A required feedback answer (what we liked about Flagsmith, what got in the way). Log every friction point, bug or confusing doc you hit in `NOTES.md` under a `## Flagsmith feedback` heading as you go.

## One-line pitch

Flagsmith Experimentation tells you which variant wins, but results can take hours to arrive. **Tripwire watches guardrail metrics per variant and pulls a variant that is hurting users within about 30 seconds, through the same Flagsmith flag that serves it.**

Why it's new (lead the README with this): deployment rollback tools (Flagger, Argo Rollouts) compare a canary deployment against the stable one. Flag variants run inside the **same** deployment, so those tools can't tell a broken variant from a healthy one. Tripwire works at the variant level, where flags actually split users.

Supporting facts (from Flagsmith's docs, cite these in the README):
- Self-hosted Docker Flagsmith can run Experimentation by selecting "Flagsmith database" in Environment Settings > Warehouse. The API then receives SDK events at `http://localhost:8000/api/v1/events/` and stores them in its PostgreSQL. Flagsmith says this is for trying it out; production should use ClickHouse or Databricks. (https://docs.flagsmith.com/deployment/docker)
- "Processing the first event can take up to a few hours." Experimentation is in beta. (https://docs.flagsmith.com/experimentation/connect-a-warehouse)
- Feature Health (beta) only shows Grafana alerts next to flags; it does not act on them. (https://flagsmith.com/blog/feature-health)

## Judging (optimize for these)

General scorecard: Use of Flagsmith (core, flags do real work) · Impact (would a team use it) · Creativity · Demo video.
Track 3 criteria: Self-hosted Flagsmith · Integrations and plugins · Developer tools · Easy for others to reuse.

Implications for you:
- Flagsmith must be load-bearing: self-hosted instance, a multivariate flag, an experiment, the Admin API for actions, and a Flagsmith flag as Tripwire's own on/off switch.
- "Easy to reuse" means: clone → `docker compose up` → working demo in under 5 minutes, with **no manual dashboard clicks** that a script could do.
- The demo video needs one reliable, visible moment: a variant breaks and Tripwire pulls it.

## Architecture

```
docker compose (self-hosted)
┌───────────────────────────────────────────────────────────────┐
│ demo-app (Node)  ──variant + events──▶  flagsmith  ──▶ postgres │
│   │  control vs redesign                  (API + dashboard)      │
│   │  /metrics by variant                        ▲                │
│   ▼                                             │ Admin API      │
│ prometheus ──reads──▶ tripwire (Go) ────────────┘                │
│                          │                                       │
│                          └──▶ webhook + audit log (stdout/JSONL) │
│ traffic (script) ──drives──▶ demo-app                            │
└───────────────────────────────────────────────────────────────┘
```

## Repo layout (target)

```
/
├── CLAUDE.md
├── README.md
├── docker-compose.yml
├── .env.example
├── scripts/
│   ├── bootstrap.sh        # creates org/project/env, flags, experiment via API; writes keys to .env
│   └── reset.sh            # tears down volumes for a clean demo
├── demo-app/               # Node 20 + Express; Flagsmith JS/Node SDK; prom-client
├── traffic/                # simple load generator (Node or Go), configurable RPS
├── tripwire/               # Go 1.22+ module
│   ├── cmd/tripwire/main.go
│   ├── internal/config/    # tripwire.yaml parsing + validation
│   ├── internal/source/    # GuardrailSource interface; prometheus impl
│   ├── internal/decide/    # Bayesian decision logic (pure, unit-tested)
│   ├── internal/flagsmith/ # Admin API client: read/modify variant allocation, tag feature
│   └── internal/notify/    # webhook + JSONL audit log
├── tripwire.yaml
├── prometheus/prometheus.yml
└── grafana/                # STRETCH only
```

## Step 0: verify before building (do this first, time-box 60 minutes)

Run these checks against a throwaway local Flagsmith and **report the answers to the human before writing project code**. Several later design choices depend on them.

1. Bring up Flagsmith with Docker (pin a release tag, not `latest`) and confirm every image runs natively on arm64. Confirm Experimentation appears in the dashboard and the "Flagsmith database" warehouse can be enabled.
2. Find the Admin API calls (check the local instance's Swagger/OpenAPI docs and docs.flagsmith.com) to:
   a. create an organisation, project, environment and the first admin user without clicking through the UI (or determine which steps truly need the UI);
   b. create a multivariate flag with variants `control` and `redesign`;
   c. create a metric and an experiment;
   d. **change one variant's percentage allocation** (the core Tripwire action). If that's impossible, find the fallback: turning the feature state off, or a segment override that forces control.
   e. add a tag to a feature (to mark an experiment as compromised).
3. Confirm how the Node SDK sends exposure and conversion events, and that they land in the events table.
4. Check whether Experimentation already has guardrail metrics or auto-stop. If it does, tell the human immediately; the pitch must change.

Record findings in `NOTES.md` (endpoints, payloads, gotchas). The README will reuse them.

## MVP (in this order; each has acceptance criteria)

1. **Stack up.** `docker compose up` starts Flagsmith (+ its Postgres, task processor if needed), demo-app, prometheus, tripwire, traffic.
   Done when: the dashboard loads at http://localhost:8000 and all containers are healthy.
2. **Bootstrap.** `scripts/bootstrap.sh` (or a compose one-shot service) creates everything via the API: org, project, environment, warehouse = Flagsmith database, multivariate flag `checkout_redesign` (50/50 control/redesign), conversion metric `purchase`, an experiment, and a separate `tripwire_enabled` boolean flag. It writes the environment keys and Admin API token to `.env`.
   Done when: running it on a fresh stack needs zero clicks, apart from at most one first-login step that the README documents.
3. **Demo app.** Express app with an identity per visitor (cookie or `?user=`). Evaluates `checkout_redesign` for that identity, renders the variant (visibly different pages), sends exposure + `purchase` events through the SDK, and exposes Prometheus metrics `app_requests_total{variant}` and `app_errors_total{variant}`. Has `POST /admin/inject?variant=redesign&rate=0.4` and `POST /admin/heal` to inject and clear a server-side error rate for one variant. Simple page with an "Inject errors into redesign" button for the video.
   Done when: traffic flows, both variants get roughly 50% of identities, metrics show per-variant counters.
4. **Traffic generator.** Simulates N unique identities hitting the app at a configurable RPS, with a fixed purchase probability per variant (e.g. control 10%, redesign 13%) so the experiment has a known true effect.
   Done when: the experiment receives events and Prometheus shows steady per-variant request rates.
5. **Tripwire core loop (Go).** Every `interval` (default 15s):
   1. Evaluate `tripwire_enabled` via the Flagsmith Go SDK. If off, log and skip.
   2. For each configured experiment and each variant, query the guardrail source for `errors` and `total` over `window`.
   3. Skip variants below `min_samples_per_variant`.
   4. Compute P(p_variant > p_control) using Beta(1+errors, 1+successes) posteriors, by Monte Carlo (e.g. 20k draws, seeded for reproducibility in tests).
   5. A breach requires P ≥ `threshold` on `consecutive_checks` checks in a row (default 2). Optionally also require `min_relative_increase`.
   6. On breach: `dry_run` → log + webhook only. `enforce` → set the variant's allocation to 0% via the Admin API (control absorbs it), tag the feature `tripwire:compromised`, write the audit log, post the webhook, and start `cooldown` for that experiment.
   Done when: injecting 40% errors into `redesign` gets it pulled within ~30–60s under default traffic, and `heal` + re-enable allows a manual restore.
6. **Safety and honesty.** Unit tests for `internal/decide`: no action below min samples, no action when both variants fail equally (shared outage), action when only the variant fails, cooldown respected. The audit log records every decision with the numbers used.
7. **README.** Pitch, GIF placeholder, 3-command quickstart, why (with the cited facts above), how Tripwire decides (include the formula), `tripwire.yaml` reference, safety section ("pulling a variant mid-experiment compromises it; Tripwire tags it"), architecture diagram, limitations.
   Done when: a fresh clone on a clean machine reaches the demo by following only the README.

## Stretch (only after every MVP item is done and the README works from a fresh clone)

- Grafana dashboard: per-variant error rate, Tripwire decisions as annotations.
- Second `GuardrailSource` that reads events directly from Flagsmith's Postgres or a ClickHouse warehouse with SQL.
- ClickHouse as the experiment warehouse in compose (production-like path).
- Pre-flight check: a mode that runs traffic with a planted effect and verifies the split (~50/50, sample ratio mismatch check), sticky bucketing, and event delivery.
- Pretty Slack/Discord webhook formatting.

Do not build: Helm charts, Kubernetes operators, auth systems, multi-tenant UI, LLM features.

## tripwire.yaml (target shape; adjust after Step 0, keep it this simple)

```yaml
flagsmith:
  api_url: http://flagsmith:8000/api/v1
  admin_token_env: FLAGSMITH_ADMIN_TOKEN
  environment_key_env: FLAGSMITH_ENV_KEY
  kill_switch_flag: tripwire_enabled
interval: 15s
webhook_url: ""            # optional
audit_log: /data/audit.jsonl
experiments:
  - flag: checkout_redesign
    control: control
    mode: enforce          # or dry_run
    window: 2m
    min_samples_per_variant: 200
    threshold: 0.95
    consecutive_checks: 2
    cooldown: 10m
    guardrails:
      - name: error_rate
        source: prometheus
        prometheus_url: http://prometheus:9090
        errors: sum(increase(app_errors_total{variant="$variant"}[$window]))
        total: sum(increase(app_requests_total{variant="$variant"}[$window]))
```

## Conventions

- Go: standard library first; allowed deps: the Flagsmith Go SDK, `gopkg.in/yaml.v3`, the Prometheus HTTP API client (or plain HTTP). Structured logs via `log/slog`. Errors wrapped with context. No global state outside `main`.
- Node: Express, `flagsmith-nodejs` (or whichever Flagsmith SDK supports experimentation events; verify in Step 0), `prom-client`. No frontend framework; plain HTML is fine.
- Secrets only in `.env` (gitignored); commit `.env.example`.
- Pin Docker image tags. Add healthchecks so `depends_on: condition: service_healthy` works.
- Small, frequent commits with clear messages. Push to the GitHub repo the human gives you.
- After each MVP item, run it end to end, then update `NOTES.md` with what changed and anything the human needs to know.

## When to stop and ask the human

- Step 0 finds Experimentation unavailable self-hosted, or an existing guardrail/auto-stop feature, or no way to change allocation via API.
- Anything that needs their accounts (GitHub repo creation if `gh` isn't authenticated, Discord, WeMakeDevs submission).
- Any choice that would add more than ~2 hours of work beyond this plan.
- A first-run UI step that cannot be scripted (document it in the README instead of fighting it).

## Demo video target (2:45, the form requires under 3:00), so build for it

1. 0:00–0:25 Problem: experiment results can take hours; a broken variant hurts users in minutes.
2. 0:25–0:50 `docker compose up` + bootstrap; dashboard shows the experiment running.
3. 0:50–1:20 Traffic running; show `tripwire.yaml`.
4. 1:20–2:05 Click "Inject errors into redesign"; Tripwire log shows probability rising, breach, action; Flagsmith dashboard shows redesign at 0%.
5. 2:05–2:30 Safety: dry run, kill-switch flag, compromised tag, shared-outage test.
6. 2:30–2:45 Repo link and "clone, one command, five minutes".

Make step 4 reliable and fast: the defaults (traffic RPS, window, min samples) must produce a pull in under ~60s on a laptop.
