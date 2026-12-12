export const COVER_WIDTH = 1280
export const COVER_HEIGHT = 720
export const COVER_LIMIT = 2 * 1024 * 1024
export const COVER_TEMPLATE_LIMIT = 32 * 1024
export const MAX_FRAME_SECONDS = 24 * 60 * 60
export const MAX_COVER_IMAGE_BYTES = 16 * 1024 * 1024
export const MAX_COVER_LAYERS = 8
export const MAX_COVER_RASTER_BYTES = 64 * 1024 * 1024
export const MAX_COVER_HISTORY = 40
const MAX_IMAGE_PIXELS = 40_000_000
const MAX_IMAGE_SIDE = 16_384

export function boundedImageDimensions(width: number, height: number): boolean {
  return Number.isSafeInteger(width) && Number.isSafeInteger(height) && width > 0 && height > 0 &&
    width <= MAX_IMAGE_SIDE && height <= MAX_IMAGE_SIDE && width * height <= MAX_IMAGE_PIXELS
}

// Inspect the bounded, downloaded raster before handing it to a native decoder.
// A file extension or Content-Type alone cannot establish safe dimensions.
export function inspectCoverImage(bytes: Uint8Array): { mime: string; width: number; height: number } {
  if (bytes.length < 12 || bytes.length > MAX_COVER_IMAGE_BYTES) throw new Error('Invalid or oversized cover image')
  const d = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength)
  const tag = (p: number, s: string) => p + s.length <= bytes.length && [...s].every((c, i) => bytes[p + i] === c.charCodeAt(0))
  const result = (mime: string, width: number, height: number) => {
    if (!boundedImageDimensions(width, height)) throw new Error('Image resolution exceeds the cover limit')
    return { mime, width, height }
  }
  if (bytes.length >= 33 && d.getUint32(0) === 0x89504e47 && d.getUint32(4) === 0x0d0a1a0a && d.getUint32(8) === 13 && tag(12, 'IHDR')) {
    const dimensions = result('image/png', d.getUint32(16), d.getUint32(20))
    let p = 33, hasData = false
    while (p + 12 <= bytes.length) {
      const length = d.getUint32(p), next = p + 12 + length
      if (next > bytes.length || tag(p + 4, 'IHDR')) break
      if (tag(p + 4, 'acTL') || tag(p + 4, 'fcTL') || tag(p + 4, 'fdAT')) throw new Error('Animated PNG is unsupported')
      if (tag(p + 4, 'IDAT')) hasData = true
      if (tag(p + 4, 'IEND') && length === 0 && hasData && next === bytes.length) return dimensions
      p = next
    }
    throw new Error('Invalid PNG image')
  }
  if (d.getUint16(0) === 0xffd8) {
    let p = 2
    while (p < bytes.length) {
      if (bytes[p++] !== 0xff) break
      while (bytes[p] === 0xff) p++
      const marker = bytes[p++]
      if (marker === 0xda || marker === 0xd9 || p + 2 > bytes.length) break
      if (marker === 0x01 || (marker >= 0xd0 && marker <= 0xd7)) continue
      const length = d.getUint16(p)
      if (length < 2 || p + length > bytes.length) break
      if ([0xc0, 0xc1, 0xc2, 0xc3, 0xc5, 0xc6, 0xc7, 0xc9, 0xca, 0xcb, 0xcd, 0xce, 0xcf].includes(marker) && length >= 8) {
        return result('image/jpeg', d.getUint16(p + 5), d.getUint16(p + 3))
      }
      p += length
    }
  }
  if (tag(0, 'RIFF') && tag(8, 'WEBP') && d.getUint32(4, true) + 8 === bytes.length) {
    let p = 12, canvas: { width: number; height: number } | undefined, image: { mime: string; width: number; height: number } | undefined
    const u24 = (at: number) => bytes[at] + (bytes[at + 1] << 8) + (bytes[at + 2] << 16)
    while (p + 8 <= bytes.length) {
      const length = d.getUint32(p + 4, true), start = p + 8, next = start + length + (length % 2)
      if (next > bytes.length) break
      if (tag(p, 'VP8X')) {
        if (canvas || p !== 12 || length !== 10 || (bytes[start] & 0x02)) throw new Error('Animated or invalid WebP is unsupported')
        canvas = result('image/webp', u24(start + 4) + 1, u24(start + 7) + 1)
      } else if (tag(p, 'ANIM') || tag(p, 'ANMF')) {
        throw new Error('Animated WebP is unsupported')
      } else if (tag(p, 'VP8 ') && length >= 10 && (bytes[start] & 1) === 0 && bytes[start + 3] === 0x9d && bytes[start + 4] === 0x01 && bytes[start + 5] === 0x2a) {
        if (image) throw new Error('Invalid WebP image')
        image = result('image/webp', d.getUint16(start + 6, true) & 0x3fff, d.getUint16(start + 8, true) & 0x3fff)
      } else if (tag(p, 'VP8L') && length >= 5 && bytes[start] === 0x2f) {
        if (image) throw new Error('Invalid WebP image')
        const bits = d.getUint32(start + 1, true)
        image = result('image/webp', (bits & 0x3fff) + 1, ((bits >>> 14) & 0x3fff) + 1)
      }
      p = next
    }
    if (p === bytes.length && image && (!canvas || (canvas.width === image.width && canvas.height === image.height))) return image
  }
  throw new Error('Unsupported or invalid PNG, JPEG or WebP image')
}

