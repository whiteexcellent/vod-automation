import test from 'node:test'
import assert from 'node:assert/strict'
import { appendCoverLayer, blankCoverTemplate, coverLayers, serializeCoverTemplate } from '../src/cover-template.ts'
import type { CoverAssetIdentity } from '../src/cover-template.ts'
import { CoverPortableAssetError, readCoverTemplateImport, serializePortableCover } from '../src/cover-persistence.ts'

const asset = (id: string, hash: string, bytes = 1024): CoverAssetIdentity => ({ id: id.repeat(32), sha256: hash.repeat(64), bytes })
const video = asset('1', 'a', 4096)
const image = asset('2', 'b')
const otherImage = asset('3', 'c')

function fixture() {
  const base = blankCoverTemplate()
  base.source = { kind: 'video', assetId: video.id, seconds: 7.125 }
  base.logo.assetId = image.id
  let template = appendCoverLayer(base, { kind: 'text', style: { ...base.title, text: 'Test' }, opacity: 90, rotation: 2 })
  template = appendCoverLayer(template, { kind: 'image', assetId: otherImage.id, x: 20, y: 40, width: 60, opacity: 70, rotation: 5 })
  template = appendCoverLayer(template, { kind: 'logo', assetId: image.id, x: 10, y: 30, width: 20, opacity: 100, rotation: 0 })
  const locks = [true, false, true]
  return { template, locks, portable: serializePortableCover(template, locks, video, image, [otherImage, image]) }
}

test('portable template preserves settings, frame timestamp, repeated refs, order and locks', () => {
  const { template, locks, portable } = fixture()
  const raw = JSON.parse(portable)
  assert.deepEqual(raw.inputs.map((input: {kind: string}) => input.kind), ['source_video', 'logo', 'layer_image', 'layer_logo'])
  assert.deepEqual(readCoverTemplateImport(portable, [image, otherImage], [video]), { template, locks, portable: true, rebound: 0 })
  const legacy = readCoverTemplateImport(serializeCoverTemplate(template), [], [])
  assert.deepEqual(legacy, { template, locks: [false, false, false], portable: false, rebound: 0 })
})

test('rebinds by exact content and correct media kind, never by colliding ID or filename', () => {
  const { template, locks, portable } = fixture()
  const before = structuredClone(template)
  const movedVideo = asset('4', 'a', 4096)
  const movedLogo = asset('5', 'b')
  const movedImage = asset('6', 'c')
  const wrongVideo = asset('1', 'd', 4096)
  const wrongLogo = asset('2', 'b', 2048)
  const alternativeLogo = asset('7', 'b')
  const imported = readCoverTemplateImport(portable, [wrongLogo, alternativeLogo, movedImage, movedLogo], [wrongVideo, movedVideo])
  assert.equal(imported.rebound, 4)
  assert.deepEqual(imported.locks, locks)
  assert.deepEqual(imported.template.source, { ...template.source, assetId: movedVideo.id })
  assert.equal(imported.template.logo.assetId, movedLogo.id)
  assert.deepEqual(coverLayers(imported.template), [template.layers[0], { ...template.layers[1], assetId: movedImage.id }, { ...template.layers[2], assetId: movedLogo.id }])
  assert.deepEqual(template, before)
  // When both original and content-equivalent IDs exist, retain the original.
  assert.equal(readCoverTemplateImport(portable, [movedLogo, image, otherImage], [movedVideo, video]).rebound, 0)
})

test('missing, wrong-kind, wrong-size, changed and conflicted catalog entries fail atomically', () => {
  const { portable, template } = fixture()
  const before = structuredClone(template)
  assert.throws(() => readCoverTemplateImport(portable, [image, otherImage, video], []), CoverPortableAssetError)
  assert.throws(() => readCoverTemplateImport(portable, [asset('2', 'd'), otherImage], [video]), CoverPortableAssetError)
  assert.throws(() => readCoverTemplateImport(portable, [asset('2', 'b', 999), otherImage], [video]), CoverPortableAssetError)
  assert.throws(() => readCoverTemplateImport(portable, [asset('2', 'd'), image, otherImage], [video]), CoverPortableAssetError)
  assert.throws(() => readCoverTemplateImport(portable, [image], [video]), CoverPortableAssetError)
  assert.deepEqual(template, before)
})

test('malformed or unsupported envelope is rejected before matching; solid legacy/portable remain usable', () => {
  const { portable, template, locks } = fixture()
  const raw = JSON.parse(portable)
  const read = (value: unknown) => readCoverTemplateImport(JSON.stringify(value), [image, otherImage], [video])
  assert.throws(() => read({ ...raw, version: 2 }), /unsupported portable/)
  assert.throws(() => read({ ...raw, inputs: raw.inputs.slice(0, -1) }), /manifest mismatch/)
  assert.throws(() => read({ ...raw, inputs: [raw.inputs[1], raw.inputs[0], ...raw.inputs.slice(2)] }), /manifest mismatch/)
  assert.throws(() => read({ ...raw, inputs: [{ ...raw.inputs[0], sha256: 'bad' }, ...raw.inputs.slice(1)] }), /manifest mismatch/)
  assert.throws(() => read({ ...raw, inputs: [{ ...raw.inputs[0], path: 'bad' }, ...raw.inputs.slice(1)] }), /manifest mismatch/)
  assert.throws(() => read({ ...raw, inputs: [...raw.inputs.slice(0, 3), { ...raw.inputs[3], sha256: otherImage.sha256 }] }), /manifest mismatch/)
  assert.throws(() => read({ ...raw, locks: [true] }), /locks/)
  assert.throws(() => readCoverTemplateImport(' '.repeat(32769), [], []), /32 KiB/)
  assert.throws(() => serializePortableCover(template, locks, video, image, [otherImage, { ...image, sha256: otherImage.sha256 }]), /manifest mismatch/)
  const blank = blankCoverTemplate()
  assert.deepEqual(readCoverTemplateImport(serializePortableCover(blank, []), [], []), { template: blank, locks: [], portable: true, rebound: 0 })
  assert.throws(() => serializePortableCover({ ...blank, source: { kind: 'image', assetId: image.id, seconds: 0 } }, []), /asset unavailable/)
})
