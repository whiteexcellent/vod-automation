import { test } from 'node:test'
import assert from 'node:assert/strict'
import { validHLS, overlayRange, validOverlayName } from '../src/extra-jobs.ts'
import { blank, addClip, updateRange, splitClip, moveClip, historyFor, edit, undo, redo, exportPayload, exportAllowed, parseDocument, timelineSignature, validProjectName, timelineCopyName, acknowledgeTimelineSave, shouldAutosaveTimeline, retainTimelineSelection, acceptJobUpdate, cancelEligible, resumeEligible } from '../src/timeline.ts'

test('non-destructive edits, split, reorder, undo and redo', () => {
  const first = addClip(blank(), 'asset-one')
  const cut = updateRange(first, first.segments[0].id, 1000, 5000)
  const split = splitClip(cut, cut.segments[0].id, 3000)
  assert.deepEqual(split.segments.map(x => [x.start_ms, x.end_ms]), [[1000,3000],[3000,5000]])
  assert.equal(first.segments[0].end_ms, 0)
  const moved = moveClip(split, split.segments[1].id, -1)
  let h = edit(edit(historyFor(cut), split), moved)
  h = undo(h); assert.deepEqual(h.present, split)
  h = redo(h); assert.deepEqual(h.present, moved)
  h = undo(h); h = edit(h, cut); assert.equal(h.future.length, 0)
  assert.deepEqual(exportPayload(split, ' Test '), { name: 'Test', mode: 'auto', segments: [
    {asset_id:'asset-one',start_ms:1000,end_ms:3000}, {asset_id:'asset-one',start_ms:3000,end_ms:5000}
  ] })
})
test('invalid or future documents rejected; copy concat cannot trim', () => {
  assert.throws(() => parseDocument({ schema_version: 2, segments: [], export_mode: 'auto' }))
  const doc = addClip(addClip(blank(), 'a'), 'b')
  assert.throws(() => updateRange(doc, doc.segments[0].id, 500, 100))
  const trimmed = updateRange(doc, doc.segments[0].id, 500, 1000)
  assert.equal(exportAllowed({ ...trimmed, export_mode: 'copy' }), false)
  assert.equal(exportAllowed({ ...doc, export_mode: 'copy' }), true)
  assert.deepEqual(parseDocument(trimmed), trimmed)
  assert.throws(() => parseDocument({ ...doc, segments: [doc.segments[0], doc.segments[0]] }))
})

test('unsupported document fields cannot be silently discarded on reopen', () => {
  const doc = addClip(blank(), 'asset-one')
  assert.throws(() => parseDocument({ ...doc, custom_layer: { text: 'do not lose' } }))
  assert.throws(() => parseDocument({ ...doc, segments: [{ ...doc.segments[0], fade: 100 }] }))
  assert.throws(() => parseDocument({ ...doc, export_mode: ['auto'] }))
  assert.throws(() => updateRange(doc, 'stale-clip', 0, 1000))
  assert.throws(() => addClip(doc, ''))
  assert.equal(moveClip(doc, doc.segments[0].id, 0.5), doc)
  assert.equal(exportAllowed({ ...doc, segments: [{ ...doc.segments[0], asset_id: '' }] }), false)
})

test('save acknowledgement only acknowledges the submitted snapshot', () => {
  const snapshot = addClip(blank(), 'asset-one')
  const newer = updateRange(snapshot, snapshot.segments[0].id, 100, 4000)
  const ack = acknowledgeTimelineSave('later edit', 'submitted', 'submitted', snapshot)
  assert.equal(ack.name, 'later edit')
  assert.equal(ack.signature, timelineSignature('submitted', snapshot))
  assert.notEqual(ack.signature, timelineSignature(ack.name, newer))
  const copy = acknowledgeTimelineSave('submitted', 'submitted', 'submitted (copy)', snapshot)
  assert.equal(copy.name, 'submitted (copy)')
  assert.equal(copy.signature, timelineSignature(copy.name, snapshot))
  assert.notEqual(copy.signature, timelineSignature(copy.name, newer))
})

test('autosave is debounced only for eligible dirty persisted projects and stops after errors', () => {
  const state = { projectId: 'p1', dirty: true, valid: true, available: true, busy: false, conflict: false, failed: false, pendingInput: false }
  assert(shouldAutosaveTimeline(state))
  for (const changed of [{ projectId: '' }, { dirty: false }, { valid: false }, { available: false }, { busy: true }, { conflict: true }, { failed: true }, { pendingInput: true }]) {
    assert.equal(shouldAutosaveTimeline({ ...state, ...changed }), false)
  }
})

