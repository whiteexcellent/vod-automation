import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  appendCoverLayer, blankCoverTemplate, coverLayers, coverLayerAssetIds, coverLayerRect, coverRenderKey,
  drawCoverLayers, moveCoverLayer, parseCoverTemplate, serializeCoverTemplate, validCoverTemplate,
  canMoveCoverLayer, duplicateCoverLayer, nudgeCoverLayer, captureCoverEditor, startCoverHistory,
  recordCoverHistory, undoCoverHistory, redoCoverHistory,
  COVER_WIDTH, COVER_HEIGHT, MAX_COVER_LAYERS, MAX_COVER_IMAGE_BYTES, MAX_COVER_HISTORY
} from '../src/cover-template.ts'
import type { CoverLayer, CoverAssetIdentity } from '../src/cover-template.ts'

const imageId = 'a'.repeat(32), logoId = 'b'.repeat(32)
const textLayer = (text: string): Extract<CoverLayer, {kind: 'text'}> => ({
  kind: 'text', style: {text, color: '#123456', size: 48, bold: true, x: 50, y: 50}, opacity: 75, rotation: -30
})
const raster = (kind: 'image' | 'logo', assetId: string): Exclude<CoverLayer, {kind: 'text'}> =>
  ({kind, assetId, x: 75, y: 25, width: kind === 'image' ? 80 : 20, opacity: 50, rotation: 45})
const asset = (id: string, bytes = 1024): CoverAssetIdentity => ({id, bytes, sha256: 'f'.repeat(64)})

test('v1 remains unchanged; v2 preserves overlay order and independent template snapshots', () => {
  const original = blankCoverTemplate()
  original.title.text = 'Legacy title'
  const first = appendCoverLayer(original, textLayer('Bottom'))
  const second = appendCoverLayer(first, raster('image', imageId))
  const third = appendCoverLayer(second, raster('logo', logoId))
  assert.equal(original.version, 1)
  assert.deepEqual(coverLayers(original), [])
  assert.deepEqual(coverLayers(first), [textLayer('Bottom')])
  assert.deepEqual(coverLayerAssetIds(third), [imageId, logoId])
  assert.equal(third.title.text, original.title.text)
  const reloaded = parseCoverTemplate(serializeCoverTemplate(third))
  assert.deepEqual(reloaded, third)
  const order = moveCoverLayer(coverLayers(reloaded), 2, 0)
  assert.deepEqual(order.map(l => l.kind), ['logo', 'text', 'image'])
  assert.deepEqual(coverLayers(third).map(l => l.kind), ['text', 'image', 'logo'])
  assert.throws(() => moveCoverLayer(order, 0, 3), /position/)
  assert.throws(() => moveCoverLayer(order, -1, 1), /position/)
  assert.equal(parseCoverTemplate(serializeCoverTemplate(original)).version, 1)
})

test('v2 strictly rejects unbounded and malformed layers and remote raster sources', () => {
  const t = appendCoverLayer(blankCoverTemplate(), textLayer('Valid'))
  const invalid = [
    {...textLayer('a'.repeat(141))},
    textLayer('line\nbreak'),
    {...textLayer('Valid'), opacity: -1},
    {...textLayer('Valid'), opacity: 100.1},
    {...textLayer('Valid'), rotation: 181},
    {...textLayer('Valid'), rotation: Infinity},
    {...textLayer('Valid'), style: {...textLayer('Valid').style, x: 0}},
    {...textLayer('Valid'), style: {...textLayer('Valid').style, color: 'red'}},
    {...textLayer('Valid'), extra: 1},
    {...raster('image', imageId), assetId: 'https://example.invalid/image.png'},
    {...raster('image', imageId), assetId: '../image.png'},
    {...raster('image', imageId), width: 101},
    {...raster('logo', logoId), width: 41},
    {...raster('image', imageId), x: -1},
    {...raster('logo', logoId), y: 101},
    {...raster('logo', logoId), url: 'https://example.invalid/logo.png'},
    {kind: 'video', assetId: imageId},
    null
  ]
  for (const layer of invalid) {
    assert(!validCoverTemplate({...t, layers: [layer]}))
    assert.throws(() => parseCoverTemplate(JSON.stringify({...t, layers: [layer]})))
  }
  assert(!validCoverTemplate({...t, layers: new Array(1)}))
  assert(!validCoverTemplate({...t, layers: new Array(MAX_COVER_LAYERS + 1).fill(textLayer('x'))}))
  assert(!validCoverTemplate({...t, version: 1}))
  assert(!validCoverTemplate({...t, version: 3}))
  assert(!validCoverTemplate({...blankCoverTemplate(), version: 2}))
  const max = {...t, layers: new Array(MAX_COVER_LAYERS).fill(textLayer('x'))}
  assert(validCoverTemplate(max))
  assert.throws(() => appendCoverLayer(max, textLayer('overflow')), /too many/)
})

