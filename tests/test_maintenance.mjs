/* Actual maintenance-page JS against finite, synthetic local-only fixtures.
 * --logic-only uses Node's VM and a minimal DOM; browser mode uses the existing
 * Playwright/Chrome installation. This script never installs a browser/package.
 */
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import http from 'node:http';
import path from 'node:path';
import vm from 'node:vm';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';

const require = createRequire(import.meta.url);
const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const html = await fs.readFile(path.join(root, 'vod', 'maintenance.html'), 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)?.[1];
const marker = '// UI bindings:';
const token = 'synthetic-maintenance-admin-key-do-not-deploy';
const secondToken = 'synthetic-second-session-key-do-not-deploy';
const source = 'https://kick.com/jantoo/videos/11111111-2222-3333-4444-555555555555';
const checks = [];
let currentCheck = 'JavaScript and HTML validation';
const clone = value => JSON.parse(JSON.stringify(value));
const deferred = () => { let resolve; const promise = new Promise(done => { resolve = done; }); return { promise, resolve }; };

function fixture(now = () => Date.now()) {
  const f = {
    profile: 'sample', runtime: { paused: true, revision: 1, configuration_error: false },
    readinessMessage: 'Sentetik yerel kurulum. Gerçek platform doğrulaması yapılmadı.',
    startup: { state: 'not_installed', ready: true, issues: [], config_path: 'C:\\Users\\Fixture\\VOD-Studio\\config.sample.json' },
    policy: { enabled: false, min_age_days: 30, keep_latest: 3, max_delete_bytes: 20e9, revision: 1, config_error: false },
    samples: { items: [], busy: false, error: null }, calls: [], nextId: 1, nextCleanup: 1,
    cleanup: null, losePolicyAck: false, hook: null,
  };
  f.count = (method, endpoint) => f.calls.filter(c => c.method === method && (typeof endpoint === 'string' ? c.path === endpoint : endpoint.test(c.path))).length;
  f.ready = () => ({ profile: f.profile, runtime: clone(f.runtime), message: f.readinessMessage,
    checks: [{ label: 'Yerel FFmpeg', detail: 'Sentetik hazır durum; gerçek VOD okunmadı.', ok: true },
      { label: 'YouTube hedefi', detail: 'Yapılandırma mevcut; hesap doğrulaması ve yükleme denenmedi.', ok: false }] });
  f.plan = () => ({ token: 'synthetic-cleanup-plan-' + f.nextCleanup++, file_count: 2, total_bytes: 3_000_000,
    estimated_reclaimable_bytes: 3_000_000, expires_at: now() / 1000 + 300,
    candidates: [{ job_id: 'completed-fixture', files: [{ name: 'vod-01.mp4', size_bytes: 2_000_000 }, { name: 'short-01.mp4', size_bytes: 1_000_000 }] }],
    skipped: [{ job_id: 'unfinished-fixture', reason: 'Tamamlanmamış iş korunuyor.' }], policy_revision: f.policy.revision });
  f.dispatch = async (endpoint, method = 'GET', body, authorization = 'Bearer ' + token) => {
    const call = { path: endpoint, method, body: body === undefined ? undefined : clone(body), authorization };
    f.calls.push(call);
    let reply;
    const ok = data => ({ status: 200, data: clone(data) });
    const error = (status, text) => ({ status, data: { error: text } });
    if (![token, secondToken].some(t => authorization === 'Bearer ' + t)) reply = error(401, 'Yönetim anahtarı kabul edilmedi.');
    else if (endpoint === '/api/session' && method === 'POST') reply = ok({ ok: true });
    else if (endpoint === '/api/session/logout' && method === 'POST') reply = ok({ ok: true });
    else if (endpoint === '/api/readiness' && method === 'GET') reply = ok(f.ready());
    else if (endpoint === '/api/startup' && method === 'GET') reply = ok(f.startup);
    else if (endpoint === '/api/storage/settings' && method === 'GET') reply = ok(f.policy);
    else if (endpoint === '/api/samples' && method === 'GET') reply = ok(f.samples);
    else if (endpoint === '/api/runtime' && method === 'POST') {
      if (body.expected_revision !== f.runtime.revision) reply = error(409, 'Çalışma ayarları değişti.');
      else { f.runtime = { paused: body.paused, revision: f.runtime.revision + 1, configuration_error: false }; reply = ok(f.runtime); }
    } else if (endpoint === '/api/samples' && method === 'POST') {
      if (f.profile !== 'sample') reply = error(409, 'Ayrı örnek profilini kullan.');
      else {
        const plan = { id: (f.nextId++).toString(16).padStart(32, '0'), status: 'planned', request: clone(body), message: 'Yerel plan; indirme başlamadı.', http_body_bytes: 0 };
        f.samples.items.unshift(plan); reply = { status: 201, data: clone(plan) };
      }
    } else if (/^\/api\/samples\/[a-f0-9]{32}\/run$/.test(endpoint) && method === 'POST') {
      if (f.runtime.paused || f.profile !== 'sample' || f.samples.busy) reply = error(409, 'Örnek çalıştırılamaz.');
      else {
        const id = endpoint.split('/')[3]; f.samples.busy = true;
        const plan = f.samples.items.find(x => x.id === id); if (plan) { plan.status = 'running'; plan.message = 'Sentetik çalışma.'; }
        reply = { status: 202, data: { id, status: 'running' } };
      }
    } else if (endpoint === '/api/storage/settings' && method === 'POST') {
      if (body.expected_revision !== f.policy.revision) reply = error(409, 'Temizleme ayarları değişti; taslağı koruyup durumu yenile.');
      else {
        const { expected_revision, ...settings } = body;
        f.policy = { ...settings, revision: f.policy.revision + 1, config_error: false };
        reply = ok(f.policy);
        if (f.losePolicyAck) { f.losePolicyAck = false; reply.raw = '{"acknowledgement_lost":'; }
      }
    } else if (endpoint === '/api/storage' && method === 'GET') reply = ok({ disk: { free_bytes: 8e9 }, totals: { reclaimable_bytes: 3_000_000 }, truncated: false });
    else if (endpoint === '/api/storage/plan' && method === 'POST') { f.cleanup = f.plan(); reply = ok(f.cleanup); }
    else if (endpoint === '/api/storage/cleanup' && method === 'POST') {
      if (!body.confirm || body.plan_token !== f.cleanup?.token || f.cleanup.expires_at * 1000 <= now() || f.cleanup.policy_revision !== f.policy.revision) reply = error(409, 'Temizleme planı değişti veya süresi doldu.');
      else { f.cleanup = null; reply = ok({ deleted_files: 2, deleted_bytes: 3_000_000, failed: [] }); }
    } else if (endpoint === '/api/startup' && method === 'POST') {
      if (body.action === 'install' && f.startup.ready && f.startup.state === 'not_installed') f.startup.state = 'installed';
      else if (body.action === 'remove' && f.startup.state === 'installed') f.startup.state = 'not_installed';
      else { reply = error(409, 'Başlangıç kaydı değişti.'); }
      reply ??= ok(f.startup);
    } else reply = error(404, 'Fixture dışındaki endpoint kullanılmadı.');
    return f.hook ? await f.hook(call, reply) : reply;
  };
  return f;
}

