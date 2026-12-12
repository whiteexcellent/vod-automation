<script lang="ts">
  import { api, type ProxyStorage,type RenderStorage } from './api'
  import { InventoryRequestFence, isInventoryEmpty, parseInventoryReport, type InventoryReport, type InventoryReportError } from './inventory-report.ts'
  let {lang,enabled}: {lang:'tr'|'en';enabled:boolean}=$props()
  const t=(en:string,tr:string)=>lang==='tr'?tr:en
  let inventory=$state<InventoryReport|null>(null)
  let proxies=$state<ProxyStorage|null>(null)
  let renders=$state<RenderStorage|null>(null)
  let busy=$state(false)
  let inventoryBusy=$state(false)
  let error=$state('')
  let checkedAt=$state('')
  const inventoryFence=new InventoryRequestFence()
  const size=(n:number)=>Number.isFinite(n)?(n/1048576).toLocaleString(lang==='tr'?'tr-TR':'en-US',{maximumFractionDigits:1})+' MiB':'—'
  const inventoryError=(reason:InventoryReportError):string=>{
    switch(reason){
      case 'incomplete':return t('Required inventory fields are missing. No partial report was shown.','Gerekli envanter alanları eksik. Kısmi rapor gösterilmedi.')
      case 'malformed':return t('The inventory response is invalid or inconsistent. No totals were shown.','Envanter yanıtı geçersiz veya tutarsız. Toplamlar gösterilmedi.')
      case 'oversize':return t('The inventory response exceeds the safe display limit. No partial report was shown.','Envanter yanıtı güvenli görüntüleme sınırını aşıyor. Kısmi rapor gösterilmedi.')
      case 'unsafe_precision':return t('A byte count exceeds safe integer precision. No rounded total was shown.','Bir bayt değeri güvenli tam sayı hassasiyetini aşıyor. Yuvarlanmış toplam gösterilmedi.')
      case 'unsupported_scope':return t('The inventory scope or accounting mode is not supported.','Envanter kapsamı veya hesaplama yöntemi desteklenmiyor.')
      case 'cleanup_authorized':return t('Core reported cleanup authorization for this read-only report. The report was rejected.','Core bu salt okunur rapor için temizlik yetkisi bildirdi. Rapor reddedildi.')
      default:return t('The inventory response could not be validated. No totals were shown.','Envanter yanıtı doğrulanamadı. Toplamlar gösterilmedi.')
    }
  }
  const classLabel=(name:string)=>{
    const labels:Record<string,[string,string]>={
      registered_vod:['Registered VOD','Kayıtlı VOD'],
      registered_source:['Registered source','Kayıtlı kaynak'],
      registered_export:['Registered export','Kayıtlı dışa aktarma'],
      registered_cover:['Registered cover','Kayıtlı kapak'],
      registered_proxy:['Registered proxy','Kayıtlı proxy'],
      registered_preview:['Registered preview','Kayıtlı önizleme'],
      registered_review:['Registered review','Kayıtlı inceleme'],
      job_associated_media_candidate:['Job-associated media candidate','İşle ilişkilendirilmiş medya adayı'],
      orphan_media_candidate:['Unregistered media candidate','Katalog dışı medya adayı'],
      import_partial_candidate:['Import partial candidate','Kısmi içe aktarma adayı'],
      download_checkpoint_candidate:['Download checkpoint candidate','İndirme kontrol noktası adayı'],
      download_part_candidate:['Download part candidate','İndirme parçası adayı'],
      unknown:['Unknown regular file','Bilinmeyen normal dosya']
    }
    const label=labels[name]
    return label?t(label[0],label[1]):t('Other class: '+name,'Diğer sınıf: '+name)
  }
  const proxyReasonLabel=(name:string)=>{
    const labels:Record<string,[string,string]>={
      cover_reference:['Cover provenance reference','Kapak kaynak kaydı']
    }
    const label=labels[name]
    return label?t(label[0],label[1]):name
  }
  $effect(()=>{
    inventoryFence.observe(enabled)
    if(!enabled){
      inventory=null
      inventoryBusy=false
      error=''
      checkedAt=''
    }
  })
  async function inspect(){
    if(!enabled||busy||inventoryBusy)return
    const ticket=inventoryFence.begin(enabled)
    inventoryBusy=true;error='';inventory=null;checkedAt=''
    try{
      const raw=await api.storageInventory() as unknown
      if(!inventoryFence.accepts(ticket,enabled))return
      const parsed=parseInventoryReport(raw)
      if(!parsed.ok){error=inventoryError(parsed.reason);return}
      inventory=parsed.report
      checkedAt=new Date().toLocaleString(lang==='tr'?'tr-TR':'en-US')
    }catch(e){
      if(inventoryFence.accepts(ticket,enabled))error=e instanceof Error?e.message:String(e)
    }finally{
      if(inventoryFence.accepts(ticket,enabled))inventoryBusy=false
    }
  }
  async function inspectProxies(){
    if(!enabled||busy||inventoryBusy)return
    busy=true;error='';proxies=null
    try{const r=await api.proxyStorage();if(enabled)proxies=r}
    catch(e){error=e instanceof Error?e.message:String(e)}
    finally{busy=false}
  }
  async function inspectRenders(){
    if(!enabled||busy||inventoryBusy)return
    busy=true;error='';renders=null
    try{const r=await api.renderStorage();if(enabled)renders=r}
    catch(e){error=e instanceof Error?e.message:String(e)}
    finally{busy=false}
  }
