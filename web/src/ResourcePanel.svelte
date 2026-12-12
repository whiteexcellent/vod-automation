<script lang="ts">
  import { onDestroy, onMount, untrack } from 'svelte'
  import { api, ApiError } from './api'
  import type { ResourcePlan, ResourceBudgetStatus, ResourceBudgetPeriodStatus } from './api'
  import { resourceScope, ResourceScopeFence, validResourcePlan, validResourceBudgetStatus, resourceDraft, draftSettings, resourcePatch, resourceObservation, acceptsResourceSave } from './resource-settings'
  let { lang, allowed, plan, verified, conflictingRevision, dataId, instanceId, onSaved, onReload }: { lang:'tr'|'en'; allowed:boolean; plan?:ResourcePlan; verified:boolean; conflictingRevision:boolean; dataId?:string; instanceId?:string; onSaved:(value:ResourcePlan,scope:string)=>boolean; onReload?:()=>void } = $props()
  const t = (en: string,tr: string) => lang === 'tr' ? tr : en
  let baseline = $state<ResourcePlan>()
  let baselineScope = $state('')
  let latest = $state<ResourcePlan>()
  let latestScope = $state('')
  let draft = $state(resourceDraft())
  let busy = $state(false)
  let uncertain = $state(false)
  let message = $state('')
  let runtimeStatus = $state<ResourceBudgetStatus|null>(null)
  let runtimeScope = $state('')
  let runtimeMessage = $state('')
  let runtimeBusy = $state(false)
  let runtimeUpdatedAt = $state(0)
  let runtimeController:AbortController|undefined
  let runtimeGeneration=0
  let runtimeRequestKey=''
  let alive=true
  const fence=new ResourceScopeFence()
  onDestroy(()=>{alive=false;runtimeController?.abort();runtimeGeneration++})
  const scope = $derived(resourceScope(dataId,instanceId))
  const patch = $derived(baseline ? resourcePatch(baseline,draft) : undefined)
  const dirty = $derived(!!baseline && patch!==null)
  const conflict = $derived(uncertain || (!!baseline && (baselineScope!==scope || latestScope!==scope || !latest || resourceObservation(baseline,latest)!=='same')))
  const editable = $derived(allowed && verified && !!scope && validResourcePlan(plan,dataId) && !!baseline && !busy && !conflict)
  const runtimeCurrent=$derived(runtimeScope===scope&&!!runtimeStatus)
  const formatBytes=(value:number)=>`${new Intl.NumberFormat(lang==='tr'?'tr-TR':'en-US').format(value)} B`
  const runtimeStateLabel=(state:ResourceBudgetStatus['state'])=>state==='local_payload_accounting'?t('Local payload accounting active','Yerel payload muhasebesi etkin'):state==='legacy_unmetered'?t('Legacy unmetered mode','Eski ölçümsüz çalışma'):t('Runtime admission blocked or unavailable','Çalışma zamanı kabulü engelli veya kullanılamıyor')
  const checkedAt=()=>runtimeUpdatedAt?new Date(runtimeUpdatedAt).toLocaleTimeString(lang==='tr'?'tr-TR':'en-US'):''
  function setRuntimeUnknown(key:string,reason:string){runtimeStatus=null;runtimeScope=key;runtimeMessage=reason;runtimeUpdatedAt=0}
  function invalidateRuntime(key=scope){runtimeController?.abort();runtimeController=undefined;runtimeGeneration++;runtimeBusy=false;setRuntimeUnknown(key,'')}
  function adopt(value:ResourcePlan,key:string){
    baseline=value;baselineScope=key;draft=resourceDraft(value);latest=value;latestScope=key;uncertain=false
  }
  $effect(() => {
    const value=plan,key=scope,id=dataId,enabled=allowed,current=verified
    fence.observe(key,enabled)
    untrack(()=>{
      if(!key||!validResourcePlan(value,id))return
      const status=resourceObservation(latestScope===key?latest:undefined,value)
      if(status==='stale')return
      if(status==='conflict'){uncertain=true;return}
      if(status==='new'){latest=value;latestScope=key}
      if(current&&!busy&&!dirty&&!uncertain&&(!baseline||baselineScope!==key||resourceObservation(baseline,value)==='new'))adopt(value,key)
    })
  })
  function observed(key:string):ResourcePlan|undefined {
    // The parent prop may change before the reactive effect has run.
    let current=latestScope===key?latest:undefined
    if(key===scope&&validResourcePlan(plan,dataId)){
      const status=resourceObservation(current,plan)
      if(status==='new'||status==='conflict')current=plan
    }
    return current
  }
  async function refreshRuntime(){
    const key=scope,id=dataId,instance=instanceId,base=observed(key)??plan
    if(busy)return
    if(!allowed||!verified||!key||!id||!instance||!validResourcePlan(base,id)){
      invalidateRuntime(key)
      return
    }
    const expectedRevision=base.revision,generation=fence.observe(key,allowed),ticket=++runtimeGeneration
    runtimeController?.abort()
    const controller=new AbortController();runtimeController=controller;runtimeBusy=true
    try{
      const snapshot=await api.resources({dataId:id,instanceId:instance},controller.signal)
      if(!alive||controller.signal.aborted||ticket!==runtimeGeneration||generation!==fence.observe(scope,allowed)||key!==scope||id!==dataId||instance!==instanceId)return
      if(!validResourcePlan(snapshot,id)){
        setRuntimeUnknown(key,t('Runtime status is unknown: the settings snapshot is missing or invalid.','Çalışma zamanı durumu bilinmiyor: ayar anlık görüntüsü eksik veya geçersiz.'))
        return
      }
      const observedPlan=resourceObservation(base,snapshot)
      if(snapshot.revision!==expectedRevision||observedPlan!=='same'){
        setRuntimeUnknown(key,t('Settings changed while runtime status was loading. Refresh the current settings before relying on this status.','Çalışma zamanı durumu yüklenirken ayarlar değişti. Bu duruma güvenmeden önce güncel ayarları yenileyin.'))
        onReload?.()
        return
      }
      const status=validResourceBudgetStatus(snapshot.transfer_budget_status)?snapshot.transfer_budget_status:null
      runtimeStatus=status;runtimeScope=key;runtimeUpdatedAt=Date.now()
      runtimeMessage=status?'':t('Runtime evidence is missing or invalid. Admission and usage are unknown.','Çalışma zamanı kanıtı eksik veya geçersiz. Kabul ve kullanım bilinmiyor.')
    }catch(error){
      if(alive&&!controller.signal.aborted&&ticket===runtimeGeneration&&key===scope){
        setRuntimeUnknown(key,error instanceof ApiError&&error.status===409?t('Core or data identity changed. Runtime status is unknown.','Çekirdek veya veri kimliği değişti. Çalışma zamanı durumu bilinmiyor.'):t('Runtime status could not be loaded. Admission and usage are unknown.','Çalışma zamanı durumu yüklenemedi. Kabul ve kullanım bilinmiyor.'))
      }
    }finally{
      if(alive&&ticket===runtimeGeneration){runtimeBusy=false;if(runtimeController===controller)runtimeController=undefined}
    }
  }
  function periodLabel(period:'daily'|'monthly'){
    if(!runtimeStatus?.period_keys)return period==='daily'?t('Daily period','Günlük dönem'):t('Monthly period','Aylık dönem')
    return period==='daily'?`${t('Daily','Günlük')} · ${runtimeStatus.period_keys.day}`:`${t('Monthly','Aylık')} · ${runtimeStatus.period_keys.month}`
  }
  function periodComplete(period:ResourceBudgetPeriodStatus){return period.complete?t('Complete','Tam'):t('Incomplete','Eksik')}
  async function save(){
    const base=baseline,change=patch,submitted=draftSettings(draft),key=scope,id=dataId,instance=instanceId
    if(!editable||!base||!change||!submitted||!id||!instance||resourceObservation(base,observed(key)??base)!=='same')return
    const generation=fence.observe(key,allowed)
    invalidateRuntime(key)
    busy=true;message=''
    try {
      const value=await api.saveResources(change,{dataId:id,instanceId:instance})
      if(!alive)return
      if(!allowed||!verified||generation!==fence.observe(scope,allowed)||!validResourcePlan(plan,dataId)||!acceptsResourceSave(key,scope,base,submitted,value,observed(key))){
        uncertain=true;message=t('Save response is no longer current. Reload before editing again.','Kayıt yanıtı artık güncel değil. Yeniden düzenlemeden önce yenileyin.');onReload?.();return
      }
      if(!onSaved(value,key)){uncertain=true;message=t('Save response conflicts with the current snapshot. Reload before editing again.','Kayıt yanıtı güncel ayarlarla çelişiyor. Yeniden düzenlemeden önce yenileyin.');return}
      adopt(value,key)
      message=t('Preferences saved. Active limits and advisory preferences are distinguished below.','Tercihler kaydedildi. Etkin sınırlar ve öneri niteliğindeki tercihler aşağıda ayrılmıştır.')
    }catch(e){
      if(!alive)return
      if(e instanceof ApiError&&e.status===400&&key===scope&&generation===fence.observe(scope,allowed)){
        message=t('Core rejected the values. Check the IANA time zone and limits; your draft is retained.','Çekirdek değerleri reddetti. IANA saat dilimi ve sınırları kontrol edin; taslağınız korundu.')
        return
      }
      // A timeout or lost response may follow a committed write. Never retry
      // or silently rebase the draft onto a newer revision.
      uncertain=true
      message=e instanceof ApiError&&e.status===409?t('Settings changed elsewhere. Your draft is retained; reload to discard it.','Ayarlar başka bir yerden değişti. Taslağınız korundu; vazgeçip yenileyebilirsiniz.'):t('Save was not confirmed. Your draft is retained; reload before retrying.','Kayıt doğrulanamadı. Taslağınız korundu; tekrar denemeden önce yenileyin.')
      onReload?.()
    }finally{if(alive)busy=false}
  }
  async function reload(){
    const key=scope,id=dataId,instance=instanceId
    if(!allowed||!key||!id||!instance||busy)return
    const generation=fence.observe(key,allowed)
    invalidateRuntime(key)
    busy=true;message=''
    const controller=new AbortController(),ticket=runtimeGeneration
    runtimeController=controller;runtimeBusy=true
    try{
      const snapshot=await api.resources({dataId:id,instanceId:instance},controller.signal)
      if(!alive||controller.signal.aborted||ticket!==runtimeGeneration)return
      const value:ResourcePlan=snapshot
      const prior=observed(key)
      if(!allowed||generation!==fence.observe(scope,allowed)||key!==scope||!validResourcePlan(value,id)||(prior&&['stale','conflict'].includes(resourceObservation(prior,value)))){
        uncertain=true;message=t('Reload response is stale. Try reloading again.','Yenileme yanıtı eski. Tekrar yenileyin.');return
      }
      if(!onSaved(value,key)){uncertain=true;message=t('Reload did not resolve the conflicting snapshot.','Yenileme çelişen ayarları çözemedi.');return}
      adopt(value,key)
      const status=validResourceBudgetStatus(snapshot.transfer_budget_status)?snapshot.transfer_budget_status:null
      runtimeStatus=status;runtimeScope=key;runtimeUpdatedAt=Date.now()
      runtimeMessage=status?'':t('Runtime evidence is missing or invalid. Admission and usage are unknown.','Çalışma zamanı kanıtı eksik veya geçersiz. Kabul ve kullanım bilinmiyor.')
      message=t('Current settings loaded.','Güncel ayarlar yüklendi.')
    }catch{
      if(alive&&!controller.signal.aborted){uncertain=true;message=t('Reload failed. Your draft is retained.','Yenileme başarısız. Taslağınız korundu.');setRuntimeUnknown(key,t('Runtime status could not be loaded.','Çalışma zamanı durumu yüklenemedi.'))}
    }finally{if(alive){busy=false;if(ticket===runtimeGeneration){runtimeBusy=false;if(runtimeController===controller)runtimeController=undefined}}}
  }
  $effect(()=>{
    const key=scope,enabled=allowed&&verified,revision=plan?.revision??-1
    const next=JSON.stringify([key,enabled,revision])
    if(next===runtimeRequestKey)return
    runtimeRequestKey=next
    invalidateRuntime(key)
    if(enabled&&validResourcePlan(plan,dataId))untrack(()=>void refreshRuntime())
  })
  onMount(()=>{
    if(allowed&&scope&&!validResourcePlan(plan,dataId)&&!baseline)void reload()
    const timer=setInterval(()=>{if(allowed&&verified)void refreshRuntime()},30_000)
    return ()=>{clearInterval(timer);runtimeController?.abort();runtimeGeneration++}
  })
