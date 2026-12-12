import { parseDocument, validProjectName, MAX_CLIPS } from './timeline.ts'
import type { EditDocument } from './timeline.ts'
import { validComposition, MAX_COMPOSITION_CLIPS } from './composition.ts'
import type { CompositionDocument } from './composition.ts'
import { readMultitrack } from './multitrack.ts'
import type { MultitrackProject } from './multitrack.ts'

export type ProjectKind = 'timeline' | 'composition' | 'multitrack-v2' | 'multitrack-v3'
export interface RecoveryScope<K extends ProjectKind = ProjectKind> {
  dataId: string
  kind: K
  projectId: string
}
export interface ProjectSnapshot<K extends ProjectKind = ProjectKind> {
  name: string
  document: K extends 'timeline' ? EditDocument : K extends 'composition' ? CompositionDocument : MultitrackProject
}
export interface ProjectDraft<K extends ProjectKind = ProjectKind> {
  schemaVersion: 1
  scope: RecoveryScope<K>
  revision: number
  snapshot: ProjectSnapshot<K>
  baseSnapshot: ProjectSnapshot<K>
  savedAt: number
  recordId: string
  // The exact stored record. Only use it for comparing before replacement or
  // removal; never persist this token recursively or send it to the server.
  token: string
}
export interface RecoveryCandidate<K extends ProjectKind = ProjectKind> {
  draft: ProjectDraft<K>
  action: 'restore' | 'copy' | 'identical'
}
export type DraftStorage = Pick<Storage, 'length' | 'key' | 'getItem' | 'setItem' | 'removeItem'>
type Failure = { status: 'invalid' | 'unavailable' | 'quota' | 'limit' | 'conflict' | 'malformed' }
export type DraftWriteResult<K extends ProjectKind = ProjectKind> = { status: 'ok'; draft: ProjectDraft<K> } | { status: 'unchanged' } | Failure
export type DraftReadResult<K extends ProjectKind = ProjectKind> = { status: 'ok'; candidates: RecoveryCandidate<K>[]; malformed: number } | Failure
export type DraftClearResult = { status: 'ok' | 'absent' } | Failure

export const PROJECT_DRAFT_PREFIX = 'vod-studio:project-draft:v1:'
export const MAX_PROJECT_DRAFT_BYTES = 128 * 1024
// Two independently validated, bounded V3 project snapshots plus envelope.
export const MAX_LONG_PROJECT_DRAFT_BYTES = 2 * 1024 * 1024 + 4096
export const MAX_PROJECT_DRAFT_REVISIONS = 8
export const MAX_STORAGE_SCAN = 512
const encoder = new TextEncoder()
const id = (x: unknown): x is string => typeof x === 'string' && /^[A-Za-z0-9_-]{1,128}$/.test(x)
const assetId = (x: unknown): x is string => typeof x === 'string' && /^[a-f0-9]{32}$/.test(x)
const revisionOK = (x: unknown): x is number => typeof x === 'number' && Number.isSafeInteger(x) && x >= 1
const timestampOK = (x: unknown): x is number => typeof x === 'number' && Number.isSafeInteger(x) && x >= 0
const recordIdOK = (x: unknown): x is string => typeof x === 'string' && /^[a-f0-9]{32}$/.test(x)
const record = (v: unknown): v is Record<string, unknown> => !!v && typeof v === 'object' && !Array.isArray(v)
const fields = (v: unknown, required: string[], optional: string[] = []): v is Record<string, unknown> =>
  record(v) && required.every(k => Object.hasOwn(v, k)) && Object.keys(v).every(k => required.includes(k) || optional.includes(k))
const dense = (v: unknown, max: number): v is unknown[] =>
  Array.isArray(v) && v.length <= max && Array.from({length: v.length}, (_, i) => i).every(i => Object.hasOwn(v, i)) &&
  Object.keys(v).length === v.length
const wellFormed = (s: string): boolean => {
  for (const rune of s) {
    if (rune.length === 1 && rune.charCodeAt(0) >= 0xd800 && rune.charCodeAt(0) <= 0xdfff) return false
  }
  return true
}

function scopeOK(scope: unknown): scope is RecoveryScope {
  return fields(scope, ['dataId', 'kind', 'projectId']) &&
    id(scope.dataId) && id(scope.projectId) && (scope.kind === 'timeline' || scope.kind === 'composition' || scope.kind === 'multitrack-v2' || scope.kind === 'multitrack-v3')
}
function sameScope(a: RecoveryScope, b: RecoveryScope): boolean {
  return a.dataId === b.dataId && a.kind === b.kind && a.projectId === b.projectId
}
function prefix(scope: RecoveryScope): string {
  return PROJECT_DRAFT_PREFIX + scope.dataId + ':' + scope.kind + ':' + scope.projectId + ':'
}
function keyFor(scope: RecoveryScope, revision: number): string {
  return prefix(scope) + revision
}
function boundedString(raw: string, kind:ProjectKind): boolean {
  // Check the cheap code-unit length before allocating a UTF-8 buffer.
  const max=kind==='multitrack-v3'?MAX_LONG_PROJECT_DRAFT_BYTES:MAX_PROJECT_DRAFT_BYTES
  return raw.length <= max && encoder.encode(raw).length <= max
}

