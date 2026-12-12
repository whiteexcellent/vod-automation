<script lang="ts">
  import { onMount, untrack } from 'svelte'
  import type { Asset, Channel, Health } from './api'
  import { ApiError } from './api'
  import { overlayRange, validOverlayName } from './extra-jobs'
  import ChatTemplateEditor from './ChatTemplateEditor.svelte'
  import { validChatTemplate } from './chat-template'
  import type { ChatTemplate } from './chat-template'
  import {adminFetch,adminSession} from './admin-session.ts'
  import {eligibleMediaAssets} from './multitrack'
  import {chatArchiveScope,chatAlignmentKey,chatRangeKey,readChatExport} from './chat-archive.ts'
  import type {ChatArchiveRange} from './chat-archive.ts'

  let { lang, online, demo, health, channels, assets, selectedVideo, submitting, moreAssets, loadAssets, submit }: {
    lang: 'tr' | 'en'; online: boolean; demo: boolean; health: Health | null; channels: Channel[];
    assets: Asset[]; selectedVideo: string; submitting: boolean; moreAssets: boolean;
    loadAssets: () => Promise<void>; submit: (kind: 'chat_overlay', payload: unknown) => Promise<void>
  } = $props()
  const t = (en: string, tr: string) => lang === 'tr' ? tr : en
  let admin = $state(adminSession.view())
  const scopeKey = $derived(!demo&&online?chatArchiveScope(health?.data_id??'',health?.instance_id??'',admin):'')
  const can = (key: string) => !!scopeKey && health?.capabilities[key]?.available === true
  const canRead = $derived(can('chat_export') || can('chat_import') || can('chat_archive'))
  type Cursor = { timestamp_ms: number; id: string }
  type ChatMessage = {
    channel: string; message_id: string; user_id?: string; username: string; content: string
    timestamp: string; source: 'imported' | 'official_webhook'; offset_ms: number
  }
  type Coverage = { observed_count: number; first?: string; last?: string; complete: boolean; reason: string; unobserved_ranges?:{start:string;end:string;reason:string}[];gap_threshold_ms?:number;truncated?:boolean; official_count?:number;imported_count?:number;other_source_count?:number;interior_gap_count?:number;omitted_interior_gaps?:number;unobserved_ms?:number }
  type Stream = { channel: string; broadcaster_id: string; title: string; started_at: string; ended_at?: string; end_source?: string; last_observed: string; vod_status: string }
  type ImportResult = { inserted: number; duplicates: number; lines: number; failed_line?: number }
  type Range = ChatArchiveRange
  type Scope = {key:string;dataId:string;instanceId:string;signal:AbortSignal}

  const localInput = (date: Date) => {
    const local = new Date(date.getTime() - date.getTimezoneOffset() * 60000)
    return local.toISOString().slice(0, 23)
  }
  let slug = $state('')
  let start = $state(localInput(new Date(Date.now() - 86400_000)))
  let end = $state(localInput(new Date()))
  let filter = $state<Range | null>(null)
  let username = $state('')
  let contains = $state('')
  let coverage = $state<Coverage | null>(null)
  let overlayAsset = $state('')
  let overlayName = $state('chat-overlay.mp4')
  let alignment = $state(''),review = $state(0),archiveScope = $state('')
  let reviewSerial=0
  let template = $state<ChatTemplate|null>(null)
  const videoAssets = $derived(eligibleMediaAssets(assets,'video'))
  const overlaySource=$derived(videoAssets.find(a=>a.id===overlayAsset))
  const overlaySourceProof=$derived(scopeKey&&overlaySource?JSON.stringify([scopeKey,overlaySource.id,overlaySource.sha256,overlaySource.bytes,overlaySource.role??null]):'')
  const overlayInterval = $derived(overlayRange(slug, start, end))
  const matchingCoverage = $derived(!!scopeKey && scopeKey===archiveScope && !!overlayInterval && !!filter && !!coverage &&
    filter.channel === overlayInterval.channel && filter.start === overlayInterval.start && filter.end === overlayInterval.end)
  const alignmentKey = $derived(matchingCoverage&&overlayInterval?chatAlignmentKey(scopeKey,overlayInterval,review,overlayAsset,assets,template):'')
  const aligned = $derived(!!alignmentKey&&alignment===alignmentKey)
  const overlayValid = $derived(!!overlayInterval && matchingCoverage && aligned &&
    videoAssets.some(a => a.id === overlayAsset) && validOverlayName(overlayName) && (template===null||validChatTemplate(template)))
  let messages = $state<ChatMessage[]>([])
  let cursor = $state<Cursor | null>(null)
  let pageNumber = $state(0)
  let streams = $state<Stream[]>([])
  let busy = $state(false)
  let streamsBusy = $state(false)
  let importBusy = $state(false)
  let importInput: HTMLInputElement | undefined = $state()
  let queuedInput: HTMLInputElement | undefined = $state()
  let importer: AbortController | undefined
  let archiveLife = new AbortController(),exporter:AbortController|undefined
  let exporting=$state(false)
  const downloads=new Map<string,ReturnType<typeof setTimeout>>()
  let note = $state('')
  let error = $state('')
  let active = true
  function formatTime(value: string) {
    return new Date(value).toLocaleString(lang, {year:'numeric', month:'2-digit', day:'2-digit', hour:'2-digit', minute:'2-digit', second:'2-digit', fractionalSecondDigits:3})
  }
  function offset(ms: number) {
    const seconds = Math.floor(ms / 1000)
    return [Math.floor(seconds / 3600), Math.floor(seconds / 60) % 60, seconds % 60].map(n => String(n).padStart(2,'0')).join(':') + '.' + String(ms % 1000).padStart(3,'0')
  }
  function range(): Range | null {
    const channel = slug.trim().toLowerCase()
    const s = new Date(start), e = new Date(end)
    if (!/^[a-z0-9_][a-z0-9_-]{0,24}$/.test(channel) || !Number.isFinite(s.getTime()) ||
      !Number.isFinite(e.getTime()) || e <= s || e.getTime() - s.getTime() > 31 * 86400_000) {
      error = t('Enter a valid channel and positive time range of at most 31 days.', 'Geçerli bir kanal ve en fazla 31 günlük pozitif zaman aralığı girin.')
      return null
    }
    return { channel, start: s.toISOString(), end: e.toISOString(), username, text:contains }
  }
  const query = (r: Range, filtered=true) => {
    const q=new URLSearchParams({channel:r.channel,start:r.start,end:r.end})
    if(filtered&&r.username)q.set('username',r.username)
    if(filtered&&r.text)q.set('text',r.text)
    return q
  }
  function scope():Scope|null {
    return scopeKey&&health?.data_id&&health.instance_id?{key:scopeKey,dataId:health.data_id,instanceId:health.instance_id,signal:archiveLife.signal}:null
  }
  function current(s:Scope){return active&&!s.signal.aborted&&online&&!demo&&s.key===scopeKey&&s.key===chatArchiveScope(health?.data_id??'',health?.instance_id??'',adminSession.view())}
  function headers(s:Scope){return {'X-VOD-Data-ID':s.dataId,'X-VOD-Instance-ID':s.instanceId}}
  async function get<T>(url: string,s:Scope): Promise<T> {
    const response = await adminFetch('/api/v1' + url, {headers:headers(s),cache:'no-store',signal:AbortSignal.any([s.signal,AbortSignal.timeout(15_000)])})
    if (!response.ok) {
      const body = await response.json().catch(() => null)
      throw new ApiError(response.status, body?.error || `HTTP ${response.status}`)
    }
    const body=await response.json() as T
    if(!current(s))throw new DOMException('Archive scope changed','AbortError')
    return body
  }
  function fail(err: unknown) { error = err instanceof Error ? err.message : String(err) }
  function clearArchive() {
    // A failed refresh or partially committed import must not leave previous
    // coverage eligible for confirming a new overlay.
    filter = null; coverage = null; messages = []; cursor = null; pageNumber = 0; alignment = ''; review=0; archiveScope=''
  }
  function clearScope(){
    archiveLife.abort();archiveLife=new AbortController();importer?.abort();exporter?.abort()
    importer=undefined;exporter=undefined;busy=false;streamsBusy=false;importBusy=false;exporting=false
    clearArchive();streams=[];error='';note='';overlayAsset='';slug='';username='';contains=''
    for(const [url,timer] of downloads){clearTimeout(timer);URL.revokeObjectURL(url)}downloads.clear()
  }
  function acceptCoverage(value:Coverage,s:Scope){coverage=value;archiveScope=s.key;review=++reviewSerial;alignment=''}
  async function loadChat(next = false) {
    const selected=scope()
    if (!selected||busy || importBusy || exporting || !canRead) return
    const r = next ? filter : range()
    if (!r || (next && (!cursor||archiveScope!==selected.key))) return
    busy = true; error = ''; note = ''
    if (!next) clearArchive()
    try {
      const q = query(r)
      q.set('limit','100')
      if (next && cursor) { q.set('after_ms', String(cursor.timestamp_ms)); q.set('after_id', cursor.id) }
      const result = await get<{ items: ChatMessage[]; next_cursor: Cursor | null }>(`/chat/messages?${q}`,selected)
      if (!current(selected)) return
      messages = result.items ?? []
      cursor = result.next_cursor
      filter = r
      archiveScope=selected.key
      pageNumber = next ? pageNumber + 1 : 1
      if (!next) {
        try {
          const result = await get<Coverage>(`/chat/coverage?${query(r,false)}`,selected)
          if (current(selected)) acceptCoverage(result,selected)
        }
        catch (err) { if(current(selected)){coverage=null;alignment='';review=0;fail(err)} }
      }
    } catch (err) { if(current(selected)){clearArchive();fail(err)} } finally { if(current(selected))busy = false }
  }
  async function queueOverlay() {
    const selected=scope(),interval=overlayInterval,previous=alignmentKey,asset=videoAssets.find(a=>a.id===overlayAsset),name=overlayName.trim()
    if (!selected||!asset||!can('chat_overlay') || submitting || busy || importBusy || exporting || !overlayValid || !interval) return
    busy=true;error=''
    try{
      const [fresh,source]=await Promise.all([get<Coverage>(`/chat/coverage?${query(interval,false)}`,selected),get<Asset>('/assets/'+asset.id,selected)])
      if(!current(selected)||alignmentKey!==previous||alignment!==previous||!overlayValid||overlayName.trim()!==name)return
      if(source.id!==asset.id||source.sha256!==asset.sha256||source.bytes!==asset.bytes||(source.role??null)!==(asset.role??null)||!eligibleMediaAssets([source],'video').length){alignment='';throw new Error(t('The selected source changed. Reload the media and confirm alignment again.','Seçili kaynak değişti. Medyayı yeniden yükleyip hizalamayı tekrar onaylayın.'))}
      if(JSON.stringify(fresh)!==JSON.stringify(coverage)){acceptCoverage(fresh,selected);note=t('Archive observations changed. Review the updated coverage and confirm alignment again.','Arşiv gözlemleri değişti. Güncel kapsamı inceleyip hizalamayı tekrar onaylayın.');return}
      alignment=''
      await submit('chat_overlay', { asset_id: asset.id, ...interval, name, ...(template===null?{}:{template:$state.snapshot(template)}) })
    }catch(err){if(current(selected)){alignment='';fail(err)}}finally{if(current(selected))busy=false}
  }
  async function loadStreams() {
    const selected=scope()
    if (!selected||!canRead || streamsBusy) return
    streamsBusy = true; error = ''
    try {
      const q = new URLSearchParams({ limit: '50' })
      const result = await get<{ items: Stream[] }>(`/streams?${q}`,selected)
      if (current(selected)) streams = result.items ?? []
    } catch (err) { if(current(selected)){streams=[];fail(err)} } finally { if(current(selected))streamsBusy = false }
  }
  function useStream(stream: Stream) {
    alignment = ''
    slug = stream.channel
    start = localInput(new Date(stream.started_at))
    end = localInput(new Date(stream.ended_at || stream.last_observed))
    note = t('The range is based on stored observations; completeness and exact synchronization are not guaranteed.', 'Aralık kayıtlı gözlemlere dayanır; eksiksizlik ve kesin senkronizasyon garanti edilmez.')
  }
  async function importChat(e: Event,queued=false) {
    const input = e.currentTarget as HTMLInputElement
    const file = input.files?.[0]
    input.value = ''
    const selected=scope()
    if (!selected||!file || importBusy || busy || exporting || submitting || !can('chat_import')) return
    if(queued&&(!can('import_chat')||file.size>2*1024*1024)){
      error=t('Queue a file up to 2 MiB or use direct import.','En fazla 2 MiB dosya seçin veya doğrudan içe aktarın.')
      return
    }
    if (file.size < 1 || file.size > 128 * 1024 * 1024 || !/\.(jsonl|ndjson)$/i.test(file.name)) {
      error = t('Choose a JSONL/NDJSON file up to 128 MiB.', 'En fazla 128 MiB boyutunda JSONL/NDJSON dosyası seçin.'); return
    }
    const controller = new AbortController(); importer = controller
    error = ''; note = ''; importBusy = true
    clearArchive()
    try {
      if(queued){
        const nonce=crypto.randomUUID().replaceAll('-','')
        const response=await adminFetch('/api/v1/chat/import/queue/'+nonce,{method:'POST',headers:{...headers(selected),'Content-Type':'application/x-ndjson'},body:file,signal:AbortSignal.any([controller.signal,selected.signal])})
        const job=await response.json().catch(()=>null)
        if(!current(selected))return
        if(!response.ok||job?.kind!=='import_chat'||typeof job.id!=='string'||!/^[0-9a-f]{32}$/.test(job.id)){
          error=t('Queue request not confirmed. Check the queue, file format and 2,000 message limit.','Kuyruk isteği doğrulanamadı. Kuyruğu, dosya biçimini ve 2.000 mesaj sınırını kontrol edin.')
          return
        }
        note=t('Chat import queued. Check the result in Queue.','Sohbet içe aktarma işi sıraya alındı. Sonucu Kuyruk ekranında kontrol edin.')+' · '+job.id.slice(0,8)
        return
      }
      const response = await adminFetch('/api/v1/chat/import', {method:'POST',headers:{...headers(selected),'Content-Type':'application/x-ndjson'},body:file,signal:AbortSignal.any([controller.signal,selected.signal])})
      const body = await response.json().catch(() => null)
      if (!current(selected)) return
      const result = (response.ok ? body : body?.result) as ImportResult | undefined
      if (result && typeof result.inserted === 'number' && typeof result.lines === 'number' && typeof result.duplicates === 'number') {
        note = t(`Processed lines: ${result.lines} · Inserted: ${result.inserted} · Duplicates: ${result.duplicates}`, `İşlenen satır: ${result.lines} · Eklenen: ${result.inserted} · Tekrar: ${result.duplicates}`)
      } else if (response.ok) {
        throw new Error('Invalid import response')
      }
      if (!response.ok) {
        error = t('Import stopped. Earlier accepted lines remain stored; correct the file and retry safely.', 'İçe aktarım durdu. Önce kabul edilen satırlar kayıtlı kaldı; dosyayı düzeltip güvenle tekrar deneyin.')
        if (result?.failed_line) error += ' ' + t(`Stopped at file line ${result.failed_line}.`, `Dosyanın ${result.failed_line}. satırında durdu.`)
        return
      }
    } catch (err) {
      if(!current(selected))return
      if(queued){
        error=t('The request was interrupted. Check Queue before submitting again.','İstek kesildi. Yeniden göndermeden önce kuyruğu kontrol edin.')
        return
      }
      error = controller.signal.aborted ?
        t('Import canceled. Earlier accepted lines may remain stored.', 'İçe aktarım iptal edildi. Önce kabul edilen satırlar kayıtlı kalmış olabilir.') :
        t('Import interrupted. Earlier accepted lines may remain stored.', 'İçe aktarım kesildi. Önce kabul edilen satırlar kayıtlı kalmış olabilir.')
    } finally { if(current(selected)&&importer===controller){importBusy=false;importer=undefined} }
  }
  async function downloadChat(){
    const selected=scope(),r=filter
    if(!selected||!r||archiveScope!==selected.key||busy||importBusy||exporting||!can('chat_export'))return
    const controller=new AbortController();exporter=controller;exporting=true;error='';note=''
    const signal=AbortSignal.any([controller.signal,selected.signal,AbortSignal.timeout(120_000)])
    try{
      const response=await adminFetch('/api/v1/chat/export?'+query(r).toString(),{headers:headers(selected),signal})
      const blob=await readChatExport(response,signal)
      signal.throwIfAborted()
      if(!current(selected)||!filter||chatRangeKey(filter)!==chatRangeKey(r)||!can('chat_export'))return
      const url=URL.createObjectURL(blob),link=document.createElement('a');link.href=url;link.download='chat.jsonl'
      downloads.set(url,setTimeout(()=>{URL.revokeObjectURL(url);downloads.delete(url)},1000));link.click()
      note=t('Complete bounded JSONL response received.','Sınırlı JSONL yanıtı eksiksiz alındı.')
    }catch(err){if(current(selected))error=controller.signal.aborted?t('Export canceled. No partial file saved.','Dışa aktarım iptal edildi. Kısmi dosya kaydedilmedi.'):t('Export interrupted or exceeds the 16 MiB browser limit. Narrow the range; no partial file saved.','Dışa aktarım kesildi veya 16 MiB tarayıcı sınırını aşıyor. Aralığı daraltın; kısmi dosya kaydedilmedi.')}
    finally{if(current(selected)&&exporter===controller){exporting=false;exporter=undefined}}
  }
  onMount(() => {const unsubscribe=adminSession.subscribe(v=>admin=v);return () => {active=false;unsubscribe();archiveLife.abort();importer?.abort();exporter?.abort();for(const [url,timer] of downloads){clearTimeout(timer);URL.revokeObjectURL(url)}downloads.clear()}})
  $effect(()=>{const key=scopeKey;untrack(()=>{clearScope();if(key){if(videoAssets.some(a=>a.id===selectedVideo))overlayAsset=selectedVideo;void loadStreams()}})})