// Allocate only the declared, capped asset size and reject short/long bodies,
// including chunked replies that omit Content-Length.
export async function readCoverImage(response: Response, expected: number, signal: AbortSignal): Promise<Uint8Array<ArrayBuffer>> {
  if (!response.ok || !response.body || !Number.isSafeInteger(expected) || expected <= 0 || expected > MAX_COVER_IMAGE_BYTES) {
    void response.body?.cancel().catch(() => {})
    throw new Error('Invalid cover image response')
  }
  const length = response.headers.get('Content-Length')
  if (length !== null && (!/^\d+$/.test(length) || Number(length) !== expected)) {
    void response.body.cancel().catch(() => {})
    throw new Error('Cover image size changed')
  }
  const bytes = new Uint8Array(expected), reader = response.body.getReader()
  let offset = 0
  const abort = () => { void reader.cancel().catch(() => {}) }
  signal.addEventListener('abort', abort, { once: true })
  try {
    for (;;) {
      signal.throwIfAborted()
      const { value, done } = await reader.read()
      signal.throwIfAborted()
      if (done) break
      if (offset + value.length > expected) throw new Error('Cover image size changed')
      bytes.set(value, offset); offset += value.length
    }
    if (offset !== expected) throw new Error('Cover image size changed')
    return bytes
  } finally {
    void reader.cancel().catch(() => {})
    signal.removeEventListener('abort', abort)
    reader.releaseLock()
  }
}

export interface CoverTextStyle {
  text: string
  color: string
  size: number
  bold: boolean
  x: number
  y: number
}

interface CoverTemplateBase {
  source: { kind: 'solid' | 'image' | 'video'; assetId: string; seconds: number }
  background: string
  shade: number
  title: CoverTextStyle
  subtitle: CoverTextStyle
  logo: { assetId: string; x: number; y: number; width: number }
  format: 'jpg' | 'png'
  filename: string
}

export interface CoverTemplateV1 extends CoverTemplateBase {
  version: 1
}

export type CoverLayer =
  | { kind: 'text'; style: CoverTextStyle; opacity: number; rotation: number }
  | { kind: 'image' | 'logo'; assetId: string; x: number; y: number; width: number; opacity: number; rotation: number }

export interface CoverTemplateV2 extends CoverTemplateBase {
  version: 2
  // Additional overlays, from bottom to top, above the legacy title/subtitle/logo.
  layers: CoverLayer[]
}

export type CoverTemplate = CoverTemplateV1 | CoverTemplateV2

export function blankCoverTemplate(): CoverTemplateV1 {
  return {
    version: 1,
    source: { kind: 'solid', assetId: '', seconds: 0 },
    background: '#17251f',
    shade: 50,
    title: { text: '', color: '#ffffff', size: 86, bold: true, x: 50, y: 45 },
    subtitle: { text: '', color: '#ffffff', size: 42, bold: false, x: 50, y: 60 },
    logo: { assetId: '', x: 88, y: 12, width: 18 },
    format: 'jpg',
    filename: 'cover'
  }
}

function record(value: unknown, keys: string[]): value is Record<string, unknown> {
  return !!value && typeof value === 'object' && !Array.isArray(value) &&
    Object.keys(value).length === keys.length && keys.every(k => Object.hasOwn(value, k))
}

