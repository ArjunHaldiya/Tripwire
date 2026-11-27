/**
 * Tripwire demo app: a fake checkout page behind the Flagsmith flag `checkout_redesign`.
 *
 *  - GET  /checkout?user=ID   evaluates the flag for that identity, renders control or redesign,
 *                             sets X-Variant, counts metrics, optionally fails (injected errors),
 *                             and records a Flagsmith exposure event.
 *  - POST /purchase?user=ID   records a `purchase` conversion event (what the experiment measures).
 *  - POST /admin/inject?variant=redesign&rate=0.4            inject a server-side error rate (HTTP 500s)
 *    POST /admin/inject?variant=redesign&delay_ms=800&delay_rate=1
 *                                                            inject latency: delay that fraction (default 1)
 *                                                            of the variant's /checkout requests
 *    POST /admin/heal (clears both) | GET /admin/state       (for the demo)
 *  - GET  /metrics            Prometheus: app_requests_total{variant}, app_errors_total{variant},
 *                             app_purchases_total{variant}, app_request_duration_seconds{variant} (histogram)
 *  - GET  /                   control panel page, GET /healthz liveness.
 *
 * Flagsmith usage: the official Node SDK (@flagsmith/nodejs) in REMOTE evaluation mode, because only
 * remote evaluation returns experiment metadata (flag.experiment, flag.variant), which exposure events
 * need. Results are cached per identity for CACHE_TTL_MS so ~20 req/s does not hammer the Flagsmith
 * API, while a change made by Tripwire (redesign -> 0%) still reaches users within a few seconds.
 *
 * Config (env): PORT=3000, FLAGSMITH_API_URL=http://flagsmith:8000/api/v1, FLAGSMITH_ENV_KEY (required),
 * FLAGSMITH_EVENTS_URL (optional, default derived from the API URL), CACHE_TTL_MS=4000.
 */
import crypto from 'node:crypto';
import express from 'express';
import client from 'prom-client';
import pino from 'pino';
import { Flagsmith, DefaultFlag } from '@flagsmith/nodejs';
import { renderCheckout, renderIndex } from './pages.js';

const PORT = Number(process.env.PORT || 3000);
const API_URL = (process.env.FLAGSMITH_API_URL || 'http://flagsmith:8000/api/v1').replace(/\/+$/, '');
const ENV_KEY = process.env.FLAGSMITH_ENV_KEY;
const CACHE_TTL_MS = Number(process.env.CACHE_TTL_MS || 4000);
const FLAG = 'checkout_redesign';
const VARIANTS = ['control', 'redesign'];

if (!ENV_KEY) {
  console.error('FLAGSMITH_ENV_KEY is not set. Run scripts/bootstrap.sh (it writes .env) and restart.');
  process.exit(1);
}

// --- Logging: the SDK logs through pino. Throttle warnings/errors to one per 30s so a broken events API
// (e.g. warehouse not connected yet) cannot flood the logs or slow the app.
let lastWarn = 0;
const logger = pino({
  level: 'warn',
  hooks: {
    logMethod(args, method, level) {
      if (level >= 40 && level < 60) { // warn + error
        if (Date.now() - lastWarn < 30000) return;
        lastWarn = Date.now();
      }
      method.apply(this, args);
    },
  },
});

// --- Flagsmith client -------------------------------------------------------------------------
// Tiny TTL cache implementing the SDK's cache interface (get/set). The SDK stores flags per identity.
const ttlCache = new Map();
const cache = {
  async get(key) {
    const hit = ttlCache.get(key);
    if (!hit) return undefined;
    if (hit.expires < Date.now()) { ttlCache.delete(key); return undefined; }
    return hit.value;
  },
  async set(key, value) {
    if (ttlCache.size > 20000) ttlCache.clear(); // crude bound, fine for a demo
    ttlCache.set(key, { value, expires: Date.now() + CACHE_TTL_MS });
  },
};

