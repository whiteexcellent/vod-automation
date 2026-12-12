<script lang="ts">
  import { onMount, untrack } from 'svelte'
  import { api, ApiError, importFilename } from './api'
  import {adminFetch,adminSession} from './admin-session.ts'
  import type { Asset } from './api'
  import {
    blankCoverTemplate, parseCoverTemplate, serializeCoverTemplate, validateFrameTime, coverRect, logoRect,
    boundedImageDimensions, inspectCoverImage, readCoverImage, coverRenderKey, MAX_COVER_IMAGE_BYTES,
    COVER_WIDTH, COVER_HEIGHT, COVER_LIMIT, COVER_TEMPLATE_LIMIT, MAX_FRAME_SECONDS,
    appendCoverLayer, moveCoverLayer, coverLayers, coverLayerAssetIds, drawCoverText, drawCoverLayers, MAX_COVER_LAYERS,
    canMoveCoverLayer, duplicateCoverLayer, nudgeCoverLayer, validCoverLayer, captureCoverEditor,
    startCoverHistory, recordCoverHistory, undoCoverHistory, redoCoverHistory, fillCoverHeadings
  } from './cover-template'
  import type { CoverTemplate, CoverLayer, CoverAssetIdentity, CoverEditorHistory } from './cover-template'
  import { COVER_PERSISTENCE, CoverAPIError, coverAPI, coverDraftMatches, coverDraftMatchesEditor, coverManifest, coverMediaURL, importLegacyCover,
    prepareCoverCreate, prepareCoverExport, sameCoverScope, scopeFromHealth, validCoverName, validateCoverDraft,
    validateCoverPublication, CoverPortableAssetError, readCoverTemplateImport, serializePortableCover } from './cover-persistence'
  import type { CoverDraft, CoverDraftWrite, CoverInput, CoverScope, CoverPublication } from './cover-persistence'
  let { lang, assets, allowed, demo, onImported }: { lang: 'tr' | 'en'; assets: Asset[]; allowed: boolean; demo: boolean; onImported: (asset: Asset) => void } = $props()
  const t = (en: string, tr: string) => lang === 'tr' ? tr : en
  let admin=$state(adminSession.view())
  let previousAdminGeneration=adminSession.view().generation
  const authorized=$derived(admin.mode==='legacy'||admin.mode==='authenticated')
  const mediaReady=$derived(admin.mode==='legacy'||admin.mode==='authenticated'&&admin.mediaReady)
  const localAsset = (a: Asset) => a.role !== 'review' && /^[a-f0-9]{32}$/.test(a.id) && /^[a-f0-9]{64}$/.test(a.sha256) && Number.isSafeInteger(a.bytes) && a.bytes > 0
  const backgrounds = $derived(demo || !allowed ? [] : assets.filter(a => localAsset(a) && /\.(png|jpe?g|webp)$/i.test(a.name) && a.bytes <= MAX_COVER_IMAGE_BYTES))
  const videos = $derived(demo || !allowed ? [] : assets.filter(a => localAsset(a) && /\.(mp4|webm|mov|mkv|ts)$/i.test(a.name)))
  let settings = $state<CoverTemplate>(blankCoverTemplate())
  let layerLocks = $state<boolean[]>([])
  let history = $state.raw<CoverEditorHistory>(startCoverHistory(captureCoverEditor(blankCoverTemplate(), [])))
  let panel: HTMLElement | undefined = $state()
  let safeArea = $state(false)
  let channelText=$state(''), sourceText=$state(''), dateText=$state('')
  function fillHeadings(){
    if(busy)return
    const next=fillCoverHeadings(settings,{channel:channelText,source:sourceText,date:dateText})
    if(!next){
      error=t('Check the placeholders, values and title lengths. No text was changed.','Değişkenleri, değerleri ve başlık uzunluklarını kontrol edin. Metin değişmedi.')
      return
    }
    settings=next
    error=''
    changed()
  }
  const editorSnapshot = $derived.by(() => {
    try { return captureCoverEditor(settings, layerLocks) } catch { return null }
  })
  const canUndo = $derived(!editorSnapshot || history.past.length > 0)
  const canRedo = $derived(!!editorSnapshot && history.future.length > 0)
  // Record valid editing states after bindings and structural changes settle.
  // Incomplete number fields can be corrected or undone without storing invalid templates.
  $effect(() => {
    const snapshot = editorSnapshot
    if (snapshot) untrack(() => { history = recordCoverHistory(history, snapshot) })
  })
  const imageID = $derived(settings.source.kind === 'image' ? settings.source.assetId : '')
  const videoID = $derived(settings.source.kind === 'video' ? settings.source.assetId : '')
  let frameDuration = $state(0)
  let canvas: HTMLCanvasElement | undefined = $state()
  let blob = $state<Blob | null>(null)
  let url = $state('')
  let busy = $state(false)
  let persistence = $state<'unknown' | 'ready' | 'legacy' | 'unavailable'>('unknown')
  let scope = $state.raw<CoverScope | null>(null)
  let scopeConflict = $state(false)
  let persistenceError = $state('')
  let storedDraft = $state.raw<CoverDraft | null>(null)
  let drafts = $state.raw<CoverDraft[]>([])
  let draftCursor = $state('')
  let draftName = $state('cover')
  let pendingCreate: CoverDraftWrite | null = null
  let lastPublication = $state.raw<CoverPublication | null>(null)
  let renderedInputs = $state.raw<CoverInput[]>([])
  const draftSaved = $derived(coverDraftMatchesEditor(storedDraft,draftName,editorSnapshot))
  const saveAllowed = $derived(authorized && !!scope && !scopeConflict && (persistence === 'legacy' || persistence === 'ready' && validCoverName(draftName)))
  let renderedKey = $state('')
  let renderingKey = $state('')
  const currentKey = $derived(renderKey())
  const dirty = $derived(!currentKey || currentKey !== renderedKey)
  let error = $state('')
  let notice = $state('')
  let controller: AbortController | undefined
  let alive = true
  const limit = COVER_LIMIT
  const templateDownloads = new Map<string, ReturnType<typeof setTimeout>>()
  function changed() { notice = '' }
  function restoreHistory(direction: 'undo' | 'redo') {
    if (busy) return
    const snapshot = editorSnapshot
    if (!snapshot && direction === 'redo') return
    if (snapshot) {
      const current = recordCoverHistory(history, snapshot)
      const next = direction === 'undo' ? undoCoverHistory(current) : redoCoverHistory(current)
      if (next === current) return
      history = next
    }
    const restored = parseCoverTemplate(history.present.template)
    if (restored.source.kind !== settings.source.kind || restored.source.assetId !== settings.source.assetId) frameDuration = 0
    settings = restored
    layerLocks = [...history.present.locks]
    error = ''; changed()
  }
  function historyShortcut(event: KeyboardEvent) {
    if (busy || !(event.target instanceof HTMLElement) || !panel?.contains(event.target) ||
        event.target.closest('input, textarea, select, [contenteditable]') || event.altKey || !(event.ctrlKey || event.metaKey)) return
    const key = event.key.toLowerCase()
    if (key === 'z') { event.preventDefault(); restoreHistory(event.shiftKey ? 'redo' : 'undo') }
    else if (key === 'y' && !event.shiftKey) { event.preventDefault(); restoreHistory('redo') }
  }
  function addLayer(kind: CoverLayer['kind']) {
    if (busy || coverLayers(settings).length >= MAX_COVER_LAYERS) return
    if (kind === 'text') {
      settings = appendCoverLayer(settings, { kind, style: { text: t('New text', 'Yeni yazı'), color: '#ffffff', size: 44, bold: true, x: 50, y: 75 }, opacity: 100, rotation: 0 })
    } else {
      if (!backgrounds[0]) return
      settings = appendCoverLayer(settings, { kind, assetId: backgrounds[0].id, x: 50, y: 50, width: kind === 'logo' ? 18 : 35, opacity: 100, rotation: 0 })
    }
    layerLocks = [...layerLocks, false]
    changed()
  }
  function moveLayer(from: number, to: number) {
    if (busy || settings.version !== 2 || !canMoveCoverLayer(layerLocks, from, to)) return
    settings.layers = moveCoverLayer(settings.layers, from, to)
    changed()
  }
  function removeLayer(index: number) {
    if (busy || settings.version !== 2 || layerLocks[index] !== false) return
    settings.layers = settings.layers.filter((_, i) => i !== index)
    layerLocks = layerLocks.filter((_, i) => i !== index)
    changed()
  }
  function duplicateLayer(index: number) {
    if (busy || settings.version !== 2 || !validCoverLayer(settings.layers[index]) || settings.layers.length >= MAX_COVER_LAYERS) return
    settings = duplicateCoverLayer(settings, index)
    layerLocks = [...layerLocks.slice(0, index + 1), false, ...layerLocks.slice(index + 1)]
    changed()
  }
  function setLayerLock(index: number, event: Event) {
    if (busy || index < 0 || index >= layerLocks.length) return
    layerLocks[index] = (event.currentTarget as HTMLInputElement).checked
  }
  function nudgeLayer(index: number, dx: number, dy: number) {
    if (busy || settings.version !== 2 || layerLocks[index] !== false || !validCoverLayer(settings.layers[index])) return
    const layer = settings.layers[index]
    const moved = nudgeCoverLayer(layer, dx, dy)
    if (layer.kind === 'text' && moved.kind === 'text') {
      layer.style.x = moved.style.x; layer.style.y = moved.style.y
    } else if (layer.kind !== 'text' && moved.kind !== 'text') {
      layer.x = moved.x; layer.y = moved.y
    }
    changed()
  }
  const directions = [
    { key: 'ArrowLeft', symbol: '←', en: 'Move left', tr: 'Sola taşı', dx: -1, dy: 0 },
    { key: 'ArrowUp', symbol: '↑', en: 'Move up', tr: 'Yukarı taşı', dx: 0, dy: -1 },
    { key: 'ArrowDown', symbol: '↓', en: 'Move down', tr: 'Aşağı taşı', dx: 0, dy: 1 },
    { key: 'ArrowRight', symbol: '→', en: 'Move right', tr: 'Sağa taşı', dx: 1, dy: 0 }
  ]
  function nudgeShortcut(index: number, event: KeyboardEvent) {
    if (event.ctrlKey || event.metaKey || event.altKey) return
    const direction = directions.find(d => d.key === event.key)
    if (!direction) return
    event.preventDefault()
    const step = event.shiftKey ? 5 : 1
    nudgeLayer(index, direction.dx * step, direction.dy * step)
  }
  function setSource(kind: 'image' | 'video', event: Event) {
    const id = (event.currentTarget as HTMLSelectElement).value
    settings.source = { kind: id ? kind : 'solid', assetId: id, seconds: 0 }
    frameDuration = 0
    changed()
  }
  function available(id: string, list: Asset[]) {
    return !demo && list.some(a => a.id === id)
  }
  function missingAssets(template: CoverTemplate) {
    return (template.source.kind === 'image' && !available(template.source.assetId, backgrounds)) ||
      (template.source.kind === 'video' && !available(template.source.assetId, videos)) ||
      (!!template.logo.assetId && !available(template.logo.assetId, backgrounds)) ||
      coverLayerAssetIds(template).some(id => !available(id, backgrounds))
  }
  function coverInputs(template: CoverTemplate) {
    const find = (id: string, list: Asset[]): CoverAssetIdentity | undefined => {
      const asset = list.find(a => a.id === id)
      return asset && { id: asset.id, sha256: asset.sha256, bytes: asset.bytes }
    }
    const source = find(template.source.assetId, template.source.kind === 'image' ? backgrounds : videos)
    const logo = find(template.logo.assetId, backgrounds)
    const layers = coverLayerAssetIds(template).map(id => {
      const asset = find(id, backgrounds)
      if (!asset) throw new Error(t('Image asset unavailable', 'Görsel dosyası kullanılamıyor'))
      return asset
    })
    return { source, logo, layers }
  }
  function renderKey() {
    try {
      if (missingAssets(settings)) return ''
      const { source, logo, layers } = coverInputs(settings)
      return scopedRenderKey(settings, source, logo, layers)
    } catch { return '' }
  }
  function scopedRenderKey(template: CoverTemplate, source?: CoverAssetIdentity, logo?: CoverAssetIdentity, layers: CoverAssetIdentity[] = []) {
    return JSON.stringify([coverRenderKey(template,lang,source,logo,layers),persistence,scope?.dataId ?? '',scope?.instanceId ?? '',admin.generation,authorized,template.source.kind==='video'?mediaReady:true])
  }
  function inputURL(asset: CoverAssetIdentity) {
    return persistence === 'ready' && scope ? coverMediaURL(scope,asset) : api.content(asset.id)
  }
  $effect(() => {
    if (renderingKey && currentKey !== renderingKey) controller?.abort()
  })
  // A previous authenticated canvas may contain private media. Preserve the
  // editable design but retire the rendered pixels and object URLs on logout.
  $effect(()=>{const generation=admin.generation;if(generation===previousAdminGeneration)return;previousAdminGeneration=generation;untrack(()=>{
    controller?.abort();if(url)URL.revokeObjectURL(url);url='';blob=null;renderedKey='';renderedInputs=[];lastPublication=null;frameDuration=0
    canvas?.getContext('2d')?.clearRect(0,0,COVER_WIDTH,COVER_HEIGHT)
    for(const [download,timer] of templateDownloads){clearTimeout(timer);URL.revokeObjectURL(download)}templateDownloads.clear()
  })})
  // Register listeners before assigning src/currentTime. Every path removes
  // the listeners, deadline and abort hook; a detached media element never plays.
  function waitForMedia(target: EventTarget, events: string[], ready: (event?: Event) => boolean, start: () => void, signal: AbortSignal, label: string, ms = 10000): Promise<void> {
    return new Promise((resolve, reject) => {
      let timer: ReturnType<typeof setTimeout> | undefined
      let settled = false
      const finish = (err?: unknown) => {
        if (settled) return
        settled = true
        if (timer !== undefined) clearTimeout(timer)
        for (const event of events) target.removeEventListener(event, check)
        target.removeEventListener('error', fail)
        signal.removeEventListener('abort', abort)
        if (err === undefined) resolve(); else reject(err)
      }
      const check = (event?: Event) => { try { if (ready(event)) finish() } catch (err) { finish(err) } }
      const fail = () => finish(new Error(label + ': ' + t('Unable to decode local media', 'Yerel medya çözülemedi')))
      const abort = () => finish(new DOMException('Canceled', 'AbortError'))
      for (const event of events) target.addEventListener(event, check)
      target.addEventListener('error', fail)
      signal.addEventListener('abort', abort, { once: true })
      timer = setTimeout(() => finish(new Error(label + ': ' + t('Timed out', 'Zaman aşımı'))), ms)
      if (signal.aborted) { abort(); return }
      try { start(); check() } catch (err) { finish(err) }
    })
  }
  async function withImage(asset: CoverAssetIdentity | undefined, signal: AbortSignal, draw: (image: HTMLImageElement) => void) {
    if (!asset || !authorized) throw new Error(t('Image asset or admin session unavailable', 'Görsel dosyası veya yönetici oturumu kullanılamıyor'))
    const image = new Image()
    let objectURL = ''
    try {
      const downloadSignal = AbortSignal.any([signal, AbortSignal.timeout(10000)])
      const headers=scope?{'X-VOD-Data-ID':scope.dataId,'X-VOD-Instance-ID':scope.instanceId}:undefined
      const response = await adminFetch(inputURL(asset), { headers,credentials: 'same-origin', cache: 'no-store', redirect: 'error', signal: downloadSignal })
      const bytes = await readCoverImage(response, asset.bytes, downloadSignal)
      const header = inspectCoverImage(bytes)
      // Verify the actual bytes against the registered local asset before decode.
      if (!globalThis.crypto?.subtle) throw new Error(t('Secure image verification is unavailable', 'Güvenli görsel doğrulaması kullanılamıyor'))
      const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', bytes))
      if (Array.from(digest, b => b.toString(16).padStart(2, '0')).join('') !== asset.sha256) throw new Error(t('Image asset has changed', 'Görsel dosyası değişmiş'))
      signal.throwIfAborted()
      objectURL = URL.createObjectURL(new Blob([bytes], { type: header.mime }))
      await waitForMedia(image, ['load'], () => image.complete && image.naturalWidth > 0, () => { image.src = objectURL }, signal, t('Image', 'Görsel'))
      signal.throwIfAborted()
      if (!boundedImageDimensions(image.naturalWidth, image.naturalHeight)) throw new Error(t('Image resolution exceeds the cover limit', 'Görsel çözünürlüğü kapak sınırını aşıyor'))
      draw(image)
    } finally { image.removeAttribute('src'); if (objectURL) URL.revokeObjectURL(objectURL) }
  }
  async function withVideoFrame(asset: CoverAssetIdentity | undefined, seconds: number, signal: AbortSignal, draw: (video: HTMLVideoElement) => void) {
    if (!asset || !available(asset.id, videos) || !mediaReady) throw new Error(t('Video asset or media session unavailable', 'Video dosyası veya medya oturumu kullanılamıyor'))
    const id = asset.id
    const video = document.createElement('video')
    video.preload = 'metadata'; video.muted = true; video.playsInline = true
    try {
      await waitForMedia(video, ['loadedmetadata'], () => video.readyState >= 1, () => { if(!mediaReady)throw new Error('Media session unavailable');video.src = inputURL(asset) }, signal, t('Video metadata', 'Video bilgisi'))
      signal.throwIfAborted()
      if (!video.videoWidth || !video.videoHeight || video.videoWidth > 4096 || video.videoHeight > 4096 || video.videoWidth * video.videoHeight > 4096 * 2160) {
        throw new Error(t('Video frame resolution exceeds the cover limit or has no video track', 'Video çözünürlüğü kapak sınırını aşıyor veya video izi yok'))
      }
      if (alive && !signal.aborted && currentKey === renderingKey && videoID === id) frameDuration = Number.isFinite(video.duration) ? video.duration : 0
      const at = validateFrameTime(seconds, video.duration)
      // A nearby initial frame is not proof of the requested frame. If the
      // timestamp changes, wait for seeked as well as decoded current data.
      let seekConfirmed = Math.abs(video.currentTime - at) < .000001
      const frameReady = (event?: Event) => {
        if (video.error) throw new Error(t('Unable to decode local video', 'Yerel video çözülemedi'))
        if (event?.type === 'seeked') seekConfirmed = true
        return seekConfirmed && !video.seeking && video.readyState >= 2 && Math.abs(video.currentTime - at) < .05
      }
      if (!frameReady()) {
        await waitForMedia(video, ['seeked', 'loadeddata', 'canplay'], frameReady,
          () => { video.currentTime = at }, signal, t('Video frame', 'Video karesi'), 12000)
      }
      signal.throwIfAborted()
      if(!mediaReady)throw new Error('Media session unavailable')
      draw(video)
    } finally {
      video.pause()
      video.removeAttribute('src')
      video.load()
    }
  }
  function drawBackground(ctx: CanvasRenderingContext2D, media: CanvasImageSource, width: number, height: number) {
    const r = coverRect(width, height)
    ctx.drawImage(media, r.x, r.y, r.width, r.height)
  }
  function toBlob(canvas: HTMLCanvasElement, type: string, signal: AbortSignal, quality?: number): Promise<Blob> {
    return new Promise((resolve, reject) => {
      let settled = false
      const finish = (result: Blob | null, err?: unknown) => {
        if (settled) return
        settled = true; clearTimeout(timer); signal.removeEventListener('abort', abort)
        if (result) resolve(result); else reject(err || new Error('Canvas export failed'))
      }
      const abort = () => finish(null, new DOMException('Canceled', 'AbortError'))
      const timer = setTimeout(() => finish(null, new Error('Canvas export timed out')), 10000)
      signal.addEventListener('abort', abort, { once: true })
      if (signal.aborted) { abort(); return }
      try { canvas.toBlob(b => finish(b), type, quality) } catch (err) { finish(null, err) }
    })
  }
  async function render() {
    if (!canvas || busy) return
    const abort = new AbortController(); controller = abort
    const signal = AbortSignal.any([abort.signal, AbortSignal.timeout(60000)])
    const key = currentKey
    busy = true; renderedKey = ''; renderingKey = key; error = ''; notice = ''
    try {
      const current = parseCoverTemplate(serializeCoverTemplate(settings))
      if (missingAssets(current)) throw new Error(t('Referenced local assets are unavailable. Choose replacements.', 'Başvurulan yerel dosyalar kullanılamıyor. Yeni dosyalar seçin.'))
      const inputs = coverInputs(current)
      if (scopedRenderKey(current, inputs.source, inputs.logo, inputs.layers) !== key) throw new Error(t('Invalid cover values', 'Geçersiz kapak değerleri'))
      const manifest = coverManifest(current,lang,inputs.source,inputs.logo,inputs.layers)
      const staging = document.createElement('canvas'); staging.width = COVER_WIDTH; staging.height = COVER_HEIGHT
      const ctx = staging.getContext('2d')
      if (!ctx) throw new Error('Canvas is unavailable')
      ctx.fillStyle = current.background; ctx.fillRect(0,0,COVER_WIDTH,COVER_HEIGHT)
      if (current.source.kind === 'image') {
        await withImage(inputs.source, signal, image => drawBackground(ctx, image, image.naturalWidth, image.naturalHeight))
      } else if (current.source.kind === 'video') {
        await withVideoFrame(inputs.source, current.source.seconds, signal, video => drawBackground(ctx, video, video.videoWidth, video.videoHeight))
      }
      if (current.source.kind !== 'solid') {
        ctx.fillStyle = 'rgba(0,0,0,' + current.shade / 100 + ')'; ctx.fillRect(0,0,COVER_WIDTH,COVER_HEIGHT)
      }
      drawCoverText(ctx, current.title, current.title.text.trim() || t('Your title', 'Başlığınız'))
      if (current.subtitle.text.trim()) drawCoverText(ctx, current.subtitle, current.subtitle.text.trim())
      if (current.logo.assetId) {
        await withImage(inputs.logo, signal, image => {
          const r = logoRect(image.naturalWidth, image.naturalHeight, current.logo.x, current.logo.y, current.logo.width)
          ctx.drawImage(image, r.x, r.y, r.width, r.height)
        })
      }
      await drawCoverLayers(ctx, coverLayers(current), signal, (id, draw) =>
        withImage(inputs.layers.find(asset => asset.id === id), signal, image => draw(image, image.naturalWidth, image.naturalHeight)))
      signal.throwIfAborted()
      const mime = current.format === 'png' ? 'image/png' : 'image/jpeg'
      let result = await toBlob(staging,mime,signal,.92)
      if (current.format === 'jpg') {
        for (const quality of [.82,.72,.62,.52,.42]) {
          if (result.size <= limit) break
          signal.throwIfAborted()
          result = await toBlob(staging,mime,signal,quality)
        }
      }
      if (result.type !== mime || !result.size) throw new Error(t('Canvas export failed', 'Kapak dışa aktarımı başarısız'))
      signal.throwIfAborted()
      if (!alive) return
      if (currentKey !== key) throw new Error(t('Cover inputs changed. Render again.', 'Kapak girdileri değişti. Yeniden oluşturun.'))
      const preview = canvas.getContext('2d')
      if (!preview) throw new Error('Canvas is unavailable')
      preview.drawImage(staging, 0, 0)
      if (url) URL.revokeObjectURL(url)
      blob = result; url = URL.createObjectURL(result); renderedKey = key; renderedInputs = manifest
      if (result.size > limit) error = t('Image exceeds 2 MiB. Try JPG or another background.', 'Görsel 2 MiB sınırını aşıyor. JPG veya farklı arka plan deneyin.')
    } catch (err) { if (alive) { error = abort.signal.aborted ? t('Cover inputs changed. Render again.', 'Kapak girdileri değişti. Yeniden oluşturun.') : signal.aborted ? t('Cover render timed out', 'Kapak oluşturma zaman aşımına uğradı') : err instanceof Error ? err.message : String(err) } }
    finally { busy = false; renderingKey = ''; controller = undefined }
  }
  const outputName = $derived(importFilename((settings.filename.trim() || 'cover').replace(/\.(jpe?g|png)$/i,'')+'.'+settings.format))
  function exportTemplate(portable = false) {
    if (busy) return
    error = ''; notice = ''
    try {
      let json: string
      if (portable) {
        const { source, logo, layers } = coverInputs(settings)
        json = serializePortableCover(settings, layerLocks, source, logo, layers)
      } else json = serializeCoverTemplate(settings)
      const download = URL.createObjectURL(new Blob([json], { type: 'application/json' }))
      const anchor = document.createElement('a')
      anchor.href = download
      anchor.download = outputName.replace(/\.(jpg|png)$/i, '') + (portable ? '.portable.cover.json' : '.cover.json')
      templateDownloads.set(download, setTimeout(() => { URL.revokeObjectURL(download); templateDownloads.delete(download) }, 1000))
      anchor.click()
    } catch (err) { error = err instanceof Error ? err.message : String(err) }
  }
  async function importTemplate(event: Event) {
    const input = event.currentTarget as HTMLInputElement
    const file = input.files?.[0]
    input.value = ''
    if (!file || busy) return
    busy = true; error = ''; notice = ''
    try {
      if (file.size > COVER_TEMPLATE_LIMIT) throw new Error(t('Cover template exceeds 32 KiB', 'Kapak şablonu 32 KiB sınırını aşıyor'))
      const text = await file.text()
      if (!alive) return
      const imported = readCoverTemplateImport(text, backgrounds, videos)
      const { template, locks } = imported
      settings = template; layerLocks = locks; renderedKey = ''; frameDuration = 0; changed()
      notice = imported.portable
        ? t('Portable template loaded. Media catalog hashes and sizes matched. Render to update the preview.', 'Taşınabilir şablon yüklendi. Medya kitaplığındaki hash ve boyutlar eşleşti. Ön izlemeyi güncellemek için kapağı oluşturun.') + (imported.rebound ? ' ' + t('References mapped to new local IDs: ', 'Yeni yerel kimliklere eşlenen başvuru: ') + imported.rebound : '')
        : missingAssets(template)
        ? t('Template loaded. Referenced local assets are unavailable; choose replacements before rendering.', 'Şablon yüklendi. Başvurulan yerel dosyalar kullanılamıyor; oluşturmadan önce yeni dosyalar seçin.')
        : t('Template loaded. Render the cover to apply it.', 'Şablon yüklendi. Uygulamak için kapağı oluşturun.')
    } catch (err) { if (alive) error = err instanceof CoverPortableAssetError
      ? t('Matching local media is missing. Import the original file or load more items in the media library, then retry. Current design retained.', 'Eşleşen yerel medya eksik. Orijinal dosyayı içe aktarın veya medya kitaplığında daha fazla öğe yükleyip yeniden deneyin. Mevcut tasarım korundu.')
      : err instanceof Error ? err.message : String(err) }
    finally { busy = false }
  }
  function coverError(err: unknown) {
    return (err instanceof ApiError || err instanceof CoverAPIError) && err.status === 409
      ? t('Cover revision, local media or Core identity changed. Edits retained. Inspect the saved design before retrying.', 'Kapak sürümü, yerel medya veya Core kimliği değişti. Düzenlemeler korundu. Tekrar denemeden önce kayıtlı tasarımı inceleyin.')
      : err instanceof Error ? err.message : String(err)
  }
  function rememberDraft(draft: CoverDraft) {
    const byID = new Map(drafts.map(d => [d.id,d]))
    const old = byID.get(draft.id)
    if (!old || old.revision <= draft.revision) byID.set(draft.id,draft)
    drafts = [...byID.values()].sort((a,b) => b.updated_at.localeCompare(a.updated_at))
  }
  async function listDrafts(activeScope: CoverScope, signal: AbortSignal, more = false) {
    const page = await coverAPI.list(activeScope,more ? draftCursor : '',signal)
    if (!Array.isArray(page.items) || page.items.length > 10 || typeof page.next_cursor !== 'string' ||
        (page.next_cursor !== '' && !/^[a-f0-9]{32}$/.test(page.next_cursor))) throw new Error('Invalid cover design page')
    const verified = await Promise.all(page.items.map(validateCoverDraft))
    if (!alive || !sameCoverScope(activeScope,scope)) return
    if (!more) drafts = []
    for (const d of verified) rememberDraft(d)
    draftCursor = page.next_cursor
  }
  async function checkPersistence(activeSignal: AbortSignal, list = true) {
    const health = await api.health()
    activeSignal.throwIfAborted()
    if (!alive) return
    const actual = scopeFromHealth(health)
    if (scope && !sameCoverScope(scope,actual)) {
      scopeConflict = true; persistence = 'unavailable'
      throw new Error(t('Core identity changed. Reopen Studio before saving; export your template to retain edits.', 'Core kimliği değişti. Kaydetmeden önce Studio’yu yeniden açın; düzenlemeleri korumak için şablonu dışa aktarın.'))
    }
    if (!actual) { persistence = 'unavailable'; throw new Error(t('Core identity unavailable', 'Core kimliği kullanılamıyor')) }
    if (scopeConflict) throw new Error(t('Reopen Studio to use the new Core', 'Yeni Core için Studio’yu yeniden açın'))
    scope = actual
    const capability = health.capabilities[COVER_PERSISTENCE]
    persistence = capability?.available === true ? 'ready' : capability === undefined ? 'legacy' : 'unavailable'
    if (persistence === 'ready' && list) await listDrafts(actual,activeSignal)
  }
  async function refreshPersistence(more = false) {
    if (busy || demo || !allowed || scopeConflict) return
    const abort = new AbortController(); controller = abort
    busy = true; persistenceError = ''
    try {
      const signal = AbortSignal.any([abort.signal,AbortSignal.timeout(20000)])
      if (more && scope && persistence === 'ready') await listDrafts(scope,signal,true)
      else await checkPersistence(signal)
    } catch (err) {
      if (alive) { persistenceError = coverError(err); if (persistence === 'unknown') persistence = 'unavailable' }
    } finally { busy = false; controller = undefined }
  }
  async function persistDraft(activeScope: CoverScope, copy: boolean, signal: AbortSignal): Promise<CoverDraft> {
    const snapshot = editorSnapshot
    if (!snapshot || !validCoverName(draftName)) throw new Error(t('Invalid cover design values or name', 'Kapak tasarım değerleri veya adı geçersiz'))
    if (!copy && storedDraft && coverDraftMatchesEditor(storedDraft,draftName,snapshot)) return storedDraft
    const create = copy || !storedDraft
    const write = create ? prepareCoverCreate(pendingCreate,draftName,snapshot)
      : {id:storedDraft!.id,expected_revision:storedDraft!.revision,name:draftName,template:snapshot.template,locks:[...snapshot.locks]}
    if (create) pendingCreate = write
    const ack = await validateCoverDraft(await coverAPI.save(activeScope,write,signal))
    signal.throwIfAborted()
    if (ack.id !== write.id || ack.revision !== write.expected_revision + 1 ||
        !coverDraftMatches(ack,write.name,{template:write.template,locks:write.locks})) throw new Error('Cover save receipt mismatch')
    if (!alive || !sameCoverScope(activeScope,scope)) throw new Error('Core identity changed')
    storedDraft = ack; pendingCreate = null; rememberDraft(ack)
    return ack
  }
  async function saveDraft(copy = false) {
    if (busy || demo || !allowed || persistence !== 'ready' || !scope || scopeConflict) return
    const abort = new AbortController(); controller = abort
    busy = true; error = ''; notice = ''
    try {
      const ack = await persistDraft(scope,copy,AbortSignal.any([abort.signal,AbortSignal.timeout(20000)]))
      if (alive) notice = t('Cover design saved · r', 'Kapak tasarımı kaydedildi · r') + ack.revision
    } catch (err) { if (alive) error = coverError(err) }
    finally { busy = false; controller = undefined }
  }
  async function openDraft(id: string) {
    if (busy || demo || !allowed || persistence !== 'ready' || !scope || scopeConflict) return
    const blank = captureCoverEditor(blankCoverTemplate(),[])
    const unsaved = storedDraft ? !draftSaved : !editorSnapshot || editorSnapshot.template !== blank.template || draftName !== 'cover'
    if (unsaved && !window.confirm(t('Open the saved design and replace your unsaved edits?', 'Kayıtlı tasarımı açıp kaydedilmemiş düzenlemeleri değiştirmek istiyor musunuz?'))) return
    const abort = new AbortController(); controller = abort
    const activeScope = scope
    busy = true; error = ''; notice = ''
    try {
      const signal = AbortSignal.any([abort.signal,AbortSignal.timeout(20000)])
      const saved = await validateCoverDraft(await coverAPI.get(activeScope,id,signal))
      signal.throwIfAborted()
      if (!alive || !sameCoverScope(activeScope,scope) || saved.id !== id) throw new Error('Cover design identity changed')
      const template = parseCoverTemplate(saved.template)
      settings = template; layerLocks = [...saved.locks]; draftName = saved.name; storedDraft = saved; pendingCreate = null
      history = startCoverHistory(captureCoverEditor(template,saved.locks)); renderedKey = ''; frameDuration = 0
      rememberDraft(saved)
      notice = missingAssets(template)
        ? t('Saved design opened. Referenced local media is unavailable; choose replacements before rendering.', 'Kayıtlı tasarım açıldı. Başvurulan yerel medya kullanılamıyor; oluşturmadan önce yeni dosyalar seçin.')
        : t('Saved design opened. Render to update the preview.', 'Kayıtlı tasarım açıldı. Ön izlemeyi güncellemek için kapağı oluşturun.')
    } catch (err) { if (alive) error = coverError(err) }
    finally { busy = false; controller = undefined }
  }
  async function saveAsset() {
    if (!blob || dirty || blob.size > limit || busy || !allowed || demo || !saveAllowed || !scope) return
    const abort = new AbortController(); controller = abort
    const activeScope = scope, output = blob, name = outputName, key = currentKey, language = lang, inputs = renderedInputs
    busy = true; error = ''; notice = ''
    try {
      const signal = AbortSignal.any([abort.signal, AbortSignal.timeout(60000)])
      if (persistence === 'legacy') {
        // Do not silently fall back if a newer Core has become available.
        await checkPersistence(signal,false)
        if (persistence !== 'legacy' || currentKey !== key || !sameCoverScope(activeScope,scope)) throw new Error(t('Core capability changed. Render again.', 'Core yeteneği değişti. Yeniden oluşturun.'))
        const asset = await importLegacyCover(activeScope,output,name,signal)
        if (alive) { onImported(asset); notice = t('Cover added to the media library as a plain image; no saved revision or provenance.', 'Kapak medya kitaplığına düz görsel olarak eklendi; kayıtlı sürüm veya kaynak kanıtı yok.') }
        return
      }
      const draft = await persistDraft(activeScope,false,signal)
      if (!alive || currentKey !== key || !sameCoverScope(activeScope,scope) || !allowed || demo) throw new Error(t('Cover inputs changed. Render again.', 'Kapak girdileri değişti. Yeniden oluşturun.'))
      const prepared = await prepareCoverExport(draft,name,language,inputs,output)
      signal.throwIfAborted()
      if (!alive || currentKey !== key || !sameCoverScope(activeScope,scope) || !allowed || demo) throw new Error(t('Cover inputs changed. Render again.', 'Kapak girdileri değişti. Yeniden oluşturun.'))
      const result = await validateCoverPublication(await coverAPI.publish(activeScope,draft.id,prepared.write,signal),draft,prepared.write,prepared.sha256,output.size)
      signal.throwIfAborted()
      if(currentKey!==key||!sameCoverScope(activeScope,scope)||!authorized)throw new Error(t('Cover or admin session changed. Inspect the library for the saved result.','Kapak veya yönetici oturumu değişti. Kayıt sonucunu kitaplıkta inceleyin.'))
      if (alive) { lastPublication = result; onImported(result.asset); notice = t('Cover added to the media library. Verified image, saved revision r', 'Kapak medya kitaplığına eklendi. Doğrulanan görsel, kayıtlı sürüm r') + draft.revision }
    } catch (err) { if (alive) error = coverError(err) }
    finally { busy = false; controller = undefined }
  }
  onMount(() => {
    const unsubscribe=adminSession.subscribe(v=>admin=v)
    if (demo || !allowed) void render()
    else void refreshPersistence().then(() => { if (alive) void render() })
    return () => {
      alive = false
      unsubscribe()
      if (url) URL.revokeObjectURL(url)
      controller?.abort()
      for (const [download, timer] of templateDownloads) { clearTimeout(timer); URL.revokeObjectURL(download) }
      templateDownloads.clear()
    }
  })
