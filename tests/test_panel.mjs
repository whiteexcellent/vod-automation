/* Browser integration checks; synthetic records exist only in this test server. */
import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import vm from 'node:vm';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';

const require = createRequire(import.meta.url);
const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const panel = await fs.readFile(path.join(root, 'vod', 'panel.html'));
const token = 'test-only-admin-key-do-not-deploy';
const source = panel.toString();
const script = source.match(/<script>([\s\S]*?)<\/script>/)[1];
new vm.Script(script);

if (process.argv.includes('--logic-only')) {
  const ids = [...source.matchAll(/\bid="([^"]+)"/g)].map(m=>m[1]);
  const dynamicIds = [...script.matchAll(/\.id='([^']+)'/g)].map(m=>m[1]);
  assert.equal(ids.length,new Set(ids).size,'All HTML IDs must be unique');
  for(const [,id] of script.matchAll(/\$\('([^']+)'\)/g))assert.ok(ids.includes(id)||dynamicIds.includes(id),'Missing HTML target: '+id);
  assert.equal(script.includes('innerHTML'),false,'Untrusted data must not enter HTML sinks');
  const requests=[];
  const storage=new Map();
  let clock=1_000_000;
  class TestDate extends Date { static now(){return clock;} }
  const marker="      document.querySelectorAll('[data-tab]')";
  assert.ok(script.includes(marker));
  const logic=script.slice(0,script.indexOf(marker))+`globalThis.PanelTest={state,object,result,stateMeta,duration,mediaUrl,localUrl,kickVodUrl,kickChannelUrl,channelConfig,channelSaveCopy,catalogView,catalogDate,waitingText,qualityLabel,capReady,queueSummary,watcherView,normalizeArtifacts,api,establishSession,ensureSession,invalidateSession};})();`;
  const sandbox={URL,Response,Intl,Date:TestDate,AbortController,setTimeout,clearTimeout,console,location:{href:'http://127.0.0.1:8787/',origin:'http://127.0.0.1:8787'},sessionStorage:{getItem:key=>storage.get(key),setItem:(key,value)=>storage.set(key,value),removeItem:key=>storage.delete(key)},fetch:async(url,options)=>{requests.push({url,options});return new Response('{"ok":true}',{status:200});}};
  vm.runInNewContext(logic,sandbox);
  const p=sandbox.PanelTest;
  assert.equal(p.object('{"a":2}').a,2);
  assert.equal(Object.keys(p.object('broken JSON')).length,0);
  assert.equal(p.result({result:'{"duration":120}'}).duration,120);
  assert.equal(p.duration(3661),'1:01:01');
  assert.equal(p.stateMeta('<script>')[0],'Bilinmeyen durum');
  assert.equal(p.mediaUrl('job123','../token.json'),null);
  assert.equal(p.mediaUrl('../job','video.mp4'),null);
  assert.equal(p.mediaUrl('job123','..'),null);
  assert.equal(p.mediaUrl('job123','short-01.mp4'),'http://127.0.0.1:8787/media/job123/short-01.mp4');
  assert.equal(p.localUrl('https://untrusted.invalid/media/file.mp4'),null);
  assert.equal(p.localUrl('javascript:alert(1)'),null);
  assert.equal(p.localUrl('/api/status'),null);
  assert.equal(p.localUrl('/media/job123/short-01.mp4'),'http://127.0.0.1:8787/media/job123/short-01.mp4');
  const canonical='https://kick.com/jantoo/videos/12345678-abcd-1234-abcd-1234567890ab';
  assert.equal(p.kickVodUrl(' '+canonical+'/ '),canonical);
  for(const invalid of [canonical+'?share=1',canonical+'#t=10',canonical.replace('https:','http:'),canonical.replace('kick.com','evil.invalid'),canonical.replace('kick.com','kick.com.evil.invalid'),canonical.replace('kick.com','user:pass@kick.com'),'https://kick.com/video/12345678-abcd-1234-abcd-1234567890ab','https://kick.com/jantoo','https://kick.com/jantoo/videos/not-a-uuid'])assert.equal(p.kickVodUrl(invalid),null,'Unsupported VOD URL must be rejected');
  assert.equal(p.kickChannelUrl(' https://kick.com/Jantoo/ '),'https://kick.com/jantoo');
  for(const invalid of ['http://kick.com/jantoo','https://kick.com/jantoo?x=1','https://kick.com/jantoo#t','https://kick.com:444/jantoo','https://user:pass@kick.com/jantoo','https://kick.com.evil.invalid/jantoo',canonical,'https://kick.com/'])assert.equal(p.kickChannelUrl(invalid),null,'Only a public Kick channel URL is accepted');
  assert.equal(p.channelConfig({},{}).url,'https://kick.com/jantoo');
  assert.equal(p.channelConfig({kick_vod_watch_enabled:true},{enabled:false,import_existing:false}).enabled,false);
  assert.equal(p.channelConfig({kick_vod_watch:{import_existing:false}},{}).import_existing,false);
  assert.equal(p.channelSaveCopy(true).button,'Kaydet ve tara');assert.match(p.channelSaveCopy(true).success,/Tarama isteği alındı/);
  assert.equal(p.channelSaveCopy(false).button,'Kaydet');assert.match(p.channelSaveCopy(false).success,/Otomatik takip kapalı.*bir kez kontrol/);assert.doesNotMatch(p.channelSaveCopy(false).success,/Tarama isteği alındı/);
  const partialCatalog=p.catalogView({items:[null,'bad',{id:'safe',title:'<img src=x onerror=alert(1)>'}],scanned_at:1_000_000,truncated:true,limit:200});
  assert.equal(partialCatalog.count,1);assert.match(partialCatalog.description,/Silinmiş veya erişime kapalı.*liste kısmi.*200/);assert.equal(partialCatalog.items[0].title,'<img src=x onerror=alert(1)>');
  assert.notEqual(p.catalogDate({upload_date:'20261205'}),'Tarih bilinmiyor');
  assert.match(p.waitingText({wait_info:{required_bytes:20e9,free_bytes:12e9},next_at:1_000_000}),/otomatik devam.*20 GB.*12 GB.*Sonraki alan kontrolü/);
  assert.equal(p.stateMeta('waiting_space')[0],'Disk alanı bekleniyor');
  assert.match(p.qualityLabel({width:1920,height:1080,fps:'60000/1001'}),/1920 × 1080.*59,94 FPS/);
  assert.equal(p.qualityLabel({}),'Bilgi bulunmuyor');
  const disabledWatch=p.watcherView({kick_vod_watch_enabled:false,kick_vod_watch:{enabled:true,ok:true,initialized:true}});
  assert.equal(disabledWatch.label,'Kapalı');assert.equal(disabledWatch.tone,'neutral');
  const initialWatch=p.watcherView({kick_vod_watch_enabled:true,channel_slug:'jantoo',kick_vod_watch:{initialized:false,import_existing:false}});
  assert.equal(initialWatch.label,'İlk tarama bekleniyor');assert.match(initialWatch.description,/başlangıç listesine alır.*eski VOD’ları kuyruğa eklemez/);
  const activeWatch=p.watcherView({kick_vod_watch_enabled:true,kick_vod_watch:{initialized:true,ok:true,last_queued_count:2,pending_count:1}});
  assert.equal(activeWatch.label,'Açık');assert.match(activeWatch.description,/Sunucu açıkken.*5 dakikada/);assert.match(activeWatch.meta,/2 yeni kayıt.*1 VOD bekliyor/);
  assert.match(activeWatch.description,/mevcut VOD’lar/);
  assert.equal(p.watcherView({}, {enabled:true,scan_running:true}).label,'Taranıyor');
  assert.equal(p.watcherView({}, {enabled:true,scan_requested:true}).label,'Tarama sırada');
  assert.match(p.watcherView({}, {enabled:true,scan_interval_seconds:120}).description,/2 dakikada/);
  const failedWatch=p.watcherView({kick_vod_watch_enabled:true,kick_vod_watch:{initialized:true,ok:false,message:'<img src=x onerror=alert(1)>'}});
  assert.equal(failedWatch.label,'Kontrol gerekli');assert.equal(failedWatch.message,'<img src=x onerror=alert(1)>');
  const runtimeWatch=p.watcherView({kick_vod_watch_enabled:true,kick_vod_watch:{initialized:true,ok:true}},{enabled:true,health:{ok:false,message:'Tarama yeniden denenecek'}});
  assert.equal(runtimeWatch.label,'Kontrol gerekli');assert.equal(runtimeWatch.message,'Tarama yeniden denenecek');
  p.state.status={capabilities:{youtube:{ready:false},ffmpeg:true}};
  assert.equal(p.capReady('youtube'),false);assert.equal(p.capReady('ffmpeg'),true);
  const artifacts=p.normalizeArtifacts({artifacts:[{name:'../token.json',url:'https://untrusted.invalid/a'}]},{id:'job123',result:{shorts:['short-01.mp4'],thumbnail:'thumbnail.jpg'}});
  assert.equal(artifacts.length,2);assert.equal(artifacts[0].kind,'short');
  assert.equal(p.normalizeArtifacts({artifacts:[{name:'thumbnail.jpg',kind:'thumbnail'}]},{id:'job123',result:{}})[0].kind,'image');
  p.state.status.queue={queued:10,running:2,retry:3,prepared:8,completed:40,blocked:3,failed:2};
  p.state.jobs=[{state:'prepared'}];
  assert.equal(p.queueSummary().total,68);assert.equal(p.queueSummary().active,15);assert.equal(p.queueSummary().ready,8);assert.equal(p.queueSummary().attention,5);assert.equal(p.queueSummary().overall,true);p.state.status.queue.waiting_space=4;assert.equal(p.queueSummary().total,72);assert.equal(p.queueSummary().attention,9);assert.equal(p.queueSummary().waiting,4);assert.equal(p.queueSummary().active,15);
  await p.establishSession(token);
  assert.equal(requests[0].url,'/api/session');
  assert.equal(requests[0].options.headers.Authorization,'Bearer '+token);
  assert.equal(requests[0].options.credentials,'same-origin');
  assert.equal(storage.get('vod_studio_admin_token'),token);
  assert.equal(p.state.sessionRenewAt,clock+7*60*60*1000);
  clock+=15_000;await p.ensureSession();assert.equal(requests.length,1,'Normal polls must not reissue the media cookie');
  clock=p.state.sessionRenewAt;await p.ensureSession();assert.equal(requests.length,2,'Seven-hour deadline must renew the media cookie');
  clock+=15_000;await p.ensureSession();assert.equal(requests.length,2,'A renewed session must not renew again on the next poll');
  await p.api('/api/jobs/job123/review',{method:'POST',body:{title:'Türkçe'}});
  assert.equal(requests.at(-1).options.body,JSON.stringify({title:'Türkçe'}));
  let renewalFailures=0;
  sandbox.fetch=async()=>{renewalFailures++;throw new TypeError('Temporary network failure');};
  clock=p.state.sessionRenewAt;await assert.rejects(()=>p.ensureSession(),/Temporary network failure/);
  clock+=15_000;await p.ensureSession();assert.equal(renewalFailures,1,'Failed renewal must not retry every poll');
  clock=p.state.sessionRetryAt;
  sandbox.fetch=async()=>{renewalFailures++;return new Response('{"error":"unauthorized"}',{status:401});};
  await assert.rejects(()=>p.ensureSession(),error=>error.status===401);
  assert.equal(p.state.token,'');assert.equal(p.state.sessionRenewAt,0);assert.equal(storage.get('vod_studio_admin_token'),undefined);
  await p.ensureSession();assert.equal(renewalFailures,2,'Rejected credentials must not create an authentication loop');
  let finishSession;
  sandbox.fetch=()=>new Promise(resolve=>{finishSession=resolve;});
  const pending=p.establishSession(token);p.invalidateSession();finishSession(new Response('{"ok":true}',{status:200}));
  assert.equal(await pending,false,'An in-flight renewal must not restore a logged-out token');assert.equal(p.state.token,'');
  sandbox.fetch=async()=>new Response('{"error":"unauthorized"}',{status:401});
  await assert.rejects(()=>p.api('/api/jobs'),error=>error.status===401);
  sandbox.fetch=async()=>new Response('<html>Not JSON</html>',{status:200});
  await assert.rejects(()=>p.api('/api/jobs'),/veri biçimi/);
  console.log(JSON.stringify({ok:true,mode:'logic-only',checks:['JavaScript syntax','HTML ID integrity','no HTML injection sink','result normalization','unknown state handling','media traversal rejection','cross-origin media rejection','strict public Kick VOD URL validation','strict channel URL validation','channel settings precedence','disabled channel save wording does not claim a scan','partial archive coverage and literal catalog data','storage waiting details and counts','running/requested scans and configured interval','source/output quality formatting','watcher disabled and baseline states','watcher active counts and error message','capability object handling','artifact and thumbnail normalization','overall queue counts','session request','bearer header','same-site credentials','seven-hour cookie renewal','no per-poll renewal','transient renewal backoff','auth rejection stops retries','logout invalidates in-flight renewal','review JSON','HTTP authorization rejection','invalid JSON rejection'],rendered_qa:'NOT RUN in logic-only mode'},null,2));
  process.exit(0);
}
const calls = [];
const png = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=', 'base64');
const now = Date.now() / 1000;
const jobs = [
  {id:'prepared123', title:'Los Santos RP · Bir gece daha', kind:'file', state:'prepared', attempts:1, created:now-900, result:{duration:23501, thumbnail:'thumbnail.jpg', media:['vod-01.mp4'], shorts:['short-01.mp4'], clips:[{start:120,end:165,label:'Polis takibi ve beklenmedik bir dönüş'}], description:'Yayın arşivi\n\n00:00 Başlangıç\n03:00 İlk olay\n08:00 Karakol', videos:[],quality:{source:{width:1920,height:1080,fps:60,video_codec:'h264',bitrate:8000000},output:{width:1920,height:1080,fps:60,video_codec:'h264',bitrate:8000000},mode:'copy',video_stream_unchanged:true,note:'Yerel dosyanın kaynak video akışı korundu.'}}},
  {id:'running123', title:'Şehrin diğer tarafı', kind:'agent', state:'running', stage:'shorts', attempts:1, created:now-300, result:null},
  {id:'waiting123',title:'Arşiv yayını · Alan bekleniyor',kind:'vod',state:'waiting_space',attempts:0,created:now-3600,next_at:now+300,error:'Disk alanı bekleniyor.',wait_info:{required_bytes:20e9,free_bytes:12e9,reserve_bytes:2e9},result:null},
  {id:'blocked123', title:'Hafta sonu · Uzun yayın', kind:'vod', state:'blocked', attempts:2, created:now-86400, error:'Yeterli disk alanı yok.', result:null},
  {id:'uploaded123', title:'Los Santos RP · Yeni görev', kind:'file', state:'uploaded', attempts:1, created:now-172800, result:JSON.stringify({duration:19000,media:['vod-01.mp4'],thumbnail:'thumbnail.jpg',shorts:[],videos:[{id:'aBcdEFghIj0',file:'vod-01.mp4'}]})},
  {id:'literal123', title:'<img src=x onerror="window.__unsafe=true">', kind:'file', state:'queued', attempts:0, created:now-500, result:null}
];
const status = {version:'test-fixture',dry_run:false,privacy:'private',channel_slug:'jantoo',capabilities:{kick_vod:{ready:true,detail:'Public Kick VOD URL'},kick:{ready:false,detail:'Resmî API yapılandırması'},obs:false,youtube:true,ai:{ready:true,detail:'Bu bilgi test sunucusuna aittir.'},ffmpeg:true,ffprobe:true},disk:{free_gb:75.4},warnings:[]};
status.kick_vod_watch_enabled=true;
status.kick_vod_watch={enabled:true,channel:'jantoo',initialized:false,ok:null,state:'pending'};
const olderCounts={queued:4,running:0,retry:1,prepared:2,uploaded:5,processing:1,completed:30,blocked:2,failed:1};
const streams=[{title:'Los Santos RP · Bir gece daha',channel:'test-channel',started:now-24500,ended:now-999}];
let lastReview = null;
let queuedUploads = 0;
let retryCount = 0;
let kickSubmissions = 0;
let channelSubmissions=0,scanRequests=0,failCatalog=false;
const channelSettings={url:'https://kick.com/jantoo',enabled:true,import_existing:true,scan_requested:false,scan_running:false,scan_interval_seconds:300,last_scan_at:null};
const channelCatalog={channel:'jantoo',url:'https://kick.com/jantoo',items:[],scanned_at:null,truncated:false,limit:200,coverage:'provider_listing',history_complete:false};
const goodVod='https://kick.com/jantoo/videos/11111111-1111-1111-1111-111111111111';
const failedVod='https://kick.com/jantoo/videos/22222222-2222-2222-2222-222222222222';
const server=http.createServer(async(req,res)=>{
  const url=new URL(req.url,'http://localhost');
  calls.push({method:req.method,url:req.url,authorization:req.headers.authorization,cookie:req.headers.cookie});
  const reply=(code,value,headers={})=>{res.writeHead(code,{'Content-Type':'application/json',...headers});res.end(JSON.stringify(value));};
  if(url.pathname==='/'){res.writeHead(200,{'Content-Type':'text/html;charset=utf-8'});res.end(panel);return;}
  if(url.pathname==='/favicon.ico'){res.writeHead(204);res.end();return;}
  if(url.pathname.startsWith('/media/')){if(!req.headers.cookie?.includes('vod_session=test-session')){reply(401,{error:'unauthorized'});return;}if(url.pathname.endsWith('.jpg')){res.writeHead(200,{'Content-Type':'image/png','Content-Length':png.length});res.end(png);return;}res.writeHead(404);res.end();return;}
  if(req.headers.authorization!=='Bearer '+token){reply(401,{error:'unauthorized'});return;}
  let body={};if(req.method==='POST'){const chunks=[];for await(const chunk of req)chunks.push(chunk);body=JSON.parse(Buffer.concat(chunks).toString()||'{}');}
  if(url.pathname==='/api/session'){reply(200,{ok:true},{'Set-Cookie':'vod_session=test-session; HttpOnly; SameSite=Strict; Path=/'});return;}
  if(url.pathname==='/api/session/logout'){reply(200,{ok:true},{'Set-Cookie':'vod_session=; HttpOnly; SameSite=Strict; Path=/; Max-Age=0'});return;}
  if(url.pathname==='/api/status'){reply(200,{...status,queue:jobs.reduce((counts,job)=>(counts[job.state]=(counts[job.state]||0)+1,counts),{...olderCounts})});return;}
  if(url.pathname==='/api/jobs'){reply(200,jobs);return;}
  if(url.pathname==='/api/streams'){reply(200,streams);return;}
  if(url.pathname==='/api/channel/vods'){if(failCatalog){reply(503,{error:'Arşiv geçici olarak alınamadı.'});return;}reply(200,channelCatalog);return;}
  if(url.pathname==='/api/channel/scan'){scanRequests++;await new Promise(resolve=>setTimeout(resolve,600));channelSettings.scan_requested=true;reply(202,{ok:true,scan_requested:true});return;}
  if(url.pathname==='/api/channel'){
    if(req.method==='POST'){channelSubmissions++;await new Promise(resolve=>setTimeout(resolve,600));if(body.url==='https://kick.com/rejectchannel'){reply(502,{error:'Kanal ayarları kaydedilemedi.'});return;}assert.deepEqual(Object.keys(body).sort(),['enabled','import_existing','url']);Object.assign(channelSettings,body,{scan_requested:body.enabled});reply(202,channelSettings);return;}
    reply(200,channelSettings);return;
  }
  if(url.pathname==='/api/kick-vod'){
    kickSubmissions++;await new Promise(resolve=>setTimeout(resolve,600));
    if(body.url===failedVod){reply(502,{error:'VOD bilgisi alınamadı. Bağlantıyı kontrol et.'});return;}
    assert.equal(body.url,goodVod);
    const id='abcdef1234567890abcdef12',created=!jobs.some(job=>job.id===id);
    if(created)jobs.unshift({id,title:'Bağlantıdan eklenen Kick VOD',kind:'kick_vod',state:'queued',attempts:0,created:Date.now()/1000,result:null});
    reply(202,{id,created});return;
  }
  const m=url.pathname.match(/^\/api\/jobs\/([^/]+)(?:\/([^/]+))?$/);
  if(m){const job=jobs.find(x=>x.id===m[1]);if(!job){reply(404,{error:'missing'});return;}
    if(m[2]==='review'){lastReview=body;job.review=body;reply(200,{ok:true});return;}
    if(m[2]==='enqueue-upload'){queuedUploads++;job.state='queued';reply(202,{ok:true});return;}
    if(m[2]==='retry'){retryCount++;job.state='queued';job.error=null;reply(202,{ok:true});return;}
    reply(200,{job,review:job.review||{},logs:[{created:now-60,message:'Kayıt hazırlandı.',level:'info'}],artifacts:job.id==='prepared123'?[{name:'vod-01.mp4',kind:'vod',size:123456789},{name:'short-01.mp4',kind:'short',size:12345678},{name:'thumbnail.jpg',kind:'thumbnail',size:33445}]:[]});return;
  }
  reply(404,{error:'missing'});
});
await new Promise(resolve=>server.listen(0,'127.0.0.1',resolve));
const origin='http://127.0.0.1:'+server.address().port;
const { chromium } = require('playwright');
const browser=await chromium.launch({headless:true,...(process.platform==='win32'?{channel:'chrome'}:{})});
const context=await browser.newContext({viewport:{width:1440,height:1000}});
const page=await context.newPage();
const errors=[];page.on('pageerror',error=>errors.push(error.message));
await fs.mkdir(path.join(root,'data'),{recursive:true});
const out=await fs.mkdtemp(path.join(root,'data','panel-qa-'));
try{
  await page.goto(origin);
  await page.getByRole('button',{name:'Yönetim anahtarıyla bağlan'}).click();
  await page.locator('#token').fill('wrong-key');
  await page.locator('#token-submit').click();
  await page.locator('#token-error').waitFor({state:'visible'});
  assert.match(await page.locator('#token-error').innerText(),/kabul edilmedi/);
  await page.locator('#token').fill(token);
  await page.locator('#token-submit').click();
  await page.locator('#stats').waitFor({state:'visible'});
  assert.equal(await page.locator('#stat-total').innerText(),'52');
  assert.equal(await page.locator('#stat-active').innerText(),'8');
  assert.equal(await page.locator('#stat-alerts').innerText(),'5');assert.match(await page.locator('#stat-alerts-note').innerText(),/1 kayıt disk alanı/);
  assert.match(await page.locator('#footer-note').innerText(),/tüm 52 kaydı.*en son 6 kayıt/);
  assert.equal(await page.locator('#connection-label').innerText(),'Studio bağlantısı açık');
  assert.equal(await page.locator('#kick-watch-badge').innerText(),'İlk tarama bekleniyor');
  assert.match(await page.locator('#kick-watch-description').innerText(),/mevcut VOD’lar/);
  assert.equal(await page.locator('#channel-url').inputValue(),'https://kick.com/jantoo');assert.equal(await page.locator('#channel-enabled').isChecked(),true);assert.equal(await page.locator('#channel-import-existing').isChecked(),true);assert.equal(await page.locator('#kick-vod-intake').evaluate(el=>el.open),false);
  assert.equal(await page.evaluate(()=>window.__unsafe),undefined,'Job title must never execute as HTML');
  assert.equal(await page.locator('.job-card').count(),6);
  const sessionCalls=()=>calls.filter(c=>c.url==='/api/session'&&c.authorization==='Bearer '+token).length;
  const initialSessions=sessionCalls();
  async function manualRefresh(){await Promise.all([page.waitForResponse(response=>response.url()===origin+'/api/status'),page.locator('#refresh').click()]);await page.waitForFunction(()=>!document.getElementById('refresh').disabled);}
  status.kick_vod_watch={enabled:true,channel:'jantoo',initialized:true,ok:true,state:'ready',last_scan_at:now,last_queued_count:1,pending_count:0};
  channelSettings.last_scan_at=now;Object.assign(channelCatalog,{scanned_at:now,truncated:true,items:[
    {id:'archive-wait',url:goodVod,title:'Arşiv yayını · Alan bekleniyor',duration:18000,timestamp:now-86400,job_id:'waiting123',job_state:'waiting_space',job_next_at:now+300,job_error:'Disk alanı bekleniyor.'},
    {id:'literal-catalog',url:'javascript:window.__unsafe=true',title:'<img src=x onerror="window.__unsafe=true">',upload_date:'20261205',job_state:null},
    {id:'archive-ready',url:failedVod,title:'Bulunan başka yayın',duration:3600,timestamp:now-1000,job_id:'prepared123',job_state:'prepared'}
  ]});
  await manualRefresh();assert.equal(await page.locator('#kick-watch-badge').innerText(),'Açık');assert.match(await page.locator('#kick-watch-description').innerText(),/Sunucu açıkken.*5 dakikada/);
  status.kick_vod_watch_enabled=false;channelSettings.enabled=false;await manualRefresh();assert.equal(await page.locator('#kick-watch-badge').innerText(),'Kapalı');
  status.kick_vod_watch_enabled=true;channelSettings.enabled=true;await manualRefresh();
  await manualRefresh();assert.equal(sessionCalls(),initialSessions,'A regular refresh must reuse the cookie');
  await page.evaluate(offset=>{const original=Date.now.bind(Date);Date.now=()=>original()+offset;},7*60*60*1000+1000);
  await manualRefresh();assert.equal(sessionCalls(),initialSessions+1,'A seven-hour-old cookie must renew');
  await manualRefresh();assert.equal(sessionCalls(),initialSessions+1,'Renewed cookie must survive subsequent polls');
  assert.equal(await page.locator('.catalog-item').count(),3);assert.match(await page.locator('#catalog-coverage').innerText(),/liste kısmi.*200/);assert.equal(await page.locator('#catalog-list a').count(),2,'Unsafe catalog links must be omitted');assert.equal(await page.evaluate(()=>window.__unsafe),undefined);
  assert.match(await page.locator('#catalog-list').innerText(),/Disk alanı bekleniyor/);
  await page.locator('#state-filter').selectOption('waiting_space');assert.equal(await page.locator('.job-card').count(),1);assert.match(await page.locator('.storage-wait').innerText(),/otomatik devam.*20 GB.*12 GB/);
  await page.locator('.job-main').click();await page.locator('#detail-content').waitFor({state:'visible'});assert.equal(await page.locator('#retry-job').isVisible(),false);assert.match(await page.locator('#detail-action-note').innerText(),/Sonraki alan kontrolü/);await page.locator('[data-close="detail-dialog"]').click();await page.locator('#state-filter').selectOption('all');
  await page.locator('#channel-url').fill(goodVod);await page.locator('#channel-save').click();assert.equal(channelSubmissions,0);assert.match(await page.locator('#channel-feedback').innerText(),/kanal bağlantısı gir/);
  await page.locator('#channel-url').fill('https://kick.com/unsavedchannel');await page.locator('#channel-enabled').uncheck();await page.locator('#channel-import-existing').uncheck();assert.equal(await page.locator('#channel-save-label').innerText(),'Kaydet');await manualRefresh();
  assert.equal(await page.locator('#channel-url').inputValue(),'https://kick.com/unsavedchannel');assert.equal(await page.locator('#channel-enabled').isChecked(),false);assert.equal(await page.locator('#channel-import-existing').isChecked(),false);assert.equal(await page.locator('#channel-scan').isDisabled(),true,'Unsaved settings must not scan an unexpected channel');
  await page.locator('#channel-url').fill('https://kick.com/rejectchannel');await page.locator('#channel-save').click();await page.waitForFunction(()=>document.getElementById('channel-feedback').textContent.includes('kaydedilemedi'));assert.equal(await page.locator('#channel-url').inputValue(),'https://kick.com/rejectchannel');assert.equal(await page.locator('#channel-unsaved').isVisible(),true);
  await page.locator('#channel-url').fill('https://kick.com/Jantoo/');await page.locator('#channel-enabled').check();await page.locator('#channel-import-existing').check();
  await page.evaluate(()=>{const form=document.getElementById('channel-form');form.dispatchEvent(new Event('submit',{cancelable:true}));form.dispatchEvent(new Event('submit',{cancelable:true}));});
  assert.equal(await page.locator('#channel-save').isDisabled(),true);await page.waitForFunction(()=>document.getElementById('channel-feedback').textContent.includes('Kanal kaydedildi'));await page.waitForFunction(()=>!document.getElementById('channel-save').disabled);
  assert.equal(channelSubmissions,2,'Duplicate channel submit events must create one POST');assert.deepEqual({url:channelSettings.url,enabled:channelSettings.enabled,import_existing:channelSettings.import_existing},{url:'https://kick.com/jantoo',enabled:true,import_existing:true});assert.equal(await page.locator('#channel-unsaved').isVisible(),false);assert.equal(await page.locator('#kick-watch-badge').innerText(),'Tarama sırada');
  channelSettings.scan_requested=false;channelSettings.scan_running=true;await manualRefresh();assert.equal(await page.locator('#kick-watch-badge').innerText(),'Taranıyor');assert.equal(await page.locator('#channel-scan').isDisabled(),true);
  channelSettings.scan_running=false;await manualRefresh();await page.evaluate(()=>{const scan=document.getElementById('channel-scan');scan.dispatchEvent(new Event('click'));scan.dispatchEvent(new Event('click'));});await page.waitForFunction(()=>document.getElementById('channel-feedback').textContent.includes('Tarama sıraya alındı'));assert.equal(scanRequests,1);await page.waitForFunction(()=>!document.getElementById('channel-save').disabled);assert.equal(await page.locator('#channel-scan').isDisabled(),true);
  channelSettings.scan_requested=false;await manualRefresh();failCatalog=true;await manualRefresh();assert.match(await page.locator('#catalog-coverage').innerText(),/Arşiv geçici olarak alınamadı/);assert.equal(await page.locator('.catalog-item').count(),3,'A transient archive failure must retain the last successful inventory');assert.equal(await page.locator('#connection-label').innerText(),'Studio bağlantısı açık');failCatalog=false;await manualRefresh();
  await page.locator('#channel-enabled').uncheck();assert.equal(await page.locator('#channel-save-label').innerText(),'Kaydet');await page.locator('#channel-save').click();await page.waitForFunction(()=>document.getElementById('channel-feedback').textContent.includes('Otomatik takip kapalı'));await page.waitForFunction(()=>!document.getElementById('channel-save').disabled);
  assert.equal(channelSettings.enabled,false);assert.equal(channelSettings.scan_requested,false);assert.equal(await page.locator('#kick-watch-badge').innerText(),'Kapalı');assert.equal(await page.locator('#channel-scan').isDisabled(),false);assert.doesNotMatch(await page.locator('#channel-feedback').innerText(),/Tarama isteği alındı/);
  await page.locator('#channel-enabled').check();assert.equal(await page.locator('#channel-save-label').innerText(),'Kaydet ve tara');await page.locator('#channel-save').click();await page.waitForFunction(()=>document.getElementById('channel-feedback').textContent.includes('Tarama isteği alındı'));await page.waitForFunction(()=>!document.getElementById('channel-save').disabled);channelSettings.scan_requested=false;await manualRefresh();
  await page.locator('#kick-vod-intake summary').click();
  await page.locator('#kick-vod-url').fill('https://example.invalid/jantoo/videos/11111111-1111-1111-1111-111111111111');
  await page.locator('#kick-vod-submit').click();
  assert.match(await page.locator('#kick-vod-feedback-text').innerText(),/geçmiş yayın bağlantısını/);
  assert.equal(kickSubmissions,0,'Unsupported hosts must be rejected before submission');
  await page.locator('#kick-vod-url').fill(failedVod);
  await page.locator('#kick-vod-submit').click();
  await page.waitForFunction(()=>document.getElementById('kick-vod-feedback-text').textContent.includes('VOD bilgisi alınamadı'));
  assert.equal(await page.locator('#kick-vod-url').inputValue(),failedVod,'A rejected URL must remain available for correction');
  await page.locator('#kick-vod-url').fill(goodVod);
  await page.evaluate(()=>{const form=document.getElementById('kick-vod-form');form.dispatchEvent(new Event('submit',{cancelable:true}));form.dispatchEvent(new Event('submit',{cancelable:true}));});
  assert.equal(await page.locator('#kick-vod-submit').isDisabled(),true,'Pending submission must disable repeated clicks');
  await page.waitForFunction(()=>document.getElementById('kick-vod-feedback-text').textContent.includes('VOD kuyruğa eklendi'));
  await page.waitForFunction(()=>document.getElementById('stat-total').textContent==='53');
  assert.equal(kickSubmissions,2,'Concurrent submit events must create one POST');
  assert.equal(await page.locator('#kick-vod-url').inputValue(),'');
  assert.equal(await page.locator('.job-card').count(),7);
  await page.locator('#kick-vod-url').fill(goodVod);await page.locator('#kick-vod-submit').click();
  await page.waitForFunction(()=>document.getElementById('kick-vod-feedback-text').textContent.includes('İkinci bir kayıt oluşturulmadı'));
  assert.equal(jobs.filter(job=>job.kind==='kick_vod').length,1);
  assert.equal(kickSubmissions,3);
  await page.screenshot({path:path.join(out,'desktop.png'),fullPage:true});
  assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth),true,'Desktop must not overflow');

  await page.locator('#search').fill('Gece');
  assert.equal(await page.locator('.job-card').count(),1);
  await page.locator('#search').fill('');
  await page.locator('#state-filter').selectOption('attention');
  assert.equal(await page.locator('.job-card').count(),2);
  await page.locator('#state-filter').selectOption('all');

  await page.locator('[data-tab="shorts"]').click();
  assert.equal(await page.locator('.job-card').count(),1);
  await page.locator('.job-main').click();
  await page.locator('#detail-content').waitFor({state:'visible'});
  assert.match(await page.locator('#artifact-select').innerText(),/Kapak · thumbnail.jpg/);
  assert.match(await page.locator('#quality-section').innerText(),/Kaynak.*1920 × 1080.*60 FPS/s);
  assert.match(await page.locator('#quality-section').innerText(),/Görüntü yeniden kodlanmadı/);
  assert.equal(await page.locator('input[name="approved-short"]').count(),1);
  await page.locator('#review-title').fill('İncelenmiş yayın başlığı');
  await page.locator('input[name="approved-short"]').check();
  assert.equal(await page.locator('#upload-job').isDisabled(),true,'Dirty metadata must not enqueue upload');
  await page.locator('#save-review').click();
  await page.waitForFunction(()=>document.getElementById('detail-message-text').textContent.includes('kaydedildi'));
  assert.deepEqual(lastReview.approved_shorts,['short-01.mp4']);
  assert.equal(lastReview.title,'İncelenmiş yayın başlığı');
  await page.locator('#upload-job').click();
  await page.locator('#confirm-dialog').waitFor({state:'visible'});
  assert.match(await page.locator('#confirm-text').innerText(),/gizli/);
  assert.equal(queuedUploads,0,'Confirmation must precede enqueue');
  await page.locator('#confirm-upload').click();
  await page.waitForFunction(()=>document.getElementById('detail-message-text').textContent.includes('yükleme kuyruğuna'));
  assert.equal(queuedUploads,1);
  await page.locator('[data-close="detail-dialog"]').click();

  await page.locator('[data-tab="queue"]').click();
  await page.getByRole('button',{name:/Hafta sonu.*Ayrıntıları aç/}).click();
  await page.locator('#retry-job').waitFor({state:'visible'});
  await page.locator('#retry-job').click();
  await page.waitForFunction(()=>document.getElementById('detail-message-text').textContent.includes('yeniden denemek'));
  assert.equal(retryCount,1);
  await page.locator('[data-close="detail-dialog"]').click();

  await page.locator('[data-tab="connections"]').click();
  assert.equal(await page.locator('.readiness').count(),7);
  const kickCard=page.locator('.readiness').filter({has:page.getByRole('heading',{name:'Kick yayını',exact:true})});
  assert.match(await kickCard.innerText(),/Kanal ve geliştirici uygulaması yapılandırıldığında/);
  assert.match(await kickCard.innerText(),/Resmî API yapılandırması/);
  const obsCard=page.locator('.readiness').filter({has:page.getByRole('heading',{name:'OBS / kayıt kaynağı',exact:true})});
  assert.match(await obsCard.innerText(),/İsteğe bağlı/);
  assert.match(await obsCard.innerText(),/OBS kaydı gerekmez/);
  await page.locator('[data-tab="overview"]').click();
  await page.setViewportSize({width:390,height:844});
  await page.screenshot({path:path.join(out,'mobile.png'),fullPage:true});
  assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth),true,'Mobile must not overflow');
  await page.getByRole('button',{name:/Los Santos RP · Bir gece daha.*Ayrıntıları aç/}).click();
  await page.locator('#detail-content').waitFor({state:'visible'});
  assert.equal(await page.evaluate(()=>document.getElementById('detail-dialog').scrollWidth<=document.getElementById('detail-dialog').clientWidth),true,'Mobile dialog must not overflow');
  await page.locator('[data-close="detail-dialog"]').click();

  await page.locator('#session-open').click();
  await page.locator('#logout').click();
  await page.locator('#welcome').waitFor({state:'visible'});
  assert.equal(await page.evaluate(key=>sessionStorage.getItem(key),'vod_studio_admin_token'),null);
  assert.ok(calls.some(c=>c.url.startsWith('/media/')&&c.cookie?.includes('vod_session=test-session')),'Preview must use session cookie');
  assert.ok(calls.every(c=>!c.url.includes(token)),'Admin token must never appear in request URLs');
  assert.deepEqual(errors,[],'Page JavaScript errors');
  console.log(JSON.stringify({ok:true,checks:['unauthorized login','authenticated session','overall counts and recent-list disclosure','Studio connection wording','watcher archive active and disabled copy','channel preload and optional single-VOD intake','disabled save does not promise or schedule an automatic scan','channel validation and duplicate suppression','channel mutation failure retains edits','polling preserves unsaved channel settings','scan running/requested states and duplicate suppression','archive coverage and literal titles','transient archive failure retains inventory','storage waiting count filter and automatic resume copy','seven-hour media cookie renewal','no repeated poll renewal','Kick VOD client validation','Kick VOD error retains URL','Kick VOD submission with no OBS','concurrent submit suppression','existing VOD deduplication feedback','literal untrusted titles','search and filters','thumbnail label','source/output quality information','shorts selection','metadata review','upload confirmation','retry','actionable capability status','optional OBS copy','desktop/mobile overflow','media cookie auth','logout'],screenshots:out},null,2));
}finally{
  await context.close();await browser.close();await new Promise(resolve=>server.close(resolve));
}
