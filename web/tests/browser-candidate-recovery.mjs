// Independent, bounded browser -> production Core workflow scope/revision test.
// Signed candidate positive-path limitation: the production CLI accepts only
// static subscription bindings, not a local verifier KeyURL/public key. Do not
// enable Kick webhook/client config or seed fabricated signed DB evidence.
// This authorized fallback exercises actual manually imported media and policy.
// Run only in the prime's serial browser slot, with an already-built candidate.
import assert from 'node:assert/strict'
import {spawn,spawnSync} from 'node:child_process'
import {createHash,randomUUID} from 'node:crypto'
import {existsSync} from 'node:fs'
import {mkdir,mkdtemp,readFile,rm} from 'node:fs/promises'
import {join,resolve,sep} from 'node:path'
import {fileURLToPath} from 'node:url'
import {setTimeout as sleep} from 'node:timers/promises'
import {localCoreListen,localMutationHeaders} from './local-core-fixture.mjs'

const root=resolve(fileURLToPath(new URL('../../',import.meta.url)))
const work=resolve(process.env.STUDIO_CANDIDATE_WORK||join(root,'.cache','web-candidate-recovery'))
const executable=resolve(process.env.STUDIO_CANDIDATE_CORE||join(work,'core.exe'))
const web=resolve(process.env.STUDIO_CANDIDATE_WEB||join(work,'dist'))
const chrome=process.env.STUDIO_SMOKE_BROWSER||[
  'C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe',
  'C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe',
].find(existsSync)
const ffmpeg=process.env.STUDIO_CANDIDATE_FFMPEG||'ffmpeg'
const ffprobe=process.env.STUDIO_CANDIDATE_FFPROBE||'ffprobe'
assert(existsSync(executable),'Prebuilt isolated Core required')
assert(existsSync(join(web,'index.html')),'Prebuilt production bundle required')
assert(chrome&&existsSync(chrome),'Chrome/Edge required')
await mkdir(work,{recursive:true})
const run=await mkdtemp(join(work,'run-'))
const data=join(run,'data'),profile=join(run,'chrome')
const sha=b=>createHash('sha256').update(b).digest('hex')
let core,browser,ws,address,health,seq=0,dialog=null,coreLog='',browserLog=''
const pending=new Map(),errors=[],external=[],posts=[]
const endAt=Date.now()+150000