test('UTF-8 project and export byte limits are distinct and copy preserves complete codepoints', () => {
  const unicode = '\u015f'.repeat(100)
  assert(validProjectName(unicode))
  assert(!validProjectName(unicode + 'a'))
  assert(!validProjectName(unicode, 180))
  assert(validProjectName(unicode.slice(0, 90), 180))
  assert(!validProjectName(' '))
  const copy = timelineCopyName('🎬'.repeat(50), ' (kopya)')
  assert(validProjectName(copy))
  assert(copy.endsWith(' (kopya)'))
  assert(!copy.includes('\ufffd'))
})

test('selection is invalidated when undo/delete removes the active clip', () => {
  const first = addClip(blank(), 'a')
  const second = addClip(first, 'b')
  const active = second.segments[1].id
  const h = edit(historyFor(first), second)
  assert.equal(retainTimelineSelection(h.present, active), active)
  assert.equal(retainTimelineSelection(undo(h).present, active), '')
  assert.equal(retainTimelineSelection(redo(undo(h)).present, active), active)
})

test('queue reads cannot replace a newer timestamp or an equal-time mutation with a stale request', () => {
  const first = '2026-01-01T00:00:00Z', later = '2026-01-01T00:00:00.001Z'
  assert(acceptJobUpdate(first, later, 4, 3))
  assert(!acceptJobUpdate(later, first, 3, 4))
  assert(!acceptJobUpdate(first, '2026-01-01T00:00:00.000Z', 5, 4))
  assert(acceptJobUpdate(first, '2026-01-01T00:00:00.000Z', 5, 6))
  assert(!acceptJobUpdate(first, 'invalid', 5, 6))
})

test('queue action eligibility preserves explicit waiting-space and reconciliation contract', () => {
  for (const state of ['queued', 'running', 'waiting_space']) {
    assert(cancelEligible({ state, cancel_requested: false }))
    assert(!cancelEligible({ state, cancel_requested: true }))
  }
  assert(!cancelEligible({ state: 'needs_review', cancel_requested: false }))
  for (const kind of ['media_export', 'media_download', 'media_hls_download', 'chat_overlay', 'composition_export', 'youtube_upload']) {
    assert(resumeEligible({ kind, state: 'waiting_space' }))
    assert(!resumeEligible({ kind, state: 'running' }))
  }
  for (const kind of ['youtube_upload', 'media_download', 'media_hls_download', 'youtube_metadata', 'youtube_playlist_add']) {
    assert(resumeEligible({ kind, state: 'needs_review' }))
    assert(!resumeEligible({ kind, state: 'needs_review', cancel_requested: true }))
  }
  for (const kind of ['media_export', 'chat_overlay', 'composition_export', 'youtube_thumbnail', 'media_verify_import', 'media_probe']) assert(!resumeEligible({ kind, state: 'needs_review' }))
  assert(cancelEligible({ kind: 'media_download', state: 'needs_review', cancel_requested: false }))
  assert(!cancelEligible({ kind: 'media_download', state: 'needs_review', cancel_requested: true }))
})

test('restricted HLS and explicit overlay range validation', () => {
  assert.equal(validHLS('https://example.org/video.m3u8', 'video.ts', 0, true), true)
  for (const url of ['http://example.org/video.m3u8', 'https://example.org/video.mp4', 'https://example.org/video.m3u8?key=x', 'https://kick.com/video.m3u8', 'https://example.org/video.m3u8#x']) {
    assert.equal(validHLS(url, 'video.ts', 0, true), false, url)
  }
  assert.equal(validHLS('https://example.org/video.m3u8', 'video.mp4', 0, true), false)
  assert.equal(validHLS('https://example.org/video.m3u8', 'video.ts', 0, false), false)
  assert.equal(validHLS('https://example.org/video.m3u8', 'video.ts', 1025, true), false)
  const start = '2026-01-01T12:00:00.000Z'
  const end = '2026-01-01T12:00:02.000Z'
  assert.deepEqual(overlayRange('Test', start, end), { channel:'test', start, end })
  assert.equal(overlayRange('test', end, start), null)
  assert.equal(overlayRange('test', start, '2026-01-06T00:00:00Z'), null)
  assert.equal(overlayRange('test', start, '2026-01-01T12:00:00.009Z'), null)
  assert.equal(validOverlayName('chat-overlay.mp4'), true)
  assert.equal(validOverlayName('../overlay.mp4'), false)
})