// The SDK posts to `<eventsApiUrl>v1/events` (no trailing slash). Flagsmith's route is `/api/v1/events/`,
// so this fetch wrapper adds the slash (otherwise Django answers with a redirect that drops the POST).
const fetchWithSlash = (url, init) => {
  const u = new URL(url);
  if (u.pathname.endsWith('/v1/events')) u.pathname += '/';
  return fetch(u, init);
};

const flagsmith = new Flagsmith({
  environmentKey: ENV_KEY,
  apiUrl: API_URL + '/',
  requestTimeoutSeconds: 2,
  retries: 1,
  cache,
  logger,
  fetch: fetchWithSlash,
  // If Flagsmith is unreachable, fall back to control rather than failing the page.
  defaultFlagHandler: () => new DefaultFlag('control', true),
  enableEvents: true,
  eventProcessorConfig: {
    eventsApiUrl: process.env.FLAGSMITH_EVENTS_URL || API_URL.replace(/v1$/, ''),
    flushInterval: 2000,
    requestTimeoutMs: 2000,
    retryBackoffMs: 200,
  },
});

/** Evaluate the flag for an identity. Returns {variant, flag}; variant is always control|redesign. */
async function evaluate(identity) {
  const flags = await flagsmith.getIdentityFlags(identity);
  const flag = flags.getFlag(FLAG);
  const value = String(flag.value ?? 'control');
  return { variant: VARIANTS.includes(value) ? value : 'control', flag };
}

// --- Metrics ----------------------------------------------------------------------------------
const registry = new client.Registry();
const mk = (name, help) => new client.Counter({ name, help, labelNames: ['variant'], registers: [registry] });
const requests = mk('app_requests_total', 'Checkout requests by variant (includes failed ones)');
const errors = mk('app_errors_total', 'Failed (HTTP 500) checkout requests by variant');
const purchases = mk('app_purchases_total', 'Purchase conversions by variant');
// Pre-initialise both label values so the series exist (at 0) before the first request.
for (const v of VARIANTS) for (const c of [requests, errors, purchases]) c.inc({ variant: v }, 0);

// Latency of /checkout (200s and 500s alike). Tripwire's slow_requests guardrail counts requests over
// 0.5s, so 0.5 must stay a bucket boundary.
const duration = new client.Histogram({
  name: 'app_request_duration_seconds', help: 'Checkout request duration by variant',
  labelNames: ['variant'], buckets: [0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5], registers: [registry],
});
for (const v of VARIANTS) duration.zero({ variant: v });

// --- Demo state: injected error rates / delays and a ring buffer of recent variants ----------
const injected = { control: 0, redesign: 0 };
const delays = { control: { delay_ms: 0, rate: 1 }, redesign: { delay_ms: 0, rate: 1 } };
const recent = []; // last 200 checkout variants, for the control panel
const remember = (variant) => { recent.push(variant); if (recent.length > 200) recent.shift(); };
const state = () => ({
  injected,
  latency: delays,
  recent: Object.fromEntries(VARIANTS.map((v) => [v, recent.filter((x) => x === v).length])),
  recent_window: recent.length,
});

// --- HTTP -------------------------------------------------------------------------------------
const app = express();
app.disable('x-powered-by');

/** Identity: ?user= wins, else the `uid` cookie, else a new random id (and set the cookie). */
function identityOf(req, res) {
  if (req.query.user) return String(req.query.user).slice(0, 100);
  const m = /(?:^|;\s*)uid=([^;]+)/.exec(req.headers.cookie || '');
  if (m) return decodeURIComponent(m[1]);
  const uid = 'web-' + crypto.randomBytes(6).toString('hex');
  res.setHeader('Set-Cookie', `uid=${uid}; Path=/; Max-Age=31536000`);
  return uid;
}

app.get('/healthz', (_req, res) => res.send('ok'));

app.get('/metrics', async (_req, res) => {
  res.set('Content-Type', registry.contentType).send(await registry.metrics());
});