async function until(fn,label,ms=15000){
  const deadline=Math.min(Date.now()+ms,endAt)
  let last
  while(Date.now()<deadline){
    try{const result=await fn();if(result)return result}catch(e){last=e}
    await sleep(100)
  }
  throw new Error('Timed out: '+label+(last?': '+last.message:''))
}
async function stop(child,graceful=false){
  if(!child||child.exitCode!==null||child.signalCode!==null)return
  if(graceful)child.stdin?.end();else child.kill()
  const exited=()=>child.exitCode!==null||child.signalCode!==null
  for(let i=0;i<100&&!exited();i++)await sleep(100)
  if(!exited())child.kill()
  for(let i=0;i<50&&!exited();i++)await sleep(100)
  assert(exited(),'Owned fixture process did not exit')
}
async function startCore(){
  const instance=randomUUID()
  coreLog=''
  // No credentials or external provider flags; an unusable local proxy
  // is defense in depth against accidental non-loopback HTTP(S) calls.
  core=spawn(executable,['--listen',await localCoreListen(),'--data-dir',data,'--web-dir',web,
    '--mode','pc','--admin-auth-legacy-local','--reserve-mib','0','--max-import-mib','4','--ffmpeg',ffmpeg,
    '--ffprobe',ffprobe,'--shutdown-stdin','--instance-id',instance],
    {windowsHide:true,stdio:['pipe','pipe','pipe'],env:{...process.env,
      HTTP_PROXY:'http://127.0.0.1:1',HTTPS_PROXY:'http://127.0.0.1:1',
      http_proxy:'http://127.0.0.1:1',https_proxy:'http://127.0.0.1:1',
      ALL_PROXY:'http://127.0.0.1:1',all_proxy:'http://127.0.0.1:1',
      NO_PROXY:'127.0.0.1,localhost',no_proxy:'127.0.0.1,localhost'}})
  core.on('error',e=>{coreLog+='\n'+e.message})
  for(const stream of [core.stdout,core.stderr])stream.on('data',b=>{coreLog=(coreLog+b).slice(-16000)})
  address=await until(()=>coreLog.match(/http:\/\/127\.0\.0\.1:\d+/)?.[0],'Core address')
  health=await until(async()=>{
    const h=await(await fetch(address+'/api/v1/health',{signal:AbortSignal.timeout(3000)})).json()
    return h.instance_id===instance?h:false
  },'fresh Core health')
  assert.match(health.data_id,/^[0-9a-f]{32}$/)
  for(const kind of ['local_assets','vod_workflows','media_verify_import','channel_archive'])
    assert.equal(health.capabilities[kind]?.available,true,'Required local capability: '+kind)
  for(const kind of ['kick_live_tracking','kick_subscription_management'])
    assert.equal(health.capabilities[kind]?.available,false,'Provider capability enabled: '+kind)
  // A protected local handler can exist without any linked YouTube account.
  if(health.capabilities.youtube_upload?.available){
    const r=await fetch(address+'/api/v1/youtube/accounts',{signal:AbortSignal.timeout(3000),redirect:'error'})
    assert.equal(r.status,200)
    assert.deepEqual((await r.json()).items,[],'No connected YouTube accounts')
  }
}
const scope=()=>({'X-VOD-Data-ID':health.data_id,'X-VOD-Instance-ID':health.instance_id})
async function api(path,{method='GET',body,raw=false,headers={},status=200}={}){
  const r=await fetch(address+'/api/v1'+path,{method,redirect:'error',signal:AbortSignal.timeout(8000),
    headers:{...scope(),...localMutationHeaders(address,method),...(body!==undefined&&!raw?{'Content-Type':'application/json'}:{}),...headers},
    body:body===undefined?undefined:raw?body:JSON.stringify(body)})
  const text=await r.text()
  assert.equal(r.status,status,method+' '+path+' '+text)
  return JSON.parse(text)
}
const jobs=async()=>(await api('/jobs?limit=100')).items
const workflows=async()=>(await api('/workflows?limit=100')).items