const id = (value: unknown): value is string => typeof value === 'string' && /^[a-f0-9]{32}$/.test(value)
const color = (value: unknown): value is string => typeof value === 'string' && /^#[a-f0-9]{6}$/i.test(value)
const integer = (value: unknown, min: number, max: number): value is number =>
  typeof value === 'number' && Number.isSafeInteger(value) && value >= min && value <= max
const line = (value: unknown, max: number): value is string =>
  typeof value === 'string' && value.length <= max && !/[\u0000-\u001f\u007f-\u009f\u2028-\u202e\u2066-\u2069]/u.test(value)
const seconds = (value: unknown): value is number =>
  typeof value === 'number' && Number.isFinite(value) && value >= 0 && value <= MAX_FRAME_SECONDS

function textStyle(value: unknown, maxLength: number): value is CoverTextStyle {
  return record(value, ['text', 'color', 'size', 'bold', 'x', 'y']) &&
    line(value.text, maxLength) && color(value.color) && integer(value.size, 16, 144) &&
    typeof value.bold === 'boolean' && integer(value.x, 5, 95) && integer(value.y, 5, 95)
}

export function validCoverLayer(value: unknown): value is CoverLayer {
  if (!value || typeof value !== 'object') return false
  const layer = value as Record<string, unknown>
  if (layer.kind === 'text') {
    return record(layer, ['kind', 'style', 'opacity', 'rotation']) &&
      textStyle(layer.style, 140) && integer(layer.opacity, 0, 100) && integer(layer.rotation, -180, 180)
  }
  return record(layer, ['kind', 'assetId', 'x', 'y', 'width', 'opacity', 'rotation']) &&
    (layer.kind === 'image' || layer.kind === 'logo') && id(layer.assetId) &&
    integer(layer.x, 0, 100) && integer(layer.y, 0, 100) &&
    integer(layer.width, 5, layer.kind === 'logo' ? 40 : 100) &&
    integer(layer.opacity, 0, 100) && integer(layer.rotation, -180, 180)
}

export function coverLayers(template: CoverTemplate): readonly CoverLayer[] {
  return template.version === 2 ? template.layers : []
}

export function coverLayerAssetIds(template: CoverTemplate): string[] {
  return coverLayers(template).flatMap(layer => layer.kind === 'text' ? [] : [layer.assetId])
}

export function appendCoverLayer(template: CoverTemplate, layer: CoverLayer): CoverTemplateV2 {
  const layers = coverLayers(template)
  if (layers.length >= MAX_COVER_LAYERS || !validCoverLayer(layer)) throw new Error('Invalid or too many cover layers')
  return { ...template, version: 2, layers: [...layers, layer] }
}

export function moveCoverLayer(layers: readonly CoverLayer[], from: number, to: number): CoverLayer[] {
  if (!integer(from, 0, layers.length - 1) || !integer(to, 0, layers.length - 1)) throw new Error('Invalid layer position')
  const ordered = [...layers]
  const [layer] = ordered.splice(from, 1)
  ordered.splice(to, 0, layer)
  return ordered
}

// Locks belong to the editing session, not the exported v1/v2 template.
// A locked layer cannot be moved, and other layers cannot cross it.
export function canMoveCoverLayer(locks: readonly boolean[], from: number, to: number): boolean {
  return integer(from, 0, locks.length - 1) && integer(to, 0, locks.length - 1) && from !== to &&
    locks.slice(Math.min(from, to), Math.max(from, to) + 1).every(locked => locked === false)
}

export function duplicateCoverLayer(template: CoverTemplate, index: number): CoverTemplateV2 {
  const layers = coverLayers(template)
  if (!integer(index, 0, layers.length - 1)) throw new Error('Invalid layer position')
  if (layers.length >= MAX_COVER_LAYERS || !validCoverLayer(layers[index])) throw new Error('Invalid or too many cover layers')
  const layer = layers[index]
  const copy: CoverLayer = layer.kind === 'text' ? { ...layer, style: { ...layer.style } } : { ...layer }
  // The new layer is placed immediately above the original and can be edited independently.
  const next = [...layers]
  next.splice(index + 1, 0, copy)
  return { ...template, version: 2, layers: next }
}

