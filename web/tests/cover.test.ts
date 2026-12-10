import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  blankCoverTemplate, parseCoverTemplate, serializeCoverTemplate, validCoverTemplate,
  validateFrameTime, coverRect, logoRect, COVER_WIDTH, COVER_HEIGHT,
  COVER_TEMPLATE_LIMIT, MAX_FRAME_SECONDS, inspectCoverImage, boundedImageDimensions, readCoverImage, coverRenderKey, MAX_COVER_IMAGE_BYTES
} from '../src/cover-template.ts'

const videoId = 'a'.repeat(32), logoId = 'b'.repeat(32)

test('version 1 round-trips independent title, subtitle, video and logo settings', () => {
  const d = blankCoverTemplate()
  d.source = { kind: 'video', assetId: videoId, seconds: 19.875 }
  d.title = { text: 'Yayın özeti', color: '#ee3344', size: 76, bold: true, x: 40, y: 25 }
  d.subtitle = { text: 'Synthetic fixture', color: '#123456', size: 40, bold: false, x: 60, y: 80 }
  d.logo = { assetId: logoId, x: 100, y: 0, width: 30 }
  d.format = 'png'; d.filename = 'Kapak'
  const loaded = parseCoverTemplate(serializeCoverTemplate(d))
  assert.deepEqual(loaded, d)
  loaded.title.text = 'Edited'
  assert.equal(d.title.text, 'Yayın özeti')
  assert.equal(blankCoverTemplate().source.kind, 'solid')
})

test('local asset IDs only; invalid source combinations and remote references are rejected', () => {
  const d = blankCoverTemplate()
  for (const assetId of ['https://example.invalid/logo.png', 'file:///C:/test.png', '../logo.png', 'data:image/png;base64,AAAA', 'blob:foo', 'a'.repeat(31)]) {
    assert(!validCoverTemplate({ ...d, source: { kind: 'image', assetId, seconds: 0 } }))
    assert(!validCoverTemplate({ ...d, source: { kind: 'video', assetId, seconds: 1 } }))
    assert(!validCoverTemplate({ ...d, logo: { ...d.logo, assetId } }))
  }
  assert(!validCoverTemplate({ ...d, source: { kind: 'solid', assetId: videoId, seconds: 0 } }))
  assert(!validCoverTemplate({ ...d, source: { kind: 'image', assetId: videoId, seconds: 1 } }))
  assert(!validCoverTemplate({ ...d, source: { kind: 'video', assetId: '', seconds: 0 } }))
  assert(validCoverTemplate({ ...d, source: { kind: 'image', assetId: videoId, seconds: 0 } }))
  assert.throws(() => parseCoverTemplate(JSON.stringify({ ...d, source: { ...d.source, url: 'https://example.invalid' } })))
})

test('malformed, unsupported, oversized and polluted templates cannot be imported', () => {
  const d = blankCoverTemplate()
  for (const input of ['', '[1]', 'null', '{bad}', JSON.stringify({ ...d, version: 2 }), JSON.stringify({ ...d, extra: 1 })]) {
    assert.throws(() => parseCoverTemplate(input))
  }
  assert.throws(() => parseCoverTemplate(' '.repeat(COVER_TEMPLATE_LIMIT + 1)))
  // JSON string with fewer UTF-16 code units but more than the allowed UTF-8 bytes.
  assert.throws(() => parseCoverTemplate('"' + 'ğ'.repeat(COVER_TEMPLATE_LIMIT / 2) + '"'), /32 KiB/)
  assert.throws(() => parseCoverTemplate(JSON.stringify(d).replace('{"version"', '{"__proto__":{},"version"')))
  assert.throws(() => serializeCoverTemplate({ ...d, title: { ...d.title, text: 'a'.repeat(101) } }))
  assert(!validCoverTemplate({ ...d, subtitle: { ...d.subtitle, text: 'a'.repeat(141) } }))
  assert(!validCoverTemplate({ ...d, title: { ...d.title, text: 'line\nbreak' } }))
  assert(!validCoverTemplate({ ...d, filename: 'invalid\u0000name' }))
})