function cdp(method,params={}){
  return new Promise((resolve,reject)=>{
    const id=++seq
    const timer=setTimeout(()=>{pending.delete(id);reject(new Error('CDP timeout: '+method))},10000)
    pending.set(id,{resolve,reject,timer})
    ws.send(JSON.stringify({id,method,params}))
  })
}
async function ev(expression){
  const r=await cdp('Runtime.evaluate',{expression,awaitPromise:true,returnByValue:true,userGesture:true})
  if(r.exceptionDetails)throw new Error(r.exceptionDetails.exception?.description||r.exceptionDetails.text)
  return r.result.value
}
const visible=expr=>'(e=>!!e&&e.getClientRects().length>0&&getComputedStyle(e).visibility==="visible")('+expr+')'
const enabled=expr=>'(e=>'+visible('e')+'&&!e.matches(":disabled"))('+expr+')'
const text=(sel,value)=>'[...document.querySelectorAll('+JSON.stringify(sel)+')].find(e=>'+visible('e')+'&&e.textContent.trim()==='+JSON.stringify(value)+')'
const field=label=>'[...document.querySelectorAll("label")].filter(l=>'+visible('l')+'&&l.childNodes[0]?.textContent.trim()==='+JSON.stringify(label)+').flatMap(l=>[...l.querySelectorAll("input,select")]).find(e=>'+visible('e')+')'
const permission='I have permission to use this imported video and approve the selected workflow policy.'
const checkbox='[...document.querySelectorAll("label")].find(l=>'+visible('l')+'&&l.textContent.trim()==='+JSON.stringify(permission)+')?.querySelector("input[type=checkbox]")'
const button=name=>text('button',name)
const ui=(expr,label,ms)=>until(()=>ev(expr),label,ms)
async function click(expr,label){
  await ui(enabled(expr),label)
  await ev('('+expr+').click()')
}
async function setField(label,value,event='input'){
  const expr=field(label)
  await ui(enabled(expr),'enabled '+label)
  await ev('(()=>{const e='+expr+';e.value='+JSON.stringify(value)+';e.dispatchEvent(new Event('+JSON.stringify(event)+',{bubbles:true}))})()')
}
async function approve(){
  await ui(enabled(checkbox),'permission available')
  if(!await ev('('+checkbox+').checked'))await click(checkbox,'explicit permission')
  await ui('('+checkbox+').checked','permission confirmed')
}
async function confirmSubmit(label,accept=true){
  const expr=button(label)
  await ui(enabled(expr),label)
  assert.equal(dialog,null)
  const expected={accept,seen:0,handled:null}
  dialog=expected
  try{
    await ev('('+expr+').click()')
    assert.equal(expected.seen,1,'Exactly one native source confirmation required')
    await expected.handled
    assert.equal(expected.error,undefined)
  }finally{dialog=null}
}
async function launchBrowser(){
  browser=spawn(chrome,['--headless=new','--disable-background-networking','--disable-component-update',
    '--disable-sync','--disable-default-apps','--no-first-run','--no-default-browser-check',
    '--disable-extensions','--no-proxy-server','--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1',
    '--window-size=1200,900','--remote-debugging-port=0','--user-data-dir='+profile,'about:blank'],
    {windowsHide:true,stdio:['ignore','ignore','pipe']})
  browser.on('error',e=>{browserLog+='\n'+e.message})
  browser.stderr.on('data',b=>{browserLog=(browserLog+b).slice(-4000)})
  const port=await until(async()=>(await readFile(join(profile,'DevToolsActivePort'),'utf8')).split(/\r?\n/)[0],'CDP port')
  const tabs=await(await fetch('http://127.0.0.1:'+port+'/json/list',{signal:AbortSignal.timeout(3000)})).json()
  const tab=tabs.find(x=>x.type==='page')
  assert(tab?.webSocketDebuggerUrl)
  ws=new WebSocket(tab.webSocketDebuggerUrl)
  await until(()=>ws.readyState===WebSocket.OPEN,'CDP connection')
  ws.addEventListener('message',event=>{
    const d=JSON.parse(event.data)
    if(d.id&&pending.has(d.id)){
      const p=pending.get(d.id);pending.delete(d.id);clearTimeout(p.timer)
      if(d.error)p.reject(new Error(JSON.stringify(d.error)));else p.resolve(d.result)
    }
    if(d.method==='Runtime.exceptionThrown')errors.push(d.params.exceptionDetails.exception?.description||d.params.exceptionDetails.text)
    if(d.method==='Page.javascriptDialogOpening'){
      const expected=dialog
      const match=expected&&expected.seen===0&&d.params.type==='confirm'&&
        d.params.message.startsWith('Verify this authorized imported video in the existing local library?')
      if(expected){expected.seen++;if(!match)expected.error=d.params.message}
      if(!match)errors.push('Unexpected dialog: '+d.params.message)
      const handled=cdp('Page.handleJavaScriptDialog',{accept:!!match&&expected.accept})
      if(expected)expected.handled=handled
      void handled.catch(e=>errors.push(e.message))
    }
    if(d.method==='Fetch.requestPaused'){
      const {requestId,request}=d.params
      const url=new URL(request.url),local=url.origin===address
      if(!local)external.push(url.origin)
      if(local&&request.method==='POST'&&url.pathname==='/api/v1/workflows'){
        posts.push({headers:Object.fromEntries(Object.entries(request.headers).map(([k,v])=>[k.toLowerCase(),v])),body:request.postData})
      }
      // Never mock or modify a Core request/response.
      void cdp(local?'Fetch.continueRequest':'Fetch.failRequest',
        local?{requestId}:{requestId,errorReason:'BlockedByClient'}).catch(e=>errors.push(e.message))
    }
  })
  await cdp('Runtime.enable');await cdp('Page.enable')
  await cdp('Fetch.enable',{patterns:[{urlPattern:'http://*',requestStage:'Request'},{urlPattern:'https://*',requestStage:'Request'}]})
}
async function openWorkflows(){
  await cdp('Page.navigate',{url:address})
  await ui(visible('document.querySelector(".connection.online")'),'Core online')
  await click(text('.lang button','EN'),'English')
  await click(text('nav button','Channels'),'Channels')
  await ui(visible(field('Registered channel')),'actual workflow panel')
}
const sourceID='manual-revision-recovery'
const title='Synthetic revision recovery'
async function configure(channel,asset){
  await setField('Registered channel',channel.slug,'change')
  await setField('Stable source ID',sourceID)
  await setField('Source title',title)
  await setField('Started (local time)','2026-01-01T12:00')
  await setField('Ended (local time)','2026-01-01T12:01')
  await setField('Source type','local','change')
  await ui('Array.from(('+field('Imported video')+')?.options||[]).some(o=>o.value==='+JSON.stringify(asset.id)+')','imported asset option')
  await setField('Imported video',asset.id,'change')
}
async function loadAndApply(revision){
  await click(button('Load saved profile'),'load saved revision')
  await ui('document.body.innerText.includes('+JSON.stringify('Saved revision: '+revision)+' )','current revision visible')
  await click(button('Apply saved profile'),'apply exact saved profile')
  await ui('document.body.innerText.includes('+JSON.stringify('Applied revision: '+revision)+')','applied revision visible')
  assert.equal(await ev('('+checkbox+').checked'),false,'Applying a profile must clear authorization')
}
function exactPost(index,revision,asset){
  const post=posts[index]
  assert(post?.body,'UI request was not captured')
  assert.equal(post.headers['x-vod-data-id'],health.data_id)
  assert.equal(post.headers['x-vod-instance-id'],health.instance_id)
  const p=JSON.parse(post.body)
  assert.equal(p.profile_revision,revision)
  assert.equal(p.local_asset_id,asset.id)
  assert.equal(p.source_id,sourceID)
  assert.equal(p.source_title,title)
  assert.equal(p.authorized,true)
  assert.equal(p.url,'')
  assert.equal(p.hls,false)
  assert(!p.candidate_id&&!p.candidate_revision&&!p.stream_broadcaster_id&&!p.account_id,'Manual fallback cannot imply signed/provider authority')
  return p
}
async function browserPost(payload,headers,status){
  // Direct same-origin replay of the *captured* UI body after reopening,
  // not another simulated UI action or a mocked server response.
  const result=await ev('(async()=>{const r=await fetch("/api/v1/workflows",{method:"POST",credentials:"same-origin",cache:"no-store",headers:'+JSON.stringify({'Content-Type':'application/json',...headers})+',body:'+JSON.stringify(JSON.stringify(payload))+',signal:AbortSignal.timeout(8000)});const body=await r.text();return {status:r.status,body}})()')
  assert.equal(result.status,status,result.body)
  return status===200?JSON.parse(result.body):null
}

