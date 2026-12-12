<script lang="ts">
 import {onMount,untrack} from 'svelte'
 import type {Asset,Health} from './api'
 import {adminSession} from './admin-session'
 import {remoteContext,contextKey,validScope,downloadKind,buildRemoteRequest,matchesQueuedJob,resumableJob,sealedReceipt,canPublish,matchesPublishedAsset,resumeJobID,publishPath,resumePath,remoteRequest,restartReviewCandidate,recoveryContextKey,recoveryStateKey,readAgentStatus,readAgentRecoveryPage,readExactRecoveryProof,exactRecoveryCurrent,canRecoverExact,matchesRecoveryStarted,recoveryPagePath,recoveryDetailPath,recoveryPath,remoteToken,RECOVERY_CURSOR_TTL_MS} from './remote-transfer'
 import type {RemoteJob,AgentStatus,SealedReceipt,RemoteContext,AgentRecoveryPage,ExactRecoveryProof} from './remote-transfer'
 let {lang,health,online,demo}:{lang:'tr'|'en';health:Health|null;online:boolean;demo:boolean}=$props()
 const t=(en:string,tr:string)=>lang==='tr'?tr:en
 const enabled=$derived(online&&!demo&&health?.capabilities.remote_roles?.available===true)
 const agentMode=$derived(health?.capabilities.remote_agent?.available===true)
 const ctx=$derived(remoteContext(health,online,demo))
 const identity=$derived(contextKey(ctx))
 type Device={id:string;scope:string;label:string;last_seen_ms:number;revoked_ms?:number}
 let devices=$state<Device[]>([]),jobs=$state<RemoteJob[]>([]),agent=$state<AgentStatus|null>(null),busy=$state(false),note=$state(''),code=$state(''),expires=$state(0),refreshError=$state(''),loadedIdentity=$state('')
 let scope=$state('default'),kind=$state('media_probe'),asset=$state(''),url=$state(''),name=$state(''),authorized=$state(false),key=$state(''),resumable=$state(false)
 let publishing=$state(''),published=$state.raw<Record<string,{receipt:string;asset:Asset}>>({})
 let recoveryPage=$state.raw<AgentRecoveryPage|null>(null),recoveryLoaded=$state(''),recoveryError=$state(''),pageNumber=$state(0),cursorDeadline=$state(0)
 let exactJobId=$state(''),exactProof=$state.raw<ExactRecoveryProof|null>(null),exactError=$state(''),clock=$state(performance.now())
 let pauseEpoch=0,seenPaused:boolean|undefined
 let seenIdentity='',seenAdminGeneration=adminSession.view().generation,lifecycle=new AbortController(),destroyed=false,mutationPending=false,contextUncertain=false
 const fresh=$derived(!!identity&&loadedIdentity===identity&&!refreshError)
 const ready=$derived(!!ctx&&fresh&&!busy)
 const scopeOK=$derived(validScope(scope))
 const jobRequest=$derived(buildRemoteRequest({scope,kind,key,asset,url,name,authorized,resumable},ctx))
 const waitingJob=$derived(fresh?resumeJobID(agent,ctx):null)
 const recoveryIdentity=$derived(recoveryContextKey(agent,ctx))
 const recoveryState=$derived(recoveryStateKey(agent,ctx))
 const recoveryFresh=$derived(!!recoveryState&&recoveryLoaded===recoveryState&&fresh)
 const nextAvailable=$derived(recoveryFresh&&!!recoveryPage?.nextCursor&&clock<cursorDeadline&&!recoveryError)
 const exactCurrent=$derived(fresh&&exactRecoveryCurrent(exactProof,exactJobId.trim(),agent,ctx,clock))
 const recoveryAllowed=$derived(ready&&!health?.paused&&exactCurrent&&canRecoverExact(exactProof,exactJobId.trim(),agent,ctx,clock))
 let timer:ReturnType<typeof setInterval>
 const same=(expected:string,signal:AbortSignal)=>!destroyed&&!!expected&&identity===expected&&signal===lifecycle.signal&&!signal.aborted&&adminSession.view().generation===seenAdminGeneration
 function req<T>(c:RemoteContext,signal:AbortSignal,path:string,body?:unknown,post=false,timeout=10000){return remoteRequest<T>(c,path,body,post,timeout,undefined,signal)}
 function startMutation(){busy=true;mutationPending=true;contextUncertain=false;note=''}
 function finishMutation(expected:string,signal:AbortSignal){if(same(expected,signal)){busy=false;mutationPending=false}}
 function clearPermission(){authorized=false;resumable=false}
 function clearRecoveryPage(){recoveryPage=null;recoveryLoaded='';recoveryError='';pageNumber=0;cursorDeadline=0}
 function clearExact(){exactProof=null;exactError=''}
 function observeAgent(a:AgentStatus,c:RemoteContext){
  if(recoveryContextKey(agent,c)!==recoveryContextKey(a,c))exactJobId=''
  if(recoveryStateKey(agent,c)!==recoveryStateKey(a,c)){clearRecoveryPage();clearExact()}
  agent=a
 }
 $effect(()=>{const paused=health?.paused===true;untrack(()=>{if(paused===seenPaused)return;seenPaused=paused;pauseEpoch++;clearExact()})})
 function receiptKey(p:SealedReceipt){return JSON.stringify(p)}
 function registration(j:RemoteJob){
  const proof=sealedReceipt(j),record=published[j.id]
  return proof&&record&&record.receipt===receiptKey(proof)?record.asset:null
 }
 $effect(()=>{
  const current=identity
  untrack(()=>{
   if(current===seenIdentity)return
   contextUncertain||=mutationPending
   lifecycle.abort();lifecycle=new AbortController();busy=false;mutationPending=false;publishing=''
   seenIdentity=current;loadedIdentity='';devices=[];jobs=[];agent=null;published={};code='';clearPermission();refreshError='';clearRecoveryPage();clearExact();exactJobId=''
   note=contextUncertain?t('Core context changed during a request. Its outcome is unconfirmed; inspect the original job before repeating.','İstek sırasında Core bağlamı değişti. Sonuç doğrulanmadı; tekrarlamadan önce ilk işi inceleyin.'):''
   if(current)void refresh()
  })
 })
 async function refresh(){
  const c=ctx,expected=identity,signal=lifecycle.signal
  if(!c||busy||adminSession.view().mode==='locked'||adminSession.view().mode==='unknown')return
  busy=true
  try{
   if(c.agent){
    const a=readAgentStatus(await req<unknown>(c,signal,'agent'));if(!same(expected,signal))return
    if(!a)throw new Error(t('Invalid agent status.','Geçersiz ajan durumu.'))
    observeAgent(a,c)
   }
   else{
    const [d,j]=await Promise.all([req<Device[]|null>(c,signal,'devices'),req<RemoteJob[]|null>(c,signal,'jobs')])
    if(!same(expected,signal))return;devices=d??[];jobs=j??[]
   }
   loadedIdentity=expected;refreshError=''
  }catch(e){if(same(expected,signal)){refreshError=String(e);clearExact()}}finally{if(same(expected,signal))busy=false}
 }
 async function enroll(){
  const c=ctx,expected=identity,signal=lifecycle.signal
  if(!c||!ready||c.agent||!scopeOK)return
  startMutation();code=''
  try{const r=await req<{code:string;expires_in_seconds:number}>(c,signal,'enrollments',{scope});if(same(expected,signal)){code=r.code;expires=Date.now()+r.expires_in_seconds*1000}}
  catch(e){if(same(expected,signal))note=String(e)}finally{finishMutation(expected,signal)}
 }
 async function queue(){
  const c=ctx,expected=identity,signal=lifecycle.signal,p=jobRequest
  if(!c||!ready||!p)return
  const message=p.resumable?t('Authorize this download and resumable TLS transfer to the coordinator staging area? Local publication will require separate approval.','Bu indirme ve koordinatörün geçici alanına sürdürülebilir TLS aktarımı onaylansın mı? Yerel medya kaydı için ayrıca onay gerekir.'):t('Submit this work to the selected agent scope? Media remains on the agent.','Bu iş seçili ajan kapsamına gönderilsin mi? Medya ajanda kalır.')
  if(!confirm(message+'\n'+p.scope+' · '+p.kind+' · '+p.key))return
  startMutation()
  try{
   const j=await req<RemoteJob>(c,signal,'jobs',p)
   if(!same(expected,signal))return
   if(!matchesQueuedJob(j,p))throw new Error(t('Job response does not match the request.','İş yanıtı istekle eşleşmiyor.'))
   jobs=[j,...jobs.filter(x=>x.id!==j.id)].slice(0,100);clearPermission();key='';note=t('Job recorded: ','İş kaydedildi: ')+j.state+' · '+j.id
  }catch(e){if(same(expected,signal))note=String(e)+' '+t('Inspect the same scope and key before retrying. The request may already have committed.','Tekrar denemeden önce aynı kapsam ve anahtarı inceleyin. İstek kaydedilmiş olabilir.')}finally{finishMutation(expected,signal)}
  if(same(expected,signal))await refresh()
 }
 async function action(path:string){
  const c=ctx,expected=identity,signal=lifecycle.signal
  if(!c||!ready||c.agent||!confirm(t('Request cancellation or revocation? Running work may require review.','İptal veya yetki kaldırma istensin mi? Çalışan iş inceleme gerektirebilir.')))return
  startMutation()
  try{await req(c,signal,path,undefined,true);if(same(expected,signal))note=t('Request acknowledged. Check the reported state.','İstek alındı. Bildirilen durumu kontrol edin.')}catch(e){if(same(expected,signal))note=String(e)}finally{finishMutation(expected,signal)}
  if(same(expected,signal))await refresh()
 }
 async function publish(j:RemoteJob){
  const c=ctx,expected=identity,signal=lifecycle.signal,proof=sealedReceipt(j)
  if(!c||!ready||!proof||!canPublish(j,c))return
  if(!confirm(t('Verify and register the sealed artifact in this local media catalog? It may require extra disk space and multiple full-file integrity checks.','Mühürlenmiş dosya doğrulanıp bu yerel medya kataloğuna kaydedilsin mi? Ek disk alanı ve dosyanın tamamının birden çok doğrulaması gerekebilir.')+'\n'+j.id+' · '+proof.size+' B\nSHA256: '+proof.sha256))return
  startMutation();publishing=j.id
  const remaining={...published};delete remaining[j.id];published=remaining
  try{
   const a=await req<unknown>(c,signal,publishPath(j.id),{},true,30*60*1000+15000)
   if(!same(expected,signal))return
   if(!matchesPublishedAsset(a,j))throw new Error(t('Publication response does not match the sealed artifact.','Yayımlama yanıtı mühürlenmiş dosyayla eşleşmiyor.'))
   published={...published,[j.id]:{receipt:receiptKey(proof),asset:a}}
   note=t('Local catalog registration confirmed. Asset: ','Yerel katalog kaydı doğrulandı. Medya: ')+a.id
  }catch(e){if(same(expected,signal))note=String(e)+' '+t('Local registration is unconfirmed. Inspect the catalog or explicitly verify this same sealed job again.','Yerel kayıt doğrulanmadı. Kataloğu inceleyin veya aynı mühürlenmiş işi açıkça yeniden doğrulayın.')}finally{if(same(expected,signal))publishing='';finishMutation(expected,signal)}
  if(same(expected,signal))await refresh()
 }
 async function resumeTransfer(){
  const c=ctx,expected=identity,signal=lifecycle.signal,id=waitingJob
  if(!c||!ready||!id)return
  if(!confirm(t('Request transfer continuation for this same live job and its existing file? This does not start a new download or recover an expired lease.','Mevcut dosya ile aynı etkin işin aktarımı sürdürülsün mü? Yeni indirme başlatmaz ve süresi dolmuş işi kurtarmaz.')+'\n'+id))return
  startMutation()
  try{
   const r=await req<{resume_requested?:boolean}>(c,signal,resumePath(id),{},true)
   if(!same(expected,signal))return
   if(r.resume_requested!==true)throw new Error(t('Resume acknowledgement missing.','Sürdürme isteği onayı eksik.'))
   note=t('Continuation requested for this job; check the reported agent state. ','Bu iş için sürdürme istendi; ajanın bildirdiği durumu kontrol edin. ')+id
  }catch(e){if(same(expected,signal))note=String(e)+' '+t('Continuation is unconfirmed. Refresh the same agent job before another request.','Sürdürme doğrulanmadı. Yeni istekten önce aynı ajan işini yenileyin.')}finally{finishMutation(expected,signal)}
  if(same(expected,signal))await refresh()
 }
 async function inspectRecovery(more=false){
  const c=ctx,expected=identity,signal=lifecycle.signal,recoveryKey=recoveryState,started=performance.now()
  if(!c||!ready||!recoveryKey)return
  const cursor=more?recoveryPage?.nextCursor||'':''
  if(more&&(!nextAvailable||!cursor||started>=cursorDeadline)){clock=started;return}
  if(!more)clearRecoveryPage()
  clearExact();busy=true;recoveryError=''
  try{
   const r=await req<unknown>(c,signal,recoveryPagePath(cursor),undefined,false,15000)
   if(!same(expected,signal))return
   if(recoveryState!==recoveryKey)throw new Error(t('Agent state changed during inventory.','Envanter sırasında ajan durumu değişti.'))
   const page=readAgentRecoveryPage(r,agent,c,cursor)
   if(!page)throw new Error(t('Invalid or changed advisory inventory.','Geçersiz veya değişmiş ön inceleme envanteri.'))
   recoveryPage=page;recoveryLoaded=recoveryKey;pageNumber=more?pageNumber+1:1;cursorDeadline=page.nextCursor?started+RECOVERY_CURSOR_TTL_MS:0;clock=performance.now()
  }catch(e){if(same(expected,signal)){cursorDeadline=0;recoveryError=t('Page not confirmed. Restart the inventory if the cursor expired; earlier rows are not a complete inventory. ','Sayfa doğrulanmadı. İmlecin süresi dolduysa envanteri yeniden başlatın; önceki satırlar tam envanter değildir. ')+String(e)}}finally{if(same(expected,signal))busy=false}
 }
 async function inspectExact(id:string){
  const c=ctx,expected=identity,signal=lifecycle.signal,recoveryKey=recoveryState,epoch=pauseEpoch
  if(!c||!ready||!recoveryKey||!remoteToken(id))return
  exactJobId=id;clearExact();busy=true
  try{
   const r=await req<unknown>(c,signal,recoveryDetailPath(id),undefined,false,30*60*1000+15000)
   if(!same(expected,signal))return
   if(recoveryState!==recoveryKey||exactJobId.trim()!==id||epoch!==pauseEpoch)throw new Error(t('Agent, pause state or selected job changed during inspection.','İnceleme sırasında ajan, duraklatma durumu veya seçilen iş değişti.'))
   const now=performance.now(),proof=readExactRecoveryProof(r,id,agent,c,now)
   if(!proof)throw new Error(t('Exact job proof did not match this agent, job or state.','Kesin iş kanıtı bu ajan, iş veya durumla eşleşmedi.'))
   exactProof=proof;clock=now
  }catch(e){if(same(expected,signal))exactError=String(e)}finally{if(same(expected,signal))busy=false}
 }
 async function recoverAfterRestart(){
  const c=ctx,expected=identity,signal=lifecycle.signal,proof=exactProof,id=exactJobId.trim(),epoch=pauseEpoch
  if(!c||!ready||health?.paused||!proof||!canRecoverExact(proof,id,agent,c,performance.now()))return
  if(!confirm(t('Request recovery of this exact job on the original device using verified local evidence? Core will check the coordinator and obtain a new lease if eligible. This does not authorize a new source download.','Doğrulanmış yerel kanıtla ilk cihazda bu işin kurtarılması istensin mi? Core koordinatörü kontrol eder ve uygunsa yeni iş yetkisi alır. Yeni kaynak indirmesine izin verilmez.')+'\n'+id+' · '+proof.record.phase))return
  if(!same(expected,signal)||epoch!==pauseEpoch||health?.paused||exactProof!==proof||!canRecoverExact(proof,id,agent,c,performance.now()))return
  // Consume the inspection before any network call. Recheck the current
  // agent status after confirmation; an unconfirmed POST never reuses proof.
  clearExact();busy=true;note=''
  let submitted=false
  try{
   const a=readAgentStatus(await req<unknown>(c,signal,'agent'))
   if(!same(expected,signal))return
   if(!a)throw new Error(t('Invalid agent status.','Geçersiz ajan durumu.'))
   observeAgent(a,c)
   if(epoch!==pauseEpoch||health?.paused||exactJobId.trim()!==id||!canRecoverExact(proof,id,a,c,performance.now()))throw new Error(t('Agent state or inspection changed. Inspect the exact job again.','Ajan durumu veya inceleme değişti. Aynı işi yeniden inceleyin.'))
   clearRecoveryPage();startMutation();submitted=true
   const r=await req<unknown>(c,signal,recoveryPath(id),{},true)
   if(!same(expected,signal))return
   if(!matchesRecoveryStarted(r,id))throw new Error(t('Recovery acknowledgement missing or mismatched.','Kurtarma isteği onayı eksik veya eşleşmiyor.'))
   note=t('Recovery requested for this exact job. Refresh the agent status; a successful result is not yet confirmed. ','Bu iş için kurtarma istendi. Ajan durumunu yenileyin; başarı henüz doğrulanmadı. ')+id
  }catch(e){if(same(expected,signal))note=String(e)+' '+(submitted?t('Recovery outcome unconfirmed. Inspect the same agent and coordinator job before another request.','Kurtarma sonucu doğrulanmadı. Yeni istekten önce aynı ajanı ve koordinatör işini inceleyin.'):t('No recovery request was sent. Inspect the exact job again.','Kurtarma isteği gönderilmedi. Aynı işi yeniden inceleyin.'))}finally{finishMutation(expected,signal)}
  if(same(expected,signal))await refresh()
 }
 onMount(()=>{
  const stopSession=adminSession.subscribe(view=>{
   if(view.generation===seenAdminGeneration)return
   seenAdminGeneration=view.generation
   contextUncertain||=mutationPending
   lifecycle.abort();lifecycle=new AbortController();busy=false;mutationPending=false;publishing=''
   loadedIdentity='';devices=[];jobs=[];agent=null;published={};code='';clearPermission();refreshError='';clearRecoveryPage();clearExact();exactJobId=''
   note=contextUncertain?t('Admin session changed during a request. Its outcome is unconfirmed; inspect the original job before repeating.','İstek sırasında yönetici oturumu değişti. Sonuç doğrulanmadı; tekrarlamadan önce ilk işi inceleyin.'):''
   if(identity&&view.mode!=='locked'&&view.mode!=='unknown')void refresh()
  })
  timer=setInterval(()=>{clock=performance.now();if(code&&Date.now()>=expires)code='';if(adminSession.view().mode!=='locked'&&adminSession.view().mode!=='unknown')void refresh()},10000)
  return()=>{stopSession();destroyed=true;clearInterval(timer);code='';if(!mutationPending)lifecycle.abort()}
 })