export function browserProjectDraftStorage(): DraftStorage | null {
  try { return typeof window === 'undefined' ? null : window.localStorage }
  catch { return null }
}

// Validate a strict, current editor snapshot, never an API response, upload
// payload or arbitrary object. No credentials, URLs, paths or provider state
// are included. Names and overlay text remain ordinary user-authored content.
function checkedSnapshot<K extends ProjectKind>(kind: K, raw: unknown): ProjectSnapshot<K> {
  if (!fields(raw, ['name', 'document']) || typeof raw.name !== 'string' || raw.name.length > 200 ||
      !validProjectName(raw.name) || encoder.encode(raw.name).length > 200 || !wellFormed(raw.name) ||
      /[\u0000-\u001f\u007f]/u.test(raw.name)) throw new Error('Invalid draft name')
  const d = raw.document
  if (kind === 'multitrack-v2'||kind==='multitrack-v3'){
    const project=readMultitrack(d)
    if(project.kind!==kind)throw new Error('Project version does not match recovery scope')
    return { name: raw.name, document: project } as ProjectSnapshot<K>
  }
  if (kind === 'timeline') {
    if (!fields(d, ['schema_version', 'segments', 'export_mode']) || !dense(d.segments, MAX_CLIPS)) throw new Error('Invalid timeline')
    for (const c of d.segments) {
      if (!fields(c, ['id', 'asset_id', 'start_ms', 'end_ms']) || !id(c.id) || !assetId(c.asset_id)) throw new Error('Invalid clip identity')
    }
    const doc = parseDocument(d)
    return { name: raw.name, document: doc } as ProjectSnapshot<K>
  }
  if (!fields(d, ['version', 'clips', 'layers', 'originalVolumePermille', 'fadeInMS', 'fadeOutMS'], ['canvas', 'soundtrack']) ||
      !dense(d.clips, MAX_COMPOSITION_CLIPS) || !dense(d.layers, 8)) throw new Error('Invalid composition')
  for (const c of d.clips) {
    if (!fields(c, ['assetId', 'startMS', 'endMS'])) throw new Error('Invalid composition clip')
  }
  for (const l of d.layers) {
    if (!record(l)) throw new Error('Invalid layer')
    const common = ['kind', 'startMS', 'endMS', 'x', 'y']
    if (l.kind === 'text') {
      if (!fields(l, [...common, 'text', 'color', 'fontSize']) || typeof l.text !== 'string' ||
          l.text.length > 2048 || !wellFormed(l.text) || typeof l.color !== 'string') throw new Error('Invalid text layer')
    } else if (l.kind === 'image') {
      if (!fields(l, [...common, 'assetId', 'width', 'height'])) throw new Error('Invalid image layer')
    } else throw new Error('Invalid layer kind')
  }
  if (Object.hasOwn(d, 'canvas') && !fields(d.canvas, ['width', 'height'])) throw new Error('Invalid canvas')
  if (Object.hasOwn(d, 'soundtrack') && !fields(d.soundtrack, ['assetId', 'sourceStartMS', 'startMS', 'endMS', 'volumePermille'])) throw new Error('Invalid soundtrack')
  if (!validComposition(d as unknown as CompositionDocument)) throw new Error('Invalid composition')
  // JSON round-trip detaches the validated document from reactive state.
  return { name: raw.name, document: JSON.parse(canonical(d)) } as ProjectSnapshot<K>
}

// Property order is irrelevant; array order, every field, string contents
// (including whitespace), and the name are significant. Do not use a partial
// signature or a hash when deciding whether a draft was actually saved.
function canonical(value: unknown): string {
  if (value === null || typeof value === 'string' || typeof value === 'boolean') return JSON.stringify(value)
  if (typeof value === 'number' && Number.isFinite(value)) return JSON.stringify(value)
  if (Array.isArray(value)) return '[' + value.map(canonical).join(',') + ']'
  if (record(value)) return '{' + Object.keys(value).sort().map(k => JSON.stringify(k) + ':' + canonical(value[k])).join(',') + '}'
  throw new Error('Unsupported draft value')
}
function equalChecked(a: ProjectSnapshot, b: ProjectSnapshot): boolean {
  return canonical(a) === canonical(b)
}
export function projectSnapshotsEqual<K extends ProjectKind>(kind: K, a: ProjectSnapshot<K>, b: ProjectSnapshot<K>): boolean {
  try { return equalChecked(checkedSnapshot(kind, a), checkedSnapshot(kind, b)) }
  catch { return false }
}

