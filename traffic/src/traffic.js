// Tripwire traffic generator. Zero dependencies (Node 20, node:http).
//
// Model: IDENTITIES unique visitors (user-0 .. user-N-1). Every 10ms tick we add RPS*dt "credits"
// and fire one GET /checkout?user=ID per whole credit (random identity), so the rate does not
// drift and a slow tick catches up (credit is capped at 1s worth, and in-flight requests are
// capped, so a stalled target cannot cause a burst or memory growth).
//
// Conversions: each identity gets ONE random number u in [0,1), rolled the first time we see it
// get a 200. When it is served variant v and has not purchased yet, it buys iff u < P(v).
// So exactly ~P(control) of control identities and ~P(redesign) of redesign identities convert
// (known true effect, per unique identity), and nobody converts twice per run. 5xx = no roll.
//
// Env: TARGET_URL RPS IDENTITIES P_PURCHASE_CONTROL P_PURCHASE_REDESIGN DURATION_SECONDS(0=forever)
//      WAIT_FOR_TARGET(true: poll /healthz up to 120s first)
const http = require('node:http');
const https = require('node:https');

const env = (k, d) => (process.env[k] === undefined || process.env[k] === '' ? d : process.env[k]);
const TARGET = new URL(env('TARGET_URL', 'http://demo-app:3000'));
const RPS = Number(env('RPS', 20));
const IDENTITIES = Number(env('IDENTITIES', 1000));
const P = { control: Number(env('P_PURCHASE_CONTROL', 0.10)), redesign: Number(env('P_PURCHASE_REDESIGN', 0.13)) };
const DURATION = Number(env('DURATION_SECONDS', 0));
const WAIT = env('WAIT_FOR_TARGET', 'true') !== 'false';
const MAX_INFLIGHT = 200;
const TICK_MS = 10;

const lib = TARGET.protocol === 'https:' ? https : http;
const agent = new lib.Agent({ keepAlive: true, maxSockets: MAX_INFLIGHT + 50 });
const log = (msg) => console.log(`${new Date().toISOString()} traffic ${msg}`);

// Small promise wrapper around node:http. Resolves {status, variant}; rejects on network error/timeout.
function call(method, path) {
  return new Promise((resolve, reject) => {
    const req = lib.request(
      { agent, method, hostname: TARGET.hostname, port: TARGET.port, path, timeout: 5000 },
      (res) => {
        res.resume(); // discard body
        res.on('end', () => resolve({ status: res.statusCode, variant: res.headers['x-variant'] }));
      },
    );
    req.on('timeout', () => req.destroy(new Error('timeout')));
    req.on('error', reject);
    req.end();
  });
}

const rolls = new Map(); // identity -> u (purchase roll)
const purchased = new Set();
const seen = { control: new Set(), redesign: new Set() }; // unique identities per variant
const boughtBy = { control: new Set(), redesign: new Set() };
const total = { requests: 0, errors5xx: 0, netErrors: 0, control: 0, redesign: 0, purchases: 0 };
let last = { ...total };
let lastAt = Date.now();
let inflight = 0;
let pausedUntil = 0;
let consecutiveNetErrors = 0;
let stopping = false;

async function visit() {
  const id = `user-${Math.floor(Math.random() * IDENTITIES)}`;
  inflight++;
  total.requests++;
  try {
    const { status, variant } = await call('GET', `/checkout?user=${encodeURIComponent(id)}`);
    consecutiveNetErrors = 0;
    if (status >= 500) { total.errors5xx++; return; }
    if (status !== 200) return;
    if (variant in P) {
      total[variant]++;
      seen[variant].add(id);
      if (!rolls.has(id)) rolls.set(id, Math.random());
      if (!purchased.has(id) && rolls.get(id) < P[variant]) {
        purchased.add(id); // mark first so concurrent visits cannot double-buy
        const r = await call('POST', `/purchase?user=${encodeURIComponent(id)}`);
        if (r.status === 200) { total.purchases++; boughtBy[variant].add(id); }
        else purchased.delete(id); // retry on a later visit
      }
    }
  } catch (e) {
    total.netErrors++;
    consecutiveNetErrors++;
    pausedUntil = Date.now() + Math.min(2000, 100 * consecutiveNetErrors); // brief back-off
  } finally {
    inflight--;
  }
}

async function waitForTarget() {
  const deadline = Date.now() + 120000;
  while (!stopping && Date.now() < deadline) {
    try {
      const r = await call('GET', '/healthz');
      if (r.status === 200) { log(`target up: ${TARGET.origin}`); return; }
    } catch (_) { /* not up yet */ }
    await new Promise((r) => setTimeout(r, 1000));
  }
  log('target not healthy after 120s, starting anyway');
}

function stats() {
  const dReq = total.requests - last.requests;
  const secs = Math.max(0.001, (Date.now() - lastAt) / 1000);
  const pct = (v) => (seen[v].size ? ((100 * boughtBy[v].size) / seen[v].size).toFixed(1) : '-');
  log(
    `requests=${total.requests} rps=${(dReq / secs).toFixed(1)} 5xx=${total.errors5xx} neterr=${total.netErrors} ` +
      `control=${total.control} redesign=${total.redesign} ` +
      `purchases=${total.purchases} (control ${boughtBy.control.size}/${seen.control.size}=${pct('control')}%, ` +
      `redesign ${boughtBy.redesign.size}/${seen.redesign.size}=${pct('redesign')}%)`,
  );
  last = { ...total };
  lastAt = Date.now();
}

async function main() {
  log(`start target=${TARGET.origin} rps=${RPS} identities=${IDENTITIES} p=${JSON.stringify(P)} duration=${DURATION}s`);
  if (WAIT) await waitForTarget();
  const startedAt = Date.now();
  let credit = 0;
  let prev = Date.now();
  const statsTimer = setInterval(stats, 10000);
  const tick = setInterval(() => {
    const now = Date.now();
    credit = Math.min(credit + ((now - prev) / 1000) * RPS, RPS); // catch-up, capped at 1s of burst
    prev = now;
    if (now < pausedUntil) { credit = 0; return; } // backing off after network errors
    while (credit >= 1 && inflight < MAX_INFLIGHT) { credit -= 1; visit(); }
    if (DURATION > 0 && now - startedAt >= DURATION * 1000) stop();
  }, TICK_MS);

  function stop() {
    if (stopping) return;
    stopping = true;
    clearInterval(tick);
    clearInterval(statsTimer);
    stats();
    log('stopped');
    agent.destroy();
    process.exit(0);
  }
  stopFn = stop;
}

let stopFn = null; // set once the loop runs; before that (waiting for target) just exit
for (const sig of ['SIGTERM', 'SIGINT']) process.on(sig, () => (stopFn ? stopFn() : process.exit(0)));
main();
