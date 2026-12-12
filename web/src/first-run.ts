import type { Health, Storage } from './api.ts'

export type FirstRunTarget = 'channels' | 'youtube' | 'studio'
export type Readiness = 'available' | 'unavailable' | 'unknown'
export type ProviderChoice = 'later' | 'skip'
export type FirstRunReaders = { health: () => Promise<Health>; storage: () => Promise<Storage> }
export type LocalReadiness = { scope: string; checkedAt: number; storage: Storage | null; health: Health }

export type GuideLanguage = 'tr' | 'en'
export type GuideIntent = 'local' | 'integrations'
export type CheckDecision = 'reviewed' | 'skipped'
export type FirstRunProgress = {
  step: number; language: GuideLanguage | ''; intent: GuideIntent | '';
  kick: ProviderChoice | ''; youtube: ProviderChoice | '';
  system: CheckDecision | ''; test: CheckDecision | ''; completed: boolean
}
export type GuideStorage = Pick<StorageLike, 'getItem' | 'setItem'>
type StorageLike = { getItem(key: string): string | null; setItem(key: string, value: string): void }
export type GuidePersistence = 'saved' | 'new' | 'invalid' | 'unavailable' | 'ephemeral'
const guidePrefix = 'vod-studio:first-run:v1:'
const maxIdentityLength = 256
const maxDraftLength = 2048

function validIdentity(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= maxIdentityLength && value.trim() === value && !/[\x00-\x1f\x7f]/.test(value)
}

// The two identity fields must match on both sides of the storage read. An
// unidentifiable or replaced Core cannot certify a multi-request observation.
export function firstRunScope(health: Health | null, online: boolean, demo: boolean): string {
  return !demo && online && health?.status === 'ok' && validIdentity(health.data_id) && validIdentity(health.instance_id)
    ? JSON.stringify([health.data_id, health.instance_id]) : ''
}

// Progress follows the durable data identity across restarts. Readiness is
// deliberately more restrictive and follows both data and process identity.
export function firstRunDataId(health: Health | null, online: boolean, demo: boolean): string {
  return firstRunScope(health, online, demo) ? health!.data_id! : ''
}

export function firstRunContext(dataId: string, demo: boolean): string {
  return demo ? 'demo' : validIdentity(dataId) ? `live:${JSON.stringify(dataId)}` : 'unidentified'
}

export function emptyFirstRunProgress(): FirstRunProgress {
  return { step: 0, language: '', intent: '', kick: '', youtube: '', system: '', test: '', completed: false }
}

function validProgress(input: unknown): input is FirstRunProgress {
  if (!input || typeof input !== 'object' || Array.isArray(input)) return false
  const p = input as FirstRunProgress
  if (Object.keys(input).length !== 8 || !Number.isInteger(p.step) || p.step < 0 || p.step > 7 || typeof p.completed !== 'boolean' ||
      !['', 'tr', 'en'].includes(p.language) || !['', 'local', 'integrations'].includes(p.intent) ||
      !['', 'later', 'skip'].includes(p.kick) || !['', 'later', 'skip'].includes(p.youtube) ||
      !['', 'reviewed', 'skipped'].includes(p.system) || !['', 'reviewed', 'skipped'].includes(p.test)) return false
  if (p.intent === 'local' && (p.kick !== 'skip' || p.youtube !== 'skip')) return false
  if (!p.intent && (p.kick || p.youtube)) return false
  return !(p.step > 0 && !p.language || p.step > 1 && !p.intent || p.step > 2 && !p.system ||
    p.step > 3 && !p.kick || p.step > 4 && !p.youtube || p.step > 6 && !p.test || p.completed && p.step !== 7)
}

export function browserGuideStorage(): GuideStorage | null {
  try { return typeof window === 'undefined' ? null : window.localStorage } catch { return null }
}

export function firstRunStorageKey(dataId: string): string {
  return validIdentity(dataId) ? guidePrefix + JSON.stringify(dataId) : ''
}

export function readFirstRunProgress(storage: GuideStorage | null, dataId: string): { progress: FirstRunProgress; status: GuidePersistence } {
  const fallback = (status: GuidePersistence) => ({ progress: emptyFirstRunProgress(), status })
  const key = firstRunStorageKey(dataId)
  if (!key) return fallback('ephemeral')
  if (!storage) return fallback('unavailable')
  let raw: string | null
  try { raw = storage.getItem(key) } catch { return fallback('unavailable') }
  if (raw === null) return fallback('new')
  if (typeof raw !== 'string' || raw.length > maxDraftLength) return fallback('invalid')
  try {
    const value = JSON.parse(raw)
    if (!value || typeof value !== 'object' || Object.keys(value).length !== 3 || value.schema !== 1 || value.dataId !== dataId || !validProgress(value.progress)) return fallback('invalid')
    return { progress: value.progress, status: 'saved' }
  } catch { return fallback('invalid') }
}

