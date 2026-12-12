import type { Asset, Health, Page } from './api.ts'
import {adminFetch,adminSession} from './admin-session.ts'
import { captureCoverEditor, coverLayers, coverRenderKey, parseCoverTemplate, COVER_TEMPLATE_LIMIT } from './cover-template.ts'
import type { CoverAssetIdentity, CoverEditorSnapshot, CoverTemplate } from './cover-template.ts'

export const COVER_PERSISTENCE = 'cover_persistence'
export class CoverAPIError extends Error {
  readonly status: number
  constructor(status: number, message: string) { super(message); this.status = status; this.name = 'CoverAPIError' }
}
export type CoverScope = { dataId: string; instanceId: string }
export type CoverReference = { kind: string; id: string }
export type CoverInput = CoverReference & { sha256: string; bytes: number }
export type CoverDraft = {
  id: string; revision: number; name: string; template: string; template_sha256: string
  locks: boolean[]; references: CoverReference[]; created_at: string; updated_at: string
}
export type CoverDraftWrite = {
  id: string; expected_revision: number; name: string; template: string; locks: readonly boolean[]
}
export type CoverExportWrite = {
  export_id: string; revision: number; template_sha256: string; name: string
  language: 'tr' | 'en'; inputs: CoverInput[]; image_base64: string
}
export type CoverPublication = {
  asset: Asset
  provenance: {
    version: 1; asset_id: string; name: string; sha256: string; bytes: number; width: number; height: number
    mime: string; renderer: string; input_verification: string; language: 'tr' | 'en'
    draft: CoverDraft; inputs: CoverInput[]; created_at: string
  }
}
const validID = (id: unknown): id is string => typeof id === 'string' && /^[a-f0-9]{32}$/.test(id)
const validSHA = (s: unknown): s is string => typeof s === 'string' && /^[a-f0-9]{64}$/.test(s)
export const sameCoverScope = (a: CoverScope | null, b: CoverScope | null) =>
  !!a && !!b && a.dataId === b.dataId && a.instanceId === b.instanceId

export function scopeFromHealth(health: Health): CoverScope | null {
  return validID(health.data_id) && typeof health.instance_id === 'string' && health.instance_id.length > 0 && health.instance_id.length <= 128
    ? { dataId: health.data_id, instanceId: health.instance_id } : null
}
export function validCoverName(name: string): boolean {
  return name === name.trim() && name.length > 0 && name.length <= 100 && new TextEncoder().encode(name).length <= 200 &&
    !/[\u0000-\u001f\u007f-\u009f\u2028-\u202e\u2066-\u2069]/u.test(name)
}
export function coverDraftMatches(draft: CoverDraft | null, name: string, snapshot: CoverEditorSnapshot | null): boolean {
  return !!draft && !!snapshot && draft.name === name && draft.template === snapshot.template &&
    draft.locks.length === snapshot.locks.length && draft.locks.every((v,i) => v === snapshot.locks[i])
}

// Editor equality allows a server-stored portable JSON string to have
// different whitespace. Receipt validation below still compares exact bytes.
export function coverDraftMatchesEditor(draft: CoverDraft | null, name: string, snapshot: CoverEditorSnapshot | null): boolean {
  if (!draft || !snapshot || draft.name !== name) return false
  try {
    const stored = captureCoverEditor(parseCoverTemplate(draft.template),draft.locks)
    return stored.template === snapshot.template && stored.locks.length === snapshot.locks.length &&
      stored.locks.every((v,i) => v === snapshot.locks[i])
  } catch { return false }
}

// Reuse an uncertain create only when the request is identical. If the
// user edits after an ambiguous ACK, an explicit save/copy uses a fresh
// ID rather than repeatedly colliding with the possibly committed draft.
export function prepareCoverCreate(pending: CoverDraftWrite | null, name: string, snapshot: CoverEditorSnapshot): CoverDraftWrite {
  if (pending?.expected_revision === 0 && pending.name === name && pending.template === snapshot.template &&
      pending.locks.length === snapshot.locks.length && pending.locks.every((v,i) => v === snapshot.locks[i])) return pending
  return {id:newCoverID(),expected_revision:0,name,template:snapshot.template,locks:[...snapshot.locks]}
}