function decode<K extends ProjectKind>(raw: string, scope: RecoveryScope<K>, revision: number): ProjectDraft<K> {
  if (!boundedString(raw,scope.kind)) throw new Error('Oversized draft')
  const data: unknown = JSON.parse(raw)
  if (!fields(data, ['schemaVersion', 'scope', 'revision', 'snapshot', 'baseSnapshot', 'savedAt', 'recordId']) ||
      data.schemaVersion !== 1 || !scopeOK(data.scope) || !sameScope(data.scope, scope) ||
      !revisionOK(data.revision) || data.revision !== revision || !timestampOK(data.savedAt) ||
      !recordIdOK(data.recordId)) throw new Error('Invalid draft envelope')
  return {
    schemaVersion: 1,
    scope: { ...scope },
    revision,
    snapshot: checkedSnapshot(scope.kind, data.snapshot),
    baseSnapshot: checkedSnapshot(scope.kind, data.baseSnapshot),
    savedAt: data.savedAt,
    recordId: data.recordId,
    token: raw
  }
}
function storageFailure(error: unknown): Failure {
  const name = error && typeof error === 'object' && 'name' in error ? error.name : ''
  return { status: name === 'QuotaExceededError' || name === 'NS_ERROR_DOM_QUOTA_REACHED' ? 'quota' : 'unavailable' }
}

// Storage keys are revision-specific. Scan only a bounded number of entries;
// never silently choose an arbitrary "latest" draft or remove older revisions.
// An overfull or malformed store requires an explicit user-facing decision.
function scopedKeys(storage: DraftStorage, scope: RecoveryScope): string[] | null {
  const length = storage.length
  if (!Number.isSafeInteger(length) || length < 0 || length > MAX_STORAGE_SCAN) return null
  const keys = new Set<string>()
  const p = prefix(scope)
  for (let i = 0; i < length; i++) {
    const key = storage.key(i)
    if (typeof key === 'string' && key.startsWith(p)) keys.add(key)
  }
  return keys.size <= MAX_PROJECT_DRAFT_REVISIONS ? [...keys] : null
}
function keyRevision(scope: RecoveryScope, key: string): number | null {
  const suffix = key.slice(prefix(scope).length)
  if (!/^[1-9][0-9]{0,15}$/.test(suffix)) return null
  const revision = Number(suffix)
  return revisionOK(revision) && String(revision) === suffix ? revision : null
}
function classify<K extends ProjectKind>(draft: ProjectDraft<K>, revision: number, server: ProjectSnapshot<K>): RecoveryCandidate<K>['action'] {
  if (equalChecked(draft.snapshot, server)) return 'identical'
  // Same revision is not sufficient: a rollback/replaced database may reuse a
  // number. The exact saved base must match, otherwise only a copy is safe.
  return draft.revision === revision && equalChecked(draft.baseSnapshot, server) ? 'restore' : 'copy'
}

export function writeProjectDraft<K extends ProjectKind>(
  storage: DraftStorage | null, scope: RecoveryScope<K>, revision: number,
  snapshot: ProjectSnapshot<K>, baseSnapshot: ProjectSnapshot<K>, previousDraft?: ProjectDraft<K>
): DraftWriteResult<K> {
  let clean: ProjectSnapshot<K>, base: ProjectSnapshot<K>
  if (!scopeOK(scope) || !revisionOK(revision)) return { status: 'invalid' }
  try {
    clean = checkedSnapshot(scope.kind, snapshot)
    base = checkedSnapshot(scope.kind, baseSnapshot)
  } catch { return { status: 'invalid' } }
  // Nothing to recover. Do not clear an existing record implicitly.
  if (equalChecked(clean, base)) return { status: 'unchanged' }
  if (!storage) return { status: 'unavailable' }
  try {
    const key = keyFor(scope, revision)
    const keys = scopedKeys(storage, scope)
    if (!keys) return { status: 'limit' }
    const old = storage.getItem(key)
    if (old !== null) {
      let current: ProjectDraft<K>
      try { current = decode(old, scope, revision) }
      catch { return { status: 'malformed' } }
      if (equalChecked(current.snapshot, clean) && equalChecked(current.baseSnapshot, base)) return { status: 'ok', draft: current }
      // No implicit adoption or destruction of another window's draft.
      if (!previousDraft || !sameScope(previousDraft.scope, scope) || previousDraft.revision !== revision || previousDraft.token !== old) return { status: 'conflict' }
      // A revision number cannot be silently rebound to different base data.
      if (!equalChecked(current.baseSnapshot, base)) return { status: 'conflict' }
    } else {
      if (previousDraft) return { status: 'conflict' }
      if (keys.length >= MAX_PROJECT_DRAFT_REVISIONS) return { status: 'limit' }
    }
    // A unique generation prevents an A -> B -> A edit in one millisecond
    // from being mistaken for an earlier acknowledged storage record.
    const recordId = Array.from(crypto.getRandomValues(new Uint8Array(16)), n => n.toString(16).padStart(2, '0')).join('')
    const envelope = { schemaVersion: 1, scope: {...scope}, revision, snapshot: clean, baseSnapshot: base, savedAt: Date.now(), recordId }
    const raw = canonical(envelope)
    if (!boundedString(raw,scope.kind)) return { status: 'limit' }
    // localStorage does not expose a cross-tab transaction. Recheck before
    // replacing, then verify readback; storage-event handlers should surface
    // a concurrent change. No server mutation is ever performed here.
    if (storage.getItem(key) !== old) return { status: 'conflict' }
    storage.setItem(key, raw)
    if (storage.getItem(key) !== raw) return { status: 'conflict' }
    return { status: 'ok', draft: decode(raw, scope, revision) }
  } catch (error) { return storageFailure(error) }
}

