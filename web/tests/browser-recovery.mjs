// Focused real-browser regression: explicit profile/archive opt-in, manual copy and guarded recovery.
// Build Core + production web bundle first. Only generated media and a fresh data/profile directory.
// Run with pinned Node; this file is deliberately independent of browser-smoke.mjs.
import assert from 'node:assert/strict'
import { spawn, spawnSync } from 'node:child_process'
import { createHash, randomUUID } from 'node:crypto'
import { existsSync } from 'node:fs'
import { mkdir, mkdtemp, readFile, readdir, rm, stat, writeFile } from 'node:fs/promises'
import { dirname, join, resolve, sep } from 'node:path'
import { fileURLToPath } from 'node:url'
import { setTimeout as sleep } from 'node:timers/promises'
import { localCoreListen, localMutationHeaders } from './local-core-fixture.mjs'

const root = resolve(fileURLToPath(new URL('../../', import.meta.url)))
const work = resolve(process.env.STUDIO_RECOVERY_WORK || join(root,'.cache','web-recovery'))
const corePath = resolve(process.env.STUDIO_RECOVERY_CORE || join(work,'core.exe'))
const webDir = resolve(process.env.STUDIO_RECOVERY_WEB || join(work,'dist'))
const chromePath = process.env.STUDIO_SMOKE_BROWSER ||
  ['C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe',
   'C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe'].find(existsSync)
const ffmpeg = process.env.STUDIO_RECOVERY_FFMPEG || 'ffmpeg'
const ffprobe = process.env.STUDIO_RECOVERY_FFPROBE || 'ffprobe'
assert(existsSync(corePath), 'Build the isolated Core executable first')
assert(existsSync(join(webDir,'index.html')), 'Build the production web bundle first')
assert(chromePath && existsSync(chromePath), 'Chrome/Edge is required')
await mkdir(work,{recursive:true})
const run = await mkdtemp(join(work,'run-'))
const data = join(run,'data')
const media = join(data,'media')
const profile = join(run,'chrome')
let core, browser, ws, address, health, seq=0, coreLogs='', browserLogs=''
const pending = new Map(), runtimeErrors = [], externalRequests = [], posts = [], mutations = [], protocolErrors = []
let nextDialog = null
const digest = bytes => createHash('sha256').update(bytes).digest('hex')
const localID = /^[0-9a-f]{32}$/
const terminal = new Set(['succeeded','needs_review','failed','canceled','waiting_space'])