export function coverReferences(template: CoverTemplate): CoverReference[] {
  const refs: CoverReference[] = []
  if (template.source.kind !== 'solid') refs.push({ kind: 'source_' + template.source.kind, id: template.source.assetId })
  if (template.logo.assetId) refs.push({ kind: 'logo', id: template.logo.assetId })
  for (const layer of coverLayers(template)) if (layer.kind !== 'text') refs.push({ kind: 'layer_' + layer.kind, id: layer.assetId })
  return refs
}
export function coverManifest(template: CoverTemplate, lang: 'tr' | 'en', source?: CoverAssetIdentity, logo?: CoverAssetIdentity, layers: readonly CoverAssetIdentity[] = []): CoverInput[] {
  // Reuse the existing immutable input and raster budget checks.
  coverRenderKey(template, lang, source, logo, layers)
  const ordered = [...(template.source.kind === 'solid' ? [] : [source!]), ...(template.logo.assetId ? [logo!] : []), ...layers]
  return coverReferences(template).map((ref,i) => ({ ...ref, sha256: ordered[i].sha256, bytes: ordered[i].bytes }))
}
export function sameCoverInputs(a: readonly CoverInput[], b: readonly CoverInput[]): boolean {
  return a.length === b.length && a.every((v,i) => !!b[i] && v.kind === b[i].kind && v.id === b[i].id && v.sha256 === b[i].sha256 && v.bytes === b[i].bytes)
}

// Portable files describe media content, not filesystem paths or embedded bytes.
// Keep the actual editor/Core template at v1/v2; this is only a transport envelope.
const PORTABLE_COVER_FORMAT = 'vod-cover-portable'
export class CoverPortableAssetError extends Error {
  readonly reference: CoverReference
  constructor(reference: CoverReference) { super('Matching local cover media unavailable: ' + reference.kind); this.name = 'CoverPortableAssetError'; this.reference = reference }
}
export type CoverTemplateImport = { template: CoverTemplate; locks: boolean[]; portable: boolean; rebound: number }

function boundedCoverJSON(text: string): void {
  if (text.length > COVER_TEMPLATE_LIMIT || new TextEncoder().encode(text).length > COVER_TEMPLATE_LIMIT) throw new Error('Cover template exceeds 32 KiB')
}
function exactFields(value: unknown, fields: readonly string[]): value is Record<string, unknown> {
  return !!value && typeof value === 'object' && !Array.isArray(value) &&
    Object.keys(value).length === fields.length && fields.every(key => Object.hasOwn(value, key))
}
function validInput(input: unknown): input is CoverInput {
  return exactFields(input, ['kind','id','sha256','bytes']) && typeof input.kind === 'string' && validID(input.id) &&
    validSHA(input.sha256) && typeof input.bytes === 'number' && Number.isSafeInteger(input.bytes) && input.bytes > 0
}
function checkConsistentCoverInputs(inputs: readonly CoverInput[]): void {
  const byID = new Map<string, CoverInput>()
  for (const input of inputs) {
    const previous = byID.get(input.id)
    if (previous && (previous.sha256 !== input.sha256 || previous.bytes !== input.bytes ||
      (previous.kind === 'source_video') !== (input.kind === 'source_video'))) throw new Error('Portable cover input manifest mismatch')
    byID.set(input.id, input)
  }
}
function uniqueCoverCatalog(catalog: readonly CoverAssetIdentity[]): CoverAssetIdentity[] {
  const byID = new Map<string, CoverAssetIdentity | null>()
  for (const asset of catalog) {
    if (!validID(asset.id)) continue
    if (!byID.has(asset.id)) byID.set(asset.id, asset)
    else {
      const prior = byID.get(asset.id)
      if (!prior || prior.sha256 !== asset.sha256 || prior.bytes !== asset.bytes) byID.set(asset.id, null)
    }
  }
  return [...byID.values()].filter((asset): asset is CoverAssetIdentity => asset !== null)
}
export function serializePortableCover(template: CoverTemplate, locks: readonly boolean[], source?: CoverAssetIdentity, logo?: CoverAssetIdentity, layers: readonly CoverAssetIdentity[] = []): string {
  const snapshot = captureCoverEditor(template, locks)
  const inputs = coverManifest(template, 'en', source, logo, layers)
  checkConsistentCoverInputs(inputs)
  const text = JSON.stringify({ format: PORTABLE_COVER_FORMAT, version: 1, template: JSON.parse(snapshot.template), locks: snapshot.locks, inputs }, null, 2)
  boundedCoverJSON(text)
  return text
}

