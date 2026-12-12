// Real, offline CoverPanel browser smoke. Uses an isolated Core with --disable-media.
import { spawn } from 'node:child_process'
import { existsSync } from 'node:fs'
import { lstat, mkdir, readFile, readdir, rm, stat, writeFile } from 'node:fs/promises'
import { createHash, randomUUID } from 'node:crypto'
import { join } from 'node:path'
import assert from 'node:assert/strict'
import { setTimeout as sleep } from 'node:timers/promises'
import { coverWorkDir, verifyCoverBuild } from './cover-browser-evidence.mjs'
import { localCoreListen, localMutationHeaders } from './local-core-fixture.mjs'

assert(process.env.VOD_COVER_BROWSER_WORK, 'VOD_COVER_BROWSER_WORK required')
// Work directory validation rejects historical failure folders.
const work = await coverWorkDir(process.env.VOD_COVER_BROWSER_WORK)
const corePath = join(work, 'vod-core.exe')
const distPath = join(work, 'web-dist')
const chromePath = process.env.VOD_COVER_BROWSER_CHROME || 'C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe'
assert(existsSync(corePath) && existsSync(join(distPath, 'index.html')), 'Build unique Core + production web bundle first')
assert(existsSync(chromePath), 'Installed Chrome required')
const buildSeal = await verifyCoverBuild(work)
const run = join(work, 'run')
const dataDir = join(run, 'data'), profile = join(run, 'browser-profile')
const downloads = join(run, 'downloads'), roundtrip = join(run, 'roundtrip')
await mkdir(run)
await mkdir(downloads)
await mkdir(roundtrip)
const started = Date.now(), deadline = started + 165_000, cap = 64 * 1024 * 1024
const evidence = { scope: 'real local CoverPanel persistence/CAS/derived PNG/JPG; synthetic fixture; no media tools or providers', checks: [], gaps: ['Video frame pixel verification, provider uploads and release acceptance are outside this synthetic raster scope.'], api: {}, browser: {}, scratch: {}, result: 'FAIL',
  build: {mode:buildSeal.mode,sourceSha256:buildSeal.source.sha256,sourceFiles:buildSeal.source.files.length,outputSha256:buildSeal.output.sha256,outputFiles:buildSeal.output.files} }