export function readProjectDrafts<K extends ProjectKind>(
  storage: DraftStorage | null, scope: RecoveryScope<K>, serverRevision: number, serverSnapshot: ProjectSnapshot<K>
): DraftReadResult<K> {
  if (!scopeOK(scope) || !revisionOK(serverRevision)) return { status: 'invalid' }
  let server: ProjectSnapshot<K>
  try { server = checkedSnapshot(scope.kind, serverSnapshot) }
  catch { return { status: 'invalid' } }
  if (!storage) return { status: 'unavailable' }
  try {
    const keys = scopedKeys(storage, scope)
    if (!keys) return { status: 'limit' }
    const candidates: RecoveryCandidate<K>[] = []
    let malformed = 0
    for (const key of keys) {
      const raw = storage.getItem(key)
      if (raw === null) continue
      const revision = keyRevision(scope, key)
      if (revision === null) { malformed++; continue }
      try {
        const draft = decode(raw, scope, revision)
        candidates.push({ draft, action: classify(draft, serverRevision, server) })
      } catch { malformed++ }
    }
    candidates.sort((a, b) => b.draft.revision - a.draft.revision)
    return { status: 'ok', candidates, malformed }
  } catch (error) { return storageFailure(error) }
}

// This only returns a detached local snapshot after the caller explicitly
// chooses an allowed action. Re-evaluate against the newest server snapshot
// and the still-present exact record before restoring or creating a copy.
export function chooseProjectDraft<K extends ProjectKind>(
  draft: ProjectDraft<K>, scope: RecoveryScope<K>, serverRevision: number,
  serverSnapshot: ProjectSnapshot<K>, action: 'restore' | 'copy', storage?: DraftStorage | null
): ProjectSnapshot<K> | null {
  if (!scopeOK(scope) || !revisionOK(serverRevision) || !revisionOK(draft.revision)) return null
  try {
    const current = decode(draft.token, scope, draft.revision)
    if (storage !== undefined && (!storage || storage.getItem(keyFor(scope, draft.revision)) !== draft.token)) return null
    const server = checkedSnapshot(scope.kind, serverSnapshot)
    const allowed = classify(current, serverRevision, server)
    // Copy is also safe for a same-revision draft; restore is never safe for
    // a stale revision or a different base. Identical means no action needed.
    if (allowed === 'identical' || (action === 'restore' && allowed !== 'restore') || (action !== 'restore' && action !== 'copy')) return null
    return current.snapshot
  } catch { return null }
}

// Only remove the exact acknowledged/discarded draft, never a newer local
// edit written while a server save was in flight.
export function clearProjectDraft(storage: DraftStorage | null, draft: ProjectDraft): DraftClearResult {
  if (!scopeOK(draft.scope) || !revisionOK(draft.revision)) return { status: 'invalid' }
  try { decode(draft.token, draft.scope, draft.revision) }
  catch { return { status: 'invalid' } }
  if (!storage) return { status: 'unavailable' }
  try {
    const key = keyFor(draft.scope, draft.revision)
    const raw = storage.getItem(key)
    if (raw === null) return { status: 'absent' }
    if (raw !== draft.token) return { status: 'conflict' }
    storage.removeItem(key)
    return storage.getItem(key) === null ? { status: 'ok' } : { status: 'conflict' }
  } catch (error) { return storageFailure(error) }
}
