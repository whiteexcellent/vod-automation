<script lang="ts">
  import { onMount } from 'svelte'
  import { api, importAsset, importFilename } from './api'
  import type { Asset } from './api'
  import {
    blankCoverTemplate, parseCoverTemplate, serializeCoverTemplate, validateFrameTime, coverRect, logoRect,
    boundedImageDimensions, inspectCoverImage, readCoverImage, coverRenderKey, MAX_COVER_IMAGE_BYTES,
    COVER_WIDTH, COVER_HEIGHT, COVER_LIMIT, COVER_TEMPLATE_LIMIT, MAX_FRAME_SECONDS
  } from './cover-template'
  import type { CoverTemplate, CoverTextStyle } from './cover-template'
  let { lang, assets, allowed, demo, onImported }: { lang: 'tr' | 'en'; assets: Asset[]; allowed: boolean; demo: boolean; onImported: (asset: Asset) => void } = $props()
  const t = (en: string, tr: string) => lang === 'tr' ? tr : en
  const localAsset = (a: Asset) => /^[a-f0-9]{32}$/.test(a.id) && /^[a-f0-9]{64}$/.test(a.sha256) && Number.isSafeInteger(a.bytes) && a.bytes > 0
  const backgrounds = $derived(demo || !allowed ? [] : assets.filter(a => localAsset(a) && /\.(png|jpe?g|webp)$/i.test(a.name) && a.bytes <= MAX_COVER_IMAGE_BYTES))
  const videos = $derived(demo || !allowed ? [] : assets.filter(a => localAsset(a) && /\.(mp4|webm|mov|mkv|ts)$/i.test(a.name)))
  let settings = $state<CoverTemplate>(blankCoverTemplate())
  const imageID = $derived(settings.source.kind === 'image' ? settings.source.assetId : '')
  const videoID = $derived(settings.source.kind === 'video' ? settings.source.assetId : '')
  let frameDuration = $state(0)
  let canvas: HTMLCanvasElement | undefined = $state()
  let blob = $state<Blob | null>(null)
  let url = $state('')
  let busy = $state(false)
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
      (!!template.logo.assetId && !available(template.logo.assetId, backgrounds))
  }
  function renderKey() {
    try {
      if (missingAssets(settings)) return ''
      const source = (settings.source.kind === 'image' ? backgrounds : videos).find(a => a.id === settings.source.assetId)
      const logo = backgrounds.find(a => a.id === settings.logo.assetId)
      return coverRenderKey(settings, lang, source, logo)
    } catch { return '' }
  }
  $effect(() => {
    if (renderingKey && currentKey !== renderingKey) controller?.abort()
  })
  function drawText(ctx: CanvasRenderingContext2D, style: CoverTextStyle, text: string) {
    const x = COVER_WIDTH * style.x / 100
    const y = COVER_HEIGHT * style.y / 100
    const maxWidth = 2 * Math.min(x - 32, COVER_WIDTH - x - 32)
    ctx.save()
    ctx.textAlign = 'center'; ctx.textBaseline = 'middle'
    ctx.fillStyle = style.color
    const maxSize = Math.max(16, Math.floor(2 * Math.min(y, COVER_HEIGHT - y) - 8))
    for (let size = Math.min(style.size, maxSize); size >= 16; size--) {
      ctx.font = (style.bold ? '700 ' : '400 ') + size + 'px Arial, sans-serif'
      if (ctx.measureText(text).width <= maxWidth) break
    }
    ctx.shadowColor = 'rgba(0,0,0,.65)'; ctx.shadowBlur = 5
    ctx.fillText(text, x, y, maxWidth)
    ctx.restore()
  }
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
  async function withImage(id: string, signal: AbortSignal, draw: (image: HTMLImageElement) => void) {
    const asset = backgrounds.find(a => a.id === id)
    if (!asset) throw new Error(t('Image asset unavailable', 'Görsel dosyası kullanılamıyor'))
    const image = new Image()
    let objectURL = ''
    try {
      const downloadSignal = AbortSignal.any([signal, AbortSignal.timeout(10000)])
      const response = await fetch(api.content(id), { credentials: 'same-origin', cache: 'no-store', redirect: 'error', signal: downloadSignal })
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
  async function withVideoFrame(id: string, seconds: number, signal: AbortSignal, draw: (video: HTMLVideoElement) => void) {
    if (!available(id, videos)) throw new Error(t('Video asset unavailable', 'Video dosyası kullanılamıyor'))
    const video = document.createElement('video')
    video.preload = 'metadata'; video.muted = true; video.playsInline = true
    try {
      await waitForMedia(video, ['loadedmetadata'], () => video.readyState >= 1, () => { video.src = api.content(id) }, signal, t('Video metadata', 'Video bilgisi'))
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
    const key = currentKey
    busy = true; renderedKey = ''; renderingKey = key; error = ''; notice = ''
    try {
      const current = parseCoverTemplate(serializeCoverTemplate(settings))
      if (missingAssets(current)) throw new Error(t('Referenced local assets are unavailable. Choose replacements.', 'Başvurulan yerel dosyalar kullanılamıyor. Yeni dosyalar seçin.'))
      if (!key) throw new Error(t('Invalid cover values', 'Geçersiz kapak değerleri'))
      const staging = document.createElement('canvas'); staging.width = COVER_WIDTH; staging.height = COVER_HEIGHT
      const ctx = staging.getContext('2d')
      if (!ctx) throw new Error('Canvas is unavailable')
      ctx.fillStyle = current.background; ctx.fillRect(0,0,COVER_WIDTH,COVER_HEIGHT)
      if (current.source.kind === 'image') {
        await withImage(current.source.assetId, abort.signal, image => drawBackground(ctx, image, image.naturalWidth, image.naturalHeight))
      } else if (current.source.kind === 'video') {
        await withVideoFrame(current.source.assetId, current.source.seconds, abort.signal, video => drawBackground(ctx, video, video.videoWidth, video.videoHeight))
      }
      if (current.source.kind !== 'solid') {
        ctx.fillStyle = 'rgba(0,0,0,' + current.shade / 100 + ')'; ctx.fillRect(0,0,COVER_WIDTH,COVER_HEIGHT)
      }
      drawText(ctx, current.title, current.title.text.trim() || t('Your title', 'Başlığınız'))
      if (current.subtitle.text.trim()) drawText(ctx, current.subtitle, current.subtitle.text.trim())
      if (current.logo.assetId) {
        await withImage(current.logo.assetId, abort.signal, image => {
          const r = logoRect(image.naturalWidth, image.naturalHeight, current.logo.x, current.logo.y, current.logo.width)
          ctx.drawImage(image, r.x, r.y, r.width, r.height)
        })
      }
      abort.signal.throwIfAborted()
      const mime = current.format === 'png' ? 'image/png' : 'image/jpeg'
      let result = await toBlob(staging,mime,abort.signal,.92)
      if (current.format === 'jpg') {
        for (const quality of [.82,.72,.62,.52,.42]) {
          if (result.size <= limit) break
          abort.signal.throwIfAborted()
          result = await toBlob(staging,mime,abort.signal,quality)
        }
      }
      if (result.type !== mime || !result.size) throw new Error(t('Canvas export failed', 'Kapak dışa aktarımı başarısız'))
      abort.signal.throwIfAborted()
      if (!alive) return
      if (currentKey !== key) throw new Error(t('Cover inputs changed. Render again.', 'Kapak girdileri değişti. Yeniden oluşturun.'))
      const preview = canvas.getContext('2d')
      if (!preview) throw new Error('Canvas is unavailable')
      preview.drawImage(staging, 0, 0)
      if (url) URL.revokeObjectURL(url)
      blob = result; url = URL.createObjectURL(result); renderedKey = key
      if (result.size > limit) error = t('Image exceeds 2 MiB. Try JPG or another background.', 'Görsel 2 MiB sınırını aşıyor. JPG veya farklı arka plan deneyin.')
    } catch (err) { if (alive) { error = abort.signal.aborted ? t('Cover inputs changed. Render again.', 'Kapak girdileri değişti. Yeniden oluşturun.') : err instanceof Error ? err.message : String(err) } }
    finally { busy = false; renderingKey = ''; controller = undefined }
  }
  const outputName = $derived(importFilename((settings.filename.trim() || 'cover').replace(/\.(jpe?g|png)$/i,'')+'.'+settings.format))
  function exportTemplate() {
    if (busy) return
    error = ''; notice = ''
    try {
      const json = serializeCoverTemplate(settings)
      const download = URL.createObjectURL(new Blob([json], { type: 'application/json' }))
      const anchor = document.createElement('a')
      anchor.href = download
      anchor.download = outputName.replace(/\.(jpg|png)$/i, '') + '.cover.json'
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
      const template = parseCoverTemplate(await file.text())
      if (!alive) return
      settings = template; renderedKey = ''; frameDuration = 0; changed()
      notice = missingAssets(template)
        ? t('Template loaded. Referenced local assets are unavailable; choose replacements before rendering.', 'Şablon yüklendi. Başvurulan yerel dosyalar kullanılamıyor; oluşturmadan önce yeni dosyalar seçin.')
        : t('Template loaded. Render the cover to apply it.', 'Şablon yüklendi. Uygulamak için kapağı oluşturun.')
    } catch (err) { if (alive) error = err instanceof Error ? err.message : String(err) }
    finally { busy = false }
  }
  async function saveAsset() {
    if (!blob || dirty || blob.size > limit || busy || !allowed || demo) return
    const abort = new AbortController(); controller = abort
    busy = true; error = ''; notice = ''
    try {
      const file = new File([blob],outputName,{type:blob.type})
      const asset = await importAsset(file,outputName,()=>{},AbortSignal.any([abort.signal, AbortSignal.timeout(30000)]))
      if (alive) { onImported(asset); notice = t('Cover added to the media library.', 'Kapak medya kitaplığına eklendi.') }
    } catch (err) { if (alive) error = err instanceof Error ? err.message : String(err) }
    finally { busy = false; controller = undefined }
  }
  onMount(() => {
    void render()
    return () => {
      alive = false
      if (url) URL.revokeObjectURL(url)
      controller?.abort()
      for (const [download, timer] of templateDownloads) { clearTimeout(timer); URL.revokeObjectURL(download) }
      templateDownloads.clear()
    }
  })
</script>

<section class="panel chat-panel">
  <div class="panel-head"><div><h2>{t('Simple cover maker', 'Basit kapak oluşturucu')}</h2><small>1280 × 720 · JPG / PNG · ≤ 2 MiB</small></div></div>
  <div class="cover-grid">
    <div class="stack-form">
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
      <p class="hint">{t('X/Y are layer center positions; text shrinks to fit and logos stay inside the image.', 'X/Y katman merkezidir; yazı sığacak şekilde küçülür ve logo görselin içinde kalır.')}</p>
      <label class="field">{t('File format', 'Dosya biçimi')}<select bind:value={settings.format} onchange={changed} disabled={busy}><option value="jpg">JPG</option><option value="png">PNG</option></select></label>
      <label class="field">{t('File name', 'Dosya adı')}<input bind:value={settings.filename} maxlength="100" oninput={changed} disabled={busy} /></label>
      <fieldset>
        <legend>{t('Reusable cover template (JSON v1)', 'Yeniden kullanılabilir kapak şablonu (JSON v1)')}</legend>
        <label class="field">{t('Import cover template', 'Kapak şablonu içe aktar')}<input type="file" accept=".json,application/json" onchange={importTemplate} disabled={busy} /></label>
        <button class="secondary full" disabled={busy} onclick={exportTemplate}>{t('Export cover template', 'Kapak şablonu dışa aktar')}</button>
        <p class="hint">{t('Templates store settings and local asset IDs, not media files. If an older asset is missing, load more media in the library before choosing a replacement.', 'Şablonlar medya dosyalarını değil, ayarları ve yerel dosya kimliklerini saklar. Eski bir dosya görünmüyorsa yeni dosya seçmeden önce kitaplıkta daha fazla medya yükleyin.')}</p>
      </fieldset>
      <button class="secondary" disabled={busy} onclick={render}>{t('Render cover', 'Kapağı oluştur')}</button>
      {#if error}<p class="hint error-text" role="alert">{error}</p>{/if}
      {#if notice}<p class="hint" role="status">{notice}</p>{/if}
    </div>
    <div class="cover-output">
      <canvas bind:this={canvas} width={COVER_WIDTH} height={COVER_HEIGHT} aria-label={t('Generated cover preview', 'Oluşturulan kapak ön izlemesi')}></canvas>
      {#if blob}<p class="hint">{(blob.size/1024).toFixed(1)} KiB · {dirty ? t('Render updated values before saving.', 'Kaydetmeden önce değişiklikleri oluşturun.') : blob.size > limit ? t('Exceeds 2 MiB', '2 MiB sınırını aşıyor') : t('Ready', 'Hazır')}</p>{/if}
      <div class="button-group wrap">
        {#if url && blob && !busy && !dirty && blob.size <= limit}<a class="download-link" href={url} download={outputName}>{t('Download image', 'Görseli indir')}</a>{/if}
        <button class="primary" disabled={!blob || blob.size > limit || dirty || busy || !allowed || demo} onclick={saveAsset}>{t('Save to media library', 'Medya kitaplığına kaydet')}</button>
      </div>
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