try{
  const fixture=join(run,'candidate-manual.mp4')
  const ff=spawnSync(ffmpeg,['-hide_banner','-nostdin','-loglevel','error','-n','-f','lavfi','-i',
    'color=c=blue:size=160x90:rate=30','-t','1','-c:v','libx264','-threads:v','1',
    '-pix_fmt','yuv420p','-an','-fs','1048576',fixture],{windowsHide:true,encoding:'utf8',timeout:15000})
  assert.equal(ff.status,0,ff.stderr||ff.error?.message)
  const bytes=await readFile(fixture)
  assert(bytes.length>0&&bytes.length<1024*1024)
  await startCore()
  const firstScope=scope()
  const asset=await api('/assets',{method:'POST',body:bytes,raw:true,status:201,
    headers:{'Content-Type':'application/octet-stream','X-Filename':'candidate-manual.mp4'}})
  assert.equal(asset.sha256,sha(bytes));assert.equal(asset.bytes,bytes.length)
  const channel=await api('/channels',{method:'POST',status:201,body:{platform:'kick',slug:'revision_fixture'}})
  assert(!channel.broadcaster_id,'Fallback channel must remain unsigned')
  const profilePath='/channels/'+channel.id+'/profile'
  const initial=await api(profilePath,{method:'PUT',body:{mode:'archive',revision:0,archive_copy:true}})
  assert.equal(initial.revision,1);assert.equal(initial.archive_copy,true)
  assert.deepEqual(await jobs(),[]);assert.deepEqual(await workflows(),[])
  await launchBrowser()
  await openWorkflows()
  await configure(channel,asset)
  await loadAndApply(initial.revision)
  await approve()
  // Independent real Core update; old applied UI snapshot is intentionally
  // retained until explicit refresh. Its old physical-copy policy is unsafe.
  const newer=await api(profilePath,{method:'PUT',body:{mode:'archive',revision:initial.revision}})
  assert.equal(newer.revision,initial.revision+1);assert(!newer.archive_copy)
  assert(await ev('document.body.innerText.includes("Applied revision: 1")'))
  const create='Create VOD workflow'
  await confirmSubmit(create,false)
  assert.equal(posts.length,0,'Denied confirmation sent a request')
  await confirmSubmit(create)
  await ui('document.body.innerText.includes("Conflict: Core instance/data identity")','stale applied policy rejected by real Core')
  assert.equal(posts.length,1)
  const stale=exactPost(0,initial.revision,asset)
  assert.equal(stale.archive_copy,true)
  assert.deepEqual(await jobs(),[]);assert.deepEqual(await workflows(),[])
  assert.equal(await ev('('+checkbox+').checked'),false,'Conflict did not clear authorization')
  await loadAndApply(newer.revision)
  assert(!await ev(enabled(button(create))),'Fresh policy was authorized implicitly')
  await approve();await confirmSubmit(create)
  await until(()=>posts.length===2,'fresh UI submit')
  const submitted=exactPost(1,newer.revision,asset)
  assert(!submitted.archive_copy)
  assert.equal(submitted.channel,channel.slug)
  const completed=await until(async()=>{
    const all=await workflows()
    return all.length===1&&all[0].download_state==='succeeded'?all[0]:false
  },'one verified local workflow',25000)
  assert.equal(completed.channel_id,channel.id);assert.equal(completed.spec.local_asset_id,asset.id)
  assert.equal(completed.spec.profile_revision,newer.revision)
  assert(!completed.archive_job_id&&!completed.upload_job_id&&!completed.spec.archive_copy)
  const verified=await api('/jobs/'+completed.download_job_id)
  assert.equal(verified.kind,'media_verify_import');assert.equal(verified.state,'succeeded')
  assert.equal(verified.result.asset.sha256,asset.sha256)
  assert.equal(verified.result.asset.id,asset.id)
  assert.equal(verified.result.local_import,true)
  assert.equal((await jobs()).length,1)
  const row='[...document.querySelectorAll("article.job-row")].some(r=>'+visible('r')+'&&r.innerText.includes('+JSON.stringify(sourceID)+')&&r.innerText.includes("Local verification: succeeded")&&r.innerText.includes('+JSON.stringify('Saved profile revision: '+newer.revision)+'))'
  await ui(row,'durable workflow receipt visible')
  console.log('PASS stale applied revision rejected without job; fresh explicit authorization created one exact local verification')

  await cdp('Page.navigate',{url:'about:blank'})
  await stop(core,true)
  assert.equal(core.exitCode,0,'Core shutdown failed')
  await startCore()
  assert.equal(health.data_id,firstScope['X-VOD-Data-ID'])
  assert.notEqual(health.instance_id,firstScope['X-VOD-Instance-ID'])
  await openWorkflows()
  await ui(row,'reopened workflow receipt')
  await configure(channel,asset)
  await loadAndApply(newer.revision)
  await approve()
  await confirmSubmit('Submit exact source retry')
  await ui('document.body.innerText.includes("Workflow returned by Core. An exact source retry returns the original job")','exact UI replay acknowledged')
  assert.equal(posts.length,3)
  assert.deepEqual(exactPost(2,newer.revision,asset),submitted)
  const [reopened]=await workflows()
  assert.equal(reopened.id,completed.id)
  assert.equal(reopened.download_job_id,completed.download_job_id)
  assert.equal((await jobs()).length,1)
  assert.deepEqual((await api('/jobs/'+verified.id)).result,verified.result)

  // Mutating current policy does not reauthorize old requests or change
  // their stored snapshot. Exact historical replay is idempotent, but an
  // old Core instance, foreign data ID or changed source spec is rejected.
  const off=await api(profilePath,{method:'PUT',body:{mode:'off',revision:newer.revision}})
  assert.equal(off.revision,newer.revision+1)
  await browserPost(submitted,firstScope,409)
  await browserPost(submitted,{...scope(),'X-VOD-Data-ID':'f'.repeat(32)},409)
  await browserPost({...submitted,source_title:'Changed source specification'},scope(),409)
  const replay=await browserPost(submitted,scope(),200)
  assert.equal(replay.id,completed.id)
  assert.equal(replay.download_job_id,completed.download_job_id)
  const finalRows=await workflows(),finalJobs=await jobs()
  assert.equal(finalRows.length,1);assert.equal(finalJobs.length,1)
  assert.equal(finalRows[0].spec.profile_revision,newer.revision)
  assert.equal(finalJobs[0].id,verified.id)
  assert.deepEqual(finalJobs[0].result,verified.result)
  assert.equal(finalJobs[0].attempts,verified.attempts)
  assert.deepEqual(await readFile(join(data,'media',asset.id+'.mp4')),bytes)
  const response=await fetch(address+'/api/v1/assets/'+asset.id+'/content',{headers:scope(),signal:AbortSignal.timeout(5000)})
  assert.equal(response.status,200)
  assert.equal(sha(Buffer.from(await response.arrayBuffer())),asset.sha256)
  assert(!existsSync(join(data,'media','channel-archives',channel.id)))
  assert.deepEqual(external,[]);assert.deepEqual(errors,[])
  console.log('PASS restarted Core, exact scoped UI retry and historical replay; stale instance/foreign data/changed spec rejected, one workflow/job/attempt and original SHA '+asset.sha256)
  console.log('LIMIT: manual imported-media fallback only; no signed candidate positive-path or provider evidence')
}catch(e){
  console.error(e)
  console.error('Core logs:',coreLog,'Browser logs:',browserLog,'Browser errors:',errors,external)
  process.exitCode=1
}finally{
  if(ws?.readyState===WebSocket.OPEN){try{await cdp('Browser.close')}catch{}ws.close()}
  for(const p of pending.values()){clearTimeout(p.timer);p.reject(new Error('Fixture closing'))}
  pending.clear()
  try{await stop(browser)}catch(e){console.error(e);process.exitCode=1}
  try{await stop(core,true)}catch(e){console.error(e);process.exitCode=1}
  const exited=p=>!p||p.exitCode!==null||p.signalCode!==null
  if(resolve(run).startsWith(work+sep)&&exited(browser)&&exited(core)){
    try{await rm(run,{recursive:true,force:true,maxRetries:4,retryDelay:250})}
    catch(e){console.error('Fixture cleanup:',e.message);process.exitCode=1}
  }
}