// Resolve every ordered reference before applying any edit. A catalog ID alone
// cannot establish portability: only the recorded hash AND size qualify.
// The caller supplies the same eligible image/video lists used by the renderer.
export function readCoverTemplateImport(text: string, images: readonly CoverAssetIdentity[], videos: readonly CoverAssetIdentity[]): CoverTemplateImport {
  boundedCoverJSON(text)
  let raw: unknown
  try { raw = JSON.parse(text) } catch { throw new Error('Invalid cover template JSON') }
  if (!raw || typeof raw !== 'object' || !Object.hasOwn(raw, 'format') || (raw as {format: unknown}).format !== PORTABLE_COVER_FORMAT) {
    const template = parseCoverTemplate(text)
    return { template, locks: coverLayers(template).map(() => false), portable: false, rebound: 0 }
  }
  if (!exactFields(raw, ['format','version','template','locks','inputs']) || raw.version !== 1 || !Array.isArray(raw.locks) || !Array.isArray(raw.inputs)) throw new Error('Invalid or unsupported portable cover template')
  const template = parseCoverTemplate(JSON.stringify(raw.template))
  const snapshot = captureCoverEditor(template, raw.locks)
  const refs = coverReferences(template)
  const inputs: unknown[] = raw.inputs
  if (inputs.length !== refs.length || !inputs.every((input, i) => validInput(input) && input.kind === refs[i].kind && input.id === refs[i].id)) throw new Error('Portable cover input manifest mismatch')
  const identities = inputs as CoverInput[]
  checkConsistentCoverInputs(identities)
  const imageCatalog = identities.some(input => input.kind !== 'source_video') ? uniqueCoverCatalog(images) : []
  const videoCatalog = identities.some(input => input.kind === 'source_video') ? uniqueCoverCatalog(videos) : []
  const resolved = identities.map(input => {
    const catalog = input.kind === 'source_video' ? videoCatalog : imageCatalog
    const candidates = catalog.filter(asset => asset.sha256 === input.sha256 && asset.bytes === input.bytes)
    // Prefer an exact identity; otherwise choose a stable content-equivalent ID.
    const asset = candidates.find(candidate => candidate.id === input.id) ?? candidates.reduce<CoverAssetIdentity | undefined>((best, candidate) => !best || candidate.id < best.id ? candidate : best, undefined)
    if (!asset) throw new CoverPortableAssetError(input)
    return asset
  })
  let index = 0
  const source = template.source.kind === 'solid' ? undefined : resolved[index++]
  const logo = template.logo.assetId ? resolved[index++] : undefined
  const layerAssets = resolved.slice(index)
  if (source) template.source.assetId = source.id
  if (logo) template.logo.assetId = logo.id
  if (template.version === 2) for (const layer of template.layers) if (layer.kind !== 'text') layer.assetId = resolved[index++].id
  // Revalidate the normal render contract, including raster memory limits,
  // after rebinding; the normal render/save path still verifies local bytes.
  coverManifest(template, 'en', source, logo, layerAssets)
  return { template, locks: [...snapshot.locks], portable: true, rebound: resolved.filter((asset,i) => asset.id !== identities[i].id).length }
}
export function coverMediaURL(scope: CoverScope, asset: CoverAssetIdentity): string {
  if (!validID(asset.id) || !validSHA(asset.sha256) || !Number.isSafeInteger(asset.bytes) || asset.bytes <= 0) throw new Error('Invalid cover input identity')
  const query = new URLSearchParams({ data_id: scope.dataId, instance_id: scope.instanceId, sha256: asset.sha256, bytes: String(asset.bytes) })
  return '/api/v1/covers/media/' + asset.id + '/content?' + query
}
export function newCoverID(): string {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2,'0')).join('')
}
export async function coverSHA(bytes: Uint8Array<ArrayBuffer>): Promise<string> {
  if (!globalThis.crypto?.subtle) throw new Error('Secure cover verification unavailable')
  return Array.from(new Uint8Array(await crypto.subtle.digest('SHA-256',bytes)), b => b.toString(16).padStart(2,'0')).join('')
}
export async function validateCoverDraft(value: CoverDraft): Promise<CoverDraft> {
  if (!value || !validID(value.id) || !Number.isSafeInteger(value.revision) || value.revision < 1 ||
      typeof value.name !== 'string' || !validCoverName(value.name) || typeof value.template !== 'string' || !validSHA(value.template_sha256) ||
      !Array.isArray(value.locks) || !Array.isArray(value.references) ||
      typeof value.created_at !== 'string' || typeof value.updated_at !== 'string' ||
      !Number.isFinite(Date.parse(value.created_at)) || !Number.isFinite(Date.parse(value.updated_at)) ||
      Date.parse(value.updated_at) < Date.parse(value.created_at)) throw new Error('Invalid stored cover design')
  const template = parseCoverTemplate(value.template)
  captureCoverEditor(template,value.locks)
  const refs = coverReferences(template)
  if (refs.length !== value.references.length || refs.some((r,i) => r.kind !== value.references[i]?.kind || r.id !== value.references[i]?.id) ||
      await coverSHA(new TextEncoder().encode(value.template)) !== value.template_sha256) throw new Error('Stored cover design integrity mismatch')
  return value
}