</script>
<section class="panel" aria-busy={busy||inventoryBusy}>
  <div class="panel-head"><h2>{t('Media inventory','Medya envanteri')}</h2><button class="secondary" disabled={!enabled||busy||inventoryBusy} aria-controls="media-inventory-report" onclick={inspect}>{inventoryBusy?t('Checking…','Kontrol ediliyor…'):inventory?t('Refresh inventory','Envanteri yenile'):t('Inspect','İncele')}</button></div>
  <div class="padded" id="media-inventory-report" aria-busy={inventoryBusy}>
    <p class="hint">{t('This read-only scan inspects direct entries in the app-owned media root. Sizes are logical metadata; hard links may be counted more than once. It does not hash file contents or measure physical free space. Chat archives, render workspaces, protected credentials and other roots are outside this report. Registered cover assets are included by role.','Bu salt okunur tarama, uygulamanın sahip olduğu medya kökündeki doğrudan girdileri inceler. Boyutlar mantıksal üstveridir; sabit bağlantılar birden fazla kez sayılabilir. Dosya içeriği hash alınmaz ve fiziksel boş alan ölçülmez. Sohbet arşivleri, render çalışma alanları, korunan kimlik bilgileri ve diğer kökler bu raporun dışındadır. Kayıtlı kapak varlıkları rolleriyle birlikte kapsanır.')}</p>
    {#if inventoryBusy}<p class="hint" role="status" aria-live="polite">{t('Scanning direct media-root entries…','Medya kökündeki doğrudan girdiler taranıyor…')}</p>{/if}
    {#if error}<p class="error-text" role="alert">{error}</p>{/if}
    {#if inventory&&enabled}
      <p class="hint">{t('Received on this device: ','Bu cihazda alınma zamanı: ')}{checkedAt}</p>
      <dl data-testid="media-inventory-summary">
        <dt>{t('Scope','Kapsam')}</dt><dd>{t('Direct entries in media root','Medya kökündeki doğrudan girdiler')}</dd>
        <dt>{t('Accounting','Hesaplama')}</dt><dd>{t('Logical metadata only','Yalnızca mantıksal üstveri')}</dd>
        <dt>{t('Cleanup authorized','Temizlik yetkisi')}</dt><dd>{t('No','Hayır')}</dd>
        <dt>{t('Registered catalog','Kayıtlı katalog')}</dt><dd>{inventory.catalog.files} · {size(inventory.catalog.bytes)}</dd>
        <dt>{t('Observed entries (logical)','Gözlemlenen girdiler (mantıksal)')}</dt><dd>{inventory.observedLogical.files} · {size(inventory.observedLogical.bytes)}</dd>
        <dt>{t('Observed registered files','Gözlemlenen kayıtlı dosyalar')}</dt><dd>{inventory.registeredDisk.files} · {size(inventory.registeredDisk.bytes)}</dd>
        <dt>{t('Recovery artifacts (logical size)','Kurtarma dosyaları (mantıksal boyut)')}</dt><dd>{inventory.checkpointArtifacts.files} · {size(inventory.checkpointArtifacts.bytes)}</dd>
        <dt>{t('Missing catalog entries','Katalogda eksik girdiler')}</dt><dd>{inventory.missing.count}</dd>
        <dt>{t('Changed catalog entries','Katalogdan farklı girdiler')}</dt><dd>{inventory.changed.count}</dd>
        <dt>{t('Unregistered media candidates','Katalog dışı medya adayları')}</dt><dd>{inventory.unregisteredMedia.count}</dd>
        <dt>{t('Job-associated media candidates','İşle ilişkilendirilmiş medya adayları')}</dt><dd>{inventory.jobAssociatedMedia.count}</dd>
        <dt>{t('Unknown entries (includes non-regular entries)','Bilinmeyen girdiler (normal dosya olmayanlar dahil)')}</dt><dd>{inventory.unknownEntries}</dd>
        <dt>{t('Non-regular entries (included above)','Normal dosya olmayan girdiler (yukarıya dahildir)')}</dt><dd>{inventory.nonRegularEntries}</dd>
        <dt>{t('Other entries (includes unknown and partial imports)','Diğer girdiler (bilinmeyen ve kısmi içe aktarmalar dahil)')}</dt><dd>{inventory.otherEntries}</dd>
        <dt>{t('Duplicate catalog copies (logical size)','Yinelenen katalog kopyaları (mantıksal boyut)')}</dt><dd>{inventory.duplicateCopies.count} · {size(inventory.duplicateCopies.bytes)}</dd>
      </dl>
      <p class="hint">{t('Filename candidates and same-ID job associations do not prove ownership, integrity, retention status or reclaimable space. No delete or cleanup action is available from this report.','Dosya adı adayları ve aynı kimlikli iş bağlantıları sahipliği, bütünlüğü, saklama durumunu veya geri kazanılabilir alanı kanıtlamaz. Bu raporda silme veya temizlik işlemi yoktur.')}</p>
      {#if isInventoryEmpty(inventory)}<p class="hint" role="status">{t('No direct media-root entries were observed.','Medya kökünde doğrudan girdi gözlemlenmedi.')}</p>{/if}
      <h3>{t('Observed logical size by class','Sınıfa göre gözlemlenen mantıksal boyut')}</h3>
      {#each inventory.observedByClass as item (item.name)}<p class="hint">{classLabel(item.name)} · {item.usage.files} · {size(item.usage.bytes)}</p>{:else}<p class="hint">{t('No regular files were observed.','Normal dosya gözlemlenmedi.')}</p>{/each}
      <h3>{t('Catalog allocation by producer channel','Üretici kanala göre katalog dağılımı')}</h3>
      <p class="hint">{t('Channel values use the catalog asset’s same-ID producer job. They are not total channel usage.','Kanal değerleri, katalog varlığının aynı kimlikli üretici işini kullanır. Toplam kanal kullanımını göstermez.')}</p>
      <dl>
        <dt>{t('Unassigned catalog','Kanala atanmamış katalog')}</dt><dd>{inventory.unassignedCatalog.files} · {size(inventory.unassignedCatalog.bytes)}</dd>
        <dt>{t('Catalog beyond the 200-channel display limit','200 kanal görüntüleme sınırını aşan katalog')}</dt><dd>{inventory.channelOverflowCatalog.files} · {size(inventory.channelOverflowCatalog.bytes)}</dd>
      </dl>
      {#if inventory.producerChannels.length}
        <details>
          <summary>{t('Show producer channels','Üretici kanalları göster')} ({inventory.producerChannels.length})</summary>
          {#each inventory.producerChannels as channel (channel.channelId)}<p class="hint"><code>{channel.channelId}</code> · {channel.usage.files} · {size(channel.usage.bytes)}</p>{/each}
        </details>
      {:else}
        <p class="hint">{t('No catalog producer-channel groups were reported.','Katalog için üretici kanal grubu bildirilmedi.')}</p>
      {/if}
      <h3>{t('Catalog by media type','Medya türüne göre katalog')}</h3>
      {#each inventory.byType as item (item.name)}<p class="hint">{item.name} · {item.usage.files} · {size(item.usage.bytes)}</p>{/each}
      {#if inventory.byRole.length}
        <h3>{t('Catalog by role','Role göre katalog')}</h3>
        {#each inventory.byRole as item (item.name)}<p class="hint">{item.name} · {item.usage.files} · {size(item.usage.bytes)}</p>{/each}
      {/if}
    {:else if !inventoryBusy&&!error&&enabled}
      <p class="hint" role="status">{t('No inventory report loaded. Select Inspect to start a read-only scan.','Henüz envanter raporu yüklenmedi. Salt okunur taramayı başlatmak için İncele seçeneğini kullanın.')}</p>
    {:else if !enabled}
      <p class="hint" role="status">{t('Inventory inspection is disabled for this view.','Bu görünümde envanter incelemesi devre dışı.')}</p>
    {/if}
    <button class="secondary" disabled={!enabled||busy||inventoryBusy} onclick={inspectRenders} data-testid="render-storage-inspect">{t('Inspect retained render sections','Saklanan render bölümlerini incele')}</button>
    {#if renders&&enabled}
      <p class="hint">{t('Logical staging bytes include retained incomplete files; not reclaimable physical disk space. No automatic deletion of uncertain files.','Mantıksal geçici dosya boyutu, korunan eksik dosyaları da içerir; geri kazanılabilir fiziksel alan değildir. Belirsiz dosyalar otomatik silinmez.')}</p>
      <dl data-testid="render-storage-summary">
        <dt>{t('Logical staging / quota','Mantıksal geçici alan / kota')}</dt><dd>{size(renders.logical_bytes)} / {size(renders.quota_bytes)}</dd>
        <dt>{t('Logical quota remaining','Kalan mantıksal kota')}</dt><dd>{size(renders.available_bytes)}</dd>
        <dt>{t('Physical free / reserve','Fiziksel boş alan / rezerv')}</dt><dd>{size(renders.free_bytes)} / {size(renders.reserve_bytes)}</dd>
        <dt>{t('Extra per-stage headroom','Aşama başına ek çalışma payı')}</dt><dd>{size(renders.scratch_headroom_bytes)}</dd>
      </dl>
    {/if}
    <button class="secondary" disabled={!enabled||busy||inventoryBusy} onclick={inspectProxies}>{t('Inspect proxy quota and cleanup candidates','Proxy kotasını ve temizlik adaylarını incele')}</button>
    {#if proxies&&enabled}
      <p class="hint">{t('Read-only preview, not permission to delete. Protected or uncertain items remain untouched.','Salt okunur önizleme, silme izni değildir. Korunan veya belirsiz öğelere dokunulmaz.')}</p>
      <p class="hint">{t('Explicit offline maintenance is available through vod-maintenance proxy-gc. Stop Core first; provide the exact data ID, producer asset ID and SHA-256. Preview again with the exclusive lock before confirming. No automatic deletion.','Açık onaylı çevrimdışı bakım vod-maintenance proxy-gc ile yapılabilir. Önce Core’u kapatın; kesin veri kimliği, üretici medya kimliği ve SHA-256 gerekir. Onaydan önce kilit altında yeniden önizleyin. Otomatik silme yoktur.')}</p>
      <dl>
        <dt>{t('Proxy usage / quota','Proxy kullanımı / kota')}</dt><dd>{size(proxies.accounted_bytes)} / {size(proxies.quota_bytes)}</dd>
        <dt>{t('Cleanup candidates','Temizlik adayları')}</dt><dd>{proxies.candidate_count} · {size(proxies.candidate_bytes)}</dd>
        <dt>{t('Protected','Korunan')}</dt><dd>{proxies.protected_count}</dd>
      </dl>
      {#if !proxies.accounting_complete||!proxies.references_complete}<p class="warning-text">{t('Incomplete scan: do not delete.','Tarama eksik: silmeyin.')}</p>{/if}
      {#each proxies.entries as entry (entry.job_id)}<p class="hint">{entry.asset_id||entry.job_id} · {size(entry.bytes)} · {entry.status} {entry.reasons.map(proxyReasonLabel).join(', ')}</p>{/each}
      {#if proxies.entries_truncated}<p class="hint">{t('More records exist.','Daha fazla kayıt var.')}</p>{/if}
    {/if}
  </div>
</section>
