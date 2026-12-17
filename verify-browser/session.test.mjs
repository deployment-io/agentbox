// session.test.mjs runs run.mjs, unchanged, in a real headless Chromium
// against a fake frontend + backend preview pair and checks what a signed-in
// check sees across a full page load (a url other than the front page, and a
// goto step):
//
//   - previews under one parent domain (*.<org>.deploymentpreview.com) stay
//     signed in: the backend's host-only SameSite=Strict refresh cookie is
//     same-site there, so the frontend's cold-load refresh call carries it;
//   - previews on separate *.cloudfront.net hosts (cross-site: cloudfront.net
//     is a public suffix) sign out, which signed_out_on_load reports.
//
// The fake pair copies the real one's session shape: app-server issues the
// refresh cookie host-only (HttpOnly, Secure, SameSite=Strict, no Domain —
// kit's UseHostOnlyCookie), and the dashboard keeps its access token in
// memory and, on every cold load, POSTs /v1/refresh-token with credentials
// (dashboard src/utils/session.ts).
//
// Every host resolves to a local TLS server through a local CONNECT proxy
// (run.mjs's proxy argument). The certificate is self-signed, made with
// openssl for the run; a --import hook makes the browser context accept it,
// which is the only thing the test changes about run.mjs's browser.
//
// Needs playwright-core installed (npm ci) and Chromium's headless shell
// (node node_modules/playwright-core/cli.js install --only-shell chromium),
// and openssl; without them it is skipped, so the pure-logic `node --test`
// run needs neither.
import assert from 'node:assert/strict';
import { execFileSync, spawn } from 'node:child_process';
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import http from 'node:http';
import https from 'node:https';
import { createRequire } from 'node:module';
import net from 'node:net';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { after, before, describe, it } from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const here = dirname(fileURLToPath(import.meta.url));
const TOKEN = 'refresh-token-value';

const SHARED = {
  dash: 'dashboard-production-abc123.org1.deploymentpreview.com',
  api: 'app-server-production-abc123.org1.deploymentpreview.com',
};
const CROSS_SITE = { dash: 'd111111abcdef8.cloudfront.net', api: 'd222222abcdef8.cloudfront.net' };

// skipReason is why the test can't run here, or '' when it can.
async function skipReason() {
  let chromium;
  try {
    const require = createRequire(join(here, 'package.json'));
    ({ chromium } = require(require.resolve('playwright-core')));
  } catch {
    return 'playwright-core is not installed (npm ci)';
  }
  try {
    const browser = await chromium.launch({ headless: true });
    await browser.close();
  } catch {
    return "Chromium's headless shell is not installed";
  }
  try {
    execFileSync('openssl', ['version'], { stdio: 'ignore' });
  } catch {
    return 'openssl is not installed';
  }
  return '';
}

const reason = await skipReason();