app.get('/checkout', async (req, res) => {
  const t0 = process.hrtime.bigint();
  const user = identityOf(req, res);
  const { variant, flag } = await evaluate(user);
  res.setHeader('X-Variant', variant);
  requests.inc({ variant });
  remember(variant);

  // Injected latency: this fraction of the variant's requests is held for delay_ms before answering.
  const d = delays[variant];
  if (d.delay_ms > 0 && Math.random() < d.rate) await new Promise((r) => setTimeout(r, d.delay_ms));
  const observe = () => duration.observe({ variant }, Number(process.hrtime.bigint() - t0) / 1e9);

  // Injected failure: with probability `rate`, this variant returns a 500.
  if (Math.random() < injected[variant]) {
    errors.inc({ variant });
    observe();
    return res.status(500).send('Internal error (injected)');
  }

  // Exposure event: "this identity saw this variant". Only recorded when the identity is enrolled in
  // a running experiment (flag.experiment.inExperiment) and the variant has a label. Flagsmith joins
  // exposures with later conversions per identity. Fire-and-forget: buffered, flushed every 2s.
  if (flag.experiment?.inExperiment && flag.variant) {
    flagsmith.trackExposureEvent(FLAG, {
      identifier: user,
      value: flag.variant,
      metadata: { experiment_id: flag.experiment.id },
    });
  }
  observe();
  res.send(renderCheckout(variant, user));
});

app.post('/purchase', async (req, res) => {
  const user = identityOf(req, res);
  const { variant } = await evaluate(user);
  // Conversion event; the event name must match the experiment metric ("purchase").
  flagsmith.trackEvent('purchase', { identifier: user, value: 1, metadata: { variant } });
  purchases.inc({ variant });
  res.json({ variant });
});

app.get('/', (_req, res) => res.send(renderIndex()));
app.get('/admin/state', (_req, res) => res.json(state()));

app.post('/admin/inject', (req, res) => {
  const variant = String(req.query.variant || 'redesign');
  const q = req.query;
  if (!VARIANTS.includes(variant)) return res.status(400).json({ error: 'need variant=control|redesign' });
  if (q.delay_ms !== undefined) {
    // Latency injection (errors untouched unless `rate` is also given).
    const delayMs = Number(q.delay_ms), delayRate = Number(q.delay_rate ?? 1);
    if (!(delayMs >= 0 && delayMs <= 10000 && delayRate >= 0 && delayRate <= 1)) {
      return res.status(400).json({ error: 'need delay_ms in [0,10000] and delay_rate in [0,1]' });
    }
    delays[variant] = { delay_ms: delayMs, rate: delayRate };
    console.log(`inject: ${variant} delay -> ${delayMs}ms on ${delayRate} of requests`);
  }
  if (q.rate !== undefined || q.delay_ms === undefined) {
    const rate = Number(q.rate ?? 0.4);
    if (!(rate >= 0 && rate <= 1)) return res.status(400).json({ error: 'need rate in [0,1]' });
    injected[variant] = rate;
    console.log(`inject: ${variant} error rate -> ${rate}`);
  }
  res.json(state());
});

app.post('/admin/heal', (_req, res) => {
  for (const v of VARIANTS) { injected[v] = 0; delays[v] = { delay_ms: 0, rate: 1 }; }
  console.log('heal: all injected error rates and delays cleared');
  res.json(state());
});

// Express 5 forwards async errors here; a bad request must never kill the process.
app.use((err, _req, res, _next) => {
  console.error('request failed:', err);
  res.status(500).send('error');
});

const server = app.listen(PORT, () => console.log(`demo-app listening on :${PORT}, flagsmith=${API_URL}`));

// Flush buffered events on shutdown (compose stop sends SIGTERM).
for (const sig of ['SIGTERM', 'SIGINT']) {
  process.on(sig, async () => {
    server.close();
    await flagsmith.close(2000).catch(() => {});
    process.exit(0);
  });
}
