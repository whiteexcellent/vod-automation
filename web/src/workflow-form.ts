import type { Asset, Channel, Job, JobState, YouTubeAccount, StreamObservation, Project, Workflow } from './api'

export interface WorkflowDraft {
  channel: string; sourceID: string; title: string; start: string; end: string
  url: string; name: string; hls: boolean; account: string; template: string; thumb: string; kids: string
  sourceMode: 'url' | 'local'; localAssetID: string; qualityHeight: number | undefined
  archiveCopy: boolean
  postArchive?: 'edit_review'
  appliedProfile: AppliedWorkflowProfile | null
  signedStream?: StreamObservation
}

export interface WorkflowRequest {
  channel: string; source_id: string; source_title: string; start: string; end: string
  url: string; name: string; hls: boolean; authorized: true
  local_asset_id?: string; quality_height?: number; profile_revision?: number; archive_copy?: boolean
  post_archive?: 'edit_review'
  stream_broadcaster_id?:string
  candidate_id?:string; candidate_revision?:number
  account_id?: string; title_template?: string; thumbnail_asset_id?: string; made_for_kids?: boolean
}

export type WorkflowProfileMode = 'off' | 'archive' | 'private_upload'
export interface WorkflowProfile {
  mode: WorkflowProfileMode; revision: number
  quality_height?: number
  archive_copy?: boolean
  post_archive?: 'edit_review'
  account_id?: string; title_template?: string; thumbnail_asset_id?: string; made_for_kids?: boolean
}
export interface AppliedWorkflowProfile {
  channel: string; channelID: string; profile: WorkflowProfile
}
export type WorkflowProfileFields = Pick<WorkflowDraft, 'channel' | 'account' | 'template' | 'thumb' | 'kids' | 'qualityHeight' | 'archiveCopy' | 'postArchive'>

export interface AccountStatus {
  account: YouTubeAccount; status: string; busy: boolean; verified_at?: string | null
}

export const DEFAULT_WORKFLOW_TEMPLATE = '{source_title} | {date}'
export const blankWorkflowDraft = (): WorkflowDraft => ({ channel: '', sourceID: '', title: '', start: '', end: '', url: '', name: '', hls: false, account: '', template: DEFAULT_WORKFLOW_TEMPLATE, thumb: '', kids: '', sourceMode: 'url', localAssetID: '', qualityHeight: 0, archiveCopy: false, appliedProfile: null })
const utf8Length = (s: string) => new TextEncoder().encode(s).length
const safeText = (s: string) => !/[\p{Cc}\p{Cs}]/u.test(s)
const localID = (s: string) => typeof s==='string'&&s.length===32&&/^[a-f0-9]{32}$/.test(s)
const validQualityHeight = (height: unknown): height is number => typeof height === 'number' && Number.isInteger(height) && height >= 0 && height <= 16384

