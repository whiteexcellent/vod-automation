// Windows smoke of the production Svelte bundle against an isolated real core.
// Prerequisites: build web/dist, build .cache/web-smoke/core.exe, FFmpeg, Chrome/Edge.
// Uses only generated media; never supplies provider credentials or uploads externally.
import { spawn, spawnSync } from 'node:child_process'
import { mkdir, mkdtemp, readFile, writeFile, rm, stat } from 'node:fs/promises'
import { existsSync } from 'node:fs'
import { join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { setTimeout as sleep } from 'node:timers/promises'

const root = resolve(fileURLToPath(new URL('../../', import.meta.url)))
const work = join(root, '.cache', 'web-smoke')
await mkdir(work, { recursive: true })
const run = await mkdtemp(join(work, 'run-'))
const corePath = join(work, 'core.exe')
const chromePath = process.env.STUDIO_SMOKE_BROWSER ||
  ['C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe',
   'C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe'].find(existsSync)
assert(existsSync(corePath), 'Build the isolated core executable first')
assert(chromePath && existsSync(chromePath), 'Chrome/Edge is required')
assert(existsSync(join(root, 'web', 'dist', 'index.html')), 'Build web/dist first')
let core, browser, ws
let coreLogs = '', browserLogs = ''
const consoleErrors = []
const pending = new Map()
let seq = 0
async function waitFor(fn, label, ms = 20000) {
  const end = Date.now() + ms
  let last
  while (Date.now() < end) {
    try { const value = await fn(); if (value) return value } catch (err) { last = err }
    await sleep(120)
  }
  throw new Error('Timed out: ' + label + (last ? '\n' + last.message : ''))
}
async function stop(child, graceful = false) {
  if (!child || child.exitCode !== null || child.signalCode !== null) return
  if (graceful) child.stdin?.end()
  else child.kill()
  try { await waitFor(() => child.exitCode !== null || child.signalCode !== null, 'child exit', 12000) }
  catch { child.kill() }
}
function command(method, params = {}) {
  return new Promise((resolve, reject) => {
    const id = ++seq
    const timer = setTimeout(() => { pending.delete(id); reject(new Error('CDP timeout: ' + method)) }, 10000)
    pending.set(id, { resolve, reject, timer })
    ws.send(JSON.stringify({ id, method, params }))
  })
}
async function evaluate(expression) {
  const result = await command('Runtime.evaluate', { expression, returnByValue: true, awaitPromise: true })
  if (result.exceptionDetails) throw new Error(result.exceptionDetails.exception?.description || result.exceptionDetails.text)
  return result.result.value
}
const ui = (expression, label, ms) => waitFor(() => evaluate(expression), label, ms)
async function click(text) {
  await ui(`[...document.querySelectorAll('button')].some(b=>b.textContent.trim()===${JSON.stringify(text)}&&!b.disabled&&b.getClientRects().length)`, 'enabled button ' + text)
  await evaluate(`[...document.querySelectorAll('button')].find(b=>b.textContent.trim()===${JSON.stringify(text)}&&!b.disabled&&b.getClientRects().length).click()`)
}
async function input(label, value, event = 'input') {
  await ui(`[...document.querySelectorAll('label')].some(l=>l.childNodes[0]?.textContent.trim()===${JSON.stringify(label)}&&l.getClientRects().length&&l.querySelector('input,textarea,select')&&!l.querySelector('input,textarea,select').disabled)`, 'enabled input '+label)
  const script = `(()=>{const l=[...document.querySelectorAll('label')].find(x=>x.childNodes[0]?.textContent.trim()===${JSON.stringify(label)}&&x.getClientRects().length); const x=l?.querySelector('input,textarea,select'); if(!x||x.disabled)return false; x.value=${JSON.stringify(value)}; x.dispatchEvent(new Event(${JSON.stringify(event)},{bubbles:true})); return true})()`
  assert(await evaluate(script), 'input missing: ' + label)
}
async function file(selector, path) {
  const { root } = await command('DOM.getDocument')
  const { nodeId } = await command('DOM.querySelector', { nodeId: root.nodeId, selector })
  assert(nodeId, 'file input missing: ' + selector)
  await command('DOM.setFileInputFiles', { nodeId, files: [path] })
}
const json = async (url, init) => {
  const response = await fetch(url, init)
  const value = await response.json()
  assert(response.ok, JSON.stringify(value))
  return value
}
try {
  const fixture = join(run, 'studio-sample.mp4')
  const ffmpeg = spawnSync('ffmpeg', ['-hide_banner','-nostdin','-loglevel','error','-n',
    '-f','lavfi','-i','testsrc2=size=320x180:rate=60','-f','lavfi','-i','sine=frequency=440:sample_rate=48000',
    '-t','2','-c:v','libx264','-threads:v','2','-pix_fmt','yuv420p','-c:a','aac',fixture],
    { windowsHide: true, encoding: 'utf8', timeout: 30000 })
  assert.equal(ffmpeg.status, 0, ffmpeg.stderr || ffmpeg.error?.message)
  const instance = randomUUID()
  core = spawn(corePath, ['--listen','127.0.0.1:0','--data-dir',join(run,'data'),'--web-dir',join(root,'web','dist'),
    '--reserve-mib','0','--max-import-mib','16','--shutdown-stdin','--instance-id',instance],
    { windowsHide: true, stdio: ['pipe','pipe','pipe'] })
  core.stderr.on('data', x => { coreLogs = (coreLogs + x).slice(-20000) })
  core.stdout.on('data', x => { coreLogs = (coreLogs + x).slice(-20000) })
  const address = await waitFor(() => coreLogs.match(/http:\/\/127\.0\.0\.1:\d+/)?.[0], 'core address')
  const base = address + '/api/v1'
  const health = await waitFor(async () => json(base + '/health'), 'core health')
  assert.equal(health.instance_id, instance)
  assert.equal(health.capabilities.media_probe.available, true)
  assert.equal(health.capabilities.media_export.available, true)
  console.log('PASS isolated core health, media capabilities, instance identity')
  const profile = join(run,'chrome')
  browser = spawn(chromePath, ['--headless=new','--disable-background-networking','--disable-component-update','--disable-sync','--no-first-run',
    '--no-default-browser-check','--disable-extensions','--window-size=1440,1000','--remote-debugging-port=0','--user-data-dir='+profile,'about:blank'],
    { windowsHide: true, stdio: ['ignore','ignore','pipe'] })
  browser.stderr.on('data', x => { browserLogs = (browserLogs + x).slice(-12000) })
  const debugPort = await waitFor(async () => (await readFile(join(profile,'DevToolsActivePort'),'utf8')).split(/\r?\n/)[0], 'DevTools port')
  const tabs = await json('http://127.0.0.1:' + debugPort + '/json/list')
  const tab = tabs.find(x => x.type === 'page')
  assert(tab?.webSocketDebuggerUrl)
  ws = new WebSocket(tab.webSocketDebuggerUrl)
  await new Promise((resolve, reject) => { ws.addEventListener('open', resolve, { once: true }); ws.addEventListener('error', reject, { once: true }) })
  ws.addEventListener('message', event => {
    const data = JSON.parse(event.data)
    if (data.id && pending.has(data.id)) {
      const p = pending.get(data.id); pending.delete(data.id); clearTimeout(p.timer)
      if (data.error) p.reject(new Error(JSON.stringify(data.error))); else p.resolve(data.result)
    }
    if (data.method === 'Runtime.exceptionThrown') consoleErrors.push(data.params.exceptionDetails.exception?.description || data.params.exceptionDetails.text)
  })
  await command('Runtime.enable')
  await command('Page.enable')
  await command('DOM.enable')
  await command('Page.navigate', { url: address })
  await ui("document.body?.innerText.includes('Çekirdek bağlı')", 'Svelte app online')
  await click('EN')
  await ui("document.body.innerText.includes('Editing studio')", 'English locale')
  await file('input[type=file]', fixture)
  await ui("document.body.innerText.includes('studio-sample.mp4') && !document.body.innerText.includes('Importing…')", 'raw file import', 30000)
  const asset = await waitFor(async () => (await json(base + '/assets')).items.find(x => x.name === 'studio-sample.mp4'), 'asset registration')
  assert.equal(asset.bytes, (await stat(fixture)).size)
  const partial = await fetch(base + '/assets/' + asset.id + '/content', { headers: { Range: 'bytes=0-15' } })
  assert.equal(partial.status, 206)
  assert.equal((await partial.arrayBuffer()).byteLength, 16)
  await ui("document.querySelector('video')?.readyState >= 1", 'range-based video preview metadata', 15000)
  console.log('PASS browser import, registered bytes, HTTP Range 206, real video metadata')
  await click('Add clip')
  await ui("document.querySelectorAll('.clip-row').length === 1", 'clip added')
  await input('Start (s)', '0.25', 'change')
  await input('End (s; 0 = EOF)', '1.25', 'change')
  await click('Add clip')
  await ui("document.querySelectorAll('.clip-row').length === 2", 'second clip')
  await click('Undo')
  await ui("document.querySelectorAll('.clip-row').length === 1", 'undo')
  await click('Redo')
  await ui("document.querySelectorAll('.clip-row').length === 2", 'redo')
  await input('Project name', 'Browser smoke')
  await click('Save project')
  const firstProject = await waitFor(async () => (await json(base + '/projects')).items.find(p => p.name === 'Browser smoke'), 'project saved')
  assert.equal(firstProject.document.segments.length, 2)
  assert.equal(firstProject.document.segments[0].start_ms, 250)
  await input('End (s; 0 = EOF)', '1.5', 'change')
  const revised = await waitFor(async () => {
    const project = await json(base + '/projects/' + firstProject.id)
    return project.revision > firstProject.revision && project.document.segments[0].end_ms === 1500 ? project : false
  }, 'optimistic autosave')
  // Force an independent legitimate revision, then test that UI preserves local edits.
  await json(base + '/projects/' + firstProject.id, { method: 'PUT', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ name: 'Server revision', revision: revised.revision, document: revised.document }) })
  await input('End (s; 0 = EOF)', '1.75', 'change')
  await ui("document.body.innerText.includes('Revision conflict')", 'optimistic conflict')
  await click('Save copy')
  const copy = await waitFor(async () => (await json(base + '/projects')).items.find(p => p.id !== firstProject.id), 'conflict copy')
  assert.equal(copy.document.segments[0].end_ms, 1750)
  const original = await json(base + '/projects/' + firstProject.id)
  assert.equal(original.document.segments[0].end_ms, 1500)
  console.log('PASS timeline cuts/undo/redo, revision autosave, 409 conflict and copy without overwrite')
  // Browser screenshot uses only synthetic content.
  const shot = await command('Page.captureScreenshot', { format: 'png' })
  await writeFile(join(work,'studio-smoke.png'), Buffer.from(shot.data,'base64'))
  await evaluate("[...document.querySelectorAll('summary')].find(el => el.textContent.includes('Schedule next local job')).click()")
  const tomorrow = new Date(Date.now() + 86400000)
  const localStart = new Date(tomorrow.getTime() - tomorrow.getTimezoneOffset() * 60000).toISOString().slice(0,16)
  await input('Priority', '1', 'change')
  await input('Earliest start (local time)', localStart)
  await click('Queue MP4 export')
  await ui("document.body.innerText.includes('Task queue')", 'export queued')
  const scheduled = await waitFor(async () => (await json(base + '/jobs')).items.find(j => j.kind === 'media_export' && j.state === 'queued'), 'scheduled export')
  assert.equal(scheduled.priority, 1)
  assert.equal(Date.parse(scheduled.not_before), new Date(localStart).getTime())
  await click('Edit schedule')
  await input('Priority', '-1', 'change')
  await input('Earliest start (local time)', '')
  await click('Save schedule')
  await waitFor(async () => {
    const job = await json(base + '/jobs/' + scheduled.id)
    return job.priority === -1 && !job.not_before
  }, 'edited dispatch settings')
  console.log('PASS scheduled a local export from the editor and released the same queued job from the browser')
  const exportJob = await waitFor(async () => {
    const jobs = (await json(base + '/jobs')).items
    const job = jobs.find(x => x.kind === 'media_export')
    if (job && ['failed','needs_review','waiting_space','canceled'].includes(job.state)) throw new Error(JSON.stringify(job))
    return job?.state === 'succeeded' ? job : false
  }, 'real FFmpeg export', 45000)
  assert.equal(exportJob.payload.segments.length, 2)
  assert.equal(exportJob.result.quality.output.streams.find(s => s.type === 'video').averageFrameRate, '60/1')
  await ui("document.body.innerText.includes('Open media')", 'export result via SSE')
  await click('Pause queue')
  await waitFor(async () => (await json(base + '/health')).paused, 'pause')
  await click('Resume queue')
  await waitFor(async () => !(await json(base + '/health')).paused, 'resume')
  console.log('PASS real FFmpeg export at 60 FPS, SSE result, queue pause/resume')
  await click('Channels')
  await ui("![...document.querySelectorAll('summary')].some(el => el.textContent.includes('Schedule next local job'))", 'workflow page hides single-job scheduling')
  await input('Channel name or URL','studio_smoke')
  await click('Add channel')
  await waitFor(async () => (await json(base + '/channels')).items.some(x => x.slug === 'studio_smoke'), 'channel registered')
  await click('Chat')
  const chatPath = join(run,'synthetic-chat.jsonl')
  const overlayStart = Date.now()-3600_000
  await writeFile(chatPath, JSON.stringify({ channel:'studio_smoke', message_id:'fixture-1', user_id:'9007199254740993',
    username:'sample_viewer', content:'Synthetic archive fixture', timestamp:new Date(overlayStart+100).toISOString(), source:'imported' })+'\n')
  await file('input[type=file]', chatPath)
  await ui("document.body.innerText.includes('Inserted: 1')", 'JSONL import', 30000)
  await input('Channel','studio_smoke')
  await click('Search')
  await ui("document.body.innerText.includes('Synthetic archive fixture') && document.body.innerText.includes('Completeness unverified')", 'chat coverage query')
  console.log('PASS channel registration, manual JSONL import, exact message identity and unverified coverage')
  if (health.capabilities.chat_overlay?.available) {
    const local = ms => { const d = new Date(ms); return new Date(ms-d.getTimezoneOffset()*60000).toISOString().slice(0,23) }
    await input('From (local)', local(overlayStart))
    await input('Until (exclusive)', local(overlayStart+2000))
    await input('Overlay video', asset.id, 'change')
    await input('Overlay output name','synthetic-overlay.mp4')
    await evaluate("[...document.querySelectorAll('label')].find(l=>l.textContent.includes('Custom chat template')).querySelector('input').click()")
    await ui("document.body.innerText.includes('Source: 320 × 180')", 'custom overlay source metadata', 15000)
    await click('Reset to source defaults')
    await input('Panel anchor','bottom_left','change')
    await input('Time offset (ms)','100','change')
    await input('Font family (installed fonts)','Arial','change')
    await input('Maximum rows','2','change')
    await input('Extra row spacing (px)','3','change')
    await input('Message fade (ms)','100','change')
    await click('Save browser preset')
    await click('Load browser preset')
    await click('Search')
    await ui("document.body.innerText.includes('Synthetic archive fixture') && [...document.querySelectorAll('label')].some(l=>l.textContent.includes('time zero')&&!l.querySelector('input').disabled)", 'overlay range coverage')
    assert(await evaluate("[...document.querySelectorAll('button')].find(b=>b.textContent.trim()==='Queue chat overlay')?.disabled===true"))
    await evaluate("[...document.querySelectorAll('label')].find(l=>l.textContent.includes('time zero')).querySelector('input').click()")
    const overlayDisabled = "[...document.querySelectorAll('button')].find(b=>b.textContent.trim()==='Queue chat overlay')?.disabled===true"
    const alignmentDisabled = "[...document.querySelectorAll('label')].find(l=>l.textContent.includes('time zero'))?.querySelector('input').disabled===true"
    assert(await evaluate("!" + '(' + overlayDisabled + ')'))
    // Force a failure of the SAME range; previously the stale successful
    // coverage remained usable for a new alignment confirmation.
    await evaluate(`(()=>{const original=window.fetch;window.__chatFixtureFetch=original;window.fetch=(url,init)=>typeof url==='string'&&url.startsWith('/api/v1/chat/messages?')?Promise.resolve(new Response(JSON.stringify({error:'synthetic archive lookup failure'}),{status:503,headers:{'Content-Type':'application/json'}})):original.call(window,url,init)})()`)
    try {
      await click('Search')
      await ui(`document.body.innerText.includes('synthetic archive lookup failure')&&!document.querySelector('.coverage-box')&&(${alignmentDisabled})&&(${overlayDisabled})`, 'failed refresh invalidates coverage and alignment')
    } finally {
      await evaluate('window.fetch=window.__chatFixtureFetch;delete window.__chatFixtureFetch')
    }
    await click('Search')
    await ui(`document.querySelector('.coverage-box')&&!(${alignmentDisabled})`, 'fresh coverage after failed refresh')
    await evaluate("[...document.querySelectorAll('label')].find(l=>l.textContent.includes('time zero')).querySelector('input').click()")
    const partialChatPath = join(run,'synthetic-partial-chat.jsonl')
    // The accepted record is exactly outside the selected half-open overlay
    // range, so the later render should still contain only fixture-1.
    await writeFile(partialChatPath, JSON.stringify({channel:'studio_smoke',message_id:'fixture-at-end',username:'sample_viewer',content:'Accepted before invalid line',timestamp:new Date(overlayStart+2000).toISOString()})+'\n\n{invalid json}\n')
    await evaluate(`(()=>{const original=window.fetch;window.__chatFixtureFetch=original;window.fetch=(url,init)=>typeof url==='string'&&url==='/api/v1/chat/import'?new Promise(resolve=>{window.__chatReleaseImport=resolve}).then(()=>original.call(window,url,init)):original.call(window,url,init)})()`)
    try {
      await file('input[type=file]', partialChatPath)
      await ui(`typeof window.__chatReleaseImport==='function'&&document.body.innerText.includes('Importing…')&&!document.querySelector('.coverage-box')&&(${overlayDisabled})&&[...document.querySelectorAll('button')].find(b=>b.textContent.trim()==='Search')?.disabled===true`, 'pending import invalidates coverage and disables query/overlay')
      await evaluate('window.__chatReleaseImport()')
      await ui(`document.body.innerText.includes('Stopped at file line 3.')&&document.body.innerText.includes('Inserted: 1')&&(${alignmentDisabled})&&(${overlayDisabled})`, 'partial import reports physical line and requires fresh coverage')
    } finally {
      await evaluate('window.__chatReleaseImport?.();window.fetch=window.__chatFixtureFetch;delete window.__chatReleaseImport;delete window.__chatFixtureFetch')
    }
    const acceptedRange = new URLSearchParams({channel:'studio_smoke',start:new Date(overlayStart+2000).toISOString(),end:new Date(overlayStart+3000).toISOString()})
    assert.equal((await json(base+'/chat/messages?'+acceptedRange)).items[0]?.message_id,'fixture-at-end')
    await click('Search')
    await ui(`document.querySelector('.coverage-box')&&document.body.innerText.includes('Synthetic archive fixture')&&!(${alignmentDisabled})`, 'fresh coverage after partial import')
    await evaluate("[...document.querySelectorAll('label')].find(l=>l.textContent.includes('time zero')).querySelector('input').click()")
    console.log('PASS stale coverage invalidated after failed refresh and pending/partial JSONL import; physical line and accepted prefix verified')
    await click('Queue chat overlay')
    const overlay = await waitFor(async () => {
      const job = (await json(base + '/jobs')).items.find(x=>x.kind==='chat_overlay')
      if (job && ['failed','needs_review','waiting_space','canceled'].includes(job.state)) throw new Error(JSON.stringify(job))
      return job?.state === 'succeeded' ? job : false
    }, 'real synthetic chat overlay', 45000)
    assert.equal(overlay.payload.asset_id, asset.id)
    assert.equal(overlay.payload.template.position,'bottom_left')
    assert.equal(overlay.payload.template.canvas_width,320)
    assert.equal(overlay.payload.template.timestamp_offset_ms,100)
    assert.equal(overlay.payload.template.row_spacing,3)
    assert.equal(overlay.payload.template.fade_ms,100)
    assert.equal(overlay.payload.start, new Date(overlayStart).toISOString())
    assert.equal(overlay.payload.end, new Date(overlayStart+2000).toISOString())
    assert.equal(overlay.result.chat.rendered, 1)
    assert.equal(overlay.result.coverage_complete, false)
    assert.equal(overlay.result.quality.reencoded, true)
    assert.equal(overlay.result.quality.output.streams.find(s=>s.type==='video').averageFrameRate, '60/1')
    await ui("document.body.innerText.includes('Chat coverage unverified') && document.body.innerText.includes('synthetic-overlay.mp4')", 'overlay result')
    console.log('PASS actual synthetic chat overlay, explicit time alignment, rendered message, 60 FPS, unverified coverage')
  } else console.log('SKIP chat overlay: FFmpeg libass capability unavailable')
  await click('YouTube')
  await ui("document.body.innerText.includes('Default: private')", 'YouTube UI')
  assert(await evaluate("[...document.querySelectorAll('button')].find(b=>b.textContent.trim()==='Queue YouTube upload')?.disabled===true"))
  await input('Cover title','Synthetic cover')
  await click('Render cover')
  await click('Save to media library')
  const cover = await waitFor(async () => (await json(base + '/assets')).items.find(x => x.name === 'cover.jpg'), 'Canvas cover import')
  assert(cover.bytes > 0 && cover.bytes <= 2*1024*1024)
  const coverBytes = new Uint8Array(await (await fetch(base + '/assets/' + cover.id + '/content')).arrayBuffer())
  assert.deepEqual([...coverBytes.slice(0, 2)], [0xff, 0xd8])
  console.log('PASS local Canvas JPG cover rendered and imported under 2 MiB')
  const coverTemplate = join(run,'cover-template.json')
  const template = {
    version:1,source:{kind:'video',assetId:asset.id,seconds:.75},background:'#17251f',shade:20,
    title:{text:'Frame cover',color:'#ffcc00',size:64,bold:true,x:45,y:35},
    subtitle:{text:'Local frame',color:'#ffffff',size:30,bold:false,x:50,y:65},
    logo:{assetId:cover.id,x:90,y:10,width:15},format:'png',filename:'frame-cover'
  }
  await writeFile(coverTemplate, JSON.stringify(template))
  await file('.cover-grid input[type=file]',coverTemplate)
  await ui("document.body.innerText.includes('Template loaded. Render the cover to apply it.')",'cover template import')
  await input('Frame time (seconds)','0.75')
  await click('Render cover')
  await click('Save to media library')
  const frameCover = await waitFor(async()=> (await json(base+'/assets')).items.find(x=>x.name==='frame-cover.png'), 'video-frame PNG cover',30000)
  assert(frameCover.bytes>0&&frameCover.bytes<=2*1024*1024)
  const frameBytes = new Uint8Array(await (await fetch(base+'/assets/'+frameCover.id+'/content')).arrayBuffer())
  assert.deepEqual([...frameBytes.slice(0,8)],[137,80,78,71,13,10,26,10])
  const frameHeader=new DataView(frameBytes.buffer)
  assert.equal(frameHeader.getUint32(16),1280);assert.equal(frameHeader.getUint32(20),720)
  assert(await evaluate("(()=>{const c=document.querySelector('.cover-output canvas').getContext('2d');const a=c.getImageData(80,80,1,1).data,b=c.getImageData(640,80,1,1).data;return [...a].some((v,i)=>v!==b[i])})()"))
  console.log('PASS reusable cover template, actual local video frame, logo, 1280x720 PNG under 2 MiB')
  if (health.capabilities.composition_export?.available && health.capabilities.composition_text?.available) {
    await click('Layers')
    await input('Source video', asset.id, 'change')
    await click('Add clip')
    await input('Source video', asset.id, 'change')
    await input('Start ms','1000','change')
    await input('End ms','2000','change')
    await click('Add text')
    await input('Text','Synthetic layer','change')
    await input('Project name','Synthetic composition')
    await click('Save')
    const savedComposition=await waitFor(async()=> (await json(base+'/projects')).items.find(p=>p.name==='Synthetic composition'&&p.document.kind==='composition-v1'), 'composition saved')
    assert.equal(savedComposition.document.document.clips.length,2)
    assert.equal(savedComposition.document.document.layers[0].endMS,2000)
    await click('Export composition')
    const composition=await waitFor(async()=>{
      const job=(await json(base+'/jobs')).items.find(x=>x.kind==='composition_export')
      if(job&&['failed','needs_review','waiting_space','canceled'].includes(job.state))throw new Error(JSON.stringify(job))
      return job?.state==='succeeded'?job:false
    },'composition rendered',45000)
    assert.equal(composition.result.quality.output.streams.find(s=>s.type==='video').averageFrameRate,'60/1')
    assert(Math.abs(composition.result.quality.output.durationSeconds-2)<0.15)
    console.log('PASS saved two-clip composition with timeline-wide text, real queued FFmpeg output at 60 FPS')
  } else console.log('SKIP composition text unavailable')
  await click('Channels')
  await input('Performance profile','eco','change')
  await input('Download cap (KiB/s)','128')
  await click('Save settings')
  const resources=await waitFor(async()=>{
    const value=await json(base+'/settings/resources')
    return value.profile==='eco'&&value.download_bytes_per_second===131072?value:false
  },'resource settings persisted')
  assert.equal(resources.threads,1)
  console.log('PASS Eco thread and bandwidth settings saved in real Core')
  await click('Studio')
  if (health.capabilities.media_download?.available) {
    await evaluate("document.querySelector('.direct-download').open=true")
    await input('Video URL','https://example.org/video.m3u8')
    await input('File name with extension','sample.mp4')
    await evaluate("document.querySelector('.direct-download input[type=checkbox]').click()")
    assert(await evaluate("[...document.querySelectorAll('button')].find(b=>b.textContent.trim()==='Queue download')?.disabled===true"))
    await input('Video URL','https://example.org/video.mp4')
    assert(await evaluate("[...document.querySelectorAll('button')].find(b=>b.textContent.trim()==='Queue download')?.disabled===true"))
    await evaluate("document.querySelector('.direct-download input[type=checkbox]').click()")
    assert(await evaluate("[...document.querySelectorAll('button')].find(b=>b.textContent.trim()==='Queue download')?.disabled===false"))
    console.log('PASS direct HTTPS download form requires authorization and rejects HLS; no download submitted')
  }
  if (health.capabilities.media_hls_download?.available) {
    await evaluate("document.querySelector('.hls-download').open=true")
    await input('HLS playlist URL','https://example.org/video.m3u8?token=x')
    await input('TS output name','sample.ts')
    await evaluate("document.querySelector('.hls-download input[type=checkbox]').click()")
    assert(await evaluate("[...document.querySelectorAll('button')].find(b=>b.textContent.trim()==='Queue HLS download')?.disabled===true"))
    await input('HLS playlist URL','https://example.org/video.m3u8')
    assert(await evaluate("[...document.querySelectorAll('button')].find(b=>b.textContent.trim()==='Queue HLS download')?.disabled===true"))
    await evaluate("document.querySelector('.hls-download input[type=checkbox]').click()")
    assert(await evaluate("[...document.querySelectorAll('button')].find(b=>b.textContent.trim()==='Queue HLS download')?.disabled===false"))
    console.log('PASS restricted HLS form separate gate, signed URL rejection, explicit authorization; no download submitted')
  }
  await click('Demo')
  await ui("document.body.innerText.includes('sample timeline only')", 'demo isolation')
  assert(await evaluate("[...document.querySelectorAll('button')].find(b=>b.textContent.trim()==='Queue MP4 export')?.disabled===true"))
  await click('TR')
  await ui("document.body.innerText.includes('Kurgu stüdyosu')", 'Turkish locale')
  assert.equal(consoleErrors.length, 0, consoleErrors.join('\n'))
  console.log('PASS YouTube private default/no account gate, demo no writes, Turkish locale, zero browser runtime exceptions')
} catch (err) {
  console.error(err)
  console.error('Core logs:', coreLogs)
  console.error('Browser errors:', consoleErrors.join('\n'))
  console.error('Browser startup logs:', browserLogs.slice(-2000))
  if (ws?.readyState === WebSocket.OPEN) {
    try { const shot = await command('Page.captureScreenshot', { format: 'png' }); await writeFile(join(work,'failure.png'), Buffer.from(shot.data,'base64')) } catch {}
  }
  process.exitCode = 1
} finally {
  if (ws?.readyState === WebSocket.OPEN) { try { await command('Browser.close') } catch {} ws.close() }
  await stop(browser)
  await stop(core, true)
  // Delete only the unique fixture directory owned by this test.
  if (resolve(run).startsWith(resolve(work) + '\\') || resolve(run).startsWith(resolve(work) + '/')) {
    try { await rm(run, { recursive: true, force: true, maxRetries: 4, retryDelay: 250 }) } catch (err) { console.warn('Smoke fixture cleanup:', err.message) }
  }
}
