<script lang="ts">
  import { onMount, untrack } from 'svelte'
  import { api, ApiError, validWorkflowScope } from './api'
  import type { Asset, Channel, Health, Workflow, YouTubeAccount, StreamObservation, Project, WorkflowScope } from './api'
  import { blankWorkflowDraft, buildWorkflowRequest, connectedAccount, thumbnailEligible, resumeAction, localVideoEligible, workflowSourceKind, parseWorkflowProfile, buildWorkflowProfile, applyWorkflowProfile, sameWorkflowProfile, profileSourceCompatible,workflowObservationState,observationIdentity,currentSignedObservation, workflowProfileFields, channelChatPreference, workflowReviewProjectEligible } from './workflow-form'
  import type { AccountStatus, DraftResult, WorkflowRequest, WorkflowProfile, WorkflowProfileMode } from './workflow-form'
  import { workflowReceiptMatches } from './workflow-form'
  import { adminFetch } from './admin-session'
  import { browserProjectDraftStorage } from './project-recovery'
  import { WORKFLOW_REVIEW_KEY,readWorkflowReview,workflowFingerprint,reviewMatches,beginWorkflowReview,clearWorkflowReview,withWorkflowReviewLock,type ReviewRead } from './admin-workflow-recovery'

  let { lang, online, demo, health, channels, assets, refreshKey, onChanged }: { lang: 'tr' | 'en'; online: boolean; demo: boolean; health: Health | null; channels: Channel[]; assets: Asset[]; refreshKey: string; onChanged: () => void } = $props()
  const t = (en: string, tr: string) => lang === 'tr' ? tr : en
  const can = (kind: string) => !demo && online && health?.capabilities[kind]?.available === true
  const allowed = $derived(can('vod_workflows'))
  const ytAllowed = $derived(can('youtube_upload'))
  const archiveAllowed = $derived(can('channel_archive'))
  const reviewScope = $derived.by<WorkflowScope|undefined>(()=>{
    const identity={dataId:health?.data_id??'',instanceId:health?.instance_id??''}
    return online&&!demo&&health?.status==='ok'&&validWorkflowScope(identity)?identity:undefined
  })
  const coreIdentity = $derived(reviewScope?JSON.stringify([reviewScope.instanceId,reviewScope.dataId]):'')
  const scope = $derived(coreIdentity)
  const registered = $derived(channels.filter(c => c.platform === 'kick'))
  const thumbnails = $derived(assets.filter(thumbnailEligible))
  const localVideos = $derived(assets.filter(localVideoEligible))
  let draft = $state(blankWorkflowDraft())
  const selectedChannel = $derived(registered.find(c => c.slug === draft.channel))
  let observations=$state<StreamObservation[]>([])
  let observationScope=$state(''),observationNote=$state(''),observationBusy=$state(false)
  let observationSerial=0
  const observationKey=$derived(selectedChannel?.broadcaster_id&&reviewScope?`${scope}:${selectedChannel.id}:${selectedChannel.broadcaster_id}`:'')
  const matchingObservations=$derived(observationKey&&observationScope===observationKey?observations:[])
  const signedCurrent=$derived(!!observationKey&&!observationBusy&&currentSignedObservation(draft.signedStream,matchingObservations,selectedChannel))
  function observationStateLabel(row:StreamObservation){
    switch(workflowObservationState(row,selectedChannel)){
      case 'waiting_source':return t('Waiting for source','Kaynak bekleniyor')
      case 'attached':return t('Source attached','Kaynak bağlandı')
      case 'needs_review':return t('Needs review','İnceleme gerekiyor')
      case 'manual_signed':return t('Signed interval only','Yalnız imzalı aralık')
      default:return t('Invalid or conflicting evidence','Geçersiz veya çakışan kanıt')
    }
  }
  function observationRows(value:unknown,c:Channel):StreamObservation[]{
    if(!Array.isArray(value)||value.some(row=>!row||typeof row!=='object'||row.channel!==c.slug)) throw new Error(t('Invalid observation list response','Geçersiz gözlem listesi yanıtı'))
    const rows=(value as StreamObservation[]).filter(row=>row.workflow_candidate!==undefined||row.end_source==='signed_webhook')
    if(new Set(rows.map(observationIdentity)).size!==rows.length) throw new Error(t('Duplicate observations require review','Yinelenen gözlemler inceleme gerektiriyor'))
    return rows
  }
  async function loadObservations(){
    if(!selectedChannel?.broadcaster_id||!reviewScope||!observationKey||observationBusy||busy)return
    const c=selectedChannel,key=observationKey,expectedScope=reviewScope,serial=++observationSerial
    observationBusy=true;observationNote='';observations=[];observationScope=''
    if(draft.signedStream)authorizationKey=''
    try {
      const rows=await api.streams(c.slug,expectedScope)
      if(alive&&observationKey===key&&serial===observationSerial){
        observations=observationRows(rows.items,c)
        observationScope=key
        observationNote=t('Stored signed observations only. Waiting candidates require a manually authorized source.','Yalnız kayıtlı imzalı gözlemler. Bekleyen adaylar manuel onaylı kaynak gerektirir.')
      }
    }catch(e){if(alive&&observationKey===key&&serial===observationSerial)observationNote=message(e)}
    finally{if(serial===observationSerial)observationBusy=false}
  }
  function useObservation(raw:string){
    if(!raw){if(draft.signedStream?.workflow_candidate)clearCandidateSource();draft.signedStream=undefined;changed();return}
    const selected=matchingObservations.find(row=>observationIdentity(row)===raw)
    if(!selected||!currentSignedObservation(selected,matchingObservations,selectedChannel))return
    if((selected.workflow_candidate||draft.signedStream?.workflow_candidate)&&(!draft.signedStream||observationIdentity(draft.signedStream)!==raw)){
      clearCandidateSource()
    }
    draft.signedStream={...selected,...(selected.workflow_candidate?{workflow_candidate:{...selected.workflow_candidate}}:{})}
    changed()
  }
  const profileScope = $derived(scope && selectedChannel ? `${scope}:${selectedChannel.id}` : '')
  let savedProfile = $state<WorkflowProfile | null>(null), savedProfileScope = $state('')
  let profileMode = $state<WorkflowProfileMode>('off'), profileBusy = $state(false), profileNote = $state('')
  let profileFields = $state(workflowProfileFields('', { mode: 'off', revision: 0 }))
  let profileSerial = 0
  const currentProfile = $derived(savedProfileScope === profileScope && profileScope ? savedProfile : null)
  const profileCandidate = $derived(currentProfile ? buildWorkflowProfile(profileFields, profileMode, currentProfile.revision) : null)
  const chatPreference = $derived(channelChatPreference(selectedChannel))
  const fixedHLSProfile = $derived((draft.appliedProfile?.profile.quality_height ?? 0) > 0)
  const qualityLabel = (height?: number) => height ? `${height}p` : t('Highest available', 'Mevcut en yüksek')
  let authorizationKey = $state('')
  const formKey = $derived(JSON.stringify(draft))
  const authorized = $derived(authorizationKey !== '' && authorizationKey === formKey)
  let clock = $state(Date.now())
  const validated = $derived(buildWorkflowRequest(draft, clock, assets,selectedChannel))
  const downloadKind = $derived(workflowSourceKind({ local_asset_id: draft.sourceMode === 'local' ? 'local' : undefined, hls: draft.hls }))
  let items = $state<Workflow[]>([]), cursor = $state(''), loading = $state(false), listCurrent = $state(false)
  let accounts = $state<YouTubeAccount[]>([]), accountsLoaded = $state(false), accountsLoading = $state(false)
  let status = $state<AccountStatus | null>(null), statusLoading = $state(false)
  const selected = $derived(accounts.find(a => a.id === draft.account))
  const accountReady = $derived(ytAllowed && accountsLoaded && !accountsLoading && !statusLoading && connectedAccount(status, selected, clock))
  const profileSaveReady = $derived(!!profileCandidate && (profileCandidate.mode !== 'private_upload' || ytAllowed && accountsLoaded && !accountsLoading && accounts.some(a => a.id === profileCandidate?.account_id) && (!profileCandidate.thumbnail_asset_id || thumbnails.some(a => a.id === profileCandidate?.thumbnail_asset_id))))
  const matching = $derived(items.find(w => w.spec.channel === draft.channel && w.spec.source_id === draft.sourceID.trim()))
  let busy = $state(false), note = $state(''), listError = $state(''), accountError = $state('')
  let uncertain = $state<{ key: string; payload: WorkflowRequest; instance: string } | null>(null)
  let durableReview = $state<ReviewRead>({status:'unavailable'})
  let fingerprint = $state('')
  let fingerprintSerial=0
  let reviewWorkflowID = $state(''), reviewProjects = $state<Project[]>([]), reviewCursor = $state(''), reviewProjectID = $state('')
  const retryScopeCurrent=$derived(!!reviewScope&&durableReview.status==='ok'&&durableReview.record.scope.dataId===reviewScope.dataId&&durableReview.record.scope.instanceId===reviewScope.instanceId)
  const retrying = $derived(durableReview.status==='ok'&&validated.ok&&reviewMatches(durableReview.record,reviewScope,selectedChannel?.id,fingerprint,validated.payload)&&(!uncertain||uncertain.key===formKey))
  const profileCompatible = $derived(!draft.appliedProfile || (selectedChannel?.id === draft.appliedProfile.channelID && (retrying || !!currentProfile && sameWorkflowProfile(draft.appliedProfile.profile, currentProfile))))
  const valid = $derived(!!reviewScope && listCurrent && authorized && validated.ok && !!fingerprint && (durableReview.status==='none'&&!uncertain || retrying) && !!selectedChannel && (!draft.signedStream||signedCurrent) && profileCompatible && !profileBusy && can(downloadKind) && (!draft.archiveCopy || archiveAllowed) && (!draft.account || accountReady && (!draft.thumb || thumbnails.some(a => a.id === draft.thumb))))
  let alive = true, listSerial = 0, accountSerial = 0, statusSerial = 0, actionSerial = 0, reloadQueued = false

  function changed() { authorizationKey = ''; note = '' }
  function clearCandidateSource(){draft.sourceID='';draft.title='';draft.url='';draft.name='';draft.localAssetID='';draft.start='';draft.end=''}
  function channelChanged() {
    if(draft.signedStream?.workflow_candidate)clearCandidateSource()
    draft.signedStream=undefined
    if (draft.appliedProfile) {
      draft.appliedProfile = null; draft.account = ''; draft.template = blankWorkflowDraft().template; draft.thumb = ''; draft.kids = ''; draft.qualityHeight = 0; draft.archiveCopy = false; draft.postArchive = undefined
    }
    changed()
  }
  function sourceModeChanged() {
    draft.url = ''; draft.name = ''; draft.hls = false; draft.qualityHeight = 0; draft.localAssetID = ''
    changed()
  }
  function hlsChanged(checked: boolean) { draft.hls = checked; if (!checked) draft.qualityHeight = 0; changed() }
  function localAssetChanged(id: string) { draft.localAssetID = id; draft.name = localVideos.find(a => a.id === id)?.name ?? ''; changed() }
  function detachProfile() { draft.appliedProfile = null; draft.archiveCopy = false; draft.postArchive = undefined; changed() }
  function profileModeChanged(mode: string) { if (mode !== 'archive') { profileFields.archiveCopy = false; profileFields.postArchive = undefined } }
  function message(e: unknown) { return e instanceof Error ? e.message : String(e) }

  async function loadProfile() {
    const channel = selectedChannel, key = profileScope
    if (!allowed || !channel || !key || busy || profileBusy) return
    const serial = ++profileSerial
    profileBusy = true; profileNote = ''; savedProfile = null; savedProfileScope = ''
    try {
      const result = parseWorkflowProfile(await api.workflowProfile(channel.id,reviewScope))
      if (!alive || serial !== profileSerial || key !== profileScope) return
      if (!result) throw new Error(t('Invalid saved profile response.', 'Geçersiz kayıtlı profil yanıtı.'))
      savedProfile = result; savedProfileScope = key; profileMode = result.mode; profileFields = workflowProfileFields(channel.slug, result)
      profileNote = t('Profile loaded. Apply it explicitly to this workflow or choose a mode to save.', 'Profil yüklendi. Bu iş akışına açıkça uygulayın veya kaydetmek için mod seçin.')
    } catch (e) { if (alive && serial === profileSerial && key === profileScope) profileNote = message(e) }
    finally { if (serial === profileSerial) profileBusy = false }
  }

  function applyProfile() {
    if (!allowed || busy || profileBusy || !selectedChannel || !currentProfile) return
    const next = applyWorkflowProfile(draft, selectedChannel.id, currentProfile)
    if (!next) return
    draft = next; changed()
    profileNote = t('Saved policy applied to this draft. Authorize the selected source before creating a workflow.', 'Kayıtlı politika taslağa uygulandı. İş akışı oluşturmadan önce seçilen kaynağı onaylayın.')
  }

  async function saveProfile() {
    const channel = selectedChannel, key = profileScope, candidate = profileCandidate
    if (!allowed || !channel || !key || !candidate || !profileSaveReady || busy || profileBusy) return
    const uploadDetails = candidate.mode === 'private_upload' ? `\n${t('Account','Hesap')}: ${accounts.find(a => a.id === candidate.account_id)?.label || candidate.account_id} · ${accounts.find(a => a.id === candidate.account_id)?.channel_id || ''}\n${t('Title template','Başlık şablonu')}: ${candidate.title_template || t('Default','Varsayılan')}\n${t('Thumbnail','Kapak')}: ${thumbnails.find(a => a.id === candidate.thumbnail_asset_id)?.name || '—'}\n${t('Made for kids','Çocuklara özel')}: ${candidate.made_for_kids ? t('Yes','Evet') : t('No','Hayır')}` : ''
    const archiveDetails = candidate.mode === 'archive' ? '\n' + t('Physical channel copy', 'Fiziksel kanal kopyası') + ': ' + (candidate.archive_copy ? t('Enabled', 'Açık') : t('Disabled', 'Kapalı')) + (candidate.post_archive ? '\n'+t('Wait for explicit edit review after archive.', 'Arşiv sonrası açık düzenleme incelemesini bekle.') : '') : ''
    const question = t(`Save ${candidate.mode} policy for ${channel.slug} at revision ${candidate.revision}? This only stores the policy; it does not queue or authorize a source.`, `${channel.slug} için ${candidate.mode} politikası ${candidate.revision}. revizyon üzerinden kaydedilsin mi? Yalnızca politika kaydedilir; kaynak kuyruğa alınmaz veya onaylanmaz.`) + (candidate.mode === 'off' ? '' : `\nHLS: ${qualityLabel(candidate.quality_height)}`) + uploadDetails + archiveDetails
    if (!confirm(question)) return
    const serial = ++profileSerial
    profileBusy = true; profileNote = ''
    // Capture exactly the submitted fields; never apply a saved policy as a
    // side effect, or retry a possibly committed revision automatically.
    try {
      const result = parseWorkflowProfile(await api.saveWorkflowProfile(channel.id, candidate,reviewScope))
      if (!alive || serial !== profileSerial || key !== profileScope) return
      if (!result || result.revision !== candidate.revision + 1 || !sameWorkflowProfile(result, { ...candidate, revision: result.revision })) throw new Error(t('Saved profile response could not be verified.', 'Kaydedilen profil yanıtı doğrulanamadı.'))
      savedProfile = result; savedProfileScope = key; profileMode = result.mode; profileFields = workflowProfileFields(channel.slug, result)
      profileNote = t('Profile saved. Apply the new revision explicitly to use it.', 'Profil kaydedildi. Kullanmak için yeni revizyonu açıkça uygulayın.')
      onChanged()
    } catch (e) {
      if (alive && serial === profileSerial && key === profileScope) {
        savedProfile = null; savedProfileScope = ''
        profileNote = t('Save not confirmed. Load the current profile before saving again.', 'Kayıt doğrulanmadı. Tekrar kaydetmeden önce güncel profili yükleyin.') + ' ' + message(e)
      }
    } finally { if (serial === profileSerial) profileBusy = false }
  }
  function restoreRetry() {
    if (uncertain && retryScopeCurrent && uncertain.instance===coreIdentity && !busy) { draft = JSON.parse(uncertain.key); authorizationKey = ''; note = '' }
  }
  function refreshDurableReview(){durableReview=readWorkflowReview(browserProjectDraftStorage())}
  async function dismissRetry() {
    if(busy||durableReview.status!=='ok'||!reviewScope||!listCurrent)return
    const record=durableReview.record
    if(!confirm(t('Have you checked the original source and its workflow, including the recorded Core/data identity? Clearing this local retry record does not cancel or delete anything in Core.', 'Özgün kaynağı, iş akışını ve kayıtlı çekirdek/veri kimliğini kontrol ettiniz mi? Bu yerel tekrar kaydını temizlemek çekirdekte hiçbir şeyi iptal etmez veya silmez.')))return
    try{
      await withWorkflowReviewLock(async()=>{if(!clearWorkflowReview(browserProjectDraftStorage(),record))throw new Error('Workflow review changed');uncertain=null;authorizationKey='';note=''})
    }catch{note=t('Review record could not be cleared safely. Refresh and inspect again.','İnceleme kaydı güvenle temizlenemedi. Yenileyip tekrar inceleyin.')}
    finally{refreshDurableReview()}
  }

  async function load(more = false) {
    if (!scope || !alive) return
    if (loading || busy) { if (!more) reloadQueued = true; return }
    if (more && !cursor) return
    const serial = ++listSerial, key = scope
    loading = true; listError = ''
    try {
      const page = await api.workflows(more ? cursor : '',reviewScope)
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
      const expected=reviewScope
      if(!expected)return
      const response = await adminFetch(`/api/v1/youtube/accounts/${encodeURIComponent(id)}/status`, { headers:{'X-VOD-Data-ID':expected.dataId,'X-VOD-Instance-ID':expected.instanceId}, cache: 'no-store', signal: AbortSignal.timeout(15000) })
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
    scope
    untrack(() => {
      listSerial++; actionSerial++; reloadQueued = false; loading = false; busy = false
      items = []; cursor = ''; listCurrent = false; listError = ''; note = ''; authorizationKey = ''
      reviewWorkflowID=''; reviewProjects=[]; reviewCursor=''; reviewProjectID=''
      // Every unresolved POST (including a manual source) remains uncertain
      // after reconnect/restart or a data restore. Only explicit review clears it.
    })
  })
  $effect(() => { refreshKey; if (scope) untrack(() => { void load() }) })
  $effect(()=>{
    const request=validated,identity=reviewScope,channelId=selectedChannel?.id,serial=++fingerprintSerial
    fingerprint=''
    if(request.ok&&identity&&channelId)void workflowFingerprint(identity,channelId,request.payload).then(value=>{if(alive&&serial===fingerprintSerial)fingerprint=value}).catch(()=>{})
  })
  $effect(() => {
    observationKey
    untrack(()=>{observationSerial++;observations=[];observationScope='';observationNote='';observationBusy=false;if(draft.signedStream)authorizationKey=''})
  })
  $effect(() => {
    profileScope
    untrack(() => { profileSerial++; savedProfile = null; savedProfileScope = ''; profileMode = 'off'; profileFields = workflowProfileFields('', { mode: 'off', revision: 0 }); profileBusy = false; profileNote = '' })
  })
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
    refreshDurableReview()
    const storageChanged=(event:StorageEvent)=>{if(event.key===WORKFLOW_REVIEW_KEY||event.key===null){refreshDurableReview();authorizationKey=''}}
    window.addEventListener('storage',storageChanged)
    const timer = setInterval(() => { clock = Date.now() }, 5000)
    return () => { alive = false; clearInterval(timer);window.removeEventListener('storage',storageChanged); listSerial++; actionSerial++; accountSerial++; statusSerial++; profileSerial++;observationSerial++;fingerprintSerial++ }
  })

  function draftError(result: DraftResult) {
    if (result.ok) return ''
    switch (result.error) {
      case 'channel': return t('Select a registered Kick channel.', 'Kayıtlı bir Kick kanalı seçin.')
      case 'source': return t('Enter a stable source ID and valid source title.', 'Sabit kaynak kimliği ve geçerli kaynak başlığı girin.')
      case 'time': return draft.postArchive ? t('Edit review requires an exact completed signed stream observation.', 'Düzenleme incelemesi için kesin, tamamlanmış imzalı yayın gözlemi gerekir.') : t('Choose a completed broadcast (since 2000, at most 7 days).', 'Tamamlanmış bir yayın seçin (2000 sonrası, en fazla 7 gün).')
      case 'url': return t('Use an authorized HTTPS media URL without credentials, query or fragment; select HLS for a supported manifest.', 'Kimlik bilgisi, sorgu veya parça içermeyen izinli HTTPS medya bağlantısı kullanın; desteklenen manifest için HLS seçin.')
      case 'name': return t('Enter a valid media file name with the required extension.', 'Gerekli uzantıya sahip geçerli bir medya dosyası adı girin.')
      case 'upload': return t('Select an account and explicitly answer the audience question.', 'Hesap seçin ve hedef kitle sorusunu açıkça yanıtlayın.')
      case 'title': return t('Use {source_title}, {channel}, {date}; the rendered title must be 1–100 characters without < or >.', 'Şablonda {source_title}, {channel}, {date} kullanın; sonuç < veya > içermeyen 1–100 karakter olmalıdır.')
      case 'local_asset': return t('Select an available imported video; its stored name and identity must match.', 'Kullanılabilir içe aktarılan video seçin; kayıtlı adı ve kimliği eşleşmelidir.')
      case 'quality': return t('HLS height must be a whole number from 0 to 16384 (0 = highest).', 'HLS yüksekliği 0–16384 arasında tam sayı olmalıdır (0 = en yüksek).')
      case 'profile': return t('The applied profile no longer matches the draft. Apply it again or explicitly switch to manual policy.', 'Uygulanan profil artık taslakla eşleşmiyor. Yeniden uygulayın veya açıkça manuel politikaya geçin.')
      case 'candidate': return t('The signed candidate is no longer eligible for attachment. Refresh its exact identity and state.', 'İmzalı aday artık bağlanmaya uygun değil. Kesin kimliğini ve durumunu yenileyin.')
    }
  }

  async function create() {
    const checked = buildWorkflowRequest(draft, Date.now(), assets,selectedChannel)
    if (!allowed || !reviewScope || !selectedChannel || busy || loading || !valid || !checked.ok || (draft.account && !connectedAccount(status, selected, Date.now()))) return
    const key = scope, snapshotKey = formKey, serial = ++actionSerial,expectedScope=reviewScope,channel=selectedChannel,signed=draft.signedStream,observedKey=observationKey
    const payload = retrying && uncertain ? uncertain.payload : checked.payload
    const summary = `${payload.channel} / ${payload.source_id}\n${payload.name}${payload.profile_revision ? ` · ${t('profile revision', 'profil revizyonu')} ${payload.profile_revision}` : ''}${payload.hls ? `\nHLS: ${qualityLabel(payload.quality_height)}` : ''}`
    const question = payload.account_id
      ? t(`Queue this authorized source and then upload privately to ${selected?.label}?\n${summary}\n${checked.uploadTitle}`, `Bu izinli kaynak kuyruğa alınıp ardından ${selected?.label} hesabına özel (private) yüklensin mi?\n${summary}\n${checked.uploadTitle}`)
      : payload.local_asset_id ? t(`Verify this authorized imported video in the existing local library?\n${summary}`, `Bu izinli içe aktarılmış video mevcut yerel kitaplıkta doğrulansın mı?\n${summary}`) : t(`Queue this authorized completed VOD?\n${summary}`, `Bu izinli tamamlanmış VOD kuyruğa alınsın mı?\n${summary}`)
    const archiveConfirmation = payload.archive_copy ? '\n' + t('After source verification, also create a separate byte-for-byte copy in this channel’s managed archive. The primary media is retained; no YouTube upload.', 'Kaynak doğrulandıktan sonra bu kanalın yönetilen arşivinde ayrıca birebir kopya oluşturulsun. Ana medya korunur; YouTube yüklemesi yapılmaz.') : ''
    const editConfirmation = payload.post_archive ? '\n' + t('After verified archive receipts, wait for an explicit saved V3 project link. No render or upload starts.', 'Doğrulanmış arşiv makbuzlarından sonra açıkça kaydedilmiş V3 proje bağlantısını bekle. Render veya yükleme başlatılmaz.') : ''
    const signedConfirmation = signed ? `\n${t('Signed interval','İmzalı aralık')}: ${payload.start} → ${payload.end}${payload.candidate_id?`\n${t('Candidate','Aday')}: ${payload.candidate_id} (r${payload.candidate_revision})`:''}` : ''
    if (!confirm(question + signedConfirmation + archiveConfirmation + editConfirmation)) return
    busy = true; note = ''
    let submitted=false
    // A disconnect can invalidate the in-flight response before the HTTP call
    // settles. Retain the exact attempted request until an outcome is known.
    try {
      if(signed){
        if(!expectedScope||!channel||!observedKey)throw new Error(t('Observation identity unavailable','Gözlem kimliği kullanılamıyor'))
        const latest=await api.streams(channel.slug,expectedScope)
        if(!alive||key!==scope||serial!==actionSerial||observedKey!==observationKey)return
        observations=observationRows(latest.items,channel);observationScope=observedKey
        if(!currentSignedObservation(signed,observations,channel))throw new Error(t('Signed observation or candidate changed. Inspect its current state before attaching.','İmzalı gözlem veya aday değişti. Bağlamadan önce güncel durumunu inceleyin.'))
        const fresh=buildWorkflowRequest(draft,Date.now(),assets,selectedChannel)
        if(!allowed||!valid||formKey!==snapshotKey||!fresh.ok||JSON.stringify(fresh.payload)!==JSON.stringify(payload)||!validWorkflowScope(reviewScope)||reviewScope.dataId!==expectedScope.dataId||reviewScope.instanceId!==expectedScope.instanceId||(draft.account&&!connectedAccount(status,selected,Date.now())))throw new Error(t('Source, authorization or Core identity changed during verification. Review and approve it again.','Doğrulama sırasında kaynak, onay veya çekirdek kimliği değişti. Yeniden inceleyip onaylayın.'))
      }
      const digest=await workflowFingerprint(expectedScope,channel.id,payload)
      await withWorkflowReviewLock(async()=>{
        if(!alive||key!==scope||serial!==actionSerial||formKey!==snapshotKey||!authorized||!valid||digest!==fingerprint)throw new Error(t('Workflow authorization or identity changed','İş akışı onayı veya kimliği değişti'))
        const local=browserProjectDraftStorage(),record=beginWorkflowReview(local,expectedScope,channel.id,payload,digest)
        refreshDurableReview()
        if(!record)throw new Error(t('Durable review record is unavailable or conflicts. Inspect it before submitting.','Kalıcı inceleme kaydı kullanılamıyor veya çakışıyor. Göndermeden önce inceleyin.'))
        uncertain = { key: snapshotKey, payload, instance: coreIdentity }
        submitted=true
        const out = await api.createWorkflow(payload,expectedScope)
        if (!alive || key !== scope || serial !== actionSerial) return
        if(!workflowReceiptMatches(out,payload,channel.id,checked.uploadTitle))throw new Error(t('Workflow response could not be verified. Refresh before continuing.','İş akışı yanıtı doğrulanamadı. Devam etmeden önce yenileyin.'))
        items = [out, ...items.filter(x => x.id !== out.id)]
        if(!clearWorkflowReview(local,record))throw new Error(t('Workflow returned, but the local review record changed. Inspect before clearing it.','İş akışı döndü ancak yerel inceleme kaydı değişti. Temizlemeden önce inceleyin.'))
        refreshDurableReview();uncertain = null; authorizationKey = ''
        note = payload.candidate_id?t('Core returned the workflow for this exact candidate. Refresh observations to inspect its attached state.','Çekirdek bu kesin adayın iş akışını döndürdü. Bağlandı durumunu incelemek için gözlemleri yenileyin.'):t('Workflow returned by Core. An exact source retry returns the original job; a changed policy is refused.', 'Çekirdek iş akışını döndürdü. Aynı kaynak ve ayarlarla tekrar istek mevcut işi döndürür; değiştirilmiş ayarlar reddedilir.')
        onChanged()
      })
    } catch (e) {
      if (!alive || key !== scope || serial !== actionSerial) return
      if(!submitted){authorizationKey='';note=t('No workflow request was sent. Refresh and inspect the current evidence.','İş akışı isteği gönderilmedi. Güncel kanıtı yenileyip inceleyin.')+' '+message(e)}
      else if (e instanceof ApiError && e.status === 409) {
        authorizationKey=''
        note = t('Conflict: Core instance/data identity, signed candidate, source settings or account verification may have changed. Refresh and inspect the existing source before approving again. Do not change its ID to bypass the conflict.', 'Çakışma: çekirdek örneği/veri kimliği, imzalı aday, kaynak ayarları veya hesap doğrulaması değişmiş olabilir. Yeniden onaylamadan önce mevcut kaynağı yenileyip inceleyin. Çakışmayı aşmak için kimliğini değiştirmeyin.') + ' ' + message(e)
        if (draft.account) void refreshStatus()
      } else if (!(e instanceof ApiError) || e.status >= 500) {
        authorizationKey=''
        note = t('Result uncertain. Refresh the list or explicitly retry the same request and source ID. Do not create a second source ID.', 'Sonuç belirsiz. Listeyi yenileyin veya aynı kaynak kimliği ve aynı isteği açıkça tekrar gönderin. İkinci bir kaynak kimliği oluşturmayın.') + ' ' + message(e)
      } else { authorizationKey=''; note = t('Review the existing source before clearing or retrying the recorded request.','Kayıtlı isteği temizlemeden veya yeniden denemeden önce mevcut kaynağı inceleyin.')+' '+message(e) }
    } finally {
      if (serial === actionSerial) { busy = false; reloadQueued = false; if (alive) {refreshDurableReview();void load();if(signed)void loadObservations()} }
    }
  }

  function cancelable(w: Workflow) {
    const active = (state: string | undefined) => ['queued', 'running', 'waiting_space', 'needs_review'].includes(state || '')
    return !w.canceled && (active(w.download_state) || active(w.upload_state) || active(w.archive_state) || (!!w.spec.account_id && w.download_state === 'succeeded' && !w.upload_job_id && !w.error) || (!!w.spec.archive_copy && w.download_state === 'succeeded' && !w.archive_job_id && !w.error) || (w.spec.post_archive === 'edit_review' && w.edit_review?.state !== 'linked'))
  }
  function reviewReady(w:Workflow) {
    return !!reviewScope && allowed && listCurrent && !loading && !busy && !health?.paused && !w.canceled && w.spec.post_archive==='edit_review' && w.edit_review?.state==='awaiting_edit' && w.edit_review.revision===1 && !!w.edit_review.source_asset_id
  }
  async function loadReviewProjects(w:Workflow,more=false) {
    const expectedScope=reviewScope
    if (!expectedScope || !reviewReady(w) || (more && (reviewWorkflowID!==w.id || !reviewCursor))) return
    const key=scope,serial=++actionSerial,source=w.edit_review!.source_asset_id!
    if (!more) { reviewWorkflowID=w.id; reviewProjects=[]; reviewCursor=''; reviewProjectID='' }
    busy=true; note=''
    try {
      const page=await api.projects(more?reviewCursor:'',expectedScope)
      if (!alive || key!==scope || serial!==actionSerial) return
      const candidates=page.items.filter(p=>workflowReviewProjectEligible(p,source))
      reviewProjects=more?[...reviewProjects,...candidates.filter(p=>!reviewProjects.some(x=>x.id===p.id))]:candidates
      reviewCursor=page.next_cursor
    } catch(e) { if(alive&&key===scope&&serial===actionSerial) note=message(e) }
    finally { if(serial===actionSerial) { busy=false; if(reloadQueued&&alive){reloadQueued=false;void load()} } }
  }
  async function linkReview(w:Workflow) {
    const project=reviewProjects.find(p=>p.id===reviewProjectID)
    const expectedScope=reviewScope
    if (!expectedScope||!reviewReady(w)||reviewWorkflowID!==w.id||!project||!workflowReviewProjectEligible(project,w.edit_review!.source_asset_id!)) return
    if (!confirm(t(`Link saved project "${project.name}" revision ${project.revision} to this exact source? The link is permanent; no rendering or upload is started.`,`"${project.name}" kayıtlı projesinin ${project.revision}. revizyonu bu kesin kaynağa bağlansın mı? Bağlantı kalıcıdır; render veya yükleme başlatılmaz.`))) return
    const key=scope,serial=++actionSerial
    busy=true;note=''
    try {
      const result=await api.linkWorkflowEditReview(w.id,{revision:1,project_id:project.id,project_revision:project.revision,confirmed:true},expectedScope)
      if(!alive||key!==scope||serial!==actionSerial)return
      if(result.id!==w.id||result.edit_review?.state!=='linked'||result.edit_review.revision!==2||result.edit_review.project_id!==project.id||result.edit_review.project_revision!==project.revision||result.edit_review.source_asset_id!==w.edit_review!.source_asset_id) throw new Error(t('Link not confirmed; refresh the workflow.', 'Bağlantı doğrulanmadı; iş akışını yenileyin.'))
      items=items.map(x=>x.id===w.id?result:x)
      reviewWorkflowID='';reviewProjects=[];reviewCursor='';reviewProjectID=''
      note=t('Exact saved revision linked. No render or upload was queued.', 'Kesin kayıtlı revizyon bağlandı. Render veya yükleme kuyruğa alınmadı.')
      onChanged()
    } catch(e) {if(alive&&key===scope&&serial===actionSerial)note=t('Link outcome requires refresh before retry.','Tekrar denemeden önce bağlantı sonucunu yenileyin.')+' '+message(e)}
    finally {if(serial===actionSerial){busy=false;reloadQueued=false;if(alive)void load()}}
  }
  async function cancel(w: Workflow) {
    if (!allowed || !reviewScope || !listCurrent || loading || busy || !cancelable(w) || !confirm(t('Cancel this chain and request active work to stop? Completed copies and uploads are retained.', 'Zincir iptal edilip çalışan işin durması istensin mi? Tamamlanan kopyalar ve yüklemeler korunur.'))) return
    const serial = ++actionSerial, key = scope, expectedScope=reviewScope
    busy = true; note = ''
    try {
      const result = await api.cancelWorkflow(w.id,expectedScope)
      if (!alive || serial !== actionSerial || key !== scope) return
      if(result.id!==w.id)throw new Error(t('Unexpected workflow response. Refresh before retrying.','Beklenmeyen iş akışı yanıtı. Tekrar denemeden önce yenileyin.'))
      items = items.map(x => x.id === w.id ? result : x); onChanged()
    } catch (e) { if (alive && serial === actionSerial && key === scope) {listCurrent=false;note=t('Cancellation outcome requires review. Refresh before retrying.','İptal sonucu inceleme gerektiriyor. Tekrar denemeden önce yenileyin.')+' '+message(e)} }
    finally { if (serial === actionSerial) { busy = false; reloadQueued = false; if (alive) void load() } }
  }

  async function resume(w: Workflow, stage: 'download' | 'upload' | 'archive') {
    const jobID = stage === 'download' ? w.download_job_id : stage === 'archive' ? w.archive_job_id : w.upload_job_id
    const action = resumeAction(stage, stage === 'download' ? w.download_state : stage === 'archive' ? w.archive_state : w.upload_state, w.canceled, !!w.spec.local_asset_id)
    const kind = stage === 'upload' ? 'youtube_upload' : stage === 'archive' ? 'channel_archive' : workflowSourceKind(w.spec)
    if (!allowed || !reviewScope || !listCurrent || loading || busy || !jobID || !action || !can(kind)) return
    const question = stage === 'archive'
      ? t('Ask Core to reconcile the existing archive copy or continue its verified partial? The same job and source identity are required. Existing files are never replaced.', 'Çekirdek mevcut arşiv kopyasını doğrulasın veya doğrulanmış kısmi kopyadan devam etsin mi? Aynı iş ve kaynak kimliği gereklidir. Mevcut dosyalar değiştirilmez.')
      : action === 'reconcile'
      ? t('Ask Core to reconcile the completed local file or continue the same job from a verified checkpoint? A fresh download is not allowed after uncertainty.', 'Çekirdek tamamlanmış yerel dosyayı doğrulasın veya aynı işi doğrulanmış kontrol noktasından sürdürsün mü? Belirsiz sonuçtan sonra sıfırdan indirme yapılamaz.')
      : action === 'checkpoint'
        ? t('Ask Core to resume the existing verified upload checkpoint? A new upload is not allowed for this review.', 'Çekirdek mevcut doğrulanmış yükleme kontrol noktasından devam etsin mi? Bu inceleme için yeni yükleme başlatılamaz.')
        : t('Ask Core to resume the existing job after resolving storage? Core checks whether a safe retry is possible.', 'Depolama sorunu çözüldükten sonra çekirdek mevcut işi sürdürsün mü? Güvenli tekrarın mümkün olup olmadığını çekirdek kontrol eder.')
    if (!confirm(question)) return
    const serial = ++actionSerial, key = scope,expectedScope=reviewScope
    busy = true; note = ''
    try {
      const job = await api.resumeJob(jobID,expectedScope,stage==='archive'?30*60_000:15_000)
      if (!alive || key !== scope || serial !== actionSerial) return
      if (job.id !== jobID || job.kind !== kind) throw new Error(t('Unexpected job response. Refresh before retrying.', 'Beklenmeyen iş yanıtı. Tekrar denemeden önce yenileyin.'))
      items = items.map(x => x.id !== w.id ? x : stage === 'download' ? { ...x, download_state: job.state } : stage === 'archive' ? { ...x, archive_state: job.state } : { ...x, upload_state: job.state })
      note = t(`Core returned job state: ${job.state}. Inspect the queue for retry limits; this is not a dispatch confirmation.`, `Çekirdek iş durumunu döndürdü: ${job.state}. Tekrar sınırları için kuyruğu inceleyin; bu, işin başladığına dair onay değildir.`); onChanged()
    } catch (e) { if (alive && serial === actionSerial && key === scope) {listCurrent=false;note=t('Resume outcome requires review. Refresh the existing job before retrying.','Sürdürme sonucu inceleme gerektiriyor. Tekrar denemeden önce mevcut işi yenileyin.')+' '+message(e)} }
    finally { if (serial === actionSerial) { busy = false; reloadQueued = false; if (alive) void load() } }
  }
  function resumeLabel(stage: 'download' | 'upload' | 'archive', state: Workflow['download_state'] | undefined) {
    if (stage === 'archive') return state === 'needs_review' ? t('Reconcile or resume archive copy', 'Arşiv kopyasını doğrula veya sürdür') : t('Resume archive after space check', 'Alan kontrolünden sonra arşivi sürdür')
    if (state === 'needs_review') return stage === 'download' ? t('Reconcile or resume download checkpoint', 'İndirmeyi doğrula veya kontrol noktasından sürdür') : t('Resume upload checkpoint', 'Yükleme kontrol noktasını sürdür')
    return stage === 'download' ? t('Resume download after space check', 'Alan kontrolünden sonra indirmeyi sürdür') : t('Request safe upload resume', 'Güvenli yükleme sürdürmesi iste')
  }
