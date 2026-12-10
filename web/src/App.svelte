<script lang="ts">
  import { onMount, tick } from 'svelte'
  import { api, ApiError, importAsset, importFilename, mergeItems } from './api'
  import type { Asset, Channel, Health, Job, JobState, MediaInfo, ExportResult, Project, Storage } from './api'
  import { blank, historyFor, edit, undo, redo, addClip, updateRange, splitClip, moveClip, exportPayload, exportAllowed, parseDocument, newID, MAX_CLIPS, timelineSignature as signature, validProjectName as validName, timelineCopyName, acknowledgeTimelineSave, shouldAutosaveTimeline, retainTimelineSelection, acceptJobUpdate, cancelEligible, resumeEligible } from './timeline'
  import type { Clip, EditDocument, ExportMode, History } from './timeline'
  import ChatPanel from './ChatPanel.svelte'
  import YouTubePanel from './YouTubePanel.svelte'
  import CoverPanel from './CoverPanel.svelte'
  import ResourcePanel from './ResourcePanel.svelte'
  import CompositionPanel from './CompositionPanel.svelte'
  import WorkflowPanel from './WorkflowPanel.svelte'
  import RemotePanel from './RemotePanel.svelte'
  import JobScheduleFields from './JobScheduleFields.svelte'
  import { localInput, scheduledInstant } from './job-schedule'
  import { isCompositionProject } from './composition'
  import { validHLS } from './extra-jobs'

  let lang = $state<'tr' | 'en'>('tr')
  const t = (en: string, tr: string) => lang === 'tr' ? tr : en
  function setLang(value: 'tr' | 'en') {
    lang = value
    document.documentElement.lang = value
    try { localStorage.setItem('studio-language', value) } catch { /* optional preference */ }
  }

  let section = $state<'studio' | 'queue' | 'channels' | 'chat' | 'youtube' | 'composition' | 'remote'>('studio')
  let health = $state<Health | null>(null)
  let storage = $state<Storage | null>(null)
  let assets = $state<Asset[]>([])
  let projects = $state<Project[]>([])
  let jobs = $state<Job[]>([])
  let channels = $state<Channel[]>([])
  let online = $state(false)
  let connecting = $state(true)
  let eventConnected = $state(false)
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
    if (refreshing) { refreshAgain = true; return }
    refreshing = true
    try {
      const epoch = pauseEpoch
      const nextHealth = await api.health()
      if (!alive) return
      if (epoch === pauseEpoch && !automationBusy) {
        health = nextHealth
        pauseUncertain = false
      } else {
        health = { ...nextHealth, paused: health?.paused ?? nextHealth.paused }
      }
      online = health.status === 'ok'
      connectionWarning = ''
      const queueOrder = ++jobRequestOrder
      const results = await Promise.allSettled([api.storage(), api.assets(), api.projects(), api.jobs(), api.channels()] as const)
      if (!alive) return
      const [disk, media, docs, queue, savedChannels] = results
      if (disk.status === 'fulfilled') storage = disk.value
      if (media.status === 'fulfilled') {
        assets = newest(mergeItems(assets, media.value.items ?? []))
        if (!assetPaged) assetCursor = media.value.next_cursor
      }
      if (docs.status === 'fulfilled') {
        updateProjects(docs.value.items ?? [])
        if (!projectPaged) projectCursor = docs.value.next_cursor
      }
      if (queue.status === 'fulfilled') {
        updateJobs(queue.value.items ?? [], queueOrder)
        if (!jobPaged) jobCursor = queue.value.next_cursor
      }
      if (savedChannels.status === 'fulfilled') channels = savedChannels.value.items ?? []
      if (results.some(r => r.status === 'rejected')) {
        connectionWarning = t('Some lists could not be refreshed; visible records may be stale.', 'Bazı listeler yenilenemedi; görünen kayıtlar güncel olmayabilir.')
      }
    } catch {
      online = false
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
        const order = ++jobRequestOrder
        const page = await api.jobs(jobCursor)
        updateJobs(page.items ?? [], order); jobCursor = page.next_cursor; jobPaged = true
      } else if (kind === 'projects' && projectCursor) {
        const page = await api.projects(projectCursor)
        updateProjects(page.items ?? []); projectCursor = page.next_cursor; projectPaged = true
      }
    } catch (err) { tell(message(err), true) }
    finally { pageBusy = '' }
  }

  let demo = $state(false)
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
  const can = (key: string) => !demo && online && health?.capabilities[key]?.available === true
  const reason = (key: string) => demo ? t('Disabled in demo.', 'Demoda devre dışı.') :
    !online ? t('Core is offline.', 'Çekirdek çevrimdışı.') :
    health?.capabilities[key]?.reason || t('Capability unavailable.', 'Özellik kullanılamıyor.')
  const capName = (key: string) => ({
    local_assets: t('Local media', 'Yerel medya'), projects: t('Projects', 'Projeler'),
    job_queue: t('Task queue', 'İş kuyruğu'), media_probe: t('Media analysis', 'Medya analizi'),
    media_download: t('Direct HTTPS download', 'Doğrudan HTTPS indirme'),
    media_hls_download: t('Finite HLS download', 'Sonlu HLS indirme'),
    chat_overlay: t('Chat overlay', 'Sohbet bindirme'),
    media_export: t('Media export', 'Medya çıktısı'), kick_live_tracking: t('Kick live tracking', 'Kick canlı yayın takibi'),
    kick_vod_download: t('Kick VOD download', 'Kick VOD indirme'), chat_archive: t('Chat archive', 'Sohbet arşivi'),
    chat_import: t('Manual chat import', 'Elle sohbet içe aktarma'), chat_export: t('Chat export', 'Sohbet dışa aktarma'),
    historical_chat: t('Historical chat', 'Geçmiş sohbet'), youtube_upload: t('YouTube upload', 'YouTube yükleme'),
    youtube_metadata: t('YouTube metadata', 'YouTube video bilgileri'), youtube_thumbnail: t('YouTube thumbnail', 'YouTube kapak görseli'),
    advanced_render: t('Advanced editing', 'Gelişmiş kurgu'), remote_roles: t('Remote access', 'Uzaktan erişim'),
    resource_profiles: t('Resource profiles', 'Kaynak profilleri'), vod_workflows:t('Completed VOD workflows','Tamamlanan VOD zincirleri'), composition_export:t('Layered composition','Katmanlı kompozisyon'),
    composition_multiclip: t('Sequential composition clips', 'Sıralı kompozisyon klipleri')
  } as Record<string, string>)[key] || key

  let history = $state<History>(historyFor(blank()))
  const activeHistory = $derived(demo ? demoHistory : history)
  const doc = $derived(activeHistory.present)
  let projectId = $state('')
  let revision = $state(0)
  let name = $state('Yeni proje')
  let exportName = $state('')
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
  // Track the actual signature, not just the dirty boolean, so successive
  // edits debounce correctly. A failed save requires an explicit retry.
  $effect(() => {
    const pending = draftSignature !== savedSignature
    if (shouldAutosaveTimeline({ projectId, dirty: pending, valid: validName(name), available: can('projects'), busy: projectBusy || saveStatus === 'saving', conflict, failed: saveStatus === 'error', pendingInput: numericDraft })) {
      saveTimer = setTimeout(() => { saveTimer = undefined; if (!projectBusy && !numericDraft && saveStatus !== 'error') void saveNow(true) }, 650)
      return clearSaveTimer
    }
  })
  async function saveNow(automatic = false): Promise<boolean> {
    clearSaveTimer()
    if (savePromise) return savePromise
    if (automatic && (projectBusy || numericDraft || saveStatus === 'error')) return false
    if (!automatic && !flushRangeDraft()) return false
    // A timed-out PUT may have committed. Even if the user undoes back
    // to the prior signature, an explicit retry must reconcile the revision.
    if (!dirty && saveStatus !== 'error') return true
    if (!projectId || !can('projects') || conflict || !validName(name)) return false
    const perform = async (): Promise<boolean> => {
      saveStatus = 'saving'
      try {
        const id = projectId, expected = revision
        const snapshot = $state.snapshot(history.present), submittedName = name
        const result = await api.saveProject(id, submittedName.trim(), snapshot, expected)
        if (!alive || projectId !== id || revision !== expected) return false
        if (result.id !== id || result.revision <= expected) throw new Error(t('Unexpected project revision.', 'Beklenmeyen proje sürümü.'))
        const ack = acknowledgeTimelineSave(name, submittedName, result.name, snapshot)
        revision = result.revision
        name = ack.name; savedSignature = ack.signature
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
      const snapshot = $state.snapshot(history.present), submittedName = name
      const copyName = copy ? timelineCopyName(name, t(' (copy)', ' (kopya)')) : name.trim()
      const p = await api.createProject(copyName, snapshot)
      if (!alive) return
      const ack = acknowledgeTimelineSave(name, submittedName, p.name, snapshot)
      projectId = p.id; revision = p.revision; name = ack.name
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
    if (projectId && !conflict && await saveNow()) return true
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
      const p = await api.project(id)
      if (!alive) return
      if (p.id !== id || p.revision < (projects.find(project => project.id === id)?.revision ?? 0)) {
        throw new Error(t('A newer project revision is already known. Reload again; local edits are retained.', 'Daha yeni bir proje sürümü biliniyor. Tekrar yükleyin; yerel düzenlemeler korundu.'))
      }
      const parsed = parseDocument(p.document)
      stopPlayback()
      history = historyFor(parsed)
      projectId = p.id; revision = p.revision; name = p.name; exportName = ''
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
      history = historyFor(blank()); projectId = ''; revision = 0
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
    if (demo) demoHistory = next
    else history = next
    activeClipId = retainTimelineSelection(next.present, activeClipId)
  }
  function toggleDemo() {
    if (importing || submitting || projectBusy || saveStatus === 'saving' || automationBusy || channelBusy || canceling.length || !flushRangeDraft()) return
    stopPlayback()
    demo = !demo
    section = 'studio'
    activeClipId = ''; resetPreviewPosition()
    if (demo) demoPreviewId = demoAssets[0].id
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
  }
  function selectAsset(asset: Asset) {
    if (!flushRangeDraft()) return
    stopPlayback()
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
    if (!projectBusy && flushRangeDraft()) commit({ ...doc, export_mode: mode })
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
    previewId = clip.asset_id; resetPreviewPosition()
    const token = ++playbackToken
    playback = { clipId: clip.id, assetId: clip.asset_id, start: clip.start_ms, end: clip.end_ms, chain, seekPending: true, token }
    await tick()
    if (playback?.token === token) applySeek()
  }
  function playerMatches(player: HTMLVideoElement | undefined): player is HTMLVideoElement {
    return !!player && player === video && player.dataset.asset === selectedId && player.dataset.epoch === String(previewEpoch) && section === 'studio' && online && !demo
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
    if (Number.isFinite(player.duration) && player.duration > 0) {
      knownDurations[selectedId] = Math.round(player.duration * 1000)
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
  $effect(() => { if (section !== 'studio' || !online || demo) { stopPlayback(); if (!demo) playheadReady = false } })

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
  let nextPriority = $state(0)
  let nextTime = $state('')
  let nextTimeValid = $state(true)
  let editingSchedule = $state('')
  let editPriority = $state(0)
  let editTime = $state('')
  let editTimeValid = $state(true)
  let originalTime = $state<string | undefined>()
  let originalPriority = $state(0)
  const priorityLabel = (v: number) => v === 1 ? t('High', 'Yüksek') : v === -1 ? t('Low', 'Düşük') : t('Normal', 'Normal')
  function scheduleError(err: unknown) {
    return err instanceof RangeError ? t('Choose a valid local date and time.', 'Geçerli bir yerel tarih ve saat seçin.') : message(err)
  }
  function editSchedule(job: Job) {
    editingSchedule = job.id
    editPriority = job.priority
    originalPriority = job.priority
    originalTime = job.not_before ?? undefined
    editTime = localInput(originalTime)
    editTimeValid = true
  }
  async function saveSchedule(job: Job) {
    if (!can('job_queue') || !editTimeValid || job.state !== 'queued' || canceling.includes(job.id)) return
    canceling = [...canceling, job.id]
    try {
      updateJobs([await api.setJobSchedule(job.id, { priority: editPriority, not_before: scheduledInstant(editTime, originalTime) }, { priority: originalPriority, not_before: originalTime })])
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
  async function submit(kind: 'media_probe' | 'media_export' | 'media_download' | 'media_hls_download' | 'chat_overlay' | 'youtube_upload' | 'youtube_metadata' | 'youtube_thumbnail' | 'composition_export' | 'youtube_playlist_add', payload: unknown) {
    if (submitting || !can(kind)) return
    if (!nextTimeValid) { tell(t('Complete or clear the earliest start time.', 'Başlangıç saatini tamamlayın veya temizleyin.'), true); return }
    submitting = true
    const key = JSON.stringify({ kind, payload })
    const idem = pendingKeys.get(key) || newID()
    pendingKeys.set(key, idem)
    try {
      const job = await api.createJob(kind, idem, payload, { priority: nextPriority, not_before: scheduledInstant(nextTime) })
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
    await submit('media_export', exportPayload(doc, label))
  }
  const exportHasMissing = $derived(doc.segments.some(clip => !displayedAssets.some(a => a.id === clip.asset_id)))
  let downloadURL = $state('')
  let downloadName = $state('')
  let downloadRate = $state<number | undefined>(0)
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
  const hlsValid = $derived(validHLS(hlsURL, hlsName, hlsRate ?? 0, hlsAuthorized))
  async function requestHLS() {
    if (!can('media_hls_download') || submitting || !hlsValid) return
    if (!confirm(t('Queue this authorized finite HLS playlist?', 'Bu izinli sonlu HLS listesi kuyruğa alınsın mı?'))) return
    const rate = Math.round((hlsRate ?? 0) * 1024 * 1024)
    await submit('media_hls_download', { url: hlsURL.trim(), name: hlsName.trim(), ...(rate ? { bytes_per_second: rate } : {}) })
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
    if (!can('job_queue') || canceling.includes(job.id) || !current || !cancelEligible(current)) return
    canceling = [...canceling, job.id]
    try { updateJobs([await api.cancelJob(job.id)]) }
    catch (err) { tell(message(err), true) } finally { canceling = canceling.filter(id => id !== job.id); scheduleRefresh() }
  }
  async function resumeJob(job: Job) {
    const current = jobs.find(j => j.id === job.id)
    if (!can(job.kind) || canceling.includes(job.id) || !current || current.state !== job.state || current.attempts !== job.attempts || !resumeEligible(current)) return
    if (job.kind === 'youtube_upload') {
      const question = job.state === 'waiting_space'
        ? t('Retry only if Core can prove the upload had not begun or has a valid checkpoint?', 'Çekirdek yüklemenin başlamadığını veya geçerli kontrol noktası bulunduğunu doğrulayabilirse sürdürmek ister misiniz?')
        : t('Resume the existing upload checkpoint? An ambiguous upload cannot start a new session.', 'Mevcut yükleme kontrol noktasından devam edilsin mi? Belirsiz bir yükleme yeni oturum başlatamaz.')
      if (!confirm(question)) return
    } else if (job.state === 'needs_review' && ['media_download','media_hls_download'].includes(job.kind)) {
      if (!confirm(t('Verify the completed local file? This will not start another download.', 'Tamamlanmış yerel dosya doğrulansın mı? Yeni indirme başlatılmaz.'))) return
    }
    canceling = [...canceling, job.id]
    try { updateJobs([await api.resumeJob(job.id)]) }
    catch (err) { tell(err instanceof ApiError && err.status === 409 ? t('Resume/reconciliation was refused because the safe state could not be verified. No new attempt was started.', 'Güvenli durum doğrulanamadığı için sürdürme/kurtarma reddedildi. Yeni deneme başlatılmadı.') : message(err), true) } finally { canceling = canceling.filter(id => id !== job.id); scheduleRefresh() }
  }
  const jobLabel = (kind: string) => ({
    media_probe: t('Analyze media', 'Medya analizi'), media_export: t('Export video', 'Video çıktısı'),
    media_download: t('Direct media download', 'Doğrudan medya indirme'),
    media_hls_download: t('Finite HLS download', 'Sonlu HLS indirme'),
    chat_overlay: t('Chat overlay', 'Sohbet bindirme'),
    composition_export: t('Layered composition', 'Katmanlı kompozisyon'),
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
    assets = newest(mergeItems(assets, [result.asset]))
    navigate('studio'); if (section === 'studio') selectAsset(result.asset)
    scheduleRefresh()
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
    }
  })

  let channelSlug = $state('')
  let channelBusy = $state(false)
  async function addChannel() {
    if (!online || demo || channelBusy) return
    const slug = channelSlug.trim().toLowerCase().replace(/^https?:\/\/(www\.)?kick\.com\//, '').replace(/\/$/, '')
    if (!/^[a-z0-9_][a-z0-9_-]{0,79}$/.test(slug)) { tell(t('Enter a valid Kick channel name.', 'Geçerli bir Kick kanal adı girin.'), true); return }
    channelBusy = true
    try { const channel = await api.addChannel(slug); channels = mergeItems(channels, [channel]).sort((a,b) => a.slug.localeCompare(b.slug)); channelSlug = ''; tell(t('Channel registered. Live tracking is subject to capability availability.', 'Kanal kaydedildi. Canlı takip, özelliğin kullanılabilirliğine bağlıdır.')) }
    catch (err) { tell(message(err), true) } finally { channelBusy = false }
  }

  onMount(() => {
    alive = true
    try { const pref = localStorage.getItem('studio-language'); if (pref === 'en' || pref === 'tr') setLang(pref) } catch { /* preference unavailable */ }
    name = t('Untitled project', 'Yeni proje')
    savedSignature = signature(name, history.present)
    void refresh()
    let events: EventSource | undefined
    try {
      events = api.events()
      events.onopen = () => { eventConnected = true; scheduleRefresh() }
      events.onerror = () => { eventConnected = false; scheduleRefresh() }
      for (const event of ['job', 'automation', 'refresh']) {
        events.addEventListener(event, evt => {
          if (event === 'job') {
            try {
              const data = JSON.parse((evt as MessageEvent).data) as { id?: string }
              if (data.id) {
                const order = ++jobRequestOrder
                void api.job(data.id).then(job => { if (alive) updateJobs([job], order) }).catch(() => {})
              }
            } catch { /* refresh remains authoritative */ }
          }
          scheduleRefresh()
        })
      }
    } catch { /* polling below remains available */ }
    // SSE is a notification channel, not a durable replay log.
    const poll = setInterval(() => scheduleRefresh(), 20_000)
    const beforeUnload = (e: BeforeUnloadEvent) => {
      if (dirty || numericDraft && !demo || saveStatus === 'saving' || saveStatus === 'error' && projectId || projectBusy || importing) { e.preventDefault(); e.returnValue = '' }
    }
    window.addEventListener('beforeunload', beforeUnload)
    return () => {
      alive = false; events?.close(); clearInterval(poll)
      if (refreshTimer) clearTimeout(refreshTimer)
      if (saveTimer) clearTimeout(saveTimer)
      importController?.abort()
      window.removeEventListener('beforeunload', beforeUnload)
    }
  })
</script>

<svelte:head><title>VOD Automation Studio</title></svelte:head>

<header class="topbar">
  <div class="brand"><span class="brand-icon" aria-hidden="true">▶</span><div><strong>VOD Studio</strong><small>Automation Studio</small></div></div>
  <nav aria-label={t('Main navigation', 'Ana gezinme')}>
    <button class:active={section === 'studio'} onclick={() => navigate('studio')}>{t('Studio', 'Stüdyo')}</button>
    <button class:active={section === 'composition'} onclick={() => navigate('composition')}>{t('Layers', 'Katmanlar')}</button>
    <button class:active={section === 'queue'} onclick={() => navigate('queue')}>{t('Queue', 'Kuyruk')} {#if !demo}<span class="count">{jobs.filter(j => j.state === 'queued' || j.state === 'running').length}</span>{/if}</button>
    <button class:active={section === 'channels'} onclick={() => navigate('channels')}>{t('Channels', 'Kanallar')}</button>
    <button class:active={section === 'chat'} onclick={() => navigate('chat')}>{t('Chat', 'Sohbet')}</button>
    <button class:active={section === 'youtube'} onclick={() => navigate('youtube')}>YouTube</button>
    <button class:active={section === 'remote'} onclick={() => navigate('remote')}>{t('Devices & backup','Cihazlar ve yedek')}</button>
  </nav>
  <div class="top-actions">
    <span class="connection" class:online={online && !demo}><span></span>{demo ? t('Demo', 'Demo') : connecting ? t('Connecting', 'Bağlanıyor') : online ? t('Core online', 'Çekirdek bağlı') : t('Offline', 'Çevrimdışı')}</span>
    <button class="quiet" disabled={importing || submitting || projectBusy || saveStatus === 'saving' || automationBusy || channelBusy || canceling.length > 0} onclick={toggleDemo}>{demo ? t('Exit demo', 'Demodan çık') : t('Demo', 'Demo')}</button>
    <div class="lang" aria-label={t('Language', 'Dil')}><button class:active={lang === 'tr'} onclick={() => setLang('tr')}>TR</button><button class:active={lang === 'en'} onclick={() => setLang('en')}>EN</button></div>
  </div>
</header>

<main>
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

  <div hidden={section!=='composition'}><CompositionPanel {lang} active={section==='composition'} {online} {demo} {health} {assets} {projects} {submitting} {submit} onSaved={p=>updateProjects([p])}/></div>
  {#if section === 'composition'}
    <!-- Composition stays mounted above to preserve unsaved layer edits. -->
    <div hidden aria-hidden="true"></div>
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
          <div class="import-progress"><progress value={importPercent} max="100"></progress><span>{importPercent}%</span><button class="quiet" onclick={() => importController?.abort()}>{t('Cancel', 'İptal')}</button></div>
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
          <label class="field">{t('HLS playlist URL', 'HLS liste bağlantısı')}<input type="url" placeholder="https://example.org/video.m3u8" bind:value={hlsURL} oninput={() => hlsAuthorized = false} disabled={!can('media_hls_download') || submitting} /></label>
          <label class="field">{t('TS output name', 'TS çıktı adı')}<input placeholder="video.ts" bind:value={hlsName} maxlength="180" disabled={!can('media_hls_download') || submitting} /></label>
          <label class="field">{t('HLS limit MiB/s (0 = unrestricted)', 'HLS sınırı MiB/sn (0 = sınırsız)')}<input type="number" min="0" max="1024" step="0.1" bind:value={hlsRate} disabled={!can('media_hls_download') || submitting} /></label>
          <label class="check-label"><input type="checkbox" bind:checked={hlsAuthorized} disabled={!can('media_hls_download') || submitting} />{t('I am authorized to download this playlist.', 'Bu listeyi indirme yetkim var.')}</label>
          <button class="secondary full" disabled={!can('media_hls_download') || submitting || !hlsValid} onclick={requestHLS}>{t('Queue HLS download', 'HLS indirmeyi kuyruğa al')}</button>
        </details>
        {#if !demo && !can('local_assets')}<p class="hint">{reason('local_assets')}</p>{/if}
        <div class="asset-list">
          {#each displayedAssets as asset (asset.id)}
            <div class="asset-row" class:selected={selectedId === asset.id}>
              <button class="asset-select" onclick={() => selectAsset(asset)}><span class="file-icon">{fileKind(asset.name) === 'video' ? '▶' : fileKind(asset.name) === 'image' ? '▧' : '♫'}</span><span><strong>{asset.name}</strong><small>{demo ? t('Sample', 'Örnek') : formatBytes(asset.bytes)}</small></span></button>
              {#if fileKind(asset.name) === 'video'}<button class="icon-button" aria-label={t('Add to timeline', 'Kurguya ekle')} title={t('Add to timeline', 'Kurguya ekle')} disabled={doc.segments.length >= MAX_CLIPS || projectBusy} onclick={() => addToTimeline(asset)}>＋</button>{/if}
            </div>
          {:else}
            <div class="empty compact">{t('No media yet. Import a video to start.', 'Henüz medya yok. Başlamak için bir video içe aktarın.')}</div>
          {/each}
          {#if !demo && assetCursor}<button class="quiet load-more" disabled={!!pageBusy || !online} onclick={() => loadMore('assets')}>{t('Load more', 'Daha fazla yükle')}</button>{/if}
        </div>
        {#if storage && !demo}
          <div class="storage"><div class="row"><span>{t('Free disk', 'Boş disk')}</span><strong>{formatBytes(storage.free_bytes)}</strong></div><div class="meter"><span style:width={Math.min(100, storage.reserve_bytes / Math.max(1, storage.free_bytes) * 100) + '%'}></span></div><small>{t('Reserved', 'Ayrılan')} {formatBytes(storage.reserve_bytes)} · {t('Import max', 'İçe aktarım üst sınırı')} {formatBytes(storage.max_import_bytes)}</small></div>
        {/if}
      </aside>

      <section class="panel preview-panel">
        <div class="panel-head"><h2>{t('Preview', 'Ön izleme')}</h2><span class="subtle ellipsis">{selectedAsset?.name || t('No selection', 'Seçim yok')}</span></div>
        <div class="preview-frame">
          {#if demo}
            <div class="empty preview-placeholder"><span class="preview-symbol">▶</span><strong>{t('Sample preview', 'Örnek ön izleme')}</strong><span>{t('Demo contains no playable video.', 'Demo oynatılabilir video içermez.')}</span><span>{secondsLabel(playhead)}</span></div>
          {:else if selectedAsset && online}
            {#key selectedAsset.id + ':' + previewEpoch}
              {#if fileKind(selectedAsset.name) === 'video'}
                <!-- svelte-ignore a11y_media_has_caption -->
                <video bind:this={video} data-asset={selectedAsset.id} data-epoch={previewEpoch} src={api.content(selectedAsset.id)} controls preload="metadata" onloadedmetadata={onMetadata} ontimeupdate={onVideoTime} onseeking={e => { if (playerMatches(e.currentTarget)) playheadReady = false }} onseeked={onVideoTime} onended={e => { if (playerMatches(e.currentTarget)) finishClip() }} onerror={e => { if (playerMatches(e.currentTarget as HTMLVideoElement)) { previewError = true; playheadReady = false; stopPlayback() } }}></video>
              {:else if fileKind(selectedAsset.name) === 'image'}
                <img src={api.content(selectedAsset.id)} alt={selectedAsset.name} onerror={() => previewError = true} />
              {:else if fileKind(selectedAsset.name) === 'audio'}
                <audio src={api.content(selectedAsset.id)} controls preload="metadata" onerror={() => previewError = true}></audio>
              {:else}<div class="empty">{t('No browser preview for this format.', 'Bu biçim için tarayıcı ön izlemesi yok.')}</div>{/if}
            {/key}
          {:else}
            <div class="empty preview-placeholder"><span class="preview-symbol">▶</span><strong>{t('Select a media file', 'Bir medya dosyası seçin')}</strong><span>{t('Preview streams directly from local storage.', 'Ön izleme doğrudan yerel depolamadan oynatılır.')}</span></div>
          {/if}
        </div>
        {#if previewError}<p class="hint error-text">{t('The browser cannot play this format or codec. FFmpeg analysis and export may still be available.', 'Tarayıcı bu biçimi veya codec’i oynatamıyor. FFmpeg analizi ve çıktısı yine de kullanılabilir olabilir.')}</p>{/if}
        {#if demo && selectedAsset}<label class="field demo-playhead">{t('Sample playhead', 'Örnek oynatma noktası')}<input type="range" min="0" max={durationFor(selectedAsset.id)} step="100" value={playhead} oninput={e => playhead = e.currentTarget.valueAsNumber} /></label>{/if}
        <div class="preview-controls"><div><strong class="timecode">{secondsLabel(playhead)}</strong><small>{selectedAsset ? secondsLabel(durationFor(selectedAsset.id)) : '00:00:00'}</small></div><div class="button-group">
          <button class="secondary" disabled={!selectedAsset || fileKind(selectedAsset.name) !== 'video' || !can('media_probe') || submitting} title={!can('media_probe') ? reason('media_probe') : ''} onclick={() => selectedAsset && submit('media_probe', { asset_id: selectedAsset.id })}>{t('Analyze', 'Analiz et')}</button>
          <button class="secondary" disabled={!selectedAsset || fileKind(selectedAsset.name) !== 'video' || doc.segments.length >= MAX_CLIPS || projectBusy} onclick={() => selectedAsset && addToTimeline(selectedAsset)}>{t('Add clip', 'Klip ekle')}</button>
        </div></div>
      </section>

      <aside class="panel project-panel">
        <div class="panel-head"><h2>{t('Project', 'Proje')}</h2><span class="subtle">{projectId && !demo ? `r${revision}` : t('Draft', 'Taslak')}</span></div>
        <label class="field">{t('Project name', 'Proje adı')}<input value={activeProjectTitle} disabled={demo || projectBusy} maxlength="200" oninput={e => updateName(e.currentTarget.value)} /></label>
        {#if !demo}
          <p class="save-state" role="status" class:error-text={saveStatus === 'error' || conflict}>{conflict ? t('Revision conflict — local edits retained', 'Sürüm çakışması — yerel düzenlemeler korunuyor') : saveStatus === 'saving' ? t('Saving revision…', 'Sürüm kaydediliyor…') : saveStatus === 'error' ? t('Save failed — retry manually; autosave paused', 'Kayıt başarısız — elle tekrar deneyin; otomatik kayıt durdu') : dirty || numericDraft ? t('Unsaved changes', 'Kaydedilmemiş değişiklikler') : projectId ? t('Saved', 'Kaydedildi') : t('Create a project to persist edits.', 'Düzenlemeleri saklamak için proje oluşturun.')}</p>
          {#if !validName(name)}<p class="hint">{t('Project name must be 1–200 UTF-8 bytes.', 'Proje adı 1–200 UTF-8 bayt olmalı.')}</p>{/if}
          {#if projectId}<div class="button-group wrap">{#if conflict}<button class="secondary" disabled={projectBusy || !can('projects') || !validName(name)} onclick={() => createProject(true)}>{t('Save copy', 'Kopya kaydet')}</button>{/if}<button class="secondary" disabled={projectBusy || !can('projects') || saveStatus === 'saving'} onclick={() => openProject(projectId, true)}>{t('Reload stored', 'Kayıtlıyı yükle')}</button></div>{/if}
          <div class="section-label">{t('Saved projects', 'Kayıtlı projeler')}</div>
          <div class="project-list">
            {#each projects.filter(p=>!isCompositionProject(p.document)) as project (project.id)}
              <button class:active={project.id === projectId} disabled={!can('projects') || projectBusy} onclick={() => openProject(project.id)}><strong>{project.name}</strong><small>r{project.revision} · {dateLabel(project.updated_at)}</small></button>
            {:else}<p class="hint">{t('No saved projects.', 'Kayıtlı proje yok.')}</p>{/each}
            {#if projectCursor}<button class="quiet" disabled={!!pageBusy || !online} onclick={() => loadMore('projects')}>{t('Load more', 'Daha fazla yükle')}</button>{/if}
          </div>
        {/if}
        <div class="export-controls">
          <div class="section-label">{t('Export', 'Dışa aktar')}</div>
          <label class="field">{t('Output name', 'Çıktı adı')}<input placeholder={t('Project name by default', 'Varsayılan proje adı')} bind:value={exportName} disabled={demo || projectBusy} maxlength="180" /></label>
          <label class="field">{t('Quality mode', 'Kalite modu')}<select value={doc.export_mode} onchange={e => setExportMode(e.currentTarget.value as ExportMode)} disabled={projectBusy}>
            <option value="auto">{t('Auto — copy or encode', 'Otomatik — kopya veya kodla')}</option><option value="copy">{t('Stream copy', 'Akış kopyalama')}</option><option value="encode">{t('Software encode', 'Yazılımsal kodlama')}</option>
          </select></label>
          <p class="hint">{doc.export_mode === 'copy' ? t('No re-encoding; cuts may land on keyframes. Copy concat requires matching, full inputs.', 'Yeniden kodlama yok; kesimler ana karelere bağlı. Kopya birleştirme uyumlu, tam kaynaklar ister.') : t('Edits use software H.264/AAC when encoding is required. Frame rate is not forced.', 'Gerekli olduğunda kurgu yazılımsal H.264/AAC kullanır. Kare hızı zorlanmaz.')}</p>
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
    <div class="stat-grid">{#each ['queued','running','succeeded','needs_review'] as state}<div class="panel stat"><span>{statusLabel(state as JobState)}</span><strong>{demo ? '—' : jobs.filter(j => j.state === state).length}</strong><small>{t('Loaded records', 'Yüklenen kayıtlar')}</small></div>{/each}</div>
    <section class="panel"><div class="panel-head"><h2>{t('Jobs', 'İşler')}</h2><span class="subtle">{!demo && eventConnected ? t('Live updates', 'Canlı güncelleme') : t('Refresh updates', 'Yenileyerek güncelle')}</span></div>
      {#if demo}<div class="empty">{t('No real tasks are shown in demo.', 'Demoda gerçek işler gösterilmez.')}</div>{:else}
        {#each jobs as job (job.id)}
          {@const media = job.kind === 'media_probe' ? asMedia(job.result) : null}
          {@const output = ['media_export','chat_overlay','composition_export'].includes(job.kind) ? asExport(job.result) : null}
          {@const downloaded = ['media_download','media_hls_download'].includes(job.kind) ? asDownload(job.result) : null}
          {@const overlayStats = job.kind === 'chat_overlay' ? (job.result as {chat?: {rendered?: number; seen?: number; skipped?: number; replaced?: number; text_truncated?: number}; coverage_complete?: boolean} | null) : null}
          <article class="job-row"><div class="job-main"><div><strong>{jobLabel(job.kind)}</strong><small>{job.id.slice(0,8)} · {dateLabel(job.created_at)}</small></div><span class="status-pill" data-state={job.state}>{job.cancel_requested && job.state === 'running' ? t('Cancel requested', 'İptal istendi') : statusLabel(job.state)}</span></div>
            <div class="job-progress"><progress value={job.progress} max="100"></progress><span>{job.progress}%</span>{#if cancelEligible(job)}<button class="secondary" disabled={!can('job_queue') || canceling.includes(job.id)} onclick={() => cancelJob(job)}>{t('Cancel', 'İptal')}</button>{/if}{#if resumeEligible(job)}<button class="secondary" disabled={!can(job.kind) || canceling.includes(job.id)} onclick={() => resumeJob(job)}>{job.state === 'needs_review' ? (job.kind === 'youtube_upload' ? t('Resume checkpoint', 'Kontrol noktasından sürdür') : t('Verify local file', 'Yerel dosyayı doğrula')) : t('Resume', 'Sürdür')}</button>{/if}</div>
            {#if job.state === 'queued'}
              {#if editingSchedule === job.id}
                <JobScheduleFields {lang} bind:priority={editPriority} bind:localTime={editTime} bind:valid={editTimeValid} disabled={canceling.includes(job.id)} />
                <button class="secondary" disabled={!can('job_queue') || !editTimeValid || canceling.includes(job.id)} onclick={() => saveSchedule(job)}>{t('Save schedule', 'Planı kaydet')}</button>
                <button class="quiet" disabled={canceling.includes(job.id)} onclick={() => editingSchedule = ''}>{t('Discard changes', 'Değişiklikleri bırak')}</button>
              {:else}
                <small>{t('Priority', 'Öncelik')} · {priorityLabel(job.priority)}{job.not_before ? ' · ' + t('Earliest start', 'En erken başlangıç') + ' ' + dateLabel(job.not_before) : ''}</small>
                <button class="secondary" disabled={!can('job_queue') || canceling.length > 0} onclick={() => editSchedule(job)}>{t('Edit schedule', 'Planı düzenle')}</button>
              {/if}
            {/if}
            {#if job.error}<p class="hint error-text">{job.error}</p>{/if}
            {#if media}<p class="result">{summarizeMedia(media)}</p>{/if}
            {#if downloaded}<div class="job-output"><div><strong>{downloaded.asset.name}</strong><p class="hint">{summarizeMedia(downloaded.source)} · {t('Downloaded, not re-encoded', 'İndirildi, yeniden kodlanmadı')}</p></div><button class="secondary" disabled={!can('local_assets')} onclick={() => openOutput(downloaded)}>{t('Open media', 'Medyayı aç')}</button></div>{/if}
            {#if videoResult(job)}<p class="result">{t('Returned YouTube video ID', 'Dönen YouTube video kimliği')}: <a class="download-link" href={'https://www.youtube.com/watch?v=' + videoResult(job)} target="_blank" rel="noopener noreferrer">{videoResult(job)}</a></p>{/if}
            {#if output}<div class="job-output"><div><strong>{output.asset.name}</strong><p class="hint">{summarizeMedia(output.quality.output)}</p><p class="hint">{output.quality.reencoded ? t('Re-encoded', 'Yeniden kodlandı') : t('Stream copied', 'Akış kopyalandı')}</p></div><button class="secondary" disabled={!can('local_assets')} onclick={() => openOutput(output)}>{t('Open media', 'Medyayı aç')}</button></div>
              {#if output.quality.warnings?.length}<details><summary>{t('Quality warnings', 'Kalite uyarıları')}</summary><ul>{#each output.quality.warnings as warning}<li>{warning}</li>{/each}</ul></details>{/if}
              {#if overlayStats?.chat}<p class="hint warning-text">{t('Chat coverage unverified', 'Sohbet kapsamı doğrulanmadı')} · {t('Rendered', 'İşlenen')} {overlayStats.chat.rendered ?? '—'} / {t('Observed', 'Gözlemlenen')} {overlayStats.chat.seen ?? '—'} · {t('Skipped', 'Atlanan')} {overlayStats.chat.skipped ?? '—'} · {t('Replaced', 'Değiştirilen')} {overlayStats.chat.replaced ?? '—'} · {t('Truncated', 'Kısaltılan')} {overlayStats.chat.text_truncated ?? '—'}</p>{/if}
            {/if}
          </article>
        {:else}<div class="empty">{t('The queue is empty.', 'Kuyruk boş.')}</div>{/each}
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
      {#if !demo}{#each channels as channel (channel.id)}<div class="channel-row"><span class="file-icon">K</span><div><strong>{channel.slug}</strong><small>{channel.platform} · {dateLabel(channel.created_at)}</small></div><span class="subtle">{t('Registered', 'Kayıtlı')}</span></div>{:else}<div class="empty">{t('No registered channels.', 'Kayıtlı kanal yok.')}</div>{/each}{/if}
    </section>
    <section class="panel"><div class="panel-head"><h2>{t('Core capabilities', 'Çekirdek özellikleri')}</h2><span class="subtle">{health?.version || '—'}</span></div>
      {#if health && !demo}
        {#each Object.entries(health.capabilities) as [key, capability]}<div class="cap-row"><div><strong>{capName(key)}</strong>{#if capability.reason}<p class="hint">{capability.reason}</p>{/if}</div><span class="status-pill" data-state={capability.available && online ? 'succeeded' : 'unavailable'}>{capability.available && online ? t('Available', 'Kullanılabilir') : t('Unavailable', 'Kullanılamıyor')}</span></div>{/each}
      {:else}<div class="empty">{t('Connect to the core to verify capabilities.', 'Özellikleri doğrulamak için çekirdeğe bağlanın.')}</div>{/if}
    </section><ResourcePanel {lang} allowed={can('resource_profiles')} plan={health?.resources} onSaved={value => {if(health) health={...health,resources:value};scheduleRefresh()}} /><WorkflowPanel {lang} {online} {demo} {health} {channels} {assets} refreshKey={jobs.map(j=>j.id+':'+j.state).join(',')} onChanged={scheduleRefresh}/></div>
  {/if}
</main>
<footer><span>VOD Automation Studio · {health?.version || '0.3.2-dev'} · {demo ? 'DEMO' : health?.mode || t('Local', 'Yerel')}</span><span>{t('Local-first · Original media preserved', 'Yerel odaklı · Kaynak medya korunur')}</span></footer>