export async function prepareCoverExport(draft: CoverDraft, name: string, lang: 'tr' | 'en', inputs: CoverInput[], blob: Blob): Promise<{write: CoverExportWrite; sha256: string}> {
  const bytes = new Uint8Array(await blob.arrayBuffer())
  if (!bytes.length || bytes.length > 2 * 1024 * 1024) throw new Error('Invalid cover image size')
  const sha256 = await coverSHA(bytes)
  // Stable exact-byte retry identity. No new export is created on a lost
  // acknowledgment when the same saved revision/render is retried.
  const operation = JSON.stringify(['cover-export-v1',draft.id,draft.revision,draft.template_sha256,name,lang,inputs,sha256])
  const export_id = (await coverSHA(new TextEncoder().encode(operation))).slice(0,32)
  let binary = ''
  for (let i=0; i<bytes.length; i+=32768) binary += String.fromCharCode(...bytes.subarray(i,i+32768))
  return {write:{export_id,revision:draft.revision,template_sha256:draft.template_sha256,name,language:lang,inputs,image_base64:btoa(binary)},sha256}
}
export async function validateCoverPublication(value: CoverPublication, draft: CoverDraft, request: CoverExportWrite, sha256: string, size: number): Promise<CoverPublication> {
  const p = value?.provenance, a = value?.asset
  if (!p || !a || a.id !== request.export_id || a.name !== request.name || a.sha256 !== sha256 || a.bytes !== size ||
      p.asset_id !== a.id || p.name !== a.name || p.sha256 !== sha256 || p.bytes !== size || p.version !== 1 ||
      p.width !== 1280 || p.height !== 720 || p.renderer !== 'browser_canvas_declared_v1' ||
      p.input_verification !== 'catalog_and_raster_sha256_v1' || p.language !== request.language ||
      p.mime !== (request.name.endsWith('.png') ? 'image/png' : 'image/jpeg') || !Array.isArray(p.inputs) ||
      !sameCoverInputs(request.inputs,p.inputs)) throw new Error('Cover export receipt mismatch')
  if (typeof p.created_at !== 'string' || typeof a.created_at !== 'string' ||
      !Number.isFinite(Date.parse(p.created_at)) || Date.parse(a.created_at) !== Date.parse(p.created_at) ||
      Date.parse(p.created_at) < Date.parse(draft.updated_at)) throw new Error('Cover publication timestamp mismatch')
  const stored = await validateCoverDraft(p.draft)
  if (stored.id !== draft.id || stored.revision !== draft.revision || stored.template_sha256 !== draft.template_sha256 ||
      stored.created_at !== draft.created_at || stored.updated_at !== draft.updated_at ||
      !coverDraftMatches(stored,draft.name,{template:draft.template,locks:draft.locks})) throw new Error('Cover revision receipt mismatch')
  return value
}

