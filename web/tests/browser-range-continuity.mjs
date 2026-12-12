// Focused production-bundle test. Only local generated media, isolated Core
// and a single Chrome/Edge instance. Build Core and web into the work folder.
import { spawn, spawnSync } from 'node:child_process'
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { existsSync } from 'node:fs'
import { join, resolve, sep } from 'node:path'
import { fileURLToPath } from 'node:url'
import { randomUUID } from 'node:crypto'
import { setTimeout as sleep } from 'node:timers/promises'
import assert from 'node:assert/strict'
import { localCoreListen, localMutationHeaders } from './local-core-fixture.mjs'

const root=resolve(fileURLToPath(new URL('../../',import.meta.url)))
const work=resolve(process.env.STUDIO_RANGE_WORK||join(root,'.cache','web-range-continuity'))
const corePath=process.env.STUDIO_RANGE_CORE||join(work,'core.exe')
const webDir=process.env.STUDIO_RANGE_WEB||join(work,'dist')
const chromePath=process.env.STUDIO_SMOKE_BROWSER||['C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe','C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe'].find(existsSync)
assert(existsSync(corePath)&&existsSync(join(webDir,'index.html'))&&chromePath,'Build isolated Core and web; Chrome/Edge required')
await mkdir(work,{recursive:true})
const run=await mkdtemp(join(work,'run-'))
let core,browser,ws,coreLogs='',browserLogs='',seq=0
const pending=new Map(),runtimeErrors=[]
async function until(fn,label,ms=20000){
 const deadline=Date.now()+ms;let last
 while(Date.now()<deadline){try{const v=await fn();if(v)return v}catch(e){last=e}await sleep(100)}
 throw new Error('Timed out: '+label+(last?'\n'+last.message:''))
}
async function stop(child,graceful=false){if(!child||child.exitCode!==null||child.signalCode!==null)return;if(graceful)child.stdin?.end();else child.kill();try{await until(()=>child.exitCode!==null||child.signalCode!==null,'child exit',12000)}catch{child.kill()}}
function command(method,params={}){return new Promise((resolve,reject)=>{const id=++seq,timer=setTimeout(()=>{pending.delete(id);reject(new Error('CDP timeout '+method))},10000);pending.set(id,{resolve,reject,timer});ws.send(JSON.stringify({id,method,params}))})}
async function evalPage(expression){const r=await command('Runtime.evaluate',{expression,awaitPromise:true,returnByValue:true,userGesture:true});if(r.exceptionDetails)throw new Error(r.exceptionDetails.exception?.description||r.exceptionDetails.text);return r.result.value}
const ui=(expr,label,ms)=>until(()=>evalPage(expr),label,ms)
const click=async (expr,label)=>{await ui(`!!(${expr})&&!(${expr}).disabled`,label);await evalPage(`(${expr}).click()`)}
const active="document.querySelector('[data-testid=proxy-range-video]')"
const standby="document.querySelector('[data-testid=proxy-range-preload]')"
const opt="document.querySelector('[data-testid=proxy-range-continuous]')"
const first="document.querySelector('[data-testid=proxy-range-play]')"
const position="Number(document.querySelector('[data-testid=proxy-range-position]')?.dataset.sourceMs)"
const status="document.querySelector('[data-testid=proxy-range-continuity]')?.textContent"
const starts=n=>`${active}?.dataset.rangeStart==='${n}'`
const ready=async()=>ui(`${standby}?.readyState>=3&&${status}?.includes('Next range prepared')`,'one prepared next range',25000)
const openFirst=async()=>{await click(first,'open first range');await ui(`${starts(0)}&&${active}.readyState>=1`,'first range metadata',25000)}
const seek=async s=>{await evalPage(`${active}.currentTime=${s}`);await ui(`!${active}.seeking&&Math.abs(${active}.currentTime-${s})<.1`,'native seek complete')}
const play=async()=>evalPage(`(async()=>{const v=${active};v.muted=true;await v.play();return true})()`)
const assertFirst=async()=>assert(await evalPage(starts(0)),'unexpected advance from first range')
try{
 const fixture=join(run,'range-continuity.mp4')
 const ff=spawnSync('ffmpeg',['-hide_banner','-nostdin','-loglevel','error','-n','-f','lavfi','-i','color=c=blue:size=160x90:rate=30','-f','lavfi','-i','sine=frequency=440:sample_rate=48000','-t','181','-c:v','libx264','-threads:v','2','-pix_fmt','yuv420p','-c:a','aac','-b:a','48k',fixture],{windowsHide:true,encoding:'utf8',timeout:30000})
 assert.equal(ff.status,0,ff.stderr||ff.error?.message)
 const instance=randomUUID()
 core=spawn(corePath,['--listen',await localCoreListen(),'--data-dir',join(run,'data'),'--web-dir',webDir,'--mode','pc','--admin-auth-legacy-local','--reserve-mib','0','--max-import-mib','16','--shutdown-stdin','--instance-id',instance],{windowsHide:true,stdio:['pipe','pipe','pipe']})
 core.stderr.on('data',x=>{coreLogs=(coreLogs+x).slice(-24000)});core.stdout.on('data',x=>{coreLogs=(coreLogs+x).slice(-24000)})
 const address=await until(()=>coreLogs.match(/http:\/\/127\.0\.0\.1:\d+/)?.[0],'core address')
 const base=address+'/api/v1'
 const json=async(path,init)=>{const response=await fetch(base+path,{...init,headers:{...localMutationHeaders(address,init?.method),...init?.headers}});const value=await response.json();assert(response.ok,JSON.stringify(value));return value}
 const health=await until(()=>json('/health'),'core health')
 assert.equal(health.instance_id,instance);assert.equal(health.capabilities.proxy_range_plan.available,true)
 const fence={'X-VOD-Data-ID':health.data_id,'X-VOD-Instance-ID':instance}
 const source=await json('/assets',{method:'POST',headers:{'Content-Type':'application/octet-stream','X-Filename':'range-continuity.mp4',...fence},body:await readFile(fixture)})
 const request={asset_id:source.id,height:360,start_ms:0,end_ms:181000}
 const plan=()=>json('/proxies/plan',{method:'POST',headers:{'Content-Type':'application/json',...fence},body:JSON.stringify(request)})
 const initial=await plan();assert.equal(initial.segments.length,4);assert(initial.segments.every(s=>s.state==='missing'))
 const jobs=[]
 // The third segment is deliberately absent; a later ready segment must
 // never be auto-selected across this gap.
 for(const s of initial.segments.filter(s=>s.start_ms!==120000)){
  const j=await json('/jobs',{method:'POST',headers:{'Content-Type':'application/json',...fence},body:JSON.stringify({kind:'media_proxy',idempotency_key:s.job_key,payload:s.payload})})
  jobs.push(await until(async()=>{const job=await json('/jobs/'+j.id);if(['failed','needs_review','canceled','waiting_space'].includes(job.state))throw new Error(JSON.stringify(job));return job.state==='succeeded'?job:false},'range proxy generation '+s.start_ms,60000))
 }
 const verified=await plan();assert(!verified.window_complete);assert(verified.covered_ms>120000);assert(verified.segments.slice(0,2).every(s=>s.state==='ready'&&s.playback_start_ms===0&&s.playback_end_ms===60000),JSON.stringify(verified.segments));assert.equal(verified.segments[2].state,'missing');assert.equal(verified.segments[3].state,'ready')
 console.log('PASS real 181s source, two exact adjacent 60s proxies, missing third and ready fourth')
 const profile=join(run,'chrome')
 browser=spawn(chromePath,['--headless=new','--disable-background-networking','--disable-component-update','--disable-sync','--no-first-run','--no-default-browser-check','--disable-extensions','--window-size=1440,1000','--remote-debugging-port=0','--user-data-dir='+profile,'about:blank'],{windowsHide:true,stdio:['ignore','ignore','pipe']})
 browser.stderr.on('data',x=>{browserLogs=(browserLogs+x).slice(-12000)})
 const port=await until(async()=>(await readFile(join(profile,'DevToolsActivePort'),'utf8')).split(/\r?\n/)[0],'DevTools port')
 const tabs=await (await fetch('http://127.0.0.1:'+port+'/json/list')).json();const tab=tabs.find(x=>x.type==='page');assert(tab?.webSocketDebuggerUrl)
 ws=new WebSocket(tab.webSocketDebuggerUrl);await new Promise((resolve,reject)=>{ws.addEventListener('open',resolve,{once:true});ws.addEventListener('error',reject,{once:true})})
 ws.addEventListener('message',event=>{const d=JSON.parse(event.data);if(d.id&&pending.has(d.id)){const p=pending.get(d.id);pending.delete(d.id);clearTimeout(p.timer);if(d.error)p.reject(new Error(JSON.stringify(d.error)));else p.resolve(d.result)}if(d.method==='Runtime.exceptionThrown')runtimeErrors.push(d.params.exceptionDetails.exception?.description||d.params.exceptionDetails.text)})
 await command('Runtime.enable');await command('Page.enable');await command('Page.navigate',{url:address})
 await ui("document.body?.innerText.includes('Çekirdek bağlı')",'Svelte online')
 await click("[...document.querySelectorAll('button')].find(b=>b.textContent.trim()==='EN')",'English locale')
 await click("[...document.querySelectorAll('button.asset-select')].find(b=>b.querySelector('strong')?.textContent==='range-continuity.mp4')",'original source selected')
 await ui("!!document.querySelector('.range-panel')&&!document.querySelector('[data-testid=proxy-range-plan]').disabled",'range panel ready')
 await evalPage("document.querySelector('.range-panel').open=true")
 await evalPage("(()=>{const x=document.querySelector('[data-testid=proxy-range-window]');x.value='181';x.dispatchEvent(new Event('input',{bubbles:true}))})()")
 await click("document.querySelector('[data-testid=proxy-range-plan]')",'inspect range plan')
 await ui("document.querySelectorAll('[data-testid=proxy-range-play]').length===3&&document.querySelectorAll('[data-testid=proxy-range-create]').length===1",'three browser verified ranges and one missing gap')
 await openFirst()
 assert(await evalPage(`!${opt}.checked&&!${standby}`),'continuous playback must be opt-in')
 await seek(59);await play();await ui(`${active}.paused&&${position}===60000`,'opt-out stops at boundary');await assertFirst()
 console.log('PASS default opt-out, original source cursor stops at 60000ms')
 await openFirst();await click(opt,'enable adjacent playback');await ready()
 assert.equal(await evalPage("document.querySelectorAll('[data-testid=proxy-range-preload]').length"),1)
 await seek(60);await ui(`${active}.paused&&!${standby}`,'manual seek-to-end stops and drops standby');await assertFirst()
 await openFirst();await ready();await seek(58);await play();await evalPage(`${active}.pause()`);await sleep(1100);await assertFirst()
 assert(await evalPage(`${active}.paused`),'manual pause was overridden')
 await evalPage(`window.__rangePrepared=${standby}`)
 await seek(59);await play()
 await ui(`${starts(60000)}&&!${active}.paused&&${position}>=60000`,'actual automatic sequential playback',15000)
 assert(await evalPage(`${active}===window.__rangePrepared`),'next element was recreated instead of promoting prepared element')
 const url=new URL(await evalPage(`${active}.currentSrc`));assert.equal(url.searchParams.get('data_id'),health.data_id);assert.equal(url.searchParams.get('instance_id'),instance);assert.equal(url.searchParams.get('sha256'),verified.segments[1].asset.sha256);assert.equal(url.searchParams.get('bytes'),String(verified.segments[1].asset.bytes))
 console.log('PASS native pause/seek interruption, one prepared element promoted, exact media identity fence, source-time mapping')
 await evalPage(`${active}.pause()`);await seek(59);await play();await ui(`${active}.paused&&${position}===120000`,'missing adjacent segment stops');assert(await evalPage(starts(60000)));assert(await evalPage(`!${standby}`))
 console.log('PASS no jump over missing range to a later ready proxy')
 // A fully buffered standby still needs a fresh data/instance fence at the
 // handoff. Simulate a Core rejection of that exact metadata request.
 await openFirst();await ready()
 await evalPage(`(()=>{window.__rangeOriginalFetch=window.fetch;const original=window.fetch.bind(window),path='/api/v1/assets/${verified.segments[1].asset.id}';window.fetch=(...args)=>String(args[0])===path?Promise.resolve(Response.json({error:'Core instance changed'},{status:409})):original(...args)})()`)
 await seek(59);await play();await ui(`${active}.paused&&${status}?.includes('Adjacent range verification failed')`,'boundary identity rejection');await assertFirst();assert(await evalPage(`!${standby}`))
 await evalPage('window.fetch=window.__rangeOriginalFetch')
 console.log('PASS buffered next proxy cannot bypass rejected boundary instance/data check')
 // A user can cancel a transition while the boundary recheck is pending.
 await openFirst();await ready()
 await evalPage(`(()=>{window.__rangeOriginalFetch=window.fetch;const original=window.fetch.bind(window),path='/api/v1/assets/${verified.segments[1].asset.id}';window.__boundaryHeld=false;window.fetch=async(...args)=>{const r=await original(...args);if(String(args[0])===path){window.__boundaryHeld=true;await new Promise(resolve=>window.__boundaryRelease=resolve)}return r}})()`)
 await seek(59);await play();await ui('window.__boundaryHeld===true','pending handoff recheck');await click("document.querySelector('[data-testid=proxy-range-cancel-transition]')",'cancel pending handoff')
 await evalPage('window.__boundaryRelease();window.fetch=window.__rangeOriginalFetch');await sleep(400);await assertFirst();assert(await evalPage(`${active}.paused&&!${standby}`))
 console.log('PASS explicit pending transition cancellation ignores late verified response')
 // Hold the next JSON response after its actual fetch, then change the
 // selected window. Releasing the old promise must not mount stale media.
 await evalPage(`(()=>{const original=window.fetch.bind(window),path='/api/v1/assets/${verified.segments[1].asset.id}';window.__rangeHeld=false;window.__rangeRelease=null;window.fetch=async(...args)=>{const r=await original(...args);if(String(args[0])===path&&!window.__rangeHeld){window.__rangeHeld=true;await new Promise(resolve=>window.__rangeRelease=resolve)}return r}})()`)
 await openFirst();await ui('window.__rangeHeld===true','held adjacent catalog response')
 await evalPage("(()=>{const x=document.querySelector('[data-testid=proxy-range-start]');x.value='1';x.dispatchEvent(new Event('input',{bubbles:true}));window.__rangeRelease()})()")
 await ui(`!${active}&&!${standby}&&!${opt}`,'changed selection cleared both players');await sleep(400);assert(await evalPage(`!${active}&&!${standby}`),'stale preload remounted')
 assert.equal((await json('/assets/'+source.id)).sha256,source.sha256)
 assert.equal((await json('/jobs')).items.filter(j=>j.kind==='media_proxy').length,jobs.length)
 assert.deepEqual(runtimeErrors,[])
 console.log('PASS stale selection abort, no automatic jobs, original asset identity unchanged, no runtime exceptions')
}catch(e){
 console.error(e);console.error('Core logs:',coreLogs);console.error('Browser errors:',runtimeErrors.join('\n'));console.error('Browser startup:',browserLogs.slice(-2000));
 if(ws?.readyState===WebSocket.OPEN){try{console.error('Range panel:',await evalPage("document.querySelector('.range-panel')?.innerText"));const shot=await command('Page.captureScreenshot',{format:'png'});await writeFile(join(work,'failure.png'),Buffer.from(shot.data,'base64'))}catch{}}
 process.exitCode=1
}finally{
 if(ws?.readyState===WebSocket.OPEN){try{await command('Browser.close')}catch{}ws.close()}
 await stop(browser);await stop(core,true)
 if(resolve(run).startsWith(work+sep))await rm(run,{recursive:true,force:true,maxRetries:4,retryDelay:250}).catch(e=>console.warn('Fixture cleanup:',e.message))
}
