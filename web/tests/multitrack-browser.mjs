// Focused production-bundle browser proof for the V2/V3 editor workflow.
// Build Core and web-dist into a unique .cache/multitrack-browser-w10-* folder
// first, then set VOD_MT_BROWSER_WORK/CORE/DIST/FFMPEG/FFPROBE. This test uses
// one generated source fixture, one installed Chrome/Edge, and loopback only.
import { spawn, spawnSync } from 'node:child_process'
import { createReadStream, existsSync } from 'node:fs'
import { mkdir, readFile, readdir, rm, stat, writeFile } from 'node:fs/promises'
import { createHash, randomUUID } from 'node:crypto'
import { join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import assert from 'node:assert/strict'
import { setTimeout as sleep } from 'node:timers/promises'
import { localCoreListen, localMutationHeaders } from './local-core-fixture.mjs'

const root = resolve(fileURLToPath(new URL('../../', import.meta.url)))
const work = resolve(process.env.VOD_MT_BROWSER_WORK || '')
const cacheRoot = resolve(root, '.cache')
assert(work.startsWith(cacheRoot + '\\multitrack-browser-w10-') || work.startsWith(cacheRoot + '/multitrack-browser-w10-'), 'VOD_MT_BROWSER_WORK must be a unique multitrack-browser-w10-* directory under .cache')
const corePath = resolve(process.env.VOD_MT_BROWSER_CORE || join(work, 'vod-core.exe'))
const distPath = resolve(process.env.VOD_MT_BROWSER_DIST || join(work, 'web-dist'))
assert(process.env.VOD_MT_BROWSER_FFMPEG, 'VOD_MT_BROWSER_FFMPEG is required')
assert(process.env.VOD_MT_BROWSER_FFPROBE, 'VOD_MT_BROWSER_FFPROBE is required')
const ffmpegPath = resolve(process.env.VOD_MT_BROWSER_FFMPEG)
const ffprobePath = resolve(process.env.VOD_MT_BROWSER_FFPROBE)
function requireExists(path) { return !!path && existsSync(path) }
const chromePath = process.env.VOD_MT_BROWSER_BROWSER || [
  'C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe',
  'C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe'
].find(requireExists)
assert(corePath && requireExists(corePath), 'isolated Core binary missing')
assert(distPath && requireExists(join(distPath, 'index.html')), 'isolated production web bundle missing')
assert(ffmpegPath && requireExists(ffmpegPath), 'pinned local FFmpeg path missing')
assert(ffprobePath && requireExists(ffprobePath), 'pinned local FFprobe path missing')
assert(chromePath && requireExists(chromePath), 'installed Chrome or Edge is required')

const scratchLimit = 128 * 1024 * 1024
const deadline = Date.now() + 180_000
const startedAt = Date.now()
const run = join(work, 'run')
const dataDir = join(run, 'data')
const profile = join(run, 'browser-profile')
const fixture = join(run, 'multitrack-source.mp4')
const coreLogPath = join(work, 'core.log')
const browserLogPath = join(work, 'browser.log')
const evidencePath = join(work, 'evidence.json')
await mkdir(run, { recursive: false })

let core, browser, ws
let coreLogs = '', browserLogs = ''
let scratchFailure = null, sampling = false
const runtimeErrors = [], protocolErrors = [], externalRequests = [], pending = new Map()
let sequence = 0, expectedDialog = null, apiBase = ''
const evidence = { scope: 'synthetic local V3 editor workflow; no render/export/upload', checks: [], api: {}, tools: {}, browser: {}, scratch: {} }

async function treeBytes(path) {
  let total = 0
  let entries
  try { entries = await readdir(path, { withFileTypes: true }) }
  catch (error) { if (error.code === 'ENOENT') return 0; throw error }
  for (const entry of entries) {
    const item = join(path, entry.name)
    if (entry.isDirectory()) total += await treeBytes(item)
    else if (entry.isFile()) {
      try { total += (await stat(item)).size }
      catch (error) { if (error.code !== 'ENOENT') throw error }
    }
  }
  return total
}
async function assertScratch() {
  if (scratchFailure) throw scratchFailure
  const bytes = await treeBytes(work)
  evidence.scratch.peakBytes = Math.max(evidence.scratch.peakBytes || 0, bytes)
  if (bytes > scratchLimit) {
    scratchFailure = new Error(`scratch cap exceeded: ${bytes} > ${scratchLimit}`)
    throw scratchFailure
  }
  return bytes
}
const sampler = setInterval(() => {
  if (sampling) return
  sampling = true
  void assertScratch().catch(error => { scratchFailure = error }).finally(() => { sampling = false })
}, 500)
function remaining(ms) {
  const left = deadline - Date.now()
  if (left <= 0) throw new Error('hard three-minute test deadline exceeded')
  return Math.min(ms, left)
}
async function waitFor(fn, label, ms = 12_000) {
  const end = Date.now() + remaining(ms)
  let last
  while (Date.now() < end) {
    if (scratchFailure) throw scratchFailure
    try { const value = await fn(); if (value) return value } catch (error) { last = error }
    await sleep(100)
  }
  throw new Error(`timed out: ${label}${last ? `\n${last.message}` : ''}`)
}
async function sha256(path) {
  const hash = createHash('sha256')
  for await (const chunk of createReadStream(path)) hash.update(chunk)
  return hash.digest('hex')
}
async function stop(child, graceful = false) {
  if (!child || child.exitCode !== null || child.signalCode !== null) return
  if (graceful) child.stdin?.end()
  else child.kill()
  try { await waitFor(() => child.exitCode !== null || child.signalCode !== null, 'child exit', 8_000) }
  catch { child.kill() }
}
function command(method, params = {}) {
  return new Promise((resolvePromise, reject) => {
    const id = ++sequence
    const timer = setTimeout(() => { pending.delete(id); reject(new Error(`CDP timeout: ${method}`)) }, remaining(8_000))
    pending.set(id, { resolve: resolvePromise, reject, timer })
    ws.send(JSON.stringify({ id, method, params }))
  })
}
async function evaluate(expression) {
  const result = await command('Runtime.evaluate', { expression, returnByValue: true, awaitPromise: true })
  if (result.exceptionDetails) throw new Error(result.result?.exception?.description || result.exceptionDetails.exception?.description || result.exceptionDetails.text)
  return result.result.value
}
const ui = (expression, label, ms) => waitFor(() => evaluate(expression), label, ms)
async function clickText(label) {
  const expression = `[...document.querySelectorAll('button')].find(b=>b.textContent.trim()===${JSON.stringify(label)}&&b.getClientRects().length&&!b.disabled)`
  await ui(`!!(${expression})`, `enabled button ${label}`)
  assert(await evaluate(`(()=>{const b=${expression};if(!b)return false;b.click();return true})()`), `button missing: ${label}`)
}
async function clickTestId(id) {
  const selector = `[data-testid=${JSON.stringify(id)}]`
  await ui(`!!document.querySelector(${JSON.stringify(selector)})&&!document.querySelector(${JSON.stringify(selector)}).disabled`, `enabled ${id}`)
  assert(await evaluate(`(()=>{const b=document.querySelector(${JSON.stringify(selector)});if(!b||b.disabled)return false;b.click();return true})()`), `button missing: ${id}`)
}
async function setTestInput(id, value, event = 'change') {
  const selector = `[data-testid=${JSON.stringify(id)}]`
  await ui(`!!document.querySelector(${JSON.stringify(selector)})&&!document.querySelector(${JSON.stringify(selector)}).disabled`, `enabled input ${id}`)
  assert(await evaluate(`(()=>{const x=document.querySelector(${JSON.stringify(selector)});if(!x||x.disabled)return false;x.value=${JSON.stringify(String(value))};x.dispatchEvent(new Event(${JSON.stringify(event)},{bubbles:true}));return true})()`), `input missing: ${id}`)
}
async function selectLabel(label, value) {
  const expression = `(()=>{const l=[...document.querySelectorAll('label')].find(x=>x.textContent.trim().startsWith(${JSON.stringify(label)})&&x.getClientRects().length);const x=l?.querySelector('select');if(!x||x.disabled)return false;x.value=${JSON.stringify(value)};x.dispatchEvent(new Event('change',{bubbles:true}));return true})()`
  assert(await ui(`(()=>{const l=[...document.querySelectorAll('label')].find(x=>x.textContent.trim().startsWith(${JSON.stringify(label)})&&x.getClientRects().length);return !!l?.querySelector('select')&&!l.querySelector('select').disabled})()`, `select ${label}`))
  assert(await evaluate(expression), `select missing: ${label}`)
}
async function withConfirm(prefix, contains, action) {
  const dialog = { prefix, contains, seen: 0, handled: null, error: null }
  assert.equal(expectedDialog, null, 'confirmation already pending')
  expectedDialog = dialog
  try {
    await action()
    await waitFor(() => dialog.seen === 1 && dialog.handled, `native confirmation: ${prefix}`)
    await dialog.handled
    assert.equal(dialog.error, null, dialog.error || 'unexpected confirmation')
    assert.equal(dialog.seen, 1, 'confirmation count')
  } finally { expectedDialog = null }
}
async function setFile(selector, path) {
  const { root: documentRoot } = await command('DOM.getDocument')
  const { nodeId } = await command('DOM.querySelector', { nodeId: documentRoot.nodeId, selector })
  assert(nodeId, `file input missing: ${selector}`)
  await command('DOM.setFileInputFiles', { nodeId, files: [path] })
}
async function apiRequest(path, init = {}) {
  const response = await fetch(apiBase + path, {
    ...init,
    headers: { ...localMutationHeaders(apiBase,init.method), ...(init.body ? { 'Content-Type': 'application/json' } : {}), ...(init.headers || {}) },
    signal: AbortSignal.timeout(8_000)
  })
  const raw = await response.text()
  let body
  try { body = raw ? JSON.parse(raw) : null } catch { body = raw }
  return { status: response.status, body }
}
async function apiJson(path, init) {
  const response = await apiRequest(path, init)
  assert(response.status >= 200 && response.status < 300, `${init?.method || 'GET'} ${path}: HTTP ${response.status} ${JSON.stringify(response.body)}`)
  return response.body
}
async function openMultitrackProject(id, name) {
  await clickText('Multitrack')
  await ui(`!!document.querySelector('[data-testid="multitrack-panel"]')`, 'multitrack panel')
  await ui(`(()=>{const x=document.querySelector('[data-testid="multitrack-panel"] .mt-toolbar select');return !!x&&[...x.options].some(o=>o.value===${JSON.stringify(id)})})()`, `project option ${name}`)
  await evaluate(`(()=>{const x=document.querySelector('[data-testid="multitrack-panel"] .mt-toolbar select');if(!x)return false;x.value=${JSON.stringify(id)};x.dispatchEvent(new Event('change',{bubbles:true}));return true})()`)
  await ui(`document.querySelector('[data-testid="mt-name"]')?.value===${JSON.stringify(name)}&&document.querySelector('[data-testid="multitrack-panel"] h2')?.textContent.includes('V3')`, `opened V3 project ${name}`)
}

try {
  await assertScratch()
  const ffmpegVersion = spawnSync(ffmpegPath, ['-version'], { windowsHide: true, encoding: 'utf8', timeout: 5_000, maxBuffer: 256 * 1024 })
  const ffprobeVersion = spawnSync(ffprobePath, ['-version'], { windowsHide: true, encoding: 'utf8', timeout: 5_000, maxBuffer: 256 * 1024 })
  assert.equal(ffmpegVersion.status, 0, ffmpegVersion.stderr)
  assert.equal(ffprobeVersion.status, 0, ffprobeVersion.stderr)
  evidence.tools = {
    ffmpeg: { path: ffmpegPath, version: ffmpegVersion.stdout.split(/\r?\n/)[0], sha256: await sha256(ffmpegPath) },
    ffprobe: { path: ffprobePath, version: ffprobeVersion.stdout.split(/\r?\n/)[0], sha256: await sha256(ffprobePath) },
    core: { path: corePath, sha256: await sha256(corePath) },
    browser: chromePath
  }

  const generated = spawnSync(ffmpegPath, [
    '-hide_banner', '-nostdin', '-loglevel', 'error', '-n',
    '-f', 'lavfi', '-i', 'testsrc2=size=320x180:rate=30', '-t', '2',
    '-an', '-c:v', 'libx264', '-preset', 'ultrafast', '-threads:v', '1', '-pix_fmt', 'yuv420p',
    '-movflags', '+faststart', fixture
  ], { windowsHide: true, encoding: 'utf8', timeout: remaining(20_000), maxBuffer: 256 * 1024 })
  assert.equal(generated.status, 0, generated.stderr || generated.error?.message)
  const fixtureStat = await stat(fixture)
  assert(fixtureStat.size > 0 && fixtureStat.size < 4 * 1024 * 1024, `fixture size ${fixtureStat.size}`)
  evidence.fixture = { path: fixture, bytes: fixtureStat.size, sha256: await sha256(fixture), ffmpegExit: generated.status }
  await assertScratch()

  const instance = randomUUID().replaceAll('-', '')
  core = spawn(corePath, [
    '--listen', await localCoreListen(), '--data-dir', dataDir, '--web-dir', distPath, '--mode', 'pc', '--admin-auth-legacy-local',
    '--ffmpeg', ffmpegPath, '--ffprobe', ffprobePath, '--reserve-mib', '0', '--max-import-mib', '16',
    '--shutdown-stdin', '--instance-id', instance
  ], { windowsHide: true, stdio: ['pipe', 'pipe', 'pipe'] })
  core.on('error', error => { coreLogs = `${coreLogs}\n${error.message}` })
  core.stdout.on('data', chunk => { coreLogs = (coreLogs + chunk).slice(-20_000) })
  core.stderr.on('data', chunk => { coreLogs = (coreLogs + chunk).slice(-20_000) })
  const address = await waitFor(() => coreLogs.match(/http:\/\/127\.0\.0\.1:\d+/)?.[0], 'Core ready address')
  apiBase = address + '/api/v1'
  const health = await waitFor(async () => {
    const response = await apiRequest('/health')
    return response.status === 200 ? response.body : false
  }, 'Core health')
  assert.equal(health.instance_id, instance)
  assert.match(health.data_id, /^[a-f0-9]{32}$/)
  for (const capability of ['projects', 'media_probe', 'multitrack_v3', 'multitrack_preview']) assert.equal(health.capabilities[capability]?.available, true, `${capability} capability`)
  evidence.api.health = health

  const proxyId = randomUUID().replaceAll('-', '')
  const missingId = randomUUID().replaceAll('-', '')
  const proxyFixture = { id: proxyId, name: 'synthetic-proxy.mp4', bytes: 1234, sha256: 'b'.repeat(64), created_at: new Date().toISOString(), role: 'proxy' }
  const profilePath = profile.replaceAll('\\', '/')
  browser = spawn(chromePath, [
    '--headless=new', '--remote-allow-origins=*', '--disable-gpu', '--disable-background-networking', '--disable-component-update', '--disable-sync',
    '--disable-default-apps', '--disable-extensions', '--no-first-run', '--no-default-browser-check',
    '--no-proxy-server', '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1',
    '--disk-cache-size=1048576', '--media-cache-size=1048576', '--disable-application-cache',
    '--window-size=1440,1000', '--remote-debugging-port=0', `--user-data-dir=${profilePath}`, 'about:blank'
  ], { windowsHide: true, stdio: ['ignore', 'ignore', 'pipe'] })
  browser.on('error', error => { browserLogs = (browserLogs + `\n${error.message}`).slice(-16_000) })
  browser.stderr.on('data', chunk => { browserLogs = (browserLogs + chunk).slice(-16_000) })
  const debugPort = await waitFor(async () => {
    try { return (await readFile(join(profile, 'DevToolsActivePort'), 'utf8')).split(/\r?\n/)[0] } catch { return false }
  }, 'Chrome DevTools port')
  const tabs = await (await fetch(`http://127.0.0.1:${debugPort}/json/list`, { signal: AbortSignal.timeout(3_000) })).json()
  const tab = tabs.find(item => item.type === 'page')
  assert(tab?.webSocketDebuggerUrl, 'Chrome page websocket')
  ws = new WebSocket(tab.webSocketDebuggerUrl)
  await new Promise((resolvePromise, reject) => {
    ws.addEventListener('open', resolvePromise, { once: true })
    ws.addEventListener('error', reject, { once: true })
  })
  ws.addEventListener('message', event => {
    const message = JSON.parse(event.data)
    if (message.id && pending.has(message.id)) {
      const request = pending.get(message.id)
      pending.delete(message.id); clearTimeout(request.timer)
      if (message.error) request.reject(new Error(JSON.stringify(message.error)))
      else request.resolve(message.result)
    }
    if (message.method === 'Runtime.exceptionThrown') runtimeErrors.push(message.params.exceptionDetails.exception?.description || message.params.exceptionDetails.text)
    if (message.method === 'Runtime.consoleAPICalled' && message.params.type === 'error') runtimeErrors.push(message.params.args.map(arg => arg.value ?? arg.description ?? '').join(' '))
    if (message.method === 'Fetch.requestPaused') {
      const { requestId, request } = message.params
      const local = new URL(request.url).origin === address
      if (!local) externalRequests.push(request.url)
      void command(local ? 'Fetch.continueRequest' : 'Fetch.failRequest', local ? { requestId } : { requestId, errorReason: 'BlockedByClient' }).catch(error => protocolErrors.push(error.message))
    }
    if (message.method === 'Page.javascriptDialogOpening') {
      const dialog = expectedDialog
      const matches = !!dialog && dialog.seen === 0 && message.params.type === 'confirm' && message.params.message.startsWith(dialog.prefix) && (!dialog.contains || message.params.message.includes(dialog.contains))
      if (dialog) {
        dialog.seen++
        if (!matches) dialog.error = `unexpected confirmation: ${message.params.message}`
        dialog.handled = command('Page.handleJavaScriptDialog', { accept: matches }).catch(error => { dialog.error = error.message })
      } else {
        protocolErrors.push(`unexpected browser dialog: ${message.params.message}`)
        void command('Page.handleJavaScriptDialog', { accept: false }).catch(error => protocolErrors.push(error.message))
      }
    }
  })
  await command('Runtime.enable')
  await command('Page.enable')
  await command('DOM.enable')
  await command('Fetch.enable', { patterns: [{ urlPattern: 'http://*', requestStage: 'Request' }, { urlPattern: 'https://*', requestStage: 'Request' }] })
  await command('Page.addScriptToEvaluateOnNewDocument', { source: `(()=>{const proxy=${JSON.stringify(proxyFixture)};const original=window.fetch.bind(window);window.fetch=async(...args)=>{const response=await original(...args);try{const raw=typeof args[0]==='string'?args[0]:args[0]?.url;const url=new URL(raw,location.href);if(url.pathname==='/api/v1/assets'){const body=await response.clone().json();if(Array.isArray(body.items)&&!body.items.some(a=>a.id===proxy.id))body.items.push(proxy);return new Response(JSON.stringify(body),{status:response.status,statusText:response.statusText,headers:{'content-type':'application/json'}})}}catch(error){console.error('multitrack test catalog fixture:',error)}return response}})()` })
  await command('Page.navigate', { url: address })
  await ui("document.body?.innerText.includes('Çekirdek bağlı')||document.body?.innerText.includes('Core online')", 'production app online')
  await clickText('EN')
  await ui("document.body?.innerText.includes('Core online')", 'English connection state')
  await ui("document.body?.innerText.includes('Editing studio')", 'English UI')
  await ui(`fetch('/api/v1/assets?limit=50').then(r=>r.json()).then(p=>p.items.some(a=>a.id===${JSON.stringify(proxyId)}&&a.role==='proxy'))`, 'browser-only proxy-role fixture')

  await setFile('input[type=file]', fixture)
  const source = await waitFor(async () => {
    const page = await apiJson('/assets?limit=50')
    return page.items.find(asset => asset.name === 'multitrack-source.mp4') || false
  }, 'real source asset import', 20_000)
  assert.equal(source.role, 'source')
  assert.equal(source.bytes, fixtureStat.size)
  assert.equal(source.sha256, evidence.fixture.sha256)
  evidence.api.sourceAsset = source
  await ui("document.body?.innerText.includes('multitrack-source.mp4')", 'source appears in Studio')
  await clickText('Multitrack')
  await ui("!!document.querySelector('[data-testid=mt-upgrade-v3]')&&!document.querySelector('[data-testid=mt-upgrade-v3]').disabled", 'V2 upgrade action')
  await withConfirm('Create an independent V3 copy of this timeline?', '', () => clickTestId('mt-upgrade-v3'))
  await setTestInput('mt-duration', 6000)
  await setTestInput('mt-track-kind', 'video')
  await setTestInput('mt-track-source', source.id)
  await clickTestId('mt-add-track')
  await ui("document.querySelectorAll('[data-testid=mt-layer]').length===2", 'first video track')
  await clickTestId('mt-add-track')
  await ui("document.querySelectorAll('[data-testid=mt-layer]').length===3", 'second overlapping video track')
  await setTestInput('mt-playhead-ms', 2500)
  await evaluate(`(()=>{const tracks=[...document.querySelectorAll('.mt-track')];const video=tracks.find(t=>t.querySelector('.mt-track-controls strong')?.textContent.includes('Video'));const add=video?.querySelector('[data-testid=mt-add-layer]');if(!add||add.disabled)return false;add.click();return true})()`)
  await ui("document.querySelectorAll('[data-testid=mt-layer]').length===4", 'third anchor clip')
  await setTestInput('mt-name', 'V3 browser workflow')
  const videoClips = await evaluate(`(()=>[...document.querySelectorAll('[data-testid=mt-layer]')].filter(x=>x.closest('.mt-track')?.querySelector('.mt-track-controls strong')?.textContent.includes('Video')).map(x=>({label:x.getAttribute('aria-label'),track:x.closest('.mt-track')?.querySelector('.mt-track-controls strong')?.textContent})) )()`)
  assert.equal(videoClips.length, 3)
  const originalClips = await evaluate(`(()=>{const clips=[...document.querySelectorAll('[data-testid=mt-layer]')].filter(x=>x.closest('.mt-track')?.querySelector('.mt-track-controls strong')?.textContent.includes('Video')&&x.getAttribute('aria-label').split(' · ')[1]==='0 ms');return clips.length===2?clips.map(x=>x.getAttribute('aria-label')):[]})()`)
  assert.equal(originalClips.length, 2, `expected two overlapping clips at zero: ${JSON.stringify(videoClips)}`)
  await evaluate(`(()=>{const clips=[...document.querySelectorAll('[data-testid=mt-layer]')].filter(x=>x.closest('.mt-track')?.querySelector('.mt-track-controls strong')?.textContent.includes('Video')&&x.getAttribute('aria-label').split(' · ')[1]==='0 ms');if(clips.length!==2)return false;clips[0].click();document.querySelector('.mt-selection input[type=checkbox]')?.click();clips[1].click();return true})()`)
  await ui("document.querySelectorAll('[data-testid=mt-layer][aria-pressed=true]').length===2", 'multi-selection of overlapping clips')
  await clickText('Lock selection')
  await ui("document.querySelector('.mt-selection')?.innerText.includes('2 locked in session')", 'session lock applied')
  assert.equal(await evaluate(`[...document.querySelectorAll('.mt-selection button')].find(b=>b.textContent.trim()==='Move selection to playhead')?.disabled`), true, 'locked group can move')
  await clickText('Unlock selection')
  await evaluate(`(()=>{const x=document.querySelectorAll('.mt-selection input[type=checkbox]')[1];if(!x||x.disabled)return false;x.checked=true;x.dispatchEvent(new Event('change',{bubbles:true}));return true})()`)
  await setTestInput('mt-playhead-ms', 2300)
  await clickText('Move selection to playhead')
  await ui(`(()=>{const clips=[...document.querySelectorAll('[data-testid=mt-layer]')].filter(x=>x.closest('.mt-track')?.querySelector('.mt-track-controls strong')?.textContent.includes('Video'));return clips.filter(x=>x.getAttribute('aria-label').includes('2500 ms')).length===3})()`, 'group snap to anchor boundary')
  await evaluate(`(()=>{const x=document.querySelectorAll('.mt-selection input[type=checkbox]')[1];if(!x||x.disabled)return false;x.checked=false;x.dispatchEvent(new Event('change',{bubbles:true}));return true})()`)
  await clickText('Duplicate selection at playhead')
  await ui("document.querySelectorAll('[data-testid=mt-layer]').length===6", 'atomic group duplicate')
  await clickTestId('mt-undo')
  await ui("document.querySelectorAll('[data-testid=mt-layer]').length===4", 'duplicate undo')
  await clickTestId('mt-redo')
  await ui("document.querySelectorAll('[data-testid=mt-layer]').length===6", 'duplicate redo')
  await evaluate(`(()=>{const x=document.querySelectorAll('.mt-selection input[type=checkbox]')[0];if(!x||x.disabled)return false;x.checked=false;x.dispatchEvent(new Event('change',{bubbles:true}));return true})()`)
  await evaluate(`(()=>{const x=[...document.querySelectorAll('[data-testid=mt-layer]')].find(x=>x.getAttribute('aria-label').split(' · ')[1]==='2300 ms');if(!x)return false;x.click();x.focus();return true})()`)
  const keyClip = await evaluate(`(()=>[...document.querySelectorAll('[data-testid=mt-layer]')].find(x=>x.getAttribute('aria-label').includes('2300 ms'))?.getAttribute('aria-label')||'')()`)
  assert(keyClip.includes('2300 ms'), `duplicate clip missing for keyboard test: ${keyClip}`)
  await evaluate(`(()=>{const x=[...document.querySelectorAll('[data-testid=mt-layer]')].find(x=>x.getAttribute('aria-label').includes('2300 ms'));if(!x)return false;x.focus();x.dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowRight',bubbles:true,cancelable:true}));return true})()`)
  await ui("[...document.querySelectorAll('[data-testid=mt-layer]')].some(x=>x.getAttribute('aria-label').includes('2400 ms'))", 'keyboard nudge')
  await evaluate(`(()=>{const x=[...document.querySelectorAll('[data-testid=mt-layer]')].find(x=>x.getAttribute('aria-label').includes('2400 ms'));x?.focus();x?.dispatchEvent(new KeyboardEvent('keydown',{key:'z',ctrlKey:true,bubbles:true,cancelable:true}));return !!x})()`)
  await ui("![...document.querySelectorAll('[data-testid=mt-layer]')].some(x=>x.getAttribute('aria-label').includes('2400 ms'))", 'keyboard undo')
  await evaluate(`(()=>{const x=[...document.querySelectorAll('[data-testid=mt-layer]')].find(x=>x.getAttribute('aria-label').includes('2300 ms'));x?.focus();x?.dispatchEvent(new KeyboardEvent('keydown',{key:'z',ctrlKey:true,shiftKey:true,bubbles:true,cancelable:true}));return !!x})()`)
  await ui("[...document.querySelectorAll('[data-testid=mt-layer]')].some(x=>x.getAttribute('aria-label').includes('2400 ms'))", 'keyboard redo')
  await clickTestId('mt-save')
  const saved = await waitFor(async () => {
    const page = await apiJson('/projects?limit=100')
    return page.items.find(project => project.name === 'V3 browser workflow' && project.document?.kind === 'multitrack-v3') || false
  }, 'V3 project saved through UI')
  const savedDetail = await apiJson(`/projects/${saved.id}`)
  assert.equal(savedDetail.revision, saved.revision)
  assert.equal(savedDetail.document.kind, 'multitrack-v3')
  assert.equal(savedDetail.document.document.version, 3)
  const savedVideos = savedDetail.document.document.tracks.filter(track => track.kind === 'video')
  assert.equal(savedVideos.length, 2)
  assert(savedVideos.every(track => track.layers.length >= 2), 'expected overlapping layers on both video tracks')
  assert(savedVideos.flatMap(track => track.layers).every(layer => layer.assetId === source.id), 'persisted source identity changed')
  evidence.api.savedProject = savedDetail
  evidence.checks.push('UI-created V3 project: two overlapping video tracks, group lock/move/snap/duplicate, undo/redo and focused keyboard edits')

  await command('Page.reload')
  await ui("document.body?.innerText.includes('Core online')", 'app reopened after save')
  await openMultitrackProject(saved.id, 'V3 browser workflow')
  const reopened = await apiJson(`/projects/${saved.id}`)
  assert.deepEqual(reopened.document, savedDetail.document, 'reopened API snapshot differs')
  evidence.api.reopenedProject = reopened

  const beforeLocal = await apiJson(`/projects/${saved.id}`)
  await setTestInput('mt-duration', 7000)
  const autoSaved = await waitFor(async () => {
    const project = await apiJson(`/projects/${saved.id}`)
    return project.revision > beforeLocal.revision && project.document.document.durationMS === 7000 ? project : false
  }, 'revision-fenced UI autosave')
  const serverUpdateResponse = await apiRequest(`/projects/${saved.id}`, {
    method: 'PUT', headers: { 'X-VOD-Data-ID': health.data_id },
    body: JSON.stringify({ name: 'Server revision', document: autoSaved.document, revision: autoSaved.revision })
  })
  assert.equal(serverUpdateResponse.status, 200, JSON.stringify(serverUpdateResponse.body))
  await setTestInput('mt-duration', 8000)
  await ui("document.body?.innerText.includes('Revision conflict')", 'UI reports external revision conflict', 15_000)
  const serverKept = await apiJson(`/projects/${saved.id}`)
  assert.equal(serverKept.name, 'Server revision')
  assert.equal(serverKept.document.document.durationMS, 7000)
  await clickText('Save copy')
  const copy = await waitFor(async () => {
    const page = await apiJson('/projects?limit=100')
    return page.items.find(project => project.id !== saved.id && project.name.includes('(copy)') && project.document?.document?.durationMS === 8000) || false
  }, 'conflicted local state saved as a separate copy')
  assert.equal((await apiJson(`/projects/${saved.id}`)).document.document.durationMS, 7000)
  evidence.api.autoSavedRevision = autoSaved
  evidence.api.serverRevisionResponse = serverUpdateResponse
  evidence.api.conflictOriginal = serverKept
  evidence.api.conflictCopy = await apiJson(`/projects/${copy.id}`)
  evidence.checks.push('V3 save/reopen and optimistic revision conflict: server revision preserved; local changes saved as a separate copy')

  const guardDocument = JSON.parse(JSON.stringify(savedDetail.document))
  const guardVideos = guardDocument.document.tracks.filter(track => track.kind === 'video')
  assert(guardVideos.length >= 2)
  const proxyLayer = guardVideos[0].layers[0]
  const missingLayer = guardVideos[1].layers[0]
  proxyLayer.assetId = proxyId
  missingLayer.assetId = missingId
  const guardCreate = await apiRequest('/projects', {
    method: 'POST', headers: { 'X-VOD-Data-ID': health.data_id },
    body: JSON.stringify({ name: 'V3 source role guard', document: guardDocument })
  })
  assert.equal(guardCreate.status, 201, JSON.stringify(guardCreate.body))
  const guardProject = guardCreate.body
  evidence.api.guardProjectCreated = guardProject
  evidence.api.guardProjectCreateStatus = guardCreate.status
  await command('Page.reload')
  await ui("document.body?.innerText.includes('Core online')", 'app reloaded for source guard')
  await openMultitrackProject(guardProject.id, 'V3 source role guard')
  await ui("!!document.querySelector('[data-testid=mt-media-issues]')", 'missing/proxy media issues')
  await evaluate("document.querySelector('[data-testid=mt-media-issues]')?.setAttribute('open','')")
  const issueText = await evaluate("document.querySelector('[data-testid=mt-media-issues]')?.innerText||''")
  assert(issueText.includes(proxyId) && issueText.includes(missingId), `missing/proxy issue details: ${issueText}`)
  await ui("document.querySelector('[data-testid=mt-preview]')?.disabled===true", 'unavailable sources disable preview')

  async function revealIssue(assetId) {
    const result = await evaluate(`(()=>{const rows=[...document.querySelectorAll('[data-testid=mt-media-issues] p')];const row=rows.find(p=>p.textContent.includes(${JSON.stringify(assetId)}));const button=row?.querySelector('button');if(!button)return false;button.click();return true})()`)
    assert(result, `cannot reveal issue for ${assetId}`)
    await ui("!!document.querySelector('[data-testid=mt-inspector]')", `inspector for ${assetId}`)
  }
  async function inspectSourceChoices(assetId) {
    const choices = await evaluate(`(()=>{const l=[...document.querySelectorAll('[data-testid=mt-inspector] label')].find(x=>x.textContent.trim().startsWith('Media source (explicit replacement)'));return l?[...l.querySelector('select').options].map(o=>({value:o.value,text:o.textContent.trim()})):[]})()`)
    assert(choices.some(option => option.value === assetId && option.text.startsWith('Unavailable in loaded catalog')), `unavailable placeholder missing for ${assetId}: ${JSON.stringify(choices)}`)
    assert(choices.some(option => option.value === source.id), `original source not offered: ${JSON.stringify(choices)}`)
    if (assetId === proxyId) assert(!choices.some(option => option.value === proxyId && option.text.includes(proxyFixture.name)), 'proxy role appeared as a selectable source')
    return choices
  }
  await revealIssue(proxyId)
  const proxyChoices = await inspectSourceChoices(proxyId)
  await withConfirm('Replace the source reference while preserving clip timing, fades and keyframes?', proxyId, () => selectLabel('Media source (explicit replacement)', source.id))
  const afterProxyRebind = await waitFor(async () => {
    const project = await apiJson(`/projects/${guardProject.id}`)
    return project.document.document.tracks.flatMap(track => track.layers).some(layer => layer.id === proxyLayer.id && layer.assetId === source.id) ? project : false
  }, 'proxy reference rebind autosaved')

  await revealIssue(missingId)
  const missingChoices = await inspectSourceChoices(missingId)
  await withConfirm('Replace the source reference while preserving clip timing, fades and keyframes?', missingId, () => selectLabel('Media source (explicit replacement)', source.id))
  const afterMissingRebind = await waitFor(async () => {
    const project = await apiJson(`/projects/${guardProject.id}`)
    const layers = project.document.document.tracks.flatMap(track => track.layers)
    return layers.some(layer => layer.id === missingLayer.id && layer.assetId === source.id) && project.revision > afterProxyRebind.revision ? project : false
  }, 'missing source reference rebind autosaved')
  assert.equal((await apiJson(`/projects/${guardProject.id}`)).document.document.tracks.flatMap(track => track.layers).filter(layer => layer.assetId === source.id).length, savedVideos.flatMap(track => track.layers).length)
  const sourceAfter = await apiJson(`/assets/${source.id}`)
  assert.equal(sourceAfter.role, 'source')
  assert.equal(sourceAfter.sha256, source.sha256)
  assert.equal(sourceAfter.bytes, source.bytes)
  assert.equal(await sha256(join(dataDir, 'media', source.id + '.mp4')), source.sha256, 'original source bytes changed')
  await ui("!document.querySelector('[data-testid=mt-media-issues]')", 'all source issues cleared', 8_000)
  evidence.api.guardProxyChoices = proxyChoices
  evidence.api.guardMissingChoices = missingChoices
  evidence.api.guardProjectAfterRebind = afterMissingRebind
  evidence.api.sourceAfter = sourceAfter
  evidence.proxyRoleFixture = { ...proxyFixture, provenance: 'synthetic browser-only catalog entry injected into the real same-origin GET /assets response; no proxy file/job/encoder was created' }
  evidence.checks.push('UI denies proxy-role source selection, reports missing source, explicitly rebinds both references to the original, and preserves original SHA-256')

  assert.equal(runtimeErrors.length, 0, runtimeErrors.join('\n'))
  assert.equal(protocolErrors.length, 0, protocolErrors.join('\n'))
  assert.equal(externalRequests.length, 0, externalRequests.join('\n'))
  evidence.browser = { executable: chromePath, runtimeErrors, protocolErrors, externalRequests, userAgent: await evaluate('navigator.userAgent') }
  const screenshot = await command('Page.captureScreenshot', { format: 'png' })
  await writeFile(join(work, 'success.png'), Buffer.from(screenshot.data, 'base64'))
  evidence.result = 'PASS'
  evidence.elapsedMs = Date.now() - startedAt
  evidence.scratch.finalBytes = await assertScratch()
  await writeFile(evidencePath, JSON.stringify(evidence, null, 2) + '\n')
  evidence.scratch.finalBytes = await assertScratch()
  await writeFile(evidencePath, JSON.stringify(evidence, null, 2) + '\n')
  console.log(`PASS checks=${evidence.checks.length} elapsedMs=${evidence.elapsedMs} scratchBytes=${evidence.scratch.finalBytes} sourceSHA256=${source.sha256} coreSHA256=${evidence.tools.core.sha256} browser=${chromePath} runtimeErrors=0 externalRequests=0`)
  console.log(`EVIDENCE ${evidencePath}`)
} catch (error) {
  evidence.result = 'FAIL'
  evidence.error = error?.stack || String(error)
  evidence.coreLogs = coreLogs
  evidence.browserLogs = browserLogs
  evidence.browser = { runtimeErrors, protocolErrors, externalRequests }
  try {
    if (ws?.readyState === WebSocket.OPEN) {
      const shot = await command('Page.captureScreenshot', { format: 'png' })
      await writeFile(join(work, 'failure.png'), Buffer.from(shot.data, 'base64'))
    }
  } catch { /* preserve the original failure */ }
  try { evidence.scratch.finalBytes = await treeBytes(work) } catch {}
  try { await writeFile(evidencePath, JSON.stringify(evidence, null, 2) + '\n') } catch {}
  console.error(error)
  process.exitCode = 1
} finally {
  clearInterval(sampler)
  if (ws?.readyState === WebSocket.OPEN) { try { await command('Browser.close') } catch {}; ws.close() }
  await stop(browser)
  await stop(core, true)
  try { await writeFile(coreLogPath, coreLogs) } catch {}
  try { await writeFile(browserLogPath, browserLogs) } catch {}
  // Remove only this run's Chrome profile. Keep the isolated Core DB, tiny
  // fixture, bundle, logs and evidence for review; never touch other scratch.
  try { await rm(profile, { recursive: true, force: true, maxRetries: 3, retryDelay: 200 }) } catch (error) { console.warn('Chrome profile cleanup:', error.message) }
}
