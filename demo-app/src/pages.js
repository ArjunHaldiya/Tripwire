// Plain-HTML pages. No frontend framework on purpose.

const page = (title, body, extraStyle = '') => `<!doctype html>
<html><head><meta charset="utf-8"><title>${title}</title>
<style>body{font-family:system-ui,sans-serif;margin:0}${extraStyle}</style></head>
<body>${body}</body></html>`;

/** The checkout page. Deliberately very different per variant so the switch is visible on video. */
export function renderCheckout(variant, user) {
  if (variant === 'redesign') {
    return page('Checkout v2 redesign', `
      <div style="background:#7c3aed;color:#fff;padding:48px;text-align:center">
        <h1 style="font-size:56px;margin:0">Checkout v2 redesign</h1>
        <p style="font-size:20px">One-click checkout, now in purple.</p></div>
      <div style="padding:32px;text-align:center"><button style="font-size:24px;padding:16px 48px;border:0;border-radius:32px;background:#7c3aed;color:#fff">Buy now</button>
      <p style="color:#666">variant: redesign &middot; user: ${esc(user)}</p></div>`);
  }
  return page('Checkout v1', `
    <div style="background:#2563eb;color:#fff;padding:48px;text-align:center">
      <h1 style="font-size:56px;margin:0">Checkout v1</h1>
      <p style="font-size:20px">The classic three-step checkout.</p></div>
    <div style="padding:32px;text-align:center"><button style="font-size:20px;padding:12px 32px">Continue</button>
    <p style="color:#666">variant: control &middot; user: ${esc(user)}</p></div>`);
}

/** Control panel: injected error state, recent variant counts, and the demo buttons. */
export function renderIndex() {
  return page('Tripwire demo app', `
    <div style="max-width:640px;margin:40px auto;padding:0 16px">
      <h1>Tripwire demo app</h1>
      <p>Flag <code>checkout_redesign</code>. See <a href="/checkout">/checkout</a> (use <code>?user=ID</code> for a fixed identity).</p>
      <p><button id="inject" style="font-size:18px;padding:10px 20px;background:#dc2626;color:#fff;border:0;border-radius:6px">Inject errors into redesign</button>
         <button id="slow" style="font-size:18px;padding:10px 20px;background:#d97706;color:#fff;border:0;border-radius:6px">Inject latency into redesign</button>
         <button id="heal" style="font-size:18px;padding:10px 20px;border-radius:6px">Heal</button></p>
      <pre id="state" style="background:#f3f4f6;padding:16px;border-radius:6px">loading...</pre>
    </div>
    <script>
      async function refresh() {
        const s = await (await fetch('/admin/state')).json();
        document.getElementById('state').textContent =
          'injected error rate: control=' + s.injected.control + '  redesign=' + s.injected.redesign +
          '\\ninjected delay (ms): control=' + s.latency.control.delay_ms + '  redesign=' + s.latency.redesign.delay_ms +
          '\\nlast ' + s.recent_window + ' checkouts: control=' + s.recent.control + '  redesign=' + s.recent.redesign;
      }
      const post = (u) => fetch(u, { method: 'POST' }).then(refresh);
      document.getElementById('inject').onclick = () => post('/admin/inject?variant=redesign&rate=0.4');
      document.getElementById('slow').onclick = () => post('/admin/inject?variant=redesign&delay_ms=800');
      document.getElementById('heal').onclick = () => post('/admin/heal');
      refresh(); setInterval(refresh, 2000);
    </script>`);
}

const esc = (s) => String(s).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c]);