async function until(fn,label,ms=20000) {
  const deadline=Date.now()+ms; let last
  while(Date.now()<deadline) {
    try { const value=await fn(); if(value) return value } catch(e) { last=e }
    await sleep(100)
  }
  throw new Error('Timed out: '+label+(last?'\n'+last.message:''))
}
async function stop(child,graceful=false) {
  if(!child||child.exitCode!==null||child.signalCode!==null)return
  if(graceful)child.stdin?.end(); else child.kill()
  try { await until(()=>child.exitCode!==null||child.signalCode!==null,'child exit',15000) }
  catch { child.kill(); await until(()=>child.exitCode!==null||child.signalCode!==null,'forced child exit',10000) }
}
async function startCore() {
  const instance=randomUUID()
  coreLogs=''
  core=spawn(corePath,['--listen',await localCoreListen(),'--data-dir',data,'--web-dir',webDir,
    '--mode','pc','--admin-auth-legacy-local','--reserve-mib','0','--max-import-mib','16','--ffmpeg',ffmpeg,'--ffprobe',ffprobe,
    '--shutdown-stdin','--instance-id',instance],{windowsHide:true,stdio:['pipe','pipe','pipe']})
  core.on('error',e=>{coreLogs+='\n'+e.message})
  core.stderr.on('data',x=>{coreLogs=(coreLogs+x).slice(-24000)})
  core.stdout.on('data',x=>{coreLogs=(coreLogs+x).slice(-24000)})
  address=await until(()=>coreLogs.match(/http:\/\/127\.0\.0\.1:\d+/)?.[0],'isolated Core address')
  health=await until(async()=>{
    const h=await (await fetch(address+'/api/v1/health',{signal:AbortSignal.timeout(3000)})).json()
    return h.instance_id===instance?h:false
  },'isolated Core health')
  assert.match(health.data_id,localID)
  assert.equal(health.capabilities.kick_live_tracking?.available,false,'provider tracking must be off')
  for(const kind of ['local_assets','vod_workflows','media_verify_import','channel_archive'])
    assert.equal(health.capabilities[kind]?.available,true,'missing required capability: '+kind)
  return health
}
async function request(path,{method='GET',body,headers={},expected=200,raw=false}={}) {
  const r=await fetch(address+'/api/v1'+path,{method,redirect:'error',signal:AbortSignal.timeout(15000),
    headers:{'X-VOD-Data-ID':health.data_id,'X-VOD-Instance-ID':health.instance_id,...localMutationHeaders(address,method),
      ...(body!==undefined&&!raw?{'Content-Type':'application/json'}:{}),...headers},
    body:body===undefined?undefined:raw?body:JSON.stringify(body)})
  const value=await r.json()
  assert.equal(r.status,expected,method+' '+path+': '+JSON.stringify(value))
  return value
}
const allJobs=async()=>(await request('/jobs?limit=100')).items
const archiveJobs=async()=>(await allJobs()).filter(j=>j.kind==='channel_archive')
async function waitJob(id,state) {
  const j=await until(async()=>{
    const job=await request('/jobs/'+id); return terminal.has(job.state)?job:false
  },'terminal job '+id,45000)
  assert.equal(j.state,state,JSON.stringify(j))
  return j
}
function command(method,params={}) {
  return new Promise((resolve,reject)=>{
    const id=++seq
    const timer=setTimeout(()=>{pending.delete(id);reject(new Error('CDP timeout: '+method))},15000)
    pending.set(id,{resolve,reject,timer})
    ws.send(JSON.stringify({id,method,params}))
  })
}
async function evaluate(expression) {
  const r=await command('Runtime.evaluate',{expression,returnByValue:true,awaitPromise:true,userGesture:true})
  if(r.exceptionDetails)throw new Error(r.exceptionDetails.exception?.description||r.exceptionDetails.text)
  return r.result.value
}
const ui=(expr,label,ms)=>until(()=>evaluate(expr),label,ms)
// Some editor panels remain mounted when hidden to preserve unsaved work.
// Match only rendered controls/headings, even when a hidden match comes first.
const visible=expr=>`(e=>!!e&&e.getClientRects().length>0&&getComputedStyle(e).visibility==='visible')(${expr})`
const enabled=expr=>`(e=>${visible('e')}&&!e.matches(':disabled'))(${expr})`
const visibleText=(selector,text)=>`[...document.querySelectorAll(${JSON.stringify(selector)})].find(e=>${visible('e')}&&e.textContent.trim()===${JSON.stringify(text)})`
const row=id=>`[...document.querySelectorAll('.job-row')].find(r=>${visible('r')}&&r.querySelector('.job-main small')?.textContent.trim().startsWith(${JSON.stringify(id.slice(0,8)+' ·')}))`
const button=(id,label)=>`[...((${row(id)})?.querySelectorAll('button')||[])].find(b=>${visible('b')}&&b.textContent.trim()===${JSON.stringify(label)})`
async function click(expr,label) {
  await ui(enabled(expr),label)
  await evaluate(`(${expr}).click()`)
}
async function confirmClick(expr,label,prefix,accept,contains='') {
  await ui(enabled(expr),label)
  assert.equal(nextDialog,null,'another confirmation is pending')
  const before=mutations.length
  const dialog={prefix,accept,contains,seen:0,handled:null}
  nextDialog=dialog
  try {
    await evaluate(`(${expr}).click()`)
    assert.equal(dialog.seen,1,'expected exactly one native confirmation: '+label)
    await dialog.handled
    assert.equal(dialog.error,undefined,dialog.error)
    if(!accept)assert.equal(mutations.length,before,'denied confirmation sent a mutation: '+label)
  } finally { nextDialog=null }
}
async function openQueue() {
  await command('Page.navigate',{url:address})
  await ui(visible("document.querySelector('.connection.online')"),'Core online')
  await click(visibleText('.lang button','EN'),'English language')
  await click(`[...document.querySelectorAll('nav button')].find(b=>${visible('b')}&&/^Queue(?:\\s+\\d+)?$/.test(b.textContent.trim()))`,'Queue navigation')
  await ui(`!!(${visibleText('h1','Task queue')})`,'visible queue page')
}
async function launchBrowser() {
  browser=spawn(chromePath,['--headless=new','--disable-background-networking','--disable-component-update',
    '--disable-sync','--disable-default-apps','--no-first-run','--no-default-browser-check','--disable-extensions',
    '--no-proxy-server','--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1',
    '--window-size=1440,1000','--remote-debugging-port=0','--user-data-dir='+profile,'about:blank'],
    {windowsHide:true,stdio:['ignore','ignore','pipe']})
  browser.on('error',e=>{browserLogs+='\n'+e.message})
  browser.stderr.on('data',x=>{browserLogs=(browserLogs+x).slice(-12000)})
  const port=await until(async()=>(await readFile(join(profile,'DevToolsActivePort'),'utf8')).split(/\r?\n/)[0],'DevTools port')
  const tabs=await (await fetch('http://127.0.0.1:'+port+'/json/list',{signal:AbortSignal.timeout(3000)})).json()
  const tab=tabs.find(x=>x.type==='page');assert(tab?.webSocketDebuggerUrl)
  ws=new WebSocket(tab.webSocketDebuggerUrl)
  await new Promise((resolve,reject)=>{ws.addEventListener('open',resolve,{once:true});ws.addEventListener('error',reject,{once:true})})
  ws.addEventListener('message',event=>{
    const d=JSON.parse(event.data)
    if(d.id&&pending.has(d.id)){
      const p=pending.get(d.id);pending.delete(d.id);clearTimeout(p.timer)
      if(d.error)p.reject(new Error(JSON.stringify(d.error)));else p.resolve(d.result)
    }
    if(d.method==='Runtime.exceptionThrown')runtimeErrors.push(d.params.exceptionDetails.exception?.description||d.params.exceptionDetails.text)
    if(d.method==='Page.javascriptDialogOpening'){
      const expected=nextDialog
      const matches=expected&&expected.seen===0&&d.params.type==='confirm'&&d.params.message.startsWith(expected.prefix)&&d.params.message.includes(expected.contains)
      if(expected){expected.seen++;if(!matches)expected.error='Unexpected or repeated dialog: '+d.params.message}
      else protocolErrors.push('Unexpected dialog: '+d.params.message)
      const handled=command('Page.handleJavaScriptDialog',{accept:!!matches&&expected.accept}).catch(e=>{
        protocolErrors.push(e.message);if(expected)expected.error=e.message
      })
      if(expected)expected.handled=handled
    }
    if(d.method==='Fetch.requestPaused'){
      const {requestId,request}=d.params
      const local=new URL(request.url).origin===address
      if(!local)externalRequests.push(request.url)
      if(local&&request.method==='POST')posts.push(new URL(request.url).pathname)
      if(local&&!['GET','HEAD','OPTIONS'].includes(request.method))mutations.push({method:request.method,path:new URL(request.url).pathname,body:request.postData})
      // Real same-origin requests pass through untouched. No mock responses.
      void command(local?'Fetch.continueRequest':'Fetch.failRequest',local?{requestId}:{requestId,errorReason:'BlockedByClient'})
        .catch(e=>protocolErrors.push(e.message))
    }
  })
  await command('Runtime.enable');await command('Page.enable')
  await command('Fetch.enable',{patterns:[{urlPattern:'http://*',requestStage:'Request'},{urlPattern:'https://*',requestStage:'Request'}]})
}
const copyPrompt='Create an independent verified copy in this channel'
const resumePrompt='Verify the exact source and managed archive copy'
const textButton=text=>visibleText('button',text)
const field=label=>`[...document.querySelectorAll('label')].filter(l=>${visible('l')}&&l.childNodes[0]?.textContent.trim()===${JSON.stringify(label)}).flatMap(l=>[...l.querySelectorAll('input,select')]).find(e=>${visible('e')})`
const checkbox=label=>`[...document.querySelectorAll('label')].filter(l=>${visible('l')}&&l.textContent.trim()===${JSON.stringify(label)}).flatMap(l=>[...l.querySelectorAll('input[type=checkbox]')]).find(e=>${visible('e')})`
async function setField(label,value,event='input'){
  const expr=field(label)
  await ui(enabled(expr),'enabled '+label)
  await evaluate(`(()=>{const e=${expr};e.value=${JSON.stringify(value)};e.dispatchEvent(new Event(${JSON.stringify(event)},{bubbles:true}))})()`)
}
async function setChecked(label,checked){
  const expr=checkbox(label)
  await ui(enabled(expr),'enabled '+label)
  if(await evaluate(`(${expr}).checked`)!==checked)await click(expr,label)
  await ui(`(${expr}).checked===${checked}`,'checkbox '+label)
}
const permission='I have permission to use this imported video and approve the selected workflow policy.'
const physicalOption='Create a physical channel archive copy after verification'
const workflowPrompt='Verify this authorized imported video in the existing local library?'
const archivePrompt='After source verification, also create a separate byte-for-byte copy'
async function configureLocalDraft(channel,asset,sourceId,title){
  await setField('Registered channel',channel.slug,'change')
  await setField('Stable source ID',sourceId)
  await setField('Source title',title)
  const localTime=ms=>{const d=new Date(ms);return new Date(ms-d.getTimezoneOffset()*60000).toISOString().slice(0,16)}
  await setField('Started (local time)',localTime(Date.now()-3600000))
  await setField('Ended (local time)',localTime(Date.now()-1800000))
  await setField('Source type','local','change')
  await setField('Imported video',asset.id,'change')
}
async function findWorkflow(sourceId){
  return until(async()=>{
    const page=await request('/workflows?limit=100')
    return page.items.find(w=>w.spec.source_id===sourceId)
  },'workflow '+sourceId)
}
function archivePath(channel,asset) {
  assert.match(channel.id,localID);assert.match(asset.id,localID);assert.match(asset.sha256,/^[0-9a-f]{64}$/)
  return 'channel-archives/'+channel.id+'/'+asset.id+'-'+asset.sha256+'.mp4'
}
async function createLocalWorkflow(channel,asset,suffix) {
  const end=Date.now()-60000
  const w=await request('/workflows',{method:'POST',expected:201,body:{
    channel:channel.slug,source_id:'fixture-'+suffix,source_title:'Synthetic local '+suffix,
    start:new Date(end-2000).toISOString(),end:new Date(end).toISOString(),
    url:'',local_asset_id:asset.id,name:asset.name,hls:false,authorized:true}})
  assert.equal(w.channel_id,channel.id);assert(!w.upload_job_id)
  const j=await waitJob(w.download_job_id,'succeeded')
  assert.equal(j.kind,'media_verify_import');assert.equal(j.channel_id,channel.id)
  assert.equal(j.result.local_import,true);assert.equal(j.result.asset.sha256,asset.sha256)
  return j
}
async function findArchive(source,state) {
  const j=await until(async()=>(await archiveJobs()).find(x=>x.payload.source_job_id===source.id),'explicit archive job')
  return waitJob(j.id,state)
}
async function verifyReceipt(job,source,channel,asset,expectedBytes) {
  const relative=archivePath(channel,asset)
  const receipt=job.result.archive
  assert.equal(job.channel_id,channel.id);assert.deepEqual(job.depends_on,[source.id])
  assert.deepEqual(job.payload,{channel_id:channel.id,source_job_id:source.id,asset_id:asset.id,source_sha256:asset.sha256,source_bytes:asset.bytes,name:asset.name})
  assert.equal(receipt.version,1);assert.equal(receipt.status,'complete')
  assert.equal(receipt.channel_id,channel.id);assert.equal(receipt.source_job_id,source.id);assert.equal(receipt.asset_id,asset.id)
  assert.equal(receipt.path,relative);assert.equal(receipt.sha256,asset.sha256);assert.equal(receipt.bytes,asset.bytes);assert.equal(receipt.name,asset.name)
  assert(Number.isFinite(Date.parse(receipt.completed_at)))
  const physical=join(media,...relative.split('/'))
  const original=join(media,asset.id+'.mp4')
  assert.deepEqual(await readFile(physical),expectedBytes);assert.deepEqual(await readFile(original),expectedBytes)
  const [a,b]=await Promise.all([stat(physical,{bigint:true}),stat(original,{bigint:true})])
  assert(a.isFile()&&b.isFile());assert.equal(a.nlink,1n);assert.equal(b.nlink,1n)
  if(a.ino!==0n&&b.ino!==0n)assert(a.dev!==b.dev||a.ino!==b.ino,'archive aliases primary file')
  assert.deepEqual(await readdir(dirname(physical)),[relative.split('/').at(-1)],'unexpected duplicate or retained partial')
  await ui(`(${row(job.id)})?.innerText.includes('Verified archive receipt')&&(${row(job.id)})?.innerText.includes(${JSON.stringify(relative)})&&(${row(job.id)})?.innerText.includes(${JSON.stringify(asset.sha256)})`,'browser exact verified receipt')
  return {physical,receipt}
}

