<script module lang="ts">
  import { currentReadiness as currentCheck, localGuideReadiness as summarizeCheck, storageState as checkStorage } from './first-run'
  import type { LocalReadiness as CheckSnapshot } from './first-run'

  // A check is an observation, never installation or render acceptance. Keep
  // the same policy behind the accessible button and its live announcement.
  export function localCheckPresentation(lang: 'tr' | 'en', scope: string, contextReady: boolean, busy: boolean, failed: boolean, result: CheckSnapshot | null) {
    const t = (en: string, tr: string) => lang === 'tr' ? tr : en
    const canCheck = !!scope && contextReady && !busy
    if (!scope || !contextReady) return { canCheck, message: t('A verified Core identity is required to check local prerequisites. Reconnect or skip this check.','Yerel ön koşulları kontrol etmek için doğrulanmış çekirdek kimliği gerekir. Yeniden bağlanın veya bu kontrolü atlayın.'), diskAdvice: '' }
    if (busy) return { canCheck, message: t('Checking local Core and disk. No jobs or provider requests are made.','Yerel çekirdek ve disk kontrol ediliyor. İş oluşturulmaz veya sağlayıcı isteği yapılmaz.'), diskAdvice: '' }
    if (failed) return { canCheck, message: t('Local check failed or Core changed. Reconnect if needed, then run the check again.','Yerel kontrol başarısız veya çekirdek değişti. Gerekirse yeniden bağlanın, ardından kontrolü tekrar çalıştırın.'), diskAdvice: '' }
    const snapshot = currentCheck(result, scope)
    if (!snapshot) return { canCheck, message: t('No current local snapshot. Run the check or explicitly skip it.','Güncel yerel kontrol sonucu yok. Kontrolü çalıştırın veya açıkça atlayın.'), diskAdvice: '' }
    const readiness = summarizeCheck(snapshot, scope)
    const message = readiness === 'available'
      ? t('Local editing prerequisites are reported available in this snapshot. No render or upload was tested.','Bu anlık kontrolde yerel kurgu ön koşulları kullanılabilir olarak bildirildi. Render veya yükleme test edilmedi.')
      : readiness === 'unavailable'
        ? t('One or more local prerequisites are unavailable. You can review this result and continue the guide, but it does not establish editing readiness.','Bir veya daha fazla yerel ön koşul kullanılamıyor. Sonucu inceleyip rehbere devam edebilirsiniz; bu sonuç kurguya hazır olunduğunu göstermez.')
        : t('Some local prerequisites are unknown. Review or recheck; continuing the guide does not establish readiness.','Bazı yerel ön koşullar bilinmiyor. İnceleyin veya tekrar kontrol edin; rehbere devam etmek hazır olunduğunu göstermez.')
    const disk = checkStorage(snapshot.storage)
    const diskAdvice = disk === 'unavailable'
      ? t('Free space is at or below the Core reserve. Avoid starting new media jobs. Review the data volume and free space manually without deleting Studio data, then recheck.','Boş alan çekirdek rezervinde veya altında. Yeni medya işi başlatmayın. Studio verilerini silmeden veri diskini inceleyip elle boş alan açın, ardından tekrar kontrol edin.')
      : disk === 'unknown'
        ? t('Disk capacity could not be verified. Check the Core data volume and repeat this check before starting media work.','Disk kapasitesi doğrulanamadı. Medya işine başlamadan önce çekirdek veri diskini inceleyin ve bu kontrolü tekrarlayın.')
        : ''
    return { canCheck, message, diskAdvice }
  }
</script>