async function request<T>(scope: CoverScope, path: string, signal: AbortSignal, method = 'GET', body?: unknown): Promise<T> {
  const generation=adminSession.view().generation
  const headers: Record<string,string> = { 'X-VOD-Data-ID': scope.dataId, 'X-VOD-Instance-ID': scope.instanceId }
  if (body !== undefined) headers['Content-Type'] = 'application/json'
  const response = await adminFetch('/api/v1/covers' + path, { method, headers, body: body === undefined ? undefined : JSON.stringify(body),
    credentials:'same-origin',cache:'no-store',redirect:'error',signal })
  if (!response.ok) {
    const error = await response.json().catch(() => null)
    throw new CoverAPIError(response.status,typeof error?.error === 'string' ? error.error : 'HTTP ' + response.status)
  }
  const result=await response.json() as T
  signal.throwIfAborted()
  if(adminSession.view().generation!==generation)throw new CoverAPIError(401,'Admin session changed')
  return result
}
export const coverAPI = {
  list: (scope: CoverScope, cursor: string, signal: AbortSignal) =>
    request<Page<CoverDraft>>(scope,'?' + new URLSearchParams({cursor,limit:'10'}),signal),
  get: (scope: CoverScope, id: string, signal: AbortSignal) =>
    request<CoverDraft>(scope,'/' + encodeURIComponent(id),signal),
  save: (scope: CoverScope, value: CoverDraftWrite, signal: AbortSignal) =>
    request<CoverDraft>(scope,value.expected_revision === 0 ? '' : '/' + encodeURIComponent(value.id),signal,value.expected_revision === 0 ? 'POST' : 'PUT',value),
  publish: (scope: CoverScope, id: string, value: CoverExportWrite, signal: AbortSignal) =>
    request<CoverPublication>(scope,'/' + encodeURIComponent(id) + '/export',signal,'POST',value)
}

// Older Core builds may still accept a plain asset import. This endpoint
// cannot claim cover provenance; keep the local identity fence on the write.
export async function importLegacyCover(scope: CoverScope, blob: Blob, name: string, signal: AbortSignal): Promise<Asset> {
  const generation=adminSession.view().generation
  const response = await adminFetch('/api/v1/assets', {method:'POST',credentials:'same-origin',cache:'no-store',redirect:'error',
    headers:{'Content-Type':'application/octet-stream','X-Filename':name,'X-VOD-Data-ID':scope.dataId,'X-VOD-Instance-ID':scope.instanceId},
    body:blob,signal})
  if (!response.ok) throw new CoverAPIError(response.status,'HTTP ' + response.status)
  const a = await response.json() as Asset
  if (!validID(a.id) || a.name!==name || a.bytes!==blob.size || a.sha256!==await coverSHA(new Uint8Array(await blob.arrayBuffer()))) throw new Error('Plain asset receipt mismatch')
  signal.throwIfAborted()
  if(adminSession.view().generation!==generation)throw new CoverAPIError(401,'Admin session changed')
  return a
}
