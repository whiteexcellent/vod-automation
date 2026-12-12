<script lang="ts">
 import { onDestroy,untrack } from 'svelte'
 import {adminSession} from './admin-session.ts'
 import type { Asset,Job,Health } from './api'
 import { rangeRequest,rangePlanMatches,segmentPosition,nextPlayable,sameReadyRange,rangeCatalogMatches,rangeProducerMatches,rangeMediaURL,rangeJSON,validRangeScope,rangeDurationValid,RangeEpoch,RangePlaybackGate,type RangeScope,type ProxyRangePlan,type ProxyRangeSegment } from './proxy-range'
 let {lang,source,durationMS,dataId,enabled,onQueued}:{lang:'tr'|'en';source:Asset;durationMS:number;dataId:string;enabled:boolean;onQueued:(j:Job)=>void}=$props()
 const t=(en:string,tr:string)=>lang==='tr'?tr:en
 let admin=$state(adminSession.view())
 $effect(()=>adminSession.subscribe(v=>admin=v))
 const mediaReady=$derived(admin.mode==='legacy'||admin.mode==='authenticated'&&admin.mediaReady)
 let height=$state<360|540>(360),startSec=$state<number|undefined>(0),windowSec=$state<number|undefined>(120)
 type Slot={token:number;segment:ProxyRangeSegment;url:string;metadata:boolean}
 let plan=$state<ProxyRangePlan|null>(null),busy=$state(false),error=$state(''),active=$state<Slot|null>(null),standby=$state<Slot|null>(null),position=$state<number|null>(null)
 let scope=$state<RangeScope|null>(null),continuous=$state(false),continuity=$state(''),prepared=$state(false),switching=$state(false)
 const selection=new RangeEpoch(),preload=new RangeEpoch(),gate=new RangePlaybackGate()
 const elements=new Map<number,HTMLVideoElement>()
 let serial=0,alive=true
 const seconds=(ms:number)=>(ms/1000).toFixed(3).replace(/\.?0+$/,'')
 let request=$derived(rangeRequest(source,height,Math.round((startSec??NaN)*1000),Math.min(durationMS,Math.round(((startSec??NaN)+(windowSec??NaN))*1000))))
 let slots=$derived([active,standby].filter((s):s is Slot=>s!==null))
 // Parent refreshes replace the catalog object even when its identity is
 // unchanged. Depend on scalar values, not the refreshed object reference.
 let identityKey=$derived(JSON.stringify([source.id,source.sha256,source.bytes,dataId,durationMS,enabled,admin.generation,mediaReady]))
 let selectionKey=$derived(JSON.stringify([identityKey,request?.height,request?.start_ms,request?.end_ms]))
 $effect(()=>{identityKey;untrack(clear)})
 onDestroy(()=>{alive=false;selection.cancel();preload.cancel();for(const v of elements.values())release(v)})
 function release(v:HTMLVideoElement){v.pause();v.removeAttribute('src');v.load()}
 function register(v:HTMLVideoElement,token:number){elements.set(token,v);return {destroy(){elements.delete(token);release(v)}}}
 function cancelNext(){preload.reset();switching=false;if(standby){const v=elements.get(standby.token);if(v)release(v)}standby=null;prepared=false;continuity=''}
 function stopPlayers(){cancelNext();const v=active&&elements.get(active.token);gate.activate(0);active=null;position=null;if(v)release(v)}
 function clear(){selection.reset();stopPlayers();plan=null;scope=null;error='';busy=false;continuous=false}
 function current(signal:AbortSignal,key:string){return alive&&selection.current(signal)&&selectionKey===key&&enabled}
 function usable(){return !!scope&&scope.dataId===dataId&&!!plan&&!!request&&rangePlanMatches(plan,request,source)&&enabled}
 async function inspect(){
  if(!enabled||!dataId||!request||busy)return
  const r={...request},a={...source},identity=dataId,key=selectionKey,signal=selection.reset()
  stopPlayers();busy=true;error='';plan=null;scope=null
  try{
   const health=await rangeJSON<Health>('/health',null,signal)
   if(!current(signal,key))return
   const selected={dataId:health.data_id??'',instanceId:health.instance_id??''}
   if(health.status!=='ok'||selected.dataId!==identity||!validRangeScope(selected))throw new Error(t('Core identity changed. Inspect again.','Çekirdek kimliği değişti. Yeniden inceleyin.'))
   const p=await rangeJSON<ProxyRangePlan>('/proxies/plan',selected,signal,r,75000)
   if(!current(signal,key))return
   if(!rangePlanMatches(p,r,a))throw new Error(t('Range plan does not match the selected source.','Aralık planı seçili kaynakla eşleşmiyor.'))
   scope=selected;plan=p
  }catch(e){if(current(signal,key))error=e instanceof Error?e.message:String(e)}
  finally{if(current(signal,key))busy=false}
 }
 async function enqueue(s:ProxyRangeSegment){
  if(!usable()||busy||s.state!=='missing'||!s.payload||!s.job_key)return
  const signal=selection.reset(),key=selectionKey,selected={...scope!}
  busy=true;stopPlayers();error=''
  try{
   const j=await rangeJSON<Job>('/jobs',selected,signal,{kind:'media_proxy',idempotency_key:s.job_key,payload:s.payload})
   if(!current(signal,key))return
   onQueued(j);plan=null;error=t('Range queued. Inspect again after completion; no automatic retries.','Aralık kuyruğa alındı. Tamamlanınca yeniden inceleyin; otomatik tekrar yok.')
  }catch(e){if(current(signal,key))error=e instanceof Error?e.message:String(e)}
  finally{if(current(signal,key))busy=false}
 }
 async function verifiedAsset(p:ProxyRangePlan,s:ProxyRangeSegment,selected:RangeScope,signal:AbortSignal):Promise<Asset>{
  if(!s.asset||!p.segments.some(x=>sameReadyRange(x,s)))throw new Error(t('Range is no longer verified.','Aralık artık doğrulanmış değil.'))
  const path=encodeURIComponent(s.asset.id)
  const [a,j]=await Promise.all([rangeJSON<Asset>('/assets/'+path,selected,signal),rangeJSON<Job>('/jobs/'+path,selected,signal)])
  if(!rangeCatalogMatches(s,a)||!rangeProducerMatches(p,s,j))throw new Error(t('Proxy is missing or changed. Reinspect the range.','Proxy eksik veya değişmiş. Aralığı yeniden inceleyin.'))
  return a
 }
 async function verifiedSlot(p:ProxyRangePlan,s:ProxyRangeSegment,selected:RangeScope,signal:AbortSignal):Promise<Slot>{
  const a=await verifiedAsset(p,s,selected,signal)
  return {token:++serial,segment:{...s,asset:a},url:rangeMediaURL(selected,a),metadata:false}
 }
 async function play(s:ProxyRangeSegment){
  if(!mediaReady||!usable()||busy||s.state!=='ready'||!s.asset)return
  const signal=selection.reset(),key=selectionKey,selected={...scope!},p=$state.snapshot(plan!)
  stopPlayers();busy=true;error=''
  try{
   const slot=await verifiedSlot(p,$state.snapshot(s),selected,signal)
   if(!mediaReady||!current(signal,key))return
   active=slot;gate.activate(slot.token);position=null
   void prepareNext()
  }catch(e){if(current(signal,key))error=e instanceof Error?e.message:String(e)}
  finally{if(current(signal,key))busy=false}
 }
 async function prepareNext(){
  cancelNext()
  if(!mediaReady||!continuous||!active||!usable())return
  const p=$state.snapshot(plan!),selected={...scope!},token=active.token,key=selectionKey
  const next=nextPlayable(p,active.segment)
  if(!next){continuity=t('No verified adjacent range. Playback stops at the boundary.','Doğrulanmış bitişik aralık yok. Oynatma sınırda durur.');return}
  const signal=preload.reset()
  const live=()=>alive&&mediaReady&&continuous&&preload.current(signal)&&selectionKey===key&&active?.token===token&&usable()
  continuity=t('Preparing next verified range…','Sonraki doğrulanmış aralık hazırlanıyor…')
  try{
   const slot=await verifiedSlot(p,next,selected,signal)
   if(!live())return
   standby=slot
  }catch(e){if(live()){cancelNext();continuity=t('Next range could not be verified. Playback will stop; inspect again.','Sonraki aralık doğrulanamadı. Oynatma duracak; yeniden inceleyin.')+' '+(e instanceof Error?e.message:String(e))}}
 }
 function toggleContinuous(event:Event){
  continuous=(event.currentTarget as HTMLInputElement).checked
  if(continuous)void prepareNext();else cancelNext()
 }
 function mediaError(token:number,message:string){
  if(active?.token===token){stopPlayers();error=message}
  else if(standby?.token===token){cancelNext();continuity=message+' '+t('Playback will stop at the current boundary.','Oynatma mevcut sınırda durur.')}
 }
 function slotFor(token:number){return active?.token===token?active:standby?.token===token?standby:null}
 function metadata(token:number,v:HTMLVideoElement){
  const slot=slotFor(token)
  if(!slot||!usable())return
  if(!rangeDurationValid(slot.segment,v.duration)){mediaError(token,t('Proxy duration changed. Reinspect the range.','Proxy süresi değişmiş. Aralığı yeniden inceleyin.'));return}
  if(!slot.metadata){slot.metadata=true;const start=slot.segment.playback_start_ms!/1000;if(v.currentTime!==start)v.currentTime=start;if(active?.token===token)position=slot.segment.start_ms+slot.segment.playback_start_ms!}
  canPlay(token,v)
 }
 function canPlay(token:number,v:HTMLVideoElement){
  if(standby?.token!==token||!standby.metadata||!continuous||switching||!usable()||v.readyState<3||v.seeking||v.currentTime!==0)return
  prepared=true;continuity=t('Next range prepared','Sonraki aralık hazır')
 }
 function promote(token:number,v:HTMLVideoElement):boolean{
  if(!mediaReady||!continuous||!prepared||!active||active.token!==token||!standby||!usable())return false
  const next=nextPlayable(plan!,active.segment),candidate=standby,element=elements.get(candidate.token)
  if(!next||!sameReadyRange(next,candidate.segment)||!element||!candidate.metadata||!rangeDurationValid(candidate.segment,element.duration)||element.readyState<3||element.seeking||element.currentTime!==0||element.error)return false
  // Even a fully buffered next element may have outlived a Core restart or
  // offline GC. Recheck the fenced current producer and catalog once at the
  // boundary, without another full-source hash or downloading another copy.
  const key=selectionKey,p=$state.snapshot(plan!),selected={...scope!},signal=preload.reset(),nextToken=candidate.token
  switching=true;v.pause();continuity=t('Checking adjacent range…','Bitişik aralık kontrol ediliyor…')
  const live=()=>alive&&mediaReady&&continuous&&switching&&preload.current(signal)&&selectionKey===key&&active?.token===token&&standby?.token===nextToken&&usable()
  void verifiedAsset(p,next,selected,signal).then(a=>{
   if(!live())return
   if(!v.paused||v.seeking||v.currentTime*1000+.001<active!.segment.playback_end_ms!||!rangeCatalogMatches(candidate.segment,a)||element.error||element.seeking||element.currentTime!==0||element.readyState<3||!rangeDurationValid(candidate.segment,element.duration))throw new Error(t('Playback changed during transition.','Geçiş sırasında oynatma değişti.'))
   // Transfer player preferences. The next element remains keyed by its
   // token, so promotion does not recreate or fetch it again.
   element.muted=v.muted;element.volume=v.volume;element.playbackRate=v.playbackRate
   switching=false;preload.reset();standby=null;prepared=false;active=candidate;gate.activate(nextToken);position=candidate.segment.start_ms
   continuity=t('Opening adjacent verified range…','Bitişik doğrulanmış aralık açılıyor…')
   void element.play().then(()=>{if(alive&&selectionKey===key&&active?.token===nextToken&&!element.paused&&continuous)void prepareNext()}).catch(()=>{
    if(alive&&selectionKey===key&&active?.token===nextToken){cancelNext();continuity=t('Automatic playback was interrupted or blocked. Press Play to continue.','Otomatik oynatma kesildi veya engellendi. Devam etmek için Oynat’a basın.')}
   })
  }).catch(e=>{
   if(live()){cancelNext();if(v.currentTime*1000>active!.segment.playback_end_ms!)v.currentTime=active!.segment.playback_end_ms!/1000;continuity=t('Adjacent range verification failed. Playback stopped; inspect again.','Bitişik aralık doğrulanamadı. Oynatma durdu; yeniden inceleyin.')+' '+(e instanceof Error?e.message:String(e))}
  })
  return true
 }
 function interruptSwitch(){if(switching){cancelNext();continuity=t('Automatic transition canceled. Open the next range manually.','Otomatik geçiş iptal edildi. Sonraki aralığı elle açın.')}}
 function finishBoundary(token:number,v:HTMLVideoElement,event:'timeupdate'|'ended'|'seeking'|'play'){
  if(active?.token!==token||!active.metadata||!usable())return false
  const s=active.segment,local=v.currentTime*1000
  const result=gate.boundary(token,s,local,event,v.paused,v.seeking,v.ended)
  if(result==='none')return false
  if(result==='early_end'){
   v.pause();cancelNext();position=segmentPosition(s,local);continuity=t('Media ended before the verified boundary. No jump was made.','Medya doğrulanmış sınırdan önce bitti. Atlama yapılmadı.');return true
  }
  position=s.start_ms+s.playback_end_ms!
  if(result==='advance'&&promote(token,v))return true
  v.pause()
  if(local>s.playback_end_ms!)v.currentTime=s.playback_end_ms!/1000
  cancelNext()
  continuity=continuous?t('Playback stopped at the boundary. Open the next verified range manually if available.','Oynatma sınırda durdu. Varsa sonraki doğrulanmış aralığı elle açın.'):''
  return true
 }
 function timeChanged(token:number,v:HTMLVideoElement){
  if(active?.token!==token||!active.metadata||!usable())return
  if(finishBoundary(token,v,'timeupdate'))return
  const s=active.segment,local=v.currentTime*1000
  if(local<s.playback_start_ms!)return
  const mapped=segmentPosition(s,local);if(mapped!==null)position=mapped
 }
 function seeking(token:number,v:HTMLVideoElement){
  if(active?.token!==token||!active.metadata||!usable())return
  interruptSwitch()
  const s=active.segment,local=v.currentTime*1000,inside=segmentPosition(s,local)!==null
  gate.seek(token,inside)
  if(local<s.playback_start_ms!){v.currentTime=s.playback_start_ms!/1000;return}
  if(local>=s.playback_end_ms!){v.pause();if(local>s.playback_end_ms!)v.currentTime=s.playback_end_ms!/1000;position=s.start_ms+s.playback_end_ms!;cancelNext();finishBoundary(token,v,'seeking')}
  else timeChanged(token,v)
 }
 function seeked(token:number,v:HTMLVideoElement){
  if(active?.token===token&&active.metadata&&usable()){
   gate.seeked(token,segmentPosition(active.segment,v.currentTime*1000)!==null,!v.paused&&!v.ended)
   timeChanged(token,v)
  }else canPlay(token,v)
 }
 function playing(token:number,v:HTMLVideoElement){
  if(active?.token!==token||!active.metadata||!usable()){v.pause();return}
  const s=active.segment,inside=segmentPosition(s,v.currentTime*1000)!==null
  if(!inside){v.pause();finishBoundary(token,v,'play');return}
  gate.playing(token,true)
  if(continuous&&!standby&&!continuity)void prepareNext()
 }
 function onPlay(token:number,v:HTMLVideoElement){
  if(active?.token!==token||!usable()){v.pause();return}
  interruptSwitch()
  if(active.metadata&&segmentPosition(active.segment,v.currentTime*1000)===null){v.pause();finishBoundary(token,v,'play')}
 }