describe('a signed-in check across a full page load', { skip: reason || false }, () => {
  let dir;
  let tls;
  let proxy;
  let proxyAddr;
  let hook;
  const apiLog = [];

  before(async () => {
    dir = await mkdtemp(join(tmpdir(), 'verify-browser-session-'));
    const san = [SHARED.dash, SHARED.api, CROSS_SITE.dash, CROSS_SITE.api].map((h) => `DNS:${h}`).join(',');
    execFileSync(
      'openssl',
      ['req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1', '-subj', '/CN=verify-browser-test',
        '-addext', `subjectAltName=${san}`, '-keyout', join(dir, 'key.pem'), '-out', join(dir, 'cert.pem')],
      { stdio: 'ignore' },
    );
    tls = https.createServer({ key: await readFile(join(dir, 'key.pem')), cert: await readFile(join(dir, 'cert.pem')) }, handle);
    await new Promise((r) => tls.listen(0, '127.0.0.1', r));
    proxy = http.createServer((_req, res) => res.writeHead(405).end());
    proxy.on('connect', (_req, sock, head) => {
      const up = net.connect(tls.address().port, '127.0.0.1', () => {
        sock.write('HTTP/1.1 200 Connection Established\r\n\r\n');
        up.write(head);
        up.pipe(sock);
        sock.pipe(up);
      });
      up.on('error', () => sock.destroy());
      sock.on('error', () => up.destroy());
    });
    await new Promise((r) => proxy.listen(0, '127.0.0.1', r));
    proxyAddr = `127.0.0.1:${proxy.address().port}`;
    hook = join(dir, 'accept-test-cert.mjs');
    const pw = pathToFileURL(createRequire(join(here, 'package.json')).resolve('playwright-core')).href;
    await writeFile(
      hook,
      `import pw from ${JSON.stringify(pw)};
const launch = pw.chromium.launch.bind(pw.chromium);
pw.chromium.launch = async (...args) => {
  const browser = await launch(...args);
  const newContext = browser.newContext.bind(browser);
  browser.newContext = (options = {}) => newContext({ ...options, ignoreHTTPSErrors: true });
  return browser;
};
`,
    );
  });

  after(async () => {
    tls?.close();
    proxy?.close();
    if (dir) await rm(dir, { recursive: true, force: true });
  });

  // handle serves both fake pairs, routing by Host.
  function handle(req, res) {
    const host = (req.headers.host ?? '').split(':')[0];
    const pair = [SHARED, CROSS_SITE].find((p) => p.dash === host || p.api === host);
    if (pair && host === pair.dash) {
      res.writeHead(200, { 'content-type': 'text/html' }).end(dashboardPage(pair.api));
      return;
    }
    if (!pair) {
      res.writeHead(404).end();
      return;
    }
    const cors = {
      'access-control-allow-origin': `https://${pair.dash}`,
      'access-control-allow-credentials': 'true',
      'access-control-allow-headers': 'content-type',
      'access-control-allow-methods': 'POST, OPTIONS',
      vary: 'Origin',
    };
    if (req.method === 'OPTIONS') {
      res.writeHead(204, cors).end();
      return;
    }
    req.resume();
    req.on('end', () => {
      const sent = (req.headers.cookie ?? '').split(/;\s*/).includes(`refresh=${TOKEN}`);
      apiLog.push({ host, path: req.url, cookieSent: sent });
      const ok = req.url === '/v1/login' || (req.url === '/v1/refresh-token' && sent);
      const headers = { ...cors, 'content-type': 'application/json' };
      if (ok) {
        headers['set-cookie'] = `refresh=${TOKEN}; Path=/; Max-Age=7200; HttpOnly; Secure; SameSite=Strict`;
      }
      res.writeHead(200, headers).end(JSON.stringify(ok ? { success: true, data: { token: 'access' } } : { success: false }));
    });
  }

  async function check(name, pair) {
    const input = {
      schema_version: 1,
      allowed_hosts: [pair.dash, pair.api],
      url: `https://${pair.dash}/dashboard/approvals`,
      timeout_ms: 60000,
      sign_in: { url: `https://${pair.dash}/signin`, email: 'qa-member-1234abcd@example.com', password: 'test-password-0123456789' },
      steps: [
        { action: 'wait_for', text: 'You are on /dashboard/approvals' },
        { action: 'goto', url: `https://${pair.dash}/dashboard/settings` },
        { action: 'wait_for', text: 'You are on /dashboard/settings' },
      ],
      assertions: [{ type: 'url_path', path: '/dashboard/settings' }],
    };
    const inputPath = join(dir, `${name}.json`);
    const resultPath = join(dir, `${name}-result.json`);
    await writeFile(inputPath, JSON.stringify(input));
    await new Promise((resolve, reject) => {
      const p = spawn(process.execPath, ['--import', pathToFileURL(hook).href, join(here, 'run.mjs'), inputPath, resultPath, proxyAddr], {
        stdio: 'ignore',
      });
      p.on('error', reject);
      p.on('exit', resolve);
    });
    return JSON.parse(await readFile(resultPath, 'utf8'));
  }

  it('stays signed in on previews under one parent domain', async () => {
    const r = await check('shared', SHARED);
    assert.equal(r.status, 'completed', JSON.stringify(r));
    assert.equal(r.sign_in.signed_in, true, JSON.stringify(r.sign_in));
    assert.equal(r.sign_in.signed_out_on_load, false, JSON.stringify(r.sign_in));
    assert.deepEqual(
      r.steps.map((s) => s.ok),
      [true, true, true],
      JSON.stringify(r.steps),
    );
    assert.equal(r.verdict, 'pass', JSON.stringify(r));
    // Both full loads' refresh calls carried the cookie.
    const refreshes = apiLog.filter((e) => e.host === SHARED.api && e.path === '/v1/refresh-token');
    assert.equal(refreshes.length, 2, JSON.stringify(apiLog));
    assert.ok(refreshes.every((e) => e.cookieSent), JSON.stringify(apiLog));
    // The browser never refused the cookie for the backend's own host; the
    // frontend's host not getting it (DomainMismatch) is how it should be.
    assert.ok(!r.sign_in.refused_cookies.some((c) => c.host === SHARED.api), JSON.stringify(r.sign_in.refused_cookies));
  });

  it('signs out on previews on separate cloudfront.net hosts', async () => {
    const r = await check('cross-site', CROSS_SITE);
    assert.equal(r.sign_in.signed_in, true, JSON.stringify(r.sign_in));
    assert.equal(r.sign_in.signed_out_on_load, true, JSON.stringify(r.sign_in));
    assert.equal(new URL(r.final_url).pathname, '/signin', JSON.stringify(r));
    assert.ok(r.sign_in.refused_cookies.some((c) => c.host === CROSS_SITE.api && c.name === 'refresh'), JSON.stringify(r.sign_in.refused_cookies));
  });
});

// dashboardPage is the fake frontend: one page for every path. Signed out on
// any path but /signin, it goes to /signin; there, signing in keeps the token
// in memory and moves to /dashboard without a page load.
function dashboardPage(apiHost) {
  return `<!doctype html><html><head><title>fake dashboard</title></head><body><div id="app">Loading</div>
<script>
let accessToken = null;
const post = (path, body) => fetch('https://${apiHost}/v1' + path, {
  method: 'POST', credentials: 'include', headers: { 'content-type': 'application/json' },
  body: body ? JSON.stringify(body) : null,
}).then((r) => r.json()).catch(() => ({}));
function show() {
  const app = document.getElementById('app');
  if (accessToken) {
    app.innerHTML = '<h1>Signed in</h1><p>You are on ' + location.pathname + '</p>';
    return;
  }
  if (location.pathname !== '/signin') { location.replace('/signin'); return; }
  app.innerHTML = '<form id="f"><input type="email" name="email"><input type="password" name="password"><button>Sign in</button></form>';
  document.getElementById('f').addEventListener('submit', async (e) => {
    e.preventDefault();
    const fd = new FormData(e.target);
    const res = await post('/login', { email: fd.get('email'), password: fd.get('password') });
    if (res.success) { accessToken = res.data.token; history.pushState({}, '', '/dashboard'); show(); }
  });
}
(async () => {
  if (location.pathname !== '/signin') {
    const res = await post('/refresh-token');
    if (res.success) accessToken = res.data.token;
  }
  show();
})();
</script></body></html>`;
}
