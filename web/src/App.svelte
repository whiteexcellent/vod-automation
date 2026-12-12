<script lang="ts">
  import { onMount, tick, untrack } from 'svelte'
  import { storagePlan } from './storage-plan'
  import { api, ApiError, importAsset, importFilename, mergeItems, validWorkflowScope } from './api'
  import type { Asset, Channel, ChannelQueue, Health, Job, JobState, MediaInfo, ExportResult, Project, Storage, HardwareEncoder, WorkflowScope, DiagnosticsHealthResponse } from './api'
  import { blank, historyFor, edit, undo, redo, addClip, updateRange, splitClip, moveClip, exportPayload, exportAllowed, parseDocument, newID, MAX_CLIPS, timelineSignature as signature, validProjectName as validName, timelineCopyName, acknowledgeTimelineSave, shouldAutosaveTimeline, retainTimelineSelection, acceptJobUpdate, cancelEligible, resumeEligible } from './timeline'
  import type { Clip, EditDocument, ExportMode, History } from './timeline'
  import ChatPanel from './ChatPanel.svelte'
  import YouTubePanel from './YouTubePanel.svelte'
  import CoverPanel from './CoverPanel.svelte'
  import ResourcePanel from './ResourcePanel.svelte'
  import type CompositionPanelType from './CompositionPanel.svelte'
  import type MultitrackPanelType from './MultitrackPanel.svelte'
  import WorkflowPanel from './WorkflowPanel.svelte'
  import FirstRunPanel from './FirstRunPanel.svelte'
  import KickSubscriptionPanel from './KickSubscriptionPanel.svelte'
  import InventoryPanel from './InventoryPanel.svelte'
  import QualityReport from './QualityReport.svelte'
  import { mediaExportAttemptKind, mediaExportNonSuccess, parseMediaExportFailure } from './quality-report'
  import ProxyRangePanel from './ProxyRangePanel.svelte'
  import WaveformPanel from './WaveformPanel.svelte'
  import { WAVEFORM_KIND, validWaveformPayload, validWaveformScope, cancelWaveformJob } from './audio-waveform'
  import { resourceScope, resourceObservation, observeResourceSnapshot } from './resource-settings'
  import type { ResourceObservationState } from './resource-settings'
  import RemotePanel from './RemotePanel.svelte'
  import JobScheduleFields from './JobScheduleFields.svelte'
  import { localInput, scheduledInstant } from './job-schedule'
  import { isCompositionProject } from './composition'
  import { validHLS } from './extra-jobs'
  import HLSQualityPicker from './HLSQualityPicker.svelte'
  import { fullProxyFor,parseProxyResult,proxyRequest } from './proxy-preview'
  import { browserProjectDraftStorage,writeProjectDraft,readProjectDrafts,chooseProjectDraft,clearProjectDraft,projectSnapshotsEqual } from './project-recovery'
  import type { ProjectSnapshot, ProjectDraft, RecoveryCandidate } from './project-recovery'
  import { queueRetryEvidence } from './workflow-form'
  import { adminSession, AdminSessionError, type AdminView } from './admin-session'
  import { installAdminMediaTransport } from './admin-media'
  import SupportReportPanel from './SupportReportPanel.svelte'
  import HealthObservations from './HealthObservations.svelte'
  import type { SupportReportTransport } from './support-report'

  let lang = $state<'tr' | 'en'>('tr')
  const t = (en: string, tr: string) => lang === 'tr' ? tr : en
  function setLang(value: 'tr' | 'en') {
    lang = value
    document.documentElement.lang = value
    try { localStorage.setItem('studio-language', value) } catch { /* optional preference */ }
  }

  let section = $state<'studio' | 'queue' | 'channels' | 'chat' | 'youtube' | 'composition' | 'multitrack' | 'remote' | 'first-run'>('studio')
  let CompositionPanel = $state<typeof CompositionPanelType>()
  let MultitrackPanel = $state<typeof MultitrackPanelType>()
  let editorLoading = $state({composition:false,multitrack:false})
  let editorFailed = $state({composition:false,multitrack:false})
  async function loadEditor(view:'composition'|'multitrack') {
    if (editorLoading[view] || (view==='composition'?CompositionPanel:MultitrackPanel)) return
    editorLoading[view]=true;editorFailed[view]=false
    try {
      if(view==='composition') {
        const loaded=await import('./CompositionPanel.svelte')
        if(alive)CompositionPanel=loaded.default
      } else {
        const loaded=await import('./MultitrackPanel.svelte')
        if(alive)MultitrackPanel=loaded.default
      }
    }catch{if(alive)editorFailed[view]=true}
    finally{if(alive)editorLoading[view]=false}
  }
  // Load on first selection; keep the component mounted afterwards so drafts,
  // conflicts and in-flight work do not disappear when switching sections.
  const isMultitrackProject=(d:unknown)=>!!d&&typeof d==='object'&&['multitrack-v2','multitrack-v3'].includes(String((d as {kind?:unknown}).kind))
  let health = $state<Health | null>(null)
  let resourceView = $state<ResourceObservationState>({scope:'',current:false})
  let storage = $state<Storage | null>(null)
  let assets = $state<Asset[]>([])
  let projects = $state<Project[]>([])
  let jobs = $state<Job[]>([])
  let jobListScope = $state('')
  let jobRowsScope = ''
  let channels = $state<Channel[]>([])
  let online = $state(false)
  let demo = $state(false)
  let adminView = $state<AdminView>(adminSession.view())
  let adminReady = $state(false)
  let adminBusy = $state(false)
  let adminNote = $state('')
  let credentialInput: HTMLInputElement | undefined = $state()
  let workspaceMounted = $state(false)
  let diagnosticsHealth = $state<DiagnosticsHealthResponse>()
  let diagnosticsHealthState = $state<'idle'|'loading'|'available'|'unavailable'>('idle')
  let diagnosticsHealthController:AbortController|undefined
  let diagnosticsHealthRequest=0
  let diagnosticsHealthKey=''
  const authHidden = $derived(adminView.mode==='locked'||(adminView.mode==='authenticated'&&!adminReady)||(adminView.mode==='unknown'&&!demo))
  const nativeMediaReady = $derived(adminView.mode==='legacy'||(adminView.mode==='authenticated'&&adminView.mediaReady))
  let events: ReturnType<typeof api.events> | undefined
  let eventsGeneration = -1
  let connecting = $state(true)
  let eventConnected = $state(false)
  let workflowRefreshEpoch = $state(0)
  let refreshing = $state(false)
  let connectionWarning = $state('')
  let notice = $state<{ text: string; error: boolean } | null>(null)
  let assetCursor = $state('')
  let jobCursor = $state('')
  let projectCursor = $state('')
  let assetPaged = false
  let jobPaged = false
  let projectPaged = false
  let pageBusy = $state('')
  let refreshAgain = false
  let refreshTimer: ReturnType<typeof setTimeout> | undefined
  let alive = true
  let jobRequestOrder = 0
  const jobOrders = new Map<string, number>()
  let pauseEpoch = 0
  let pauseUncertain = $state(false)
  const liveJobScope = $derived.by<WorkflowScope|undefined>(()=>{
    const identity={dataId:health?.data_id??'',instanceId:health?.instance_id??''}
    return online&&!demo&&health?.status==='ok'&&validWorkflowScope(identity)?identity:undefined
  })
  const jobScopeKey=(scope:WorkflowScope|undefined)=>scope?JSON.stringify([scope.dataId,scope.instanceId]):''
  const jobsCurrent=$derived(!!liveJobScope&&jobListScope===jobScopeKey(liveJobScope))
  const sameJobScope=(scope:WorkflowScope)=>alive&&jobScopeKey(liveJobScope)===jobScopeKey(scope)
  // Polling replaces the health object even when the operator, data and
  // process are unchanged. Keep the consent-bound transport stable in that case.
  const diagnosticsLocalScope=$derived.by<WorkflowScope|undefined>(()=>{
    if(section!=='first-run'||adminView.mode!=='authenticated'||!online||!adminReady||demo||health?.status!=='ok')return undefined
    const scope={dataId:health.data_id??'',instanceId:health.instance_id??''}
    return validWorkflowScope(scope)?scope:undefined
  })
  const supportReportCapability=$derived(health?.capabilities?.support_report?.available===true)
  const diagnosticsOperatorScope=$derived(diagnosticsLocalScope?JSON.stringify([diagnosticsLocalScope.dataId,diagnosticsLocalScope.instanceId,adminView.generation]):'')
  const supportReportAvailable=$derived(!!diagnosticsLocalScope&&diagnosticsHealthState==='available'&&supportReportCapability)
  const supportReportTransport=$derived.by<SupportReportTransport|undefined>(()=>{
    const identity=diagnosticsOperatorScope
    if(!identity||!supportReportAvailable)return undefined
    const [dataId,instanceId,generation]=JSON.parse(identity) as [string,string,number]
    const boundScope={dataId,instanceId}
    return (selection,signal,format)=>api.supportReport(selection,boundScope,generation,signal,format??'json')
  })

  const newest = <T extends { created_at: string }>(items: T[]) => [...items].sort((a, b) => b.created_at.localeCompare(a.created_at))
  function updateJobs(next: Job[], order = ++jobRequestOrder) {
    // Avoid stale refresh responses replacing newer SSE/job mutation results.
    const current = new Map(jobs.map(j => [j.id, j]))
    const fresh = next.filter(j => !current.has(j.id) || acceptJobUpdate(current.get(j.id)!.updated_at, j.updated_at, jobOrders.get(j.id) ?? 0, order))
    for (const job of fresh) jobOrders.set(job.id, order)
    jobs = newest(mergeItems(jobs, fresh))
  }
  function updateProjects(next: Project[]) {
    const current = new Map(projects.map(p => [p.id, p]))
    projects = newest(mergeItems(projects, next.filter(p => !current.has(p.id) || p.revision >= current.get(p.id)!.revision)))
  }
  function tell(text: string, error = false) { notice = { text, error } }
  async function loadDiagnosticsHealth(scope:WorkflowScope,generation:number,key:string){
    diagnosticsHealthController?.abort()
    const controller=new AbortController(),ticket=++diagnosticsHealthRequest
    diagnosticsHealthController=controller;diagnosticsHealthState='loading';diagnosticsHealth=undefined
    try{
      const result=await api.diagnosticsHealth(scope,controller.signal)
      const view=adminSession.view(),current=diagnosticsLocalScope
      if(!alive||controller.signal.aborted||ticket!==diagnosticsHealthRequest||view.mode!=='authenticated'||view.generation!==generation||diagnosticsHealthKey!==key||!current||current.dataId!==scope.dataId||current.instanceId!==scope.instanceId)return
      diagnosticsHealth=result;diagnosticsHealthState='available'
    }catch{
      if(alive&&!controller.signal.aborted&&ticket===diagnosticsHealthRequest&&diagnosticsHealthKey===key){diagnosticsHealth=undefined;diagnosticsHealthState='unavailable'}
    }finally{
      if(ticket===diagnosticsHealthRequest&&diagnosticsHealthController===controller)diagnosticsHealthController=undefined
    }
  }
  $effect(()=>{
    const scope=diagnosticsLocalScope,generation=adminView.generation
    const key=scope?JSON.stringify([scope.dataId,scope.instanceId,generation]):''
    if(key===diagnosticsHealthKey)return
    diagnosticsHealthKey=key
    diagnosticsHealthController?.abort();diagnosticsHealthController=undefined;diagnosticsHealthRequest++
    diagnosticsHealth=undefined
    if(!scope){diagnosticsHealthState='idle';return}
    untrack(()=>void loadDiagnosticsHealth(scope,generation,key))
  })
  function message(error: unknown): string {
    if (error instanceof ApiError) {
      if (error.status === 409) return t('Conflicting or busy operation. Refresh and try again.', 'Çakışan veya meşgul işlem. Yenileyip tekrar deneyin.')
      if (error.status === 507) return t('Not enough disk space.', 'Yeterli disk alanı yok.')
      if (error.status === 422) return t('This operation is not enabled in the core.', 'Bu işlem çekirdekte etkin değil.')
      if (error.status === 400) return t('Invalid request. Check the values and file format.', 'Geçersiz istek. Değerleri ve dosya biçimini kontrol edin.')
    }
    return error instanceof Error ? error.message : String(error)
  }
  async function refresh() {
    if (!alive) return
    if (adminSession.view().mode==='locked') { online=false; connecting=false; return }
    if (refreshing) { refreshAgain = true; return }
    refreshing = true
    try {
      const epoch = pauseEpoch
      const nextHealth = await api.health()
      if (!alive||adminSession.view().mode==='locked') return
      const generation=adminSession.view().generation
      // Preserve the revision floor independently of the last health body.
      // Malformed or contradictory evidence disables edits without losing
      // that floor; a subsequent stale poll cannot re-enable the editor.
      resourceView=observeResourceSnapshot(resourceView,resourceScope(nextHealth.data_id,nextHealth.instance_id),nextHealth.resources,nextHealth.data_id)
      nextHealth.resources=resourceView.current?resourceView.floor:undefined
      if (health?.data_id && health.data_id !== nextHealth.data_id) {
        assets=[]; projects=[]; jobs=[]; channels=[]; assetCursor='';projectCursor='';jobCursor=''; jobOrders.clear(); assetPaged=false;projectPaged=false;jobPaged=false;jobListScope=''
      }else if(health?.instance_id&&nextHealth.instance_id!==health.instance_id){
        // An offline maintenance operation may have removed derivatives.
        assets=[];assetCursor='';assetPaged=false
        jobs=[];jobCursor='';jobPaged=false;jobOrders.clear();jobListScope=''
      }
      if (epoch === pauseEpoch && !automationBusy) {
        health = nextHealth
        pauseUncertain = false
      } else {
        health = { ...nextHealth, paused: health?.paused ?? nextHealth.paused }
      }
      if(health.status!=='ok'){online=false;adminReady=false;return}
      const freshAuth=adminSession.view().mode==='authenticated'&&!adminReady
      if(freshAuth)online=false
      else online=true
      connectionWarning = ''
      const queueOrder = ++jobRequestOrder
      const identity={dataId:nextHealth.data_id??'',instanceId:nextHealth.instance_id??''}
      const queueScope=!demo&&validWorkflowScope(identity)?identity:undefined
      const queueKey=jobScopeKey(queueScope)
      if(queueKey&&queueKey!==jobRowsScope){
        jobs=[];jobOrders.clear();jobCursor='';jobPaged=false;jobListScope='';jobRowsScope=queueKey
      }
      const results = await Promise.allSettled([api.storage(), api.assets(), api.projects(), queueScope?api.jobs('',queueScope):Promise.resolve(null), api.channels()] as const)
      if (!alive||generation!==adminSession.view().generation) return
      const [disk, media, docs, queue, savedChannels] = results
      if(freshAuth&&(results.some(r=>r.status==='rejected')||queue.status!=='fulfilled'||!queue.value||!Array.isArray(queue.value.items)||typeof queue.value.next_cursor!=='string')){
        connectionWarning=t('The authenticated workspace could not be refreshed. Retry the connection.','Kimliği doğrulanmış çalışma alanı yenilenemedi. Bağlantıyı tekrar deneyin.');return
      }
      if(freshAuth){assets=[];projects=[];jobs=[];channels=[];assetCursor='';projectCursor='';jobCursor='';assetPaged=false;projectPaged=false;jobPaged=false;jobOrders.clear();jobListScope=''}
      online=true
      storage = disk.status === 'fulfilled' ? disk.value : null
      if (media.status === 'fulfilled') {
        assets = newest(mergeItems(assets, media.value.items ?? []))
        if (!assetPaged) assetCursor = media.value.next_cursor
      }
      if (docs.status === 'fulfilled') {
        updateProjects(docs.value.items ?? [])
        if (!projectPaged) projectCursor = docs.value.next_cursor
      }
      if (queue.status === 'fulfilled' && queueScope&&sameJobScope(queueScope)&&queue.value&&Array.isArray(queue.value.items)&&typeof queue.value.next_cursor==='string') {
        updateJobs(queue.value.items ?? [], queueOrder)
        if (!jobPaged) jobCursor = queue.value.next_cursor
        jobListScope=jobScopeKey(queueScope)
      } else jobListScope=''
      if (savedChannels.status === 'fulfilled' && !channelBusy) channels = savedChannels.value.items ?? []
      if (results.some(r => r.status === 'rejected')) {
        connectionWarning = t('Some lists could not be refreshed; visible records may be stale.', 'Bazı listeler yenilenemedi; görünen kayıtlar güncel olmayabilir.')
      }
      adminReady=true; workspaceMounted=true; connectEvents()
    } catch {
      online = false
      jobListScope=''
      connectionWarning = t('Core unavailable. Start vod-core or use the local demo. Local edits cannot be saved until reconnection.', 'Çekirdeğe ulaşılamıyor. vod-core uygulamasını başlatın veya yerel demoyu açın. Yerel değişiklikler bağlantı kurulana kadar kaydedilemez.')
    } finally {
      connecting = false
      refreshing = false
      if (refreshAgain && alive) { refreshAgain = false; scheduleRefresh() }
    }
  }
  function scheduleRefresh() {
    if (!alive || refreshTimer) return
    refreshTimer = setTimeout(() => { refreshTimer = undefined; void refresh() }, 250)
  }
  async function loadMore(kind: 'assets' | 'jobs' | 'projects') {
    if (pageBusy || !online || demo) return
    pageBusy = kind
    try {
      if (kind === 'assets' && assetCursor) {
        const page = await api.assets(assetCursor)
        assets = newest(mergeItems(assets, page.items ?? [])); assetCursor = page.next_cursor; assetPaged = true
      } else if (kind === 'jobs' && jobCursor) {
        const scope=liveJobScope
        if(!scope||!jobsCurrent)return
        const order = ++jobRequestOrder
        const page = await api.jobs(jobCursor,scope)
        if(sameJobScope(scope)){updateJobs(page.items ?? [], order); jobCursor = page.next_cursor; jobPaged = true}
      } else if (kind === 'projects' && projectCursor) {
        const page = await api.projects(projectCursor)
        updateProjects(page.items ?? []); projectCursor = page.next_cursor; projectPaged = true
      }
    } catch (err) { tell(message(err), true) }
    finally { pageBusy = '' }
  }

  const demoAssets: Asset[] = [
    { id: 'demo-1', name: 'Sample stream A.mp4', bytes: 0, sha256: '', created_at: '' },
    { id: 'demo-2', name: 'Sample stream B.mp4', bytes: 0, sha256: '', created_at: '' }
  ]
  const demoDoc: EditDocument = { schema_version: 1, export_mode: 'auto', segments: [
    { id: 'demo-cut-1', asset_id: 'demo-1', start_ms: 8000, end_ms: 34000 },
    { id: 'demo-cut-2', asset_id: 'demo-2', start_ms: 1000, end_ms: 19000 }
  ] }
  let demoHistory = $state<History>(historyFor(demoDoc))
  const displayedAssets = $derived(demo ? demoAssets : assets)
  const can = (key: string) => !demo && online && !authHidden && health?.capabilities[key]?.available === true
  const reason = (key: string) => demo ? t('Disabled in demo.', 'Demoda devre dışı.') :
    !online ? t('Core is offline.', 'Çekirdek çevrimdışı.') :
    health?.capabilities[key]?.reason || t('Capability unavailable.', 'Özellik kullanılamıyor.')
  const capName = (key: string) => ({
    local_assets: t('Local media', 'Yerel medya'), projects: t('Projects', 'Projeler'),
    job_queue: t('Task queue', 'İş kuyruğu'), media_probe: t('Media analysis', 'Medya analizi'),
    media_waveform: t('Original-source audio waveform','Orijinal kaynak ses dalga biçimi'),
    media_download: t('Direct HTTPS download', 'Doğrudan HTTPS indirme'),
    media_hls_download: t('Finite HLS download', 'Sonlu HLS indirme'),
    chat_overlay: t('Chat overlay', 'Sohbet bindirme'),
    media_export: t('Media export', 'Medya çıktısı'), kick_live_tracking: t('Kick live tracking', 'Kick canlı yayın takibi'),
    media_proxy: t('Bounded preview proxy','Sınırlı önizleme proxy'),
    kick_vod_download: t('Kick VOD download', 'Kick VOD indirme'), chat_archive: t('Chat archive', 'Sohbet arşivi'),
    chat_import: t('Manual chat import', 'Elle sohbet içe aktarma'), chat_export: t('Chat export', 'Sohbet dışa aktarma'),
    historical_chat: t('Historical chat', 'Geçmiş sohbet'), youtube_upload: t('YouTube upload', 'YouTube yükleme'),
    youtube_metadata: t('YouTube metadata', 'YouTube video bilgileri'), youtube_thumbnail: t('YouTube thumbnail', 'YouTube kapak görseli'),
    advanced_render: t('Advanced editing', 'Gelişmiş kurgu'), remote_roles: t('Remote access', 'Uzaktan erişim'),
    resource_profiles: t('Resource profiles', 'Kaynak profilleri'), vod_workflows:t('Completed VOD workflows','Tamamlanan VOD zincirleri'), composition_export:t('Layered composition','Katmanlı kompozisyon'),
    composition_multiclip: t('Sequential composition clips', 'Sıralı kompozisyon klipleri'),
    kick_subscription_management: t('Kick subscription management', 'Kick abonelik yönetimi'),
    media_verify_import: t('Imported media verification', 'İçe alınan medya doğrulaması')
  } as Record<string, string>)[key] || key

  let history = $state<History>(historyFor(blank()))
  const activeHistory = $derived(demo ? demoHistory : history)
  const doc = $derived(activeHistory.present)
  let projectId = $state('')
  let projectDataId = $state('')
  let projectBase = $state<ProjectSnapshot<'timeline'>>({name:'Yeni proje',document:blank()})
  let recoveries = $state<RecoveryCandidate<'timeline'>[]>([])
  let recoveryNotice = $state('')
  let manualRecoverySave = $state(false)
  let ownedDraft: ProjectDraft<'timeline'> | undefined
  let revision = $state(0)
  let name = $state('Yeni proje')
  let exportName = $state('')
  let hardwareEncoder = $state<HardwareEncoder | ''>('')
  let savedSignature = $state(signature('Yeni proje', blank()))
  const draftSignature = $derived(signature(name, history.present))
  const dirty = $derived(draftSignature !== savedSignature)
  let saveStatus = $state<'idle' | 'saving' | 'saved' | 'error' | 'conflict'>('idle')
  let conflict = $state(false)
  let projectBusy = $state(false)
  let saveTimer: ReturnType<typeof setTimeout> | undefined
  let savePromise: Promise<boolean> | null = null
  let numericDraft = $state(false)
  let rangeInput: { clipId: string; key: 'start' | 'end'; element: HTMLInputElement } | null = null
  function clearSaveTimer() {
    if (saveTimer) clearTimeout(saveTimer)
    saveTimer = undefined
  }
  function recoveryScope() { return {dataId:projectDataId,kind:'timeline' as const,projectId} }
  function draftSnapshot():ProjectSnapshot<'timeline'> {return {name:name.trim(),document:$state.snapshot(history.present)}}
  function refreshRecovery() {
    recoveries=[]
    if (!projectId||!projectDataId) return
    const r=readProjectDrafts(browserProjectDraftStorage(),recoveryScope(),revision,$state.snapshot(projectBase))
    if(r.status==='ok') {recoveries=r.candidates; recoveryNotice=r.malformed?t('Some local draft records are invalid; retained.','Bazı yerel taslak kayıtları geçersiz; silinmedi.'):''}
    else recoveryNotice=t('Local recovery unavailable or bounded storage full.','Yerel kurtarma kullanılamıyor veya sınırlı depolama dolu.')
  }
  function persistRecovery() {
    if(demo||!projectId||!projectDataId||!dirty||!validName(name)||numericDraft)return
    const previous=ownedDraft?.scope.projectId===projectId&&ownedDraft.scope.dataId===projectDataId&&ownedDraft.revision===revision?ownedDraft:undefined
    const r=writeProjectDraft(browserProjectDraftStorage(),recoveryScope(),revision,draftSnapshot(),$state.snapshot(projectBase),previous)
    if(r.status==='ok') {ownedDraft=r.draft;recoveryNotice=t('Local recovery draft saved.','Yerel kurtarma taslağı kaydedildi.')}
    else if(r.status!=='unchanged') recoveryNotice=t('Local draft not replaced: '+r.status,'Yerel taslak değiştirilmedi: '+r.status)
  }
  $effect(()=>{void draftSignature;void revision;void projectDataId;void projectId;void numericDraft;persistRecovery()})
  async function recoverDraft(candidate:RecoveryCandidate<'timeline'>,action:'restore'|'copy') {
    if(projectBusy||dirty||!can('projects')||health?.data_id!==projectDataId)return
    projectBusy=true
    try {
      const scope=recoveryScope(), p=await api.project(scope.projectId)
      if(!alive||health?.data_id!==scope.dataId||projectId!==scope.projectId||p.id!==scope.projectId)return
      const base={name:p.name,document:parseDocument(p.document)}
      const next=chooseProjectDraft(candidate.draft,scope,p.revision,base,action,browserProjectDraftStorage())
      if(!next) {tell(t('Draft or saved revision changed. Reload before retrying.','Taslak veya kayıtlı sürüm değişti. Yeniden yükleyin.'),true);return}
      if(action==='restore') {
        if(p.revision!==revision||!projectSnapshotsEqual('timeline',base,$state.snapshot(projectBase)))return
        ownedDraft=candidate.draft; history=edit(history,next.document); name=next.name; manualRecoverySave=true; stopPlayback(); activeClipId=''; resetPreviewPosition()
        tell(t('Draft restored locally. Save explicitly to update the project.','Taslak yerelde kurtarıldı. Projeyi güncellemek için açıkça kaydedin.'))
      } else {
        const created=await api.createProject(timelineCopyName(next.name,t(' (recovered)',' (kurtarılan)')),next.document,scope.dataId)
        if(!alive||health?.data_id!==scope.dataId)return
        updateProjects([created]); tell(t('Recovered copy created; original and draft retained.','Kurtarılan kopya oluşturuldu; orijinal ve taslak korundu.'))
      }
    } catch(err){tell(message(err),true)} finally{projectBusy=false;refreshRecovery()}
  }
  function discardRecovery(candidate:RecoveryCandidate<'timeline'>){
    if(!confirm(t('Remove only this local recovery draft?','Yalnızca bu yerel kurtarma taslağı silinsin mi?')))return
    const r=clearProjectDraft(browserProjectDraftStorage(),candidate.draft)
    if(r.status!=='ok'&&r.status!=='absent')tell(t('Draft changed or could not be removed.','Taslak değişti veya silinemedi.'),true)
    if(ownedDraft?.token===candidate.draft.token)ownedDraft=undefined
    refreshRecovery()
  }
  // Track the actual signature, not just the dirty boolean, so successive
  // edits debounce correctly. A failed save requires an explicit retry.
  $effect(() => {
    const pending = draftSignature !== savedSignature
    if (!manualRecoverySave&&health?.data_id===projectDataId&&shouldAutosaveTimeline({ projectId, dirty: pending, valid: validName(name), available: can('projects'), busy: projectBusy || saveStatus === 'saving', conflict, failed: saveStatus === 'error', pendingInput: numericDraft })) {
      saveTimer = setTimeout(() => { saveTimer = undefined; if (!projectBusy && !numericDraft && saveStatus !== 'error') void saveNow(true) }, 650)
      return clearSaveTimer
    }
  })
  async function saveNow(automatic = false): Promise<boolean> {
    clearSaveTimer()
    if (savePromise) return savePromise
    if (automatic && (projectBusy || numericDraft || manualRecoverySave || saveStatus === 'error')) return false
    if (!automatic && !flushRangeDraft()) return false
    // A timed-out PUT may have committed. Even if the user undoes back
    // to the prior signature, an explicit retry must reconcile the revision.
    if (!dirty && saveStatus !== 'error') return true
    if (!projectId || !can('projects') || health?.data_id!==projectDataId || conflict || !validName(name)) return false
    const perform = async (): Promise<boolean> => {
      saveStatus = 'saving'
      try {
        const id = projectId, expected = revision
        const snapshot = $state.snapshot(history.present), submittedName = name, scope=recoveryScope(), acknowledgedDraft=ownedDraft
        const result = await api.saveProject(id, submittedName.trim(), snapshot, expected,scope.dataId)
        if (!alive || projectId !== id || revision !== expected || health?.data_id!==scope.dataId) return false
        if (result.id !== id || result.revision <= expected) throw new Error(t('Unexpected project revision.', 'Beklenmeyen proje sürümü.'))
        const returnedDocument = parseDocument(result.document)
        if (!projectSnapshotsEqual('timeline', {name: submittedName.trim(),document:snapshot}, {name:result.name,document:returnedDocument})) throw new Error(t('Unexpected saved document; local draft retained.', 'Beklenmeyen kayıtlı belge; yerel taslak korundu.'))
        const ack = acknowledgeTimelineSave(name, submittedName, result.name, snapshot)
        revision = result.revision
        name = ack.name; savedSignature = ack.signature
        projectBase={name:result.name,document:returnedDocument};manualRecoverySave=false
        if(acknowledgedDraft&&projectSnapshotsEqual('timeline',acknowledgedDraft.snapshot,{name:result.name,document:snapshot}))clearProjectDraft(browserProjectDraftStorage(),acknowledgedDraft)
        ownedDraft=undefined; refreshRecovery()
        updateProjects([result])
        saveStatus = 'saved'
        return !dirty
      } catch (error) {
        if (error instanceof ApiError && error.status === 409) {
          conflict = true; saveStatus = 'conflict'
          tell(t('Another window changed this project. Your edits are kept here. Save a copy or reload the stored version.', 'Başka bir pencere projeyi değiştirdi. Düzenlemeleriniz burada korunuyor. Kopya kaydedin veya kayıtlı sürümü yükleyin.'), true)
        } else { saveStatus = 'error'; tell(message(error), true) }
        return false
      }
    }
    savePromise = perform()
    try { return await savePromise } finally { savePromise = null }
  }
  async function createProject(copy = false) {
    if (projectBusy || !can('projects') || !validName(name) || (projectId && !copy) || !flushRangeDraft()) return
    projectBusy = true
    clearSaveTimer()
    try {
      if (savePromise) await savePromise
      if (!alive || !can('projects') || !validName(name) || projectId && !copy) return
      const snapshot = $state.snapshot(history.present), submittedName = name, dataId=health?.data_id
      const copyName = copy ? timelineCopyName(name, t(' (copy)', ' (kopya)')) : name.trim()
      const p = await api.createProject(copyName, snapshot,dataId)
      if (!alive||health?.data_id!==dataId) return
      const ack = acknowledgeTimelineSave(name, submittedName, p.name, snapshot)
      projectId = p.id; revision = p.revision; name = ack.name
      projectDataId=dataId||'';projectBase={name:p.name,document:parseDocument(p.document)};ownedDraft=undefined;manualRecoverySave=false;refreshRecovery()
      savedSignature = ack.signature
      conflict = false; saveStatus = 'saved'
      updateProjects([p])
      tell(t('Project saved.', 'Proje kaydedildi.'))
    } catch (err) { saveStatus = conflict ? 'conflict' : 'error'; tell(message(err), true) }
    finally { projectBusy = false }
  }
  async function allowLeave(): Promise<boolean> {
    if (savePromise) await savePromise
    if (!alive) return false
    if (!dirty && saveStatus !== 'error') return true
    if (projectId && !conflict && !manualRecoverySave && await saveNow()) return true
    return confirm(t('Unsaved changes exist. Discard them and continue?', 'Kaydedilmemiş değişiklikler var. Değişiklikleri atıp devam edilsin mi?'))
  }
  async function openProject(id: string, discard = false) {
    if (demo || projectBusy || !can('projects') || (!discard && id === projectId) || !flushRangeDraft()) return
    projectBusy = true
    clearSaveTimer()
    try {
      if (!discard && !await allowLeave()) return
      if (discard && savePromise) await savePromise
      if (discard && !confirm(t('Reload stored project and discard local edits?', 'Kayıtlı proje yeniden yüklenip yerel değişiklikler atılsın mı?'))) return
      const dataId=health?.data_id, p = await api.project(id)
      if (!alive||health?.data_id!==dataId) return
      if (p.id !== id || p.revision < (projects.find(project => project.id === id)?.revision ?? 0)) {
        throw new Error(t('A newer project revision is already known. Reload again; local edits are retained.', 'Daha yeni bir proje sürümü biliniyor. Tekrar yükleyin; yerel düzenlemeler korundu.'))
      }
      const parsed = parseDocument(p.document)
      stopPlayback()
      history = historyFor(parsed); hardwareEncoder = ''
      projectId = p.id; revision = p.revision; name = p.name; exportName = ''
      projectDataId=dataId||'';projectBase={name:p.name,document:parsed};ownedDraft=undefined;manualRecoverySave=false;refreshRecovery()
      savedSignature = signature(name, parsed)
      conflict = false; saveStatus = 'saved'; activeClipId = ''; resetPreviewPosition()
      updateProjects([p])
    } catch (err) { tell(message(err), true) }
    finally { projectBusy = false }
  }
  async function newProject() {
    if (demo || projectBusy || !flushRangeDraft()) return
    projectBusy = true
    clearSaveTimer()
    try {
      if (!await allowLeave()) return
      stopPlayback()
      history = historyFor(blank()); hardwareEncoder = ''; projectId = ''; revision = 0
      projectDataId='';ownedDraft=undefined;recoveries=[];recoveryNotice='';manualRecoverySave=false
      name = t('Untitled project', 'Yeni proje'); exportName = ''
      savedSignature = signature(name, history.present); conflict = false; saveStatus = 'idle'; activeClipId = ''; resetPreviewPosition()
    } finally { projectBusy = false }
  }
  function updateName(value: string) { if (!demo && !projectBusy) name = value }
  function commit(next: EditDocument) {
    if (projectBusy) return
    stopPlayback()
    if (demo) demoHistory = edit(demoHistory, next)
    else history = edit(history, next)
    activeClipId = retainTimelineSelection(next, activeClipId)
  }
  function changeHistory(direction: 'undo' | 'redo') {
    if (projectBusy || !flushRangeDraft()) return
    stopPlayback()
    const next = (direction === 'undo' ? undo : redo)(activeHistory)
    if (next.present.export_mode !== 'encode') hardwareEncoder = ''
    if (demo) demoHistory = next
    else history = next
    activeClipId = retainTimelineSelection(next.present, activeClipId)
  }
  function toggleDemo() {
    if (importing || submitting || projectBusy || saveStatus === 'saving' || automationBusy || channelBusy || canceling.length || !flushRangeDraft()) return
    stopPlayback()
    demo = !demo
    jobListScope=''
    section = 'studio'
    activeClipId = ''; resetPreviewPosition()
    if (demo) demoPreviewId = demoAssets[0].id
    else scheduleRefresh()
  }
  const activeProjectTitle = $derived(demo ? t('Example timeline', 'Örnek kurgu') : name)
  const assetLabel = (id: string) => displayedAssets.find(a => a.id === id)?.name || id
  const fileKind = (name: string): 'video' | 'audio' | 'image' | 'other' =>
    /\.(mp4|mkv|mov|webm|ts)$/i.test(name) ? 'video' : /\.(mp3|m4a|wav)$/i.test(name) ? 'audio' :
    /\.(png|jpe?g|webp)$/i.test(name) ? 'image' : 'other'
  function formatBytes(bytes: number) {
    if (!Number.isFinite(bytes) || bytes < 0) return '—'
    const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
    const i = bytes === 0 ? 0 : Math.min(units.length - 1, Math.floor(Math.log(bytes) / Math.log(1024)))
    return `${(bytes / 1024 ** i).toLocaleString(lang, { maximumFractionDigits: i ? 1 : 0 })} ${units[i]}`
  }
  function secondsLabel(ms: number) {
    const total = Math.max(0, Math.floor(ms / 1000))
    return `${String(Math.floor(total / 3600)).padStart(2,'0')}:${String(Math.floor(total / 60) % 60).padStart(2,'0')}:${String(total % 60).padStart(2,'0')}`
  }
  function dateLabel(date: string) { return date ? new Date(date).toLocaleString(lang) : '—' }

  let previewId = $state('')
  let demoPreviewId = $state('demo-1')
  const selectedId = $derived(demo ? demoPreviewId : previewId)
  const selectedAsset = $derived(displayedAssets.find(a => a.id === selectedId))
  let activeClipId = $state('')
  let previewError = $state(false)
  let video: HTMLVideoElement | undefined = $state()
  let playhead = $state(0)
  let playheadReady = $state(false)
  let previewEpoch = $state(0)
  let knownDurations = $state<Record<string, number>>({})
  let proxyEnabled=$state(false),proxyHeight=$state<360|540>(360)
  const previewProxy=$derived(!demo&&online?fullProxyFor(selectedAsset,jobs,assets):null)
  const previewMediaID=$derived(proxyEnabled&&previewProxy?previewProxy.asset.id:selectedId)
  const durationFor = (id: string): number => demo ? (id === 'demo-1' ? 90000 : 60000) : knownDurations[id] || 0
  const selectedClip = $derived(doc.segments.find(c => c.id === activeClipId))
  const totalDuration = $derived(doc.segments.reduce((sum, clip) => sum + Math.max(0, (clip.end_ms || durationFor(clip.asset_id)) - clip.start_ms), 0))
  const durationUnknown = $derived(doc.segments.some(c => !c.end_ms && !durationFor(c.asset_id)))
  type Playback = { clipId: string; assetId: string; start: number; end: number; chain: boolean; seekPending: boolean; token: number }
  let playback = $state<Playback | null>(null)
  let playbackToken = 0
  function stopPlayback() {
    playbackToken++
    playback = null
    video?.pause()
  }
  function resetPreviewPosition() {
    previewError = false; playhead = 0; playheadReady = false; previewEpoch++
  }
  function navigate(next: typeof section) {
    if (next === section || !flushRangeDraft()) return
    stopPlayback()
    resetPreviewPosition()
    section = next
    if(next==='composition'||next==='multitrack')void loadEditor(next)
  }
  function selectAsset(asset: Asset) {
    if (!flushRangeDraft()) return
    stopPlayback()
    proxyEnabled=false
    if (demo) demoPreviewId = asset.id
    else previewId = asset.id
    activeClipId = ''; resetPreviewPosition()
  }
  function addToTimeline(asset: Asset) {
    if (projectBusy || !flushRangeDraft()) return
    if (fileKind(asset.name) !== 'video') { tell(t('Only video clips can be added to the timeline.', 'Kurguya yalnızca video klipler eklenebilir.'), true); return }
    try {
      const next = addClip(doc, asset.id)
      commit(next)
      if (selectedId !== asset.id) selectAsset(asset)
      activeClipId = next.segments.at(-1)!.id
    } catch (err) { tell(message(err), true) }
  }
  function trackRangeDraft(clip: Clip, key: 'start' | 'end', element: HTMLInputElement) {
    if (projectBusy) return
    rangeInput = { clipId: clip.id, key, element }; numericDraft = true
  }
  function flushRangeDraft(): boolean {
    if (!rangeInput) return true
    const pending = rangeInput
    const clip = doc.segments.find(c => c.id === pending.clipId)
    if (!clip) { rangeInput = null; numericDraft = false; return false }
    return setRange(clip, pending.key, pending.element)
  }
  function setRange(clip: Clip, key: 'start' | 'end', element: HTMLInputElement): boolean {
    if (rangeInput?.element === element) { rangeInput = null; numericDraft = false }
    const current = doc.segments.find(c => c.id === clip.id)
    if (!current || projectBusy) return false
    clip = current
    const previous = key === 'start' ? clip.start_ms : clip.end_ms
    const value = element.value.trim() === '' && key === 'end' ? 0 : Math.round(element.valueAsNumber * 1000)
    const start = key === 'start' ? value : clip.start_ms
    const end = key === 'end' ? value : clip.end_ms
    const duration = durationFor(clip.asset_id)
    try {
      if (element.validity.badInput) throw new Error(t('Enter a valid time.', 'Geçerli bir süre girin.'))
      if (duration && (start >= duration || end > duration + 50)) throw new Error(t('Range exceeds source duration.', 'Aralık kaynak süresini aşıyor.'))
      commit(updateRange(doc, clip.id, start, end))
      activeClipId = clip.id
      return true
    } catch (err) { element.value = String(previous / 1000); tell(message(err), true); return false }
  }
  function deleteClip(id: string) {
    if (projectBusy || !flushRangeDraft()) return
    commit({ ...doc, segments: doc.segments.filter(c => c.id !== id) })
    if (activeClipId === id) activeClipId = ''
  }
  function moveTimelineClip(id: string, delta: number) {
    if (!projectBusy && flushRangeDraft()) commit(moveClip(doc, id, delta))
  }
  function setExportMode(mode: ExportMode) {
    if (!projectBusy && flushRangeDraft()) {
      if (mode !== 'encode') hardwareEncoder = ''
      commit({ ...doc, export_mode: mode })
    }
  }
  async function playClip(clip: Clip, chain = false) {
    if (projectBusy || !flushRangeDraft()) return
    const current = doc.segments.find(c => c.id === clip.id)
    if (!current) return
    clip = current
    stopPlayback()
    activeClipId = clip.id
    if (demo) { demoPreviewId = clip.asset_id; playhead = clip.start_ms; playheadReady = true; return }
    const source = assets.find(a => a.id === clip.asset_id)
    if (!source) { tell(t('The clip source is not available in the library.', 'Klip kaynağı kitaplıkta bulunamadı.'), true); return }
    if (!online) { tell(reason('local_assets'), true); return }
    if (!nativeMediaReady) { tell(t('Authenticated preview is not ready.', 'Kimliği doğrulanmış ön izleme hazır değil.'),true); return }
    previewId = clip.asset_id; resetPreviewPosition()
    const token = ++playbackToken
    playback = { clipId: clip.id, assetId: clip.asset_id, start: clip.start_ms, end: clip.end_ms, chain, seekPending: true, token }
    await tick()
    if (playback?.token === token) applySeek()
  }
  function playerMatches(player: HTMLVideoElement | undefined): player is HTMLVideoElement {
    return !!player && player === video && player.dataset.asset === selectedId && player.dataset.preview===previewMediaID && player.dataset.epoch === String(previewEpoch) && section === 'studio' && online && !demo && nativeMediaReady
  }
  function applySeek() {
    const p = playback
    if (!p || !p.seekPending || !playerMatches(video) || video.readyState < 1 || selectedId !== p.assetId) return
    const player = video
    if (!Number.isFinite(player.duration) || p.start >= player.duration * 1000 || p.end > player.duration * 1000 + 50) {
      tell(t('The selected clip range exceeds the media.', 'Seçili klip aralığı medya süresini aşıyor.'), true)
      stopPlayback(); return
    }
    p.seekPending = false
    const token = p.token
    try {
      player.currentTime = p.start / 1000
      playhead = p.start
      playheadReady = !player.seeking
      void player.play().catch(() => {
        if (playback?.token === token && playerMatches(player)) tell(t('Click Play in the player to continue.', 'Devam etmek için oynatıcıdaki Oynat düğmesine basın.'))
      })
    } catch {
      if (playback?.token === token) { stopPlayback(); tell(t('The preview could not seek to the clip.', 'Ön izleme klip konumuna gidemedi.'), true) }
    }
  }
  function onMetadata(event: Event) {
    const player = event.currentTarget as HTMLVideoElement
    if (!playerMatches(player)) return
    if (previewMediaID===selectedId && Number.isFinite(player.duration) && player.duration > 0) {
      knownDurations[selectedId] = Math.floor(player.duration * 1000)
    }
    playhead = Math.round(player.currentTime * 1000)
    playheadReady = !player.seeking && !playback?.seekPending
    applySeek()
  }
  function onVideoTime(event: Event) {
    const player = event.currentTarget as HTMLVideoElement
    if (!playerMatches(player) || player.seeking || playback?.seekPending) return
    playhead = Math.round(player.currentTime * 1000)
    playheadReady = true
    if (playback && !playback.seekPending && playback.end > 0 && playhead >= playback.end) finishClip()
  }
  function finishClip() {
    const p = playback
    if (!p || p.seekPending) return
    const index = doc.segments.findIndex(c => c.id === p.clipId)
    const next = p.chain && index >= 0 ? doc.segments[index + 1] : undefined
    stopPlayback()
    if (next) void playClip(next, true)
  }
  function splitAtPlayhead() {
    if (projectBusy || !flushRangeDraft() || !selectedClip || selectedClip.asset_id !== selectedId || !demo && !playheadReady) return
    const duration = durationFor(selectedClip.asset_id)
    if (duration && playhead >= duration) { tell(t('Split must be before the end of the media.', 'Bölme noktası medya bitişinden önce olmalı.'), true); return }
    try { commit(splitClip(doc, selectedClip.id, playhead)) } catch (err) { tell(message(err), true) }
  }
  $effect(() => { if (section !== 'studio' || !online || demo || !nativeMediaReady) { stopPlayback(); if (!demo) playheadReady = false } })

  let importing = $state(false)
  let importPercent = $state(0)
  let importController: AbortController | undefined
  let importInput: HTMLInputElement | undefined = $state()
  async function handleImport(event: Event) {
    const input = event.currentTarget as HTMLInputElement
    const file = input.files?.[0]
    input.value = ''
    if (!file || importing || !can('local_assets')) return
    if (fileKind(file.name) === 'other') { tell(t('Unsupported file type.', 'Desteklenmeyen dosya türü.'), true); return }
    if (file.size < 1 || (storage && (file.size > storage.max_import_bytes || file.size > Math.max(0, storage.free_bytes - storage.reserve_bytes)))) {
      tell(t('File exceeds the import or free-space limit.', 'Dosya içe aktarma veya boş alan sınırını aşıyor.'), true); return
    }
    const safeName = importFilename(file.name)
    importing = true; importPercent = 0
    const controller = new AbortController(); importController = controller
    try {
      const result = await importAsset(file, safeName, percent => { importPercent = percent }, controller.signal)
      assets = newest(mergeItems(assets, [result])); if (!projectBusy && section === 'studio') selectAsset(result)
      tell(safeName === file.name ? t('Media imported.', 'Medya içe aktarıldı.') :
        t(`Imported with a compatible filename: ${safeName}`, `Uyumlu dosya adıyla içe aktarıldı: ${safeName}`))
      scheduleRefresh()
    } catch (error) {
      tell(controller.signal.aborted ? t('Import canceled; refresh to check whether the core finished first.', 'İçe aktarma iptal edildi; çekirdeğin önce tamamlayıp tamamlamadığını görmek için yenileyin.') : message(error), !controller.signal.aborted)
      scheduleRefresh()
    } finally { importing = false; importController = undefined }
  }

  let submitting = $state(false)
  let automationBusy = $state(false)
  let canceling = $state<string[]>([])
  type QueueSelection = Pick<Job,'id'|'kind'|'attempts'|'updated_at'>
  let batch = $state<QueueSelection[]>([])
  let batchBusy = $state(false)
  const selectionScope=$derived(section==='queue'&&jobsCurrent?JSON.stringify([jobScopeKey(liveJobScope),adminView.generation]):'')
  const queueStates:JobState[]=['queued','running','waiting_space','needs_review','failed','canceled','succeeded']
  const queueKinds=$derived([...new Set(jobs.map(j=>j.kind))].sort())
  let queueState=$state<JobState|''>('')
  let queueKind=$state('')
  let queuePrefix=$state('')
  const queueRows=$derived(jobs.filter(j=>(!queueState||j.state===queueState)&&(!queueKind||j.kind===queueKind)&&j.id.startsWith(queuePrefix.trim().toLowerCase())))
  function clearQueueFilters(){
    queueState='';queueKind='';queuePrefix=''
  }
  $effect(()=>{ selectionScope; clearQueueFilters() })
  // Never leave an invisible cancellation selected after a filter change.
  $effect(()=>{ selectionScope;queueState;queueKind;queuePrefix;batch=[] })
  const batchStale=$derived(batch.some(v=>!jobs.some(j=>j.id===v.id&&j.kind===v.kind&&j.state==='queued'&&!j.cancel_requested&&j.attempts===v.attempts&&j.updated_at===v.updated_at)))
  function selectQueued(job:Job,checked:boolean){
    if(batchBusy||!selectionScope)return
    batch=batch.filter(v=>v.id!==job.id)
    if(checked&&batch.length<50&&job.state==='queued'&&!job.cancel_requested&&job.kind!==WAVEFORM_KIND){
      const {id,kind,attempts,updated_at}=job
      batch=[...batch,{id,kind,attempts,updated_at}]
    }
  }
  async function cancelSelected(){
    const scope=liveJobScope,key=selectionScope,selected=batch
    if(!scope||!key||batchBusy||batchStale||!selected.length||canceling.length||!can('job_queue'))return
    if(!confirm(t(`Cancel ${selected.length} queued tasks? Dependent tasks may also stop. Running tasks will continue.`,`${selected.length} kuyruk işi iptal edilsin mi? Bağımlı işler de durabilir. Çalışan işler devam edecek.`)))return
    batchBusy=true
    const ids=selected.map(v=>v.id)
    canceling=[...canceling,...ids]
    try{
      const result=await api.cancelQueued(selected,scope)
      if(key!==selectionScope)return
      if(!Array.isArray(result.ids)||result.ids.length!==ids.length||result.ids.some((id,i)=>id!==ids[i]))throw Error()
      tell(t(`Cancellation recorded for ${ids.length} tasks. Check any items requiring review.`,`${ids.length} iş için iptal kaydedildi. İnceleme bekleyen işleri kontrol edin.`))
    }catch{
      if(key===selectionScope)tell(t('Batch cancellation was not confirmed. Check the refreshed queue before retrying.','Toplu iptal doğrulanamadı. Tekrar denemeden önce yenilenen kuyruğu kontrol edin.'),true)
    }finally{
      if(key===selectionScope){batch=[];jobListScope=''}
      canceling=canceling.filter(id=>!ids.includes(id))
      batchBusy=false
      scheduleRefresh()
    }
  }
  let nextPriority = $state(0)
  let nextTime = $state('')
  let nextTimeValid = $state(true)
  let editingSchedule = $state('')
  let editPriority = $state(0)
  let editTime = $state('')
  let editTimeValid = $state(true)
  let originalTime = $state<string | undefined>()
  let originalPriority = $state(0)
  let scheduleScope=$state<WorkflowScope|undefined>()
  const currentScheduleScope=()=>({dataId:health?.data_id??'',instanceId:health?.instance_id??''})
  function scheduleScopeCurrent(job:Job){return job.kind!==WAVEFORM_KIND||!!scheduleScope&&validWaveformScope(scheduleScope)&&scheduleScope.dataId===health?.data_id&&scheduleScope.instanceId===health?.instance_id&&validWaveformPayload(job.payload)}
  const priorityLabel = (v: number) => v === 1 ? t('High', 'Yüksek') : v === -1 ? t('Low', 'Düşük') : t('Normal', 'Normal')
  function scheduleError(err: unknown) {
    return err instanceof RangeError ? t('Choose a valid local date and time.', 'Geçerli bir yerel tarih ve saat seçin.') : message(err)
  }
  function editSchedule(job: Job) {
    const scope=currentScheduleScope()
    if(job.kind===WAVEFORM_KIND&&(!validWaveformScope(scope)||!validWaveformPayload(job.payload)))return
    scheduleScope=job.kind===WAVEFORM_KIND?scope:undefined
    editingSchedule = job.id
    editPriority = job.priority
    originalPriority = job.priority
    originalTime = job.not_before ?? undefined
    editTime = localInput(originalTime)
    editTimeValid = true
  }
  async function saveSchedule(job: Job) {
    if (!can('job_queue') || !editTimeValid || job.state !== 'queued' || editingSchedule!==job.id || canceling.includes(job.id) || !scheduleScopeCurrent(job)) return
    const scope=job.kind===WAVEFORM_KIND?scheduleScope:undefined
    canceling = [...canceling, job.id]
    try {
      const result=await api.setJobSchedule(job.id, { priority: editPriority, not_before: scheduledInstant(editTime, originalTime) }, { priority: originalPriority, not_before: originalTime },scope)
      if(!alive||(scope&&(health?.data_id!==scope.dataId||health?.instance_id!==scope.instanceId)))return
      if(result.id!==job.id||result.kind!==job.kind)throw new Error(t('Unexpected schedule response. Refresh first.','Beklenmeyen plan yanıtı. Önce yenileyin.'))
      updateJobs([result])
      editingSchedule = ''
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        editingSchedule = ''
        tell(t('The job changed. Review the current schedule.', 'İş değişti. Güncel planı kontrol edin.'), true)
      } else tell(scheduleError(err), true)
    }
    finally { canceling = canceling.filter(id => id !== job.id); scheduleRefresh() }
  }
  const pendingKeys = new Map<string, string>()
  async function cleanupDownload(asset:Asset){
    if(!confirm(t('Remove remaining checkpoint files for this completed download? The registered video is kept.','Tamamlanmış indirmeden kalan geçici dosyalar silinsin mi? Kayıtlı video korunur.')))return
    await submit('cleanup',{asset_id:asset.id,sha256:asset.sha256,bytes:asset.bytes})
  }
  async function submit(kind: 'cleanup' | 'verify_media' | 'media_probe' | 'media_export' | 'media_proxy' | 'media_download' | 'media_hls_download' | 'chat_overlay' | 'youtube_upload' | 'youtube_metadata' | 'youtube_thumbnail' | 'composition_export' | 'youtube_playlist_add', payload: unknown) {
    if (submitting || !can(kind)) return
    if (!nextTimeValid) { tell(t('Complete or clear the earliest start time.', 'Başlangıç saatini tamamlayın veya temizleyin.'), true); return }
    submitting = true
    const scoped=kind==='verify_media'||kind==='cleanup'
    const scope = scoped?liveJobScope:undefined
    if(scoped&&!scope){submitting=false;return}
    const key = JSON.stringify({ kind, payload, scope })
    const idem = pendingKeys.get(key) || newID()
    pendingKeys.set(key, idem)
    try {
      const job = await api.createJob(kind, idem, payload, { priority: nextPriority, not_before: scheduledInstant(nextTime) },scope?.dataId,scope?.instanceId)
      if(scope&&!sameJobScope(scope))return
      nextPriority = 0
      nextTime = ''
      pendingKeys.delete(key)
      updateJobs([job]); navigate('queue')
      tell(t('Task added to the queue.', 'İş kuyruğa eklendi.'))
      scheduleRefresh()
    } catch (error) {
      // Keep the key after ambiguous network/5xx failures to avoid duplicate jobs.
      if (error instanceof ApiError && error.status >= 400 && error.status < 500) pendingKeys.delete(key)
      tell(scheduleError(error), true)
      scheduleRefresh()
    } finally { submitting = false }
  }
  async function requestExport() {
    if (projectBusy || !flushRangeDraft() || !can('media_export') || !exportAllowed(doc) || submitting || exportHasMissing) return
    const label = exportName.trim() || name.trim()
    if (!label || new TextEncoder().encode(label).length > 180) { tell(t('Export name must be 1–180 UTF-8 bytes.', 'Çıktı adı 1–180 UTF-8 bayt olmalı.'), true); return }
    if (doc.segments.some(clip => {
      const duration = durationFor(clip.asset_id)
      return duration && (clip.start_ms >= duration || clip.end_ms > duration + 50)
    })) { tell(t('A clip exceeds its source duration.', 'Bir klip kaynak süresini aşıyor.'), true); return }
    await submit('media_export', exportPayload(doc, label, hardwareEncoder || undefined))
  }
  const exportHasMissing = $derived(doc.segments.some(clip => !displayedAssets.some(a => a.id === clip.asset_id)))
  let downloadURL = $state('')
  let downloadName = $state('')
  let downloadRate = $state<number | undefined>(0)
  let allocations=$state<(number|undefined)[]>([0,0,0,0])
  const estimate=$derived(storage&&online?storagePlan(storage.free_bytes,storage.reserve_bytes,allocations,downloadRate):null)
  let downloadAuthorized = $state(false)
  const downloadValid = $derived.by(() => {
    try {
      const raw = downloadURL.trim()
      const url = new URL(raw)
      const rate = downloadRate ?? 0
      return url.protocol === 'https:' && !url.username && !url.password && !raw.includes('?') && !raw.includes('#') &&
        (!url.port || url.port === '443') && !/(^|\.)kick\.com$/i.test(url.hostname) &&
        !/\.(m3u8?|mpd)$/i.test(url.pathname) && /\.(mp4|mkv|mov|webm|ts)$/i.test(downloadName.trim()) &&
        !/[\\/]/.test(downloadName) && new TextEncoder().encode(downloadName.trim()).length <= 180 &&
        Number.isFinite(rate) && rate >= 0 && rate <= 1024 && downloadAuthorized
    } catch { return false }
  })
  async function requestDownload() {
    if (!can('media_download') || submitting || !downloadValid) return
    if (!confirm(t('Queue download of this authorized direct video URL?', 'Bu yetkili doğrudan video bağlantısı indirilsin mi?'))) return
    const rate = Math.round((downloadRate ?? 0) * 1024 * 1024)
    await submit('media_download', { url: downloadURL.trim(), name: downloadName.trim(), ...(rate ? { bytes_per_second: rate } : {}) })
    downloadAuthorized = false
  }
  let hlsURL = $state('')
  let hlsName = $state('')
  let hlsRate = $state<number | undefined>(0)
  let hlsAuthorized = $state(false)
  let hlsHeight = $state(0)
  const hlsValid = $derived(validHLS(hlsURL, hlsName, hlsRate ?? 0, hlsAuthorized))
  async function requestHLS() {
    if (!can('media_hls_download') || submitting || !hlsValid) return
    if (!confirm(t('Queue this authorized finite HLS playlist?', 'Bu izinli sonlu HLS listesi kuyruğa alınsın mı?'))) return
    const rate = Math.round((hlsRate ?? 0) * 1024 * 1024)
    await submit('media_hls_download', { url: hlsURL.trim(), name: hlsName.trim(), ...(rate ? { bytes_per_second: rate } : {}), ...(hlsHeight ? { quality_height: hlsHeight } : {}) })
    hlsAuthorized = false
  }
  async function toggleQueue() {
    if (!can('job_queue') || !health || automationBusy || pauseUncertain) return
    const desired = !health.paused
    pauseEpoch++
    automationBusy = true
    try { const result = await api.pause(desired); if (health) health.paused = result.paused; pauseUncertain = false }
    catch (err) { pauseUncertain = true; tell(t('Queue status could not be confirmed. Refresh before changing it again.', 'Kuyruk durumu doğrulanamadı. Yeniden değiştirmeden önce yenileyin.') + ' ' + message(err), true) }
    finally { pauseEpoch++; automationBusy = false; scheduleRefresh() }
  }
  async function cancelJob(job: Job) {
    const current = jobs.find(j => j.id === job.id)
    const scope=liveJobScope
    if (!scope || !jobsCurrent || !can('job_queue') || canceling.includes(job.id) || !current || !cancelEligible(current) || current.updated_at!==job.updated_at) return
    canceling = [...canceling, job.id]
    try {
      if(current.kind===WAVEFORM_KIND){
        if(!validWaveformScope(scope)||!validWaveformPayload(current.payload))throw new Error(t('Waveform job identity unavailable. Refresh first.','Waveform iş kimliği kullanılamıyor. Önce yenileyin.'))
        const canceled=await cancelWaveformJob(scope,current.id,current.payload,new AbortController().signal)
        if(sameJobScope(scope))updateJobs([canceled])
      }else {
        const latest=await api.job(job.id,scope)
        if(!sameJobScope(scope))return
        if(latest.id!==current.id||latest.kind!==current.kind||latest.state!==current.state||latest.attempts!==current.attempts||latest.updated_at!==current.updated_at||!cancelEligible(latest))throw new Error(t('Job changed. Refresh and review it before canceling.','İş değişti. İptal etmeden önce yenileyip inceleyin.'))
        const canceled=await api.cancelJob(job.id,scope)
        if(sameJobScope(scope)){
          if(canceled.id!==job.id||canceled.kind!==job.kind)throw new Error(t('Unexpected cancellation response. Refresh before retrying.','Beklenmeyen iptal yanıtı. Tekrar denemeden önce yenileyin.'))
          updateJobs([canceled])
        }
      }
    }
    catch (err) { if(sameJobScope(scope)){jobListScope='';tell(t('Cancellation was not confirmed. Refresh the existing job before retrying.','İptal doğrulanmadı. Tekrar denemeden önce mevcut işi yenileyin.')+' '+message(err), true)} } finally { canceling = canceling.filter(id => id !== job.id); scheduleRefresh() }
  }
  async function resumeJob(job: Job) {
    const current = jobs.find(j => j.id === job.id)
    const scope=liveJobScope
    if (!scope || !jobsCurrent || !can(job.kind) || canceling.includes(job.id) || !current || current.state !== job.state || current.attempts !== job.attempts || current.updated_at!==job.updated_at || !resumeEligible(current)) return
    if (job.kind === 'multitrack_full_export') {
      if (!confirm(t('Verify the saved revision, source identity and durable render checkpoint? No uncertain final output will be overwritten.', 'Kaydedilmiş revizyon, kaynak kimliği ve kalıcı render kontrol noktası doğrulansın mı? Belirsiz final dosyasının üzerine yazılmaz.'))) return
    } else if (job.kind === 'channel_archive') {
      if (!confirm(t('Verify the exact source and managed archive copy before continuing the same job?', 'Aynı işe devam etmeden önce kesin kaynak ve yönetilen arşiv kopyası doğrulansın mı?'))) return
    } else if (job.kind === 'media_proxy') {
      if (!confirm(t('Verify the exact proxy source and durable output receipt? Uncertain encoder output will not be reused.', 'Proxy kaynağı ve kalıcı çıktı makbuzu doğrulansın mı? Belirsiz encoder çıktısı kullanılmayacak.'))) return
    } else if (job.kind === 'youtube_upload') {
      const question = job.state === 'waiting_space'
        ? t('Retry only if Core can prove the upload had not begun or has a valid checkpoint?', 'Çekirdek yüklemenin başlamadığını veya geçerli kontrol noktası bulunduğunu doğrulayabilirse sürdürmek ister misiniz?')
        : t('Resume the existing upload checkpoint? An ambiguous upload cannot start a new session.', 'Mevcut yükleme kontrol noktasından devam edilsin mi? Belirsiz bir yükleme yeni oturum başlatamaz.')
      if (!confirm(question)) return
    } else if (['media_download','media_hls_download'].includes(job.kind)) {
      if (!confirm(t('Verify the local result or continue this same job only if recovery evidence is safe? An uncertain job cannot restart from scratch.', 'Yerel sonucu doğrula veya kurtarma kanıtı güvenliyse aynı işi sürdür. Belirsiz iş sıfırdan başlatılamaz.'))) return
    } else if (['youtube_metadata','youtube_playlist_add'].includes(job.kind)) {
      if (!confirm(t('Check the exact provider result without repeating the write?', 'Yazma işlemini tekrarlamadan sağlayıcıdaki kesin sonucu kontrol et?'))) return
    }
    canceling = [...canceling, job.id]
    try {
      const latest=await api.job(job.id,scope)
      if(!sameJobScope(scope))return
      if(latest.id!==current.id||latest.kind!==current.kind||latest.state!==current.state||latest.attempts!==current.attempts||latest.updated_at!==current.updated_at||!resumeEligible(latest))throw new Error(t('Job changed. Refresh and review it before resuming.','İş değişti. Sürdürmeden önce yenileyip inceleyin.'))
      const result=await api.resumeJob(job.id,scope,['multitrack_full_export','media_proxy','channel_archive'].includes(job.kind)?30*60_000:15_000)
      if(sameJobScope(scope)){
        if(result.id!==job.id||result.kind!==job.kind)throw new Error(t('Unexpected resume response. Refresh before retrying.','Beklenmeyen sürdürme yanıtı. Tekrar denemeden önce yenileyin.'))
        updateJobs([result])
        tell(t('Core returned the existing job. A queued result is not confirmation that work has started. Check its retry and dispatch limits.','Çekirdek mevcut işi döndürdü. Kuyruktaki sonuç işin başladığını doğrulamaz. Tekrar ve başlatma sınırlarını kontrol edin.'))
      }
    }
    catch (err) { if(sameJobScope(scope)){jobListScope='';tell(t('Resume/reconciliation was not confirmed. Refresh the existing job before retrying; do not create a replacement job.','Sürdürme/uzlaştırma doğrulanmadı. Tekrar denemeden önce mevcut işi yenileyin; yerine yeni iş oluşturmayın.')+' '+message(err),true)} } finally { canceling = canceling.filter(id => id !== job.id); scheduleRefresh() }
  }
  async function archiveChannelSource(job: Job) {
    const dataID = health?.data_id
    const current = jobs.find(j=>j.id===job.id)
    if (!dataID || !can('channel_archive') || !current || current.state !== 'succeeded' || current.cancel_requested || !current.channel_id ||
        !['media_download','media_hls_download','media_verify_import'].includes(current.kind) || canceling.includes(job.id)) return
    if (!confirm(t('Create an independent verified copy in this channel’s managed archive? This uses extra disk space and does not move or delete the original.', 'Bu kanalın yönetilen arşivinde bağımsız doğrulanmış kopya oluşturulsun mu? Ek disk alanı kullanılır; kaynak taşınmaz veya silinmez.'))) return
    canceling = [...canceling,job.id]
    try {
      const archived = await api.archiveChannelSource(current.channel_id,current.id,dataID)
      if(health?.data_id===dataID) updateJobs([archived])
    } catch(err) { tell(message(err),true) }
    finally { canceling=canceling.filter(id=>id!==job.id); scheduleRefresh() }
  }
  const jobLabel = (kind: string) => ({
    verify_media: t('Verify file integrity','Dosya bütünlüğünü doğrula'),
    cleanup: t('Clean download checkpoints','Geçici indirme dosyalarını temizle'),
    import_chat: t('Import chat archive','Sohbet arşivini içe aktar'),
    media_probe: t('Analyze media', 'Medya analizi'), media_export: t('Export video', 'Video çıktısı'),
    media_waveform:t('Analyze original audio waveform','Orijinal ses dalga biçimi analizi'),
    media_verify_import: t('Verify imported video', 'İçe alınan videoyu doğrula'),
    media_proxy: t('Preview proxy','Önizleme proxy'),
    channel_archive: t('Verified channel archive copy','Doğrulanmış kanal arşiv kopyası'),
    media_download: t('Direct media download', 'Doğrudan medya indirme'),
    media_hls_download: t('Finite HLS download', 'Sonlu HLS indirme'),
    chat_overlay: t('Chat overlay', 'Sohbet bindirme'),
    composition_export: t('Layered composition', 'Katmanlı kompozisyon'),
    multitrack_preview:t('Multitrack preview','Çok kanallı önizleme'),
    multitrack_export:t('Multitrack export','Çok kanallı render'),
    multitrack_full_export:t('Whole V3 project export','V3 tüm proje çıktısı'),
    youtube_upload: t('YouTube upload', 'YouTube yükleme'), youtube_metadata: t('YouTube metadata', 'YouTube video bilgileri'),
    youtube_thumbnail: t('YouTube thumbnail', 'YouTube kapak görseli'), youtube_playlist_add:t('YouTube playlist','YouTube oynatma listesi')
  } as Record<string,string>)[kind] || kind
  function videoResult(job: Job): string {
    const id = (job.result as { video?: { id?: unknown } } | null)?.video?.id
    return typeof id === 'string' && /^[A-Za-z0-9_-]{11}$/.test(id) ? id : ''
  }
  const statusLabel = (state: JobState) => ({
    queued: t('Queued', 'Sırada'), running: t('Running', 'Çalışıyor'), succeeded: t('Completed', 'Tamamlandı'),
    failed: t('Failed', 'Başarısız'), canceled: t('Canceled', 'İptal edildi'),
    needs_review: t('Needs review', 'İnceleme gerekli'), waiting_space: t('Waiting for space', 'Disk alanı bekliyor')
  })[state]
  function asMedia(value: unknown): MediaInfo | null {
    if (!value || typeof value !== 'object') return null
    const info = value as Partial<MediaInfo>
    return typeof info.durationSeconds === 'number' && Array.isArray(info.streams) ? info as MediaInfo : null
  }
  function asExport(value: unknown): ExportResult | null {
    if (!value || typeof value !== 'object') return null
    const result = value as Partial<ExportResult>
    return result.asset && typeof result.asset.id === 'string' && result.quality && asMedia(result.quality.output) ? result as ExportResult : null
  }
  function asDownload(value: unknown): { asset: Asset; source: MediaInfo } | null {
    if (!value || typeof value !== 'object') return null
    const result = value as { asset?: Asset; source?: MediaInfo }
    return result.asset && typeof result.asset.id === 'string' && asMedia(result.source) ?
      { asset: result.asset, source: result.source! } : null
  }
  function summarizeMedia(info: MediaInfo) {
    const stream = info.streams.find(s => s.type === 'video' && !s.attachedPicture)
    const rate = stream?.averageFrameRate || stream?.frameRate || ''
    const [n, d] = rate.split('/').map(Number)
    const fps = d > 0 ? n / d : n
    return [secondsLabel(info.durationSeconds * 1000), stream?.width && stream.height ? `${stream.width} × ${stream.height}` : '',
      stream?.codec || '', fps > 0 ? `${fps.toFixed(2).replace(/\.00$/, '')} FPS` : '', formatBytes(info.sizeBytes)].filter(Boolean).join(' · ')
  }
  async function openOutput(result: { asset: Asset }) {
    // Job history is not proof that a derived asset still exists. In
    // particular an offline cache eviction must not resurrect a ghost row.
    const identity=health?.data_id
    if(!identity||!can('local_assets')||demo)return
    try{
      const current=await api.asset(result.asset.id,identity)
      if(health?.data_id!==identity||!can('local_assets'))return
      if(current.id!==result.asset.id||current.sha256!==result.asset.sha256||current.bytes!==result.asset.bytes)throw new Error(t('Output identity changed; inspect media.','Çıktı kimliği değişti; medyayı inceleyin.'))
      assets = newest(mergeItems(assets, [current]))
      navigate('studio'); if (section === 'studio') selectAsset(current)
      scheduleRefresh()
    }catch(e){
      if(health?.data_id!==identity)return
      notice={text:t('The historical output is unavailable or changed. ','Geçmiş çıktı artık kullanılamıyor veya değişmiş. ')+(e instanceof Error?e.message:String(e)),error:true}
      scheduleRefresh()
    }
  }
  $effect(() => {
    for (const job of jobs) {
      if (job.state !== 'succeeded') continue
      if (job.kind === 'media_probe') {
        const info = asMedia(job.result)
        const id = (job.payload as { asset_id?: string } | null)?.asset_id
        if (id && info && info.durationSeconds > 0 && !knownDurations[id]) {
          // Queue-derived duration complements browser metadata for unsupported codecs.
          knownDurations[id] = Math.round(info.durationSeconds * 1000)
        }
      }
      if(job.kind==='media_proxy'){
        const r=parseProxyResult(job)
        if(r&&!knownDurations[r.source_asset_id])knownDurations[r.source_asset_id]=Math.round(r.quality.input.durationSeconds*1000)
      }
    }
  })

  let channelSlug = $state('')
  let channelBusy = $state(false)
  let channelQueue = $state<ChannelQueue | null>(null)
  async function inspectChannelQueue(id: string) {
    if (!online || demo || channelBusy) return
    channelBusy = true; channelQueue = null
    try { channelQueue = await api.channelQueue(id) }
    catch (err) { tell(message(err), true) }
    finally { channelBusy = false }
  }
  async function changeChannelQueue(id: string, paused: boolean) {
    if (!online || demo || channelBusy || channelQueue?.channel_id !== id) return
    channelBusy = true; channelQueue = null
    try { channelQueue = await api.setChannelQueue(id, paused) }
    catch (err) { tell(message(err), true) }
    finally { channelBusy = false; scheduleRefresh() }
  }
  async function changeTracking(channel: Channel, enabled: boolean, chat: boolean) {
    if (!online || demo || channelBusy) return
    channelBusy = true
    try { channels = mergeItems(channels, [await api.setChannelTracking(channel.id, enabled, chat)]) }
    catch (err) { tell(message(err), true) }
    finally { channelBusy = false; scheduleRefresh() }
  }
  async function addChannel() {
    if (!online || demo || channelBusy) return
    const slug = channelSlug.trim().toLowerCase().replace(/^https?:\/\/(www\.)?kick\.com\//, '').replace(/\/$/, '')
    if (!/^[a-z0-9_][a-z0-9_-]{0,24}$/.test(slug)) { tell(t('Enter a valid Kick channel name.', 'Geçerli bir Kick kanal adı girin.'), true); return }
    channelBusy = true
    try { const channel = await api.addChannel(slug); channels = mergeItems(channels, [channel]).sort((a,b) => a.slug.localeCompare(b.slug)); channelSlug = ''; tell(t('Channel registered. Live tracking is subject to capability availability.', 'Kanal kaydedildi. Canlı takip, özelliğin kullanılabilirliğine bağlıdır.')) }
    catch (err) { tell(message(err), true) } finally { channelBusy = false }
  }

  function connectEvents() {
    const generation=adminSession.view().generation
    if(!online||eventsGeneration===generation)return
    events?.close();eventsGeneration=generation
    try {
      events = api.events()
      events.onopen = () => { eventConnected = true; workflowRefreshEpoch++; scheduleRefresh() }
      events.onerror = () => { eventConnected = false; scheduleRefresh() }
      for (const event of ['job', 'automation', 'refresh']) {
        events.addEventListener(event, evt => {
          if(generation!==adminSession.view().generation)return
          workflowRefreshEpoch++
          if (event === 'job') {
            try {
              const data = JSON.parse((evt as MessageEvent).data) as { id?: string }
              if (data.id) {
                const order = ++jobRequestOrder
                const scope=liveJobScope
                if(scope)void api.job(data.id,scope).then(job => { if (sameJobScope(scope)&&job.id===data.id) updateJobs([job], order) }).catch(() => {})
              }
            } catch { /* refresh remains authoritative */ }
          }
          scheduleRefresh()
        })
      }
    } catch { /* polling below remains available */ }
  }
  async function signIn(event: SubmitEvent) {
    event.preventDefault()
    if(adminBusy||!credentialInput)return
    const credential=credentialInput.value;credentialInput.value=''
    adminBusy=true;adminNote=''
    try { await adminSession.login(credential);await refresh() }
    catch(err){adminNote=err instanceof AdminSessionError&&err.status===429?t('Too many attempts. Try again later.','Çok fazla deneme. Daha sonra tekrar deneyin.'):t('Sign-in could not be verified. Check the administrator credential and local Core.','Oturum doğrulanamadı. Yönetici anahtarını ve yerel çekirdeği kontrol edin.')}
    finally{adminBusy=false}
  }
  async function signOut(){
    if(adminBusy)return
    adminBusy=true;adminNote=''
    try{const revoked=await adminSession.logout();adminNote=revoked?t('Signed out.','Oturum kapatıldı.'):t('Local session cleared; server revocation could not be confirmed.','Yerel oturum temizlendi; sunucudaki iptal doğrulanamadı.')}
    finally{adminBusy=false}
  }
  onMount(() => {
    alive = true
    try { const pref = localStorage.getItem('studio-language'); if (pref === 'en' || pref === 'tr') setLang(pref) } catch { /* preference unavailable */ }
    name = t('Untitled project', 'Yeni proje')
    savedSignature = signature(name, history.present)
    const disposeMedia=installAdminMediaTransport()
    const unsubscribe=adminSession.subscribe(view=>{
      const changed=adminView.generation!==view.generation
      adminView=view
      if(changed){
        online=false;adminReady=false;jobListScope='';eventConnected=false;events?.close();events=undefined;eventsGeneration=-1
        stopPlayback();importController?.abort();notice=null
        downloadAuthorized=false;hlsAuthorized=false;editingSchedule=''
        if(projectId&&dirty)manualRecoverySave=true
        if(saveTimer){clearTimeout(saveTimer);saveTimer=undefined}
        if(view.mode==='authenticated'){demo=false;scheduleRefresh()}
      }
    })
    void refresh()
    // SSE is a notification channel, not a durable replay log.
    const poll = setInterval(() => scheduleRefresh(), 20_000)
    const beforeUnload = (e: BeforeUnloadEvent) => {
      persistRecovery()
      if (dirty || numericDraft && !demo || saveStatus === 'saving' || saveStatus === 'error' && projectId || projectBusy || importing) { e.preventDefault(); e.returnValue = '' }
    }
    function historyKey(e:KeyboardEvent){
      if(section!=='studio'||authHidden||projectBusy||e.defaultPrevented||e.isComposing||e.repeat||e.altKey||!(e.ctrlKey||e.metaKey))return
      if(e.target instanceof Element && e.target.closest('input,textarea,select,[contenteditable],dialog,[role="dialog"]'))return
      const key=e.key.toLowerCase()
      const action=key==='z'?(e.shiftKey?'redo':'undo'):key==='y'&&!e.shiftKey?'redo':null
      if(!action||!(action==='undo'?activeHistory.past:activeHistory.future).length)return
      e.preventDefault()
      changeHistory(action)
    }
    window.addEventListener('keydown',historyKey)
    window.addEventListener('beforeunload', beforeUnload)
    return () => {
      alive = false; events?.close(); unsubscribe(); disposeMedia(); clearInterval(poll)
      diagnosticsHealthController?.abort();diagnosticsHealthController=undefined;diagnosticsHealthRequest++
      if (refreshTimer) clearTimeout(refreshTimer)
      if (saveTimer) clearTimeout(saveTimer)
      importController?.abort()
      window.removeEventListener('keydown',historyKey)
      window.removeEventListener('beforeunload', beforeUnload)
    }
  })
</script>

<svelte:head><title>VOD Automation Studio</title></svelte:head>

<header class="topbar">
  <div class="brand"><span class="brand-icon" aria-hidden="true">▶</span><div><strong>VOD Studio</strong><small>Automation Studio</small></div></div>
  {#if !authHidden}<nav aria-label={t('Main navigation', 'Ana gezinme')}>
    <button class:active={section === 'studio'} onclick={() => navigate('studio')}>{t('Studio', 'Stüdyo')}</button>
    <button class:active={section === 'composition'} onclick={() => navigate('composition')}>{t('Layers', 'Katmanlar')}</button>
    <button class:active={section === 'multitrack'} onclick={() => navigate('multitrack')}>{t('Multitrack','Çok kanallı kurgu')}</button>
    <button class:active={section === 'queue'} onclick={() => navigate('queue')}>{t('Queue', 'Kuyruk')} {#if !demo}<span class="count">{jobs.filter(j => j.state === 'queued' || j.state === 'running').length}</span>{/if}</button>
    <button class:active={section === 'channels'} onclick={() => navigate('channels')}>{t('Channels', 'Kanallar')}</button>
    <button class:active={section === 'chat'} onclick={() => navigate('chat')}>{t('Chat', 'Sohbet')}</button>
    <button class:active={section === 'youtube'} onclick={() => navigate('youtube')}>YouTube</button>
    <button class:active={section === 'remote'} onclick={() => navigate('remote')}>{t('Devices & backup','Cihazlar ve yedek')}</button>
    <button class:active={section === 'first-run'} onclick={() => navigate('first-run')}>{t('Setup guide','Kurulum rehberi')}</button>
  </nav>{/if}
  <div class="top-actions">
    <span class="connection" class:online={online && !demo && !authHidden}><span></span>{adminView.mode==='locked'?t('Sign-in required','Oturum gerekli'):demo ? t('Demo', 'Demo') : connecting||authHidden&&adminView.mode==='authenticated' ? t('Connecting', 'Bağlanıyor') : online ? t('Core online', 'Çekirdek bağlı') : t('Offline', 'Çevrimdışı')}</span>
    {#if !authHidden}<button class="quiet" disabled={importing || submitting || projectBusy || saveStatus === 'saving' || automationBusy || channelBusy || canceling.length > 0} onclick={toggleDemo}>{demo ? t('Exit demo', 'Demodan çık') : t('Demo', 'Demo')}</button>{/if}
    {#if adminView.mode==='authenticated'}<button class="quiet" disabled={adminBusy} onclick={signOut}>{t('Sign out','Oturumu kapat')}</button>{/if}
    <div class="lang" aria-label={t('Language', 'Dil')}><button class:active={lang === 'tr'} onclick={() => setLang('tr')}>TR</button><button class:active={lang === 'en'} onclick={() => setLang('en')}>EN</button></div>
  </div>
</header>

{#if authHidden}<main>
  <section class="panel padded" style="max-width: 540px; margin: 48px auto;">
    {#if adminView.mode==='locked'}
      <h1>{t('Administrator sign-in','Yönetici oturumu')}</h1>
      <p class="hint">{t('Enter the credential from the local Core configuration. The browser keeps the session in memory only.','Yerel çekirdek yapılandırmasındaki yönetici anahtarını girin. Tarayıcı oturumu yalnızca bellekte tutar.')}</p>
      <form class="stack" onsubmit={signIn}><label class="field">{t('Administrator credential','Yönetici anahtarı')}<input type="password" autocomplete="off" autocapitalize="off" spellcheck={false} maxlength="43" bind:this={credentialInput} required disabled={adminBusy}/></label><button class="primary" type="submit" disabled={adminBusy}>{adminBusy?t('Verifying…','Doğrulanıyor…'):t('Sign in','Oturum aç')}</button></form>
    {:else}
      <h1>{t('Connecting to Core','Çekirdeğe bağlanıyor')}</h1>
      <p class="hint">{t('Core identity must be verified before opening the workspace.','Çalışma alanı açılmadan önce çekirdek kimliği doğrulanmalıdır.')}</p>
      {#if connectionWarning}<p role="status" class="hint">{connectionWarning}</p>{/if}
      <button class="secondary" disabled={refreshing||adminBusy} onclick={()=>refresh()}>{t('Retry connection','Bağlantıyı tekrar dene')}</button>
      {#if adminView.mode==='unknown'}<button class="quiet" onclick={()=>{demo=true;workspaceMounted=true}}>{t('Open offline demo','Çevrimdışı demoyu aç')}</button>{/if}
    {/if}
    {#if adminNote}<p role="status" class="hint">{adminNote}</p>{/if}
  </section>
</main>{/if}
{#if workspaceMounted}<main hidden={authHidden} inert={authHidden} style:display={authHidden?'none':undefined}>
  {#if can('job_queue') && ['studio', 'composition', 'chat', 'youtube'].includes(section)}
    <details class="panel">
      <summary>{t('Schedule next local job', 'Sonraki yerel işi planla')}{nextTime || nextPriority ? ' · ' + priorityLabel(nextPriority) + (nextTime ? ' · ' + nextTime.replace('T', ' ') : '') : ''}</summary>
      <JobScheduleFields {lang} bind:priority={nextPriority} bind:localTime={nextTime} bind:valid={nextTimeValid} disabled={submitting} />
    </details>
  {/if}
  {#if demo}
    <div class="banner demo">{t('Offline demo: sample timeline only. No real media, queue submissions, project writes, or connected accounts.', 'Çevrimdışı demo: yalnızca örnek kurgu. Gerçek medya, kuyruk işlemi, proje kaydı veya bağlı hesap kullanılmaz.')}</div>
  {:else if connectionWarning}
    <div class="banner warning">{connectionWarning} <button class="quiet" disabled={refreshing} onclick={() => refresh()}>{t('Refresh', 'Yenile')}</button></div>
  {/if}
  {#if notice}
    <div class="banner" class:warning={notice.error} role={notice.error ? 'alert' : 'status'}>{notice.text}<button class="quiet" aria-label={t('Dismiss message', 'Mesajı kapat')} onclick={() => notice = null}>×</button></div>
  {/if}

  {#if CompositionPanel}<div hidden={section!=='composition'}><CompositionPanel {lang} active={section==='composition'&&!authHidden} {online} {demo} {health} {assets} {projects} {submitting} {submit} onSaved={p=>updateProjects([p])}/></div>{/if}
  {#if MultitrackPanel}<div hidden={section!=='multitrack'}><MultitrackPanel {lang} active={section==='multitrack'&&!authHidden} {online} {demo} {health} {assets} {projects} {jobs} onSaved={p=>updateProjects([p])} onQueued={j=>{updateJobs([j]);scheduleRefresh()}}/></div>{/if}
  <div hidden={section!=='first-run'}><FirstRunPanel {lang} {health} {online} {demo} onLanguage={setLang} onNavigate={navigate} onFinish={()=>navigate('studio')}/>
    {#if diagnosticsLocalScope}
      <section class="panel">
        <div class="panel-head"><h2>{t('Previously observed system health','Önceden gözlemlenen sistem sağlığı')}</h2><button class="quiet" disabled={diagnosticsHealthState==='loading'} onclick={()=>{const scope=diagnosticsLocalScope;if(scope)void loadDiagnosticsHealth(scope,adminView.generation,diagnosticsHealthKey)}}>{diagnosticsHealthState==='loading'?t('Loading…','Yükleniyor…'):t('Refresh observations','Gözlemleri yenile')}</button></div>
        <div class="padded">
          {#if diagnosticsHealthState==='available'&&diagnosticsHealth}
            <HealthObservations samples={diagnosticsHealth.samples} {lang}/>
            <p class="hint">{t('Observation snapshot: ','Gözlem anlık görüntüsü: ')}{diagnosticsHealth.observed_at}. {t('Values are previously observed only; this view starts no probes.','Değerler yalnızca önceden kaydedilmiş gözlemlerdir; bu ekran yeni test başlatmaz.')}</p>
          {:else}
            <p class="hint" role="status">{diagnosticsHealthState==='loading'?t('Loading previously observed health…','Önceden kaydedilmiş sağlık bilgileri yükleniyor…'):t('Unavailable: the authenticated diagnostics-health endpoint is not available. No health values are inferred.','Kullanılamıyor: kimliği doğrulanmış tanılama sağlığı uç noktası kullanılamıyor. Sağlık değerleri tahmin edilmiyor.')}</p>
          {/if}
        </div>
      </section>
      <SupportReportPanel {lang} {online} {demo} available={supportReportAvailable} operatorScope={diagnosticsOperatorScope} transport={supportReportTransport}/>
    {/if}
  </div>
  {#if section === 'composition'||section==='multitrack'||section==='first-run'}
    {#if (section==='composition'&&!CompositionPanel)||(section==='multitrack'&&!MultitrackPanel)}
      <div class="panel padded" role="status">{editorFailed[section]?t('Editor could not be loaded. Retry without changing your project.','Kurgu ekranı yüklenemedi. Projenizi değiştirmeden tekrar deneyin.'):t('Loading the editor…','Kurgu ekranı yükleniyor…')}
        {#if editorFailed[section]}<button class="secondary" disabled={editorLoading[section]} onclick={()=>{if(section==='composition'||section==='multitrack')void loadEditor(section)}}>{t('Retry loading editor','Kurgu ekranını tekrar yükle')}</button>{/if}
      </div>
    {/if}
  {:else if section === 'studio'}
    <div class="page-heading">
      <div><div class="eyebrow">{t('Workspace / Local media', 'Çalışma alanı / Yerel medya')}</div><h1>{t('Editing studio', 'Kurgu stüdyosu')}</h1><p>{t('Import, arrange and export a new video. Original media stays unchanged.', 'Medya içe aktarın, düzenleyin ve yeni bir video oluşturun. Kaynak medya değişmez.')}</p></div>
      <div class="heading-actions"><button class="secondary" disabled={demo || projectBusy} onclick={newProject}>{t('New project', 'Yeni proje')}</button><button class="primary" disabled={demo || projectBusy || saveStatus === 'saving' || !can('projects') || !validName(name) || conflict} title={!can('projects') ? reason('projects') : ''} onclick={() => projectId ? saveNow() : createProject()}>{saveStatus === 'saving' ? t('Saving…', 'Kaydediliyor…') : t('Save project', 'Projeyi kaydet')}</button></div>
    </div>
    <div class="studio-grid">
      <aside class="panel library">
        <div class="panel-head"><h2>{t('Media library', 'Medya kitaplığı')}</h2><span class="subtle">{displayedAssets.length}</span></div>
        <input class="hidden" type="file" bind:this={importInput} accept=".mp4,.mkv,.mov,.webm,.ts,.mp3,.m4a,.wav,.png,.jpg,.jpeg,.webp" onchange={handleImport} />
        <button class="import-button" disabled={!can('local_assets') || importing} title={!can('local_assets') ? reason('local_assets') : ''} onclick={() => importInput?.click()}><span aria-hidden="true">＋</span>{t('Import local media', 'Yerel medya içe aktar')}</button>
        {#if importing}
          <div class="import-progress">{#if adminView.mode==='authenticated'}<progress max="100"></progress><span>{t('Importing…','İçe aktarılıyor…')}</span>{:else}<progress value={importPercent} max="100"></progress><span>{importPercent}%</span>{/if}<button class="quiet" onclick={() => importController?.abort()}>{t('Cancel', 'İptal')}</button></div>
        {/if}
        <details class="direct-download">
          <summary>{t('Direct HTTPS video URL', 'Doğrudan HTTPS video bağlantısı')}</summary>
          <p class="hint">{t('Only a public or authorized direct video file. Kick pages, HLS, signed/query URLs and protected media are unsupported.', 'Yalnızca herkese açık veya izinli doğrudan video dosyası. Kick sayfaları, HLS, imzalı/sorgulu bağlantılar ve korumalı medya desteklenmez.')}</p>
          {#if !can('media_download')}<p class="hint">{reason('media_download')}</p>{/if}
          <label class="field">{t('Video URL', 'Video bağlantısı')}<input type="url" placeholder="https://example.org/video.mp4" bind:value={downloadURL} oninput={() => downloadAuthorized = false} disabled={!can('media_download') || submitting} /></label>
          <label class="field">{t('File name with extension', 'Uzantılı dosya adı')}<input placeholder="video.mp4" bind:value={downloadName} maxlength="180" disabled={!can('media_download') || submitting} /></label>
          <label class="field">{t('Limit MiB/s (0 = unrestricted)', 'Sınır MiB/sn (0 = sınırsız)')}<input type="number" min="0" max="1024" step="0.1" bind:value={downloadRate} disabled={!can('media_download') || submitting} /></label>
          <label class="check-label"><input type="checkbox" bind:checked={downloadAuthorized} disabled={!can('media_download') || submitting} />{t('I am authorized to download this file.', 'Bu dosyayı indirme yetkim var.')}</label>
          <button class="secondary full" disabled={!can('media_download') || submitting || !downloadValid} onclick={requestDownload}>{t('Queue download', 'İndirmeyi kuyruğa al')}</button>
        </details>
        <details class="direct-download hls-download">
          <summary>{t('Finite HLS playlist (.m3u8)', 'Sonlu HLS listesi (.m3u8)')}</summary>
          <p class="hint">{t('Authorized HTTPS only: finite unencrypted MPEG-TS, same-origin segments. No live streams, DRM, signed/query URLs or automatic Kick discovery. The core verifies the playlist and media.', 'Yalnızca izinli HTTPS: sonlu, şifrelenmemiş MPEG-TS ve aynı kaynaklı parçalar. Canlı yayın, DRM, imzalı/sorgulu bağlantı veya otomatik Kick keşfi yok. Liste ve medya çekirdekte doğrulanır.')}</p>
          {#if !can('media_hls_download')}<p class="hint">{reason('media_hls_download')}</p>{/if}
          <label class="field">{t('HLS playlist URL', 'HLS liste bağlantısı')}<input type="url" placeholder="https://example.org/video.m3u8" bind:value={hlsURL} oninput={() => { hlsAuthorized = false; hlsHeight = 0 }} disabled={!can('media_hls_download') || submitting} /></label>
          <label class="field">{t('TS output name', 'TS çıktı adı')}<input placeholder="video.ts" bind:value={hlsName} maxlength="180" disabled={!can('media_hls_download') || submitting} /></label>
          <label class="field">{t('HLS limit MiB/s (0 = unrestricted)', 'HLS sınırı MiB/sn (0 = sınırsız)')}<input type="number" min="0" max="1024" step="0.1" bind:value={hlsRate} disabled={!can('media_hls_download') || submitting} /></label>
          <label class="check-label"><input type="checkbox" bind:checked={hlsAuthorized} disabled={!can('media_hls_download') || submitting} />{t('I am authorized to download this playlist.', 'Bu listeyi indirme yetkim var.')}</label>
          <HLSQualityPicker url={hlsURL} authorized={hlsAuthorized} disabled={!can('media_hls_download') || submitting} {t} bind:height={hlsHeight} />
          <button class="secondary full" disabled={!can('media_hls_download') || submitting || !hlsValid} onclick={requestHLS}>{t('Queue HLS download', 'HLS indirmeyi kuyruğa al')}</button>
        </details>
        {#if !demo && !can('local_assets')}<p class="hint">{reason('local_assets')}</p>{/if}
        <div class="asset-list">
          {#each displayedAssets as asset (asset.id)}
            <div class="asset-row" class:selected={selectedId === asset.id}>
              <button class="asset-select" onclick={() => selectAsset(asset)}><span class="file-icon">{fileKind(asset.name) === 'video' ? '▶' : fileKind(asset.name) === 'image' ? '▧' : '♫'}</span><span><strong>{asset.name}</strong><small>{demo ? t('Sample', 'Örnek') : formatBytes(asset.bytes)}{#if !demo&&asset.role} · {({source:t('Source','Kaynak'),proxy:'Proxy',preview:t('Preview','Önizleme'),render:'Render',review:t('Review','İnceleme'),cover:t('Cover','Kapak')})[asset.role]}{/if}</small></span></button>
              {#if fileKind(asset.name) === 'video'}<button class="icon-button" aria-label={t('Add to timeline', 'Kurguya ekle')} title={t('Add to timeline', 'Kurguya ekle')} disabled={doc.segments.length >= MAX_CLIPS || projectBusy} onclick={() => addToTimeline(asset)}>＋</button>{/if}
            </div>
          {:else}
            <div class="empty compact">{t('No media yet. Import a video to start.', 'Henüz medya yok. Başlamak için bir video içe aktarın.')}</div>
          {/each}
          {#if !demo && assetCursor}<button class="quiet load-more" disabled={!!pageBusy || !online} onclick={() => loadMore('assets')}>{t('Load more', 'Daha fazla yükle')}</button>{/if}
        </div>
        {#if storage && !demo}
          <div class="storage"><div class="row"><span>{t('Free disk', 'Boş disk')}</span><strong>{formatBytes(storage.free_bytes)}</strong></div><div class="meter"><span style:width={Math.min(100, storage.reserve_bytes / Math.max(1, storage.free_bytes) * 100) + '%'}></span></div><small>{t('Reserved', 'Ayrılan')} {formatBytes(storage.reserve_bytes)} · {t('Import max', 'İçe aktarım üst sınırı')} {formatBytes(storage.max_import_bytes)}</small></div>
          <details class="storage" data-testid="media-space-plan">
            <summary>{t('Estimate disk space','Disk alanı hesapla')}</summary>
            <p class="hint">{t('Additional MiB on this media drive. The estimate reserves no space.','Bu medya diskinde gereken ek MiB değerlerini girin. Hesaplama yer ayırmaz.')}</p>
            {#each [t('New download','Yeni indirme'),t('Proxy','Vekil dosya'),t('Export','Çıktı'),t('Temporary files','Geçici dosyalar')] as label,i}
              <label class="field">{label} (MiB)<input type="number" min="0" step="1" bind:value={allocations[i]} /></label>
            {/each}
            <div aria-live="polite">
              {#if estimate}
                <p>{t('Required','Gereken')} · {formatBytes(estimate.required)}</p>
                <p class:warning-text={estimate.remaining<0}>{estimate.remaining<0?t('Shortfall','Eksik alan'):t('Left after reserve','Rezerv sonrası kalan')} · {formatBytes(Math.abs(estimate.remaining))}</p>
                {#if estimate.seconds}<small>{t('Minimum time at direct download limit','Doğrudan indirme sınırında en kısa süre')} · {secondsLabel(estimate.seconds*1000)}</small>{/if}
              {:else}<p>{t('Check the connection and whole MiB values.','Bağlantıyı ve tam sayı MiB değerlerini kontrol edin.')}</p>{/if}
            </div>
          </details>
        {/if}
      </aside>

      <section class="panel preview-panel">
        <div class="panel-head"><h2>{t('Preview', 'Ön izleme')}</h2><span class="subtle ellipsis">{selectedAsset?.name || t('No selection', 'Seçim yok')}</span></div>
        <div class="preview-frame">
          {#if demo}
            <div class="empty preview-placeholder"><span class="preview-symbol">▶</span><strong>{t('Sample preview', 'Örnek ön izleme')}</strong><span>{t('Demo contains no playable video.', 'Demo oynatılabilir video içermez.')}</span><span>{secondsLabel(playhead)}</span></div>
          {:else if selectedAsset && online && nativeMediaReady}
            {#key selectedAsset.id + ':' + previewMediaID + ':' + previewEpoch}
              {#if fileKind(selectedAsset.name) === 'video'}
                <!-- svelte-ignore a11y_media_has_caption -->
                <video bind:this={video} data-asset={selectedAsset.id} data-preview={previewMediaID} data-epoch={previewEpoch} src={api.content(previewMediaID)} controls preload="metadata" onloadedmetadata={onMetadata} ontimeupdate={onVideoTime} onseeking={e => { if (playerMatches(e.currentTarget)) playheadReady = false }} onseeked={onVideoTime} onended={e => { if (playerMatches(e.currentTarget)) finishClip() }} onerror={e => { if (playerMatches(e.currentTarget as HTMLVideoElement)) { previewError = true; playheadReady = false; stopPlayback() } }}></video>
              {:else if fileKind(selectedAsset.name) === 'image'}
                <img src={api.content(selectedAsset.id)} alt={selectedAsset.name} onerror={() => previewError = true} />
              {:else if fileKind(selectedAsset.name) === 'audio'}
                <audio src={api.content(selectedAsset.id)} controls preload="metadata" onerror={() => previewError = true}></audio>
              {:else}<div class="empty">{t('No browser preview for this format.', 'Bu biçim için tarayıcı ön izlemesi yok.')}</div>{/if}
            {/key}
          {:else if selectedAsset && online && !nativeMediaReady}
            <div class="empty" role="status"><p>{t('Authenticated media transport is unavailable.','Kimliği doğrulanmış medya bağlantısı kullanılamıyor.')}</p><button class="secondary" onclick={()=>adminSession.enableMedia()}>{t('Retry preview connection','Ön izleme bağlantısını tekrar dene')}</button></div>
          {:else}
            <div class="empty preview-placeholder"><span class="preview-symbol">▶</span><strong>{t('Select a media file', 'Bir medya dosyası seçin')}</strong><span>{t('Preview streams directly from local storage.', 'Ön izleme doğrudan yerel depolamadan oynatılır.')}</span></div>
          {/if}
        </div>
        {#if previewError}<p class="hint error-text">{t('The browser cannot play this format or codec. FFmpeg analysis and export may still be available.', 'Tarayıcı bu biçimi veya codec’i oynatamıyor. FFmpeg analizi ve çıktısı yine de kullanılabilir olabilir.')}</p>{/if}
        {#if demo && selectedAsset}<label class="field demo-playhead">{t('Sample playhead', 'Örnek oynatma noktası')}<input type="range" min="0" max={durationFor(selectedAsset.id)} step="100" value={playhead} oninput={e => playhead = e.currentTarget.valueAsNumber} /></label>{/if}
        <div class="preview-controls"><div><strong class="timecode">{secondsLabel(playhead)}</strong><small>{selectedAsset ? secondsLabel(durationFor(selectedAsset.id)) : '00:00:00'}</small></div><div class="button-group">
          <button class="secondary" disabled={!selectedAsset || fileKind(selectedAsset.name) !== 'video' || !can('media_probe') || submitting} title={!can('media_probe') ? reason('media_probe') : ''} onclick={() => selectedAsset && submit('media_probe', { asset_id: selectedAsset.id })}>{t('Analyze', 'Analiz et')}</button>
          <button class="secondary" disabled={!selectedAsset || !liveJobScope || !can('verify_media') || submitting} onclick={() => selectedAsset && submit('verify_media', { asset_id:selectedAsset.id, sha256:selectedAsset.sha256, bytes:selectedAsset.bytes })}>{t('Verify SHA-256','SHA-256 doğrula')}</button>
          <button class="secondary" disabled={!selectedAsset || fileKind(selectedAsset.name) !== 'video' || doc.segments.length >= MAX_CLIPS || projectBusy} onclick={() => selectedAsset && addToTimeline(selectedAsset)}>{t('Add clip', 'Klip ekle')}</button>
        </div></div>
        {#if selectedAsset&&!demo&&fileKind(selectedAsset.name)==='video'}
          <div class="padded"><p class="hint">{t('Preview proxy is a separate low-resolution derivative. Full proxies can preview the original timeline without changing export inputs. Long clips produce a bounded preview range only.','Proxy ayrı bir düşük çözünürlüklü önizlemedir. Tam proxy, çıktı kaynaklarını değiştirmeden orijinal zaman çizelgesini oynatabilir. Uzun videolarda yalnızca sınırlı önizleme aralığı üretilir.')}</p>
            <div class="button-group wrap"><label class="field">{t('Proxy height','Proxy yüksekliği')}<select bind:value={proxyHeight}><option value={360}>360p</option><option value={540}>540p</option></select></label>
              <button class="secondary" disabled={!can('media_proxy')||submitting||!proxyRequest(selectedAsset,durationFor(selectedAsset.id),proxyHeight,selectedClip)} onclick={()=>{if(!selectedAsset)return;const p=proxyRequest(selectedAsset,durationFor(selectedAsset.id),proxyHeight,selectedClip);if(p)void submit('media_proxy',p)}}>{t('Create preview proxy','Önizleme proxy oluştur')}</button>
              {#if previewProxy}<button class="secondary" onclick={()=>{stopPlayback();proxyEnabled=!proxyEnabled;resetPreviewPosition()}}>{proxyEnabled?t('Use original preview','Orijinal önizlemeyi kullan'):t('Use full proxy preview','Tam proxy önizlemeyi kullan')}</button>{/if}
            </div>{#if proxyEnabled&&previewProxy}<p class="hint">{t('Proxy playing · export uses original','Proxy oynatılıyor · çıktı orijinali kullanır')} ({previewProxy.height}p)</p>{/if}
            {#if can('proxy_range_plan')&&health?.data_id}
              {#key selectedAsset.id+':'+selectedAsset.sha256+':'+health.data_id+':'+(health.instance_id??'')}
                <ProxyRangePanel {lang} source={selectedAsset} durationMS={durationFor(selectedAsset.id)} dataId={health.data_id} enabled={can('media_proxy')} onQueued={j=>{updateJobs([j]);scheduleRefresh()}}/>
              {/key}
            {/if}
          </div>
        {/if}
        {#if selectedAsset&&!demo&&['video','audio'].includes(fileKind(selectedAsset.name))}
          {#key selectedAsset.id+':'+selectedAsset.sha256+':'+selectedAsset.bytes+':'+(health?.data_id??'')+':'+(health?.instance_id??'')}
            <WaveformPanel {lang} source={selectedAsset} durationMS={durationFor(selectedAsset.id)} dataId={health?.data_id??''} instanceId={health?.instance_id??''} enabled={can(WAVEFORM_KIND)} unavailableReason={reason(WAVEFORM_KIND)} {jobs} onChanged={j=>{updateJobs([j]);scheduleRefresh()}}/>
          {/key}
        {/if}
      </section>

      <aside class="panel project-panel">
        <div class="panel-head"><h2>{t('Project', 'Proje')}</h2><span class="subtle">{projectId && !demo ? `r${revision}` : t('Draft', 'Taslak')}</span></div>
        <label class="field">{t('Project name', 'Proje adı')}<input value={activeProjectTitle} disabled={demo || projectBusy} maxlength="200" oninput={e => updateName(e.currentTarget.value)} /></label>
        {#if !demo}
          <p class="save-state" role="status" class:error-text={saveStatus === 'error' || conflict}>{conflict ? t('Revision conflict — local edits retained', 'Sürüm çakışması — yerel düzenlemeler korunuyor') : saveStatus === 'saving' ? t('Saving revision…', 'Sürüm kaydediliyor…') : saveStatus === 'error' ? t('Save failed — retry manually; autosave paused', 'Kayıt başarısız — elle tekrar deneyin; otomatik kayıt durdu') : dirty || numericDraft ? t('Unsaved changes', 'Kaydedilmemiş değişiklikler') : projectId ? t('Saved', 'Kaydedildi') : t('Create a project to persist edits.', 'Düzenlemeleri saklamak için proje oluşturun.')}</p>
          {#if !validName(name)}<p class="hint">{t('Project name must be 1–200 UTF-8 bytes.', 'Proje adı 1–200 UTF-8 bayt olmalı.')}</p>{/if}
          {#if projectId&&projectDataId}<details><summary>{t('Local recovery drafts','Yerel kurtarma taslakları')}</summary><p class="hint">{recoveryNotice}</p><button class="quiet" disabled={projectBusy} onclick={refreshRecovery}>{t('Inspect drafts','Taslakları incele')}</button>{#each recoveries as candidate (candidate.draft.token)}<div class="button-group wrap"><span>r{candidate.draft.revision} · {candidate.action}</span>{#if candidate.action==='restore'}<button class="secondary" disabled={projectBusy||dirty||!can('projects')} onclick={()=>recoverDraft(candidate,'restore')}>{t('Restore draft','Taslağı kurtar')}</button>{/if}{#if candidate.action!=='identical'}<button class="secondary" disabled={projectBusy||dirty||!can('projects')} onclick={()=>recoverDraft(candidate,'copy')}>{t('Create recovered copy','Kurtarılan kopyayı oluştur')}</button>{/if}<button class="quiet" disabled={projectBusy||dirty} onclick={()=>discardRecovery(candidate)}>{t('Discard local draft','Yerel taslağı sil')}</button></div>{/each}{#if manualRecoverySave}<button class="primary" disabled={projectBusy||!can('projects')} onclick={()=>saveNow()}>{t('Save recovered draft','Kurtarılan taslağı kaydet')}</button>{/if}</details>{/if}
          {#if projectId}<div class="button-group wrap">{#if conflict}<button class="secondary" disabled={projectBusy || !can('projects') || !validName(name)} onclick={() => createProject(true)}>{t('Save copy', 'Kopya kaydet')}</button>{/if}<button class="secondary" disabled={projectBusy || !can('projects') || saveStatus === 'saving'} onclick={() => openProject(projectId, true)}>{t('Reload stored', 'Kayıtlıyı yükle')}</button></div>{/if}
          <div class="section-label">{t('Saved projects', 'Kayıtlı projeler')}</div>
          <div class="project-list">
            {#each projects.filter(p=>!isCompositionProject(p.document)&&!isMultitrackProject(p.document)) as project (project.id)}
              <button class:active={project.id === projectId} disabled={!can('projects') || projectBusy} onclick={() => openProject(project.id)}><strong>{project.name}</strong><small>r{project.revision} · {dateLabel(project.updated_at)}</small></button>
            {:else}<p class="hint">{t('No saved projects.', 'Kayıtlı proje yok.')}</p>{/each}
            {#if projectCursor}<button class="quiet" disabled={!!pageBusy || !online} onclick={() => loadMore('projects')}>{t('Load more', 'Daha fazla yükle')}</button>{/if}
          </div>
        {/if}
        <div class="export-controls">
          <div class="section-label">{t('Export', 'Dışa aktar')}</div>
          <label class="field">{t('Output name', 'Çıktı adı')}<input placeholder={t('Project name by default', 'Varsayılan proje adı')} bind:value={exportName} disabled={demo || projectBusy} maxlength="180" /></label>
          <label class="field">{t('Quality mode', 'Kalite modu')}<select value={doc.export_mode} onchange={e => setExportMode(e.currentTarget.value as ExportMode)} disabled={projectBusy}>
            <option value="auto">{t('Auto — copy or encode', 'Otomatik — kopya veya kodla')}</option><option value="copy">{t('Stream copy', 'Akış kopyalama')}</option><option value="encode">{t('Encode — CPU default', 'Kodla — CPU varsayılan')}</option>
          </select></label>
          <p class="hint">{doc.export_mode === 'copy' ? t('No re-encoding; cuts may land on keyframes. Copy concat requires matching, full inputs.', 'Yeniden kodlama yok; kesimler ana karelere bağlı. Kopya birleştirme uyumlu, tam kaynaklar ister.') : hardwareEncoder ? t('The selected hardware encoder is an explicit candidate. Core reports the encoder actually used and any CPU fallback.', 'Seçilen donanım kodlayıcısı açıkça istenen adaydır. Core gerçekten kullanılan kodlayıcıyı ve varsa CPU yedeklemesini raporlar.') : t('CPU software H.264/AAC is the default when encoding is required. Frame rate is not forced.', 'Kodlama gerektiğinde varsayılan CPU yazılım H.264/AAC kullanılır. Kare hızı zorlanmaz.')}</p>
          {#if doc.export_mode === 'encode'}
            <label class="field">{t('Hardware encoder (optional)', 'Donanım kodlayıcı (isteğe bağlı)')}<select data-testid="hardware-encoder" value={hardwareEncoder} onchange={e => hardwareEncoder = e.currentTarget.value as HardwareEncoder | ''} disabled={projectBusy || submitting}>
              <option value="">{t('CPU software — default', 'CPU yazılım kodlaması — varsayılan')}</option>
              <option value="h264_nvenc">{t('NVIDIA NVENC (Windows / Linux)', 'NVIDIA NVENC (Windows / Linux)')}</option>
              <option value="h264_qsv">{t('Intel Quick Sync (Windows / Linux)', 'Intel Quick Sync (Windows / Linux)')}</option>
              <option value="h264_amf">{t('AMD AMF (Windows)', 'AMD AMF (Windows)')}</option>
              <option value="h264_vaapi">{t('VAAPI (Linux)', 'VAAPI (Linux)')}</option>
            </select></label>
            <p class="hint" data-testid="hardware-encoder-evidence">{hardwareEncoder
              ? t('This explicit candidate has not been checked yet. An eligible export runs a fresh bounded 12-frame sample. An incompatible source, clean unavailable result or ordinary hardware encode failure may use CPU and reports the reason; an unknown probe failure stops the export.', 'Bu açıkça seçilen aday henüz denetlenmedi. Uygun bir çıktı işleminde yeni ve sınırlı 12 karelik örnek testi yapılır. Uyumsuz kaynak, temiz kullanılamıyor sonucu veya olağan donanım kodlama hatası CPU kullanımına geçebilir ve nedeni raporlanır; belirsiz test hatası çıktıyı durdurur.')
              : t('CPU remains the default. Hardware is never selected or probed automatically; choose a specific encoder to request a fresh sample for that export.', 'Varsayılan CPU’dur. Donanım otomatik seçilmez veya test edilmez; belirli bir kodlayıcı seçerek o çıktı için yeni örnek testi isteyebilirsiniz.')}</p>
          {/if}
          {#if exportHasMissing}<p class="hint warning-text">{t('Some source assets are not loaded. Load more media before export.', 'Bazı kaynaklar yüklenmemiş. Çıktıdan önce daha fazla medya yükleyin.')}</p>{/if}
          {#if !can('media_export')}<p class="hint">{reason('media_export')}</p>{/if}
          <button class="primary full" disabled={projectBusy || !can('media_export') || submitting || !exportAllowed(doc) || exportHasMissing} onclick={requestExport}>{submitting ? t('Submitting…', 'Gönderiliyor…') : t('Queue MP4 export', 'MP4 çıktısını kuyruğa al')}</button>
        </div>
      </aside>
    </div>

    <section class="panel timeline-panel">
      <div class="panel-head timeline-heading"><div><h2>{t('Timeline', 'Kurgu zaman çizelgesi')}</h2><small>{doc.segments.length} / {MAX_CLIPS} {t('clips', 'klip')} · {durationUnknown ? '≥ ' : ''}{secondsLabel(totalDuration)}</small></div><div class="button-group wrap">
        <button class="secondary" disabled={!activeHistory.past.length || projectBusy} onclick={() => changeHistory('undo')}>{t('Undo', 'Geri al')}</button><button class="secondary" disabled={!activeHistory.future.length || projectBusy} onclick={() => changeHistory('redo')}>{t('Redo', 'Yinele')}</button>
        <button class="secondary" disabled={!selectedClip || selectedClip.asset_id !== selectedId || !demo && !playheadReady || playhead <= selectedClip.start_ms || (selectedClip.end_ms > 0 && playhead >= selectedClip.end_ms) || projectBusy} onclick={splitAtPlayhead}>{t('Split at playhead', 'Oynatma noktasından böl')}</button>
        <button class="secondary" disabled={projectBusy || !doc.segments.length || demo || !online || exportHasMissing} onclick={() => playClip(doc.segments[0], true)}>{t('Play timeline', 'Kurguyu oynat')}</button>
      </div></div>
      {#if doc.segments.length}
        <div class="track" aria-label={t('Ordered timeline clips', 'Sıralı kurgu klipleri')}>
          {#each doc.segments as clip, index (clip.id)}
            <button class="track-clip" class:chosen={clip.id === activeClipId} style:flex-grow={Math.max(1, ((clip.end_ms || durationFor(clip.asset_id)) - clip.start_ms) / 1000)} onclick={() => playClip(clip)}><span>{String(index + 1).padStart(2, '0')}</span><strong>{assetLabel(clip.asset_id)}</strong><small>{secondsLabel(clip.start_ms)} → {clip.end_ms ? secondsLabel(clip.end_ms) : t('End', 'Son')}</small></button>
          {/each}
        </div>
        <div class="clip-table">
          {#each doc.segments as clip, index (clip.id)}
            <div class="clip-row" class:chosen={clip.id === activeClipId}>
              <span class="clip-number">{String(index + 1).padStart(2, '0')}</span>
              <button class="clip-title" onclick={() => playClip(clip)}><strong>{assetLabel(clip.asset_id)}</strong><small>{t('Preview clip', 'Klibi ön izle')}</small></button>
              <label class="field mini">{t('Start (s)', 'Başlangıç (sn)')}<input type="number" min="0" step="0.001" value={clip.start_ms / 1000} disabled={projectBusy} oninput={e => trackRangeDraft(clip, 'start', e.currentTarget)} onchange={e => setRange(clip, 'start', e.currentTarget)} /></label>
              <label class="field mini">{t('End (s; 0 = EOF)', 'Bitiş (sn; 0 = son)')}<input type="number" min="0" step="0.001" value={clip.end_ms / 1000} disabled={projectBusy} oninput={e => trackRangeDraft(clip, 'end', e.currentTarget)} onchange={e => setRange(clip, 'end', e.currentTarget)} /></label>
              <div class="button-group"><button class="icon-button" disabled={index === 0 || projectBusy} aria-label={t('Move earlier', 'Öne taşı')} onclick={() => moveTimelineClip(clip.id, -1)}>↑</button><button class="icon-button" disabled={index === doc.segments.length - 1 || projectBusy} aria-label={t('Move later', 'Arkaya taşı')} onclick={() => moveTimelineClip(clip.id, 1)}>↓</button><button class="icon-button danger" disabled={projectBusy} aria-label={t('Remove clip', 'Klibi kaldır')} onclick={() => deleteClip(clip.id)}>×</button></div>
            </div>
          {/each}
        </div>
      {:else}<div class="empty timeline-empty">{t('Add media from the library to build your timeline.', 'Zaman çizelgesini oluşturmak için kitaplıktan medya ekleyin.')}</div>{/if}
    </section>
  {:else if section === 'queue'}
    <div class="page-heading"><div><div class="eyebrow">{t('Operations', 'İşlemler')}</div><h1>{t('Task queue', 'İş kuyruğu')}</h1><p>{t('Track work recorded by the local core. No unsupported tasks can be submitted.', 'Yerel çekirdeğin kaydettiği işleri takip edin. Desteklenmeyen işler gönderilemez.')}</p></div><div class="heading-actions"><button class="secondary" disabled={refreshing || demo} onclick={() => refresh()}>{t('Refresh', 'Yenile')}</button><button class="primary" disabled={!can('job_queue') || automationBusy || pauseUncertain} title={!can('job_queue') ? reason('job_queue') : ''} onclick={toggleQueue}>{pauseUncertain ? t('Queue status unknown', 'Kuyruk durumu bilinmiyor') : health?.paused ? t('Resume queue', 'Kuyruğu sürdür') : t('Pause queue', 'Kuyruğu duraklat')}</button></div></div>
    {#if !demo && pauseUncertain}<div class="banner warning" role="status">{t('Queue status is unconfirmed. Refresh to reconcile the last request.', 'Kuyruk durumu doğrulanmadı. Son isteğin sonucunu öğrenmek için yenileyin.')}</div>{:else if !demo && health?.paused}<div class="banner warning">{t('Queue paused. New jobs will wait; running jobs are not forcibly interrupted.', 'Kuyruk duraklatıldı. Yeni işler bekler; çalışan işler zorla durdurulmaz.')}</div>{/if}
    {#if !demo&&!jobsCurrent}<p class="banner warning" role="status">{t('Job list or Core identity is not verified current. Refresh before canceling or resuming existing jobs.','İş listesi veya çekirdek kimliğinin güncelliği doğrulanmadı. Mevcut işleri iptal etmeden veya sürdürmeden önce yenileyin.')}</p>{/if}
    <div class="stat-grid">{#each ['queued','running','succeeded','needs_review'] as state}<div class="panel stat"><span>{statusLabel(state as JobState)}</span><strong>{demo ? '—' : jobs.filter(j => j.state === state).length}</strong><small>{t('Loaded records', 'Yüklenen kayıtlar')}</small></div>{/each}</div>
    <section class="panel"><div class="panel-head"><h2>{t('Jobs', 'İşler')}</h2><span class="subtle">{!demo && eventConnected ? t('Live updates', 'Canlı güncelleme') : t('Refresh updates', 'Yenileyerek güncelle')}</span></div>
      {#if batch.length}
        <div class="padded">
          <button class="secondary" disabled={batchBusy||batchStale||!!canceling.length||!selectionScope} onclick={cancelSelected}>{t('Cancel selected','Seçilenleri iptal et')} ({batch.length}/50)</button>
          <button class="quiet" disabled={batchBusy} onclick={()=>batch=[]}>{t('Clear selection','Seçimi temizle')}</button>
          {#if batchStale}<p role="status">{t('The queue changed. Clear the selection and review the tasks again.','Kuyruk değişti. Seçimi temizleyip işleri yeniden inceleyin.')}</p>{/if}
        </div>
      {/if}
      {#if demo}<div class="empty">{t('No real tasks are shown in demo.', 'Demoda gerçek işler gösterilmez.')}</div>{:else}
        <div class="button-group wrap" data-testid="queue-filters">
          <label class="field">{t('Status','Durum')}<select bind:value={queueState} disabled={batchBusy}>
            <option value="">{t('All states','Tüm durumlar')}</option>
            {#each queueStates as state}<option value={state}>{statusLabel(state)}</option>{/each}
          </select></label>
          <label class="field">{t('Task type','İş türü')}<select bind:value={queueKind} disabled={batchBusy}>
            <option value="">{t('All types','Tüm türler')}</option>
            {#each queueKinds as kind}<option value={kind}>{jobLabel(kind)}</option>{/each}
          </select></label>
          <label class="field">{t('Task ID prefix','İş kimliği başlangıcı')}<input maxlength="32" autocomplete="off" spellcheck="false" bind:value={queuePrefix} disabled={batchBusy} /></label>
          <button class="quiet" disabled={batchBusy} onclick={clearQueueFilters}>{t('Clear filters','Filtreleri temizle')}</button>
          <small aria-live="polite">{t('Matching loaded jobs','Yüklenen işlerde eşleşen')} · {queueRows.length} / {jobs.length}</small>
        </div>
        {#each queueRows as job (job.id)}
          {@const retry=queueRetryEvidence(job)}
          {@const media = job.kind === 'media_probe' ? asMedia(job.result) : null}
          {@const output = ['media_export','chat_overlay','composition_export','multitrack_export','multitrack_preview','multitrack_full_export'].includes(job.kind) && (!(mediaExportAttemptKind(job.kind)||job.kind==='multitrack_full_export')||job.state==='succeeded') ? asExport(job.result) : null}
          {@const unsuccessfulExport = mediaExportNonSuccess(job)}
          {@const failureReceipt = unsuccessfulExport ? parseMediaExportFailure(job) : null}
          {@const proxy = parseProxyResult(job)}
          {@const downloaded = ['media_download','media_hls_download','media_verify_import'].includes(job.kind) ? asDownload(job.result) : null}
          {@const archive = job.kind === 'channel_archive' && job.state === 'succeeded' ? (job.result as {archive?: {path?: string; sha256?: string; bytes?: number}} | null)?.archive : null}
          {@const overlayStats = ['chat_overlay','multitrack_export','multitrack_preview'].includes(job.kind) ? (job.result as {chat?: {rendered?: number; seen?: number; skipped?: number; replaced?: number; text_truncated?: number}; coverage_complete?: boolean} | null) : null}
          <article class="job-row"><div class="job-main">
            {#if selectionScope&&can('job_queue')&&job.state==='queued'&&!job.cancel_requested&&job.kind!==WAVEFORM_KIND}
              {@const picked=batch.some(v=>v.id===job.id)}
              <input type="checkbox" aria-label={t('Select queued task','Kuyruktaki işi seç')+' '+job.id.slice(0,8)} checked={picked} disabled={batchBusy||canceling.includes(job.id)||(!picked&&batch.length>=50)} onchange={event=>selectQueued(job,event.currentTarget.checked)}/>
            {/if}
            <div><strong>{jobLabel(job.kind)}</strong><small>{job.id.slice(0,8)} · {dateLabel(job.created_at)}</small></div><span class="status-pill" data-state={job.state}>{job.cancel_requested && job.state === 'running' ? t('Cancel requested', 'İptal istendi') : statusLabel(job.state)}</span></div>
            <div class="job-progress"><progress value={job.progress} max="100"></progress><span>{job.progress}%</span>{#if cancelEligible(job)}<button class="secondary" disabled={!jobsCurrent||!can('job_queue') || canceling.includes(job.id)} onclick={() => cancelJob(job)}>{t('Cancel', 'İptal')}</button>{/if}{#if resumeEligible(job)}<button class="secondary" disabled={!jobsCurrent||!can(job.kind) || canceling.includes(job.id)} onclick={() => resumeJob(job)}>{job.state === 'needs_review' ? (job.kind === 'youtube_upload' ? t('Resume checkpoint', 'Kontrol noktasından sürdür') : job.kind.startsWith('youtube_') ? t('Read-only reconciliation', 'Salt okunur uzlaştırma') : t('Verify / resume safely', 'Doğrula / güvenle sürdür')) : t('Resume', 'Sürdür')}</button>{/if}</div>
            {#if downloaded && job.kind!=='media_verify_import' && job.state==='succeeded' && downloaded.asset.id===job.id && can('cleanup')}
              <button class="secondary" disabled={!liveJobScope||!jobsCurrent||submitting} onclick={()=>cleanupDownload(downloaded.asset)}>{t('Clean download checkpoints','Geçici indirme dosyalarını temizle')}</button>
            {/if}
            {#if job.kind==='import_chat' && job.result}
              {@const counts=job.result as {inserted:number,duplicates:number,failed_line?:number}}
              <small>{t('Inserted','Eklenen')} · {counts.inserted} / {t('Duplicates','Tekrar')} · {counts.duplicates}{#if counts.failed_line} · {t('Stopped at line','Durduğu satır')} {counts.failed_line}{/if}</small>
            {/if}
            {#if job.kind==='cleanup' && job.state==='succeeded' && job.result}
              {@const cleaned=(job.result as {cleaned?:boolean}).cleaned}
              {#if typeof cleaned==='boolean'}<small>{cleaned?t('Checkpoint files removed. Video retained.','Geçici dosyalar silindi. Video korundu.'):t('No remaining checkpoints.','Geçici indirme dosyası kalmamış.')}</small>{/if}
            {/if}
            {#if job.kind==='verify_media' && job.state==='succeeded' && job.result}
              <small style="overflow-wrap:anywhere">{t('Verified SHA-256','Doğrulanan SHA-256')} · {(job.result as {sha256:string}).sha256}</small>
            {/if}
            {#if job.state === 'queued'}
              {#if editingSchedule === job.id}
                <JobScheduleFields {lang} bind:priority={editPriority} bind:localTime={editTime} bind:valid={editTimeValid} disabled={canceling.includes(job.id)} />
                <button class="secondary" disabled={!can('job_queue') || !editTimeValid || canceling.includes(job.id) || !scheduleScopeCurrent(job)} onclick={() => saveSchedule(job)}>{t('Save schedule', 'Planı kaydet')}</button>
                <button class="quiet" disabled={canceling.includes(job.id)} onclick={() => editingSchedule = ''}>{t('Discard changes', 'Değişiklikleri bırak')}</button>
              {:else}
                <small>{t('Priority', 'Öncelik')} · {priorityLabel(job.priority)}{job.not_before ? ' · ' + t('Earliest start', 'En erken başlangıç') + ' ' + dateLabel(job.not_before) : ''}</small>
                <button class="secondary" disabled={!can('job_queue') || canceling.length > 0 || (job.kind===WAVEFORM_KIND&&(!validWaveformScope(currentScheduleScope())||!validWaveformPayload(job.payload)))} onclick={() => editSchedule(job)}>{t('Edit schedule', 'Planı düzenle')}</button>
              {/if}
            {/if}
            {#if job.channel_id}<p class="hint">{t('Channel', 'Kanal')}: {channels.find(c => c.id === job.channel_id)?.slug ?? job.channel_id}{job.channel_paused ? ' · ' + t('Dispatch paused', 'Gönderim duraklatıldı') : ''}</p>{/if}
            {#if job.channel_id && job.state==='succeeded' && !job.cancel_requested && ['media_download','media_hls_download','media_verify_import'].includes(job.kind) && can('channel_archive')}
              <button class="secondary" disabled={canceling.includes(job.id)} onclick={()=>archiveChannelSource(job)}>{t('Copy to channel archive','Kanal arşivine kopyala')}</button>
            {/if}
            {#if job.dependency_status && job.dependency_status !== 'ready'}<p class="hint warning-text">{job.dependency_status === 'waiting' ? t('Waiting for prerequisites', 'Ön koşullar bekleniyor') : t('Blocked by prerequisite', 'Ön koşul engeli')}</p>{/if}
            {#if ['queued','waiting_space','needs_review'].includes(job.state)&&retry.retry}<p class="hint warning-text">{t('Retry no earlier than', 'En erken tekrar')} {dateLabel(retry.retry)}{#if retry.earliest!==retry.retry&&retry.earliest} · {t('Later operator schedule', 'Daha ileri iş planı')}: {dateLabel(retry.earliest)}{/if}. {t('This is a lower bound, not a promised start. The Core still checks queue, dependencies, space and policy. Editing the schedule does not clear the retry fence.','Bu bir alt sınırdır, başlama sözü değildir. Çekirdek kuyruk, ön koşullar, alan ve politikayı ayrıca kontrol eder. Planı düzenlemek tekrar sınırını kaldırmaz.')}</p>{:else if retry.invalidRetry}<p class="hint warning-text">{t('Retry deadline could not be interpreted. Refresh and inspect the existing job.','Tekrar süresi yorumlanamadı. Mevcut işi yenileyip inceleyin.')}</p>{/if}
            {#if retry.policyWait}<p class="hint warning-text" data-testid="transfer-policy-wait"><strong>{t('Waiting for transfer policy', 'Transfer politikası bekleniyor')}</strong> · {retry.policyWait==='download'?t('Local download accounting is unavailable or policy denies admission.','Yerel indirme muhasebesi kullanılamıyor veya politika işin başlamasına izin vermiyor.'):t('Local YouTube payload accounting is not enabled for this policy.','Bu politika için yerel YouTube veri muhasebesi etkin değil.')} {t('This is a recorded local dispatch reason, not proof of a globally enforced quota. Review Resource settings; do not create a replacement job.','Bu, kaydedilmiş yerel iş başlatma nedenidir; genel kotanın uygulandığının kanıtı değildir. Kaynak ayarlarını inceleyin; yerine yeni iş oluşturmayın.')}</p>{/if}
            {#if retry.remainingError}<p class="hint error-text">{retry.remainingError}</p>{/if}
            {#if archive?.path && typeof archive.path === 'string' && archive.path.startsWith('channel-archives/')}<div class="job-output"><div><strong>{t('Verified archive receipt','Doğrulanmış arşiv makbuzu')}</strong><p class="hint">{archive.path}</p><small>{archive.bytes} B · SHA-256: {archive.sha256}</small></div></div>{/if}
            {#if media}<p class="result">{summarizeMedia(media)}</p><QualityReport {lang} output={media}/>{/if}
            {#if proxy}<div class="job-output"><div><strong>{proxy.asset.name}</strong><p class="hint">{summarizeMedia(proxy.quality.output)} · {t('Preview derivative, not a master','Önizleme türevi, ana kaynak değil')}</p></div><button class="secondary" disabled={!can('local_assets')} onclick={()=>openOutput(proxy)}>{t('Open preview file','Önizleme dosyasını aç')}</button></div><QualityReport {lang} output={proxy.quality.output} quality={proxy.quality} kind={job.kind} sha={proxy.asset.sha256}/>{/if}
            {#if downloaded}<div class="job-output"><div><strong>{downloaded.asset.name}</strong><p class="hint">{summarizeMedia(downloaded.source)} · {job.kind === 'media_verify_import' ? t('Existing imported file verified', 'Mevcut içe alınmış dosya doğrulandı') : t('Downloaded, not re-encoded', 'İndirildi, yeniden kodlanmadı')}</p></div><button class="secondary" disabled={!can('local_assets')} onclick={() => openOutput(downloaded)}>{t('Open media', 'Medyayı aç')}</button></div>{/if}
            {#if videoResult(job)}<p class="result">{t('Returned YouTube video ID', 'Dönen YouTube video kimliği')}: <a class="download-link" href={'https://www.youtube.com/watch?v=' + videoResult(job)} target="_blank" rel="noopener noreferrer">{videoResult(job)}</a></p>{/if}
            {#if unsuccessfulExport}
              <div data-testid="export-attempt" data-state={job.state}>
                <p class="hint warning-text"><strong>{t('No successful export receipt','Başarılı dışa aktarma makbuzu yok')}</strong> · {job.state==='needs_review'?t('A file or staging state may require reconciliation; inspect the job.','Bir dosya veya geçici çıktı uzlaştırma gerektirebilir; işi inceleyin.'):t('No verified output asset is reported for this attempt.','Bu girişim için doğrulanmış çıktı varlığı raporlanmadı.')}</p>
                {#if failureReceipt}
                  <QualityReport {lang} quality={failureReceipt.quality} kind={job.kind} attemptOnly={true}/>
                  {#if failureReceipt.sources?.length}<details><summary>{t('Recorded source identities (not output proof)','Kayıtlı kaynak kimlikleri (çıktı kanıtı değil)')} ({failureReceipt.sources.length})</summary><ul>{#each failureReceipt.sources as source}<li>{source.asset_id} · {formatBytes(source.bytes)} · SHA-256: {source.sha256}</li>{/each}</ul></details>{/if}
                {:else}<p class="hint">{t('No valid structured attempt evidence was returned.','Geçerli yapılandırılmış girişim kanıtı dönmedi.')}</p>{/if}
              </div>
            {/if}
            {#if output}<div class="job-output"><div><strong>{output.asset.name}</strong><p class="hint">{summarizeMedia(output.quality.output)}</p><p class="hint">{output.quality.reencoded ? t('Re-encoded', 'Yeniden kodlandı') : t('Stream copied', 'Akış kopyalandı')}</p></div><button class="secondary" disabled={!can('local_assets')} onclick={() => openOutput(output)}>{t('Open media', 'Medyayı aç')}</button></div>
              <QualityReport {lang} output={output.quality.output} quality={output.quality} kind={job.kind} sha={output.asset.sha256}/>
              {#if output.quality.warnings?.length}<details><summary>{t('Quality warnings', 'Kalite uyarıları')}</summary><ul>{#each output.quality.warnings as warning}<li>{warning}</li>{/each}</ul></details>{/if}
              {#if overlayStats?.chat}<p class="hint warning-text">{t('Chat coverage unverified', 'Sohbet kapsamı doğrulanmadı')} · {t('Rendered', 'İşlenen')} {overlayStats.chat.rendered ?? '—'} / {t('Observed', 'Gözlemlenen')} {overlayStats.chat.seen ?? '—'} · {t('Skipped', 'Atlanan')} {overlayStats.chat.skipped ?? '—'} · {t('Replaced', 'Değiştirilen')} {overlayStats.chat.replaced ?? '—'} · {t('Truncated', 'Kısaltılan')} {overlayStats.chat.text_truncated ?? '—'}</p>{/if}
            {/if}
          </article>
        {:else}<div class="empty">{jobs.length?t('No matching jobs in the loaded records.','Yüklenen kayıtlarda eşleşen iş yok.'):t('The queue is empty.', 'Kuyruk boş.')}</div>{/each}
        {#if jobCursor}<button class="quiet load-more" disabled={!!pageBusy || !online} onclick={() => loadMore('jobs')}>{t('Load more jobs', 'Daha fazla iş yükle')}</button>{/if}
      {/if}
    </section>
  {:else if section === 'remote'}
    <div class="channel-grid"><RemotePanel {lang} {health} {online} {demo}/></div>
  {:else if section === 'chat'}
    <ChatPanel {lang} {online} {demo} {health} {channels} {assets} selectedVideo={previewId} {submitting} moreAssets={!!assetCursor} loadAssets={() => loadMore('assets')} {submit} />
  {:else if section === 'youtube'}
    <YouTubePanel {lang} {online} {demo} {health} {assets} {submitting} moreAssets={!!assetCursor} loadAssets={() => loadMore('assets')} {submit} />
    {#if !demo}<CoverPanel {lang} {assets} allowed={can('local_assets')} {demo} onImported={asset => { assets = newest(mergeItems(assets,[asset])); scheduleRefresh() }} />{/if}
  {:else}
    <div class="page-heading"><div><div class="eyebrow">{t('Integrations', 'Entegrasyonlar')}</div><h1>{t('Channels & capabilities', 'Kanallar ve özellikler')}</h1><p>{t('Register channels locally. Integration availability is reported by the core.', 'Kanalları yerel olarak kaydedin. Entegrasyonların kullanılabilirliğini çekirdek bildirir.')}</p></div></div>
    <div class="channel-grid"><section class="panel"><div class="panel-head"><h2>{t('Kick channels', 'Kick kanalları')}</h2></div>
      <form class="channel-form" onsubmit={e => { e.preventDefault(); void addChannel() }}><label class="field">{t('Channel name or URL', 'Kanal adı veya URL')}<input bind:value={channelSlug} placeholder="channel_name" maxlength="120" disabled={!online || demo || channelBusy} /></label><button class="primary" type="submit" disabled={!online || demo || channelBusy || !channelSlug.trim()}>{t('Add channel', 'Kanal ekle')}</button></form>
      {#if !can('kick_live_tracking')}<p class="hint padded">{reason('kick_live_tracking')}</p>{/if}
      {#if !demo}{#each channels as channel (channel.id)}<div class="channel-row"><span class="file-icon">K</span><div><strong>{channel.slug}</strong><small>{channel.provider_slug && channel.provider_slug !== channel.slug ? channel.provider_slug + ' · ' : ''}{channel.broadcaster_id ?? t('Provider identity unverified', 'Sağlayıcı kimliği doğrulanmadı')}</small><small>{channel.last_checked ? dateLabel(channel.last_checked) : t('Not observed yet', 'Henüz gözlemlenmedi')}</small></div><div class="button-group wrap"><button class="secondary" disabled={!online || channelBusy || channel.enabled === undefined} onclick={() => changeTracking(channel, !channel.enabled, channel.collect_chat ?? false)}>{channel.enabled ? t('Disable tracking', 'Takibi kapat') : t('Enable tracking', 'Takibi aç')}</button><button class="secondary" disabled={!online || channelBusy || channel.collect_chat === undefined} onclick={() => changeTracking(channel, channel.enabled ?? false, !channel.collect_chat)}>{channel.collect_chat ? t('Disable chat', 'Sohbeti kapat') : t('Enable chat', 'Sohbeti aç')}</button><button class="secondary" disabled={!online || channelBusy} onclick={() => inspectChannelQueue(channel.id)}>{t('Channel queue', 'Kanal kuyruğu')}</button></div></div>
        {#if channelQueue?.channel_id === channel.id}<div class="padded"><p class="hint">{channelQueue.paused ? t('Future dispatch paused', 'Yeni iş başlangıçları duraklatıldı') : t('Dispatch enabled', 'İş başlangıçları açık')} · {Object.entries(channelQueue.counts).map(([state,count]) => statusLabel(state as JobState) + ': ' + count).join(' · ')}</p><button class="secondary" disabled={!online || channelBusy} onclick={() => changeChannelQueue(channel.id, !channelQueue?.paused)}>{channelQueue.paused ? t('Resume channel queue', 'Kanal kuyruğunu sürdür') : t('Pause channel queue', 'Kanal kuyruğunu duraklat')}</button></div>{/if}
      {:else}<div class="empty">{t('No registered channels.', 'Kayıtlı kanal yok.')}</div>{/each}{/if}
    </section>
    <section class="panel"><div class="panel-head"><h2>{t('Core capabilities', 'Çekirdek özellikleri')}</h2><span class="subtle">{health?.version || '—'}</span></div>
      {#if health && !demo}
        {#each Object.entries(health.capabilities) as [key, capability]}<div class="cap-row"><div><strong>{capName(key)}</strong>{#if capability.reason}<p class="hint">{capability.reason}</p>{/if}</div><span class="status-pill" data-state={capability.available && online ? 'succeeded' : 'unavailable'}>{capability.available && online ? t('Available', 'Kullanılabilir') : t('Unavailable', 'Kullanılamıyor')}</span></div>{/each}
      {:else}<div class="empty">{t('Connect to the core to verify capabilities.', 'Özellikleri doğrulamak için çekirdeğe bağlanın.')}</div>{/if}
    </section><ResourcePanel {lang} allowed={can('resource_profiles')} plan={resourceView.floor} verified={resourceView.current} conflictingRevision={!!resourceView.conflictingRevision} dataId={health?.data_id} instanceId={health?.instance_id} onReload={scheduleRefresh} onSaved={(value,key) => {
      if(health&&can('resource_profiles')&&key===resourceScope(health.data_id,health.instance_id)){
        resourceView=observeResourceSnapshot(resourceView,key,value,health.data_id)
        health={...health,resources:resourceView.current?resourceView.floor:undefined}
        scheduleRefresh()
        return resourceView.current&&resourceObservation(resourceView.floor,value)==='same'
      }
      scheduleRefresh()
      return false
    }} /><WorkflowPanel {lang} {online} {demo} {health} {channels} {assets} refreshKey={workflowRefreshEpoch+':'+jobs.map(j=>j.id+':'+j.state+':'+j.updated_at).join(',')} onChanged={scheduleRefresh}/><KickSubscriptionPanel {lang} {channels} enabled={can('kick_subscription_management')}/><InventoryPanel {lang} enabled={can('local_assets')}/></div>
  {/if}
</main>{/if}
<footer><span>VOD Automation Studio{#if !authHidden} · {health?.version || '0.3.2-dev'} · {demo ? 'DEMO' : health?.mode || t('Local', 'Yerel')}{/if}</span><span>{t('Local-first · Original media preserved', 'Yerel odaklı · Kaynak medya korunur')}</span></footer>