class Element {
  constructor(tag = 'div') { this.tagName = tag.toUpperCase(); this.children = []; this.hidden = false; this.disabled = false; this.checked = false; this.value = ''; this.open = false; this._text = ''; }
  set textContent(value) { this._text = String(value); this.children = []; }
  get textContent() { return this._text + this.children.map(c => typeof c === 'string' ? c : c.textContent).join(''); }
  append(...nodes) { this.children.push(...nodes); }
  replaceChildren(...nodes) { this._text = ''; this.children = [...nodes]; }
  showModal() { this.open = true; }
  close() { this.open = false; }
}

function harness() {
  const clock = { value: 1_800_000_000_000 }, elements = new Map(), storage = new Map();
  for (const match of html.matchAll(/<([a-z][a-z0-9]*)\b([^>]*\bid="([^"]+)"[^>]*)>/g)) {
    const element = new Element(match[1]), attributes = match[2];
    element.value = attributes.match(/\bvalue="([^"]*)"/)?.[1] ?? '';
    element.disabled = /\bdisabled\b/.test(attributes); element.hidden = /\bhidden\b/.test(attributes);
    elements.set(match[3], element);
  }
  elements.get('sample-height').value = '360';
  class TestDate extends Date { static now() { return clock.value; } }
  const backend = fixture(() => clock.value), requests = [], legacyStorage = new Map();
  const sandbox = { URL, Response, Date: TestDate, Intl, console,
    localStorage: { getItem: key => storage.get(key), setItem: (key, value) => storage.set(key, value), removeItem: key => storage.delete(key) },
    sessionStorage: { getItem: key => legacyStorage.get(key), setItem: (key, value) => legacyStorage.set(key, value), removeItem: key => legacyStorage.delete(key) },
    document: { getElementById: id => { assert.ok(elements.has(id), 'Unknown real DOM target ' + id); return elements.get(id); }, createElement: tag => new Element(tag) },
    fetch: async (url, options = {}) => {
      assert.match(url, /^\/api\//, 'Logic harness forbids non-local requests');
      requests.push({ url, options });
      const result = await backend.dispatch(url, options.method || 'GET', options.body === undefined ? undefined : JSON.parse(options.body), options.headers?.Authorization);
      return new Response(result.raw ?? JSON.stringify(result.data), { status: result.status, headers: { 'Content-Type': 'application/json' } });
    },
  };
  const exports = 'state,bytes,validRuntime,validCleanupPlan,render,api,connect,disconnect,refresh,perform,fillPolicy,policyChanged,sampleChanged,requestFromFields,policyFromFields,toggleRuntime,planSample,runSample,savePolicy,planCleanup,applyCleanup,requestStartup,confirmStartup';
  vm.runInNewContext(script.slice(0, script.indexOf(marker)) + `globalThis.MaintenanceTest={${exports}};})();`, sandbox);
  const app = sandbox.MaintenanceTest;
  return { app, backend, requests, elements, storage, clock, el: id => elements.get(id),
    sampleFields: () => { elements.get('sample-url').value = source; },
    login: async (value = token) => { await app.connect(value); } };
}