test('duplicating a layer inserts an independent copy above it without altering the original design', () => {
  const base = appendCoverLayer(appendCoverLayer(blankCoverTemplate(), textLayer('Original')), raster('image', imageId))
  const original = serializeCoverTemplate(base)
  const duplicate = duplicateCoverLayer(base, 0)
  assert.deepEqual(duplicate.layers.map(l => l.kind), ['text', 'text', 'image'])
  assert.deepEqual(duplicate.layers[1], base.layers[0])
  const copy = duplicate.layers[1]
  assert.equal(copy.kind, 'text')
  if (copy.kind === 'text') copy.style.text = 'Changed'
  assert.equal(serializeCoverTemplate(base), original)
  assert.deepEqual(parseCoverTemplate(serializeCoverTemplate(duplicate)), duplicate)
  const imageCopy = duplicateCoverLayer(base, 1)
  assert.deepEqual(coverLayerAssetIds(imageCopy), [imageId, imageId])
  assert.notEqual(imageCopy.layers[1], imageCopy.layers[2])
  assert.throws(() => duplicateCoverLayer(base, 2), /position/)
  const full = {...base, layers: Array.from({length: MAX_COVER_LAYERS}, () => textLayer('Full'))}
  assert.throws(() => duplicateCoverLayer(full, 0), /too many/)
})

test('locked layers cannot move or be crossed; nudge respects text and raster coordinate bounds', () => {
  const locks = [false, true, false, false]
  assert.equal(canMoveCoverLayer(locks, 1, 2), false)
  assert.equal(canMoveCoverLayer(locks, 0, 3), false)
  assert.equal(canMoveCoverLayer(locks, 3, 0), false)
  assert.equal(canMoveCoverLayer(locks, 2, 3), true)
  assert.equal(canMoveCoverLayer(locks, 3, 2), true)
  assert.equal(canMoveCoverLayer(locks, 0, -1), false)
  assert.equal(canMoveCoverLayer(locks, 3, 3), false)
  const text = textLayer('Move')
  const movedText = nudgeCoverLayer(text, 100, -100)
  assert.deepEqual(movedText, {...text, style: {...text.style, x: 95, y: 5}})
  assert.equal(text.style.x, 50)
  const image = raster('image', imageId)
  assert.deepEqual(nudgeCoverLayer(image, 100, -100), {...image, x: 100, y: 0})
  assert.deepEqual(nudgeCoverLayer(image, -5, 1), {...image, x: 70, y: 26})
  assert.throws(() => nudgeCoverLayer(image, NaN, 0), /movement/)
  assert.throws(() => nudgeCoverLayer(image, 0, .5), /movement/)
})

test('editor history restores independent valid designs and locks; a new edit clears redo', () => {
  const base = blankCoverTemplate()
  const initial = captureCoverEditor(base, [])
  let history = startCoverHistory(initial)
  const layered = appendCoverLayer(base, textLayer('Layer'))
  const unlocked = captureCoverEditor(layered, [false])
  history = recordCoverHistory(history, unlocked)
  const locked = captureCoverEditor(layered, [true])
  history = recordCoverHistory(history, locked)
  assert.equal(recordCoverHistory(history, captureCoverEditor(layered, [true])), history)
  // Lock is session-only, so exported JSON and the render fingerprint do not change.
  assert.equal(locked.template, unlocked.template)
  assert.deepEqual(parseCoverTemplate(locked.template), layered)
  history = undoCoverHistory(history)
  assert.deepEqual(history.present, unlocked)
  history = undoCoverHistory(history)
  assert.deepEqual(history.present, initial)
  assert.equal(parseCoverTemplate(history.present.template).version, 1)
  history = redoCoverHistory(history)
  assert.deepEqual(history.present, unlocked)
  history = redoCoverHistory(history)
  assert.deepEqual(history.present, locked)
  history = undoCoverHistory(history)
  const changed = duplicateCoverLayer(layered, 0)
  const branch = captureCoverEditor(changed, [false, false])
  history = recordCoverHistory(history, branch)
  assert.deepEqual(history.present, branch)
  assert.equal(redoCoverHistory(history), history)
  changed.title.text = 'Later edit'
  assert.notEqual(parseCoverTemplate(history.present.template).title.text, changed.title.text)
  assert.throws(() => captureCoverEditor(layered, []), /locks/)
  assert.throws(() => captureCoverEditor(layered, new Array(1)), /locks/)
  assert.throws(() => captureCoverEditor({...layered, shade: -1}, [false]), /template/)
})