<script lang="ts">
  import { onDestroy, tick } from 'svelte'
  import { api } from './api'
  import type { Health } from './api'
  import { advanceFirstRun, backFirstRun, browserGuideStorage, canGuideHandoff, capabilityState, chooseGuideIntent, chooseGuideProvider, currentReadiness, emptyFirstRunProgress, firstRunContext, firstRunDataId, firstRunScope, localGuideReadiness, readFirstRunProgress, readLocalReadiness, storageState, writeFirstRunProgress } from './first-run'
  import type { FirstRunProgress, FirstRunTarget, GuideIntent, GuidePersistence, LocalReadiness, ProviderChoice, Readiness } from './first-run'

  let { lang, health, online, demo, onLanguage, onNavigate, onFinish }: {
    lang: 'tr' | 'en'; health: Health | null; online: boolean; demo: boolean;
    onLanguage: (lang: 'tr' | 'en') => void; onNavigate: (target: FirstRunTarget) => void; onFinish: () => void
  } = $props()
  const panelId = $props.id()
  const checkStatusId = panelId + '-local-check-status'
  const t = (en: string, tr: string) => lang === 'tr' ? tr : en
  const steps = $derived([t('Language','Dil'),t('Mode','Çalışma modu'),t('System','Sistem'),t('Kick','Kick'),t('YouTube','YouTube'),t('Resources','Kaynaklar'),t('Local test','Yerel test'),t('Finish','Bitir')])
  let progress = $state<FirstRunProgress>(emptyFirstRunProgress())
  const step = $derived(progress.step)
  const kick = $derived(progress.kick)
  const youtube = $derived(progress.youtube)
  let loadedContext = $state('')
  let persistence = $state<GuidePersistence>('ephemeral')
  let heading: HTMLHeadingElement | undefined = $state()
  let busy = $state(false)
  let failed = $state(false)
  let systemResult = $state<LocalReadiness | null>(null)
  let testResult = $state<LocalReadiness | null>(null)
  let alive = true
  let generation = 0
  const scope = $derived(firstRunScope(health, online, demo))
  const dataId = $derived(firstRunDataId(health, online, demo))
  const context = $derived(firstRunContext(dataId, demo))
  const contextReady = $derived(loadedContext === context)
  const checked = $derived(currentReadiness(step === 2 ? systemResult : step === 6 ? testResult : null, scope))
  const checkPresentation = $derived(localCheckPresentation(lang, scope, contextReady, busy, failed, checked))
  $effect(() => {
    // Only read when the guide context changes. Mutations persist directly
    // from user actions, never from an effect that could write old progress
    // into a newly connected data directory.
    const nextContext = context
    const saved = readFirstRunProgress(browserGuideStorage(), dataId)
    progress = saved.progress
    persistence = saved.status
    loadedContext = nextContext
  })
  $effect(() => {
    // Reconnection, demo or a different identity invalidates even a late
    // reply from an earlier check of the same nominal data directory.
    scope
    generation++
    systemResult = null
    testResult = null
    busy = false
    failed = false
  })
  onDestroy(() => { alive = false; generation++ })
  const canContinue = $derived(contextReady && advanceFirstRun(progress, lang, !!checked) !== null)
  const mode = $derived(!demo && online && health?.status === 'ok' && ['pc','server','hybrid'].includes(health.mode) ? health.mode : '')
  const label = (state: Readiness) => state === 'available' ? t('Available','Kullanılabilir') : state === 'unavailable' ? t('Unavailable','Kullanılamıyor') : t('Unknown','Bilinmiyor')
  const providerChoice = (choice: ProviderChoice | '') => choice === 'skip' ? t('Skipped in this guide','Bu rehberde atlandı') : choice === 'later' ? t('Deferred; not verified','Daha sonra; doğrulanmadı') : t('Not selected','Seçilmedi')
  const intentLabel = (intent: GuideIntent | '') => intent === 'local' ? t('Local media only','Yalnızca yerel medya') : intent === 'integrations' ? t('Optional provider setup','İsteğe bağlı sağlayıcı kurulumu') : t('Not selected','Seçilmedi')
  const checkLabel = (value: LocalReadiness | null, decision: FirstRunProgress['system']) => currentReadiness(value, scope) && decision === 'reviewed' ? t('Current session snapshot reviewed','Bu oturumdaki anlık kontrol incelendi') : decision === 'skipped' ? t('Skipped','Atlandı') : decision === 'reviewed' ? t('Previously reviewed; current readiness unknown','Daha önce incelendi; güncel hazırlık bilinmiyor') : t('Not reviewed','İncelenmedi')
  const fmtBytes = (bytes: number) => `${(bytes / 2**30).toLocaleString(lang === 'tr' ? 'tr-TR' : 'en-US', {maximumFractionDigits: 2})} GiB`
  function record(next: FirstRunProgress): boolean {
    if (!contextReady) return false
    progress = next
    persistence = writeFirstRunProgress(browserGuideStorage(), dataId, next)
    return true
  }
  async function focusStep() {
    await tick()
    heading?.focus()
  }
  async function next(skipCheck = false) {
    if (busy || !contextReady) return
    const nextProgress = advanceFirstRun(progress, lang, !!checked, skipCheck)
    if (!nextProgress) return
    if (skipCheck && step === 2) systemResult = null
    if (skipCheck && step === 6) testResult = null
    failed = false
    if (!record(nextProgress)) return
    if (nextProgress.completed) onFinish()
    else await focusStep()
  }
  async function back() {
    if (!busy && step > 0 && record(backFirstRun(progress))) { failed = false; await focusStep() }
  }
  async function restart() {
    if (busy || !record(emptyFirstRunProgress())) return
    generation++; systemResult = null; testResult = null; failed = false
    await focusStep()
  }
  function handoff(target: 'kick' | 'youtube') {
    if (!contextReady || !canGuideHandoff(progress, target, dataId)) return
    if (record(chooseGuideProvider(progress, target, 'later'))) onNavigate(target === 'kick' ? 'channels' : 'youtube')
  }
  async function check() {
    if (!checkPresentation.canCheck || (step !== 2 && step !== 6)) return
    const expected = scope
    const epoch = generation
    const checkingStep = step
    busy = true; failed = false
    if (checkingStep === 2) systemResult = null
    else testResult = null
    try {
      const value = await readLocalReadiness(api, expected)
      if (alive && scope === expected && epoch === generation && step === checkingStep) {
        if (checkingStep === 2) systemResult = value
        else testResult = value
      }
    } catch { if (alive && scope === expected && epoch === generation && step === checkingStep) failed = true }
    finally { if (alive && epoch === generation) busy = false }
  }