</script>
<details class="range-panel">
 <summary>{t('Long source proxy ranges','Uzun kaynak proxy aralıkları')}</summary>
 <p class="hint">{t('Inspect a bounded window. Verified adjacent ranges can play sequentially by choice; a brief transition gap is possible. The original timeline and source IDs never change. Generate missing ranges explicitly.','Sınırlı bir pencereyi inceleyin. İsterseniz doğrulanmış bitişik aralıklar sırayla oynatılır; geçişte kısa kesinti olabilir. Orijinal timeline ve kaynak kimlikleri değişmez. Eksik aralıkları açıkça üretin.')}</p>
 <div class="range-fields">
  <label>{t('Start (seconds)','Başlangıç (saniye)')}<input data-testid="proxy-range-start" type="number" min="0" step="0.001" bind:value={startSec} oninput={clear} disabled={busy||!enabled}/></label>
  <label>{t('Window (seconds)','Pencere (saniye)')}<input data-testid="proxy-range-window" type="number" min="1" max="600" step="1" bind:value={windowSec} oninput={clear} disabled={busy||!enabled}/></label>
  <label>{t('Height','Yükseklik')}<select bind:value={height} onchange={clear} disabled={busy||!enabled}><option value={360}>360p</option><option value={540}>540p</option></select></label>
  <button class="secondary" data-testid="proxy-range-plan" disabled={!enabled||busy||!request} onclick={inspect}>{busy?t('Working…','İşleniyor…'):t('Inspect ranges','Aralıkları incele')}</button>
 </div>
 {#if error}<p role="status" class="hint">{error}</p>{/if}
 {#if plan&&enabled}
  <p>{t('Verified coverage in this window','Bu pencerede doğrulanan kapsam')}: {seconds(plan.covered_ms)} / {seconds(plan.end_ms-plan.start_ms)} s · {plan.window_complete?t('Window complete','Pencere tam'):t('Incomplete','Eksik')} · {plan.source_complete?t('Whole source verified','Tüm kaynak doğrulandı'):t('Whole source not established','Tüm kaynak doğrulanmadı')}</p>
  <label class="continuous-choice"><input data-testid="proxy-range-continuous" type="checkbox" checked={continuous} onchange={toggleContinuous} disabled={busy||!plan.catalog_complete||!plan.source_verified}/>{t('Automatically play adjacent verified ranges','Bitişik doğrulanmış aralıkları otomatik oynat')}</label>
  {#each plan.segments as s(s.start_ms)}
   <div class="range-row"><span>{seconds(s.start_ms)} – {seconds(s.end_ms)} s · {s.state}</span>
    {#if s.state==='ready'}<button class="secondary" data-testid="proxy-range-play" disabled={busy||!mediaReady} onclick={()=>play(s)}>{t('Open range','Aralığı aç')}</button>
    {:else if s.state==='missing'&&s.payload&&s.job_key}<button class="secondary" data-testid="proxy-range-create" disabled={busy} onclick={()=>enqueue(s)}>{t('Generate range','Aralığı üret')}</button>{/if}
    {#if s.reason}<small>{s.reason}</small>{/if}
   </div>
  {/each}
  {#if !mediaReady}<p class="hint">{t('Media session unavailable. Restore media access before opening a range.','Medya oturumu kullanılamıyor. Aralık açmadan önce medya erişimini geri yükleyin.')}</p>{/if}
  {#each mediaReady?slots:[] as slot(slot.token)}
   {@const visible=active?.token===slot.token}
    <!-- svelte-ignore a11y_media_has_caption -->
    <video data-testid={visible?'proxy-range-video':'proxy-range-preload'} data-range-start={slot.segment.start_ms} data-range-end={slot.segment.end_ms} class:standby={!visible} aria-hidden={!visible} use:register={slot.token} src={slot.url} controls={visible} preload={visible?'metadata':'auto'} onloadedmetadata={e=>metadata(slot.token,e.currentTarget)} ondurationchange={e=>{if(slot.metadata)metadata(slot.token,e.currentTarget)}} oncanplay={e=>canPlay(slot.token,e.currentTarget)} ontimeupdate={e=>timeChanged(slot.token,e.currentTarget)} onseeking={e=>seeking(slot.token,e.currentTarget)} onseeked={e=>seeked(slot.token,e.currentTarget)} onplay={e=>onPlay(slot.token,e.currentTarget)} onplaying={e=>playing(slot.token,e.currentTarget)} onpause={e=>gate.pause(slot.token,e.currentTarget.ended)} onended={e=>finishBoundary(slot.token,e.currentTarget,'ended')} onerror={()=>mediaError(slot.token,t('Proxy playback unavailable. Reinspect the range.','Proxy oynatılamıyor. Aralığı yeniden inceleyin.'))}></video>
  {/each}
  {#if active}
   {@const next=nextPlayable(plan,active.segment)}
   <p data-testid="proxy-range-position" data-source-ms={position??''}>{t('Original source time','Orijinal kaynak zamanı')}: {position===null?'—':seconds(position)+' s'}</p>
   {#if continuity}<p role="status" class="hint" data-testid="proxy-range-continuity">{continuity}</p>{/if}
   {#if switching}<button class="secondary" data-testid="proxy-range-cancel-transition" onclick={interruptSwitch}>{t('Cancel automatic transition','Otomatik geçişi iptal et')}</button>{/if}
   {#if next}<button class="secondary" data-testid="proxy-range-next" disabled={busy} onclick={()=>play(next)}>{t('Open next verified range','Sonraki doğrulanmış aralığı aç')}</button>{/if}
  {/if}
 {/if}
</details>
<style>
 .range-panel{margin:10px 0;min-width:0}
 .range-fields{display:grid;grid-template-columns:repeat(auto-fit,minmax(110px,1fr));gap:8px;align-items:end}
 .range-fields label{display:grid;gap:4px;font-size:.85rem;min-width:0}
 .range-fields input,.range-fields select{width:100%;min-width:0}
 .range-row{display:flex;gap:8px;align-items:center;flex-wrap:wrap;padding:5px 0}
 .range-row small{overflow-wrap:anywhere}
 .continuous-choice{display:flex;gap:8px;align-items:center;margin:8px 0}
 video{width:100%;max-height:320px}
 video.standby{display:none}
</style>