test('editor history is bounded and undo/redo exhaust at the retained boundary', () => {
  let history = startCoverHistory(captureCoverEditor(blankCoverTemplate(), []))
  for (let i = 1; i <= MAX_COVER_HISTORY + 5; i++) {
    history = recordCoverHistory(history, captureCoverEditor({...blankCoverTemplate(), filename: String(i)}, []))
  }
  assert.equal(history.past.length, MAX_COVER_HISTORY)
  for (let i = 0; i < MAX_COVER_HISTORY; i++) history = undoCoverHistory(history)
  assert.equal(parseCoverTemplate(history.present.template).filename, '5')
  assert.equal(undoCoverHistory(history), history)
  assert.equal(history.future.length, MAX_COVER_HISTORY)
  for (let i = 0; i < MAX_COVER_HISTORY; i++) history = redoCoverHistory(history)
  assert.equal(parseCoverTemplate(history.present.template).filename, String(MAX_COVER_HISTORY + 5))
  assert.equal(redoCoverHistory(history), history)
})

test('render key binds every layer identity, order, transform, opacity and total raster byte budget', () => {
  const base = blankCoverTemplate()
  base.source = {kind: 'image', assetId: imageId, seconds: 0}
  base.logo.assetId = logoId
  const t = appendCoverLayer(appendCoverLayer(appendCoverLayer(base, textLayer('T')), raster('image', imageId)), raster('logo', logoId))
  const source = asset(imageId), logo = asset(logoId), layers = [source, logo]
  const key = coverRenderKey(t, 'en', source, logo, layers)
  assert.equal(coverRenderKey(parseCoverTemplate(serializeCoverTemplate(t)), 'en', source, logo, layers), key)
  assert.notEqual(coverRenderKey(t, 'en', source, logo, [{...source, sha256: 'd'.repeat(64)}, logo]), key)
  assert.notEqual(coverRenderKey({...t, layers: moveCoverLayer(t.layers, 2, 1)}, 'en', source, logo, [logo, source]), key)
  assert.notEqual(coverRenderKey({...t, layers: [{...t.layers[0], opacity: 20}, ...t.layers.slice(1)]}, 'en', source, logo, layers), key)
  assert.notEqual(coverRenderKey({...t, layers: [{...t.layers[0], rotation: 1}, ...t.layers.slice(1)]}, 'en', source, logo, layers), key)
  assert.throws(() => coverRenderKey(t, 'en', source, logo, [source]), /unavailable/)
  assert.throws(() => coverRenderKey(t, 'en', source, logo, [logo, source]), /unavailable/)
  assert.throws(() => coverRenderKey(t, 'en', source, logo, [asset(imageId, MAX_COVER_IMAGE_BYTES + 1), logo]), /budget/)
  const bigSource = asset(imageId, MAX_COVER_IMAGE_BYTES), bigLogo = asset(logoId, MAX_COVER_IMAGE_BYTES)
  assert.doesNotThrow(() => coverRenderKey(t, 'en', bigSource, bigLogo, [bigSource, bigLogo]))
  const tooManyBytes = appendCoverLayer(t, raster('logo', logoId))
  assert.throws(() => coverRenderKey(tooManyBytes, 'en', bigSource, bigLogo, [bigSource, bigLogo, bigLogo]), /budget/)
})