// Browser-side syntax checks only. Core still enforces public IP/DNS, redirects,
// content and actual file policy at download time.
export function validWorkflowURL(raw: string, hls: boolean): boolean {
  try {
    const u = new URL(raw)
    return utf8Length(raw) <= 8192 && raw.startsWith('https://') && !/[?#\\\s]/u.test(raw) && !raw.slice(8).split('/')[0].includes('@') &&
      u.protocol === 'https:' && !!u.hostname && !u.username && !u.password && (!u.port || u.port === '443') &&
      !/%5c/i.test(u.pathname) && (hls ? /\.m3u8$/i.test(u.pathname) && !/(^|\.)kick\.com\.?$/i.test(u.hostname) : !/\.(m3u8|m3u|mpd)$/i.test(u.pathname))
  } catch { return false }
}

function localDateTime(raw: string): Date | null {
  const m = /^(\d{4})-(\d\d)-(\d\d)T(\d\d):(\d\d)(?::(\d\d)(?:\.(\d{1,3}))?)?$/.exec(raw)
  if (!m) return null
  const date = new Date(raw)
  // Date can silently normalize impossible dates and missing local DST times.
  if (!Number.isFinite(date.getTime()) || date.getFullYear() !== Number(m[1]) || date.getMonth() + 1 !== Number(m[2]) ||
      date.getDate() !== Number(m[3]) || date.getHours() !== Number(m[4]) || date.getMinutes() !== Number(m[5]) || date.getSeconds() !== Number(m[6] || 0)) return null
  return date
}

export function workflowTitle(template: string, sourceTitle: string, channel: string, start: Date): string | null {
  if (!Number.isFinite(start.getTime()) || utf8Length(template) > 512 || !safeText(template)) return null
  const source = template || DEFAULT_WORKFLOW_TEMPLATE
  const tokens = /\{(source_title|channel|date)\}/g
  if (/[{}]/.test(source.replace(tokens, ''))) return null
  const parts = new Intl.DateTimeFormat('en-CA', { timeZone: 'Europe/Istanbul', year: 'numeric', month: '2-digit', day: '2-digit' }).formatToParts(start)
  const part = (key: string) => parts.find(p => p.type === key)?.value || ''
  const values: Record<string, string> = { source_title: sourceTitle, channel, date: `${part('year')}-${part('month')}-${part('day')}` }
  const title = source.replace(tokens, (_, key: string) => values[key]).trim()
  return title && [...title].length <= 100 && safeText(title) && !/[<>]/.test(title) ? title : null
}

// Reject malformed responses rather than applying a partial or invented policy.
export function parseWorkflowProfile(value: unknown): WorkflowProfile | null {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return null
  const p = value as Record<string, unknown>
  if (!['off', 'archive', 'private_upload'].includes(String(p.mode)) || typeof p.mode !== 'string' || !Number.isSafeInteger(p.revision) || Number(p.revision) < 0) return null
  if (p.revision === 0 && p.mode !== 'off') return null
  const height = p.quality_height === undefined ? 0 : p.quality_height
  if (!validQualityHeight(height) || (p.mode === 'off' && height !== 0)) return null
  const quality = height ? { quality_height: height } : {}
  if (p.archive_copy !== undefined && typeof p.archive_copy !== 'boolean') return null
  if (p.archive_copy === true && p.mode !== 'archive') return null
  const archive = p.archive_copy === true ? { archive_copy: true } : {}
  if (p.post_archive !== undefined && (p.post_archive !== 'edit_review' || p.mode !== 'archive' || p.archive_copy !== true)) return null
  const review = p.post_archive === 'edit_review' ? { post_archive: 'edit_review' as const } : {}
  if (p.mode !== 'private_upload') {
    if ((p.account_id !== undefined && p.account_id !== '') || (p.title_template !== undefined && p.title_template !== '') || (p.thumbnail_asset_id !== undefined && p.thumbnail_asset_id !== '') || p.made_for_kids !== undefined) return null
    return { mode: p.mode as WorkflowProfileMode, revision: Number(p.revision), ...quality, ...archive, ...review }
  }
  if (typeof p.account_id !== 'string' || !localID(p.account_id) || typeof p.made_for_kids !== 'boolean' ||
      (p.title_template !== undefined && (typeof p.title_template !== 'string' || utf8Length(p.title_template) > 512 || !safeText(p.title_template))) ||
      (p.thumbnail_asset_id !== undefined && (typeof p.thumbnail_asset_id !== 'string' || (p.thumbnail_asset_id !== '' && !localID(p.thumbnail_asset_id))))) return null
  return { mode: 'private_upload', revision: Number(p.revision), ...quality, account_id: p.account_id, title_template: (p.title_template as string | undefined) ?? '', thumbnail_asset_id: (p.thumbnail_asset_id as string | undefined) ?? '', made_for_kids: p.made_for_kids }
}

// Saving is separate from applying. Off/archive deliberately carry no upload
// fields; private mode stores an explicit audience choice and exact template.
export function buildWorkflowProfile(draft: WorkflowProfileFields, mode: WorkflowProfileMode, revision: number, height = draft.qualityHeight ?? 0): WorkflowProfile | null {
  if (!Number.isSafeInteger(revision) || revision < 0) return null
  if (draft.archiveCopy && mode !== 'archive') return null
  if (draft.postArchive !== undefined && (draft.postArchive !== 'edit_review' || mode !== 'archive' || !draft.archiveCopy)) return null
  if (mode === 'off') return { mode, revision }
  if (!validQualityHeight(height)) return null
  const quality = height ? { quality_height: height } : {}
  if (mode === 'archive') return { mode, revision, ...quality, ...(draft.archiveCopy ? { archive_copy: true } : {}), ...(draft.postArchive ? {post_archive:draft.postArchive} : {}) }
  if (mode !== 'private_upload' || !localID(draft.account) || (draft.thumb && !localID(draft.thumb)) || !['yes', 'no'].includes(draft.kids)) return null
  const template = draft.template.trim()
  if (!workflowTitle(template, 'Example', draft.channel, new Date('2026-01-01T00:00:00Z'))) return null
  return { mode, revision, ...quality, account_id: draft.account, title_template: template, thumbnail_asset_id: draft.thumb, made_for_kids: draft.kids === 'yes' }
}

// A loaded profile must be editable without borrowing any policy from a
// separate workflow draft. In particular, an existing empty template means
// the default at execution time and is retained exactly on load/save.
export function workflowProfileFields(channel: string, saved: WorkflowProfile): WorkflowProfileFields {
  return {
    channel, qualityHeight: saved.quality_height ?? 0, archiveCopy: saved.archive_copy === true,
    ...(saved.post_archive ? {postArchive:saved.post_archive} : {}),
    account: saved.account_id ?? '', template: saved.mode === 'private_upload' ? saved.title_template ?? '' : DEFAULT_WORKFLOW_TEMPLATE,
    thumb: saved.thumbnail_asset_id ?? '', kids: saved.made_for_kids === undefined ? '' : saved.made_for_kids ? 'yes' : 'no',
  }
}

export function channelChatPreference(channel: { enabled?: boolean; collect_chat?: boolean } | undefined): 'unknown' | 'tracking_disabled' | 'chat_disabled' | 'enabled' {
  if (!channel || typeof channel.enabled !== 'boolean' || typeof channel.collect_chat !== 'boolean') return 'unknown'
  if (!channel.enabled) return 'tracking_disabled'
  return channel.collect_chat ? 'enabled' : 'chat_disabled'
}

// A positive saved preference is only meaningful for an HLS URL. Never
// silently strip it from an applied revision for a direct URL or local file.
export function profileSourceCompatible(draft: WorkflowDraft, profile: WorkflowProfile): boolean {
  return !(profile.quality_height ?? 0) || (draft.sourceMode === 'url' && draft.hls)
}

export function applyWorkflowProfile(draft: WorkflowDraft, channelID: string, profile: WorkflowProfile): WorkflowDraft | null {
  const p = parseWorkflowProfile(profile)
  if (!p || p.mode === 'off' || !localID(channelID) || !draft.channel || !profileSourceCompatible(draft, p)) return null
  return { ...draft, qualityHeight: p.quality_height ?? 0, archiveCopy: p.archive_copy === true, postArchive:p.post_archive, account: p.account_id ?? '', template: p.title_template ?? '', thumb: p.thumbnail_asset_id ?? '', kids: p.made_for_kids === undefined ? '' : p.made_for_kids ? 'yes' : 'no', appliedProfile: { channel: draft.channel, channelID, profile: p } }
}

export function profileMatchesDraft(draft: WorkflowDraft): boolean {
  if (!draft.appliedProfile) return !draft.archiveCopy && !draft.postArchive
  const { channel, channelID, profile } = draft.appliedProfile
  const p = parseWorkflowProfile(profile)
  return !!p && p.mode !== 'off' && p.revision > 0 && localID(channelID) && draft.channel === channel && profileSourceCompatible(draft, p) && (draft.qualityHeight ?? 0) === (p.quality_height ?? 0) && draft.archiveCopy === (p.archive_copy === true) && draft.postArchive === p.post_archive && draft.account === (p.account_id ?? '') && draft.template === (p.title_template ?? '') && draft.thumb === (p.thumbnail_asset_id ?? '') && draft.kids === (p.made_for_kids === undefined ? '' : p.made_for_kids ? 'yes' : 'no')
}

export function sameWorkflowProfile(a: WorkflowProfile, b: WorkflowProfile): boolean {
  const first = parseWorkflowProfile(a), second = parseWorkflowProfile(b)
  return first !== null && second !== null && JSON.stringify(first) === JSON.stringify(second)
}

export function localVideoEligible(asset: Asset): boolean {
  return asset.role === 'source' && localID(asset.id) && /^[a-f0-9]{64}$/.test(asset.sha256) && Number.isSafeInteger(asset.bytes) && asset.bytes > 0 && utf8Length(asset.name) <= 200 && /\.(mp4|mkv|mov|webm|ts)$/i.test(asset.name)
}

export function workflowSourceKind(spec: { local_asset_id?: string; hls?: boolean }): 'media_verify_import' | 'media_hls_download' | 'media_download' {
  return spec.local_asset_id ? 'media_verify_import' : spec.hls ? 'media_hls_download' : 'media_download'
}

export type DraftResult = { ok: true; payload: WorkflowRequest; uploadTitle: string | null } | { ok: false; error: 'channel' | 'source' | 'time' | 'url' | 'name' | 'upload' | 'title' | 'local_asset' | 'quality' | 'profile' | 'candidate' }

const exactUTC=/^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?Z$/
function utcNanoseconds(value: unknown): bigint | null {
  if (typeof value !== 'string') return null
  const match = exactUTC.exec(value)
  if (!match||match[0]!==value) return null
  const base = Date.parse(match[1] + 'Z')
  if (!Number.isFinite(base) || new Date(base).toISOString().slice(0,19) !== match[1]) return null
  return BigInt(base) * 1000000n + BigInt((match[2] || '').padEnd(9,'0'))
}
const validBroadcaster = (id:unknown):id is string => typeof id==='string' && /^[1-9][0-9]{0,18}$/.test(id) && BigInt(id).toString()===id && BigInt(id)<=9223372036854775807n
export function workflowReceiptMatches(out:Workflow,p:WorkflowRequest,channelId:string,uploadTitle:string|null):boolean{
  if(!out||!localID(out.id)||!localID(out.download_job_id)||out.channel_id!==channelId||!out.spec||typeof out.canceled!=='boolean')return false
  const s=out.spec,start=utcNanoseconds(s.start),end=utcNanoseconds(s.end)
  if(start===null||end===null||start!==utcNanoseconds(p.start)||end!==utcNanoseconds(p.end))return false
  return s.channel===p.channel&&s.source_id===p.source_id&&s.source_title===p.source_title&&s.name===p.name&&s.url===p.url&&s.hls===p.hls&&
    (s.local_asset_id??'')===(p.local_asset_id??'')&&(s.quality_height??0)===(p.quality_height??0)&&(s.archive_copy??false)===(p.archive_copy??false)&&
    (s.post_archive??'')===(p.post_archive??'')&&(s.profile_revision??0)===(p.profile_revision??0)&&(s.stream_broadcaster_id??'')===(p.stream_broadcaster_id??'')&&
    (s.account_id??'')===(p.account_id??'')&&(s.title_template??'')===(p.title_template??'')&&(s.thumbnail_asset_id??'')===(p.thumbnail_asset_id??'')&&s.made_for_kids===p.made_for_kids&&(s.upload_title??'')===(uploadTitle??'')
}
export function signedObservationEligible(row:StreamObservation,channel:string,broadcaster:string):boolean{
  const start=utcNanoseconds(row?.started_at),end=utcNanoseconds(row?.ended_at)
  return !!row&&row.channel===channel&&validBroadcaster(broadcaster)&&row.broadcaster_id===broadcaster&&
    row.end_source==='signed_webhook'&&row.vod_status==='unverified'&&(row.matchable===undefined||row.matchable===true)&&start!==null&&end!==null&&end>start
}

type ObservationChannel = Pick<Channel,'id'|'slug'|'broadcaster_id'>
export function workflowObservationState(row:StreamObservation,channel:ObservationChannel|undefined):'manual_signed'|'waiting_source'|'attached'|'needs_review'|'invalid' {
  if (!row || !channel || !localID(channel.id) || row.channel!==channel.slug || !validBroadcaster(channel.broadcaster_id) || row.broadcaster_id!==channel.broadcaster_id) return 'invalid'
  const signed=signedObservationEligible(row,channel.slug,channel.broadcaster_id)
  const c=row.workflow_candidate
  if (c===undefined) return signed?'manual_signed':'invalid'
  if (!c || typeof c!=='object' || typeof c.id!=='string' || c.id.length!==64 || !/^[a-f0-9]{64}$/.test(c.id) || c.channel_id!==channel.id || c.broadcaster_id!==channel.broadcaster_id || c.start!==row.started_at || c.end!==row.ended_at || row.end_source!=='signed_webhook') return 'invalid'
  const start=utcNanoseconds(c.start),end=utcNanoseconds(c.end)
  if (start===null||end===null||end<=start) return 'invalid'
  const waiting=c.revision===1&&c.workflow_id===undefined
  const attached=c.revision===2&&typeof c.workflow_id==='string'&&localID(c.workflow_id)
  if (c.state==='needs_review'&&(waiting||attached)) return 'needs_review'
  if (!signed) return 'invalid'
  if (c.state==='waiting_source'&&waiting) return 'waiting_source'
  if (c.state==='attached'&&attached) return 'attached'
  return 'invalid'
}

export function observationIdentity(row:StreamObservation):string {
  return JSON.stringify([row.channel,row.broadcaster_id,row.started_at,row.ended_at,row.workflow_candidate?.id??null])
}

// A missing, changed, duplicate or foreign row never authorizes a new attachment.
// Display timestamps stay untouched; candidate state/revision must still match.
export function currentSignedObservation(selected:StreamObservation|undefined,rows:readonly StreamObservation[],channel:ObservationChannel|undefined):boolean {
  if (!selected) return false
  const state=workflowObservationState(selected,channel)
  if (state!=='manual_signed'&&state!=='waiting_source') return false
  const matches=rows.filter(row=>row&&(row.channel===selected.channel&&row.started_at===selected.started_at || !!selected.workflow_candidate&&row.workflow_candidate?.id===selected.workflow_candidate.id))
  if (matches.length!==1 || observationIdentity(matches[0])!==observationIdentity(selected) || workflowObservationState(matches[0],channel)!==state) return false
  return matches[0].workflow_candidate?.revision===selected.workflow_candidate?.revision
}

export function buildWorkflowRequest(draft: WorkflowDraft, now = Date.now(), assets: readonly Asset[] = [], observationChannel?:ObservationChannel): DraftResult {
  const channel = draft.channel.trim().toLowerCase(), source_id = draft.sourceID.trim(), source_title = draft.title.trim()
  const url = draft.url.trim(), name = draft.sourceMode === 'local' ? draft.name : draft.name.trim()
  if (!/^[a-z0-9_][a-z0-9_-]{0,24}$/.test(channel)) return { ok: false, error: 'channel' }
  if (!/^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$/.test(source_id) || !source_title || utf8Length(source_title) > 512 || !safeText(source_title)) return { ok: false, error: 'source' }
  const signed=draft.signedStream
  if(signed&&!signedObservationEligible(signed,channel,signed.broadcaster_id))return {ok:false,error:'time'}
  if (signed?.workflow_candidate!==undefined && (workflowObservationState(signed,observationChannel)!=='waiting_source' || (draft.appliedProfile && draft.appliedProfile.channelID!==observationChannel?.id))) return {ok:false,error:'candidate'}
  if (signed && observationChannel && !['waiting_source','manual_signed'].includes(workflowObservationState(signed,observationChannel))) return {ok:false,error:'candidate'}
  const start = signed ? new Date(signed.started_at) : localDateTime(draft.start), end = signed ? new Date(signed.ended_at!) : localDateTime(draft.end)
  if (!start || !end || start.getUTCFullYear() < 2000 || !Number.isFinite(now)) return { ok: false, error: 'time' }
  const startNS=signed?utcNanoseconds(signed.started_at):BigInt(start.getTime())*1000000n
  const endNS=signed?utcNanoseconds(signed.ended_at):BigInt(end.getTime())*1000000n
  if (startNS===null||endNS===null||endNS<=startNS||endNS-startNS>604800000000000n||endNS>BigInt(Math.trunc(now+120000))*1000000n) return {ok:false,error:'time'}
  const height = draft.qualityHeight ?? 0
  if (!validQualityHeight(height) || (!draft.hls && height !== 0)) return { ok: false, error: 'quality' }
  if (draft.sourceMode === 'local') {
    const asset = assets.find(a => a.id === draft.localAssetID)
    if (draft.url !== '' || draft.hls || height !== 0 || !asset || !localVideoEligible(asset) || asset.name !== name) return { ok: false, error: 'local_asset' }
  } else if (draft.sourceMode === 'url') {
    if (draft.localAssetID || !validWorkflowURL(url, draft.hls)) return { ok: false, error: 'url' }
    if (!name || !safeText(name) || utf8Length(name) > 180 || /[\\/:*?"<>|]/.test(name) || !(draft.hls ? /\.ts$/i : /\.(mp4|mkv|mov|webm|ts)$/i).test(name)) return { ok: false, error: 'name' }
  } else return { ok: false, error: 'source' }
  if (!profileMatchesDraft(draft)) return { ok: false, error: 'profile' }
  if (draft.postArchive && !signed) return { ok:false,error:'time' }
  // Retain provider nanoseconds verbatim. Date is for UI/time bounds only.
  const payload: WorkflowRequest = { channel, source_id, source_title, start: signed?.started_at??start.toISOString(), end: signed?.ended_at??end.toISOString(), url, name, hls: draft.hls, authorized: true }
  if(signed)payload.stream_broadcaster_id=signed.broadcaster_id
  if(signed?.workflow_candidate){payload.candidate_id=signed.workflow_candidate.id;payload.candidate_revision=signed.workflow_candidate.revision}
  if (draft.sourceMode === 'local') payload.local_asset_id = draft.localAssetID
  if (height !== 0) payload.quality_height = height
  if (draft.appliedProfile) payload.profile_revision = draft.appliedProfile.profile.revision
  if (draft.archiveCopy) payload.archive_copy = true
  if (draft.postArchive) payload.post_archive = draft.postArchive
  if (!draft.account) return { ok: true, payload, uploadTitle: null }
  if (!localID(draft.account) || (draft.thumb && !localID(draft.thumb)) || !['yes', 'no'].includes(draft.kids)) return { ok: false, error: 'upload' }
  const uploadTitle = workflowTitle(draft.template, source_title, channel, start)
  if (!uploadTitle) return { ok: false, error: 'title' }
  return { ok: true, payload: { ...payload, account_id: draft.account, title_template: draft.template, thumbnail_asset_id: draft.thumb, made_for_kids: draft.kids === 'yes' }, uploadTitle }
}

export function connectedAccount(status: AccountStatus | null, selected: YouTubeAccount | undefined, now: number): boolean {
  const verified = Date.parse(status?.verified_at || '')
  return !!selected && !!status && status.account?.id === selected.id && status.account?.channel_id === selected.channel_id &&
    status.status === 'connected' && status.busy === false && Number.isFinite(verified) && Number.isFinite(now) && now >= verified && now - verified < 5 * 60_000
}

export function thumbnailEligible(asset: Asset): boolean {
  return localID(asset.id) && /^[a-f0-9]{64}$/.test(asset.sha256) && Number.isSafeInteger(asset.bytes) && asset.bytes > 0 && asset.bytes <= 2 * 1024 * 1024 && /\.(png|jpe?g)$/i.test(asset.name)
}

export function resumeAction(stage: 'download' | 'upload' | 'archive', state: JobState | undefined, canceled: boolean, localImport = false): 'space' | 'reconcile' | 'checkpoint' | null {
  if (canceled || (localImport && stage === 'download')) return null
  if (state === 'waiting_space') return 'space'
  if (state === 'needs_review') return stage === 'upload' ? 'checkpoint' : 'reconcile'
  return null
}

// A retry deadline is a lower bound, not a promise of dispatch. Keep operator
// scheduling, the retry fence and other observed constraints independent.
export function queueRetryEvidence(job:Pick<Job,'kind'|'state'|'error'|'retry_not_before'|'not_before'>) {
  const time = (value:unknown) => typeof value==='string' && /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2})$/.test(value) && Number.isFinite(Date.parse(value)) ? value : null
  const retry = time(job.retry_not_before), schedule = time(job.not_before)
  // The current Core writes only these two exact local admission diagnostics
  // as the first line of queued jobs; all subsequent retry errors are retained.
  const error=typeof job.error==='string'?job.error:''
  const [first,...rest]=error.split('\n')
  const policyWait=job.state!=='queued'?null
    : ['media_download','media_hls_download'].includes(job.kind)&&first==='Waiting for transfer policy: local download accounting is unavailable or policy denies admission.'?'download'
    : ['youtube_upload','youtube_thumbnail'].includes(job.kind)&&first==='Waiting for transfer policy: local YouTube payload accounting is not enabled for this policy.'?'upload':null
  return {
    retry, invalidRetry: job.retry_not_before!=null && retry===null,
    earliest: retry && schedule && Date.parse(schedule)>Date.parse(retry)?schedule:retry,
    policyWait, remainingError:policyWait?rest.join('\n'):error
  }
}

// Only a saved V3 project with the exact primary source in a video track
// appears in the picker. Core validates the whole document and receipt again.
export function workflowReviewProjectEligible(project:Project, sourceAssetID:string):boolean {
  if (!localID(sourceAssetID) || !localID(project.id) || !Number.isSafeInteger(project.revision) || project.revision < 1) return false
  const wrapper=project.document as {kind?:unknown;document?:{version?:unknown;tracks?:unknown}} | null
  if (wrapper?.kind !== 'multitrack-v3' || wrapper.document?.version !== 3 || !Array.isArray(wrapper.document.tracks)) return false
  return wrapper.document.tracks.some(track => track && track.kind==='video' && Array.isArray(track.layers) && track.layers.some((layer:unknown) => !!layer && typeof layer==='object' && 'assetId' in layer && layer.assetId===sourceAssetID))
}