</script>
<section class="panel" data-testid="remote-panel"><div class="panel-head"><h2>{t('Hybrid coordinator / agent','Hibrit koordinatör / ajan')}</h2><button class="quiet" disabled={!ctx||busy} onclick={refresh}>{t('Refresh','Yenile')}</button></div>
<div class="stack-form">
<p class="hint">{t('Studio administration stays local. Only an explicitly configured TLS endpoint accepts remote work. By default media remains on the agent. Opt-in resumable transfer, if configured on both devices, stages the verified file on the coordinator; adding it to the local media catalog requires separate approval.','Stüdyo yönetimi yerel kalır. Yalnızca açıkça yapılandırılmış TLS ucu uzak iş kabul eder. Varsayılan olarak medya ajanda kalır. Her iki cihazda etkinleştirilmişse isteğe bağlı sürdürülebilir aktarım doğrulanmış dosyayı koordinatörde hazırlar; yerel medya kataloğuna eklemek için ayrı onay gerekir.')}</p>
{#if !enabled}<p>{health?.capabilities.remote_roles?.reason||t('Configure the coordinator or agent using documented CLI flags.','Koordinatör veya ajanı belgelenmiş komut satırı seçenekleriyle yapılandırın.')}</p>
{:else if !ctx}<p>{t('Waiting for Core data and instance identity. Remote actions are disabled.','Core veri ve kurulum kimliği bekleniyor. Uzak işlemler devre dışı.')}</p>
{:else if agentMode}
 {#if agent}
  <p data-testid="remote-agent-status"><strong>{agent.state}</strong> · {agent.scope} · {agent.device_id.slice(0,8)}{!fresh?' · '+t('Last reported state (refresh required)','Son bildirilen durum (yenileme gerekli)'):''}</p>
  {#if agent.job_id}
   <p class="hint" data-testid="remote-agent-job">{t('Job','İş')}: {agent.job_id}</p>
   {#if Number.isFinite(agent.progress)&&agent.progress>=0&&agent.progress<=100}<progress aria-label={t('Agent work phase progress, not transfer bytes','Ajan iş aşaması ilerlemesi, aktarım baytları değil')} max="100" value={agent.progress}></progress><p class="hint">{agent.progress}% · {t('Reported work phase progress; not transferred bytes.','Bildirilen iş aşaması ilerlemesi; aktarılan bayt miktarı değil.')}</p>{/if}
  {/if}
  {#if agent.state==='transfer_waiting_resume'}
   <p class="hint">{t('The current transfer is waiting for explicit continuation for up to two minutes while its lease remains valid. A new download or expired lease cannot be resumed here.','Mevcut aktarım geçerli iş süresi boyunca en fazla iki dakika açık sürdürme onayı bekler. Yeni indirme veya süresi dolmuş iş burada sürdürülemez.')}</p>
   {#if ctx.agentResumable}<button class="secondary" data-testid="remote-resume-transfer" disabled={!ready||!waitingJob} onclick={resumeTransfer}>{t('Resume this transfer','Bu aktarımı sürdür')}</button>{/if}
  {:else if agent.state==='transfer_resume_requested'}<p class="hint">{t('Continuation was requested; waiting for the agent.','Sürdürme istendi; ajan bekleniyor.')}</p>
  {:else if agent.state==='transferring'}<p class="hint">{t('The agent is transferring the verified file to coordinator staging. Local publication has not been confirmed.','Ajan doğrulanmış dosyayı koordinatörün geçici alanına aktarıyor. Yerel medya kaydı doğrulanmadı.')}</p>
  {:else if agent.state==='recovery_uncertain'}<p class="hint" data-testid="remote-recovery-uncertain">{t('The transfer or recovery outcome is unconfirmed. Inspect this original coordinator job and wait for any outstanding lease to expire. Then explicitly inspect local recovery records on this same device. Recovery requires a verified source receipt and spool, or a verified source receipt and sealed coordinator proof. Core must recheck eligibility; no new source download or automatic retry is authorized.','Aktarım veya kurtarma sonucu doğrulanmadı. Koordinatörde ilk işi inceleyin ve varsa mevcut iş yetkisinin süresinin dolmasını bekleyin. Ardından aynı cihazda yerel kurtarma kayıtlarını açıkça inceleyin. Kurtarma için doğrulanmış kaynak kaydı ve yerel geçici dosya veya doğrulanmış kaynak kaydı ve mühürlenmiş koordinatör kanıtı gerekir. Core uygunluğu yeniden kontrol eder; yeni kaynak indirmesine veya otomatik tekrara izin verilmez.')}</p>
  {:else if ['lease_lost','finish_uncertain','offline_or_uncertain'].includes(agent.state)}<p class="hint">{t('The last operation may require review. Inspect the coordinator job; do not create a replacement to resume it.','Son işlem inceleme gerektirebilir. Koordinatör işini inceleyin; sürdürmek için yeni iş oluşturmayın.')}</p>{/if}
  <p class="hint">{t('Last successful contact','Son başarılı bağlantı')}: {agent.last_contact_ms?new Date(agent.last_contact_ms).toLocaleString():'—'}</p>
  {#if ctx.agentRecovery}
   <h3>{t('Restart recovery on this agent','Bu ajanda yeniden başlatma sonrası kurtarma')}</h3>
   <p class="hint">{t('Browse advisory local records, then verify the exact job separately. Inventory pages do not verify source receipts or file bytes, and the directory can change while browsing. Only a fresh exact-job inspection can enable an explicit recovery request; Core checks eligibility again.','Yerel kayıtları ön inceleme olarak gözden geçirin, ardından aynı işi ayrı olarak doğrulayın. Envanter sayfaları kaynak kayıtlarını veya dosya baytlarını doğrulamaz; dizin inceleme sırasında değişebilir. Yalnızca güncel ve kesin iş incelemesi açık kurtarma isteğine izin verir; Core uygunluğu tekrar kontrol eder.')}</p>
   <button class="secondary" data-testid="remote-inspect-recovery" disabled={!ready||!recoveryIdentity} onclick={()=>inspectRecovery()}>{t('Start advisory inventory','Ön inceleme envanterini başlat')}</button>
   {#if recoveryError}<p role="status">{recoveryError}</p>{/if}
   {#if recoveryLoaded&&!recoveryFresh}<p class="hint">{t('Inventory is stale. Start a new scan.','Envanter eski. Yeni bir inceleme başlatın.')}</p>
   {:else if recoveryFresh&&recoveryPage}
    <p class="hint" data-testid="remote-recovery-page-status">{t('Advisory page','Ön inceleme sayfası')} {pageNumber} · {recoveryPage.complete?t('End of scan reached; not a consistent snapshot.','Tarama sonuna ulaşıldı; tutarlı bir anlık görüntü değildir.'):t('Partial inventory; more entries may exist.','Kısmi envanter; başka kayıtlar olabilir.')}</p>
    {#each recoveryPage.records as record,i (i)}
     <div class="cap-row" data-testid="remote-recovery-record"><div>
      <strong>{record.job_id||t('Unidentified record','Kimliği belirsiz kayıt')} · {record.phase}</strong>
      <p class="hint">{t('Source and spool not verified.','Kaynak ve geçici dosya doğrulanmadı.')} {record.historicalSeal?t('Historical seal reported.','Geçmiş mühür bilgisi bildirildi.'):''}</p>
      {#if record.reason}<p class="hint">{record.reason}</p>{/if}
     </div><button class="secondary" data-testid="remote-inspect-exact-job" disabled={!ready||!remoteToken(record.job_id)} onclick={()=>inspectExact(record.job_id)}>{t('Inspect this exact job','Bu işi kesin olarak incele')}</button></div>
    {:else}<p class="hint">{t('No matching records on this page.','Bu sayfada eşleşen kayıt yok.')}</p>{/each}
    {#if !recoveryPage.complete}
     <button class="secondary" data-testid="remote-recovery-next" disabled={!ready||!nextAvailable} onclick={()=>inspectRecovery(true)}>{t('Next inventory page','Sonraki envanter sayfası')}</button>
     {#if !nextAvailable&&!recoveryError}<p class="hint">{t('Cursor expired; restart the inventory. Exact job inspection is still available.','İmlecin süresi doldu; envanteri yeniden başlatın. Kesin iş incelemesi hâlâ kullanılabilir.')}</p>{/if}
    {/if}
   {/if}
   <label class="field">{t('Exact job ID (from the original coordinator job)','Kesin iş kimliği (ilk koordinatör işinden)')}<input data-testid="remote-recovery-job-id" bind:value={exactJobId} maxlength="43" disabled={busy} oninput={clearExact}/></label>
   <button class="secondary" data-testid="remote-inspect-exact" disabled={!ready||!recoveryState||!remoteToken(exactJobId.trim())} onclick={()=>inspectExact(exactJobId.trim())}>{t('Verify exact local job evidence','Kesin yerel iş kanıtını doğrula')}</button>
   {#if exactError}<p role="status">{t('Exact job inspection not confirmed: ','Kesin iş incelemesi doğrulanmadı: ')}{exactError}</p>{/if}
   {#if exactProof}
    {@const record=exactProof.record}
    <div data-testid="remote-recovery-detail">
     <strong>{record.job_id} · {record.phase}</strong>
     <p class="hint">{t('Exact local inspection','Kesin yerel inceleme')} · {exactCurrent?t('Current','Güncel'):t('Expired or stale; inspect again','Süresi dolmuş veya eski; yeniden inceleyin')}</p>
     <p class="hint">{t('Source receipt','Kaynak kaydı')}: {record.source_verified?t('verified','doğrulandı'):t('unconfirmed','doğrulanmadı')} · {t('Spool','Yerel geçici dosya')}: {record.spool_verified?t('verified','doğrulandı'):t('unconfirmed','doğrulanmadı')} · {t('Coordinator proof','Koordinatör kanıtı')}: {record.coordinator_proof?t('reported','bildirildi'):t('unconfirmed','doğrulanmadı')}</p>
     {#if record.reason}<p class="hint">{record.reason}</p>{/if}
     {#if !recoveryAllowed}<p class="hint">{t('Recovery is not currently authorized by this inspection.','Bu inceleme şu anda kurtarmaya izin vermiyor.')}</p>{/if}
     <button class="secondary" data-testid="remote-recover-job" disabled={!recoveryAllowed} onclick={recoverAfterRestart}>{t('Recover this exact job','Bu işi kurtar')}</button>
    </div>
   {/if}
  {/if}
 {:else}<p class="hint">{t('Waiting for agent status.','Ajan durumu bekleniyor.')}</p>{/if}
{:else}
 <label class="field">{t('Agent scope','Ajan kapsamı')}<input bind:value={scope} maxlength="64" disabled={busy} oninput={()=>{clearPermission();code=''}}/></label>
 <button class="secondary" disabled={!ready||!scopeOK} onclick={enroll}>{t('Generate single-use enrollment code','Tek kullanımlık kayıt kodu oluştur')}</button>
 {#if code}<p class="hint">{t('Sensitive one-time code, expires in ten minutes. Enter via agent stdin; do not share.','Hassas tek kullanımlık kod; on dakika geçerli. Ajanın standart girdisine girin, paylaşmayın.')}</p><input readonly value={code} aria-label={t('Enrollment code','Kayıt kodu')}/>{/if}
 <h3>{t('Devices','Cihazlar')}</h3>
 {#each devices as d(d.id)}<div class="cap-row"><div><strong>{d.label}</strong><p class="hint">{d.scope} · {d.id.slice(0,8)} · {d.last_seen_ms?new Date(d.last_seen_ms).toLocaleString():'—'}</p></div>{#if d.revoked_ms}<span>{t('Revoked','Yetki kaldırıldı')}</span>{:else}<span>{Date.now()-d.last_seen_ms>60000?t('Last contact stale','Son bağlantı eski'):t('Recently contacted','Yakın zamanda bağlandı')}</span><button class="quiet" disabled={!ready} onclick={()=>action('devices/'+encodeURIComponent(d.id)+'/revoke')}>{t('Revoke','Yetkiyi kaldır')}</button>{/if}</div>{:else}<p class="hint">{fresh?t('No enrolled devices','Kayıtlı cihaz yok'):t('Device list not confirmed','Cihaz listesi doğrulanmadı')}</p>{/each}
 <h3>{t('Remote job','Uzak iş')}</h3>
 <label class="field">{t('Job type','İş türü')}<select data-testid="remote-kind" bind:value={kind} disabled={busy} onchange={clearPermission}><option value="media_probe">{t('Inspect existing agent asset','Ajandaki mevcut medyayı incele')}</option><option value="media_download">{t('Authorized HTTPS download','İzinli HTTPS indirme')}</option><option value="media_hls_download">{t('Authorized finite HLS','İzinli sonlu HLS')}</option></select></label>
 <label class="field">{t('Stable unique job key','Kalıcı benzersiz iş anahtarı')}<input data-testid="remote-key" bind:value={key} maxlength="128" placeholder="vod-123" disabled={busy}/></label>
 {#if kind==='media_probe'}
  <label class="field">{t('Agent asset ID (32 hex)','Ajan medya kimliği (32 hex)')}<input bind:value={asset} maxlength="32" disabled={busy}/></label>
 {:else if downloadKind(kind)}
  <label class="field">HTTPS URL<input data-testid="remote-url" bind:value={url} disabled={busy} oninput={clearPermission}/></label>
  <label class="field">{t('File name','Dosya adı')}<input data-testid="remote-name" bind:value={name} disabled={busy} oninput={clearPermission}/></label>
  <label class="check-label"><input data-testid="remote-authorized" type="checkbox" bind:checked={authorized} disabled={busy} onchange={e=>{if(!e.currentTarget.checked)resumable=false}}/>{t('I have download permission','İndirme yetkim var')}</label>
  {#if ctx.resumable}
   <label class="check-label"><input data-testid="remote-resumable" type="checkbox" bind:checked={resumable} disabled={busy||!authorized}/>{t('Opt in to resumable TLS file transfer','Sürdürülebilir TLS dosya aktarımını etkinleştir')}</label>
   <p class="hint">{t('Requires an independently opted-in agent. The file is staged on the coordinator after verification; no automatic publication. The coordinator assigns the byte limit.','Ayrıca aktarımı etkinleştirmiş bir ajan gerekir. Dosya doğrulamadan sonra koordinatörde hazırlanır; otomatik medya kaydı yapılmaz. Bayt sınırını koordinatör belirler.')}</p>
  {/if}
 {/if}
 <button class="primary" data-testid="remote-queue" disabled={!ready||!jobRequest} onclick={queue}>{t('Submit to coordinator','Koordinatöre gönder')}</button>
 {#each jobs as j(j.id)}
  {@const proof=sealedReceipt(j)}
  {@const registered=registration(j)}
  <div class="cap-row" data-testid="remote-job" data-job-id={j.id}>
   <div>
    <strong>{j.kind} · {j.scope}</strong><p class="hint">{j.id.slice(0,8)} · {j.key} · {j.reason||''}</p>
    {#if resumableJob(j)}
     <p class="hint">{t('Resumable transfer opted in','Sürdürülebilir aktarım etkin')}</p>
     {#if proof}
      <p data-testid="remote-sealed">{t('Sealed coordinator receipt','Koordinatör mühürlenmiş dosya kaydı')} · {proof.received}/{proof.size} B</p>
      <p class="hint">{t('Transfer completed according to the receipt. Current file integrity and local catalog registration require explicit verification.','Dosya kaydına göre aktarım tamamlandı. Mevcut dosya bütünlüğü ve yerel katalog kaydı açık doğrulama gerektirir.')}</p>
      {#if registered}<p data-testid="remote-published">{t('Last confirmed local catalog registration: ','Son doğrulanan yerel katalog kaydı: ')}{registered.name} · {registered.id}</p>{/if}
      {#if ctx.resumable}<button class="secondary" data-testid="remote-publish" disabled={!ready||!canPublish(j,ctx)} onclick={()=>publish(j)}>{publishing===j.id?t('Verifying and registering…','Doğrulanıyor ve kaydediliyor…'):registered?t('Verify local registration again','Yerel kaydı yeniden doğrula'):t('Publish / verify local catalog registration','Yerel kataloğa kaydet / doğrula')}</button>{/if}
     {:else if j.state==='succeeded'}<p class="hint">{t('Successful state reported without a matching sealed receipt. Publication unavailable.','Eşleşen mühürlenmiş dosya kaydı olmadan başarı durumu bildirildi. Yerel kayıt yapılamıyor.')}</p>
     {:else if restartReviewCandidate(j)}<p class="hint" data-testid="remote-restart-review">{t('The lease expired. Inspect the original agent for this exact job and verified local recovery evidence. The coordinator record alone does not authorize a new download or prove recovery is possible.','İş süresi doldu. Bu iş ve doğrulanmış yerel kurtarma kanıtı için ilk ajanı inceleyin. Koordinatör kaydı tek başına yeni indirmeye izin vermez veya kurtarmanın mümkün olduğunu kanıtlamaz.')}</p>
     {:else}<p class="hint">{t('No successful sealed receipt confirmed.','Başarılı mühürlenmiş dosya kaydı doğrulanmadı.')}</p>{/if}
    {:else if j.result}<p class="hint">{t('Result metadata only; no verified coordinator file receipt.','Yalnızca sonuç bilgisi; koordinatörde doğrulanmış dosya kaydı yok.')}</p>{/if}
    {#if j.result}<details><summary>{t('Result','Sonuç')}</summary><pre style="white-space:pre-wrap;overflow-wrap:anywhere">{JSON.stringify(j.result,null,2)}</pre></details>{/if}
   </div>
   <span>{j.state}</span>{#if ['queued','leased'].includes(j.state)}<button class="quiet" disabled={!ready} onclick={()=>action('jobs/'+encodeURIComponent(j.id)+'/cancel')}>{t('Cancel','İptal')}</button>{/if}
  </div>
 {:else}<p class="hint">{fresh?t('No remote jobs','Uzak iş yok'):t('Job list not confirmed','İş listesi doğrulanmadı')}</p>{/each}
{/if}
{#if refreshError}<p role="status" data-testid="remote-refresh-error">{t('Refresh failed; displayed state may be stale. ','Yenileme başarısız; görüntülenen durum eski olabilir. ')}{refreshError}</p>{/if}
{#if note}<p role="status">{note}</p>{/if}
</div></section>
<section class="panel"><div class="panel-head"><h2>{t('Offline backup and recovery','Çevrimdışı yedek ve kurtarma')}</h2></div><div class="stack-form"><p>{t('Stop Studio/Core first. Run the bundled maintenance command with explicit absolute paths. Restore only into a new directory.','Önce Studio/Core uygulamasını kapatın. Paket içindeki bakım komutunu tam dosya yollarıyla çalıştırın. Yalnızca yeni bir klasöre geri yükleyin.')}</p><code>vod-maintenance backup --data-dir PATH --archive NEW.zip</code><code>vod-maintenance verify --archive BACKUP.zip</code><code>vod-maintenance restore --archive BACKUP.zip --data-dir NEW_PATH</code><p class="hint">{t('Backup is not encrypted. Account credentials and remote state are excluded. Restored automation starts paused.','Yedek şifreli değildir. Hesap kimlik bilgileri ve uzak durum hariç tutulur. Geri yüklenen otomasyon duraklatılmış başlar.')}</p></div></section>