test('rotated raster geometry preserves aspect ratio and keeps all corners inside the canvas', () => {
  for (const [width, height] of [[640, 360], [360, 640], [100, 100]]) {
    for (const rotation of [-180, -135, -90, 0, 30, 45, 90, 180]) {
      for (const [x, y] of [[0, 0], [0, 100], [100, 0], [100, 100], [50, 50]]) {
        const rect = coverLayerRect(width, height, {...raster('image', imageId), x, y, rotation, width: 100})
        assert(Math.abs(rect.width / rect.height - width / height) < 1e-9)
        const cos = Math.cos(rect.angle), sin = Math.sin(rect.angle)
        for (const sx of [-1, 1]) for (const sy of [-1, 1]) {
          const dx = sx * rect.width / 2, dy = sy * rect.height / 2
          const px = rect.x + cos * dx - sin * dy, py = rect.y + sin * dx + cos * dy
          assert(px >= -1e-8 && px <= COVER_WIDTH + 1e-8 && py >= -1e-8 && py <= COVER_HEIGHT + 1e-8)
        }
      }
    }
  }
  assert.throws(() => coverLayerRect(0, 100, raster('image', imageId)), /geometry/)
})

// Exercise the production layer drawing helper with a recording canvas and
// asynchronous fixture loader, including its actual draw order and context state.
function recordingCanvas() {
  const calls: unknown[][] = []
  const states: {alpha: number; angle: number; x: number; y: number}[] = []
  let angle = 0, x = 0, y = 0
  const ctx = {
    globalAlpha: 1,
    save() { states.push({alpha: this.globalAlpha, angle, x, y}) },
    restore() { const state = states.pop()!; this.globalAlpha = state.alpha; angle = state.angle; x = state.x; y = state.y },
    translate(a: number, b: number) { x += a; y += b },
    rotate(a: number) { angle += a },
    measureText(text: string) { return {width: text.length * 12} },
    fillText(text: string) { calls.push(['text', text, this.globalAlpha, angle, x, y]) },
    drawImage(media: unknown, dx: number, dy: number, w: number, h: number) {
      calls.push(['image', media, this.globalAlpha, angle, x, y, dx, dy, w, h])
    }
  }
  return {ctx: ctx as unknown as CanvasRenderingContext2D, calls, states}
}

test('actual renderer draws mixed layers in order with opacity, rotation and isolated canvas state', async () => {
  const {ctx, calls, states} = recordingCanvas()
  const loads: string[] = []
  const layers = [textLayer('Bottom'), raster('image', imageId), textLayer('   '), raster('logo', logoId), textLayer('Top')]
  await drawCoverLayers(ctx, layers, new AbortController().signal, async (id, draw) => {
    loads.push(id)
    await Promise.resolve()
    draw(id as unknown as CanvasImageSource, 240, 120)
  })
  assert.deepEqual(loads, [imageId, logoId])
  assert.deepEqual(calls.map(c => c.slice(0, 4)), [
    ['text', 'Bottom', .75, -Math.PI / 6],
    ['image', imageId, .5, Math.PI / 4],
    ['image', logoId, .5, Math.PI / 4],
    ['text', 'Top', .75, -Math.PI / 6]
  ])
  assert.equal(calls[0][4], 640); assert.equal(calls[0][5], 360)
  assert.equal(calls[1][6], -Number(calls[1][8]) / 2)
  assert.equal(calls[1][7], -Number(calls[1][9]) / 2)
  assert.equal(ctx.globalAlpha, 1)
  assert.equal(states.length, 0)
})

test('cancelled or failed image loads do not draw later layers or leak canvas state', async () => {
  const {ctx, calls, states} = recordingCanvas()
  const abort = new AbortController()
  const layers = [textLayer('First'), raster('image', imageId), textLayer('Never')]
  await assert.rejects(drawCoverLayers(ctx, layers, abort.signal, async (id, draw) => {
    abort.abort()
    draw(id as unknown as CanvasImageSource, 240, 120)
  }), {name: 'AbortError'})
  assert.deepEqual(calls.map(c => c[1]), ['First'])
  assert.equal(states.length, 0)
  calls.length = 0
  await assert.rejects(drawCoverLayers(ctx, layers, new AbortController().signal, async () => { throw new Error('fixture failure') }), /fixture failure/)
  assert.deepEqual(calls.map(c => c[1]), ['First'])
  assert.equal(ctx.globalAlpha, 1)
  assert.equal(states.length, 0)
})