const runtimeErrors = [], protocolErrors = [], blockedRequests = [], writes = [], writeStatuses = [], dialogs = []
let core, browser, ws, origin = '', coreLog = '', browserLog = '', seq = 0, failed
let identityHeaders = {}, expectedDiscard = false
let sampling = false
const pending = new Map(), network = new Map()
const hash = data => createHash('sha256').update(data).digest('hex')
async function treeBytes(path) {
  let entries
  try { entries = await readdir(path, { withFileTypes: true }) } catch (e) { if (e.code === 'ENOENT') return 0; throw e }
  let size = 0
  for (const entry of entries) {
    const p = join(path, entry.name)
    if (p===join(work,'source','web','node_modules')) {
      assert((await lstat(p)).isSymbolicLink(),'Expected pinned dependency junction')
      continue
    }
    assert(!entry.isSymbolicLink(),'Unexpected scratch symlink')
    if (entry.isDirectory()) size += await treeBytes(p)
    else if (entry.isFile()) { try { size += (await stat(p)).size } catch (e) { if (e.code !== 'ENOENT') throw e } }
  }
  return size
}
async function sample() {
  const bytes = await treeBytes(work)
  evidence.scratch.peakBytes = Math.max(evidence.scratch.peakBytes || 0, bytes)
  assert(bytes <= cap, '64 MiB scratch budget exceeded: ' + bytes)
  return bytes
}
function abortRun(error) {
  failed ||= error
  // On budget/deadline breach stop only children belonging to this run.
  if (ws?.readyState === WebSocket.OPEN) { try { ws.send(JSON.stringify({ id: ++seq, method: 'Browser.close' })) } catch {} }
  if (browser?.exitCode === null) browser.kill()
  if (core?.exitCode === null) core.kill()
}
const monitor = setInterval(() => {
  if (sampling) return
  sampling = true
  void sample().catch(abortRun).finally(() => { sampling = false })
}, 500)
const watchdog = setTimeout(() => abortRun(new Error('165s work deadline (15s reserved for cleanup)')), 165_000)
function remaining(ms) {
  if (failed) throw failed
  assert(Date.now() < deadline, 'work deadline exceeded')
  return Math.min(ms, deadline - Date.now())
}
async function waitFor(fn, label, ms = 12_000) {
  const end = Date.now() + remaining(ms)
  let last
  while (Date.now() < end) {
    if (failed) throw failed
    try { const result = await fn(); if (result) return result } catch (e) { last = e }
    await sleep(100)
  }
  throw new Error('Timed out: ' + label + (last ? ' / ' + last.message : ''))
}
function cdp(method, params = {}, cleanup = false) {
  return new Promise((ok, reject) => {
    const id = ++seq
    const timer = setTimeout(() => { pending.delete(id); reject(new Error('CDP timeout ' + method)) }, cleanup ? 2000 : remaining(8000))
    pending.set(id, { ok, reject, timer })
    ws.send(JSON.stringify({ id, method, params }))
  })
}
async function evaluate(expression) {
  const reply = await cdp('Runtime.evaluate', { expression, awaitPromise: true, returnByValue: true })
  if (reply.exceptionDetails) throw new Error(reply.result?.description || reply.exceptionDetails.text)
  return reply.result.value
}
const ui = (expression, label, ms) => waitFor(() => evaluate(expression), label, ms)
const j = JSON.stringify
const panel = "document.querySelector('.cover-grid')"
const layer = i => panel + ".querySelectorAll('.cover-layer')[" + i + "]"
function buttonExpr(label, scope = 'document') {
  return "[..." + scope + ".querySelectorAll('button')].find(b=>b.textContent.trim()===" + j(label) + "&&b.getClientRects().length)"
}
async function click(label, scope = 'document') {
  const expr = buttonExpr(label, scope)
  await ui("!!(" + expr + ")&&!(" + expr + ").matches(':disabled')", 'enabled ' + label)
  assert(await evaluate("(()=>{const b=" + expr + ";if(!b||b.matches(':disabled'))return false;b.click();return true})()"))
}
function control(label, scope = panel) {
  return "[..." + scope + ".querySelectorAll('label')].find(l=>[...l.childNodes].filter(n=>n.nodeType===3).map(n=>n.textContent).join('').trim()===" + j(label) + ")?.querySelector('input,select')"
}
async function change(label, value, scope = panel) {
  const expr = control(label, scope)
  await ui("!!(" + expr + ")&&!(" + expr + ").matches(':disabled')", 'control ' + label)
  assert(await evaluate("(()=>{const x=" + expr + ";if(!x||x.matches(':disabled'))return false;if(x.type==='checkbox')x.checked=" + j(value) + ";else x.value=" + j(String(value)) + ";x.dispatchEvent(new Event(x.tagName==='SELECT'||x.type==='checkbox'?'change':'input',{bubbles:true}));return true})()"))
}
async function fileInput(selector, file) {
  // CoverPanel's onMount render disables its file input until render settles.
  // CDP can set files on a disabled element, which the component then ignores.
  await ui("(()=>{const x=document.querySelector("+j(selector)+");return !!x&&!x.matches(':disabled')})()", 'enabled file input '+selector)
  const { root: doc } = await cdp('DOM.getDocument')
  const { nodeId } = await cdp('DOM.querySelector', { nodeId: doc.nodeId, selector })
  assert(nodeId, 'Missing file control ' + selector)
  await cdp('DOM.setFileInputFiles', { nodeId, files: [file] })
}
async function api(path, method = 'GET', body) {
  const r = await fetch(origin + '/api/v1' + path, {
    method, headers: { ...identityHeaders, ...localMutationHeaders(origin,method), ...(body === undefined ? {} : {'Content-Type':'application/json'}) },
    body: body === undefined ? undefined : JSON.stringify(body), redirect: 'error', signal: AbortSignal.timeout(remaining(8000))
  })
  return { status: r.status, body: await r.json() }
}
const browserWrite = (method,path) => method === 'POST' && (path === '/api/v1/assets' || path === '/api/v1/covers' || /^\/api\/v1\/covers\/[a-f0-9]{32}\/export$/.test(path)) ||
  method === 'PUT' && /^\/api\/v1\/covers\/[a-f0-9]{32}$/.test(path)