test('invalid style, opacity, logo position, format and numeric values fail validation', () => {
  const d = blankCoverTemplate()
  for (const style of [{ size: 15 }, { size: 145 }, { size: 40.5 }, { color: 'red' }, { bold: 1 }, { x: 4 }, { y: 96 }, { size: NaN }, { size: undefined }]) {
    assert(!validCoverTemplate({ ...d, title: { ...d.title, ...style } }))
    assert(!validCoverTemplate({ ...d, subtitle: { ...d.subtitle, ...style } }))
  }
  for (const logo of [{ x: -1 }, { y: 101 }, { width: 4 }, { width: 41 }]) {
    assert(!validCoverTemplate({ ...d, logo: { ...d.logo, ...logo } }))
  }
  assert(!validCoverTemplate({ ...d, shade: 101 }))
  assert(!validCoverTemplate({ ...d, format: 'svg' }))
  assert(!validCoverTemplate({ ...d, background: 'transparent' }))
  for (const seconds of [-1, NaN, Infinity, MAX_FRAME_SECONDS + 1]) {
    assert(!validCoverTemplate({ ...d, source: { kind: 'video', assetId: videoId, seconds } }))
  }
})

test('frame time is finite, bounded and strictly before EOF', () => {
  assert.equal(validateFrameTime(0, 2), 0)
  assert.equal(validateFrameTime(1.999, 2), 1.999)
  assert.equal(validateFrameTime(MAX_FRAME_SECONDS, MAX_FRAME_SECONDS + 1), MAX_FRAME_SECONDS)
  for (const [time, duration] of [[2, 2], [2.01, 2], [-1, 2], [0, 0], [0, Infinity], [0, NaN], [NaN, 2], [MAX_FRAME_SECONDS + 1, MAX_FRAME_SECONDS + 2]]) {
    assert.throws(() => validateFrameTime(time, duration))
  }
})

test('cover crop fills 1280x720 and preserves source aspect ratio', () => {
  assert.deepEqual(coverRect(1920, 1080), { x: 0, y: 0, width: COVER_WIDTH, height: COVER_HEIGHT })
  assert.deepEqual(coverRect(720, 1280), { x: 0, y: -777.7777777777778, width: 1280, height: 2275.5555555555557 })
  const wide = coverRect(2560, 720)
  assert.equal(wide.width, 2560); assert.equal(wide.x, -640); assert.equal(wide.height, 720)
  assert.throws(() => coverRect(0, 720))
})

test('logo stays inside canvas at edges and preserves aspect ratio', () => {
  for (const [w, h] of [[240, 80], [80, 240], [100, 100]]) {
    for (const [x, y] of [[0, 0], [100, 100], [0, 100], [100, 0], [50, 50]]) {
      const r = logoRect(w, h, x, y, 40)
      assert(r.x >= 0 && r.y >= 0 && r.x + r.width <= COVER_WIDTH + 1e-9 && r.y + r.height <= COVER_HEIGHT + 1e-9)
      assert(Math.abs(r.width / r.height - w / h) < 1e-9)
      assert(r.width <= COVER_WIDTH * .4 + 1e-9 && r.height <= COVER_HEIGHT * .4 + 1e-9)
    }
  }
  assert.throws(() => logoRect(0, 10, 50, 50, 20))
  assert.throws(() => logoRect(10, 10, 101, 50, 20))
})

