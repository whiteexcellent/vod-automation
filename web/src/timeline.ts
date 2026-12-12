import { isHardwareEncoder } from './api.ts'
import type { HardwareEncoder, MediaExportPayload } from './api.ts'

export type ExportMode = 'auto' | 'copy' | 'encode'
export interface Clip { id: string; asset_id: string; start_ms: number; end_ms: number }
export interface EditDocument { schema_version: 1; segments: Clip[]; export_mode: ExportMode }
export interface History { past: EditDocument[]; present: EditDocument; future: EditDocument[] }
export const MAX_CLIPS = 32
export const MAX_MS = 7 * 24 * 60 * 60 * 1000
export const blank = (): EditDocument => ({ schema_version: 1, segments: [], export_mode: 'auto' })
export function newID(): string {
  return typeof crypto.randomUUID === 'function' ? crypto.randomUUID() :
    Array.from(crypto.getRandomValues(new Uint8Array(16)), n => n.toString(16).padStart(2, '0')).join('')
}
export function validRange(start: number, end: number): boolean {
  return Number.isSafeInteger(start) && Number.isSafeInteger(end) && start >= 0 && end >= 0 &&
    start <= MAX_MS && end <= MAX_MS && (end === 0 || end > start)
}
export function parseDocument(raw: unknown): EditDocument {
  const fields = (value: unknown, allowed: string[]) => !!value && typeof value === 'object' &&
    !Array.isArray(value) && Object.keys(value).every(key => allowed.includes(key))
  if (!fields(raw, ['schema_version', 'segments', 'export_mode'])) throw new Error('Invalid project document')
  const x = raw as Partial<EditDocument>
  if (x.schema_version !== 1 || !Array.isArray(x.segments) || x.segments.length > MAX_CLIPS ||
      typeof x.export_mode !== 'string' || !['auto', 'copy', 'encode'].includes(x.export_mode)) throw new Error('Unsupported project document version')
  const ids = new Set<string>()
  const segments = x.segments.map(clip => {
    if (!fields(clip, ['id', 'asset_id', 'start_ms', 'end_ms']) || typeof clip.id !== 'string' || !clip.id || ids.has(clip.id) ||
        typeof clip.asset_id !== 'string' || !clip.asset_id || !validRange(clip.start_ms, clip.end_ms)) {
      throw new Error('Invalid timeline segment')
    }
    ids.add(clip.id)
    return { id: clip.id, asset_id: clip.asset_id, start_ms: clip.start_ms, end_ms: clip.end_ms }
  })
  return { schema_version: 1, segments, export_mode: x.export_mode as ExportMode }
}
export const timelineSignature = (name: string, document: EditDocument) => JSON.stringify({ name: name.trim(), document })
const utf8Length = (value: string) => new TextEncoder().encode(value).length
export const validProjectName = (name: string, maxBytes = 200) => !!name.trim() && utf8Length(name.trim()) <= maxBytes
export function timelineCopyName(name: string, suffix: string): string {
  let base = ''
  for (const rune of name.trim()) {
    if (utf8Length(base + rune + suffix) > 200) break
    base += rune
  }
  return base.trimEnd() + suffix
}
export function acknowledgeTimelineSave(currentName: string, submittedName: string, storedName: string, snapshot: EditDocument) {
  return { name: currentName === submittedName ? storedName : currentName, signature: timelineSignature(storedName, snapshot) }
}
export function shouldAutosaveTimeline(s: { projectId: string; dirty: boolean; valid: boolean; available: boolean; busy: boolean; conflict: boolean; failed: boolean; pendingInput: boolean }) {
  return !!s.projectId && s.dirty && s.valid && s.available && !s.busy && !s.conflict && !s.failed && !s.pendingInput
}
export function retainTimelineSelection(doc: EditDocument, activeId: string): string {
  return doc.segments.some(clip => clip.id === activeId) ? activeId : ''
}
// Server job timestamps are millisecond precision, and Go may omit a zero
// fractional part. Use actual time, with request order to fence equal-time
// stale reads that were started before a mutation response.
export function acceptJobUpdate(current: string, incoming: string, currentOrder: number, incomingOrder: number): boolean {
  const a = Date.parse(current), b = Date.parse(incoming)
  if (!Number.isFinite(b)) return false
  if (!Number.isFinite(a)) return true
  return b > a || b === a && incomingOrder >= currentOrder
}
export function cancelEligible(job: { kind?: string; state: string; cancel_requested: boolean }): boolean {
  return (['queued', 'running', 'waiting_space'].includes(job.state) || (job.state === 'needs_review' && ['media_download','media_hls_download'].includes(job.kind || ''))) && !job.cancel_requested
}
export function resumeEligible(job: { kind: string; state: string; cancel_requested?: boolean }): boolean {
  if (job.kind === 'multitrack_full_export') return job.state === 'canceled' ? job.cancel_requested === true : !job.cancel_requested && ['waiting_space','needs_review'].includes(job.state)
  if (job.cancel_requested) return false
  return (job.state === 'waiting_space' && ['media_export', 'media_download', 'media_hls_download', 'chat_overlay', 'composition_export', 'multitrack_export','multitrack_preview', 'media_proxy', 'youtube_upload','channel_archive'].includes(job.kind)) ||
    (job.state === 'needs_review' && ['youtube_upload', 'media_download', 'media_hls_download', 'youtube_metadata', 'youtube_playlist_add', 'media_proxy','channel_archive'].includes(job.kind))
}
export const historyFor = (doc: EditDocument): History => ({ past: [], present: doc, future: [] })
export function edit(history: History, doc: EditDocument): History {
  if (JSON.stringify(history.present) === JSON.stringify(doc)) return history
  return { past: [...history.past.slice(-49), history.present], present: doc, future: [] }
}
export function undo(history: History): History {
  if (!history.past.length) return history
  return { past: history.past.slice(0, -1), present: history.past.at(-1)!, future: [history.present, ...history.future] }
}
export function redo(history: History): History {
  if (!history.future.length) return history
  return { past: [...history.past, history.present], present: history.future[0], future: history.future.slice(1) }
}
export function updateRange(doc: EditDocument, id: string, start: number, end: number): EditDocument {
  if (!validRange(start, end) || !doc.segments.some(clip => clip.id === id)) throw new Error('Invalid time range')
  return { ...doc, segments: doc.segments.map(clip => clip.id === id ? { ...clip, start_ms: start, end_ms: end } : clip) }
}
export function addClip(doc: EditDocument, assetID: string): EditDocument {
  if (typeof assetID !== 'string' || !assetID) throw new Error('Missing asset')
  if (doc.segments.length >= MAX_CLIPS) throw new Error('Maximum of 32 clips')
  return { ...doc, segments: [...doc.segments, { id: newID(), asset_id: assetID, start_ms: 0, end_ms: 0 }] }
}
export function splitClip(doc: EditDocument, id: string, at: number): EditDocument {
  const index = doc.segments.findIndex(x => x.id === id)
  const clip = doc.segments[index]
  if (!clip || !validRange(clip.start_ms, at) || at === 0 ||
      (clip.end_ms !== 0 && at >= clip.end_ms) || doc.segments.length >= MAX_CLIPS) throw new Error('Invalid split point')
  const result = [...doc.segments]
  result.splice(index, 1, { ...clip, end_ms: at }, { ...clip, id: newID(), start_ms: at })
  return { ...doc, segments: result }
}
export function moveClip(doc: EditDocument, id: string, delta: number): EditDocument {
  const index = doc.segments.findIndex(x => x.id === id)
  const target = index + delta
  if (!Number.isSafeInteger(delta) || index < 0 || target < 0 || target >= doc.segments.length || target === index) return doc
  const result = [...doc.segments]
  const [clip] = result.splice(index, 1)
  result.splice(target, 0, clip)
  return { ...doc, segments: result }
}
export function exportPayload(doc: EditDocument, name: string, hardwareEncoder?: HardwareEncoder): MediaExportPayload {
  return {
    segments: doc.segments.map(({ asset_id, start_ms, end_ms }) => ({ asset_id, start_ms, end_ms })),
    mode: doc.export_mode,
    name: name.trim(),
    ...(doc.export_mode === 'encode' && isHardwareEncoder(hardwareEncoder) ? { hardware_encoder: hardwareEncoder } : {})
  }
}
export function exportAllowed(doc: EditDocument): boolean {
  return doc.segments.length > 0 && doc.segments.length <= MAX_CLIPS &&
    ['auto', 'copy', 'encode'].includes(doc.export_mode) &&
    doc.segments.every(clip => !!clip.asset_id && validRange(clip.start_ms, clip.end_ms)) &&
    !(doc.export_mode === 'copy' && doc.segments.length > 1 &&
      doc.segments.some(clip => clip.start_ms !== 0 || clip.end_ms !== 0))
}
