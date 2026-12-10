export const COVER_WIDTH = 1280
export const COVER_HEIGHT = 720
export const COVER_LIMIT = 2 * 1024 * 1024
export const COVER_TEMPLATE_LIMIT = 32 * 1024
export const MAX_FRAME_SECONDS = 24 * 60 * 60
export const MAX_COVER_IMAGE_BYTES = 16 * 1024 * 1024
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

export interface CoverTemplate {
  version: 1
  source: { kind: 'solid' | 'image' | 'video'; assetId: string; seconds: number }
  background: string
  shade: number
  title: CoverTextStyle
  subtitle: CoverTextStyle
  logo: { assetId: string; x: number; y: number; width: number }
  format: 'jpg' | 'png'
  filename: string
}

export function blankCoverTemplate(): CoverTemplate {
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

export function validCoverTemplate(value: unknown): value is CoverTemplate {
  if (!record(value, ['version', 'source', 'background', 'shade', 'title', 'subtitle', 'logo', 'format', 'filename']) ||
      value.version !== 1 || !color(value.background) || !integer(value.shade, 0, 100) ||
      !textStyle(value.title, 100) || !textStyle(value.subtitle, 140) ||
      !line(value.filename, 100) || (value.format !== 'jpg' && value.format !== 'png')) return false
  const { source, logo } = value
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
  if (!validCoverTemplate(raw)) throw new Error('Invalid or unsupported cover template (version 1 required)')
  return raw
}

export function serializeCoverTemplate(template: CoverTemplate): string {
  if (!validCoverTemplate(template)) throw new Error('Invalid cover template values')
  return JSON.stringify(template, null, 2)
}

interface CoverAssetIdentity { id: string; sha256: string; bytes: number }

// A render is usable only for its exact template, language and referenced
// immutable asset identities. Unrelated media-list refreshes do not dirty it.
export function coverRenderKey(template: CoverTemplate, lang: 'tr' | 'en', source?: CoverAssetIdentity, logo?: CoverAssetIdentity): string {
  const identity = (asset: CoverAssetIdentity | undefined, expected: string) => {
    if (!asset || asset.id !== expected || !id(asset.id) || !/^[a-f0-9]{64}$/.test(asset.sha256) || !Number.isSafeInteger(asset.bytes) || asset.bytes <= 0) throw new Error('Local cover asset unavailable')
    return [asset.id, asset.sha256, asset.bytes]
  }
  return JSON.stringify([serializeCoverTemplate(template), lang,
    template.source.kind === 'solid' ? null : identity(source, template.source.assetId),
    template.logo.assetId ? identity(logo, template.logo.assetId) : null])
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
