<script lang="ts">
  import { onMount, untrack } from 'svelte'
  import { api, ApiError } from './api'
  import type { Asset, Channel, Health, Workflow, YouTubeAccount } from './api'
  import { blankWorkflowDraft, buildWorkflowRequest, connectedAccount, thumbnailEligible, resumeAction } from './workflow-form'
  import type { AccountStatus, DraftResult, WorkflowRequest } from './workflow-form'

  let { lang, online, demo, health, channels, assets, refreshKey, onChanged }: { lang: 'tr' | 'en'; online: boolean; demo: boolean; health: Health | null; channels: Channel[]; assets: Asset[]; refreshKey: string; onChanged: () => void } = $props()
  const t = (en: string, tr: string) => lang === 'tr' ? tr : en
  const can = (kind: string) => !demo && online && health?.capabilities[kind]?.available === true
  const allowed = $derived(can('vod_workflows'))
  const ytAllowed = $derived(can('youtube_upload'))
  const coreIdentity = $derived(health?.instance_id || 'local-core')
  const scope = $derived(online && !demo ? coreIdentity : '')
  const registered = $derived(channels.filter(c => c.platform === 'kick'))
  const thumbnails = $derived(assets.filter(thumbnailEligible))
  let draft = $state(blankWorkflowDraft())
  let authorizationKey = $state('')
  const formKey = $derived(JSON.stringify(draft))
  const authorized = $derived(authorizationKey !== '' && authorizationKey === formKey)
  let clock = $state(Date.now())
  const validated = $derived(buildWorkflowRequest(draft, clock))
  const downloadKind = $derived(draft.hls ? 'media_hls_download' : 'media_download')
  let items = $state<Workflow[]>([]), cursor = $state(''), loading = $state(false), listCurrent = $state(false)
  let accounts = $state<YouTubeAccount[]>([]), accountsLoaded = $state(false), accountsLoading = $state(false)
  let status = $state<AccountStatus | null>(null), statusLoading = $state(false)
  const selected = $derived(accounts.find(a => a.id === draft.account))
  const accountReady = $derived(ytAllowed && accountsLoaded && !accountsLoading && !statusLoading && connectedAccount(status, selected, clock))
  const matching = $derived(items.find(w => w.spec.channel === draft.channel && w.spec.source_id === draft.sourceID.trim()))
  let busy = $state(false), note = $state(''), listError = $state(''), accountError = $state('')
  let uncertain = $state<{ key: string; payload: WorkflowRequest; instance: string } | null>(null)
  const retrying = $derived(uncertain?.key === formKey)
  const valid = $derived(authorized && validated.ok && (!uncertain || retrying) && registered.some(c => c.slug === draft.channel) && can(downloadKind) && (!draft.account || accountReady && (!draft.thumb || thumbnails.some(a => a.id === draft.thumb))))
  let alive = true, listSerial = 0, accountSerial = 0, statusSerial = 0, actionSerial = 0, reloadQueued = false

  function changed() { authorizationKey = ''; note = '' }
  function message(e: unknown) { return e instanceof Error ? e.message : String(e) }
  function restoreRetry() {
    if (uncertain && !busy) { draft = JSON.parse(uncertain.key); authorizationKey = ''; note = '' }
  }
  function dismissRetry() {
    if (!busy && uncertain && confirm(t('Have you checked the original source and its workflow? Clearing this local retry record does not cancel or delete anything in Core.', 'Özgün kaynağı ve iş akışını kontrol ettiniz mi? Bu yerel tekrar kaydını temizlemek çekirdekte hiçbir şeyi iptal etmez veya silmez.'))) {
      uncertain = null; authorizationKey = ''; note = ''
    }
  }

  async function load(more = false) {
    if (!scope || !alive) return
    if (loading || busy) { if (!more) reloadQueued = true; return }
    if (more && !cursor) return
    const serial = ++listSerial, key = scope
    loading = true; listError = ''
    try {
      const page = await api.workflows(more ? cursor : '')
      if (!alive || key !== scope || serial !== listSerial) return
      if (!Array.isArray(page.items) || typeof page.next_cursor !== 'string') throw new Error(t('Invalid workflow list response', 'Geçersiz iş akışı listesi yanıtı'))
      items = more ? [...items, ...page.items.filter(w => !items.some(x => x.id === w.id))] : page.items
      cursor = page.next_cursor; listCurrent = true
    } catch (e) {
      if (alive && key === scope && serial === listSerial) { listCurrent = false; listError = message(e) }
    } finally {
      if (serial === listSerial) {
        loading = false
        if (reloadQueued && alive) { reloadQueued = false; void load() }
      }
    }
  }

  async function loadAccounts() {
    if (!scope || !ytAllowed || !alive || accountsLoading) return
    const serial = ++accountSerial, key = scope
    accountsLoading = true; accountsLoaded = false; accountError = ''; status = null
    statusSerial++; statusLoading = false
    try {
      const result = await api.youtubeAccounts()
      if (!alive || key !== scope || serial !== accountSerial || !ytAllowed) return
      if (!Array.isArray(result.items)) throw new Error(t('Invalid account list response', 'Geçersiz hesap listesi yanıtı'))
      accounts = result.items; accountsLoaded = true
    } catch (e) {
      if (alive && key === scope && serial === accountSerial) { accounts = []; accountError = message(e) }
    } finally { if (serial === accountSerial) accountsLoading = false }
  }

  async function refreshStatus(id = draft.account) {
    if (!scope || !ytAllowed || !accountsLoaded || !id || !accounts.some(a => a.id === id)) return
    const serial = ++statusSerial, key = scope
    status = null; statusLoading = true; accountError = ''
    try {
      const response = await fetch(`/api/v1/youtube/accounts/${encodeURIComponent(id)}/status`, { cache: 'no-store', credentials: 'same-origin', signal: AbortSignal.timeout(15000) })
      if (!response.ok) throw new Error(`HTTP ${response.status}`)
      const result: AccountStatus = await response.json()
      if (!alive || serial !== statusSerial || key !== scope || id !== draft.account || !ytAllowed) return
      if (result?.account?.id !== id || result.account.channel_id !== selected?.channel_id || typeof result.status !== 'string' || typeof result.busy !== 'boolean') throw new Error(t('Selected account status could not be verified', 'Seçilen hesabın durumu doğrulanamadı'))
      status = result; clock = Date.now()
    } catch (e) {
      if (alive && serial === statusSerial && key === scope && id === draft.account) accountError = message(e)
    } finally { if (serial === statusSerial) statusLoading = false }
  }

  $effect(() => {
    const instance = coreIdentity, inDemo = demo; scope
    untrack(() => {
      listSerial++; actionSerial++; reloadQueued = false; loading = false; busy = false
      items = []; cursor = ''; listCurrent = false; listError = ''; note = ''; authorizationKey = ''
      if (inDemo || uncertain?.instance !== instance) uncertain = null
    })
  })
  $effect(() => { refreshKey; if (scope) untrack(() => { void load() }) })
  $effect(() => {
    const key = scope, enabled = ytAllowed
    untrack(() => {
      accountSerial++; statusSerial++; accounts = []; accountsLoaded = false; accountsLoading = false; status = null; statusLoading = false; accountError = ''
      if (key && enabled) void loadAccounts()
    })
  })
  $effect(() => {
    const id = draft.account, loaded = accountsLoaded, key = scope, enabled = ytAllowed
    untrack(() => {
      statusSerial++; status = null; statusLoading = false
      if (id && loaded && key && enabled) void refreshStatus(id)
    })
  })
  onMount(() => {
    const timer = setInterval(() => { clock = Date.now() }, 5000)
    return () => { alive = false; clearInterval(timer); listSerial++; actionSerial++; accountSerial++; statusSerial++ }
  })

  function draftError(result: DraftResult) {
    if (result.ok) return ''
    switch (result.error) {
      case 'channel': return t('Select a registered Kick channel.', 'Kayıtlı bir Kick kanalı seçin.')
      case 'source': return t('Enter a stable source ID and valid source title.', 'Sabit kaynak kimliği ve geçerli kaynak başlığı girin.')
      case 'time': return t('Choose a completed broadcast (since 2000, at most 7 days).', 'Tamamlanmış bir yayın seçin (2000 sonrası, en fazla 7 gün).')
      case 'url': return t('Use an authorized HTTPS media URL without credentials, query or fragment; select HLS for a supported manifest.', 'Kimlik bilgisi, sorgu veya parça içermeyen izinli HTTPS medya bağlantısı kullanın; desteklenen manifest için HLS seçin.')
      case 'name': return t('Enter a valid media file name with the required extension.', 'Gerekli uzantıya sahip geçerli bir medya dosyası adı girin.')
      case 'upload': return t('Select an account and explicitly answer the audience question.', 'Hesap seçin ve hedef kitle sorusunu açıkça yanıtlayın.')
      case 'title': return t('Use {source_title}, {channel}, {date}; the rendered title must be 1–100 characters without < or >.', 'Şablonda {source_title}, {channel}, {date} kullanın; sonuç < veya > içermeyen 1–100 karakter olmalıdır.')
    }
  }

  async function create() {
    const checked = buildWorkflowRequest(draft, Date.now())
    if (!allowed || busy || loading || !valid || !checked.ok || (draft.account && !connectedAccount(status, selected, Date.now()))) return
    const key = scope, snapshotKey = formKey, serial = ++actionSerial
    const payload = retrying && uncertain ? uncertain.payload : checked.payload
    const summary = `${payload.channel} / ${payload.source_id}`
    const question = payload.account_id
      ? t(`Queue this authorized source and then upload privately to ${selected?.label}?\n${summary}\n${checked.uploadTitle}`, `Bu izinli kaynak kuyruğa alınıp ardından ${selected?.label} hesabına özel (private) yüklensin mi?\n${summary}\n${checked.uploadTitle}`)
      : t(`Queue this authorized completed VOD?\n${summary}`, `Bu izinli tamamlanmış VOD kuyruğa alınsın mı?\n${summary}`)
    if (!confirm(question)) return
    busy = true; note = ''
    // A disconnect can invalidate the in-flight response before the HTTP call
    // settles. Retain the exact attempted request until an outcome is known.
    uncertain = { key: snapshotKey, payload, instance: coreIdentity }
    try {
      const out = await api.createWorkflow(payload)
      if (!alive || key !== scope || serial !== actionSerial) return
      items = [out, ...items.filter(x => x.id !== out.id)]
      uncertain = null; authorizationKey = ''
      note = t('Workflow returned by Core. An exact source retry returns the original job; a changed policy is refused.', 'Çekirdek iş akışını döndürdü. Aynı kaynak ve ayarlarla tekrar istek mevcut işi döndürür; değiştirilmiş ayarlar reddedilir.')
      onChanged()
    } catch (e) {
      if (!alive || key !== scope || serial !== actionSerial) return
      if (e instanceof ApiError && e.status === 409) {
        uncertain = null
        note = t('Conflict: a source with changed settings may already exist, or the account is not currently verified. Refresh and inspect the existing source; do not change its ID to bypass the conflict.', 'Çakışma: farklı ayarlarla kayıtlı bir kaynak olabilir veya hesap şu anda doğrulanmamıştır. Yenileyip mevcut kaynağı inceleyin; çakışmayı aşmak için kimliği değiştirmeyin.') + ' ' + message(e)
        if (draft.account) void refreshStatus()
      } else if (!(e instanceof ApiError) || e.status >= 500) {
        note = t('Result uncertain. Refresh the list or explicitly retry the same request and source ID. Do not create a second source ID.', 'Sonuç belirsiz. Listeyi yenileyin veya aynı kaynak kimliği ve aynı isteği açıkça tekrar gönderin. İkinci bir kaynak kimliği oluşturmayın.') + ' ' + message(e)
      } else { uncertain = null; note = message(e) }
    } finally {
      if (serial === actionSerial) { busy = false; reloadQueued = false; if (alive) void load() }
    }
  }

  function cancelable(w: Workflow) {
    const active = (state: string | undefined) => ['queued', 'running', 'waiting_space', 'needs_review'].includes(state || '')
    return !w.canceled && (active(w.download_state) || active(w.upload_state) || (!!w.spec.account_id && w.download_state === 'succeeded' && !w.upload_job_id && !w.error))
  }
  async function cancel(w: Workflow) {
    if (!allowed || !listCurrent || loading || busy || !cancelable(w) || !confirm(t('Cancel this chain and request active work to stop? Completed external effects are retained.', 'Zincir iptal edilip çalışan işin durması istensin mi? Tamamlanan dış işlemler korunur.'))) return
    const serial = ++actionSerial, key = scope
    busy = true; note = ''
    try {
      const result = await api.cancelWorkflow(w.id)
      if (!alive || serial !== actionSerial || key !== scope) return
      items = items.map(x => x.id === w.id ? result : x); onChanged()
    } catch (e) { if (alive && serial === actionSerial && key === scope) note = message(e) }
    finally { if (serial === actionSerial) { busy = false; reloadQueued = false; if (alive) void load() } }
  }

  async function resume(w: Workflow, stage: 'download' | 'upload') {
    const jobID = stage === 'download' ? w.download_job_id : w.upload_job_id
    const action = resumeAction(stage, stage === 'download' ? w.download_state : w.upload_state, w.canceled)
    // HLS is persisted in the actual workflow spec; the API's shared summary type omits it.
    const hls = (w.spec as Workflow['spec'] & { hls?: boolean }).hls
    const kind = stage === 'upload' ? 'youtube_upload' : hls ? 'media_hls_download' : 'media_download'
    if (!allowed || !listCurrent || loading || busy || !jobID || !action || !can(kind)) return
    const question = action === 'reconcile'
      ? t('Ask Core to verify and reconcile an already completed local file? This will not start another download.', 'Çekirdek tamamlanmış yerel dosyayı doğrulayıp uzlaştırsın mı? Bu işlem yeni bir indirme başlatmaz.')
      : action === 'checkpoint'
        ? t('Ask Core to resume the existing verified upload checkpoint? A new upload is not allowed for this review.', 'Çekirdek mevcut doğrulanmış yükleme kontrol noktasından devam etsin mi? Bu inceleme için yeni yükleme başlatılamaz.')
        : t('Ask Core to resume the existing job after resolving storage? Core checks whether a safe retry is possible.', 'Depolama sorunu çözüldükten sonra çekirdek mevcut işi sürdürsün mü? Güvenli tekrarın mümkün olup olmadığını çekirdek kontrol eder.')
    if (!confirm(question)) return
    const serial = ++actionSerial, key = scope
    busy = true; note = ''
    try {
      const job = await api.resumeJob(jobID)
      if (!alive || key !== scope || serial !== actionSerial) return
      if (job.id !== jobID || job.kind !== kind) throw new Error(t('Unexpected job response. Refresh before retrying.', 'Beklenmeyen iş yanıtı. Tekrar denemeden önce yenileyin.'))
      items = items.map(x => x.id !== w.id ? x : stage === 'download' ? { ...x, download_state: job.state } : { ...x, upload_state: job.state })
      note = t(`Core returned job state: ${job.state}.`, `Çekirdek iş durumunu döndürdü: ${job.state}.`); onChanged()
    } catch (e) { if (alive && serial === actionSerial && key === scope) note = message(e) }
    finally { if (serial === actionSerial) { busy = false; reloadQueued = false; if (alive) void load() } }
  }
  function resumeLabel(stage: 'download' | 'upload', state: Workflow['download_state'] | undefined) {
    if (state === 'needs_review') return stage === 'download' ? t('Reconcile local download', 'Yerel indirmeyi doğrula') : t('Resume upload checkpoint', 'Yükleme kontrol noktasını sürdür')
    return stage === 'download' ? t('Resume download after space check', 'Alan kontrolünden sonra indirmeyi sürdür') : t('Request safe upload resume', 'Güvenli yükleme sürdürmesi iste')
  }