async function check(label, test) { currentCheck = label; await test(); checks.push(label); }

async function logicChecks() {
  await check('Actual JavaScript syntax, HTML targets and safe text rendering', () => {
    assert.equal(typeof script, 'string'); new vm.Script(script); assert.ok(script.includes(marker));
    const ids = [...html.matchAll(/\bid="([^"]+)"/g)].map(m => m[1]); assert.equal(ids.length, new Set(ids).size);
    for (const [, id] of script.matchAll(/\$\('([^']+)'\)/g)) assert.ok(ids.includes(id), 'Missing HTML target ' + id);
    assert.equal(script.includes('innerHTML'), false); assert.equal(script.includes('insertAdjacentHTML'), false);
  });
  await check('Rejected login shows feedback and authenticated requests use same-origin bearer headers', async () => {
    const h = harness(); await h.login('wrong-key');
    assert.equal(h.app.state.connected, false); assert.equal(h.el('feedback').hidden, false);
    assert.match(h.el('feedback').textContent, /anahtar|oturum/i);
    await h.login(); assert.equal(h.app.state.connected, true); assert.equal(h.storage.get('vod_studio_admin_token'), token);
    for (const r of h.requests.filter(r => r.options.headers.Authorization === 'Bearer ' + token)) {
      assert.equal(r.options.credentials, 'same-origin'); assert.equal(r.url.includes(token), false);
    }
    h.app.disconnect(); assert.equal(h.app.state.connected, false); assert.equal(h.storage.size, 0);
  });
  await check('Sample profile gates and local planning do not start a run or resume automation', async () => {
    const h = harness(); h.backend.profile = 'production'; await h.login(); h.sampleFields();
    assert.equal(h.el('sample-fields').disabled, true); await h.app.planSample(); assert.equal(h.backend.count('POST', '/api/samples'), 0);
    h.backend.profile = 'sample'; await h.app.refresh(); assert.equal(h.el('sample-fields').disabled, false);
    assert.equal(h.el('storage-section').hidden, true); assert.equal(h.el('youtube-guide').hidden, true);
    await h.app.planSample(); assert.equal(h.backend.count('POST', '/api/samples'), 1); assert.equal(h.app.state.samplePlan.status, 'planned');
    await h.app.runSample(); assert.equal(h.backend.count('POST', /\/run$/), 0); assert.equal(h.backend.count('POST', '/api/runtime'), 0);
    assert.equal(h.el('sample-run').disabled, true); assert.equal(h.backend.runtime.paused, true);
  });
  await check('Sample edits invalidate the exact plan and runtime uncertainty blocks downloads', async () => {
    const h = harness(); await h.login(); h.sampleFields(); await h.app.planSample();
    h.el('sample-start').value = '17'; h.app.sampleChanged(); assert.equal(h.app.state.samplePlan, null); assert.equal(h.el('sample-run').disabled, true);
    await h.app.planSample(); assert.equal(h.app.state.samplePlan.request.start_seconds, 17);
    for (const invalid of [null, {}, { paused: 'false', revision: 1 }, { paused: false, revision: -1 }, { paused: false, revision: 1.5 }]) assert.equal(Boolean(h.app.validRuntime(invalid)), false);
    h.backend.runtime = { paused: 'false', revision: 2 }; await h.app.refresh(); assert.equal(h.app.state.runtime, null);
    await h.app.runSample(); assert.equal(h.backend.count('POST', /\/run$/), 0);
    h.backend.runtime = { paused: true, revision: 3, configuration_error: true }; await h.app.refresh();
    await h.app.toggleRuntime(); assert.equal(h.backend.runtime.paused, true, 'Repair must remain paused');
    assert.equal(h.el('sample-run').disabled, true);
    await h.app.toggleRuntime(); assert.equal(h.backend.runtime.paused, false);
    await Promise.all([h.app.runSample(), h.app.runSample()]); assert.equal(h.backend.count('POST', /\/run$/), 1);
    assert.equal(h.app.state.samplePlan, null); assert.equal(h.backend.samples.busy, true);
  });
  await check('Sample field bounds reject unsupported hosts and excessive duration, quality and body budget', () => {
    const h = harness(); h.sampleFields();
    assert.equal(h.app.requestFromFields().max_download_bytes, 24 * 1048576);
    for (const [id, value] of [['sample-url', 'https://example.invalid/test'], ['sample-start', '-1'], ['sample-start', 'Infinity'], ['sample-seconds', '61'], ['sample-seconds', '29'], ['sample-height', '720'], ['sample-mib', '65'], ['sample-mib', '0'], ['sample-timeout', '301']]) {
      const previous = h.el(id).value; h.el(id).value = value; assert.throws(() => h.app.requestFromFields()); h.el(id).value = previous;
    }
  });
  await check('Policy refresh and compare-and-swap conflict preserve edits and their original revision', async () => {
    const h = harness(); h.backend.profile = 'production'; await h.login();
    h.el('policy-age').value = '45'; h.el('policy-enabled').checked = true; h.app.policyChanged();
    h.backend.policy = { ...h.backend.policy, min_age_days: 90, revision: 2 }; await h.app.refresh();
    assert.equal(h.el('policy-age').value, '45'); assert.equal(h.el('policy-enabled').checked, true);
    assert.equal(h.app.state.policyRevision, 1); assert.equal(h.app.state.policy.revision, 2);
    await h.app.savePolicy(); const post = h.backend.calls.find(c => c.path === '/api/storage/settings' && c.method === 'POST');
    assert.equal(post.body.expected_revision, 1); assert.equal(h.backend.policy.min_age_days, 90);
    assert.equal(h.app.state.policyDirty, true); assert.equal(h.el('policy-age').value, '45'); assert.equal(h.app.state.policyRevision, 1);
    assert.match(h.el('feedback').textContent, /değişti/);
  });
  await check('Lost policy acknowledgement never repeats a write and retains the unresolved draft', async () => {
    const h = harness(); h.backend.profile = 'production'; await h.login();
    h.el('policy-age').value = '46'; h.app.policyChanged(); h.backend.losePolicyAck = true; await h.app.savePolicy();
    assert.equal(h.backend.policy.min_age_days, 46); assert.equal(h.backend.policy.revision, 2);
    assert.equal(h.backend.count('POST', '/api/storage/settings'), 1); assert.equal(h.app.state.policyDirty, true);
    assert.equal(h.el('policy-age').value, '46'); assert.equal(h.app.state.policyRevision, 1);
    await h.app.refresh(); await h.app.refresh(); assert.equal(h.backend.count('POST', '/api/storage/settings'), 1);
    assert.match(h.el('feedback').textContent, /kendiliğinden tekrarlanmaz/);
  });
  await check('Cleanup requires a concrete plan, matching listed files and explicit checkbox', async () => {
    const h = harness(); h.backend.profile = 'production'; await h.login();
    await h.app.applyCleanup(); assert.equal(h.backend.count('POST', '/api/storage/cleanup'), 0);
    await h.app.planCleanup(); assert.equal(h.backend.count('POST', '/api/storage/plan'), 1);
    assert.equal(h.backend.count('POST', '/api/storage/cleanup'), 0); assert.equal(h.el('cleanup-confirm').checked, false);
    assert.match(h.el('cleanup-files').textContent, /completed-fixture \/ vod-01\.mp4/);
    assert.match(h.el('cleanup-files').textContent, /short-01\.mp4/); assert.equal(h.el('cleanup-apply').disabled, true);
    await h.app.applyCleanup(); assert.equal(h.backend.count('POST', '/api/storage/cleanup'), 0);
    const good = clone(h.app.state.cleanupPlan);
    for (const changes of [{ token: '' }, { expires_at: NaN }, { expires_at: Infinity }, { expires_at: 0 }, { file_count: 0 }, { file_count: 3 }, { candidates: [] }, { total_bytes: -1 }, { candidates: [{ files: [{ name: '../token.json', size_bytes: 1 }] }], file_count: 1 }]) {
      assert.equal(h.app.validCleanupPlan({ ...good, ...changes }), false);
    }
    h.el('cleanup-confirm').checked = true; h.app.render(); assert.equal(h.el('cleanup-apply').disabled, false);
    await Promise.all([h.app.applyCleanup(), h.app.applyCleanup()]); assert.equal(h.backend.count('POST', '/api/storage/cleanup'), 1);
    assert.equal(h.app.state.cleanupPlan, null); assert.equal(h.el('cleanup-confirm').checked, false);
    assert.deepEqual(h.backend.calls.find(c => c.path === '/api/storage/cleanup').body, { plan_token: good.token, confirm: true });
  });
  await check('Cleanup expiry is rechecked at click time and policy edits invalidate a plan', async () => {
    const h = harness(); h.backend.profile = 'production'; await h.login(); await h.app.planCleanup();
    h.el('cleanup-confirm').checked = true; h.app.render(); assert.equal(h.el('cleanup-apply').disabled, false);
    h.clock.value += 301000; // Deliberately no render before the click handler.
    await h.app.applyCleanup(); assert.equal(h.backend.count('POST', '/api/storage/cleanup'), 0);
    assert.equal(h.el('cleanup-apply').disabled, true);
    await h.app.planCleanup(); h.app.policyChanged(); assert.equal(h.app.state.cleanupPlan, null);
    await h.app.planCleanup(); assert.equal(h.backend.count('POST', '/api/storage/plan'), 2, 'Dirty policy must block another cleanup plan');
  });
  await check('Startup status is read-only and install/remove require a concrete choice plus confirmation', async () => {
    const h = harness(); await h.login(); await h.app.refresh();
    assert.equal(h.backend.count('POST', '/api/startup'), 0); assert.equal(h.el('startup-config').textContent, h.backend.startup.config_path);
    await h.app.confirmStartup(); assert.equal(h.backend.count('POST', '/api/startup'), 0);
    h.app.requestStartup('install'); assert.equal(h.el('startup-dialog').open, true); assert.equal(h.backend.count('POST', '/api/startup'), 0);
    assert.match(h.el('startup-confirm-text').textContent, /şu anda başlatılmaz/);
    await Promise.all([h.app.confirmStartup(), h.app.confirmStartup()]); assert.equal(h.backend.count('POST', '/api/startup'), 1);
    assert.equal(h.backend.startup.state, 'installed'); assert.equal(h.backend.runtime.paused, true);
    h.app.requestStartup('remove'); assert.equal(h.backend.count('POST', '/api/startup'), 1); await h.app.confirmStartup();
    assert.equal(h.backend.startup.state, 'not_installed'); assert.equal(h.backend.count('POST', '/api/startup'), 2);
    h.backend.startup = { ...h.backend.startup, state: 'conflict', ready: false }; await h.app.refresh(); h.app.requestStartup('install');
    assert.equal(h.app.state.startupAction, null); assert.equal(h.el('startup-install').disabled, true);
  });
  await check('A delayed pre-save refresh cannot revert a newer acknowledged policy', async () => {
    const h = harness(); h.backend.profile = 'production'; await h.login(); const held = deferred(), release = deferred(); let once = true;
    h.backend.hook = async (call, response) => { if (once && call.path === '/api/storage/settings' && call.method === 'GET') { once = false; held.resolve(); await release.promise; } return response; };
    const oldRefresh = h.app.refresh(); await held.promise;
    h.el('policy-age').value = '55'; h.app.policyChanged(); await h.app.savePolicy();
    release.resolve(); await oldRefresh; assert.equal(h.app.state.policy.revision, 2); assert.equal(h.el('policy-age').value, '55');
    assert.equal(h.app.state.policyDirty, false); assert.equal(h.backend.count('POST', '/api/storage/settings'), 1);
  });
  await check('Late successful and unauthorized responses from an old session cannot change the new session', async () => {
    for (const oldUnauthorized of [false, true]) {
      const h = harness(); await h.login(); const held = deferred(), release = deferred(); let once = true;
      h.backend.hook = async (call, response) => { if (once && call.path === '/api/readiness') { once = false; held.resolve(); await release.promise; return oldUnauthorized ? { status: 401, data: { error: 'Old session rejected' } } : response; } return response; };
      const oldRefresh = h.app.refresh(); await held.promise; h.app.disconnect(); h.backend.profile = 'production'; h.backend.readinessMessage = 'Yeni oturumun durumu.';
      await h.login(secondToken); release.resolve(); await oldRefresh;
      assert.equal(h.app.state.connected, true); assert.equal(h.app.state.token, secondToken); assert.equal(h.app.state.profile, 'production');
      assert.equal(h.el('readiness-message').textContent, 'Yeni oturumun durumu.');
    }
    const h = harness(); h.backend.profile = 'production'; await h.login(); const held = deferred(), release = deferred(); let once = true;
    h.backend.hook = async (call, response) => { if (once && call.path === '/api/storage/settings' && call.method === 'POST') { once = false; held.resolve(); await release.promise; } return response; };
    h.el('policy-age').value = '60'; h.app.policyChanged(); const pendingSave = h.app.savePolicy(); await held.promise;
    h.app.disconnect(); h.backend.policy = { ...h.backend.policy, min_age_days: 88, revision: 20 }; await h.login(secondToken);
    release.resolve(); await pendingSave; assert.equal(h.el('policy-age').value, '88'); assert.equal(h.app.state.policy.revision, 20);
    assert.equal(h.app.state.policyRevision, 20); assert.equal(h.app.state.connected, true);
  });
}

async function browserChecks() {
  const f = fixture(), blockedRequests = [], pageErrors = [], serverErrors = [];
  let browser, context, out;
  const server = http.createServer(async (req, res) => {
    try {
      const endpoint = new URL(req.url, 'http://127.0.0.1').pathname;
      if (endpoint === '/' || endpoint === '/maintenance') { res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8', 'Cache-Control': 'no-store' }); res.end(html); return; }
      if (endpoint === '/favicon.ico') { res.writeHead(204); res.end(); return; }
      let data = ''; for await (const chunk of req) { data += chunk; assert.ok(data.length <= 65536); }
      const result = await f.dispatch(endpoint, req.method, data ? JSON.parse(data) : undefined, req.headers.authorization || '');
      const headers = { 'Content-Type': 'application/json; charset=utf-8', 'Cache-Control': 'no-store' };
      if (endpoint === '/api/session' && result.status === 200) headers['Set-Cookie'] = 'vod_session=synthetic-maintenance-session; HttpOnly; SameSite=Strict; Path=/';
      res.writeHead(result.status, headers); res.end(result.raw ?? JSON.stringify(result.data));
    } catch (error) { serverErrors.push(error.message); if (!res.headersSent) res.writeHead(500); res.end('{"error":"Fixture failure"}'); }
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const origin = 'http://127.0.0.1:' + server.address().port;
  try {
    currentCheck = 'Playwright and installed Chrome launch';
    const { chromium } = require('playwright');
    browser = await chromium.launch({ headless: true, ...(process.platform === 'win32' ? { channel: 'chrome' } : {}) });
    context = await browser.newContext({ viewport: { width: 1440, height: 1000 } });
    await context.route('**/*', async route => {
      const url = new URL(route.request().url());
      if (['data:', 'blob:'].includes(url.protocol) || (['http:', 'https:'].includes(url.protocol) && ['127.0.0.1', '[::1]'].includes(url.hostname))) { await route.continue(); return; }
      blockedRequests.push(url.origin); await route.abort('blockedbyclient');
    });
    await context.addInitScript(() => {
      const NativeDate = Date; window.__maintenanceQA = { pending: 0, offset: 0 };
      window.Date = class extends NativeDate { static now() { return NativeDate.now() + window.__maintenanceQA.offset; } };
      const originalFetch = window.fetch.bind(window);
      window.fetch = async (...args) => { window.__maintenanceQA.pending++; try { const response = await originalFetch(...args); await response.clone().arrayBuffer(); return response; } finally { window.__maintenanceQA.pending--; } };
    });
    const page = await context.newPage(); page.on('pageerror', error => pageErrors.push(error.message));
    await fs.mkdir(path.join(root, 'data'), { recursive: true }); out = await fs.mkdtemp(path.join(root, 'data', 'maintenance-qa-'));
    const idle = async () => { await page.waitForFunction(() => window.__maintenanceQA.pending === 0 && !document.getElementById('refresh').disabled); await page.evaluate(() => new Promise(requestAnimationFrame)); };
    const refresh = async () => { await idle(); await page.locator('#refresh').click(); await idle(); };
    const login = async value => { await page.locator('#token').fill(value); await page.locator('#login').click(); await page.locator('#workspace').waitFor({ state: 'visible' }); await idle(); };
    const doubleClick = async id => { await page.evaluate(id => { const el = document.getElementById(id); el.dispatchEvent(new MouseEvent('click', { bubbles: true })); el.dispatchEvent(new MouseEvent('click', { bubbles: true })); }, id); await idle(); };
    const noOverflow = async name => { assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true, name + ' must not overflow horizontally'); };

    await check('Chrome: wrong login feedback and authenticated paused sample profile', async () => {
      await page.goto(origin + '/maintenance'); await page.locator('#token').fill('wrong-key'); await page.locator('#login').click();
      await page.locator('#feedback').waitFor({ state: 'visible' }); assert.match(await page.locator('#feedback').innerText(), /anahtar|oturum/i);
      assert.equal(await page.locator('#workspace').isVisible(), false); await login(token);
      assert.equal(await page.evaluate(() => localStorage.getItem('vod_studio_admin_token')), token);
      assert.match(await page.locator('#profile').innerText(), /Ayrı küçük deneme/); assert.equal(await page.locator('#storage-section').isVisible(), false);
      assert.equal(await page.locator('#youtube-guide').isVisible(), false); assert.equal(await page.locator('#sample-plan').isEnabled(), true);
      assert.equal(f.count('POST', '/api/runtime'), 0); assert.equal(f.count('POST', /\/run$/), 0); assert.equal(f.count('POST', '/api/startup'), 0);
    });
    await check('Chrome: plans stay local, edits invalidate them, pause gates run and repeated run clicks collapse', async () => {
      await page.locator('#sample-url').fill('https://example.invalid/test'); await page.locator('#sample-plan').click();
      assert.equal(f.count('POST', '/api/samples'), 0); await page.locator('#sample-url').fill(source); await page.locator('#sample-plan').click(); await idle();
      assert.equal(f.count('POST', '/api/samples'), 1); assert.equal(f.count('POST', /\/run$/), 0); assert.equal(await page.locator('#sample-run').isDisabled(), true);
      await page.locator('#sample-run').dispatchEvent('click'); assert.equal(f.count('POST', /\/run$/), 0);
      await page.locator('#sample-start').fill('14'); assert.equal(await page.locator('#sample-plan-box').isVisible(), false);
      await page.locator('#sample-plan').click(); await idle(); assert.match(await page.locator('#sample-plan-text').innerText(), /14\. saniyeden 30 saniye/);
      await page.locator('#runtime-toggle').click(); await idle(); assert.equal(f.runtime.paused, false); assert.equal(f.count('POST', '/api/runtime'), 1);
      await doubleClick('sample-run'); assert.equal(f.count('POST', /\/run$/), 1); assert.equal(f.samples.busy, true);
      const sample = f.samples.items.find(s => s.status === 'running'); Object.assign(sample, { status: 'ready', message: 'Yerel örnek hazır. <img src=x onerror=window.__unsafe=1>', http_body_bytes: 2_000_000 }); f.samples.busy = false;
      f.samples.items.push({ id: '../token.json', status: 'ready', message: 'Geçersiz dosya kimliği.', http_body_bytes: 0 }); await refresh();
      const links = await page.locator('#sample-list a').evaluateAll(nodes => nodes.map(a => a.getAttribute('href')));
      assert.deepEqual(links, ['/media/samples/' + sample.id + '/sample.mp4']); assert.equal(await page.evaluate(() => window.__unsafe), undefined);
      await noOverflow('Sample desktop'); await page.screenshot({ path: path.join(out, 'sample-desktop.png'), fullPage: true });
      await page.setViewportSize({ width: 390, height: 844 }); await noOverflow('Sample mobile'); await page.screenshot({ path: path.join(out, 'sample-mobile.png'), fullPage: true });
      await page.setViewportSize({ width: 1440, height: 1000 });
    });
    await check('Chrome: production profile blocks sample actions and policy CAS conflict preserves unsaved edits', async () => {
      f.profile = 'production'; f.runtime = { paused: true, revision: f.runtime.revision + 1, configuration_error: false }; await refresh();
      assert.equal(await page.locator('#sample-plan').isDisabled(), true); assert.equal(await page.locator('#storage-section').isVisible(), true);
      const plans = f.count('POST', '/api/samples'); await page.locator('#sample-form').dispatchEvent('submit'); assert.equal(f.count('POST', '/api/samples'), plans);
      await page.locator('#policy-age').fill('45'); await page.locator('#policy-keep').fill('4'); await page.locator('#policy-enabled').check();
      f.policy = { ...f.policy, min_age_days: 90, revision: 2 }; await refresh(); assert.equal(await page.locator('#policy-age').inputValue(), '45');
      await page.locator('#policy-save').click(); await idle(); assert.match(await page.locator('#feedback').innerText(), /ayarları değişti/);
      assert.equal(f.policy.min_age_days, 90); assert.equal(await page.locator('#policy-age').inputValue(), '45'); assert.equal(await page.locator('#policy-enabled').isChecked(), true);
      assert.equal(f.calls.filter(c => c.path === '/api/storage/settings' && c.method === 'POST').at(-1).body.expected_revision, 1);
      await page.locator('#policy-reset').click(); await idle(); assert.equal(await page.locator('#policy-age').inputValue(), '90');
    });
    await check('Chrome: lost save response never automatically repeats the mutation', async () => {
      await page.locator('#policy-age').fill('46'); f.losePolicyAck = true; const before = f.count('POST', '/api/storage/settings');
      await page.locator('#policy-save').click(); await idle(); assert.equal(f.policy.min_age_days, 46);
      assert.equal(await page.locator('#policy-age').inputValue(), '46'); assert.match(await page.locator('#feedback').innerText(), /kendiliğinden tekrarlanmaz/);
      await refresh(); await refresh(); assert.equal(f.count('POST', '/api/storage/settings'), before + 1);
      assert.equal(await page.locator('#policy-reset').isEnabled(), true); await page.locator('#policy-reset').click(); await idle();
    });
    await check('Chrome: cleanup preview, checkbox, click-time expiry and single explicit execution', async () => {
      await page.locator('#storage-inspect').click(); await idle(); assert.match(await page.locator('#storage-summary').innerText(), /Kullanılabilir alan/);
      await page.locator('#cleanup-plan').click(); await idle(); assert.equal(f.count('POST', '/api/storage/cleanup'), 0);
      assert.equal(await page.locator('#cleanup-files li').count(), 2); assert.match(await page.locator('#cleanup-files').innerText(), /completed-fixture \/ vod-01\.mp4/);
      assert.equal(await page.locator('#cleanup-apply').isDisabled(), true); await page.locator('#cleanup-apply').dispatchEvent('click'); assert.equal(f.count('POST', '/api/storage/cleanup'), 0);
      await page.locator('#cleanup-confirm').check(); assert.equal(await page.locator('#cleanup-apply').isEnabled(), true);
      await page.evaluate(() => { window.__maintenanceQA.offset = 301000; }); await page.locator('#cleanup-apply').dispatchEvent('click');
      assert.equal(f.count('POST', '/api/storage/cleanup'), 0); assert.equal(await page.locator('#cleanup-apply').isDisabled(), true);
      await page.evaluate(() => { window.__maintenanceQA.offset = 0; }); await page.locator('#cleanup-plan').click(); await idle();
      assert.equal(await page.locator('#cleanup-confirm').isChecked(), false); await page.locator('#cleanup-confirm').check(); await doubleClick('cleanup-apply');
      assert.equal(f.count('POST', '/api/storage/cleanup'), 1); assert.equal(await page.locator('#cleanup-box').isVisible(), false);
      assert.match(await page.locator('#feedback').innerText(), /2 dosya temizlendi/); assert.equal(f.runtime.paused, true);
    });
    await check('Chrome: startup preflight, cancel and confirmation never install automatically', async () => {
      assert.equal(f.count('POST', '/api/startup'), 0); await page.locator('details summary').click();
      assert.equal(await page.locator('#startup-config').innerText(), f.startup.config_path);
      await page.locator('#startup-install').click(); await page.locator('#startup-dialog').waitFor({ state: 'visible' });
      assert.equal(f.count('POST', '/api/startup'), 0); await page.locator('#startup-cancel').click(); assert.equal(f.count('POST', '/api/startup'), 0);
      await page.locator('#startup-install').click(); await doubleClick('startup-confirm'); assert.equal(f.count('POST', '/api/startup'), 1); assert.equal(f.startup.state, 'installed');
      await refresh(); assert.equal(f.count('POST', '/api/startup'), 1); await page.locator('#startup-remove').click(); await doubleClick('startup-confirm');
      assert.equal(f.count('POST', '/api/startup'), 2); assert.equal(f.startup.state, 'not_installed'); assert.equal(f.runtime.paused, true);
      f.startup = { ...f.startup, ready: false, state: 'conflict', issues: ['Başka kurulumun başlangıç kaydı korunuyor.'] }; await refresh();
      assert.equal(await page.locator('#startup-install').isDisabled(), true); assert.equal(await page.locator('#startup-remove').isDisabled(), true);
      await page.locator('#startup-install').dispatchEvent('click'); assert.equal(await page.locator('#startup-dialog').isVisible(), false);
      await noOverflow('Production desktop'); await page.screenshot({ path: path.join(out, 'production-desktop.png'), fullPage: true });
      await page.setViewportSize({ width: 390, height: 844 }); await noOverflow('Production mobile'); await page.screenshot({ path: path.join(out, 'production-mobile.png'), fullPage: true });
      await page.setViewportSize({ width: 1440, height: 1000 });
    });
    await check('Chrome: late old-session refresh and save responses cannot mutate the new session', async () => {
      let once = true; const held = deferred(), release = deferred();
      f.hook = async (call, response) => { if (once && call.path === '/api/readiness') { once = false; held.resolve(); await release.promise; } return response; };
      await page.locator('#refresh').click(); await held.promise; await page.locator('#logout').click();
      f.profile = 'sample'; f.readinessMessage = 'Yeni oturumun doğrulanmış yerel görünümü.';
      await page.locator('#token').fill(secondToken); await page.locator('#login').click();
      await page.waitForFunction(() => document.getElementById('profile').textContent.includes('Ayrı küçük deneme'));
      release.resolve(); await idle(); assert.equal(await page.locator('#readiness-message').innerText(), f.readinessMessage);
      f.hook = null; f.profile = 'production'; await refresh();
      const saved = deferred(), finish = deferred(); once = true;
      f.hook = async (call, response) => { if (once && call.path === '/api/storage/settings' && call.method === 'POST') { once = false; saved.resolve(); await finish.promise; } return response; };
      await page.locator('#policy-age').fill('55'); await page.locator('#policy-save').click(); await saved.promise; await page.locator('#logout').click();
      f.profile = 'sample'; f.policy = { ...f.policy, min_age_days: 88, revision: 30 };
      await page.locator('#token').fill(token); await page.locator('#login').click();
      await page.waitForFunction(() => document.getElementById('profile').textContent.includes('Ayrı küçük deneme'));
      finish.resolve(); await idle(); assert.equal(await page.locator('#policy-age').inputValue(), '88'); assert.equal(await page.locator('#workspace').isVisible(), true);
      f.hook = null;
    });
    await check('Chrome: no external requests, credentials in URLs, page errors or unimplemented mutation routes', () => {
      assert.deepEqual(blockedRequests, []); assert.deepEqual(pageErrors, []); assert.deepEqual(serverErrors, []);
      assert.ok(f.calls.every(c => !c.path.includes(token) && !c.path.includes(secondToken)));
      assert.equal(f.calls.some(c => /youtube|oauth|enqueue|scan|upload/i.test(c.path)), false);
    });
    return { network_guard: { policy: 'loopback_only', blocked_requests: blockedRequests.length }, screenshots: out };
  } finally {
    if (context) await context.close(); if (browser) await browser.close();
    server.closeAllConnections?.(); await new Promise(resolve => server.close(resolve));
  }
}

const logicOnly = process.argv.includes('--logic-only');
try {
  await logicChecks();
  const result = logicOnly ? { rendered_qa: 'NOT RUN in logic-only mode' } : await browserChecks();
  console.log(JSON.stringify({ ok: true, mode: logicOnly ? 'logic-only' : 'browser', checks, ...result }, null, 2));
} catch (error) {
  console.log(JSON.stringify({ ok: false, mode: logicOnly ? 'logic-only' : 'browser', failed_check: currentCheck,
    error: error.message, stack: error.stack, checks,
    ...(logicOnly ? { rendered_qa: 'NOT RUN in logic-only mode' } : { network_guard: { policy: 'loopback_only', blocked_requests: null } }) }, null, 2));
  process.exitCode = 1;
}