try {
  async function makeFixture(name,color) {
    const fixture=join(run,name)
    const ff=spawnSync(ffmpeg,['-hide_banner','-nostdin','-loglevel','error','-n',
      '-f','lavfi','-i',`color=c=${color}:size=160x90:rate=30`,'-t','1','-c:v','libx264','-threads:v','1',
      '-pix_fmt','yuv420p',fixture],{windowsHide:true,encoding:'utf8',timeout:30000})
    assert.equal(ff.status,0,ff.stderr||ff.error?.message)
    const bytes=await readFile(fixture)
    assert(bytes.length>0&&bytes.length<1024*1024)
    return bytes
  }
  const bytes=await makeFixture('recovery-fixture.mp4','blue')
  // Core deliberately forbids a second workflow for the same channel/asset.
  // Use independent media for the saved-only manual case and the opted-in case.
  const manualBytes=await makeFixture('recovery-manual-fixture.mp4','red')
  assert.notEqual(digest(manualBytes),digest(bytes))
  await startCore()
  const dataID=health.data_id,firstInstance=health.instance_id
  const asset=await request('/assets',{method:'POST',expected:201,raw:true,body:bytes,
    headers:{'Content-Type':'application/octet-stream','X-Filename':'recovery-fixture.mp4'}})
  assert.equal(asset.bytes,bytes.length);assert.equal(asset.sha256,digest(bytes))
  const manualAsset=await request('/assets',{method:'POST',expected:201,raw:true,body:manualBytes,
    headers:{'Content-Type':'application/octet-stream','X-Filename':'recovery-manual-fixture.mp4'}})
  assert.equal(manualAsset.bytes,manualBytes.length);assert.equal(manualAsset.sha256,digest(manualBytes))
  assert.notEqual(manualAsset.id,asset.id)
  const first=await request('/channels',{method:'POST',expected:201,body:{platform:'kick',slug:'archive_fixture_a'}})
  const second=await request('/channels',{method:'POST',expected:201,body:{platform:'kick',slug:'archive_fixture_b'}})
  const third=await request('/channels',{method:'POST',expected:201,body:{platform:'kick',slug:'archive_fixture_c'}})
  const source=await createLocalWorkflow(first,asset,'a')
  assert.equal((await archiveJobs()).length,0,'archive copy must not happen automatically')
  assert(!existsSync(join(media,'channel-archives',first.id)))
  await request('/channels/'+second.id+'/archive',{method:'POST',expected:409,body:{source_job_id:source.id}})
  await request('/jobs',{method:'POST',expected:400,body:{kind:'channel_archive',idempotency_key:randomUUID(),payload:{}}})
  assert.equal((await archiveJobs()).length,0)
  await launchBrowser();await openQueue()
  const copyButton=button(source.id,'Copy to channel archive')
  const archivePosts=channel=>mutations.filter(m=>m.method==='POST'&&m.path==='/api/v1/channels/'+channel.id+'/archive')
  const assertArchiveRequest=(channel,job,count)=>{
    const requests=archivePosts(channel)
    assert.equal(requests.length,count,'unexpected archive request count for '+channel.slug)
    for(const request of requests)assert.deepEqual(JSON.parse(request.body),{source_job_id:job.id})
  }
  await confirmClick(copyButton,'reject copy confirmation',copyPrompt,false)
  assert.equal(posts.filter(p=>p.endsWith('/archive')).length,0,'rejected confirmation sent a mutation')
  assertArchiveRequest(first,source,0)
  assert.equal((await archiveJobs()).length,0)
  assert(!existsSync(join(media,'channel-archives',first.id)))
  await confirmClick(copyButton,'accept copy confirmation',copyPrompt,true)
  const archived=await findArchive(source,'succeeded')
  assertArchiveRequest(first,source,1)
  const firstProof=await verifyReceipt(archived,source,first,asset,bytes)
  const originalCopyStat=await stat(firstProof.physical,{bigint:true})
  await confirmClick(copyButton,'explicit repeat copy',copyPrompt,true)
  await ui(enabled(copyButton),'repeat response settled')
  assert.equal(posts.filter(p=>p.endsWith('/archive')).length,2)
  assertArchiveRequest(first,source,2)
  assert.equal((await archiveJobs()).length,1)
  assert.deepEqual((await request('/jobs/'+archived.id)).result,archived.result)
  assert.equal((await stat(firstProof.physical,{bigint:true})).mtimeNs,originalCopyStat.mtimeNs)
  console.log('PASS native confirmation denial, explicit independent physical copy, exact receipt, same-job idempotent replay')

  // Deliberately plant a wrong final file ONLY inside the second synthetic channel.
  // This is an induced collision, not a simulated process crash or a provider call.
  const secondSource=await createLocalWorkflow(second,asset,'b')
  const conflictPath=join(media,...archivePath(second,asset).split('/'))
  const wrong=Buffer.from('synthetic archive collision')
  await mkdir(dirname(conflictPath),{recursive:true})
  await writeFile(conflictPath,wrong,{flag:'wx'})
  await confirmClick(button(secondSource.id,'Copy to channel archive'),'copy with conflicting destination',copyPrompt,true)
  const review=await findArchive(secondSource,'needs_review')
  assertArchiveRequest(second,secondSource,1)
  assert.deepEqual(await readFile(conflictPath),wrong)
  const resumeButton=button(review.id,'Verify / resume safely')
  const resumePosts=()=>mutations.filter(m=>m.method==='POST'&&m.path==='/api/v1/jobs/'+review.id+'/resume')
  await confirmClick(resumeButton,'deny recovery confirmation',resumePrompt,false)
  assert.equal(resumePosts().length,0)
  assert.equal((await request('/jobs/'+review.id)).attempts,review.attempts)
  assert.equal((await request('/jobs/'+review.id)).state,'needs_review')
  assert.deepEqual(await readFile(conflictPath),wrong)
  await confirmClick(resumeButton,'refuse unsafe recovery',resumePrompt,true)
  await ui("document.body.innerText.includes('Resume/reconciliation was refused because the safe state could not be verified')",'visible refused recovery')
  assert.equal(resumePosts().length,1)
  assert.equal((await request('/jobs/'+review.id)).attempts,review.attempts)
  assert.equal((await request('/jobs/'+review.id)).state,'needs_review')
  assert.deepEqual(await readFile(conflictPath),wrong)
  console.log('PASS real destination collision, visible guarded recovery refusal, no overwrite or new attempt')

  // Repair our own injected fixture by replacing it with independently copied
  // exact bytes; verify that explicit reconciliation accepts only that proof.
  await rm(conflictPath)
  await writeFile(conflictPath,bytes,{flag:'wx'})
  const repairedStat=await stat(conflictPath,{bigint:true})
  await confirmClick(resumeButton,'reconcile exact synthetic destination',resumePrompt,true)
  const recovered=await until(async()=>{
    const j=await request('/jobs/'+review.id);return j.state==='succeeded'?j:false
  },'same-job positive reconciliation')
  assert.equal(resumePosts().length,2)
  assert.equal(recovered.attempts,review.attempts,'positive reconciliation started another attempt')
  const secondProof=await verifyReceipt(recovered,secondSource,second,asset,bytes)
  assert.equal((await stat(conflictPath,{bigint:true})).mtimeNs,repairedStat.mtimeNs)
  assert.equal((await archiveJobs()).length,2)
  console.log('PASS exact repaired file reconciles the same job without re-copy or extra attempt')

  // The optional profile must be saved, explicitly applied, and authorized
  // separately. A saved-only policy cannot silently create an archive stage.
  await click(visibleText('nav button','Channels'),'Channels navigation')
  await configureLocalDraft(third,manualAsset,'fixture-profile-manual','Saved policy not applied')
  await click(textButton('Load saved profile'),'load saved profile')
  await setField('Mode to save','archive','change')
  assert.equal(await evaluate(`(${checkbox(physicalOption)}).checked`),false,'physical copy must default off')
  await setChecked(physicalOption,true)
  const jobsBeforeSave=(await allJobs()).length
  const profilePath='/api/v1/channels/'+third.id+'/profile'
  await confirmClick(textButton('Save profile'),'deny saving archive profile','Save archive policy for '+third.slug,false,'Physical channel copy: Enabled')
  assert.equal(mutations.filter(m=>m.method==='PUT'&&m.path===profilePath).length,0)
  await confirmClick(textButton('Save profile'),'save physical archive profile','Save archive policy for '+third.slug,true,'Physical channel copy: Enabled')
  const saved=await until(async()=>{
    const p=await request('/channels/'+third.id+'/profile')
    return p.mode==='archive'&&p.archive_copy===true&&p.revision>0?p:false
  },'saved opt-in policy')
  await ui("document.body.innerText.includes('Profile saved. Apply the new revision explicitly to use it.')",'save acknowledged without apply')
  assert.equal((await allJobs()).length,jobsBeforeSave)
  assert(!existsSync(join(media,'channel-archives',third.id)))
  assert.equal(mutations.filter(m=>m.method==='PUT'&&m.path===profilePath).length,1)
  const savedRequest=JSON.parse(mutations.find(m=>m.method==='PUT'&&m.path===profilePath).body)
  assert.equal(savedRequest.mode,'archive');assert.equal(savedRequest.archive_copy,true)
  assert.equal(savedRequest.revision,saved.revision-1)
  assert(!await evaluate(`!!(${textButton('Use manual policy')})`),'save applied policy implicitly')
  await setChecked(permission,true)
  const workflowPosts=()=>mutations.filter(m=>m.method==='POST'&&m.path==='/api/v1/workflows')
  const manualCount=workflowPosts().length
  await confirmClick(textButton('Create VOD workflow'),'create manual local workflow',workflowPrompt,true)
  const manual=await findWorkflow('fixture-profile-manual')
  assert.equal(workflowPosts().length,manualCount+1)
  const manualRequest=JSON.parse(workflowPosts().at(-1).body)
  assert.equal(manualRequest.local_asset_id,manualAsset.id);assert.equal(manualRequest.channel,third.slug)
  assert.equal(manualRequest.authorized,true);assert(!manualRequest.archive_copy&&!manualRequest.profile_revision&&!manualRequest.account_id)
  const manualVerified=await waitJob(manual.download_job_id,'succeeded')
  assert.equal(manualVerified.kind,'media_verify_import');assert.equal(manualVerified.result.asset.sha256,manualAsset.sha256)
  assert.equal(manual.spec.local_asset_id,manualAsset.id)
  assert(!manual.spec.archive_copy&&!manual.spec.profile_revision&&!manual.archive_job_id&&!manual.upload_job_id)
  assert.equal((await archiveJobs()).length,2)
  assert(!existsSync(join(media,'channel-archives',third.id)))
  console.log('PASS opt-in profile defaults off; save confirmation, save-only policy, manual workflow with no physical copy')

  await configureLocalDraft(third,asset,'fixture-profile-opt-in','Explicit physical archive profile')
  await click(textButton('Apply saved profile'),'explicitly apply saved revision')
  await ui("document.body.innerText.includes('Applied policy: create a separate channel archive copy after verification')",'physical policy applied')
  assert.equal(await evaluate(`(${checkbox(permission)}).checked`),false,'applying profile retained source authorization')
  assert(await evaluate(`(${textButton('Create VOD workflow')}).disabled`))
  await setChecked(permission,true)
  const countBefore=workflowPosts().length
  await confirmClick(textButton('Create VOD workflow'),'deny opt-in workflow',workflowPrompt,false,archivePrompt)
  assert.equal(workflowPosts().length,countBefore)
  await confirmClick(textButton('Create VOD workflow'),'authorize exact opted-in workflow',workflowPrompt,true,archivePrompt)
  await until(()=>workflowPosts().length>countBefore,'explicit opted-in workflow POST observed')
  assert.equal(workflowPosts().length,countBefore+1)
  const submitted=JSON.parse(workflowPosts().at(-1).body)
  assert.equal(submitted.profile_revision,saved.revision);assert.equal(submitted.archive_copy,true)
  assert.equal(submitted.local_asset_id,asset.id);assert.equal(submitted.channel,third.slug)
  assert.equal(submitted.authorized,true);assert(!submitted.account_id)
  const opted=await findWorkflow('fixture-profile-opt-in')
  assert.equal(opted.spec.profile_revision,saved.revision);assert.equal(opted.spec.archive_copy,true)
  assert.equal(opted.spec.local_asset_id,asset.id);assert(!opted.upload_job_id)
  const thirdSource=await waitJob(opted.download_job_id,'succeeded')
  const thirdArchived=await findArchive(thirdSource,'succeeded')
  const completed=await until(async()=>{
    const w=await findWorkflow('fixture-profile-opt-in')
    return w.archive_state==='succeeded'?w:false
  },'archive stage reported on workflow',45000)
  assert.equal(completed.archive_job_id,thirdArchived.id);assert(!completed.upload_job_id)
  await ui(`[...document.querySelectorAll('article.job-row')].some(r=>${visible('r')}&&r.innerText.includes('fixture-profile-opt-in')&&r.innerText.includes('Physical channel archive: succeeded')&&r.innerText.includes(${JSON.stringify(thirdArchived.id)})&&r.innerText.includes(${JSON.stringify('Saved profile revision: '+saved.revision)}))`,'browser archive stage and revision')
  await openQueue()
  const thirdProof=await verifyReceipt(thirdArchived,thirdSource,third,asset,bytes)
  assert.equal((await archiveJobs()).length,3)
  console.log('PASS explicit application, fresh source authorization, confirmation denial, exact profile snapshot and independent workflow archive stage')

  // Reopen the same isolated data directory, with a fresh Core instance.
  await command('Page.navigate',{url:'about:blank'})
  await stop(core,true);assert.equal(core.exitCode,0,'Core did not shut down cleanly')
  await startCore()
  assert.equal(health.data_id,dataID);assert.notEqual(health.instance_id,firstInstance)
  await openQueue()
  const reopened=await request('/jobs/'+archived.id)
  const reopenedSecond=await request('/jobs/'+recovered.id)
  assert.deepEqual(reopened.result.archive,firstProof.receipt)
  assert.deepEqual(reopenedSecond.result.archive,secondProof.receipt)
  await verifyReceipt(reopened,source,first,asset,bytes)
  await verifyReceipt(reopenedSecond,secondSource,second,asset,bytes)
  const reopenedThird=await request('/jobs/'+thirdArchived.id)
  assert.deepEqual(reopenedThird.result.archive,thirdProof.receipt)
  await verifyReceipt(reopenedThird,thirdSource,third,asset,bytes)
  const reopenedWorkflow=await findWorkflow('fixture-profile-opt-in')
  assert.equal(reopenedWorkflow.spec.profile_revision,saved.revision)
  assert.equal(reopenedWorkflow.archive_job_id,thirdArchived.id)
  assert.equal(reopenedWorkflow.archive_state,'succeeded')
  assert(!reopenedWorkflow.upload_job_id)
  const catalog=(await request('/assets?limit=100')).items
  assert.equal(catalog.length,2)
  for(const [original,expectedBytes] of [[asset,bytes],[manualAsset,manualBytes]]){
    const found=catalog.find(a=>a.id===original.id)
    assert(found);assert.equal(found.sha256,original.sha256);assert.equal(found.bytes,expectedBytes.length)
    assert.deepEqual(await readFile(join(media,original.id+'.mp4')),expectedBytes)
    assert.deepEqual(Buffer.from(await (await fetch(address+'/api/v1/assets/'+original.id+'/content',{signal:AbortSignal.timeout(5000)})).arrayBuffer()),expectedBytes)
  }
  assert.equal((await archiveJobs()).length,3)
  assert((await allJobs()).every(j=>['media_verify_import','channel_archive'].includes(j.kind)),'unexpected provider or unrelated job')
  assert.deepEqual(runtimeErrors,[]);assert.deepEqual(externalRequests,[]);assert.deepEqual(protocolErrors,[])
  console.log('PASS reopened Core and browser retain all three exact receipts, opted-in workflow snapshot and original media, no provider requests or runtime exceptions')
} catch(err) {
  console.error(err)
  console.error('Core logs:',coreLogs)
  console.error('Browser startup logs:',browserLogs.slice(-2000))
  console.error('Browser errors:',runtimeErrors,protocolErrors,externalRequests)
  if(ws?.readyState===WebSocket.OPEN){
    try {console.error('Visible browser notices:',await evaluate(`[...document.querySelectorAll('[role=status],[role=alert]')].filter(e=>${visible('e')}).map(e=>e.innerText)`))}catch{}
    try {const shot=await command('Page.captureScreenshot',{format:'png'});await writeFile(join(work,'failure-'+randomUUID()+'.png'),Buffer.from(shot.data,'base64'))}catch{}
  }
  process.exitCode=1
} finally {
  if(ws?.readyState===WebSocket.OPEN){try{await command('Browser.close')}catch{}ws.close()}
  try {await stop(browser)}catch(e){console.error(e);process.exitCode=1}
  try {await stop(core,true)}catch(e){console.error(e);process.exitCode=1}
  if(resolve(run).startsWith(work+sep)&&(!browser||browser.exitCode!==null||browser.signalCode!==null)&&(!core||core.exitCode!==null||core.signalCode!==null)){
    try {await rm(run,{recursive:true,force:true,maxRetries:4,retryDelay:250})}
    catch(e){console.error('Fixture cleanup:',e.message);process.exitCode=1}
  }
}