export function nudgeCoverLayer(layer: CoverLayer, dx: number, dy: number): CoverLayer {
  if (!validCoverLayer(layer) || !integer(dx, -100, 100) || !integer(dy, -100, 100)) throw new Error('Invalid layer movement')
  const clamp = (value: number, min: number, max: number) => Math.max(min, Math.min(max, value))
  if (layer.kind === 'text') {
    return { ...layer, style: { ...layer.style, x: clamp(layer.style.x + dx, 5, 95), y: clamp(layer.style.y + dy, 5, 95) } }
  }
  return { ...layer, x: clamp(layer.x + dx, 0, 100), y: clamp(layer.y + dy, 0, 100) }
}

export interface CoverEditorSnapshot {
  readonly template: string
  readonly locks: readonly boolean[]
}
export interface CoverEditorHistory {
  readonly past: readonly CoverEditorSnapshot[]
  readonly present: CoverEditorSnapshot
  readonly future: readonly CoverEditorSnapshot[]
}

export function captureCoverEditor(template: CoverTemplate, locks: readonly boolean[]): CoverEditorSnapshot {
  if (locks.length !== coverLayers(template).length || !Array.from(locks).every(locked => typeof locked === 'boolean')) throw new Error('Invalid layer locks')
  return { template: serializeCoverTemplate(template), locks: [...locks] }
}

export function startCoverHistory(snapshot: CoverEditorSnapshot): CoverEditorHistory {
  return { past: [], present: snapshot, future: [] }
}

export function recordCoverHistory(history: CoverEditorHistory, snapshot: CoverEditorSnapshot): CoverEditorHistory {
  if (snapshot.template === history.present.template && snapshot.locks.length === history.present.locks.length &&
      snapshot.locks.every((lock, i) => lock === history.present.locks[i])) return history
  return { past: [...history.past, history.present].slice(-MAX_COVER_HISTORY), present: snapshot, future: [] }
}

export function undoCoverHistory(history: CoverEditorHistory): CoverEditorHistory {
  if (!history.past.length) return history
  return { past: history.past.slice(0, -1), present: history.past[history.past.length - 1], future: [history.present, ...history.future] }
}

export function redoCoverHistory(history: CoverEditorHistory): CoverEditorHistory {
  if (!history.future.length) return history
  return { past: [...history.past, history.present].slice(-MAX_COVER_HISTORY), present: history.future[0], future: history.future.slice(1) }
}

export function validCoverTemplate(value: unknown): value is CoverTemplate {
  if (!value || typeof value !== 'object') return false
  const template = value as Record<string, unknown>
  const keys = ['version', 'source', 'background', 'shade', 'title', 'subtitle', 'logo', 'format', 'filename']
  if (template.version === 2) keys.push('layers')
  if (!record(template, keys) ||
      (template.version !== 1 && template.version !== 2) || !color(template.background) || !integer(template.shade, 0, 100) ||
      !textStyle(template.title, 100) || !textStyle(template.subtitle, 140) ||
      !line(template.filename, 100) || (template.format !== 'jpg' && template.format !== 'png')) return false
  if (template.version === 2 && (!Array.isArray(template.layers) || template.layers.length > MAX_COVER_LAYERS ||
      !Array.from(template.layers).every(validCoverLayer))) return false
  const { source, logo } = template
  if (!record(source, ['kind', 'assetId', 'seconds']) || !seconds(source.seconds)) return false
  if (source.kind === 'solid') {
    if (source.assetId !== '' || source.seconds !== 0) return false
  } else if (source.kind === 'image') {
    if (!id(source.assetId) || source.seconds !== 0) return false
  } else if (source.kind === 'video') {
    if (!id(source.assetId)) return false
  } else return false
  return record(logo, ['assetId', 'x', 'y', 'width']) &&
    (logo.assetId === '' || id(logo.assetId)) && integer(logo.x, 0, 100) &&
    integer(logo.y, 0, 100) && integer(logo.width, 5, 40)
}

export function parseCoverTemplate(text: string): CoverTemplate {
  if (text.length > COVER_TEMPLATE_LIMIT || new TextEncoder().encode(text).length > COVER_TEMPLATE_LIMIT) {
    throw new Error('Cover template exceeds 32 KiB')
  }
  let raw: unknown
  try { raw = JSON.parse(text) } catch { throw new Error('Invalid cover template JSON') }
  if (!validCoverTemplate(raw)) throw new Error('Invalid or unsupported cover template (version 1 or 2 required)')
  return raw
}