</script>
<section class="panel">
  <div class="panel-head"><h2>{t('Resource settings','Kaynak ayarları')}</h2>{#if latest && latestScope===scope}<span class="subtle">{t('Revision','Revizyon')} {latest.revision}</span>{/if}</div>
  <div class="padded">
    {#if latest && latestScope===scope}
      <p class="hint">{allowed&&verified?t('Saved thread plan:','Kayıtlı iş parçacığı planı:'):t('Last observed thread plan (not verified current):','Son gözlemlenen iş parçacığı planı (güncelliği doğrulanmadı):')} {latest.threads} {t('per codec/filter; supported jobs may use a lower limit.','kodek/filtre başına; desteklenen işler daha düşük bir sınır kullanabilir.')}</p>
    {/if}
    {#if !scope || !verified || !validResourcePlan(plan,dataId)}
      <p class="hint" role="status">{t('A verified, versioned Core settings snapshot is required to edit.','Düzenleme için doğrulanmış, revizyonlu çekirdek ayarları gerekli.')}</p>
    {/if}
    {#if conflictingRevision}<p class="hint" role="alert">{t('Conflicting settings evidence at one revision. Editing remains disabled until a newer verified revision or Core identity is observed.','Aynı revizyonda çelişen ayar kanıtı. Daha yeni doğrulanmış revizyon veya çekirdek kimliği görülene kadar düzenleme kapalıdır.')}</p>{/if}
    {#if conflict}
      <p class="hint" role="alert">{t('Settings or Core identity changed. Your draft has not been applied to the new snapshot.','Ayarlar veya çekirdek kimliği değişti. Taslağınız yeni ayarlara uygulanmadı.')}</p>
    {/if}
    <section class="runtime-status" aria-label={t('Local transfer runtime status','Yerel aktarım çalışma zamanı durumu')} data-testid="resource-runtime">
      <div class="runtime-heading"><h3>{t('Local transfer runtime','Yerel aktarım çalışma zamanı')}</h3><span class="subtle">{runtimeCurrent?checkedAt():''}</span></div>
      {#if !runtimeCurrent}
        <p class="hint" role="status">{runtimeBusy?t('Checking the current local runtime…','Güncel yerel çalışma zamanı denetleniyor…'):runtimeMessage||t('Runtime status unknown. Load a verified settings snapshot to inspect admission and payload accounting.','Çalışma zamanı durumu bilinmiyor. Kabul ve payload muhasebesini incelemek için doğrulanmış ayar anlık görüntüsünü yükleyin.')}</p>
        <button class="quiet" type="button" disabled={!allowed||!verified||!scope||busy||runtimeBusy} onclick={()=>void refreshRuntime()}>{t('Refresh runtime status','Çalışma zamanı durumunu yenile')}</button>
      {:else}
        <div class="runtime-summary"><strong>{runtimeStateLabel(runtimeStatus!.state)}</strong>{#if runtimeStatus!.reason}<p class="hint">{runtimeStatus!.reason}</p>{/if}</div>
        <p class="hint">{t('Scope','Kapsam')}: <code>{runtimeStatus!.scope}</code>. {t('This reports supported local media payload chunks. It is not a global bandwidth meter; it excludes protocol overhead, unrelated network traffic, remote-agent transfers and operating-system network usage.','Bu rapor desteklenen yerel medya payload parçalarını gösterir. Genel bant genişliği ölçeri değildir; protokol ek yükünü, ilgisiz ağ trafiğini, uzak ajan aktarımlarını ve işletim sistemi ağ kullanımını kapsamaz.')}</p>
        <dl class="runtime-facts">
          <div><dt>{t('Runtime opt-in','Çalışma zamanı izni')}</dt><dd>{runtimeStatus!.runtime_opt_in?t('Enabled','Açık'):t('Not enabled','Etkin değil')}</dd></div>
          <div><dt>{t('Ledger schema','Kayıt şeması')}</dt><dd>{runtimeStatus!.schema_present?t('Present','Var'):t('Absent','Yok')}</dd></div>
          <div><dt>{t('Ledger rows','Kayıt satırı')}</dt><dd>{runtimeStatus!.rows}</dd></div>
          <div><dt>{t('Coverage start','Kapsam başlangıcı')}</dt><dd>{runtimeStatus!.coverage_start?new Date(runtimeStatus!.coverage_start).toLocaleString(lang==='tr'?'tr-TR':'en-US',{timeZone:'UTC'})+' UTC':'—'}</dd></div>
          <div><dt>{t('Continuity','Süreklilik')}</dt><dd>{runtimeStatus!.continuity_unverified?t('Unverified after restore','Geri yükleme sonrası doğrulanmadı'):runtimeStatus!.schema_present&&runtimeStatus!.coverage_start?t('Coverage established','Kapsam oluşturuldu'):runtimeStatus!.schema_present?t('Coverage not established','Kapsam oluşturulmadı'):t('No ledger','Kayıt yok')}</dd></div>
          {#if runtimeStatus!.period_keys}<div><dt>{t('Accounting time zone','Muhasebe saat dilimi')}</dt><dd>{runtimeStatus!.period_keys!.zone}</dd></div>{/if}
        </dl>
        <h4>{t('Current local admission','Güncel yerel kabul')}</h4>
        <div class="runtime-admission">
          <div><span>{t('Downloads','İndirmeler')}</span><strong data-state={runtimeStatus!.download_policy_allows?'allowed':'blocked'}>{runtimeStatus!.download_policy_allows?t('Allowed by current local policy','Güncel yerel politikaya göre izinli'):t('Not admitted by current local policy','Güncel yerel politikaya göre kabul edilmiyor')}</strong></div>
          <div><span>{t('Uploads','Yüklemeler')}</span><strong data-state={runtimeStatus!.upload_policy_allows?'allowed':'blocked'}>{runtimeStatus!.upload_policy_allows?t('Allowed by current local policy','Güncel yerel politikaya göre izinli'):t('Not admitted by current local policy','Güncel yerel politikaya göre kabul edilmiyor')}</strong></div>
        </div>
        {#if runtimeStatus!.daily&&runtimeStatus!.monthly&&runtimeStatus!.period_keys}
          <h4>{t('Payload accounting by period','Döneme göre payload muhasebesi')}</h4>
          <div class="runtime-table-wrap"><table class="runtime-table">
            <caption>{t('Local media payload bytes only; not a global network total.','Yalnızca yerel medya payload baytları; genel ağ toplamı değildir.')}</caption>
            <thead><tr><th>{t('Period / completeness','Dönem / tamlık')}</th><th>{t('Measured download','Ölçülen indirme')}</th><th>{t('Measured upload','Ölçülen yükleme')}</th><th>{t('Boundary download','Sınır indirme')}</th><th>{t('Boundary upload','Sınır yükleme')}</th><th>{t('Reserved download','Rezerve indirme')}</th><th>{t('Reserved upload','Rezerve yükleme')}</th><th>{t('Charge total','Hesaba yazılan toplam')}</th></tr></thead>
            <tbody>
              {#each [{label:periodLabel('daily'),value:runtimeStatus!.daily!},{label:periodLabel('monthly'),value:runtimeStatus!.monthly!}] as row}
                <tr><th scope="row">{row.label}<span class:incomplete={!row.value.complete} class="period-state">{periodComplete(row.value)}</span></th><td>{formatBytes(row.value.measured_download_bytes)}</td><td>{formatBytes(row.value.measured_upload_bytes)}</td><td>{formatBytes(row.value.boundary_download_bytes)}</td><td>{formatBytes(row.value.boundary_upload_bytes)}</td><td>{formatBytes(row.value.reserved_download_bytes)}</td><td>{formatBytes(row.value.reserved_upload_bytes)}</td><td><strong>{formatBytes(row.value.charge_bytes)}</strong></td></tr>
              {/each}
            </tbody>
          </table></div>
          <p class="hint">{t('Measured = settled payload fully attributed to the period. Boundary = settled payload with ambiguous period attribution, charged conservatively. Reserved = full outstanding grants. Charge = measured + boundary + reserved.','Ölçülen = döneme bütünüyle atfedilen tamamlanmış payload. Sınır = dönem atfı belirsiz, ihtiyatlı biçimde hesaba yazılan tamamlanmış payload. Rezerve = sonuçlanmamış tam izinler. Hesaba yazılan = ölçülen + sınır + rezerve.')}</p>
          {#if !runtimeStatus!.daily.complete||!runtimeStatus!.monthly.complete||runtimeStatus!.continuity_unverified}<p class="hint warning-text">{t('One or more periods are incomplete or continuity is unverified. The figures are recorded evidence, not a complete usage total; missing history is never treated as zero.','Bir veya daha fazla dönem eksik ya da süreklilik doğrulanmamış. Rakamlar kayıtlı kanıttır, eksiksiz kullanım toplamı değildir; eksik geçmiş sıfır kabul edilmez.')}</p>{/if}
        {:else}
          <p class="hint" role="status">{t('Daily and monthly period usage is unknown. No zero-use value is inferred.','Günlük ve aylık dönem kullanımı bilinmiyor. Sıfır kullanım varsayılmıyor.')}</p>
        {/if}
        <button class="quiet" type="button" disabled={!allowed||!verified||!scope||busy||runtimeBusy} onclick={()=>void refreshRuntime()}>{t('Refresh runtime status','Çalışma zamanı durumunu yenile')}</button>
      {/if}
    </section>
    <form onsubmit={e=>{e.preventDefault();void save()}}>
      <label class="field">{t('Performance profile','Performans profili')}
        <select bind:value={draft.profile} disabled={!editable}>
          <option value="eco">{t('Eco','Ekonomik')}</option>
          <option value="balanced">{t('Balanced','Dengeli')}</option>
          <option value="performance">{t('Performance','Performans')}</option>
          <option value="custom">{t('Custom','Özel')}</option>
        </select>
      </label>
      <label class="field">{t('Download cap (KiB/s)','İndirme sınırı (KiB/sn)')}<input type="number" min="0" max="1048576" step="any" bind:value={draft.downloadKiB} disabled={!editable}/></label>
      <label class="field">{t('Upload cap (KiB/s)','Yükleme sınırı (KiB/sn)')}<input type="number" min="0" max="1048576" step="any" bind:value={draft.uploadKiB} disabled={!editable}/></label>
      <p class="hint">{t('Future supported jobs use per-codec/filter thread limits and per-transfer caps. 0 = no global rate cap; per-job limits may still apply. Positive rates must be at least 64 KiB/s. These are not aggregate bandwidth or OS quotas. Source resolution and FPS are unchanged.','Desteklenen sonraki işler kodek/filtre başına iş parçacığı ve aktarım başına hız sınırlarını kullanır. 0 = genel hız sınırı yok; işe özel sınırlar uygulanabilir. Pozitif hız en az 64 KiB/sn olmalı. Bunlar toplam bant genişliği veya işletim sistemi kotası değildir. Kaynak çözünürlüğü ve FPS değişmez.')}</p>
      <fieldset disabled={!editable}>
        <legend>{t('Custom profile preferences','Özel profil tercihleri')}</legend>
        <p class="hint">{t('Stored across preset changes. Threads apply in the custom profile; other preferences are advisory only.','Hazır profil değişikliklerinde korunur. İş parçacığı özel profilde uygulanır; diğer tercihler yalnızca öneridir.')}</p>
        <label class="field">{t('Threads (0 = default)','İş parçacığı (0 = varsayılan)')}<input type="number" min="0" max="8" step="1" bind:value={draft.custom.threads}/></label>
        <label class="field">{t('Requested concurrent jobs (0 = default; serial runner remains)','İstenen eşzamanlı iş (0 = varsayılan; işler seri kalır)')}<input type="number" min="0" max="8" step="1" bind:value={draft.custom.concurrent_jobs}/></label>
        <label class="field">{t('Requested process priority','İstenen işlem önceliği')}<select bind:value={draft.custom.process_priority}><option value="">{t('Default','Varsayılan')}</option><option value="normal">{t('Normal','Normal')}</option><option value="below_normal">{t('Below normal','Normal altı')}</option><option value="idle">{t('Idle','Boşta')}</option></select></label>
        <label class="field">{t('Requested proxy height (proxy only)','İstenen vekil video yüksekliği (yalnızca proxy)')}<select bind:value={draft.custom.proxy_height}><option value={0}>{t('Default','Varsayılan')}</option><option value={360}>360p</option><option value={480}>480p</option><option value={720}>720p</option><option value={1080}>1080p</option></select></label>
      </fieldset>
      <fieldset disabled={!editable}>
        <legend>{t('Transfer policy — saved preferences, limited local admission','Aktarım politikası — kayıtlı tercihler, sınırlı yerel iş kabulü')}</legend>
        <p class="hint">{t('Core may hold local download or upload jobs when policy or accounting evidence is unavailable. Check the exact recorded reason in Queue. Saving preferences does not establish aggregate quota enforcement, metered-network detection, live-stream protection or measured global usage. Do not treat a queued job as an approved transfer.','Politika veya muhasebe kanıtı kullanılamadığında çekirdek yerel indirme veya yükleme işlerini bekletebilir. Kuyrukta kaydedilmiş kesin nedeni inceleyin. Tercihleri kaydetmek toplam kota uygulamasını, tarifeli ağ algılamasını, canlı yayın korumasını veya ölçülmüş genel kullanımı kanıtlamaz. Kuyruktaki işi onaylanmış aktarım olarak görmeyin.')}</p>
        <label class="field">{t('Daily payload quota (MiB, 0 = off)','Günlük veri kotası (MiB, 0 = kapalı)')}<input type="number" min="0" max="1073741824" step="any" bind:value={draft.transfer.dailyMiB}/></label>
        <label class="field">{t('Monthly payload quota (MiB, 0 = off)','Aylık veri kotası (MiB, 0 = kapalı)')}<input type="number" min="0" max="1073741824" step="any" bind:value={draft.transfer.monthlyMiB}/></label>
        <label class="field">{t('IANA time zone (empty = UTC)','IANA saat dilimi (boş = UTC)')}<input type="text" maxlength="128" placeholder="Europe/Istanbul" bind:value={draft.transfer.time_zone}/></label>
        <label><input type="checkbox" bind:checked={draft.transfer.window_enabled}/> {t('Request transfer window','Aktarım saat aralığı iste')}</label>
        <label class="field">{t('Start minute of day (0–1439)','Günün başlangıç dakikası (0–1439)')}<input type="number" min="0" max="1439" step="1" bind:value={draft.transfer.start_minute}/></label>
        <label class="field">{t('End minute of day, exclusive (0–1439)','Günün bitiş dakikası, hariç (0–1439)')}<input type="number" min="0" max="1439" step="1" bind:value={draft.transfer.end_minute}/></label>
        <p class="hint">{t('Example: 08:00 = 480; overnight windows are allowed. Enabled endpoints must differ.','Örnek: 08:00 = 480; gece yarısını aşan aralıklar geçerlidir. Etkin başlangıç ve bitiş farklı olmalıdır.')}</p>
        <label><input type="checkbox" bind:checked={draft.transfer.block_metered}/> {t('Request metered-network blocking','Tarifeli ağ engeli iste')}</label>
        <label class="field">{t('Requested live cap (KiB/s, 0 = off)','İstenen canlı yayın sınırı (KiB/sn, 0 = kapalı)')}<input type="number" min="0" max="1048576" step="any" bind:value={draft.transfer.liveKiB}/></label>
      </fieldset>
      {#if baseline && patch===undefined}<p class="hint" role="alert">{t('Check numeric limits, whole bytes and window endpoints. Core validates the IANA time zone on save.','Sayısal sınırları, tam baytları ve saat aralığını kontrol edin. Çekirdek IANA saat dilimini kayıtta doğrular.')}</p>{/if}
      <div class="button-group wrap">
        <button class="primary" type="submit" disabled={!editable||!patch}>{busy?t('Working…','İşleniyor…'):t('Save settings','Ayarları kaydet')}</button>
        <button class="secondary" type="button" disabled={!allowed||!scope||busy} onclick={()=>void reload()}>{dirty||conflict?t('Discard draft & reload','Taslağı bırak ve yenile'):t('Reload settings','Ayarları yenile')}</button>
      </div>
    </form>
    {#if message}<p class="hint" role="status">{message}</p>{/if}
  </div>
</section>
<style>
  fieldset { min-width:0; margin:1rem 0; padding:.8rem; border:1px solid currentColor; border-radius:.5rem; }
  legend { font-weight:600; padding:0 .3rem; }
  fieldset label:not(.field) { display:flex; align-items:center; gap:.5rem; margin:.6rem 0; }
  fieldset label:not(.field) input { width:auto; }
  .runtime-status { margin:1.2rem 0; padding:1rem; border:1px solid var(--border, #8886); border-radius:.6rem; min-width:0; }
  .runtime-heading { display:flex; align-items:baseline; justify-content:space-between; gap:.75rem; }
  .runtime-heading h3 { margin:0; font-size:1rem; }
  .runtime-status h4 { margin:.9rem 0 .4rem; font-size:.9rem; }
  .runtime-summary { margin:.5rem 0; }
  .runtime-summary p { margin:.3rem 0; }
  .runtime-facts { display:grid; grid-template-columns:repeat(auto-fit,minmax(170px,1fr)); gap:.5rem .9rem; margin:.8rem 0; }
  .runtime-facts div { min-width:0; }
  .runtime-facts dt { color:var(--muted, #777); font-size:.8rem; }
  .runtime-facts dd { margin:0; overflow-wrap:anywhere; }
  .runtime-admission { display:grid; grid-template-columns:repeat(auto-fit,minmax(220px,1fr)); gap:.5rem; }
  .runtime-admission div { display:grid; gap:.15rem; }
  .runtime-admission span { color:var(--muted, #777); font-size:.8rem; }
  .runtime-admission strong[data-state="allowed"] { color:var(--success, #27834b); }
  .runtime-admission strong[data-state="blocked"] { color:var(--warning, #a65d13); }
  .runtime-table-wrap { max-width:100%; overflow-x:auto; }
  .runtime-table { border-collapse:collapse; width:100%; min-width:850px; font-size:.78rem; }
  .runtime-table th,.runtime-table td { padding:.45rem; border-bottom:1px solid var(--border, #8885); text-align:right; white-space:nowrap; }
  .runtime-table th:first-child { text-align:left; }
  .runtime-table thead th { color:var(--muted, #777); font-weight:600; }
  .period-state { display:block; font-size:.72rem; font-weight:400; color:var(--success, #27834b); }
  .period-state.incomplete { color:var(--warning, #a65d13); }
</style>