const pngFixture = Uint8Array.from(Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+/p0sAAAAASUVORK5CYII=', 'base64'))

test('raster headers are bounded before native decode; truncated and animated files rejected', () => {
  assert.deepEqual(inspectCoverImage(pngFixture), { mime: 'image/png', width: 1, height: 1 })
  const huge = pngFixture.slice()
  new DataView(huge.buffer).setUint32(16, 100_000)
  assert.throws(() => inspectCoverImage(huge), /resolution/)
  assert.throws(() => inspectCoverImage(pngFixture.slice(0, 33)), /Invalid PNG/)
  const animated = new Uint8Array(pngFixture.length + 12)
  animated.set(pngFixture.slice(0, 33)); animated.set(new TextEncoder().encode('acTL'), 37); animated.set(pngFixture.slice(33), 45)
  assert.throws(() => inspectCoverImage(animated), /Animated PNG/)
  const jpeg = Uint8Array.from([0xff,0xd8,0xff,0xc0,0,11,8,0,16,0,32,1,1,0x11,0,0xff,0xd9])
  assert.deepEqual(inspectCoverImage(jpeg), { mime: 'image/jpeg', width: 32, height: 16 })
  const tooLargeJPEG = jpeg.slice(); tooLargeJPEG[7] = 0xff; tooLargeJPEG[8] = 0xff
  assert.throws(() => inspectCoverImage(tooLargeJPEG), /resolution/)
  assert.throws(() => inspectCoverImage(jpeg.slice(0, 13)), /Unsupported/)
  const webp = new Uint8Array(26), view = new DataView(webp.buffer)
  webp.set(new TextEncoder().encode('RIFF'),0); view.setUint32(4,18,true)
  webp.set(new TextEncoder().encode('WEBPVP8L'),8); view.setUint32(16,5,true); webp[20] = 0x2f
  view.setUint32(21, ((20 - 1) << 14) | (40 - 1), true)
  assert.deepEqual(inspectCoverImage(webp), { mime: 'image/webp', width: 40, height: 20 })
  const animatedWebP = new Uint8Array(30), av = new DataView(animatedWebP.buffer)
  animatedWebP.set(new TextEncoder().encode('RIFF'),0); av.setUint32(4,22,true)
  animatedWebP.set(new TextEncoder().encode('WEBPVP8X'),8); av.setUint32(16,10,true); animatedWebP[20] = 2
  assert.throws(() => inspectCoverImage(animatedWebP), /Animated/)
  assert.throws(() => inspectCoverImage(new TextEncoder().encode('<svg width="100" height="100"></svg>')), /Unsupported/)
  assert(!boundedImageDimensions(16_384, 16_384)); assert(!boundedImageDimensions(16_385, 1)); assert(!boundedImageDimensions(0, 2)); assert(boundedImageDimensions(7680, 4320))
})

test('bounded actual image reads reject overrun, truncation, wrong length and invalid size', async () => {
  const signal = new AbortController().signal
  function chunked(...chunks: number[][]) {
    return new Response(new ReadableStream({ start(c) { for (const chunk of chunks) c.enqueue(Uint8Array.from(chunk)); c.close() } }))
  }
  assert.deepEqual(await readCoverImage(chunked([1,2],[3,4]),4,signal), Uint8Array.from([1,2,3,4]))
  await assert.rejects(readCoverImage(chunked([1,2],[3,4,5]),4,signal), /size changed/)
  await assert.rejects(readCoverImage(chunked([1,2]),4,signal), /size changed/)
  await assert.rejects(readCoverImage(new Response(Uint8Array.of(1,2), { headers: { 'Content-Length': '3' } }),2,signal), /size changed/)
  await assert.rejects(readCoverImage(chunked([1]),MAX_COVER_IMAGE_BYTES + 1,signal), /Invalid cover image response/)
})

test('canceling a pending bounded read cancels the underlying response stream', async () => {
  const abort = new AbortController()
  let canceled = false
  const response = new Response(new ReadableStream({ cancel() { canceled = true } }))
  const pending = readCoverImage(response,1,abort.signal)
  abort.abort()
  await assert.rejects(pending, { name: 'AbortError' })
  assert.equal(canceled,true)
})

test('render snapshot changes with selected frame, image identity, logo, title or language', () => {
  const d = blankCoverTemplate(), video = { id: videoId, sha256: 'f'.repeat(64), bytes: 2000 }, logo = { id: logoId, sha256: 'c'.repeat(64), bytes: 1000 }
  d.source = { kind: 'video', assetId: videoId, seconds: 2 }
  d.logo.assetId = logoId
  const key = coverRenderKey(d,'en',video,logo)
  assert.equal(coverRenderKey(parseCoverTemplate(serializeCoverTemplate(d)),'en',{...video},{...logo}),key)
  assert.notEqual(coverRenderKey(d,'tr',video,logo),key)
  assert.notEqual(coverRenderKey(d,'en',{...video,sha256:'a'.repeat(64)},logo),key)
  assert.notEqual(coverRenderKey(d,'en',video,{...logo,bytes:999}),key)
  assert.notEqual(coverRenderKey({...d,source:{...d.source,seconds:3}},'en',video,logo),key)
  assert.notEqual(coverRenderKey({...d,title:{...d.title,text:'Changed'}},'en',video,logo),key)
  assert.throws(() => coverRenderKey(d,'en',video,undefined), /unavailable/)
  assert.throws(() => coverRenderKey(d,'en',{...video,id:logoId},logo), /unavailable/)
  assert.equal(coverRenderKey(blankCoverTemplate(),'en',video,logo),coverRenderKey(blankCoverTemplate(),'en'))
})