</script>

<div class="page-heading">
  <div><div class="eyebrow">{t('Observed data', 'Gözlemlenen veriler')}</div><h1>{t('Chat archive', 'Sohbet arşivi')}</h1><p>{t('Browse stored observations, inspect coverage and import or export JSONL. Historical Kick chat retrieval is not available.', 'Kayıtlı gözlemleri inceleyin, kapsamı görün, JSONL içe veya dışa aktarın. Geçmiş Kick sohbetini API üzerinden çekmek kullanılamıyor.')}</p></div>
  <div class="heading-actions">
    <input class="hidden" bind:this={importInput} type="file" accept=".jsonl,.ndjson" onchange={importChat} />
    {#if can('import_chat')&&can('chat_import')}
      <details data-testid="queued-import">
        <summary>{t('Background import','Arka planda içe aktar')}</summary>
        <p class="hint">{t('Up to 2 MiB and 2,000 messages. The file is temporarily stored in the local job database. Canceling leaves already imported messages in the archive.','En fazla 2 MiB ve 2.000 mesaj. Dosya yerel iş veritabanında geçici olarak saklanır. İptal edilirse daha önce alınmış mesajlar arşivde kalır.')}</p>
        <input class="hidden" type="file" bind:this={queuedInput} accept=".jsonl,.ndjson" onchange={e=>importChat(e,true)}/>
        <button class="secondary" disabled={importBusy||busy||exporting||submitting} onclick={()=>queuedInput?.click()}>{t('Choose JSONL for Queue','Kuyruk için JSONL seç')}</button>
      </details>
    {/if}
    <button class="secondary" disabled={!can('chat_import') || importBusy || busy || exporting || submitting} onclick={() => importInput?.click()}>{importBusy ? t('Importing…', 'İçe aktarılıyor…') : t('Import JSONL', 'JSONL içe aktar')}</button>
    {#if importBusy}<button class="secondary" onclick={() => importer?.abort()}>{t('Cancel', 'İptal')}</button>{/if}
  </div>
</div>
{#if error}<div class="banner warning" role="alert">{error}</div>{/if}
{#if note}<div class="banner" role="status">{note}</div>{/if}
{#if !canRead}<div class="banner warning">{t('Local archive unavailable in the current mode.', 'Yerel arşiv bu modda kullanılamıyor.')}</div>{/if}
<section class="panel chat-panel">
  <div class="panel-head"><h2>{t('Archive query', 'Arşiv sorgusu')}</h2><span class="subtle">{t('Local time · max 31 days', 'Yerel saat · en fazla 31 gün')}</span></div>
  <form class="chat-form" onsubmit={e => { e.preventDefault(); void loadChat() }}>
    <label class="field">{t('Channel', 'Kanal')}<input bind:value={slug} oninput={() => alignment = ''} maxlength="25" placeholder="channel_name" list="registered-channels" /></label>
    <datalist id="registered-channels">{#each channels as channel}<option value={channel.slug}></option>{/each}</datalist>
    <label class="field">{t('From (local)', 'Başlangıç (yerel)')}<input type="datetime-local" step="0.001" bind:value={start} oninput={() => alignment = ''} /></label>
    <label class="field">{t('Until (exclusive)', 'Bitiş (hariç)')}<input type="datetime-local" step="0.001" bind:value={end} oninput={() => alignment = ''} /></label>
    <label class="field">{t('Exact username','Tam kullanıcı adı')}<input bind:value={username} maxlength="128" disabled={busy||importBusy}/></label>
    <label class="field">{t('Message contains (literal)','Mesaj içeriği (birebir)')}<input bind:value={contains} maxlength="512" disabled={busy||importBusy}/></label>
    <button class="primary" type="submit" disabled={!canRead || busy || importBusy || exporting}>{busy ? t('Loading…', 'Yükleniyor…') : t('Search', 'Sorgula')}</button>
  </form>
  <p class="hint">{t('Filters apply to the search and JSONL download, not coverage or the legacy video overlay. Case-sensitive, no wildcards.','Filtreler sorgu ve JSONL indirmeye uygulanır; kapsama veya eski video bindirmeye uygulanmaz. Büyük/küçük harfe duyarlıdır; joker karakter yoktur.')}</p>
  {#if scopeKey && archiveScope===scopeKey && coverage && filter}
    <div class="coverage-box"><div><strong>{coverage.observed_count.toLocaleString(lang)}</strong> {t('observed messages', 'gözlemlenen mesaj')}</div><div class="status-pill" data-state="needs_review">{coverage.complete ? t('Coverage confirmed by core', 'Kapsam çekirdek tarafından doğrulandı') : t('Completeness unverified', 'Eksiksizlik doğrulanmadı')}</div>
      <p>{coverage.first ? formatTime(coverage.first) : '—'} → {coverage.last ? formatTime(coverage.last) : '—'}</p>
      <p class="hint">{coverage.reason}</p><p class="hint">{t('Coverage is a separate unfiltered archive observation; pages and the later render may read newer data.','Kapsam ayrı ve filtresiz bir arşiv gözlemidir; sayfalar ve sonraki render daha yeni veri okuyabilir.')}</p>
      {#if typeof coverage.official_count==='number'}<p class="hint">{t('Signed webhook observations','İmzalı webhook gözlemleri')}: {coverage.official_count.toLocaleString(lang)} · {t('Imported','İçe aktarılan')}: {(coverage.imported_count??0).toLocaleString(lang)} · {t('Other provenance','Diğer kaynak')}: {(coverage.other_source_count??0).toLocaleString(lang)}</p>{/if}
      {#if typeof coverage.unobserved_ms==='number'}<p class="hint">{t('Time without observations (not proof of lost chat)','Gözlemsiz süre (kayıp sohbet kanıtı değil)')}: {(coverage.unobserved_ms/60000).toLocaleString(lang,{maximumFractionDigits:2})} {t('min','dk')} · {t('Interior gaps','İç aralıklar')}: {coverage.interior_gap_count??0} · {t('Omitted from list','Listede gösterilmeyen')}: {coverage.omitted_interior_gaps??0}</p>{/if}
      {#if coverage.unobserved_ranges?.length}<details><summary>{t('Intervals without observations (not proven missing)','Gözlem olmayan aralıklar (kayıp olduğu kanıtlanmadı)')}</summary>{#each coverage.unobserved_ranges as gap}<p class="hint">{formatTime(gap.start)} → {formatTime(gap.end)} · {gap.reason}</p>{/each}{#if coverage.truncated}<p>{t('More intervals exist; narrow the selected range.','Daha fazla aralık var; seçili zaman aralığını daraltın.')}</p>{/if}</details>{/if}
    </div>
  {/if}
  {#if scopeKey && archiveScope===scopeKey && filter}
    {#if can('chat_export')}
      <p class="hint warning-text">{t('JSONL contains usernames, message text, IDs and timestamps. Review the filter and keep the downloaded file private.','JSONL dosyasında kullanıcı adları, mesajlar, kimlikler ve zaman bilgileri bulunur. Filtreyi kontrol edin ve dosyayı gizli tutun.')}</p>
    {/if}
    <div class="panel-head"><div><strong>{filter.channel}</strong><small>{formatTime(filter.start)} → {formatTime(filter.end)} · {t('Page', 'Sayfa')} {pageNumber}</small></div>
      {#if can('chat_export')}<button class="secondary" disabled={exporting||busy||importBusy} onclick={downloadChat}>{exporting?t('Exporting…','Dışa aktarılıyor…'):t('Download JSONL','JSONL indir')}</button>{#if exporting}<button class="secondary" onclick={()=>exporter?.abort()}>{t('Cancel export','Dışa aktarımı iptal et')}</button>{/if}{/if}
    </div>
    {#if can('chat_export')}<p class="hint">{t('Browser download limit: 16 MiB. Narrow the range if exceeded; Core export has a separate 128 MiB limit.','Tarayıcı indirme sınırı: 16 MiB. Aşılırsa aralığı daraltın; Core dışa aktarımının ayrı 128 MiB sınırı vardır.')}</p>{/if}<div class="chat-messages">
      {#each messages as m (m.message_id)}
        <div class="chat-row"><span class="subtle tabular">{offset(m.offset_ms)}</span><div><strong>{m.username || '—'}</strong> <span class="subtle">{m.source === 'imported' ? t('Imported', 'İçe aktarılan') : t('Official webhook', 'Resmî webhook')}</span><p>{m.content}</p></div></div>
      {:else}<div class="empty">{t('No observed messages in this range. This does not prove that chat was silent.', 'Bu aralıkta gözlemlenen mesaj yok. Bu, sohbetin sessiz kaldığını kanıtlamaz.')}</div>{/each}
    </div>
    {#if cursor}<button class="secondary load-more" disabled={busy || importBusy || exporting || !canRead} onclick={() => loadChat(true)}>{t('Next page', 'Sonraki sayfa')}</button>{/if}
  {:else}<div class="empty">{t('Choose a channel and time range.', 'Kanal ve zaman aralığı seçin.')}</div>{/if}
</section>

<section class="panel chat-panel">
  <div class="panel-head"><div><h2>{t('Render chat overlay', 'Sohbeti videoya bindir')}</h2><small>{t('Default or custom template · new MP4', 'Varsayılan veya özel şablon · yeni MP4')}</small></div></div>
  <div class="stack-form">
    <p class="hint">{t('Uses the explicit channel and start/end above. The start is aligned to the first frame of the selected video. Chat beyond the video duration is omitted; export uses the default or selected custom template.','Yukarıdaki açık kanal ve başlangıç/bitiş aralığını kullanır. Başlangıç, seçili videonun ilk karesine hizalanır. Video süresini aşan sohbet atlanır; varsayılan veya seçilen özel şablon kullanılır.')}</p>
    <p class="hint warning-text">{t('Observed messages only. Coverage and synchronization are not independently verified. The original video is preserved; rendering re-encodes the output.', 'Yalnızca gözlemlenen mesajlar. Kapsam ve senkronizasyon bağımsız olarak doğrulanmamıştır. Kaynak korunur; çıktı yeniden kodlanır.')}</p>
    {#if !can('chat_overlay')}<p class="hint">{health?.capabilities.chat_overlay?.reason || t('Chat overlay is unavailable in the current mode.', 'Sohbet bindirme bu modda kullanılamıyor.')}</p>{/if}
    <label class="field">{t('Overlay video', 'Bindirme videosu')}<select bind:value={overlayAsset} onchange={() => alignment = ''} disabled={!can('chat_overlay') || submitting || busy}><option value="">{t('Select video', 'Video seç')}</option>{#each videoAssets as asset (asset.id)}<option value={asset.id}>{asset.name}</option>{/each}</select></label>
    {#if moreAssets}<button class="quiet" disabled={!can('chat_overlay') || submitting} onclick={loadAssets}>{t('Load more media', 'Daha fazla medya yükle')}</button>{/if}
    <label class="field">{t('Overlay output name', 'Bindirme çıktı adı')}<input bind:value={overlayName} maxlength="180" disabled={!can('chat_overlay') || submitting} /></label>
    <ChatTemplateEditor {lang} assetID={overlaySource?.id??''} sourceProof={overlaySourceProof} value={template} disabled={!can('chat_overlay')||submitting||busy} onChange={v=>{template=v;alignment=''}}/>
    {#if !overlayInterval}<p class="hint">{t('Set a valid overlay range between 10 ms and 99 hours.', '10 ms ile 99 saat arasında geçerli bir bindirme aralığı ayarlayın.')}</p>
    {:else if !matchingCoverage}<p class="hint">{t('Search the exact selected range to inspect coverage before rendering.', 'Bindirmeden önce kapsamı incelemek için seçili aralığı sorgulayın.')}</p>
    {:else}<p class="hint">{overlayInterval.channel} · {formatTime(overlayInterval.start)} → {formatTime(overlayInterval.end)} · {coverage?.observed_count ?? 0} {t('observed messages', 'gözlemlenen mesaj')}</p>{/if}
    <label class="check-label"><input type="checkbox" checked={aligned} onchange={e=>alignment=e.currentTarget.checked?alignmentKey:''} disabled={!can('chat_overlay') || submitting || busy || importBusy || exporting || !alignmentKey} />{t('I confirm this start is the video’s time zero and understand the coverage limitation.', 'Bu başlangıcın videonun sıfır noktası olduğunu ve kapsam sınırını anladığımı onaylıyorum.')}</label>
    <button class="primary" disabled={!can('chat_overlay') || submitting || busy || importBusy || exporting || !overlayValid} onclick={queueOverlay}>{t('Queue chat overlay', 'Sohbet bindirmeyi kuyruğa al')}</button>
  </div>
</section>

<section class="panel chat-panel">
  <div class="panel-head"><div><h2>{t('Stream observations', 'Yayın gözlemleri')}</h2><small>{t('Stored observations only; not a real-time live status.', 'Yalnızca kayıtlı gözlemler; anlık canlı yayın durumu değil.')}</small></div><button class="secondary" disabled={!canRead || streamsBusy} onclick={loadStreams}>{t('Refresh', 'Yenile')}</button></div>
  {#each streams as stream (stream.channel + stream.started_at)}
    <div class="stream-row"><div><strong>{stream.channel} · {stream.title || t('Untitled stream', 'Başlıksız yayın')}</strong><small>{t('Start', 'Başlangıç')}: {formatTime(stream.started_at)} · {t('Last observed', 'Son gözlem')}: {formatTime(stream.last_observed)}</small><small>{stream.ended_at ? (stream.end_source === 'signed_webhook' ? t('Signed end', 'İmzalı bitiş') : t('Observed offline bound', 'Çevrimdışı gözlem sınırı')) + ': ' + formatTime(stream.ended_at) : t('End unknown', 'Bitiş bilinmiyor')} · {t('VOD status unverified', 'VOD durumu doğrulanmadı')}</small></div><button class="secondary" onclick={() => useStream(stream)} disabled={!canRead}>{t('Use range', 'Aralığı kullan')}</button></div>
  {:else}<div class="empty">{t('No stored stream observations.', 'Kayıtlı yayın gözlemi yok.')}</div>{/each}
</section>
<details class="panel import-help"><summary>{t('JSONL import format', 'JSONL içe aktarma biçimi')}</summary><p>{t('One JSON object per line. Keep IDs as strings and use ISO 8601 timestamps. Imports are deduplicated, but accepted earlier lines remain on a later error.', 'Her satır bir JSON nesnesi. Kimlikleri metin, zamanları ISO 8601 olarak tutun. Tekrarlar ayıklanır ancak sonraki bir hata önceki kabul edilen satırları geri almaz.')}</p><pre>{JSON.stringify({ channel: 'example', message_id: 'message-1', user_id: '123456789012345678', username: 'viewer', content: 'Hello', timestamp: '2026-01-01T20:00:00Z', source: 'imported' })}</pre></details>