export function writeFirstRunProgress(storage: GuideStorage | null, dataId: string, progress: FirstRunProgress): GuidePersistence {
  const key = firstRunStorageKey(dataId)
  if (!key) return 'ephemeral'
  if (!validProgress(progress)) return 'invalid'
  if (!storage) return 'unavailable'
  try { storage.setItem(key, JSON.stringify({ schema: 1, dataId, progress })); return 'saved' } catch { return 'unavailable' }
}

export function chooseGuideIntent(progress: FirstRunProgress, intent: GuideIntent): FirstRunProgress {
  if (progress.step !== 1 || progress.intent === intent) return progress
  return { ...progress, intent, kick: intent === 'local' ? 'skip' : '', youtube: intent === 'local' ? 'skip' : '', completed: false }
}

export function chooseGuideProvider(progress: FirstRunProgress, target: 'kick' | 'youtube', choice: ProviderChoice): FirstRunProgress {
  if (progress.intent !== 'integrations' || progress.step !== (target === 'kick' ? 3 : 4)) return progress
  return { ...progress, [target]: choice, completed: false }
}

export function canGuideHandoff(progress: FirstRunProgress, target: 'kick' | 'youtube', dataId: string): boolean {
  return validIdentity(dataId) && progress.intent === 'integrations' && progress.step === (target === 'kick' ? 3 : 4)
}

// A reviewed check is an acknowledgement of a current session snapshot,
// never a readiness certificate. Explicit skip is the alternative.
export function advanceFirstRun(progress: FirstRunProgress, language: GuideLanguage, reviewed = false, skipCheck = false): FirstRunProgress | null {
  const p = { ...progress, completed: false }
  switch (p.step) {
    case 0: p.language = language; break
    case 1: if (!p.intent) return null; break
    case 2: case 6: {
      if (!skipCheck && !reviewed) return null
      p[p.step === 2 ? 'system' : 'test'] = skipCheck ? 'skipped' : 'reviewed'
      break
    }
    case 3: if (!p.kick) return null; break
    case 4: if (!p.youtube) return null; break
    case 5: break
    case 7: p.completed = true; return validProgress(p) ? p : null
    default: return null
  }
  p.step++
  return validProgress(p) ? p : null
}

export function backFirstRun(progress: FirstRunProgress): FirstRunProgress {
  return progress.step > 0 ? { ...progress, step: progress.step - 1, completed: false } : progress
}

export function capabilityState(health: Health | null, key: string, online: boolean, demo: boolean): Readiness {
  if (demo || !online || health?.status !== 'ok') return 'unknown'
  const available = health.capabilities?.[key]?.available
  return available === true ? 'available' : available === false ? 'unavailable' : 'unknown'
}

export const localGuideCapabilities = ['local_assets', 'projects', 'job_queue', 'media_probe', 'media_export'] as const

export function localGuideReadiness(result: LocalReadiness | null, scope: string): Readiness {
  const checked = currentReadiness(result, scope)
  if (!checked) return 'unknown'
  const states = [...localGuideCapabilities.map(key => capabilityState(checked.health, key, true, false)), storageState(checked.storage)]
  return states.includes('unavailable') ? 'unavailable' : states.every(state => state === 'available') ? 'available' : 'unknown'
}

export function storageState(storage: Storage | null): Readiness {
  if (!storage || ![storage.free_bytes, storage.reserve_bytes, storage.max_import_bytes].every(n => Number.isSafeInteger(n) && n >= 0)) return 'unknown'
  return storage.free_bytes > storage.reserve_bytes ? 'available' : 'unavailable'
}

export async function readLocalReadiness(readers: FirstRunReaders, expected: string, now = Date.now): Promise<LocalReadiness> {
  if (!expected) throw new Error('missing Core identity')
  const first = await readers.health()
  if (firstRunScope(first, true, false) !== expected) throw new Error('Core changed')
  // Missing/unreadable disk information is unknown, never zero or ready.
  const storage = await readers.storage().catch(() => null)
  const last = await readers.health()
  if (firstRunScope(last, true, false) !== expected) throw new Error('Core changed')
  return { scope: expected, checkedAt: now(), storage: storageState(storage) === 'unknown' ? null : storage, health: last }
}

export function currentReadiness(result: LocalReadiness | null, scope: string): LocalReadiness | null {
  return scope && result?.scope === scope ? result : null
}