async function drafts() {
  const r = await api('/covers?limit=20')
  assert.equal(r.status,200)
  assert.equal(r.body.next_cursor,'')
  return r.body.items
}
async function storedDraft(id) {
  const r = await api('/covers/'+id)
  assert.equal(r.status,200)
  assert.equal(r.body.id,id)
  assert.equal(r.body.template_sha256,hash(Buffer.from(r.body.template,'utf8')))
  return r.body
}
async function readReceipt(id) {
  const r = await api('/covers/exports/'+id)
  assert.equal(r.status,200)
  assert.equal(r.body.asset.id,id)
  assert.equal(r.body.provenance.asset_id,id)
  return r.body
}
async function catalog(name) {
  return waitFor(async () => {
    const r = await api('/assets?limit=50')
    assert.equal(r.status, 200)
    return r.body.items.find(a => a.name === name)
  }, 'catalog ' + name)
}
async function content(asset) {
  const r = await fetch(origin + '/api/v1/assets/' + asset.id + '/content', { signal: AbortSignal.timeout(remaining(8000)) })
  assert.equal(r.status, 200)
  const bytes = Buffer.from(await r.arrayBuffer())
  assert.equal(bytes.length, asset.bytes)
  assert.equal(hash(bytes), asset.sha256)
  return bytes
}
async function downloadFile(name, folder, action) {
  await cdp('Page.setDownloadBehavior', { behavior: 'allow', downloadPath: folder })
  await action()
  const path = join(folder, name)
  await waitFor(async () => {
    if (!existsSync(path)) return false
    const entries = await readdir(folder)
    return !entries.some(n => n.endsWith('.crdownload')) && (await stat(path)).size > 0
  }, 'completed browser download ' + name)
  return readFile(path)
}
async function inspectImage(bytes, mime) {
  // Independent native decode of actual downloaded file bytes, not canvas state.
  return evaluate("(async()=>{const b=Uint8Array.from(atob(" + j(bytes.toString('base64')) + "),c=>c.charCodeAt(0));const img=await createImageBitmap(new Blob([b],{type:" + j(mime) + "}));const c=document.createElement('canvas');c.width=img.width;c.height=img.height;const ctx=c.getContext('2d',{willReadFrequently:true});ctx.drawImage(img,0,0);img.close();const p=ctx.getImageData(0,0,c.width,c.height).data;let min=255,max=0,nonOpaque=0;for(let i=3;i<p.length;i+=4){min=Math.min(min,p[i]);max=Math.max(max,p[i]);if(p[i]!==255)nonOpaque++}return {width:c.width,height:c.height,minAlpha:min,maxAlpha:max,nonOpaquePixels:nonOpaque,corner:Array.from(p.slice(0,4))}})()")
}
async function screenshot(name) {
  const shot = await cdp('Page.captureScreenshot', { format: 'png' })
  await writeFile(join(work, name), Buffer.from(shot.data, 'base64'))
}
function check(name) { evidence.checks.push(name); console.log('PASS ' + name) }
async function stop(child, graceful) {
  if (!child || child.exitCode !== null || child.signalCode !== null) return
  if (graceful) child.stdin.end()
  const end = Date.now() + 3000
  while (child.exitCode === null && child.signalCode === null && Date.now() < end) await sleep(50)
  if (child.exitCode === null && child.signalCode === null) child.kill()
  const killed = Date.now() + 2000
  while (child.exitCode === null && child.signalCode === null && Date.now() < killed) await sleep(50)
  assert(child.exitCode !== null || child.signalCode !== null,'Owned child did not exit')
}
try {
  await sample()
  evidence.tools = { node: process.version, coreSha256: hash(await readFile(corePath)), chrome: chromePath }
  const instance = randomUUID().replaceAll('-', '')
  core = spawn(corePath, ['--listen',await localCoreListen(),'--data-dir',dataDir,'--web-dir',distPath,'--mode','pc','--admin-auth-legacy-local','--disable-media','--reserve-mib','0','--max-import-mib','4','--shutdown-stdin','--instance-id',instance], { windowsHide: true, stdio: ['pipe','pipe','pipe'] })
  core.on('error', e => { coreLog += e.message; abortRun(e) })
  for (const stream of [core.stdout, core.stderr]) stream.on('data', c => { coreLog = (coreLog + c).slice(-20000) })
  origin = await waitFor(() => coreLog.match(/http:\/\/127\.0\.0\.1:\d+/)?.[0], 'Core ready')
  const health = await api('/health')
  assert.equal(health.status, 200); assert.equal(health.body.instance_id, instance)
  assert.equal(health.body.capabilities.local_assets.available, true)
  assert.equal(health.body.capabilities.media_probe.available, false)
  assert.equal(health.body.capabilities.cover_persistence.available, true)
  assert.match(health.body.data_id,/^[a-f0-9]{32}$/)
  identityHeaders = {'X-VOD-Data-ID':health.body.data_id,'X-VOD-Instance-ID':instance}
  evidence.api.health = health
  browser = spawn(chromePath, ['--headless=new','--disable-gpu','--remote-allow-origins=*','--disable-background-networking','--disable-component-update','--disable-sync','--disable-default-apps','--disable-extensions','--no-first-run','--no-default-browser-check','--no-proxy-server','--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1','--disk-cache-size=1048576','--media-cache-size=1048576','--window-size=1440,1000','--remote-debugging-port=0','--user-data-dir='+profile.replaceAll('\\','/'),'about:blank'], { windowsHide: true, stdio: ['ignore','ignore','pipe'] })
  browser.on('error', e => { browserLog += e.message; abortRun(e) })
  browser.stderr.on('data', c => { browserLog = (browserLog + c).slice(-16000) })
  const port = await waitFor(async () => (await readFile(join(profile,'DevToolsActivePort'),'utf8')).split(/\r?\n/)[0], 'Chrome debug port')
  const tabs = await (await fetch('http://127.0.0.1:'+port+'/json/list', { signal: AbortSignal.timeout(3000) })).json()
  ws = new WebSocket(tabs.find(t => t.type === 'page').webSocketDebuggerUrl)
  await waitFor(() => ws.readyState === WebSocket.OPEN, 'CDP open')
  ws.addEventListener('message', event => {
    const m = JSON.parse(event.data)
    if (m.id && pending.has(m.id)) {
      const p = pending.get(m.id); pending.delete(m.id); clearTimeout(p.timer)
      if (m.error) p.reject(new Error(JSON.stringify(m.error))); else p.ok(m.result)
    }
    const p = m.params
    if (m.method === 'Runtime.exceptionThrown') runtimeErrors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text)
    if (m.method === 'Runtime.consoleAPICalled' && p.type === 'error') runtimeErrors.push(p.args.map(x => x.value ?? x.description ?? '').join(' '))
    if (m.method === 'Fetch.requestPaused') {
      const u = new URL(p.request.url), method = p.request.method
      const allowedWrite = browserWrite(method,u.pathname)
      const read = method === 'GET' || method === 'HEAD'
      const providerPath = u.pathname.startsWith('/api/v1/youtube/') && u.pathname !== '/api/v1/youtube/accounts'
      const headers = Object.fromEntries(Object.entries(p.request.headers).map(([k,v])=>[k.toLowerCase(),v]))
      const scoped = !allowedWrite || u.pathname === '/api/v1/assets' ||
        headers['x-vod-data-id'] === identityHeaders['X-VOD-Data-ID'] && headers['x-vod-instance-id'] === identityHeaders['X-VOD-Instance-ID']
      const allowed = u.origin === origin && !providerPath && scoped && (read || allowedWrite)
      if (allowedWrite) writes.push({ method, path: u.pathname })
      if (!allowed) blockedRequests.push({ method, url: p.request.url })
      void cdp(allowed ? 'Fetch.continueRequest' : 'Fetch.failRequest', allowed ? { requestId: p.requestId } : { requestId: p.requestId, errorReason: 'BlockedByClient' }).catch(e => protocolErrors.push(e.message))
    }
    if (m.method === 'Network.requestWillBeSent') {
      const u = new URL(p.request.url), method = p.request.method
      if (u.origin===origin && browserWrite(method,u.pathname)) network.set(p.requestId,{method,path:u.pathname})
    }
    if (m.method === 'Network.responseReceived' && network.has(p.requestId)) {
      writeStatuses.push({...network.get(p.requestId),status:p.response.status})
      network.delete(p.requestId)
    }
    if (m.method === 'Page.javascriptDialogOpening') {
      const accept = expectedDiscard && p.type==='confirm' && p.message==='Open the saved design and replace your unsaved edits?'
      dialogs.push({message:p.message,accepted:accept})
      if (!accept) protocolErrors.push('Unexpected dialog: '+p.message)
      expectedDiscard = false
      void cdp('Page.handleJavaScriptDialog',{accept}).catch(e=>protocolErrors.push(e.message))
    }
  })
  for (const domain of ['Runtime','Page','DOM','Network']) await cdp(domain+'.enable')
  await cdp('Fetch.enable',{patterns:[{urlPattern:'http://*',requestStage:'Request'},{urlPattern:'https://*',requestStage:'Request'}]})
  // Observe the exact real XHR response before Chrome evicts inspector-cache
  // bodies; do not rewrite the request, response, asset role, or UI state.
  await cdp('Page.addScriptToEvaluateOnNewDocument', {source: `(()=>{const send=XMLHttpRequest.prototype.send;const seen=[];Object.defineProperty(window,'__coverSmokeImports',{value:seen});XMLHttpRequest.prototype.send=function(...args){this.addEventListener('loadend',()=>{if(this.responseURL===location.origin+'/api/v1/assets'){try{seen.push({status:this.status,body:JSON.parse(this.responseText)})}catch(error){seen.push({status:this.status,captureError:String(error)})}}},{once:true});return Reflect.apply(send,this,args)}})()`})
  await cdp('Page.navigate',{url:origin})
  await ui("document.body.innerText.includes('Core online')||document.body.innerText.includes('Çekirdek bağlı')",'app online')
  await click('EN')
  await ui("document.body.innerText.includes('Editing studio')",'English Studio')
  const generated = await evaluate("(()=>{const c=document.createElement('canvas');c.width=32;c.height=24;const x=c.getContext('2d');x.fillStyle='#ff5522';x.fillRect(0,0,16,24);x.fillStyle='rgba(30,150,230,0.5)';x.fillRect(16,0,16,12);return c.toDataURL('image/png').split(',')[1]})()")
  const fixture = Buffer.from(generated,'base64')
  assert(fixture.length < 4096)
  const sourceDecoded = await inspectImage(fixture,'image/png')
  assert.equal(sourceDecoded.width,32); assert.equal(sourceDecoded.height,24)
  assert.equal(sourceDecoded.minAlpha,0); assert.equal(sourceDecoded.maxAlpha,255)
  const fixturePath = join(run,'cover-source.png')
  await writeFile(fixturePath,fixture)
  await fileInput('.library input[type=file]',fixturePath)
  const source = await catalog('cover-source.png')
  assert.equal(source.role,'source'); assert.equal(source.sha256,hash(fixture)); assert.equal(source.bytes,fixture.length)
  assert.deepEqual(await content(source),fixture)
  evidence.api.source = source; evidence.sourceDecode = sourceDecoded
  evidence.api.importResponses = await ui("window.__coverSmokeImports?.length===1&&window.__coverSmokeImports", 'source import response')
  assert.equal(evidence.api.importResponses[0].status,201)
  assert.equal(evidence.api.importResponses[0].body.id,source.id)
  check('synthetic alpha PNG imported via actual Studio and Core, bytes and source role verified')
  await click('YouTube','document.querySelector("nav")')
  await ui("!!"+panel,"CoverPanel mounted")
  await change('Background image (optional)',source.id)
  await change('Logo image (optional)',source.id)
  await change('Cover title','Cover E2E')
  await change('Subtitle','Local fixture')
  await change('File name','cover-e2e')
  await click('Add text',panel)
  await change('Layer text','First overlay',layer(0))
  await click('Add image',panel)
  await ui(panel+".querySelectorAll('.cover-layer').length===2",'two layers')
  await change('Layer image',source.id,layer(1))
  // CoverPanel has scoped per-layer fieldsets, not a persistent selection model.
  await evaluate("("+control('Layer text',layer(0))+").focus()")
  assert(await evaluate("document.activeElement===("+control('Layer text',layer(0))+")"))
  await click('Move behind',layer(1))
  await ui(layer(0)+".querySelector('legend').textContent.includes('Image')",'image moved below text')
  await change('Lock layer',true,layer(0))
  assert(await evaluate("("+control('Layer image',layer(0))+").matches(':disabled')"))
  assert(await evaluate("("+buttonExpr('Move behind',layer(1))+").matches(':disabled')"))
  assert(await evaluate("("+buttonExpr('Remove layer',layer(0))+").matches(':disabled')"))
  await change('Lock layer',false,layer(0))
  await click('Duplicate layer',layer(1))
  await ui(panel+".querySelectorAll('.cover-layer').length===3",'duplicated text')
  await change('Layer text','Second overlay',layer(2))
  await click('Undo',panel)
  await ui("("+control('Layer text',layer(2))+").value==='First overlay'",'undo text')
  await click('Redo',panel)
  await ui("("+control('Layer text',layer(2))+").value==='Second overlay'",'redo text')
  await evaluate("(()=>{const b="+layer(2)+".querySelector('[aria-label=\"Move right\"]');b.focus();b.dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowRight',shiftKey:true,bubbles:true,cancelable:true}));return true})()")
  await ui("("+control('X (%)',layer(2))+").value==='55'",'keyboard nudge 5%')
  await change('Lock layer',true,layer(0))
  await change('File format','png')
  check('per-layer focus, reorder, lock edit/remove/crossing fences, duplicate, text undo/redo and keyboard nudge')
  await change('Design name','cover-e2e-persisted')
  await click('Save design',panel)
  await ui(panel+".innerText.includes('Cover design saved · r1')",'first persisted design')
  const first = (await drafts()).find(d=>d.name==='cover-e2e-persisted')
  assert(first)
  const saved = await storedDraft(first.id)
  assert.equal(saved.revision,1)
  assert.deepEqual(saved.locks,[true,false,false])
  assert.equal((await drafts()).length,1)
  evidence.api.initialDraft = saved
  check('actual saved draft r1 contains persisted locks and verified template digest')
  const templateBytes = await downloadFile('cover-e2e.cover.json',downloads,()=>click('Export cover template',panel))
  assert(templateBytes.length <= 32768)
  const template = JSON.parse(templateBytes)
  assert.equal(template.version,2); assert.equal(template.source.assetId,source.id); assert.equal(template.logo.assetId,source.id)
  assert.deepEqual(template.layers.map(l=>l.kind),['image','text','text'])
  assert.equal(template.layers[0].assetId,source.id)
  assert.equal(template.layers[1].style.text,'First overlay')
  assert.equal(template.layers[2].style.text,'Second overlay'); assert.equal(template.layers[2].style.x,55)
  assert(!Object.hasOwn(template,'locks') && !Object.hasOwn(template,'revision'))
  assert.deepEqual(JSON.parse(saved.template),template)
  evidence.template = { bytes:templateBytes.length, sha256:hash(templateBytes), document:template }
  check('actual v2 JSON template download preserves ordered layers, title, source and logo identities')
  await click('Studio','document.querySelector("nav")')
  await click('YouTube','document.querySelector("nav")')
  await ui("!!"+panel,'new CoverPanel instance')
  await fileInput('.cover-grid input[type=file]',join(downloads,'cover-e2e.cover.json'))
  await ui(panel+".innerText.includes('Template loaded. Render the cover to apply it.')",'template imported')
  assert.equal(await evaluate("("+control('Cover title')+").value"),'Cover E2E')
  assert.equal(await evaluate(panel+".querySelectorAll('.cover-layer').length"),3)
  assert.equal(await evaluate("("+control('Lock layer',layer(0))+").checked"),false)
  const again = await downloadFile('cover-e2e.cover.json',roundtrip,()=>click('Export cover template',panel))
  assert.deepEqual(JSON.parse(again),template)
  evidence.template.roundtripSha256 = hash(again)
  check('actual portable JSON template roundtrip in fresh editor; portable JSON excludes layer locks')
  // Open the durable draft from the freshly mounted editor. Explicitly
  // accept the single expected discard confirmation for the imported copy.
  expectedDiscard = true
  await click('cover-e2e-persisted · r1',panel)
  await ui(panel+".innerText.includes('Saved design opened. Render to update the preview.')",'stored design opened')
  assert.equal(expectedDiscard,false)
  assert.equal(await evaluate("("+control('Design name')+").value"),saved.name)
  assert.equal(await evaluate("("+control('Cover title')+").value"),'Cover E2E')
  assert.equal(await evaluate("("+control('Lock layer',layer(0))+").checked"),true)
  assert(await evaluate("("+buttonExpr('Save design',panel)+").matches(':disabled')"))
  check('durable draft reopened after component remount with original layer locks and saved revision')

  // Compete through the real scoped Core API, not a mocked response.
  const competingTemplate = JSON.parse(saved.template)
  competingTemplate.title.text = 'Concurrent saved version'
  const competitor = await api('/covers/'+saved.id,'PUT',{id:saved.id,expected_revision:1,name:saved.name,template:JSON.stringify(competingTemplate),locks:saved.locks})
  assert.equal(competitor.status,200)
  assert.equal(competitor.body.revision,2)
  evidence.api.competingWrite = competitor
  await change('Cover title','Unsaved local edit')
  await click('Save design',panel)
  await ui(panel+".innerText.includes('Edits retained. Inspect the saved design before retrying.')",'actual stale revision conflict')
  assert.equal(await evaluate("("+control('Cover title')+").value"),'Unsaved local edit')
  assert.deepEqual(await storedDraft(saved.id),competitor.body)
  await change('Design name','cover-e2e-copy')
  await click('Save design copy',panel)
  await ui(panel+".innerText.includes('Cover design saved · r1')",'independent design copy saved')
  const copied = (await drafts()).find(d=>d.name==='cover-e2e-copy')
  assert(copied && copied.id!==saved.id)
  const copy = await storedDraft(copied.id)
  assert.equal(copy.revision,1)
  assert.equal(JSON.parse(copy.template).title.text,'Unsaved local edit')
  assert.deepEqual(copy.locks,[true,false,false])
  assert.deepEqual(await storedDraft(saved.id),competitor.body)
  evidence.api.copyDraft = copy
  check('actual CAS conflict preserves local edit and newer remote revision; explicit copy creates distinct durable draft')

  const expectedInputs = ['source_image','logo','layer_image'].map(kind=>({kind,id:source.id,sha256:source.sha256,bytes:source.bytes}))
  for (const format of ['png','jpg']) {
    await change('File format',format)
    if (format==='jpg') assert(await evaluate("("+buttonExpr('Save to media library',panel)+").matches(':disabled')"),'format change must invalidate render')
    await click('Render cover',panel)
    const name = 'cover-e2e.'+format
    await ui("!!"+panel+".querySelector('a.download-link[download="+j(name)+"]')",'fresh render '+format,30000)
    const bytes = await downloadFile(name,downloads,()=>evaluate(panel+".querySelector('a.download-link').click()"))
    assert(bytes.length>0 && bytes.length<=2*1024*1024)
    if(format==='png') assert.equal(bytes.subarray(0,8).toString('hex'),'89504e470d0a1a0a')
    else assert.equal(bytes.subarray(0,2).toString('hex'),'ffd8')
    const decoded = await inspectImage(bytes,format==='png'?'image/png':'image/jpeg')
    assert.equal(decoded.width,1280); assert.equal(decoded.height,720)
    // The editor intentionally composites on an opaque solid background.
    assert.equal(decoded.minAlpha,255); assert.equal(decoded.maxAlpha,255); assert.equal(decoded.nonOpaquePixels,0)
    await click('Save to media library',panel)
    const output = await catalog(name)
    await ui(panel+".innerText.includes('Verified image, saved revision r"+(format==='png'?1:2)+"')",'verified publication notice '+format)
    assert.notEqual(output.id,source.id)
    assert.equal(output.role,'cover')
    assert.equal(output.bytes,bytes.length); assert.equal(output.sha256,hash(bytes))
    assert.deepEqual(await content(output),bytes)
    const receipt = await readReceipt(output.id)
    const p = receipt.provenance
    assert.equal(p.version,1)
    assert.equal(p.renderer,'browser_canvas_declared_v1')
    assert.equal(p.input_verification,'catalog_and_raster_sha256_v1')
    assert.equal(p.width,1280); assert.equal(p.height,720)
    assert.equal(p.mime,format==='png'?'image/png':'image/jpeg')
    assert.equal(p.language,'en'); assert.equal(p.name,name)
    assert.equal(p.sha256,output.sha256); assert.equal(p.bytes,output.bytes)
    assert.equal(receipt.asset.sha256,output.sha256); assert.equal(receipt.asset.bytes,output.bytes)
    assert.deepEqual(p.inputs,expectedInputs)
    assert.equal(p.draft.id,copy.id); assert.equal(p.draft.revision,format==='png'?1:2)
    assert.deepEqual(p.draft,await storedDraft(copy.id))
    assert.deepEqual(p.draft.locks,[true,false,false])
    assert.equal(JSON.parse(p.draft.template).format,format)
    evidence.api[format] = { asset:output, receipt, decoded, fileSha256:hash(bytes), fileBytes:bytes.length, distinctFromSource:true }
    check(format.toUpperCase()+' download and derived cover publication agree on decoded dimensions, exact bytes, catalog role, saved revision and ordered provenance')
    if (format==='png') {
      // Same rendered bytes and revision must reuse the exact operation ID.
      await click('Save to media library',panel)
      await ui(panel+".innerText.includes('Verified image, saved revision r1')",'exact PNG retry acknowledged')
      assert.deepEqual(await readReceipt(output.id),receipt)
      const catalogPage = await api('/assets?limit=50')
      assert.equal(catalogPage.status,200)
      assert.equal(catalogPage.body.items.length,2)
      check('same render and revision retry returns immutable PNG receipt without duplicate asset')
    }
    await screenshot(format+'-success.png')
  }
  // The historical PNG receipt remains pinned to r1 even after JPG advanced
  // the saved draft to r2. Reopen the copy in a new editor instance.
  assert.deepEqual(await readReceipt(evidence.api.png.asset.id),evidence.api.png.receipt)
  await click('Studio','document.querySelector("nav")')
  await click('YouTube','document.querySelector("nav")')
  await ui("!!"+panel,'fresh CoverPanel after export')
  await click('cover-e2e-copy · r2',panel)
  await ui(panel+".innerText.includes('Saved design opened. Render to update the preview.')",'latest saved copy reopened')
  assert.equal(await evaluate("("+control('File format')+").value"),'jpg')
  assert.equal(await evaluate("("+control('Cover title')+").value"),'Unsaved local edit')
  assert.equal(await evaluate("("+control('Lock layer',layer(0))+").checked"),true)
  check('latest revision reopens with saved values and locks; older output keeps historical provenance')
  const original = await api('/assets/'+source.id)
  assert.equal(original.status,200); assert.deepEqual(original.body,source)
  assert.deepEqual(await content(original.body),fixture)
  assert.equal(hash(await readFile(join(dataDir,'media',source.id+'.png'))),source.sha256)
  evidence.api.sourceAfter = original
  const jobs = await api('/jobs?limit=50')
  assert.equal(jobs.status,200); assert.equal(jobs.body.items.length,0)
  evidence.api.jobs = jobs
  const catalogPage = await api('/assets?limit=50')
  assert.equal(catalogPage.status,200)
  assert.deepEqual(catalogPage.body.items.map(a=>a.id).sort(),[source.id,evidence.api.png.asset.id,evidence.api.jpg.asset.id].sort())
  assert.equal((await drafts()).length,2)
  const expectedWrites = [
    {method:'POST',path:'/api/v1/assets',status:201},
    {method:'POST',path:'/api/v1/covers',status:200},
    {method:'PUT',path:'/api/v1/covers/'+saved.id,status:409},
    {method:'POST',path:'/api/v1/covers',status:200},
    {method:'POST',path:'/api/v1/covers/'+copy.id+'/export',status:200},
    {method:'POST',path:'/api/v1/covers/'+copy.id+'/export',status:200},
    {method:'PUT',path:'/api/v1/covers/'+copy.id,status:200},
    {method:'POST',path:'/api/v1/covers/'+copy.id+'/export',status:200}
  ]
  assert.deepEqual(writeStatuses,expectedWrites)
  assert.deepEqual(writes,expectedWrites.map(({method,path})=>({method,path})))
  assert.equal(network.size,0)
  assert.equal(dialogs.length,1); assert.equal(dialogs[0].accepted,true)
  check('original source unchanged; one ordinary import, two immutable covers, two drafts, expected CAS conflict and no jobs')
  assert.equal(runtimeErrors.length,0,runtimeErrors.join('\n'))
  assert.equal(protocolErrors.length,0,protocolErrors.join('\n'))
  assert.equal(blockedRequests.length,0,JSON.stringify(blockedRequests))
  evidence.browser.userAgent = await evaluate('navigator.userAgent')
  evidence.result = 'PASS_SUPPORTED_SCOPE'
} catch (e) {
  evidence.error = e.stack || String(e)
  console.error(evidence.error)
  process.exitCode = 1
  try { if(ws?.readyState===WebSocket.OPEN && !failed) await screenshot('failure.png') } catch {}
} finally {
  clearInterval(monitor); clearTimeout(watchdog)
  evidence.browser = { ...evidence.browser, runtimeErrors, protocolErrors, blockedRequests, writes, writeStatuses, dialogs }
  if (ws?.readyState===WebSocket.OPEN) { try { await cdp('Browser.close',{},true) } catch {}; ws.close() }
  for (const [name,child,graceful] of [['browser',browser,false],['core',core,true]]) {
    try { await stop(child,graceful) }
    catch(e) { evidence.result='FAIL'; evidence[name+'CleanupError']=e.message; process.exitCode=1 }
  }
  evidence.coreExit = core?.exitCode; evidence.browserExit = browser?.exitCode
  try { await rm(profile,{recursive:true,force:true,maxRetries:3,retryDelay:100}) } catch(e) { evidence.result='FAIL'; evidence.cleanupError = e.message; process.exitCode=1 }
  try { await verifyCoverBuild(work); evidence.build.unchangedAfterRun = true }
  catch(e) { evidence.result='FAIL'; evidence.build.unchangedAfterRun = false; evidence.build.error = e.message; process.exitCode=1 }
  await writeFile(join(work,'core.log'),coreLog)
  await writeFile(join(work,'browser.log'),browserLog)
  evidence.elapsedMs = Date.now()-started
  evidence.scratch.finalBytes = await treeBytes(work)
  if (evidence.elapsedMs > 180000 || evidence.scratch.finalBytes > cap || failed) { evidence.result='FAIL'; process.exitCode=1; evidence.error ||= failed?.message || 'deadline/scratch limit exceeded' }
  await writeFile(join(work,'evidence.json'),JSON.stringify(evidence,null,2)+'\n')
  console.log(evidence.result+' checks='+evidence.checks.length+' gaps='+evidence.gaps.length+' elapsedMs='+evidence.elapsedMs+' peakBytes='+evidence.scratch.peakBytes+' finalBytes='+evidence.scratch.finalBytes)
}