// Resolve a snapshot only on an explicit edit. Do not bind template text to
// the wall clock, a live account or later changes in the media catalog.
export function fillCoverHeadings(template:CoverTemplate, values:{channel:string;source:string;date:string}):CoverTemplate|null {
  if(!validCoverTemplate(template))return null
  let changed=false, invalid=false
  const fill=(text:string)=>text.replace(/\{(channel|source|date)\}/g,(_,key:'channel'|'source'|'date')=>{
    const value=values[key].trim()
    if(!value||!line(value,140)||/[{}]/.test(value))invalid=true
    if(key==='date'){
      const stamp=Date.parse(value+'T00:00:00Z')
      if(!/^\d{4}-\d{2}-\d{2}$/.test(value)||!Number.isFinite(stamp)||new Date(stamp).toISOString().slice(0,10)!==value)invalid=true
    }
    changed=true
    return value
  })
  const next={...template,title:{...template.title,text:fill(template.title.text)},subtitle:{...template.subtitle,text:fill(template.subtitle.text)}}
  return changed&&!invalid&&validCoverTemplate(next)?next:null
}

export function serializeCoverTemplate(template: CoverTemplate): string {
  if (!validCoverTemplate(template)) throw new Error('Invalid cover template values')
  return JSON.stringify(template, null, 2)
}

export interface CoverAssetIdentity { id: string; sha256: string; bytes: number }

// A render is usable only for its exact template, language and referenced
// immutable asset identities. Unrelated media-list refreshes do not dirty it.
export function coverRenderKey(template: CoverTemplate, lang: 'tr' | 'en', source?: CoverAssetIdentity, logo?: CoverAssetIdentity, layerAssets: readonly CoverAssetIdentity[] = []): string {
  const identity = (asset: CoverAssetIdentity | undefined, expected: string) => {
    if (!asset || asset.id !== expected || !id(asset.id) || !/^[a-f0-9]{64}$/.test(asset.sha256) || !Number.isSafeInteger(asset.bytes) || asset.bytes <= 0) throw new Error('Local cover asset unavailable')
    return [asset.id, asset.sha256, asset.bytes]
  }
  const serialized = serializeCoverTemplate(template)
  let rasterBytes = 0
  const rasterIdentity = (asset: CoverAssetIdentity | undefined, expected: string) => {
    const result = identity(asset, expected)
    rasterBytes += asset!.bytes
    if (asset!.bytes > MAX_COVER_IMAGE_BYTES || rasterBytes > MAX_COVER_RASTER_BYTES) throw new Error('Cover image byte budget exceeded')
    return result
  }
  const sourceKey = template.source.kind === 'solid' ? null
    : template.source.kind === 'image' ? rasterIdentity(source, template.source.assetId) : identity(source, template.source.assetId)
  const logoKey = template.logo.assetId ? rasterIdentity(logo, template.logo.assetId) : null
  const ids = coverLayerAssetIds(template)
  if (layerAssets.length !== ids.length) throw new Error('Local cover asset unavailable')
  const layersKey = ids.map((assetId, i) => rasterIdentity(layerAssets[i], assetId))
  const base = [serialized, lang, sourceKey, logoKey]
  return JSON.stringify(template.version === 2 ? [...base, layersKey] : base)
}

// Require a finite seekable duration and a time strictly before EOF. Do not
// silently substitute a different frame or seek a live/unknown-duration stream.
export function validateFrameTime(requested: number, duration: number): number {
  if (!seconds(requested) || !Number.isFinite(duration) || duration <= 0 || requested >= duration) {
    throw new Error('Frame time must be before the end of a finite video (maximum 24 hours)')
  }
  return requested
}

export function coverRect(width: number, height: number) {
  if (![width, height].every(n => Number.isFinite(n) && n > 0)) throw new Error('Invalid media dimensions')
  const scale = Math.max(COVER_WIDTH / width, COVER_HEIGHT / height)
  const w = width * scale, h = height * scale
  return { x: (COVER_WIDTH - w) / 2, y: (COVER_HEIGHT - h) / 2, width: w, height: h }
}