</script>

<section class="panel">
  <div class="panel-head"><h2>{t('Completed VOD automation', 'Tamamlanan VOD otomasyonu')}</h2><button class="quiet" onclick={() => { void load(); if (ytAllowed) void loadAccounts() }} disabled={!scope || loading || busy || accountsLoading}>{t('Refresh', 'Yenile')}</button></div>
  <div class="padded">
    <p class="hint">{t('Supply an authorized completed HTTPS media URL, finite unencrypted HLS URL, or an imported local video. Each channel/source ID has one workflow. An explicitly applied archive profile can add a physical channel copy; optional YouTube upload runs only after verification and is always private. This does not discover Kick VODs.', 'İzinli tamamlanmış HTTPS medya bağlantısı, sonlu şifresiz HLS bağlantısı veya içe aktarılmış yerel video seçin. Her kanal/kaynak kimliği için tek iş akışı bulunur. Açıkça uygulanan arşiv profili fiziksel kanal kopyası ekleyebilir; isteğe bağlı YouTube yüklemesi doğrulamadan sonra çalışır ve daima özeldir (private). Bu işlem Kick VOD keşfi yapmaz.')}</p>
    {#if !allowed}<p class="hint warning-text">{health?.capabilities.vod_workflows?.reason || t('Workflow unavailable', 'İş akışı kullanılamıyor')}</p>{/if}
    {#if allowed&&!reviewScope}<p class="hint warning-text" role="status">{t('Current Core and data identity are required. Reconnect and refresh before authorizing or changing a workflow.','Güncel çekirdek ve veri kimliği gerekir. İş akışını onaylamadan veya değiştirmeden önce yeniden bağlanıp yenileyin.')}</p>{/if}
    <form onsubmit={e => { e.preventDefault(); void create() }}>
      <label class="field">{t('Registered channel', 'Kayıtlı kanal')}<select bind:value={draft.channel} onchange={channelChanged} disabled={!allowed || busy || profileBusy}><option value="">—</option>{#if draft.channel && !registered.some(c => c.slug === draft.channel)}<option value={draft.channel}>{draft.channel} ({t('unavailable', 'kullanılamıyor')})</option>{/if}{#each registered as c (c.id)}<option value={c.slug}>{c.slug}</option>{/each}</select></label>
      {#if selectedChannel}
        <p class="hint">{t('Channel chat capture preference', 'Kanal sohbet toplama tercihi')}: {chatPreference === 'tracking_disabled' ? t('Tracking disabled', 'Takip kapalı') : chatPreference === 'chat_disabled' ? t('Chat disabled', 'Sohbet kapalı') : chatPreference === 'enabled' ? t('Enabled', 'Açık') : t('Unknown', 'Bilinmiyor')}. {t('Manage this separately in Channels. It controls incoming signed chat events, not historical recovery or proof of complete delivery.', 'Bu ayarı Kanallar bölümünde ayrı yönetin. Gelen imzalı sohbet olaylarını kontrol eder; geçmişi geri getirmez veya eksiksiz teslimatı kanıtlamaz.')}</p>
      {/if}
      <fieldset disabled={!allowed || busy || profileBusy || !selectedChannel}>
        <legend>{t('Saved channel policy', 'Kayıtlı kanal politikası')}</legend>
        <p class="hint">{t('Load and apply a saved revision explicitly. Saving a profile never starts a workflow or authorizes a source. Off disables the saved profile; a manually authorized workflow is still possible.', 'Kayıtlı revizyonu açıkça yükleyip uygulayın. Profil kaydetmek iş akışını başlatmaz veya kaynağa izin vermez. Kapalı, kayıtlı profili devre dışı bırakır; manuel onaylı iş akışı yine mümkündür.')}</p>
        <button type="button" class="secondary" onclick={() => void loadProfile()}>{profileBusy ? t('Working…', 'İşleniyor…') : t('Load saved profile', 'Kayıtlı profili yükle')}</button>
        {#if currentProfile}
          <p class="hint">{t('Saved revision', 'Kayıtlı revizyon')}: {currentProfile.revision} · {currentProfile.mode === 'off' ? t('Off', 'Kapalı') : currentProfile.mode === 'archive' ? t('Archive only', 'Sadece arşiv') : t('Private upload', 'Özel yükleme')}</p>
          {#if currentProfile.mode !== 'off'}<p class="hint">{t('Saved HLS quality', 'Kayıtlı HLS kalitesi')}: {qualityLabel(currentProfile.quality_height)}</p>{/if}
          {#if currentProfile.mode === 'archive'}<p class="hint">{t('Saved physical channel copy', 'Kayıtlı fiziksel kanal kopyası')}: {currentProfile.archive_copy ? t('Enabled', 'Açık') : t('Disabled (primary library only)', 'Kapalı (yalnız ana kitaplık)')}</p>{/if}
          {#if currentProfile.post_archive==='edit_review'}<p class="hint">{t('Saved policy: explicit edit review after archive.', 'Kayıtlı politika: arşiv sonrası açık düzenleme incelemesi.')}</p>{/if}
          {#if currentProfile.mode === 'private_upload'}<p class="hint">{t('Saved account', 'Kayıtlı hesap')}: {accounts.find(a => a.id === currentProfile?.account_id)?.label || currentProfile.account_id} · {t('Title template', 'Başlık şablonu')}: {currentProfile.title_template || t('Default', 'Varsayılan')} · {t('Thumbnail', 'Kapak')}: {thumbnails.find(a => a.id === currentProfile?.thumbnail_asset_id)?.name || currentProfile.thumbnail_asset_id || '—'} · {t('Made for kids', 'Çocuklara özel')}: {currentProfile.made_for_kids ? t('Yes', 'Evet') : t('No', 'Hayır')}</p>{/if}
          <button type="button" class="secondary" onclick={applyProfile} disabled={currentProfile.mode === 'off' || !profileSourceCompatible(draft, currentProfile)}>{t('Apply saved profile', 'Kayıtlı profili uygula')}</button>
          {#if !profileSourceCompatible(draft, currentProfile)}<p class="hint warning-text">{t('Select an HLS URL below to apply this exact-height profile. Direct URLs and imported files do not support it.', 'Bu tam yükseklik profilini uygulamak için aşağıdan HLS bağlantısı seçin. Doğrudan bağlantılar ve içe aktarılan dosyalar bu tercihi desteklemez.')}</p>{/if}
          <label class="field">{t('Mode to save', 'Kaydedilecek mod')}<select bind:value={profileMode} onchange={e => profileModeChanged(e.currentTarget.value)}><option value="off">{t('Off', 'Kapalı')}</option><option value="archive">{t('Archive only', 'Sadece arşiv')}</option><option value="private_upload">{t('Private upload', 'Özel yükleme')}</option></select></label>
          {#if profileMode !== 'off'}
            <label class="field">{t('HLS quality to save (optional)', 'Kaydedilecek HLS kalitesi (isteğe bağlı)')}<input type="number" min="0" max="16384" step="1" bind:value={profileFields.qualityHeight} placeholder="0" /></label>
            <p class="hint">{t('0 or empty selects the highest available HLS variant. A positive height must exist in the selected playlist; it cannot be used with direct URLs or local files. Saving does not inspect or download any source.', '0 veya boş değer mevcut en yüksek HLS varyantını seçer. Pozitif yükseklik seçilen listede bulunmalıdır; doğrudan bağlantı veya yerel dosya ile kullanılamaz. Kaydetme sırasında kaynak incelenmez veya indirilmez.')}</p>
          {/if}
          {#if profileMode === 'archive'}
            <label class="check-label"><input type="checkbox" checked={profileFields.archiveCopy} onchange={e=>{profileFields.archiveCopy=e.currentTarget.checked;if(!profileFields.archiveCopy)profileFields.postArchive=undefined}} />{t('Create a physical channel archive copy after verification', 'Doğrulama sonrası fiziksel kanal arşiv kopyası oluştur')}</label>
            {#if profileFields.archiveCopy}<label class="check-label"><input type="checkbox" checked={profileFields.postArchive==='edit_review'} onchange={e=>profileFields.postArchive=e.currentTarget.checked?'edit_review':undefined} />{t('Wait for manual edit review after archive (signed stream required)', 'Arşiv sonrası manuel düzenleme incelemesini bekle (imzalı yayın gerekir)')}</label>{/if}
            <p class="hint">{t('Optional; off by default. The primary media remains in the library. The additional copy consumes disk space. Saving does not authorize a source or start any job.', 'İsteğe bağlıdır; varsayılan olarak kapalıdır. Ana medya kitaplıkta kalır. Ek kopya disk alanı kullanır. Kaydetmek kaynağı onaylamaz veya iş başlatmaz.')}</p>
          {/if}
          {#if profileMode === 'private_upload'}
            <p class="hint">{t('Edit the saved policy independently of the active workflow draft. These settings do not change that draft until you apply the saved revision.', 'Kayıtlı politikayı mevcut iş akışı taslağından bağımsız düzenleyin. Kayıtlı revizyonu uygulayana kadar bu ayarlar taslağı değiştirmez.')}</p>
            <label class="field">{t('Profile upload account', 'Profil yükleme hesabı')}<select bind:value={profileFields.account} disabled={!ytAllowed || accountsLoading}><option value="">—</option>{#if profileFields.account && !accounts.some(a => a.id === profileFields.account)}<option value={profileFields.account}>{profileFields.account} ({t('unavailable', 'kullanılamıyor')})</option>{/if}{#each accounts as a (a.id)}<option value={a.id}>{a.label} · {a.channel_id}</option>{/each}</select></label>
            <label class="field">{t('Profile title template', 'Profil başlık şablonu')}<input bind:value={profileFields.template} maxlength="512" /></label>
            <label class="field">{t('Profile thumbnail', 'Profil kapak dosyası')}<select bind:value={profileFields.thumb}><option value="">—</option>{#if profileFields.thumb && !thumbnails.some(a => a.id === profileFields.thumb)}<option value={profileFields.thumb}>{profileFields.thumb} ({t('unavailable', 'kullanılamıyor')})</option>{/if}{#each thumbnails as a (a.id)}<option value={a.id}>{a.name}</option>{/each}</select></label>
            <label class="field">{t('Profile made for kids?', 'Profil çocuklara özel mi?')}<select bind:value={profileFields.kids}><option value="">—</option><option value="yes">{t('Yes', 'Evet')}</option><option value="no">{t('No', 'Hayır')}</option></select></label>
            <p class="hint">{t('Visibility: private only.', 'Görünürlük: yalnızca özel (private).')}</p>
          {/if}
          <button type="button" class="secondary" disabled={!profileSaveReady} onclick={() => void saveProfile()}>{t('Save profile', 'Profili kaydet')}</button>
        {/if}
        {#if draft.appliedProfile}<p class="hint">{t('Applied revision', 'Uygulanan revizyon')}: {draft.appliedProfile.profile.revision}. {t('Upload fields, HLS quality and physical copy preference are locked to this policy.', 'Yükleme alanları, HLS kalitesi ve fiziksel kopya tercihi bu politikaya kilitlendi.')}</p><button type="button" class="secondary" onclick={detachProfile}>{t('Use manual policy', 'Manuel politika kullan')}</button>{/if}
        {#if draft.archiveCopy}<p class="hint">{t('Applied policy: create a separate channel archive copy after verification; retain primary media.', 'Uygulanan politika: doğrulamadan sonra ayrı kanal arşiv kopyası oluştur; ana medyayı koru.')}</p>{#if !archiveAllowed}<p class="hint warning-text">{health?.capabilities.channel_archive?.reason || t('Physical channel archive is currently unavailable.', 'Fiziksel kanal arşivi şu anda kullanılamıyor.')}</p>{/if}{/if}
        {#if draft.postArchive}<p class="hint">{t('Applied policy: wait for a manually linked saved V3 project. Choose a signed stream below; no automatic render or upload.', 'Uygulanan politika: manuel bağlanan kayıtlı V3 projeyi bekle. Aşağıdan imzalı yayın seçin; otomatik render veya yükleme yok.')}</p>{/if}
        {#if !profileCompatible}<p class="hint warning-text">{t('Load the current saved profile and apply it again, or explicitly detach the policy. The current draft is unchanged.', 'Güncel kayıtlı profili yükleyip yeniden uygulayın veya açıkça manuel politikaya geçin. Mevcut taslak değişmedi.')}</p>{/if}
      </fieldset>
      {#if profileNote}<p class="hint" role="status">{profileNote}</p>{/if}
      <label class="field">{t('Stable source ID', 'Sabit kaynak kimliği')}<input bind:value={draft.sourceID} oninput={changed} maxlength="128" placeholder="vod-123" disabled={!allowed || busy} /></label>
      <label class="field">{t('Source title', 'Kaynak başlığı')}<input bind:value={draft.title} oninput={changed} maxlength="512" disabled={!allowed || busy} /></label>
      <fieldset disabled={!allowed||busy||!selectedChannel?.broadcaster_id||!reviewScope}>
        <legend>{t('Signed stream and source candidates','İmzalı yayın ve kaynak adayları')}</legend>
        <button type="button" class="secondary" disabled={observationBusy} onclick={loadObservations}>{t('Load stored observations','Kayıtlı gözlemleri yükle')}</button>
        <label class="field">{t('Observed completed stream','Gözlemlenen tamamlanmış yayın')}<select disabled={observationBusy} value={draft.signedStream?observationIdentity(draft.signedStream):''} onchange={e=>useObservation(e.currentTarget.value)}><option value="">{t('Manual interval (not verified)','Manuel aralık (doğrulanmamış)')}</option>{#if draft.signedStream&&!matchingObservations.some(row=>observationIdentity(row)===observationIdentity(draft.signedStream!))}<option disabled value={observationIdentity(draft.signedStream)}>{draft.signedStream.started_at} · {t('Refresh required','Yenileme gerekiyor')}</option>{/if}{#each matchingObservations as row (observationIdentity(row))}<option disabled={!currentSignedObservation(row,matchingObservations,selectedChannel)} value={observationIdentity(row)}>{row.title} · {row.started_at} · {observationStateLabel(row)}</option>{/each}</select></label>
        {#if observationNote}<p class="hint" role="status">{observationNote}</p>{/if}
        {#if matchingObservations.some(row=>row.workflow_candidate!==undefined)}
          <ul aria-label={t('Signed source candidate states','İmzalı kaynak adaylarının durumları')}>
            {#each matchingObservations.filter(row=>row.workflow_candidate!==undefined) as row (observationIdentity(row))}
              <li><strong>{observationStateLabel(row)}</strong> · {row.title} · {row.started_at} → {row.ended_at}
                {#if workflowObservationState(row,selectedChannel)==='attached'}<p class="hint">{t('Existing workflow ID','Mevcut iş akışı kimliği')}: {row.workflow_candidate?.workflow_id}</p>
                {:else if workflowObservationState(row,selectedChannel)==='waiting_source'}<p class="hint">{t('Select this candidate, then supply an authorized media URL or imported video.','Bu adayı seçin, ardından izinli medya bağlantısı veya içe aktarılmış video sağlayın.')}</p>
                {:else}<p class="hint warning-text">{t('Attachment disabled. Inspect signed evidence before continuing.','Bağlama devre dışı. Devam etmeden önce imzalı kanıtı inceleyin.')}</p>{/if}
              </li>
            {/each}
          </ul>
        {/if}
        <p class="hint">{t('A signed interval is not proof that the selected file or URL belongs to it. No VOD discovery or historical chat recovery is performed.','İmzalı aralık, seçili dosya veya bağlantının o yayına ait olduğunun kanıtı değildir. VOD keşfi veya geçmiş sohbet kurtarma yapılmaz.')}</p>
      </fieldset>
      {#if draft.signedStream}
        <p class="hint">{draft.signedStream.started_at} → {draft.signedStream.ended_at}</p>
        {#if draft.signedStream.workflow_candidate}<p class="hint">{t('Exact candidate','Kesin aday')}: {draft.signedStream.workflow_candidate.id} · r{draft.signedStream.workflow_candidate.revision}</p>{/if}
        {#if !signedCurrent}<p class="hint warning-text" role="alert">{t('Selected observation is stale, unavailable, or already attached. Refresh and explicitly select a waiting candidate.','Seçilen gözlem eski, kullanılamıyor veya zaten bağlı. Yenileyip bekleyen adayı açıkça seçin.')}</p>{/if}
        <button type="button" class="secondary" disabled={!allowed||busy} onclick={()=>useObservation('')}>{t('Use manual interval','Manuel aralık kullan')}</button>
      {:else}
        <label class="field">{t('Started (local time)', 'Başlangıç (yerel saat)')}<input type="datetime-local" bind:value={draft.start} oninput={changed} disabled={!allowed || busy} /></label>
        <label class="field">{t('Ended (local time)', 'Bitiş (yerel saat)')}<input type="datetime-local" bind:value={draft.end} oninput={changed} disabled={!allowed || busy} /></label>
      {/if}
      <p class="hint">{t('Enter times in your device time zone. The title date is converted to Europe/Istanbul.', 'Saatleri cihazınızın saat dilimine göre girin. Başlık tarihi Europe/Istanbul saatine dönüştürülür.')}</p>
      <label class="field">{t('Source type', 'Kaynak türü')}<select bind:value={draft.sourceMode} onchange={sourceModeChanged} disabled={!allowed || busy || fixedHLSProfile}><option value="url">{t('HTTPS media URL', 'HTTPS medya bağlantısı')}</option><option value="local">{t('Imported local video', 'İçe aktarılmış yerel video')}</option></select></label>
      {#if draft.sourceMode === 'local'}
        <p class="hint">{t('If the video is not in the list, import the authorized original from Studio → Import local media, then return to Channels and select the verified library entry. Import before filling this form; switching views may discard the draft. No automatic download is attempted.','Video listede yoksa izinli kaynak dosyayı Stüdyo → Yerel medya içe aktar ile ekleyin, ardından Kanallar bölümüne dönüp doğrulanmış kitaplık kaydını seçin. Formu doldurmadan önce içe aktarın; görünüm değiştirmek taslağı kaybettirebilir. Otomatik indirme denenmez.')}</p>
        <label class="field">{t('Imported video', 'İçe aktarılmış video')}<select value={draft.localAssetID} onchange={e => localAssetChanged(e.currentTarget.value)} disabled={!allowed || busy}><option value="">—</option>{#if draft.localAssetID && !localVideos.some(a => a.id === draft.localAssetID)}<option value={draft.localAssetID}>{draft.name} ({t('unavailable', 'kullanılamıyor')})</option>{/if}{#each localVideos as a (a.id)}<option value={a.id}>{a.name} · {a.id.slice(0, 8)}</option>{/each}</select></label>
        <p class="hint">{t('File name', 'Dosya adı')}: {draft.name || '—'}. {t('Core verifies the existing library asset; no provider download is started.', 'Çekirdek mevcut kitaplık dosyasını doğrular; sağlayıcıdan indirme başlatılmaz.')}</p>
      {:else}
        <label class="check-label"><input type="checkbox" checked={draft.hls} onchange={e => hlsChanged(e.currentTarget.checked)} disabled={!allowed || busy || fixedHLSProfile} />HLS (.m3u8 → .ts)</label>
        <label class="field">{t('Authorized media URL', 'İzinli medya bağlantısı')}<input type="url" bind:value={draft.url} oninput={changed} maxlength="8192" disabled={!allowed || busy} /></label>
        <label class="field">{t('File name', 'Dosya adı')}<input bind:value={draft.name} oninput={changed} maxlength="180" placeholder={draft.hls ? 'video.ts' : 'video.mp4'} disabled={!allowed || busy} /></label>
        {#if draft.hls}<label class="field">{t('HLS quality height (optional)', 'HLS kalite yüksekliği (isteğe bağlı)')}<input type="number" min="0" max="16384" step="1" bind:value={draft.qualityHeight} oninput={changed} placeholder="0" disabled={!allowed || busy || !!draft.appliedProfile} /></label><p class="hint">{t('0 or empty selects the highest available variant; enter an exact advertised height, for example 1080.', '0 veya boş değer mevcut en yüksek varyantı seçer; örneğin 1080 gibi listelenen tam yüksekliği girin.')}</p>{/if}
      {/if}
      {#if !can(downloadKind)}<p class="hint warning-text">{health?.capabilities[downloadKind]?.reason || t('Selected source mode is unavailable', 'Seçilen kaynak modu kullanılamıyor')}</p>{/if}
      <label class="field">{t('Automatic private upload (optional)', 'Otomatik özel (private) yükleme (isteğe bağlı)')}<select bind:value={draft.account} onchange={changed} disabled={!allowed || busy || accountsLoading || !!draft.appliedProfile}><option value="">{t('Archive only', 'Sadece arşiv')}</option>{#if draft.account && !selected}<option value={draft.account}>{t('Unavailable selected account', 'Seçilen hesap kullanılamıyor')}</option>{/if}{#each accounts as a (a.id)}<option value={a.id}>{a.label} · {a.channel_id}</option>{/each}</select></label>
      {#if !ytAllowed}<p class="hint">{t('Automatic upload is unavailable; explicitly choose Archive only to continue without uploading.', 'Otomatik yükleme kullanılamıyor; yüklemesiz devam etmek için açıkça Sadece arşiv seçin.')}</p>{/if}
      {#if draft.account}
        <p class="hint" role="status">{statusLoading || accountsLoading ? t('Checking selected account…', 'Seçilen hesap kontrol ediliyor…') : accountReady ? t('Selected account is verified and idle.', 'Seçilen hesap doğrulanmış ve boşta.') : t('Selected account is not currently verified and idle. Open the YouTube panel to verify it, then refresh here.', 'Seçilen hesap şu anda doğrulanmış ve boşta değil. YouTube panelinde doğrulayın, ardından burada yenileyin.')}</p>
        <button type="button" class="secondary" disabled={!ytAllowed || busy || accountsLoading || statusLoading} onclick={() => { void loadAccounts() }}>{t('Refresh account status', 'Hesap durumunu yenile')}</button>
        <label class="field">{t('Title template (Istanbul date)', 'Başlık şablonu (İstanbul tarihi)')}<input bind:value={draft.template} oninput={changed} maxlength="512" disabled={!allowed || busy || !!draft.appliedProfile} /></label>
        <p class="hint">{t('Rendered title:', 'Oluşturulacak başlık:')} {validated.ok ? validated.uploadTitle : '—'}</p>
        <label class="field">{t('Thumbnail asset', 'Kapak dosyası')}<select bind:value={draft.thumb} onchange={changed} disabled={!allowed || busy || !!draft.appliedProfile}><option value="">—</option>{#if draft.thumb && !thumbnails.some(a => a.id === draft.thumb)}<option value={draft.thumb}>{t('Unavailable thumbnail', 'Kapak dosyası kullanılamıyor')}</option>{/if}{#each thumbnails as a (a.id)}<option value={a.id}>{a.name}</option>{/each}</select></label>
        <label class="field">{t('Made for kids?', 'Çocuklara özel mi?')}<select bind:value={draft.kids} onchange={changed} disabled={!allowed || busy || !!draft.appliedProfile}><option value="">—</option><option value="yes">{t('Yes', 'Evet')}</option><option value="no">{t('No', 'Hayır')}</option></select></label>
        <p class="hint">{t('Visibility: private only.', 'Görünürlük: yalnızca özel (private).')}</p>
      {/if}
      {#if accountError}<p class="hint warning-text" role="alert">{accountError}</p>{/if}
      {#if matching}<p class="hint warning-text">{t('This channel/source ID is already listed. Core returns the original workflow only for an exact retry; changed settings conflict.', 'Bu kanal/kaynak kimliği zaten listede. Çekirdek yalnızca aynı istek için mevcut iş akışını döndürür; değişen ayarlar çakışır.')}</p>{/if}
      {#if durableReview.status==='ok' && !busy}<p class="hint warning-text" role="alert">{retryScopeCurrent?t('A previous request has an uncertain result. Re-enter its exact source ID and settings to match the recorded fingerprint; authorize again.', 'Önceki isteğin sonucu belirsiz. Kayıtlı parmak iziyle eşleşmesi için aynı kaynak kimliği ve ayarları yeniden girin; tekrar onaylayın.'):t('The previous Core or data identity is no longer verified. Inspect the previous outcome before clearing the retry record; retrying under a different or unknown identity is disabled.','Önceki çekirdek veya veri kimliği artık doğrulanamıyor. Tekrar kaydını temizlemeden önce önceki sonucu inceleyin; farklı veya bilinmeyen kimlikle tekrar gönderim kapalı.')}</p><p class="hint">{durableReview.record.channel} · {new Date(durableReview.record.savedAt).toLocaleString(lang)} · {t('Core','Çekirdek')}: {durableReview.record.scope.instanceId} · {t('Data','Veri')}: {durableReview.record.scope.dataId}{#if durableReview.record.candidateId} · {t('Candidate','Aday')}: {durableReview.record.candidateId} (r{durableReview.record.candidateRevision}){/if}{#if durableReview.record.profileRevision} · {t('Profile','Profil')} r{durableReview.record.profileRevision}{/if}</p><div class="button-group wrap">{#if uncertain&&!retrying&&retryScopeCurrent}<button type="button" class="secondary" onclick={restoreRetry}>{t('Restore exact request', 'Aynı isteği geri getir')}</button>{/if}<button type="button" class="secondary" onclick={dismissRetry} disabled={!reviewScope||!listCurrent}>{t('Clear retry after checking', 'Kontrol sonrası tekrar kaydını temizle')}</button></div>{:else if durableReview.status!=='none'&&durableReview.status!=='ok'}<p class="hint warning-text" role="alert">{t('Durable workflow review storage could not be verified. New submissions are disabled until the local evidence is recovered.','Kalıcı iş akışı inceleme kaydı doğrulanamadı. Yerel kanıt kurtarılana kadar yeni gönderimler kapalı.')}</p><button type="button" class="quiet" onclick={refreshDurableReview}>{t('Check review record','İnceleme kaydını kontrol et')}</button>{/if}
      {#if !validated.ok && draft.channel}<p class="hint">{draftError(validated)}</p>{/if}
      <label class="check-label"><input type="checkbox" checked={authorized} onchange={e => { authorizationKey = e.currentTarget.checked ? formKey : '' }} disabled={!allowed || busy} />{draft.sourceMode === 'local' ? t('I have permission to use this imported video and approve the selected workflow policy.', 'Bu içe aktarılmış videoyu kullanma yetkim var; seçilen iş akışı politikasını onaylıyorum.') : t('I have permission to download and use this source and approve the selected workflow policy.', 'Bu kaynağı indirme ve kullanma yetkim var; seçilen iş akışı politikasını onaylıyorum.')}</label>
      <button class="primary" type="submit" disabled={!allowed || busy || loading || !valid}>{retrying || matching ? t('Submit exact source retry', 'Aynı kaynak isteğini tekrar gönder') : draft.signedStream?.workflow_candidate ? t('Attach authorized source','İzinli kaynağı bağla') : t('Create VOD workflow', 'VOD iş akışı oluştur')}</button>
    </form>
    {#if note}<p role="status">{note}</p>{/if}
    {#if listError}<p class="hint warning-text" role="alert">{t('Workflow list could not be refreshed. Actions on listed jobs are disabled.', 'İş akışı listesi yenilenemedi. Listedeki işlerin işlemleri devre dışı.') } {listError}</p>{/if}
    {#if !demo}
      {#each items as w (w.id)}
        <article class="job-row">
          <strong>{w.spec.source_title}</strong><p class="hint">{w.spec.channel} · {w.spec.source_id}</p>
          <p>{w.spec.local_asset_id ? t('Local verification', 'Yerel doğrulama') : t('Download', 'İndirme')}: {w.download_state} · {t('Upload', 'Yükleme')}: {w.upload_state || (w.spec.account_id ? t('not queued yet', 'henüz kuyrukta değil') : t('none', 'yok'))}</p>
          {#if [w.download_state,w.upload_state,w.archive_state].includes('queued')}<p class="hint">{t('Queued does not mean ready to start. Inspect the matching job in Queue for retry deadlines and recorded transfer-policy waits.','Kuyrukta olmak başlamaya hazır olmak değildir. Tekrar sınırları ve kayıtlı transfer politikası beklemeleri için eşleşen işi Kuyruk bölümünde inceleyin.')}</p>{/if}
          {#if w.spec.archive_copy}
            <p>{t('Physical channel archive', 'Fiziksel kanal arşivi')}: {w.archive_state || (w.canceled ? t('canceled before queue', 'kuyruktan önce iptal edildi') : t('not queued yet', 'henüz kuyrukta değil'))}</p>
            {#if w.archive_job_id}<p class="hint">{t('Archive job ID', 'Arşiv işi kimliği')}: {w.archive_job_id}</p>{/if}
          {:else}<p class="hint">{t('Physical channel copy not requested by this workflow.', 'Bu iş akışı fiziksel kanal kopyası istemedi.')}</p>{/if}
          {#if w.spec.local_asset_id}<p class="hint">{t('Imported video', 'İçe aktarılmış video')}: {w.spec.name} · {w.spec.local_asset_id.slice(0, 8)}</p>{:else if w.spec.quality_height}<p class="hint">{t('Requested HLS height', 'İstenen HLS yüksekliği')}: {w.spec.quality_height}p</p>{/if}
          {#if w.spec.profile_revision}<p class="hint">{t('Saved profile revision', 'Kayıtlı profil revizyonu')}: {w.spec.profile_revision}</p>{/if}
          {#if w.spec.post_archive==='edit_review'}
            <p>{t('Edit review', 'Düzenleme incelemesi')}: {w.edit_review?.state || t('Unknown', 'Bilinmiyor')}</p>
            {#if w.edit_review?.state==='linked'}<p class="hint">{t('Recorded project revision (historical link)', 'Kaydedilen proje revizyonu (geçmiş bağlantı)')}: {w.edit_review.project_id} · {w.edit_review.project_revision}</p>{/if}
            {#if w.edit_review?.state==='awaiting_edit'}
              <p class="hint">{t('Verified archive receipt recorded. Core checks signed evidence, both file hashes and the exact saved project again before linking.', 'Doğrulanmış arşiv makbuzu kayıtlı. Core bağlantıdan önce imzalı kanıtı, iki dosya hash değerini ve kesin kayıtlı projeyi yeniden kontrol eder.')}</p>
              <p class="hint">{t('Source asset', 'Kaynak medya')}: {w.edit_review.source_asset_id}</p>
              <button class="secondary" disabled={!reviewReady(w)} onclick={()=>void loadReviewProjects(w)}>{t('Load matching saved V3 projects','Eşleşen kayıtlı V3 projelerini yükle')}</button>
              {#if reviewWorkflowID===w.id}
                <label class="field">{t('Saved project and revision','Kayıtlı proje ve revizyon')}<select bind:value={reviewProjectID} disabled={!reviewReady(w)}><option value="">—</option>{#each reviewProjects as p (p.id)}<option value={p.id}>{p.name} · r{p.revision} · {p.id.slice(0,8)}</option>{/each}</select></label>
                {#if reviewCursor}<button class="quiet" disabled={!reviewReady(w)} onclick={()=>void loadReviewProjects(w,true)}>{t('More projects','Diğer projeler')}</button>{/if}
                <button class="secondary" disabled={!reviewReady(w)||!reviewProjectID} onclick={()=>void linkReview(w)}>{t('Link this exact saved revision','Bu kesin kayıtlı revizyonu bağla')}</button>
              {/if}
            {/if}
          {/if}
          {#if w.spec.account_id}<p class="hint">{t('Private upload policy', 'Özel (private) yükleme politikası')}</p>{/if}
          {#if w.error}<p class="hint warning-text">{w.error}</p>{/if}
          {#if w.canceled}<p>{t('Canceled; prior effects may remain', 'İptal edildi; önceki işlemler kalmış olabilir')}</p>{:else}
            {#if resumeAction('download', w.download_state, false, !!w.spec.local_asset_id)}<button class="secondary" disabled={!allowed || !listCurrent || loading || busy || !can(workflowSourceKind(w.spec))} onclick={() => void resume(w, 'download')}>{resumeLabel('download', w.download_state)}</button>{/if}
            {#if w.spec.local_asset_id && w.download_state === 'needs_review'}<p class="hint warning-text">{t('Inspect the existing local asset and task result. Do not create another source ID to bypass review.', 'Mevcut yerel dosyayı ve iş sonucunu inceleyin. İncelemeyi aşmak için başka kaynak kimliği oluşturmayın.')}</p>{/if}
            {#if w.upload_job_id && resumeAction('upload', w.upload_state, false)}<button class="secondary" disabled={!allowed || !listCurrent || loading || busy || !ytAllowed} onclick={() => void resume(w, 'upload')}>{resumeLabel('upload', w.upload_state)}</button>{/if}
            {#if w.archive_job_id && w.spec.archive_copy && resumeAction('archive', w.archive_state, false)}<button class="secondary" disabled={!allowed || !listCurrent || loading || busy || !archiveAllowed} onclick={() => void resume(w, 'archive')}>{resumeLabel('archive', w.archive_state)}</button>{/if}
            {#if cancelable(w)}<button class="secondary" disabled={!allowed || !listCurrent || loading || busy} onclick={() => void cancel(w)}>{t('Cancel chain', 'Zinciri iptal et')}</button>{/if}
          {/if}
        </article>
      {/each}
      {#if cursor}<button class="quiet" disabled={loading || busy || !scope} onclick={() => void load(true)}>{t('Load more', 'Daha fazla')}</button>{/if}
    {/if}
  </div>
</section>
