# Tripwire

[![CI](https://github.com/ArjunHaldiya/Tripwire/actions/workflows/ci.yml/badge.svg)](https://github.com/ArjunHaldiya/Tripwire/actions/workflows/ci.yml)

**Flagsmith Experimentation tells you which variant wins, but results can take hours to arrive. Tripwire watches guardrail metrics per variant and pulls a variant that is hurting users in under a minute, through the same Flagsmith flag that serves it.**

Built for the Toggle Wars hackathon (WeMakeDevs x Flagsmith), Track 3: build on open-source, **self-hosted** Flagsmith.

**Demo video (under 3 minutes):** see the link in the submission. **Run it yourself in one command:** [Quickstart](#quickstart).

## The 60-second version

- **The problem.** You split users between two versions of a feature with a Flagsmith multivariate flag and run an experiment on it. Flagsmith's experiment results can take hours to appear. If one variant starts failing, real users keep hitting it until a person notices.
- **The idea.** Every 15 seconds Tripwire compares each variant's health (error rate, share of slow requests) against the control's, **over the same time window**. If a variant is clearly worse, Tripwire sets it to 0% through Flagsmith's own API, so its users are served the control. The whole thing takes under a minute.
- **Why per variant.** Deployment rollback tools (Flagger, Argo Rollouts) compare a canary deployment with the stable one. Flag variants run inside the same deployment, so those tools cannot tell a broken variant from a healthy one.
- **Why it is safe to trust.** It never pulls on one noisy sample (a probability threshold plus several checks in a row), it does nothing when control fails too (a shared outage), and it has a dry-run mode and a kill switch that is itself a Flagsmith flag. A backtest of the real decision code measures how often it wrongly pulls a healthy variant (see [How often does it pull a healthy variant?](#how-often-does-it-pull-a-healthy-variant)).
- **What is in this repo.** The Go service (`tripwire/`), a demo shop that uses the flag (`demo-app/`), a load generator (`traffic/`), a script that builds the whole Flagsmith setup through its API (`scripts/bootstrap.sh`), and an end-to-end test that runs in CI.

## Quickstart

Needs Docker (Docker Desktop or OrbStack). Everything runs on arm64 and amd64. No dashboard clicks.

```bash
git clone https://github.com/ArjunHaldiya/Tripwire.git && cd Tripwire
docker compose up -d --build        # Flagsmith + Postgres + demo app + traffic + Prometheus + Tripwire. About a minute with images cached; the first run also downloads and builds images, so allow a few minutes
open http://localhost:3001          # the demo app: click "Inject errors into redesign"
```

Then watch Tripwire work:

```bash
docker compose logs -f tripwire     # probability rises, breach on 3 checks in a row, variant pulled
```

Open the Flagsmith dashboard at <http://localhost:8000> (login `admin@tripwire.local` / `Tripwire-demo-1`): the `checkout_redesign` experiment is running, and after the pull the redesign variant is at 0% and the feature carries the `tripwire:compromised` tag.

Restore after the demo: click **Heal** in the app, wait about a minute (the one-minute window still holds the broken requests, and restoring sooner gets the variant pulled again), then `docker compose run --rm bootstrap` (puts the split back to 50/50 through the Flagsmith API) and `docker compose restart tripwire` (clears the cooldown). `scripts/reset.sh` wipes everything for a clean run.

| URL | What |
|---|---|
| <http://localhost:3001> | Demo app (`/checkout?user=alice` shows a variant page) |
| <http://localhost:8000> | Flagsmith dashboard and API |
| <http://localhost:9090> | Prometheus |

Ports can be changed with `DEMO_APP_PORT`, `FLAGSMITH_PORT`, `PROMETHEUS_PORT` (see `.env.example`).

### What you will see

| Step | You do | What happens |
|---|---|---|
| 1 | `docker compose up -d --build` | Flagsmith starts and `bootstrap` creates the project, flag `checkout_redesign` (50/50 control/redesign), the `purchase` metric, a running experiment and the `tripwire_enabled` kill switch. The traffic generator starts about 20 requests per second. |
| 2 | `docker compose logs -f tripwire` | One line per check, e.g. `variant=redesign guardrail=error_rate action=none p_worse=0.50 ... streak=0`. With both variants healthy, `p_worse` stays around 0.5. |
| 3 | Open <http://localhost:3001> and click **Inject errors into redesign** (or `curl -XPOST 'localhost:3001/admin/inject?variant=redesign&rate=0.4'`) | The redesign variant now fails 40% of its requests. In the Tripwire log `p_worse` jumps to about 1.0 and you see `action=breach_pending streak=1`, then `2`, then `action=breach streak=3` followed by a `PULLED` line. Typically 40 to 60 seconds, up to about 90 depending on where the next check lands. |
| 4 | Open the Flagsmith dashboard (<http://localhost:8000>) | The experiment's rollout shows `redesign` at 0% and the feature `checkout_redesign` carries the `tripwire:compromised` tag. Users are all served `control`. |
| 5 | (optional) Set `TRIPWIRE_WEBHOOK_URL` in `.env` | A Discord or Slack message explains the decision (see [Webhook](#webhook)). |

Try the safety cases (the first three are asserted by `scripts/e2e.sh` on every push):

| Case | How | Expected |
|---|---|---|
| Shared outage | Inject errors into **both** variants: `curl -XPOST 'localhost:3001/admin/inject?variant=control&rate=0.4'` and the same with `variant=redesign` | Neither is worse than the other, so nothing is pulled (the backtest puts a wrong pull in a long shared outage at about 1.8% per hour). |
| Kill switch | In the Flagsmith dashboard turn the `tripwire_enabled` flag off, then inject errors | The log says `kill switch off, skipping` and nothing is pulled. |
| Dry run | Set `mode: dry_run` in `tripwire.yaml`, `docker compose restart tripwire`, then inject errors | The breach is logged and sent to the webhook, and the flag is not changed. |
| Slow variant | Click **Inject latency into redesign** | With no errors at all, the `slow_requests` guardrail pulls the variant. |

## Why this is new

Deployment rollback tools (Flagger, Argo Rollouts) compare a **canary deployment** against the **stable** one. Feature-flag variants run inside the **same** deployment, so those tools cannot tell a broken variant from a healthy one. Tripwire works at the variant level, which is where flags actually split users.

What Flagsmith gives you today, and what is missing (from Flagsmith's own docs):

- Self-hosted Docker Flagsmith can run Experimentation by selecting "Flagsmith database" as the warehouse. The API then receives SDK events at `/api/v1/events/` and stores them in its PostgreSQL. Flagsmith says this is for trying it out; production should use ClickHouse or Databricks. ([docs](https://docs.flagsmith.com/deployment/docker))
- "Processing the first event can take up to a few hours." Experimentation is in beta. ([docs](https://docs.flagsmith.com/experimentation/connect-a-warehouse))
- Feature Health (beta) only shows Grafana alerts next to flags; it does not act on them. ([blog](https://flagsmith.com/blog/feature-health))
- In Flagsmith 2.295.2 the experiment API has metrics with an expected direction, and manual `pause`, `complete` and `rollout` calls. We found no guardrail or automatic stop field in its OpenAPI schema.

So an experiment can keep sending 40% of a variant's users into errors for hours before any result shows up. Tripwire closes that gap.

## How Tripwire decides

Every `interval` (default 15 s), for each configured experiment:

1. Read the `tripwire_enabled` flag through the Flagsmith **Go SDK**. If it is off (or Flagsmith is unreachable), skip the tick. Failing safe means never acting on stale information.
2. For control and each other variant, ask the guardrail source (Prometheus) for `errors` and `total` over `window`.
3. Skip if either side has fewer than `min_samples_per_variant` requests.
4. Compute the probability that the variant's error rate is worse than control's. Each arm gets a uniform-prior Beta posterior:

   ```
   p_arm ~ Beta(1 + errors, 1 + (total - errors))
   P(worse) = P(p_variant > p_control)      estimated by 20,000 Monte Carlo draws
   ```

5. A check is a **breach** if `P(worse) >= threshold` (default 0.999), and, if `min_relative_increase` is set, the variant's rate is at least that much above control's.
6. Act only after `consecutive_checks` breaches in a row (default 3). One noisy check never pulls a variant. A clean check resets the streak.
7. On breach:
   - `dry_run`: log, audit and webhook only.
   - `enforce`: set the variant to 0% in Flagsmith (control absorbs its traffic), tag the feature `tripwire:compromised`, write the audit log, post the webhook, and start `cooldown`.

Because it compares the variant against control **in the same window**, a shared outage (both arms failing equally) gives `P(worse)` of about 0.5, so with the default threshold a pull is very unlikely (1.8% per hour in the backtest below, 0% with `min_relative_increase: 0.5`). That is the whole reason for per-variant comparison instead of an absolute error threshold. This case is unit-tested in `tripwire/internal/decide`.

Every decision is appended to `audit.jsonl` (one line per variant per check) with the counts, rates, probability, threshold, streak and action used.

## `tripwire.yaml` reference

```yaml
flagsmith:
  api_url: http://flagsmith:8000/api/v1
  admin_token_env: FLAGSMITH_ADMIN_TOKEN      # env var holding the Admin API token
  environment_key_env: FLAGSMITH_ENV_KEY      # env var holding the environment key (kill switch)
  kill_switch_flag: tripwire_enabled          # boolean flag: turn it off and Tripwire stops acting
interval: 15s
webhook_url: ""                               # optional Slack/Discord webhook; prefer TRIPWIRE_WEBHOOK_URL in .env
audit_log: /data/audit.jsonl
experiments:
  - flag: checkout_redesign
    control: control                          # the variant everything is compared against
    mode: enforce                             # or dry_run (default if omitted)
    window: 1m
    min_samples_per_variant: 200
    threshold: 0.999
    consecutive_checks: 3
    cooldown: 10m
    # min_relative_increase: 0.5              # optional
    guardrails:
      - name: error_rate
        source: prometheus
        prometheus_url: http://prometheus:9090
        errors: sum(increase(app_errors_total{variant="$variant"}[$window]))
        total: sum(increase(app_requests_total{variant="$variant"}[$window]))
      # A second guardrail with the same errors/total contract: an "error" is a request slower
      # than 500 ms (histogram _count minus the le="0.5" bucket; le must match a bucket boundary).
      - name: slow_requests
        source: prometheus
        prometheus_url: http://prometheus:9090
        errors: sum(increase(app_request_duration_seconds_count{variant="$variant"}[$window])) - sum(increase(app_request_duration_seconds_bucket{variant="$variant",le="0.5"}[$window]))
        total: sum(increase(app_request_duration_seconds_count{variant="$variant"}[$window]))
```

Each guardrail keeps its own streak, and a breach on **any** of them pulls the variant. The audit log and webhook name the guardrail that breached. Demo: click "Inject latency into redesign" (or `curl -XPOST 'localhost:3001/admin/inject?variant=redesign&delay_ms=800'`); with zero errors, Tripwire pulls redesign through `slow_requests`.

Unknown keys are rejected, so a typo fails loudly. The demo uses a 1 minute window for speed; for a real service use something like 5 minutes and a higher sample minimum. To reuse Tripwire, point `flag`, `control` and the two PromQL queries at your own flag and metrics.

### Webhook

Set `TRIPWIRE_WEBHOOK_URL` in your git-ignored `.env` (a Slack or Discord webhook). It overrides `webhook_url` and keeps the URL out of git.

The message is written as an incident notice, so a reader can follow it without opening the logs. Discord shows a card with: what happened ("Variant withdrawn: checkout_redesign / redesign"), the decision (allocation 50% → 0%), an evidence table (requests, errors and rate for control and variant), why Tripwire acted (probability, threshold, consecutive checks, check interval and window), the actions taken as a checklist, and numbered next steps including the exact undo command. Slack gets the same content as plain text. A dry run and a failed pull use different wording and an amber colour. The raw numbers are also in the `entry` field of the JSON and in `audit.jsonl`.

### How often does it pull a healthy variant?

`tripwire simulate` replays the **real** decision code (`decide.Evaluate`) on simulated traffic, with no Flagsmith needed (`docker compose exec tripwire /app/tripwire simulate`, or `go run ./cmd/tripwire simulate` in `tripwire/`). Tripwire re-checks a sliding window every 15 s, so a loose threshold is effectively a repeated significance test and will eventually fire on noise. That is why the defaults are `threshold: 0.999` and `consecutive_checks: 3`, not the more common 0.95 and 2. Backtest (1 hour, 2% base error rate, 20 req/s, 2000 runs per scenario):

| settings | healthy variant pulled within 1 h | shared outage (both 40%) pulled | 1% to 20% regression: median time to pull |
|---|---|---|---|
| threshold 0.95, 2 checks | 94.8% | 95.3% | 30 s |
| **threshold 0.999, 3 checks (default)** | **1.0%** | **1.8%** | **45 s** |

`tripwire simulate -sweep` prints the full threshold by checks grid. Model assumptions: independent errors at constant rates and Poisson traffic, so treat the false-pull figures as a lower bound for burstier real traffic. For lower false pulls on a shared outage, add `min_relative_increase: 0.5`.

## Safety

- **Pulling a variant mid-experiment compromises it.** Users who saw the pulled variant are now in control, so the experiment's statistics are no longer clean. Tripwire tags the feature `tripwire:compromised` so nobody trusts those results by accident. It does not remove the tag when you restore.
- `dry_run` mode and the `tripwire_enabled` kill switch (a Flagsmith flag, so you can flip it from the dashboard) let you adopt it gradually.
- Fails safe: if Flagsmith or Prometheus is unreachable, Tripwire does nothing.
- `cooldown` stops it from fighting a human who is restoring a variant. Restore manually: `docker compose exec tripwire /app/tripwire restore checkout_redesign redesign 50`.

## End-to-end test

`bash scripts/e2e.sh` starts an isolated copy of the stack (project `tripwire-e2e`, ports 8200/3201/9290), breaks a variant for real, and checks that Tripwire pulls it, does **not** pull on a shared outage or with the kill switch off, and only logs in dry run (about 10 minutes). `bash scripts/e2e.sh --quick` runs only the stack sanity check and the pull (about 3 minutes). `KEEP=1` leaves the stack running. CI runs the same script on every push.

## Architecture

```
docker compose
┌────────────────────────────────────────────────────────────────┐
│ traffic ──▶ demo-app (Node + Flagsmith SDK) ──events──▶ flagsmith ──▶ postgres
│                │  variant per identity                  (API + dashboard + Experimentation)
│                │  /metrics per variant                        ▲
│                ▼                                              │ Admin API: experiment rollout, tags
│            prometheus ──▶ tripwire (Go) ──────────────────────┘
│                              │  Go SDK: tripwire_enabled kill switch
│                              └──▶ webhook + audit.jsonl
└────────────────────────────────────────────────────────────────┘
```

- `demo-app/`: Express app. Evaluates `checkout_redesign` per identity, renders a different page per variant, sends exposure and `purchase` events, exposes `app_requests_total{variant}` and `app_errors_total{variant}`, and has an "inject errors" switch for demos.
- `traffic/`: load generator with a known true effect (control converts 10%, redesign 13%).
- `tripwire/`: the Go service (`config`, `source`, `decide`, `flagsmith`, `notify`).
- `scripts/bootstrap.sh`: creates everything in Flagsmith through its API, idempotently.

## How we used Flagsmith

Everything below is exercised by the repo, with no dashboard clicks.

- **Self-hosted Docker Flagsmith** (`docker.flagsmith.com/flagsmith/flagsmith:2.295.2`, pinned), API, task processor and Postgres, all in `docker-compose.yml`. Runs natively on arm64.
- **Multivariate flag** `checkout_redesign` (control / redesign, 50/50), served per identity.
- **Identities**: the demo app evaluates the flag per visitor with the official Node SDK (`@flagsmith/nodejs`), so each visitor is sticky to a variant.
- **Experimentation** with the **"Flagsmith database" warehouse** and a running experiment (`checkout_redesign_test`) with a `purchase` metric.
- **Events API** (`POST /api/v1/events/`): exposure (`$flag_exposure`) and `purchase` conversion events from the SDK.
- **Admin API**: create the user, organisation, project, environment, warehouse connection, flags, metric and experiment (`scripts/bootstrap.sh`); change variant allocation through the experiment rollout endpoint (`PATCH /environments/{key}/experiments/{id}/rollout/`); read feature states; create and apply tags.
- **Go SDK kill switch**: Tripwire reads the boolean flag `tripwire_enabled` with `flagsmith-go-client` on every tick.
- **Tags**: `tripwire:compromised` is applied to a pulled feature.

Notes on what we learned (more in `NOTES.md`, including a feedback section): once an experiment is running, its split lives in the experiment's rollout, and editing the flag's default feature state silently changes nothing for users. Tripwire therefore changes the rollout.

## Track 1: long-running experiment

**Hypothesis.** The redesigned checkout lifts the purchase rate from 10% to 13%.

**Setup.**
- **Variants:** `control` (current checkout) and `redesign` (new checkout), served by the multivariate flag `checkout_redesign`.
- **Traffic split:** 50/50 per identity, assigned by Flagsmith.
- **Metric:** `purchase`, a conversion event sent by the Node SDK to Flagsmith's events API (primary metric, expected direction: up).
- **Traffic:** simulated, with a known true effect (control converts 10%, redesign 13%), so we can check that Flagsmith finds it. 15 requests per second over 50,000 distinct identities.
- **Isolation:** it ran in a separate Compose project (`tripwire-track1`, Flagsmith on port 8100) with Tripwire off and no injected errors, so Tripwire's demo cannot contaminate it.

**Results** (Flagsmith Experimentation tab, started 26 Nov 2026, results computed 28 Nov 2026):

| | Exposures | Purchases | Conversion |
|---|---|---|---|
| control | 24,832 | 2,492 | 10.0% |
| redesign | 25,150 | 3,265 | 13.0% |

- **Lift:** redesign converts **+29.4%** relative to control (95% credible interval 23.0% to 35.7%).
- **Win probability:** redesign above 99%, control below 1%. Flagsmith reports "Winner Probability Confirmed".
- **Split check:** the sample-ratio test gives p = 0.15, so the 50/50 split is healthy and the comparison is not distorted by uneven assignment.

![Results: hypothesis, rollout, winner probability above 99%, lift +29.4%](assets/results.png)
![Analysis: lift +29.4%, credible interval 23.0% to 35.7%](assets/analysis.png)
![Exposures: enrollment over time](assets/exposure.png)

**Explanation.** The result matches the effect we built into the traffic: 10.0% against 13.0% is exactly the planned gap, and the measured relative lift (+29.4%) is the same thing expressed as a percentage of control's rate (13 / 10 = +30%). That the planted effect comes back out of the Experimentation UI shows the whole path works: SDK exposure and purchase events, the Flagsmith database warehouse, and the results computation. Because the traffic is simulated, this validates the pipeline, not the redesign itself.

Two things we learned about Experimentation on self-hosted Flagsmith 2.295.2: results are computed only when `POST /experiments/{id}/results/refresh/` is called (the dashboard's Refresh button; limited to once per 5 minutes), and with the Flagsmith database warehouse the first results appeared within seconds of a refresh, not hours.

To reproduce it:

```bash
scripts/track1.sh up         # Flagsmith on :8100, demo app on :3101, 15 RPS over 50,000 identities
scripts/track1.sh status     # event counts per variant straight from its Postgres
scripts/track1.sh refresh    # ask Flagsmith to compute results (it rate-limits to once per 5 minutes)
scripts/track1.sh results    # print the stored results
```

Then open <http://localhost:8100> (same login) and go to Experiments.

## Track 3: self-hosted Flagsmith, reusable

- **How Flagsmith runs:** Docker Compose in this repo, pinned release tag `2.295.2`, with Postgres and the task processor, Experimentation switched on with the Flagsmith database warehouse. Native arm64, no emulation. A one-shot `bootstrap` service configures it through the Admin API, so there are no dashboard clicks.
- **What we built around it:** a variant-level guardrail service in Go that acts through Flagsmith's own Admin API and reads its kill switch with the Flagsmith Go SDK; a demo app that uses the Flagsmith Node SDK for flags, exposures and conversions; a load generator; an idempotent bootstrap script; a decision simulator; and an end-to-end test that runs in CI.
- **How another developer reuses it:**
  - *Try it:* clone, `docker compose up -d --build`, and open the demo (see [Quickstart](#quickstart)).
  - *Protect your own flag:* the multivariate flag needs to be served by a self-hosted Flagsmith (tested on 2.295.2) and your app must expose a per-variant error counter and request counter to Prometheus. Then edit `tripwire.yaml`: set `flag`, `control`, `flagsmith.api_url`, `prometheus_url` and the two PromQL queries (`$variant` and `$window` are filled in by Tripwire), and give the container `FLAGSMITH_ENV_KEY` (the environment key) and `FLAGSMITH_ADMIN_TOKEN` (an Admin API token). Start with `mode: dry_run` and watch the log and webhook before switching to `enforce`.
  - *Add a signal:* a guardrail is just two numbers (`errors`, `total`) over a window. The `GuardrailSource` interface in `tripwire/internal/source` is where a new source (SQL on a warehouse, for example) plugs in.
  - *Check your change:* `cd tripwire && go test -race ./...` (unit tests), `bash scripts/e2e.sh --quick` (real stack), `go run ./cmd/tripwire simulate -sweep` (false-pull rates for your settings).

## Limitations

- The only guardrail source is Prometheus (two guardrails ship: error rate and slow requests). The `GuardrailSource` interface is built for more, such as SQL on the events warehouse, but only Prometheus exists.
- The demo uses the Flagsmith database warehouse, which Flagsmith describes as a trial option. Production should use ClickHouse or Databricks.
- Experimentation is in beta and its API may change. Tripwire's pull depends on the experiment rollout endpoint in 2.295.2 (it falls back to the feature state when no experiment is running).
- Restoring a pulled variant is manual by design (`restore` command, or `docker compose run --rm bootstrap` for the demo). Tripwire never re-enables a variant on its own.
- A pull compromises the running experiment's statistics. Tripwire tags the feature, but it cannot repair the experiment's data.
- Metrics come from Prometheus `increase()` over a short window, so counts are slightly extrapolated; use a longer window in production.
- The statistics assume independent errors at constant rates. Bursty real traffic can raise false pulls above the backtest figures; use `dry_run` first and consider `min_relative_increase`.
- Demo credentials (`Tripwire-demo-1`, fixed environment key and admin token) are for local use only. Bootstrap sets the admin token with one SQL update because Flagsmith has no API to choose a token.
- One Tripwire instance, one Flagsmith environment.
- The Flagsmith Go SDK requires Go 1.25, which is newer than the Go 1.22+ we started from.