// Preserve logo proportions and transparency. Bound both dimensions, and keep
// the entire logo inside the canvas even when its requested center is at an edge.
export function logoRect(width: number, height: number, x: number, y: number, size: number) {
  if (![width, height].every(n => Number.isFinite(n) && n > 0) ||
      !integer(x, 0, 100) || !integer(y, 0, 100) || !integer(size, 5, 40)) throw new Error('Invalid logo geometry')
  const scale = Math.min(COVER_WIDTH * size / 100 / width, COVER_HEIGHT * size / 100 / height)
  const w = width * scale, h = height * scale
  return {
    x: Math.min(COVER_WIDTH - w, Math.max(0, COVER_WIDTH * x / 100 - w / 2)),
    y: Math.min(COVER_HEIGHT - h, Math.max(0, COVER_HEIGHT * y / 100 - h / 2)),
    width: w, height: h
  }
}

// A rotated raster retains its proportions. Its rotated bounding box, not just
// its unrotated center, is clamped inside the canvas.
export function coverLayerRect(width: number, height: number, layer: Exclude<CoverLayer, { kind: 'text' }>) {
  if (!boundedImageDimensions(width, height) || !validCoverLayer(layer)) throw new Error('Invalid layer geometry')
  const angle = layer.rotation * Math.PI / 180
  const c = Math.abs(Math.cos(angle)), s = Math.abs(Math.sin(angle))
  const scale = Math.min(COVER_WIDTH * layer.width / 100 / width, COVER_HEIGHT * layer.width / 100 / height,
    COVER_WIDTH / (width * c + height * s), COVER_HEIGHT / (width * s + height * c))
  const w = width * scale, h = height * scale
  const halfW = (w * c + h * s) / 2, halfH = (w * s + h * c) / 2
  return {
    x: Math.min(COVER_WIDTH - halfW, Math.max(halfW, COVER_WIDTH * layer.x / 100)),
    y: Math.min(COVER_HEIGHT - halfH, Math.max(halfH, COVER_HEIGHT * layer.y / 100)),
    width: w, height: h, angle
  }
}

// Shared text drawing for v1 controls and v2 overlays.
export function drawCoverText(ctx: CanvasRenderingContext2D, style: CoverTextStyle, text: string, opacity = 100, rotation = 0) {
  const x = COVER_WIDTH * style.x / 100
  const y = COVER_HEIGHT * style.y / 100
  const maxWidth = 2 * Math.min(x - 32, COVER_WIDTH - x - 32)
  ctx.save()
  try {
    ctx.globalAlpha *= opacity / 100
    ctx.translate(x, y)
    ctx.rotate(rotation * Math.PI / 180)
    ctx.textAlign = 'center'; ctx.textBaseline = 'middle'
    ctx.fillStyle = style.color
    const maxSize = Math.max(16, Math.floor(2 * Math.min(y, COVER_HEIGHT - y) - 8))
    for (let size = Math.min(style.size, maxSize); size >= 16; size--) {
      ctx.font = (style.bold ? '700 ' : '400 ') + size + 'px Arial, sans-serif'
      if (ctx.measureText(text).width <= maxWidth) break
    }
    ctx.shadowColor = 'rgba(0,0,0,.65)'; ctx.shadowBlur = 5
    ctx.fillText(text, 0, 0, maxWidth)
  } finally { ctx.restore() }
}

// Decode/draw/release each raster in order; callers provide the bounded local
// asset loader. No external URL or raw rendering command comes from a template.
export async function drawCoverLayers(ctx: CanvasRenderingContext2D, layers: readonly CoverLayer[], signal: AbortSignal,
  load: (id: string, draw: (media: CanvasImageSource, width: number, height: number) => void) => Promise<void>): Promise<void> {
  if (layers.length > MAX_COVER_LAYERS || !Array.from(layers).every(validCoverLayer)) throw new Error('Invalid cover layers')
  for (const layer of layers) {
    signal.throwIfAborted()
    if (layer.kind === 'text') {
      if (layer.style.text.trim()) drawCoverText(ctx, layer.style, layer.style.text.trim(), layer.opacity, layer.rotation)
    } else {
      await load(layer.assetId, (media, width, height) => {
        signal.throwIfAborted()
        const rect = coverLayerRect(width, height, layer)
        ctx.save()
        try {
          ctx.globalAlpha *= layer.opacity / 100
          ctx.translate(rect.x, rect.y)
          ctx.rotate(rect.angle)
          ctx.drawImage(media, -rect.width / 2, -rect.height / 2, rect.width, rect.height)
        } finally { ctx.restore() }
      })
    }
  }
  signal.throwIfAborted()
}