</script>

<section class="panel">
  <div class="panel-head"><h2>{t('Completed VOD automation', 'Tamamlanan VOD otomasyonu')}</h2><button class="quiet" onclick={() => { void load(); if (ytAllowed) void loadAccounts() }} disabled={!scope || loading || busy || accountsLoading}>{t('Refresh', 'Yenile')}</button></div>
  <div class="padded">
    <p class="hint">{t('Supply an authorized completed source file or finite unencrypted HLS URL. The same channel/source ID is archived once. Optional YouTube stage runs only after verified media is registered and always uses private visibility. This does not discover Kick VODs.', 'İzinli tamamlanmış kaynak dosyası veya sonlu şifresiz HLS bağlantısı sağlayın. Aynı kanal/kaynak kimliği bir kez arşivlenir. İsteğe bağlı YouTube aşaması yalnızca doğrulanmış medya kaydedilince çalışır ve daima özel (private) görünürlük kullanır. Bu işlem Kick VOD keşfi yapmaz.')}</p>
    {#if !allowed}<p class="hint warning-text">{health?.capabilities.vod_workflows?.reason || t('Workflow unavailable', 'İş akışı kullanılamıyor')}</p>{/if}
    <form onsubmit={e => { e.preventDefault(); void create() }}>
      <label class="field">{t('Registered channel', 'Kayıtlı kanal')}<select bind:value={draft.channel} onchange={changed} disabled={!allowed || busy}><option value="">—</option>{#if draft.channel && !registered.some(c => c.slug === draft.channel)}<option value={draft.channel}>{draft.channel} ({t('unavailable', 'kullanılamıyor')})</option>{/if}{#each registered as c (c.id)}<option value={c.slug}>{c.slug}</option>{/each}</select></label>
      <label class="field">{t('Stable source ID', 'Sabit kaynak kimliği')}<input bind:value={draft.sourceID} oninput={changed} maxlength="128" placeholder="vod-123" disabled={!allowed || busy} /></label>
      <label class="field">{t('Source title', 'Kaynak başlığı')}<input bind:value={draft.title} oninput={changed} maxlength="512" disabled={!allowed || busy} /></label>
      <label class="field">{t('Started (local time)', 'Başlangıç (yerel saat)')}<input type="datetime-local" bind:value={draft.start} oninput={changed} disabled={!allowed || busy} /></label>
      <label class="field">{t('Ended (local time)', 'Bitiş (yerel saat)')}<input type="datetime-local" bind:value={draft.end} oninput={changed} disabled={!allowed || busy} /></label>
      <p class="hint">{t('Enter times in your device time zone. The title date is converted to Europe/Istanbul.', 'Saatleri cihazınızın saat dilimine göre girin. Başlık tarihi Europe/Istanbul saatine dönüştürülür.')}</p>
      <label class="check-label"><input type="checkbox" bind:checked={draft.hls} onchange={changed} disabled={!allowed || busy} />HLS (.m3u8 → .ts)</label>
      <label class="field">{t('Authorized media URL', 'İzinli medya bağlantısı')}<input type="url" bind:value={draft.url} oninput={changed} maxlength="8192" disabled={!allowed || busy} /></label>
      <label class="field">{t('File name', 'Dosya adı')}<input bind:value={draft.name} oninput={changed} maxlength="180" placeholder={draft.hls ? 'video.ts' : 'video.mp4'} disabled={!allowed || busy} /></label>
      {#if !can(downloadKind)}<p class="hint warning-text">{health?.capabilities[downloadKind]?.reason || t('Selected download mode is unavailable', 'Seçilen indirme modu kullanılamıyor')}</p>{/if}
      <label class="field">{t('Automatic private upload (optional)', 'Otomatik özel (private) yükleme (isteğe bağlı)')}<select bind:value={draft.account} onchange={changed} disabled={!allowed || busy || accountsLoading}><option value="">{t('Download only', 'Sadece indir')}</option>{#if draft.account && !selected}<option value={draft.account}>{t('Unavailable selected account', 'Seçilen hesap kullanılamıyor')}</option>{/if}{#each accounts as a (a.id)}<option value={a.id}>{a.label} · {a.channel_id}</option>{/each}</select></label>
      {#if !ytAllowed}<p class="hint">{t('Automatic upload is unavailable; explicitly choose Download only to continue without uploading.', 'Otomatik yükleme kullanılamıyor; yüklemesiz devam etmek için açıkça Sadece indir seçin.')}</p>{/if}
      {#if draft.account}
        <p class="hint" role="status">{statusLoading || accountsLoading ? t('Checking selected account…', 'Seçilen hesap kontrol ediliyor…') : accountReady ? t('Selected account is verified and idle.', 'Seçilen hesap doğrulanmış ve boşta.') : t('Selected account is not currently verified and idle. Open the YouTube panel to verify it, then refresh here.', 'Seçilen hesap şu anda doğrulanmış ve boşta değil. YouTube panelinde doğrulayın, ardından burada yenileyin.')}</p>
        <button type="button" class="secondary" disabled={!ytAllowed || busy || accountsLoading || statusLoading} onclick={() => { void loadAccounts() }}>{t('Refresh account status', 'Hesap durumunu yenile')}</button>
        <label class="field">{t('Title template (Istanbul date)', 'Başlık şablonu (İstanbul tarihi)')}<input bind:value={draft.template} oninput={changed} maxlength="512" disabled={!allowed || busy} /></label>
        <p class="hint">{t('Rendered title:', 'Oluşturulacak başlık:')} {validated.ok ? validated.uploadTitle : '—'}</p>
        <label class="field">{t('Thumbnail asset', 'Kapak dosyası')}<select bind:value={draft.thumb} onchange={changed} disabled={!allowed || busy}><option value="">—</option>{#if draft.thumb && !thumbnails.some(a => a.id === draft.thumb)}<option value={draft.thumb}>{t('Unavailable thumbnail', 'Kapak dosyası kullanılamıyor')}</option>{/if}{#each thumbnails as a (a.id)}<option value={a.id}>{a.name}</option>{/each}</select></label>
        <label class="field">{t('Made for kids?', 'Çocuklara özel mi?')}<select bind:value={draft.kids} onchange={changed} disabled={!allowed || busy}><option value="">—</option><option value="yes">{t('Yes', 'Evet')}</option><option value="no">{t('No', 'Hayır')}</option></select></label>
        <p class="hint">{t('Visibility: private only.', 'Görünürlük: yalnızca özel (private).')}</p>
      {/if}
      {#if accountError}<p class="hint warning-text" role="alert">{accountError}</p>{/if}
      {#if matching}<p class="hint warning-text">{t('This channel/source ID is already listed. Core returns the original workflow only for an exact retry; changed settings conflict.', 'Bu kanal/kaynak kimliği zaten listede. Çekirdek yalnızca aynı istek için mevcut iş akışını döndürür; değişen ayarlar çakışır.')}</p>{/if}
      {#if uncertain && !busy}<p class="hint warning-text">{t('A previous request has an uncertain result. Keep its source ID and exact settings when retrying.', 'Önceki isteğin sonucu belirsiz. Tekrar denerken kaynak kimliğini ve ayarları aynen koruyun.')} ({uncertain.payload.channel} / {uncertain.payload.source_id})</p><div class="button-group wrap">{#if !retrying}<button type="button" class="secondary" onclick={restoreRetry}>{t('Restore exact request', 'Aynı isteği geri getir')}</button>{/if}<button type="button" class="secondary" onclick={dismissRetry}>{t('Clear retry after checking', 'Kontrol sonrası tekrar kaydını temizle')}</button></div>{/if}
      {#if !validated.ok && draft.channel}<p class="hint">{draftError(validated)}</p>{/if}
      <label class="check-label"><input type="checkbox" checked={authorized} onchange={e => { authorizationKey = e.currentTarget.checked ? formKey : '' }} disabled={!allowed || busy} />{t('I have permission to download and use this source and approve the selected upload policy.', 'Bu kaynağı indirme ve kullanma yetkim var; seçilen yükleme politikasını onaylıyorum.')}</label>
      <button class="primary" type="submit" disabled={!allowed || busy || loading || !valid}>{retrying || matching ? t('Submit exact source retry', 'Aynı kaynak isteğini tekrar gönder') : t('Create VOD workflow', 'VOD iş akışı oluştur')}</button>
    </form>
    {#if note}<p role="status">{note}</p>{/if}
    {#if listError}<p class="hint warning-text" role="alert">{t('Workflow list could not be refreshed. Actions on listed jobs are disabled.', 'İş akışı listesi yenilenemedi. Listedeki işlerin işlemleri devre dışı.') } {listError}</p>{/if}
    {#if !demo}
      {#each items as w (w.id)}
        <article class="job-row">
          <strong>{w.spec.source_title}</strong><p class="hint">{w.spec.channel} · {w.spec.source_id}</p>
          <p>{t('Download', 'İndirme')}: {w.download_state} · {t('Upload', 'Yükleme')}: {w.upload_state || (w.spec.account_id ? t('not queued yet', 'henüz kuyrukta değil') : t('download only', 'sadece indir'))}</p>
          {#if w.spec.account_id}<p class="hint">{t('Private upload policy', 'Özel (private) yükleme politikası')}</p>{/if}
          {#if w.error}<p class="hint warning-text">{w.error}</p>{/if}
          {#if w.canceled}<p>{t('Canceled; prior effects may remain', 'İptal edildi; önceki işlemler kalmış olabilir')}</p>{:else}
            {#if resumeAction('download', w.download_state, false)}<button class="secondary" disabled={!allowed || !listCurrent || loading || busy || !can((w.spec as Workflow['spec'] & {hls?: boolean}).hls ? 'media_hls_download' : 'media_download')} onclick={() => void resume(w, 'download')}>{resumeLabel('download', w.download_state)}</button>{/if}
            {#if w.upload_job_id && resumeAction('upload', w.upload_state, false)}<button class="secondary" disabled={!allowed || !listCurrent || loading || busy || !ytAllowed} onclick={() => void resume(w, 'upload')}>{resumeLabel('upload', w.upload_state)}</button>{/if}
            {#if cancelable(w)}<button class="secondary" disabled={!allowed || !listCurrent || loading || busy} onclick={() => void cancel(w)}>{t('Cancel chain', 'Zinciri iptal et')}</button>{/if}
          {/if}
        </article>
      {/each}
      {#if cursor}<button class="quiet" disabled={loading || busy || !scope} onclick={() => void load(true)}>{t('Load more', 'Daha fazla')}</button>{/if}
    {/if}
  </div>
</section>
