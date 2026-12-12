<script lang="ts">
  import {onDestroy} from 'svelte'
  import {downloadSupportReport, MAX_SUPPORT_EVENTS, prepareSupportPreview, supportOperations, supportReportRequest} from './support-report.ts'
  import type {SupportOperation, SupportReportTransport} from './support-report.ts'

  // Standalone seam: parent must supply the reviewed authenticated operator
  // transport and a scope that changes on session/Core replacement. An online
  // Core, legacy PC session or demo alone is never evidence of authorization.
  let {lang, online = false, demo = false, available = false, operatorScope = '', transport}: {
    lang: 'en' | 'tr'; online?: boolean; demo?: boolean; available?: boolean;
    operatorScope?: string; transport?: SupportReportTransport
  } = $props()
  const t = (en: string, tr: string) => lang === 'tr' ? tr : en
  const labels: Record<SupportOperation, [string, string]> = {
    core: ['Core', 'Çekirdek'], queue: ['Queue', 'Kuyruk'], media: ['Media', 'Medya'],
    workflow: ['Workflow', 'İş akışı'], archive: ['Archive', 'Rapor'], backup: ['Backup', 'Yedekleme'],
    restore: ['Restore', 'Geri yükleme'], remote: ['Remote', 'Uzak görevler'], update: ['Update', 'Güncelleme'],
    authentication: ['Authentication', 'Kimlik doğrulama'], provider: ['Provider event codes', 'Sağlayıcı olay kodları'],
  }
  let includeHealth = $state(false)
  let operations = $state<SupportOperation[]>([])
  let maxEvents = $state<number | undefined>(32)
  let includeCorrelation = $state(false)
  let consent = $state(false)
  let consentScope = $state('')
  let consentTransport = $state.raw<SupportReportTransport | undefined>()
  let preview = $state.raw<{blob: Blob; text: string; scope: string; send: SupportReportTransport} | undefined>()
  let busy = $state(false)
  let outcome = $state<'idle' | 'requested' | 'failed' | 'canceled'>('idle')
  let active: AbortController | undefined
  let alive = true
  const scope = $derived(online && !demo && available && transport ? operatorScope : '')
  const valid = $derived.by(() => {
    if (!scope || scope !== consentScope || transport !== consentTransport) return false
    try {
      supportReportRequest({consent, includeHealth, operations, maxEvents: maxEvents ?? 0, includeCorrelation})
      return true
    } catch { return false }
  })

  $effect(() => {
    scope; transport // invalidate old selection and in-flight reply on either change
    active?.abort()
    active = undefined
    preview = undefined; includeHealth = false; operations = []; maxEvents = 32
    includeCorrelation = false; clearConsent(); busy = false; outcome = 'idle'
  })
  onDestroy(() => { alive = false; active?.abort(); active = undefined })

  function clearConsent() { consent = false; consentScope = ''; consentTransport = undefined }
  function changed() { preview = undefined; clearConsent(); outcome = 'idle' }
  function chooseConsent(checked: boolean) {
    clearConsent()
    if (checked && scope && transport && !busy) {
      consent = true; consentScope = scope; consentTransport = transport
    }
  }
  function toggleOperation(op: SupportOperation, checked: boolean) {
    operations = checked ? [...operations, op] : operations.filter(value => value !== op)
    if (!operations.length) includeCorrelation = false
    changed()
  }
  function cancel() {
    active?.abort(); active = undefined
    clearConsent(); busy = false; outcome = 'canceled'
  }
  async function generate() {
    if (!valid || busy || !transport || !scope) return
    const send = transport, expected = scope
    const selection = {consent, includeHealth, operations: [...operations], maxEvents: maxEvents ?? 0, includeCorrelation}
    const controller = new AbortController()
    preview = undefined; active = controller; busy = true; clearConsent(); outcome = 'idle'
    const current = () => alive && active === controller && !controller.signal.aborted && scope === expected && transport === send
    const timer = setTimeout(() => {
      if (!current()) return
      controller.abort(); active = undefined; busy = false; outcome = 'failed'
    }, 15000)
    try {
      const {blob,text} = await prepareSupportPreview(send, selection, controller.signal, current)
      if (current()) preview = {blob, text, scope: expected, send}
    } catch { if (current()) outcome = 'failed' }
    finally {
      clearTimeout(timer)
      if (active === controller) { active = undefined; busy = false }
    }
  }
</script>