</script>

<svelte:window onkeydown={historyShortcut} />
<section class="panel chat-panel" bind:this={panel}>
  <div class="panel-head"><div><h2>{t('Simple cover maker', 'Basit kapak oluşturucu')}</h2><small>1280 × 720 · JPG / PNG · ≤ 2 MiB</small></div></div>
  <div class="cover-grid">
    <div class="stack-form">
      <div class="button-group wrap">
        <button type="button" class="secondary" disabled={busy || !canUndo} onclick={() => restoreHistory('undo')}>{t('Undo', 'Geri al')}</button>
        <button type="button" class="secondary" disabled={busy || !canRedo} onclick={() => restoreHistory('redo')}>{t('Redo', 'Yinele')}</button>
      </div>
      <p class="hint">{t('Ctrl/⌘+Z to undo; Ctrl/⌘+Shift+Z to redo when a cover control is focused (text fields keep their own undo).', 'Kapak kontrolü odaktayken Ctrl/⌘+Z ile geri al, Ctrl/⌘+Shift+Z ile yinele (metin alanlarının kendi geri alma işlemi korunur).')}</p>
      <label class="field">{t('Background image (optional)', 'Arka plan görseli (isteğe bağlı)')}<select value={imageID} onchange={e => setSource('image', e)} disabled={busy || demo}><option value="">{t('Solid color', 'Düz renk')}</option>{#if imageID && !available(imageID, backgrounds)}<option value={imageID}>{t('Unavailable image', 'Kullanılamayan görsel')}</option>{/if}{#each backgrounds as asset (asset.id)}<option value={asset.id}>{asset.name}</option>{/each}</select></label>
      <label class="field">{t('Video frame (optional)', 'Video karesi (isteğe bağlı)')}<select value={videoID} onchange={e => setSource('video', e)} disabled={busy || demo}><option value="">{t('No video frame', 'Video karesi yok')}</option>{#if videoID && !available(videoID, videos)}<option value={videoID}>{t('Unavailable video', 'Kullanılamayan video')}</option>{/if}{#each videos as asset (asset.id)}<option value={asset.id}>{asset.name}</option>{/each}</select></label>
      {#if videoID}
        <label class="field">{t('Frame time (seconds)', 'Kare zamanı (saniye)')}<input type="number" min="0" max={frameDuration > 0 ? Math.min(MAX_FRAME_SECONDS, frameDuration) : MAX_FRAME_SECONDS} step="0.001" bind:value={settings.source.seconds} oninput={changed} disabled={busy} /></label>
        <p class="hint">{frameDuration > 0 ? t('Video duration: ', 'Video süresi: ') + frameDuration.toFixed(3) + ' s. ' : ''}{t('Render to seek a local frame. Some codecs may not be supported by your browser.', 'Yerel kareyi almak için oluşturun. Tarayıcınız bazı kodekleri desteklemeyebilir.')}</p>
      {/if}
      <div class="row"><label class="field">{t('Background', 'Arka plan')}<input type="color" bind:value={settings.background} oninput={changed} disabled={busy} /></label><label class="field">{t('Background shade (%)', 'Arka plan karartma (%)')}<input type="number" min="0" max="100" step="1" bind:value={settings.shade} oninput={changed} disabled={busy || settings.source.kind === 'solid'} /></label></div>
      <fieldset>
        <legend>{t('Title style', 'Başlık biçimi')}</legend>
        <label class="field">{t('Cover title', 'Kapak başlığı')}<input maxlength="100" bind:value={settings.title.text} oninput={changed} disabled={busy} /></label>
        <div class="row"><label class="field">{t('Text color', 'Yazı rengi')}<input type="color" bind:value={settings.title.color} oninput={changed} disabled={busy} /></label><label class="field">{t('Title size (px)', 'Başlık boyutu (px)')}<input type="number" min="16" max="144" step="1" bind:value={settings.title.size} oninput={changed} disabled={busy} /></label></div>
        <div class="row"><label class="field">{t('Title X (%)', 'Başlık X (%)')}<input type="number" min="5" max="95" step="1" bind:value={settings.title.x} oninput={changed} disabled={busy} /></label><label class="field">{t('Title Y (%)', 'Başlık Y (%)')}<input type="number" min="5" max="95" step="1" bind:value={settings.title.y} oninput={changed} disabled={busy} /></label></div>
        <label class="cover-check"><input type="checkbox" bind:checked={settings.title.bold} onchange={changed} disabled={busy} />{t('Bold title', 'Kalın başlık')}</label>
      </fieldset>
      <fieldset>
        <legend>{t('Subtitle style', 'Alt başlık biçimi')}</legend>
        <label class="field">{t('Subtitle', 'Alt başlık')}<input maxlength="140" bind:value={settings.subtitle.text} oninput={changed} disabled={busy} /></label>
        <div class="row"><label class="field">{t('Subtitle color', 'Alt başlık rengi')}<input type="color" bind:value={settings.subtitle.color} oninput={changed} disabled={busy} /></label><label class="field">{t('Subtitle size (px)', 'Alt başlık boyutu (px)')}<input type="number" min="16" max="144" step="1" bind:value={settings.subtitle.size} oninput={changed} disabled={busy} /></label></div>
        <div class="row"><label class="field">{t('Subtitle X (%)', 'Alt başlık X (%)')}<input type="number" min="5" max="95" step="1" bind:value={settings.subtitle.x} oninput={changed} disabled={busy} /></label><label class="field">{t('Subtitle Y (%)', 'Alt başlık Y (%)')}<input type="number" min="5" max="95" step="1" bind:value={settings.subtitle.y} oninput={changed} disabled={busy} /></label></div>
        <label class="cover-check"><input type="checkbox" bind:checked={settings.subtitle.bold} onchange={changed} disabled={busy} />{t('Bold subtitle', 'Kalın alt başlık')}</label>
      </fieldset>
      <label class="field">{t('Logo image (optional)', 'Logo görseli (isteğe bağlı)')}<select bind:value={settings.logo.assetId} onchange={changed} disabled={busy || demo}><option value="">{t('No logo', 'Logo yok')}</option>{#if settings.logo.assetId && !available(settings.logo.assetId, backgrounds)}<option value={settings.logo.assetId}>{t('Unavailable logo', 'Kullanılamayan logo')}</option>{/if}{#each backgrounds as asset (asset.id)}<option value={asset.id}>{asset.name}</option>{/each}</select></label>
      {#if settings.logo.assetId}
        <div class="row"><label class="field">{t('Logo X (%)', 'Logo X (%)')}<input type="number" min="0" max="100" step="1" bind:value={settings.logo.x} oninput={changed} disabled={busy} /></label><label class="field">{t('Logo Y (%)', 'Logo Y (%)')}<input type="number" min="0" max="100" step="1" bind:value={settings.logo.y} oninput={changed} disabled={busy} /></label></div>
        <label class="field">{t('Logo size (%)', 'Logo boyutu (%)')}<input type="number" min="5" max="40" step="1" bind:value={settings.logo.width} oninput={changed} disabled={busy} /></label>
      {/if}
      <fieldset>
        <legend>{t('Additional layers', 'Ek katmanlar')} ({coverLayers(settings).length}/{MAX_COVER_LAYERS})</legend>
        <p class="hint">{t('Layers are drawn above the title, subtitle and logo. The last layer is on top. Locks prevent editing, removal and crossing locked layers. Saved designs, portable templates and undo/redo retain locks; legacy JSON v1/v2 does not.', 'Katmanlar başlık, alt başlık ve logonun üstüne çizilir. Son katman en üsttedir. Kilitler düzenlemeyi, kaldırmayı ve kilitli katmanların üzerinden sıralamayı engeller. Kayıtlı tasarımlar, taşınabilir şablonlar ve geri alma/yineleme kilitleri korur; eski JSON v1/v2 korumaz.')}</p>
        <div class="button-group wrap">
          <button type="button" class="secondary" onclick={() => addLayer('text')} disabled={busy || coverLayers(settings).length >= MAX_COVER_LAYERS}>{t('Add text', 'Yazı ekle')}</button>
          <button type="button" class="secondary" onclick={() => addLayer('image')} disabled={busy || !backgrounds.length || coverLayers(settings).length >= MAX_COVER_LAYERS}>{t('Add image', 'Görsel ekle')}</button>
          <button type="button" class="secondary" onclick={() => addLayer('logo')} disabled={busy || !backgrounds.length || coverLayers(settings).length >= MAX_COVER_LAYERS}>{t('Add logo', 'Logo ekle')}</button>
        </div>
        {#if settings.version === 2}
          {#each settings.layers as layer, index (layer)}
            <fieldset class="cover-layer">
              <legend>{index + 1}. {layer.kind === 'text' ? t('Text', 'Yazı') : layer.kind === 'image' ? t('Image', 'Görsel') : t('Logo', 'Logo')}</legend>
              <div class="button-group wrap">
                <button type="button" class="secondary" onclick={() => moveLayer(index, index - 1)} disabled={busy || !canMoveCoverLayer(layerLocks, index, index - 1)}>{t('Move behind', 'Arkaya al')}</button>
                <button type="button" class="secondary" onclick={() => moveLayer(index, index + 1)} disabled={busy || !canMoveCoverLayer(layerLocks, index, index + 1)}>{t('Move forward', 'Öne al')}</button>
                <button type="button" class="secondary" onclick={() => duplicateLayer(index)} disabled={busy || !validCoverLayer(layer) || coverLayers(settings).length >= MAX_COVER_LAYERS}>{t('Duplicate layer', 'Katmanı çoğalt')}</button>
                <button type="button" class="secondary" onclick={() => removeLayer(index)} disabled={busy || layerLocks[index]}>{t('Remove layer', 'Katmanı kaldır')}</button>
              </div>
              <label class="cover-check"><input type="checkbox" checked={layerLocks[index]} onchange={e => setLayerLock(index, e)} disabled={busy || (!layerLocks[index] && !validCoverLayer(layer))} />{t('Lock layer', 'Katmanı kilitle')}</label>
              <fieldset class="cover-layer-controls" disabled={busy || layerLocks[index]}>
                <legend>{t('Layer properties', 'Katman özellikleri')}</legend>
                <div class="button-group wrap cover-nudge">
                  {#each directions as direction (direction.key)}
                    <button type="button" class="secondary" aria-label={t(direction.en, direction.tr)} title={t(direction.en, direction.tr)}
                      disabled={!validCoverLayer(layer)}
                      onclick={e => nudgeLayer(index, direction.dx * (e.shiftKey ? 5 : 1), direction.dy * (e.shiftKey ? 5 : 1))}
                      onkeydown={e => nudgeShortcut(index, e)}>{direction.symbol}</button>
                  {/each}
                </div>
                <p class="hint">{t('Use the arrow buttons or arrow keys while one is focused (1%; Shift: 5%).', 'Ok düğmelerini veya biri odaktayken ok tuşlarını kullanın (%1; Shift: %5).')}</p>
              {#if layer.kind === 'text'}
                <label class="field">{t('Layer text', 'Katman yazısı')}<input maxlength="140" bind:value={layer.style.text} oninput={changed} disabled={busy} /></label>
                <div class="row"><label class="field">{t('Color', 'Renk')}<input type="color" bind:value={layer.style.color} oninput={changed} disabled={busy} /></label><label class="field">{t('Size (px)', 'Boyut (px)')}<input type="number" min="16" max="144" step="1" bind:value={layer.style.size} oninput={changed} disabled={busy} /></label></div>
                <div class="row"><label class="field">X (%)<input type="number" min="5" max="95" step="1" bind:value={layer.style.x} oninput={changed} disabled={busy} /></label><label class="field">Y (%)<input type="number" min="5" max="95" step="1" bind:value={layer.style.y} oninput={changed} disabled={busy} /></label></div>
                <label class="cover-check"><input type="checkbox" bind:checked={layer.style.bold} onchange={changed} disabled={busy} />{t('Bold text', 'Kalın yazı')}</label>
              {:else}
                <label class="field">{t('Layer image', 'Katman görseli')}<select bind:value={layer.assetId} onchange={changed} disabled={busy || demo || !allowed}>{#if !available(layer.assetId, backgrounds)}<option value={layer.assetId}>{t('Unavailable image', 'Kullanılamayan görsel')}</option>{/if}{#each backgrounds as asset (asset.id)}<option value={asset.id}>{asset.name}</option>{/each}</select></label>
                <div class="row"><label class="field">X (%)<input type="number" min="0" max="100" step="1" bind:value={layer.x} oninput={changed} disabled={busy} /></label><label class="field">Y (%)<input type="number" min="0" max="100" step="1" bind:value={layer.y} oninput={changed} disabled={busy} /></label></div>
                <label class="field">{t('Size (%)', 'Boyut (%)')}<input type="number" min="5" max={layer.kind === 'logo' ? 40 : 100} step="1" bind:value={layer.width} oninput={changed} disabled={busy} /></label>
              {/if}
              <div class="row"><label class="field">{t('Opacity (%)', 'Opaklık (%)')}<input type="number" min="0" max="100" step="1" bind:value={layer.opacity} oninput={changed} disabled={busy} /></label><label class="field">{t('Rotation (°)', 'Döndürme (°)')}<input type="number" min="-180" max="180" step="1" bind:value={layer.rotation} oninput={changed} disabled={busy} /></label></div>
              </fieldset>
            </fieldset>
          {/each}
        {/if}
        {#if !backgrounds.length}<p class="hint">{t('Import local images into the media library to add image or logo layers.', 'Görsel veya logo katmanı için medya kitaplığına yerel görseller aktarın.')}</p>{/if}
        <p class="hint">{t('All raster reads together are limited to 64 MiB per render.', 'Bir oluşturmadaki tüm görsel okumaları toplam 64 MiB ile sınırlıdır.')}</p>
      </fieldset>
      <p class="hint">{t('X/Y are layer center positions; rotated text may clip at the edges. Image and logo layers stay inside the canvas.', 'X/Y katman merkezidir; döndürülen yazı kenarlarda kırpılabilir. Görsel ve logo katmanları tuvalin içinde kalır.')}</p>
      <label class="field">{t('File format', 'Dosya biçimi')}<select bind:value={settings.format} onchange={changed} disabled={busy}><option value="jpg">JPG</option><option value="png">PNG</option></select></label>
      <label class="field">{t('File name', 'Dosya adı')}<input bind:value={settings.filename} maxlength="100" oninput={changed} disabled={busy} /></label>
      {#if !demo}
        <fieldset>
          <legend>{t('Saved cover designs', 'Kayıtlı kapak tasarımları')}</legend>
          {#if persistence === 'ready'}
            <label class="field">{t('Design name', 'Tasarım adı')}<input bind:value={draftName} maxlength="100" disabled={busy || !allowed} oninput={changed} /></label>
            <p class="hint" role="status">{storedDraft ? 'r' + storedDraft.revision + ' · ' : ''}{draftSaved ? t('Saved', 'Kaydedildi') : t('Unsaved design', 'Kaydedilmemiş tasarım')}</p>
            <div class="button-group wrap">
              <button type="button" class="secondary" disabled={busy || !allowed || !editorSnapshot || !validCoverName(draftName) || draftSaved || scopeConflict} onclick={() => saveDraft()}>{t('Save design', 'Tasarımı kaydet')}</button>
              <button type="button" class="secondary" disabled={busy || !allowed || !editorSnapshot || !validCoverName(draftName) || scopeConflict} onclick={() => saveDraft(true)}>{t('Save design copy', 'Tasarım kopyasını kaydet')}</button>
            </div>
            <div class="stack-form">
              {#each drafts as draft (draft.id)}
                <button type="button" class="secondary" disabled={busy || !allowed || scopeConflict} onclick={() => openDraft(draft.id)}>{draft.name} · r{draft.revision}{storedDraft?.id === draft.id ? ' ✓' : ''}</button>
              {:else}<p class="hint">{t('No saved designs loaded.', 'Yüklenmiş kayıtlı tasarım yok.')}</p>{/each}
            </div>
            {#if draftCursor}<button type="button" class="secondary" disabled={busy || !allowed || scopeConflict} onclick={() => refreshPersistence(true)}>{t('Load more designs', 'Daha fazla tasarım yükle')}</button>{/if}
            <p class="hint">{t('Saving the rendered image also saves the exact current design revision. Conflicts retain local edits; open a saved design or save a copy.', 'Oluşturulan görseli kaydetmek mevcut tasarımın tam sürümünü de kaydeder. Çakışmada yerel düzenlemeler korunur; kayıtlı tasarımı açın veya kopya kaydedin.')}</p>
          {:else if persistence === 'legacy'}
            <p class="hint">{t('This Core only supports plain image imports and JSON templates; saved revisions and provenance are unavailable.', 'Bu Core yalnızca düz görsel aktarımını ve JSON şablonlarını destekliyor; kayıtlı sürümler ve kaynak kanıtı kullanılamıyor.')}</p>
          {:else}
            <p class="hint">{t('Local design persistence is unavailable. You can still download the rendered image or JSON template.', 'Yerel tasarım kaydı kullanılamıyor. Oluşturulan görseli veya JSON şablonunu yine de indirebilirsiniz.')}</p>
          {/if}
          {#if persistenceError}<p class="hint error-text" role="alert">{persistenceError}</p>{/if}
          <button type="button" class="secondary" disabled={busy || !allowed || scopeConflict} onclick={() => refreshPersistence()}>{t('Refresh saved designs', 'Kayıtlı tasarımları yenile')}</button>
        </fieldset>
      {/if}
      <fieldset>
        <legend>{t('Reusable cover templates (JSON)', 'Yeniden kullanılabilir kapak şablonları (JSON)')}</legend>
        <label class="field">{t('Import cover template', 'Kapak şablonu içe aktar')}<input type="file" accept=".json,application/json" onchange={importTemplate} disabled={busy} /></label>
        <button class="secondary full" disabled={busy} onclick={() => exportTemplate()}>{t('Export cover template', 'Kapak şablonu dışa aktar')}</button>
        <button class="secondary full" disabled={busy || !editorSnapshot || !currentKey} onclick={() => exportTemplate(true)}>{t('Export portable template', 'Taşınabilir şablonu dışa aktar')}</button>
        <p class="hint">{t('Legacy JSON stores local IDs only. A portable template also records media hashes, sizes and layer locks, and matches the same content on another computer. Neither format embeds media. Load or import the original files before opening a portable template.', 'Eski JSON yalnızca yerel kimlikleri saklar. Taşınabilir şablon ayrıca medya hash değerlerini, boyutları ve katman kilitlerini kaydeder; başka bilgisayarda aynı içeriği eşler. İki biçim de medya dosyalarını içermez. Taşınabilir şablonu açmadan önce orijinal dosyaları yükleyin veya içe aktarın.')}</p>
      </fieldset>
      <details data-testid="cover-fields">
        <summary>{t('Fill title and subtitle','Başlık ve alt başlığı doldur')}</summary>
        <p class="hint">{t('Use {channel}, {source} or {date} in the headings. Export the template before filling to reuse the placeholders.','Başlıklarda {channel}, {source} veya {date} kullanın. Değişkenleri tekrar kullanmak için doldurmadan önce şablonu dışa aktarın.')}</p>
        <label class="field">{t('Channel label','Kanal etiketi')}<input maxlength="140" bind:value={channelText} disabled={busy}/></label>
        <label class="field">{t('Source title','Kaynak başlığı')}<input maxlength="140" bind:value={sourceText} disabled={busy}/></label>
        <label class="field">{t('Stream date','Yayın tarihi')}<input type="date" bind:value={dateText} disabled={busy}/></label>
        <button class="secondary" type="button" disabled={busy} onclick={fillHeadings}>{t('Fill placeholders','Değişkenleri doldur')}</button>
      </details>
      <button class="secondary" disabled={busy} onclick={render}>{t('Render cover', 'Kapağı oluştur')}</button>
      {#if error}<p class="hint error-text" role="alert">{error}</p>{/if}
      {#if notice}<p class="hint" role="status">{notice}</p>{/if}
    </div>
    <div class="cover-output">
      <div class="cover-preview">
        <canvas bind:this={canvas} width={COVER_WIDTH} height={COVER_HEIGHT} aria-label={t('Generated cover preview', 'Oluşturulan kapak ön izlemesi')}></canvas>
        {#if safeArea}<div class="cover-safe-area" aria-hidden="true"></div>{/if}
      </div>
      <label class="cover-check"><input type="checkbox" bind:checked={safeArea} />{t('5% safe area guide (preview only)', '%5 güvenli alan çizgisi (yalnızca ön izleme)')}</label>
      {#if blob}<p class="hint">{(blob.size/1024).toFixed(1)} KiB · {dirty ? t('Render updated values before saving.', 'Kaydetmeden önce değişiklikleri oluşturun.') : blob.size > limit ? t('Exceeds 2 MiB', '2 MiB sınırını aşıyor') : t('Ready', 'Hazır')}</p>{/if}
      <div class="button-group wrap">
        {#if url && blob && !busy && !dirty && blob.size <= limit}<a class="download-link" href={url} download={outputName}>{t('Download image', 'Görseli indir')}</a>{/if}
        <button class="primary" disabled={!blob || blob.size > limit || dirty || busy || !allowed || demo || !saveAllowed} onclick={saveAsset}>{t('Save to media library', 'Medya kitaplığına kaydet')}</button>
      </div>
      {#if lastPublication}
        <p class="hint">{t('Last registered cover', 'Son kaydedilen kapak')}: {lastPublication.asset.name} · r{lastPublication.provenance.draft.revision} · {lastPublication.asset.id}</p>
        <p class="hint">{t('Output bytes and image dimensions verified. Browser render provenance records declared inputs; video frame pixels are not independently verified by Core.', 'Çıktı baytları ve görsel boyutları doğrulandı. Tarayıcı oluşturma kaydı beyan edilen girdileri içerir; Core video karesi piksellerini bağımsız doğrulamaz.')}</p>
      {/if}
    </div>
  </div>
</section>

<style>
  fieldset { min-width: 0; border: 1px solid var(--border); border-radius: 7px; margin: 8px 0; padding: 8px; }
  legend { font-size: .8rem; color: var(--muted); padding: 0 5px; }
  fieldset .field { margin-top: 5px; }
  fieldset button { margin-top: 8px; }
  .cover-check { display: flex; align-items: center; gap: 6px; font-size: .78rem; color: var(--muted); margin-top: 8px; }
  .cover-check input { width: auto; }
</style>