</script>

<section class="panel first-run" aria-label={t('First-run guide','İlk açılış rehberi')}>
  <div class="panel-head"><h2>{t('First-run guide','İlk açılış rehberi')}</h2><span class="subtle">{step+1} / {steps.length}</span></div>
  <div class="padded">
    <ol class="first-run-progress" aria-label={t('Guide steps','Rehber adımları')}>
      {#each steps as name, i}
        <li aria-current={i === step ? 'step' : undefined} class:current={i === step}>{i+1}. {name}</li>
      {/each}
    </ol>
    {#if demo}
      <p class="banner warning" role="status">{t('Demo walkthrough only. Real readiness is unknown; progress is separate and not saved to a real setup.','Yalnızca demo rehberi. Gerçek hazırlık bilinmiyor; ilerleme ayrıdır ve gerçek kuruluma kaydedilmez.')}</p>
    {:else if !dataId}
      <p class="banner warning" role="status">{t('No verified Core data identity. Readiness is unknown; this temporary walkthrough does not change saved setup progress.','Doğrulanmış çekirdek veri kimliği yok. Hazırlık bilinmiyor; bu geçici rehber kayıtlı kurulum ilerlemesini değiştirmez.')}</p>
    {:else if persistence === 'unavailable'}
      <p class="banner warning" role="status">{t('Browser storage is unavailable. Progress is temporary for this visit.','Tarayıcı depolaması kullanılamıyor. İlerleme bu ziyaret için geçicidir.')}</p>
    {:else if persistence === 'invalid'}
      <p class="banner warning" role="status">{t('Saved guide progress is invalid. A fresh walkthrough is shown; continuing will save a new guide record.','Kayıtlı rehber ilerlemesi geçersiz. Yeni rehber gösteriliyor; devam etmek yeni bir rehber kaydı oluşturur.')}</p>
    {:else if persistence === 'saved'}
      <p class="hint" role="status">{t('Guide progress saved in this browser for the current Core data identity. Checks must be repeated after reconnecting.','Rehber ilerlemesi bu tarayıcıda mevcut çekirdek veri kimliği için kaydedildi. Yeniden bağlantıda kontroller tekrarlanmalıdır.')}</p>
    {/if}
    <h3 bind:this={heading} tabindex="-1">{steps[step]}</h3>
    {#if step === 0}
      <p>{t('Choose the Studio interface language, then continue to confirm it for this guide.','Studio arayüzünün dilini seçin, ardından bu rehber için onaylayarak devam edin.')}</p>
      <fieldset><legend>{t('Language','Dil')}</legend>
        <label><input type="radio" name="first-run-lang" checked={lang==='tr'} onchange={()=>onLanguage('tr')}/> Türkçe</label>
        <label><input type="radio" name="first-run-lang" checked={lang==='en'} onchange={()=>onLanguage('en')}/> English</label>
      </fieldset>
    {:else if step === 1}
      <p>{t('Current Core mode:','Çekirdeğin mevcut modu:')} <strong>{mode ? (mode==='pc'?'PC':mode==='server'?t('Server','Sunucu'):t('Hybrid','Hibrit')) : t('Unknown','Bilinmiyor')}</strong></p>
      <p>{t('PC: edit locally. Server: run a configured server Core. Hybrid: use explicitly configured remote roles. Mode is set at launch; this guide does not switch it or launch another process.','PC: yerel düzenleme. Sunucu: yapılandırılmış sunucu çekirdeği. Hibrit: açıkça yapılandırılmış uzak roller. Mod başlatmada belirlenir; rehber modu değiştirmez veya yeni süreç açmaz.')}</p>
      <p>{t('Remote roles:','Uzak roller:')} {label(capabilityState(health,'remote_roles',online,demo))}</p>
      <fieldset><legend>{t('What do you want to set up?','Neyi kurmak istiyorsunuz?')}</legend>
        <label><input type="radio" name="first-run-intent" checked={progress.intent==='local'} onchange={()=>record(chooseGuideIntent(progress,'local'))}/> {t('Local media only — skip both provider setup steps','Yalnızca yerel medya — iki sağlayıcı kurulum adımını da atla')}</label>
        <label><input type="radio" name="first-run-intent" checked={progress.intent==='integrations'} onchange={()=>record(chooseGuideIntent(progress,'integrations'))}/> {t('Local media and optional provider setup','Yerel medya ve isteğe bağlı sağlayıcı kurulumu')}</label>
      </fieldset>
      <p class="hint">{t('This guide preference does not change Core mode, account configuration or existing automation.','Bu rehber tercihi çekirdek modunu, hesap yapılandırmasını veya mevcut otomasyonu değiştirmez.')}</p>
    {:else if step === 2 || step === 6}
      <p>{t('Check the current local Core and disk without creating jobs or contacting providers.','İş oluşturmadan veya sağlayıcılara bağlanmadan mevcut yerel çekirdeği ve diski kontrol edin.')}</p>
      <button type="button" class="secondary" aria-disabled={!checkPresentation.canCheck} aria-describedby={checkStatusId} onclick={check}>{t('Run local check','Yerel kontrolü çalıştır')}</button>
      <p id={checkStatusId} role="status" aria-live="polite" aria-atomic="true" class="hint">{checkPresentation.message}</p>
      <dl class="first-run-status" aria-busy={busy}>
        <dt>{t('Core','Çekirdek')}</dt><dd>{checked?t('Local response verified','Yerel yanıt doğrulandı'):t('Not checked','Kontrol edilmedi')}</dd>
        <dt>{t('Local editing prerequisites','Yerel kurgu ön koşulları')}</dt><dd>{label(localGuideReadiness(checked,scope))}</dd>
        <dt>{t('Local assets','Yerel medya')}</dt><dd>{label(capabilityState(checked?.health??health,'local_assets',online,demo))}</dd>
        <dt>{t('Projects','Projeler')}</dt><dd>{label(capabilityState(checked?.health??health,'projects',online,demo))}</dd>
        <dt>{t('Job queue','İş kuyruğu')}</dt><dd>{label(capabilityState(checked?.health??health,'job_queue',online,demo))}</dd>
        <dt>{t('Queue dispatch','İş başlatma')}</dt><dd>{checked && typeof checked.health.paused==='boolean' ? checked.health.paused?t('Paused','Duraklatıldı'):t('Reported enabled','Açık olarak bildirildi'):t('Unknown','Bilinmiyor')}</dd>
        <dt>{t('Media analysis / FFmpeg and FFprobe','Medya analizi / FFmpeg ve FFprobe')}</dt><dd>{label(capabilityState(checked?.health??health,'media_probe',online,demo))}</dd>
        <dt>{t('Video export','Video dışa aktarma')}</dt><dd>{label(capabilityState(checked?.health??health,'media_export',online,demo))}</dd>
        <dt>{t('Disk above Core reserve','Çekirdek rezervi üzerinde disk alanı')}</dt><dd>{label(storageState(checked?.storage??null))}{#if checked?.storage} · {fmtBytes(checked.storage.free_bytes)} {t('free','boş')}, {fmtBytes(checked.storage.reserve_bytes)} {t('reserve','rezerv')}{/if}</dd>
        <dt>{t('Internet / provider access','İnternet / sağlayıcı erişimi')}</dt><dd>{t('Not tested','Test edilmedi')}</dd>
      </dl>
      {#if !checked}<p class="hint">{t('Individual capability labels reflect the current Core report, if present. Run this step’s check for a consistent local snapshot, or explicitly skip it.','Tekil özellik etiketleri varsa çekirdeğin mevcut bildirimini yansıtır. Tutarlı bir yerel anlık kontrol için bu adımın kontrolünü çalıştırın veya açıkça atlayın.')}</p>{/if}
      {#if checked}<p class="hint">{t('Snapshot taken at','Kontrol zamanı:')} {new Date(checked.checkedAt).toLocaleString(lang==='tr'?'tr-TR':'en-US')}. {t('This is a snapshot, not a render, upload or network test.','Bu bir anlık kontroldür; render, yükleme veya ağ testi değildir.')}</p>{/if}
      {#if checkPresentation.diskAdvice}<p class="banner warning">{checkPresentation.diskAdvice}</p>{/if}
      {#if capabilityState(checked?.health??health,'media_probe',online,demo)==='unavailable'}
        <p class="banner warning">{t('Media analysis is unavailable; Core may be in setup-only mode. On Windows use tray → Local setup diagnostics. Repair trusted FFmpeg/FFprobe and restart the owning tray after safely stopping work.','Medya analizi kullanılamıyor; çekirdek yalnız kurulum modunda olabilir. Windows’ta tray → Local setup diagnostics menüsünü kullanın. Güvenilir FFmpeg/FFprobe araçlarını düzeltin, işleri güvenle durdurup tray’i yeniden başlatın.')}</p>
      {/if}
      {#if step === 6}<p>{t('To check an actual account without uploading, use the existing provider settings and explicitly verify the intended channel. This guide does not authorize an account or run that verification.','Yükleme yapmadan gerçek hesap kontrolü için mevcut sağlayıcı ayarlarını kullanıp hedef kanalı açıkça doğrulayın. Bu rehber hesap yetkilendirmez ve bu doğrulamayı yapmaz.')}</p>{/if}
    {:else if step === 3}
      <p>{t('Kick live tracking capability:','Kick canlı yayın takibi özelliği:')} {label(capabilityState(health,'kick_live_tracking',online,demo))}. {t('Capability does not prove channel access.','Özellik, kanala erişildiğini kanıtlamaz.')}</p>
      <p>{t('Use Channels for local channel registration and the documented Kick API setup. Automatic VOD discovery is not implied.','Yerel kanal kaydı için Kanallar ekranını ve belgelenen Kick API kurulumunu kullanın. Otomatik VOD keşfi garanti değildir.')}</p>
      {#if progress.intent==='local'}
        <p class="hint">{t('Skipped by your local-only guide choice. Go back to Mode to change this choice.','Yalnızca yerel rehber tercihiniz nedeniyle atlandı. Bu seçimi değiştirmek için Çalışma modu adımına dönün.')}</p>
      {:else}
        <button class="secondary" disabled={!contextReady||!canGuideHandoff(progress,'kick',dataId)} onclick={()=>handoff('kick')}>{t('Open channels (separate setup)','Kanalları aç (ayrı kurulum)')}</button>
        <fieldset><legend>{t('Continue with Kick','Kick ile devam')}</legend>
          <label><input type="radio" name="first-run-kick" checked={kick==='later'} onchange={()=>record(chooseGuideProvider(progress,'kick','later'))}/> {t('Configure or verify separately','Ayrıca yapılandır veya doğrula')}</label>
          <label><input type="radio" name="first-run-kick" checked={kick==='skip'} onchange={()=>record(chooseGuideProvider(progress,'kick','skip'))}/> {t('Skip Kick in this guide; use local media','Bu rehberde Kick’i atla; yerel medya kullan')}</label>
        </fieldset>
      {/if}
    {:else if step === 4}
      <p>{t('YouTube upload capability:','YouTube yükleme özelliği:')} {label(capabilityState(health,'youtube_upload',online,demo))}. {t('This is not OAuth consent, account connection or channel verification.','Bu OAuth onayı, hesap bağlantısı veya kanal doğrulaması değildir.')}</p>
      <p>{t('Open YouTube settings to configure your account and explicitly verify its exact target channel. No upload is needed for account setup.','Hesabınızı yapılandırmak ve tam hedef kanalını açıkça doğrulamak için YouTube ayarlarını açın. Hesap kurulumu için yükleme gerekmez.')}</p>
      {#if progress.intent==='local'}
        <p class="hint">{t('Skipped by your local-only guide choice. Go back to Mode to change this choice.','Yalnızca yerel rehber tercihiniz nedeniyle atlandı. Bu seçimi değiştirmek için Çalışma modu adımına dönün.')}</p>
      {:else}
        <button class="secondary" disabled={!contextReady||!canGuideHandoff(progress,'youtube',dataId)} onclick={()=>handoff('youtube')}>{t('Open YouTube settings (separate setup)','YouTube ayarlarını aç (ayrı kurulum)')}</button>
        <fieldset><legend>{t('Continue with YouTube','YouTube ile devam')}</legend>
          <label><input type="radio" name="first-run-youtube" checked={youtube==='later'} onchange={()=>record(chooseGuideProvider(progress,'youtube','later'))}/> {t('Configure or verify separately','Ayrıca yapılandır veya doğrula')}</label>
          <label><input type="radio" name="first-run-youtube" checked={youtube==='skip'} onchange={()=>record(chooseGuideProvider(progress,'youtube','skip'))}/> {t('Skip YouTube in this guide; edit locally','Bu rehberde YouTube’u atla; yerel düzenle')}</label>
        </fieldset>
      {/if}
    {:else if step === 5}
      <p>{t('Reported resource profile:','Bildirilen kaynak profili:')} <strong>{online&&!demo&&health?.status==='ok'&&['eco','balanced','performance','custom'].includes(health.resources?.profile??'') ? health.resources?.profile : t('Unknown','Bilinmiyor')}</strong></p>
      <p>{t('Eco reduces resource use; Balanced is a general starting point; Performance can use more CPU. Change preferences in Resource settings after checking actual capacity.','Eco kaynak kullanımını azaltır; Balanced genel başlangıç profilidir; Performance daha fazla CPU kullanabilir. Gerçek kapasiteyi kontrol ettikten sonra Kaynak ayarlarından tercihleri değiştirin.')}</p>
      <button class="secondary" disabled={!contextReady||!dataId} onclick={()=>{if(contextReady&&dataId)onNavigate('channels')}}>{t('Open resource settings','Kaynak ayarlarını aç')}</button>
    {:else}
      {#if progress.completed}<p role="status">{t('This guide was completed. Revisit steps or restart it if needed.','Bu rehber tamamlandı. Gerekirse adımları tekrar inceleyin veya baştan başlayın.')}</p>{/if}
      <dl class="first-run-status"><dt>{t('Guide language','Rehber dili')}</dt><dd>{progress.language==='tr'?'Türkçe':progress.language==='en'?'English':t('Not selected','Seçilmedi')}</dd><dt>{t('Setup preference','Kurulum tercihi')}</dt><dd>{intentLabel(progress.intent)}</dd><dt>Kick</dt><dd>{providerChoice(kick)}</dd><dt>YouTube</dt><dd>{providerChoice(youtube)}</dd><dt>{t('System check','Sistem kontrolü')}</dt><dd>{checkLabel(systemResult,progress.system)}</dd><dt>{t('Local test','Yerel test')}</dt><dd>{checkLabel(testResult,progress.test)}</dd></dl>
      <p>{t('Finish the guide to open Studio. Local editing does not require provider accounts, but still needs available local prerequisites and space. Finishing the guide is not readiness verification.','Studio’yu açmak için rehberi bitirin. Yerel kurgu sağlayıcı hesabı gerektirmez; ancak yerel ön koşulların kullanılabilir olması ve yeterli boş alan gerekir. Rehberi bitirmek hazırlık doğrulaması değildir.')}</p>
      <p class="banner warning">{t('Finishing does not enable or disable automation, change profiles, resume the queue or authorize providers. Enable an intended channel workflow explicitly in its settings after verifying the target.','Bitirme işlemi otomasyonu açmaz veya kapatmaz, profilleri değiştirmez, kuyruğu sürdürmez veya sağlayıcıları yetkilendirmez. Hedefi doğruladıktan sonra istediğiniz kanal iş akışını ayarlarında açıkça etkinleştirin.')}</p>
    {/if}
    <div class="first-run-actions">
      <button class="secondary" disabled={step===0||busy||!contextReady} onclick={back}>{t('Back','Geri')}</button>
      {#if step===2||step===6}<button class="secondary" disabled={busy||!contextReady} onclick={()=>next(true)}>{t('Skip this check','Bu kontrolü atla')}</button>{/if}
      {#if step===steps.length-1}<button class="primary" disabled={!canContinue||busy} onclick={()=>next()}>{progress.completed?t('Open Studio','Studio’yu aç'):t('Finish and open Studio','Bitir ve Studio’yu aç')}</button>
      {:else}<button class="primary" disabled={!canContinue||busy} onclick={()=>next()}>{(step===2||step===6)&&checked?t('Review and continue','İncele ve devam et'):t('Continue','Devam et')}</button>{/if}
    </div>
    <div class="first-run-actions">
      <button class="quiet" disabled={busy||!contextReady} onclick={restart}>{t('Restart guide','Rehberi baştan başlat')}</button>
      <button class="quiet" disabled={busy} onclick={onFinish}>{t('Leave guide and open Studio','Rehberden çık ve Studio’yu aç')}</button>
    </div>
  </div>
</section>

<style>
  .first-run-progress{display:flex;flex-wrap:wrap;gap:.5rem;list-style:none;padding:0;margin:0 0 1rem}
  .first-run-progress li{padding:.3rem .5rem;border:1px solid currentColor;border-radius:.35rem;opacity:.75}
  .first-run-progress .current{font-weight:700;opacity:1;border-width:2px}
  fieldset{display:grid;gap:.5rem;margin:1rem 0;padding:.75rem;border:1px solid currentColor;border-radius:.4rem}
  fieldset label{display:flex;align-items:center;gap:.5rem}
  fieldset input{width:auto}
  .first-run-status{display:grid;grid-template-columns:minmax(0,1fr) minmax(0,1fr);gap:.5rem;margin:1rem 0;overflow-wrap:anywhere}
  .first-run-status dd{margin:0;font-weight:600}
  .first-run-actions{display:flex;flex-wrap:wrap;justify-content:space-between;gap:.75rem;margin-top:1.5rem}
  button[aria-disabled="true"]{opacity:.65;cursor:not-allowed}
  h3:focus-visible{outline:2px solid currentColor;outline-offset:4px}
  @media(max-width:520px){.first-run-status{grid-template-columns:1fr}.first-run-status dd{margin-bottom:.5rem}}
</style>