<section class="panel" aria-label={t('Support report','Destek raporu')}>
  <div class="panel-head"><h2>{t('Local support report','Yerel destek raporu')}</h2></div>
  <div class="padded support-report">
    <p>{t('Choose the sections for this report. Creating a report does not start new data collection or send anything to support. The JSON contains only closed health statuses and selected structured event codes; unknown observations remain unknown.', 'Bu raporun bölümlerini seçin. Rapor oluşturmak yeni veri toplamayı başlatmaz veya desteğe veri göndermez. JSON yalnızca sınırlı sağlık durumlarını ve seçili yapılandırılmış olay kodlarını içerir; bilinmeyen gözlemler bilinmiyor olarak kalır.')}</p>
    {#if !scope}
      <p class="banner warning" role="status">{t('Unavailable: a verified local operator session and support-report capability are required. Offline, demo and legacy sessions cannot generate a report.', 'Kullanılamıyor: doğrulanmış yerel kullanıcı oturumu ve destek raporu özelliği gerekir. Çevrimdışı, demo ve eski oturumlar rapor oluşturamaz.')}</p>
    {/if}
    <fieldset disabled={!scope || busy}>
      <legend>{t('Report sections','Rapor bölümleri')}</legend>
      <label><input type="checkbox" bind:checked={includeHealth} onchange={changed}/> {t('Previously observed health and tool statuses','Önceden gözlemlenmiş sağlık ve araç durumları')}</label>
      <p class="hint">{t('No new tool, disk or network tests are started. A missing observation is not evidence of readiness.', 'Yeni araç, disk veya ağ testi başlatılmaz. Eksik gözlem hazırlık kanıtı değildir.')}</p>
      <fieldset>
        <legend>{t('Structured diagnostic operations (optional)','Yapılandırılmış tanılama işlemleri (isteğe bağlı)')}</legend>
        <div class="support-operations">
          {#each supportOperations as op}
            <label><input type="checkbox" checked={operations.includes(op)} onchange={event => toggleOperation(op, event.currentTarget.checked)}/> {t(...labels[op])}</label>
          {/each}
        </div>
        <label>{t('Maximum selected recent events','En fazla seçili son olay')} <input type="number" min="1" max={MAX_SUPPORT_EVENTS} step="1" bind:value={maxEvents} disabled={!operations.length} oninput={changed}/></label>
        <label><input type="checkbox" bind:checked={includeCorrelation} disabled={!operations.length} onchange={changed}/> {t('Include optional generated correlation nonces','İsteğe bağlı üretilmiş korelasyon kimliklerini ekle')}</label>
        <p class="hint">{t('Event timestamps and optional nonces may reveal operational timing. The log is bounded and may omit older events.', 'Olay zamanları ve isteğe bağlı kimlikler çalışma zamanlamasını gösterebilir. Günlük sınırlıdır ve eski olaylar eksik olabilir.')}</p>
      </fieldset>
    </fieldset>
    <p>{t('The report is at most 256 KiB. It excludes credentials, chat text, account labels, private URLs, file paths, raw provider responses, media and arbitrary logs. Review it locally before choosing whether to share it separately.', 'Rapor en fazla 256 KiB boyutundadır. Kimlik bilgileri, sohbet metni, hesap adları, özel bağlantılar, dosya yolları, ham sağlayıcı yanıtları, medya ve serbest günlükler dahil edilmez. Ayrı olarak paylaşmayı seçmeden önce yerelde inceleyin.')}</p>
    <label><input type="checkbox" checked={consent} onchange={event => chooseConsent(event.currentTarget.checked)} disabled={!scope || busy}/> {t('I consent to creating this selected local report for this request.', 'Bu istek için seçili yerel raporun oluşturulmasına onay veriyorum.')}</label>
    <div class="support-actions">
      <button class="secondary" disabled={!valid || busy} onclick={generate}>{busy ? t('Preparing…','Hazırlanıyor…') : t('Preview JSON report','JSON raporunu önizle')}</button>
      {#if busy}<button class="secondary" onclick={cancel}>{t('Cancel','İptal')}</button>{/if}
    </div>
    {#if preview && scope === preview.scope && transport === preview.send}
      <pre style="max-height:24rem;overflow:auto;white-space:pre-wrap">{preview.text}</pre>
      <button onclick={() => { if (preview && scope === preview.scope && transport === preview.send) { downloadSupportReport(preview.blob); preview = undefined; outcome = 'requested' } }}>{t('Save reviewed JSON','İncelenen JSON dosyasını kaydet')}</button>
    {/if}
    {#if outcome === 'requested'}<p role="status">{t('Browser download requested. Check the saved JSON and review its contents. Nothing was uploaded.', 'Tarayıcıdan indirme istendi. Kaydedilen JSON’i ve içeriğini kontrol edin. Hiçbir şey yüklenmedi.')}</p>
    {:else if outcome === 'failed'}<p role="alert">{t('Report unavailable or incomplete. No automatic retry. Select and consent again if you want to retry.', 'Rapor kullanılamıyor veya eksik. Otomatik yeniden deneme yok. Yeniden denemek için seçip tekrar onay verin.')}</p>
    {:else if outcome === 'canceled'}<p role="status">{t('Report canceled. Consent cleared.', 'Rapor iptal edildi. Onay temizlendi.')}</p>{/if}
  </div>
</section>

<style>
  .support-report { display: grid; gap: .8rem; }
  fieldset { display: grid; gap: .55rem; min-width: 0; }
  .support-operations { display: grid; grid-template-columns: repeat(auto-fit, minmax(10rem, 1fr)); gap: .5rem; }
  .support-actions { display: flex; flex-wrap: wrap; gap: .6rem; }
  label { display: flex; align-items: center; gap: .45rem; flex-wrap: wrap; }
  input[type=number] { max-width: 8rem; }
</style>
