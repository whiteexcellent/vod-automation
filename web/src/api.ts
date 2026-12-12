import type {ProxyRangeRequest,ProxyRangePlan} from './proxy-range.ts'
import {adminFetch,adminSession,AdminSessionError} from './admin-session.ts'
import {CoreEventStream} from './admin-sse.ts'
import {SUPPORT_REPORT_PATH} from './support-report.ts'
import type {SupportReportRequest} from './support-report.ts'
export interface Capability { available: boolean; reason?: string }
export interface ResourceCustom { threads?: number; concurrent_jobs?: number; process_priority?: ''|'normal'|'below_normal'|'idle'; proxy_height?: 0|360|480|720|1080 }
export interface ResourceTransfer { daily_bytes?: number; monthly_bytes?: number; time_zone?: string; window_enabled?: boolean; start_minute?: number; end_minute?: number; block_metered?: boolean; live_bytes_per_second?: number }
export interface ResourceSettings { profile: 'eco'|'balanced'|'performance'|'custom'; download_bytes_per_second: number; upload_bytes_per_second: number; custom?: ResourceCustom; transfer?: ResourceTransfer }
export interface ResourcePlan extends ResourceSettings { threads: number; concurrent_jobs: number; process_priority: 'normal'|'below_normal'|'idle'; proxy_height: 0|360|480|720|1080; revision: number; data_id: string }
export interface ResourceBudgetPeriodStatus {
  complete:boolean
  measured_download_bytes:number
  measured_upload_bytes:number
  boundary_download_bytes:number
  boundary_upload_bytes:number
  reserved_download_bytes:number
  reserved_upload_bytes:number
  charge_bytes:number
}
export interface ResourceBudgetStatus {
  state:'blocked'|'local_payload_accounting'|'legacy_unmetered'
  scope:'local_media_payload'
  runtime_opt_in:boolean
  schema_present:boolean
  continuity_unverified:boolean
  coverage_start?:string
  rows:number
  download_policy_allows:boolean
  upload_policy_allows:boolean
  period_keys?:{zone:string;day:string;month:string}
  daily?:ResourceBudgetPeriodStatus
  monthly?:ResourceBudgetPeriodStatus
  reason?:string
}
/** GET-only runtime evidence; usage and admission may change without a settings revision. */
export interface ResourceRuntimeSnapshot extends ResourcePlan { transfer_budget_status?:ResourceBudgetStatus }
export type ResourcePatch = Partial<ResourceSettings> & {expected_revision: number}
export interface Health { status: string; version: string; mode: string; instance_id?: string; data_id?: string; paused: boolean; capabilities: Record<string, Capability>; resources?: ResourcePlan }
export type DiagnosticsHealthMetric = 'core_cpu_percent'|'core_resident_bytes'|'sqlite_integrity_ok'|'disk_total_bytes'|'disk_free_bytes'|'disk_reserve_bytes'|'queue_pending'|'ffmpeg_ready'|'ffprobe_ready'|'oauth_connected'|'agents_connected'|'backup_healthy'|'update_healthy'
export interface DiagnosticsHealthSample { value:number|null; observed_at:string|null; state:'current'|'stale'|'unknown'|'unverified' }
export interface DiagnosticsHealthResponse { observed_at:string; samples:Record<string,DiagnosticsHealthSample> }
export interface Page<T> { items: T[]; next_cursor: string }
export interface Asset { id: string; name: string; bytes: number; sha256: string; created_at: string;role?:'source'|'proxy'|'preview'|'render'|'review'|'cover' }
export interface Channel { id: string; platform: string; slug: string; created_at: string; broadcaster_id?: string; provider_slug?: string; last_checked?: string; enabled?: boolean; collect_chat?: boolean }
export interface WorkflowCandidate {id:string;revision:number;state:'waiting_source'|'attached'|'needs_review';channel_id:string;broadcaster_id:string;start:string;end:string;workflow_id?:string}
export interface StreamObservation {channel:string;broadcaster_id:string;title:string;started_at:string;ended_at?:string;end_source?:string;last_observed:string;vod_status:string;matchable?:boolean;workflow_candidate?:WorkflowCandidate}
export interface ChannelQueue { channel_id: string; paused: boolean; counts: Record<JobState, number> }
export interface Project { id: string; name: string; document: unknown; revision: number; created_at: string; updated_at: string }
export type JobState = 'queued' | 'running' | 'succeeded' | 'failed' | 'canceled' | 'needs_review' | 'waiting_space'
export interface JobSchedule { priority: number; not_before?: string | null }
export interface Job extends JobSchedule { id: string; kind: string; state: JobState; progress: number; attempts: number; payload: unknown; result?: unknown; error?: string; cancel_requested: boolean; created_at: string; updated_at: string; depends_on?: string[]; dependency_status?: 'ready' | 'waiting' | 'blocked'; retry_not_before?: string | null; channel_id?: string; channel_paused?: boolean }
export interface Storage { free_bytes: number; reserve_bytes: number; max_import_bytes: number }
export interface InventoryUsage { files: number; bytes: number }
export interface StorageInventoryFinding { count: number; examples?: string[] }
export interface StorageInventoryCandidateFinding { count: number; examples?: string[] }
export interface StorageInventoryDuplicate { asset_id: string; matching_id: string }
export interface StorageInventoryDuplicateCopies { count: number; bytes: number; examples?: StorageInventoryDuplicate[] }
/** Additive read-only inventory response. Every top-level field is optional so older Core responses remain consumable. */
export interface StorageInventory {
  scope?: 'media_root_direct_entries'
  accounting?: 'logical_metadata_only'
  /** Current Core always returns false. A candidate report never authorizes cleanup or deletion. */
  cleanup_authorized?: false
  catalog?: InventoryUsage
  registered_disk?: InventoryUsage
  checkpoint_artifacts?: InventoryUsage
  by_type?: Record<string, InventoryUsage>
  by_role?: Record<string, InventoryUsage>
  missing?: StorageInventoryFinding
  changed?: StorageInventoryFinding
  /** Filename matches are advisory orphan candidates only; they are never deletable through this report. */
  orphans?: StorageInventoryCandidateFinding
  /** Same-ID producer association is a candidate classification, not a cleanup receipt. */
  job_associated_media?: StorageInventoryCandidateFinding
  other_entries?: number
  duplicate_copies?: StorageInventoryDuplicateCopies
  observed_logical?: InventoryUsage
  observed_by_class?: Record<string, InventoryUsage>
  /** Producer-channel map is capped at 200 channel IDs; excess catalog usage is reported separately. */
  by_producer_channel?: Record<string, InventoryUsage>
  unassigned_catalog?: InventoryUsage
  channel_overflow_catalog?: InventoryUsage
  unknown_entries?: number
  non_regular_entries?: number
}
export type AgentRecoveryPhase = 'downloading' | 'downloaded' | 'transferring' | 'sealed' | 'finished' | 'needs_review'
export interface AgentRecoveryAgentStatus { device_id: string; scope: string; state: string; job_id?: string; progress: number; last_contact_ms?: number }
/** Local evidence only. Advisory rows do not claim verified source/spool bytes or recovery eligibility. */
export interface AgentRecoveryStatus { job_id: string; phase: AgentRecoveryPhase; recovery_available: boolean; source_verified: boolean; spool_verified: boolean; coordinator_proof: boolean; reason?: string }
export interface AgentRecoveryPageResponse { capability: 'remote_agent_recovery_v1'; agent: AgentRecoveryAgentStatus; jobs: AgentRecoveryStatus[]; next_cursor: string; complete: boolean; advisory: true }
export interface AgentRecoveryDetailResponse { capability: 'remote_agent_recovery_v1'; agent: AgentRecoveryAgentStatus; job: AgentRecoveryStatus }
export interface RenderStorage { logical_bytes:number; quota_bytes:number; available_bytes:number; free_bytes:number; reserve_bytes:number; scratch_headroom_bytes:number; read_only:boolean; accounting_complete:boolean }
export interface ProxyStorage {quota_bytes:number;accounted_bytes:number;available_bytes:number;registered_bytes:number;unregistered_bytes:number;accounting_complete:boolean;references_complete:boolean;candidate_count:number;candidate_bytes:number;protected_count:number;read_only:boolean;entries_truncated:boolean;entries:{job_id:string;asset_id?:string;source_asset_id?:string;bytes:number;status:string;reasons:string[]}[]}
export interface YouTubeAccount { id:string;label:string;channel_id:string;created_at:string }
export interface WorkflowProfile { mode: 'off' | 'archive' | 'private_upload'; revision: number; account_id?: string; title_template?: string; thumbnail_asset_id?: string; made_for_kids?: boolean;quality_height?:number;archive_copy?:boolean;post_archive?:'edit_review' }
export interface WorkflowEditReview { state:'waiting_archive'|'awaiting_edit'|'linked'|'paused'|'canceled'|'needs_review';revision:number;source_asset_id?:string;project_id?:string;project_revision?:number;project_sha256?:string }
export interface WorkflowScope { dataId:string;instanceId:string }
export function validWorkflowScope(scope:WorkflowScope|undefined):scope is WorkflowScope {
  return !!scope&&typeof scope.dataId==='string'&&scope.dataId.length===32&&/^[a-f0-9]{32}$/.test(scope.dataId)&&typeof scope.instanceId==='string'&&scope.instanceId.length>0&&scope.instanceId.length<=128&&scope.instanceId.trim()===scope.instanceId&&!/[^\x20-\x7e]/.test(scope.instanceId)
}
export interface WorkflowEditReviewLink {revision:1;project_id:string;project_revision:number;confirmed:true}
export interface Workflow {id:string;channel_id?:string;spec:{channel:string;source_id:string;source_title:string;name:string;url?:string;account_id?:string;local_asset_id?:string;profile_revision?:number;hls?:boolean;quality_height?:number;archive_copy?:boolean;post_archive?:'edit_review';title_template?:string;thumbnail_asset_id?:string;made_for_kids?:boolean;upload_title?:string;stream_broadcaster_id?:string;start?:string;end?:string};download_job_id:string;upload_job_id?:string;archive_job_id?:string;download_state:JobState;upload_state?:JobState;archive_state?:JobState;edit_review?:WorkflowEditReview;canceled:boolean;error?:string;created_at:string;updated_at:string}
export const HARDWARE_ENCODERS = ['h264_nvenc', 'h264_qsv', 'h264_amf', 'h264_vaapi'] as const
export type HardwareEncoder = typeof HARDWARE_ENCODERS[number]
export const isHardwareEncoder = (value: unknown): value is HardwareEncoder =>
  typeof value === 'string' && (HARDWARE_ENCODERS as readonly string[]).includes(value)
export type QualityStatus = 'preserved' | 'transformed' | 'regression' | 'unknown'
export interface QualityCheck { field: string; status: QualityStatus; expected?: string; actual?: string; detail?: string; blocking?: boolean }
export interface MediaQualityReport { status: QualityStatus; blocking: boolean; metadataOnly: boolean; packetPtsVerified: boolean; checks: QualityCheck[] }
export interface HardwareProbeResult { encoder?: HardwareEncoder; state: 'unknown' | 'unavailable' | 'sample_verified'; reason: string }
export interface MediaExportPayload {
  segments: { asset_id: string; start_ms: number; end_ms: number }[]
  mode: 'auto' | 'copy' | 'encode'
  name: string
  /** Explicit opt-in. Core accepts this only when mode is encode. */
  hardware_encoder?: HardwareEncoder
}
export interface Stream { index?: number; type: string; codec: string; width?: number; height?: number; averageFrameRate?: string; frameRate?: string; attachedPicture?: boolean; profile?:string;pixelFormat?:string;sampleAspectRatio?:string;displayAspectRatio?:string;rotationDegrees?:number;colorSpace?:string;colorTransfer?:string;colorPrimaries?:string;colorRange?:string;timeBase?:string;frameCount?:number;sampleRate?:number;channels?:number;channelLayout?:string;startSeconds?:number;durationSeconds?:number;bitRate?:number;extradataHash?:string }
export interface MediaInfo { path?: string; durationSeconds: number; sizeBytes: number; format: string; streams: Stream[] }
export interface ExportQuality {
  reencoded: boolean; mode?: string; reason?: string; audioMode?: string; cadenceMode?: string; warnings?: string[]
  requestedEncoder?: string; usedEncoder?: string; encoderParameters?: string[]; hardwareProbe?: HardwareProbeResult
  fallbackReason?: string; quality?: MediaQualityReport
  output: MediaInfo; inputs?: Array<MediaInfo | { assetId: string; kind: string; info: MediaInfo }>; input?: MediaInfo
  outputSha256?: string; audioVideoTiming?: { startOffsetSeconds: number; endOffsetSeconds?: number }
  expectedDurationMS?: number; expectedDurationSeconds?: number; threads?: number
}
export interface MediaExportSourceProof { asset_id: string; sha256: string; bytes: number }
export interface ExportResult { asset: Asset; quality: ExportQuality; sources?: MediaExportSourceProof[] }
/** Non-success receipt: the zero-valued output is a placeholder, not measured media. */
export type MediaExportNonSuccessState = Extract<JobState, 'failed'|'canceled'|'waiting_space'|'needs_review'>
export interface MediaExportFailureResult {
  asset?: never
  quality: ExportQuality & {
    mode: string; reason: string; inputs: []
    output: { path: ''; format: ''; durationSeconds: 0; sizeBytes: 0; streams: [] }
    outputSha256?: never
    quality: MediaQualityReport & { status: 'unknown'|'regression'; blocking: true }
  }
  /** Absent in Core's fixed serialization-failure receipt. */
  sources?: MediaExportSourceProof[]
}

export class ApiError extends Error {
  constructor(public status: number, message: string) { super(message); this.name = 'ApiError' }
}
const base = '/api/v1'
const diagnosticsMetrics:readonly DiagnosticsHealthMetric[]=['core_cpu_percent','core_resident_bytes','sqlite_integrity_ok','disk_total_bytes','disk_free_bytes','disk_reserve_bytes','queue_pending','ffmpeg_ready','ffprobe_ready','oauth_connected','agents_connected','backup_healthy','update_healthy']
function rfc3339(value:unknown):value is string {
  if(typeof value!=='string'||!/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z$/.test(value))return false
  const parsed=Date.parse(value)
  return Number.isFinite(parsed)&&new Date(parsed).toISOString().slice(0,19)===value.slice(0,19)
}
export function validDiagnosticsHealth(value:unknown):value is DiagnosticsHealthResponse {
  if(!value||typeof value!=='object'||Array.isArray(value))return false
  const v=value as Record<string,unknown>
  if(Object.keys(v).length!==2||!rfc3339(v.observed_at)||!v.samples||typeof v.samples!=='object'||Array.isArray(v.samples))return false
  const samples=v.samples as Record<string,unknown>
  if(Object.keys(samples).length!==diagnosticsMetrics.length||!diagnosticsMetrics.every(key=>key in samples))return false
  return diagnosticsMetrics.every(key=>{
    const sample=samples[key]
    if(!sample||typeof sample!=='object'||Array.isArray(sample))return false
    const s=sample as Record<string,unknown>
    return Object.keys(s).length===3&&('value' in s)&&('observed_at' in s)&&('state' in s)&&
      (s.value===null||(typeof s.value==='number'&&Number.isFinite(s.value)&&s.value>=0))&&
      (s.observed_at===null||rfc3339(s.observed_at))&&['current','stale','unknown','unverified'].includes(s.state as string)
  })
}
function requireAuthenticatedScope(scope:WorkflowScope):void {
  const view=adminSession.view()
  if(view.mode!=='authenticated')throw new ApiError(401,'Authenticated local operator session required')
  if(!validWorkflowScope(scope))throw new ApiError(409,'Current Core and data identity required')
}
function sessionError(error:unknown):never {
  if(error instanceof AdminSessionError)throw new ApiError(error.status,error.message)
  throw error
}
async function request<T>(path: string, method = 'GET', body?: unknown, expectedDataId?: string,timeout=15_000,expectedInstanceId?:string,signal?:AbortSignal): Promise<T> {
  const headers: Record<string,string> = {}
  if (body !== undefined) headers['Content-Type']='application/json'
  if (expectedDataId) headers['X-VOD-Data-ID']=expectedDataId
  if (expectedInstanceId) headers['X-VOD-Instance-ID']=expectedInstanceId
  const generation=adminSession.view().generation
  try {
    const response = await adminFetch(base + path, {
      method,headers,body:body===undefined?undefined:JSON.stringify(body),signal:signal?AbortSignal.any([signal,AbortSignal.timeout(timeout)]):AbortSignal.timeout(timeout)
    })
    if (!response.ok) {
      const data = await response.json().catch(() => null)
      if(adminSession.view().generation!==generation)throw new ApiError(401,'Admin session changed')
      throw new ApiError(response.status, typeof data?.error === 'string' ? data.error : `HTTP ${response.status}`)
    }
    const data=await response.json() as T
    if(adminSession.view().generation!==generation)throw new ApiError(401,'Admin session changed')
    return data
  }catch(error){sessionError(error)}
}
function page<T>(path: string, cursor = '', limit = 50,scope?:WorkflowScope) {
  const query = new URLSearchParams({ limit: String(limit) })
  if (cursor) query.set('cursor', cursor)
  return request<Page<T>>(`${path}?${query}`,'GET',undefined,scope?.dataId,15_000,scope?.instanceId)
}
const idPath = (id: string) => encodeURIComponent(id)
async function createWorkflow(payload:unknown,scope?:WorkflowScope):Promise<Workflow> {
  // The candidate mutation requires both current identity headers exactly once.
  // Never degrade an unscoped or partially scoped candidate to a legacy POST.
  const candidate=payload!==null&&typeof payload==='object'&&('candidate_id' in payload||'candidate_revision' in payload)
  if(candidate&&!validWorkflowScope(scope))throw new ApiError(409,'Current Core and data identity required for candidate attachment')
  return request<Workflow>('/workflows','POST',payload,scope?.dataId,15_000,scope?.instanceId)
}
async function scopedJobMutation<T>(path:string,scope:WorkflowScope,timeout=15_000):Promise<T>{
  if(!validWorkflowScope(scope))throw new ApiError(409,'Current Core and data identity required')
  return request<T>(path,'POST',undefined,scope.dataId,timeout,scope.instanceId)
}
export const api = {
  health: async () => {
    const health=await request<Health>('/health')
    if(health?.status==='ok')try{adminSession.observeHealth(health.mode,{dataId:health.data_id??'',instanceId:health.instance_id??''})}catch(error){sessionError(error)}
    return health
  },
  resources: (scope: WorkflowScope,signal?:AbortSignal) => {
    if(!validWorkflowScope(scope))throw new ApiError(409,'Current Core and data identity required')
    return request<ResourceRuntimeSnapshot>('/settings/resources','GET',undefined,scope.dataId,15_000,scope.instanceId,signal)
  },
  diagnosticsHealth: async (scope:WorkflowScope,signal?:AbortSignal):Promise<DiagnosticsHealthResponse> => {
    requireAuthenticatedScope(scope)
    const result=await request<unknown>('/diagnostics/health','GET',undefined,scope.dataId,15_000,scope.instanceId,signal)
    if(!validDiagnosticsHealth(result))throw new ApiError(503,'Diagnostics health response is missing or invalid')
    return result
  },
  supportReport: async (selection:SupportReportRequest,scope:WorkflowScope,generation:number,signal:AbortSignal,format:'json'='json'):Promise<Response> => {
    if(format!=='json'||!validWorkflowScope(scope))throw new ApiError(400,'Invalid support report request')
    const view=adminSession.view()
    if(view.mode!=='authenticated'||view.generation!==generation)throw new ApiError(401,'Authenticated operator session changed')
    if(signal.aborted)throw new DOMException('Canceled','AbortError')
    try{
      const response=await adminFetch(SUPPORT_REPORT_PATH,{
        method:'POST',
        headers:{'Accept':'application/json','Content-Type':'application/json','X-VOD-Data-ID':scope.dataId,'X-VOD-Instance-ID':scope.instanceId},
        body:JSON.stringify(selection),signal,redirect:'error'
      })
      const current=adminSession.view()
      if(current.mode!=='authenticated'||current.generation!==generation){void response.body?.cancel().catch(()=>{});throw new ApiError(401,'Authenticated operator session changed')}
      return response
    }catch(error){sessionError(error)}
  },
  saveResources: (patch: ResourcePatch, scope: WorkflowScope) => request<ResourcePlan>('/settings/resources', 'PUT', patch,scope.dataId,15_000,scope.instanceId),
  storage: () => request<Storage>('/storage'),
  storageInventory: () => request<StorageInventory>('/storage/inventory'),
  renderStorage: () => request<RenderStorage>('/storage/render-workspaces','GET',undefined,undefined,15_000),
  proxyStorage: () => request<ProxyStorage>('/storage/proxies','GET',undefined,undefined,25_000),
  proxyPlan: (payload:ProxyRangeRequest,expectedDataId:string)=>request<ProxyRangePlan>('/proxies/plan','POST',payload,expectedDataId,75000),
  jobs: (cursor = '',scope?:WorkflowScope) => page<Job>('/jobs', cursor,50,scope),
  job: (id: string,scope?:WorkflowScope) => request<Job>(`/jobs/${idPath(id)}`,'GET',undefined,scope?.dataId,15_000,scope?.instanceId),
  assets: (cursor = '') => page<Asset>('/assets', cursor),
  asset: (id:string,expectedDataId?:string)=>request<Asset>(`/assets/${idPath(id)}`,'GET',undefined,expectedDataId),
  projects: (cursor = '',scope?:WorkflowScope) => page<Project>('/projects', cursor, 20,scope),
  project: (id: string) => request<Project>(`/projects/${idPath(id)}`),
  channels: () => request<{ items: Channel[] }>('/channels'),
  streams: (channel:string,scope?:WorkflowScope) => request<{items:StreamObservation[]}>(`/streams?${new URLSearchParams({channel,limit:'50'})}`,'GET',undefined,scope?.dataId,15_000,scope?.instanceId),
  channelQueue: (id: string) => request<ChannelQueue>(`/channels/${idPath(id)}/queue`),
  archiveChannelSource: (id: string, sourceJobID: string, expectedDataId: string) => request<Job>(`/channels/${idPath(id)}/archive`, 'POST', {source_job_id: sourceJobID}, expectedDataId),
  setChannelQueue: (id: string, paused: boolean) => request<ChannelQueue>(`/channels/${idPath(id)}/queue`, 'PUT', { paused }),
  setChannelTracking: (id: string, enabled: boolean, collect_chat: boolean) => request<Channel>(`/channels/${idPath(id)}/tracking`, 'PUT', { enabled, collect_chat }),
  workflows: (cursor='',scope?:WorkflowScope) => page<Workflow>('/workflows',cursor,30,scope),
  workflowProfile: (id:string,scope?:WorkflowScope) => request<WorkflowProfile>(`/channels/${idPath(id)}/profile`,'GET',undefined,scope?.dataId,15_000,scope?.instanceId),
  saveWorkflowProfile: (id:string,profile:WorkflowProfile,scope?:WorkflowScope) => request<WorkflowProfile>(`/channels/${idPath(id)}/profile`,'PUT',profile,scope?.dataId,15_000,scope?.instanceId),
  createWorkflow,
  cancelWorkflow: (id:string,scope:WorkflowScope) => scopedJobMutation<Workflow>(`/workflows/${idPath(id)}/cancel`,scope),
  linkWorkflowEditReview: (id:string,input:WorkflowEditReviewLink,scope:WorkflowScope) => request<Workflow>(`/workflows/${idPath(id)}/edit-review/link`,'POST',input,scope.dataId,120_000,scope.instanceId),
  youtubeAccounts: () => request<{items:YouTubeAccount[]}>('/youtube/accounts'),
  addChannel: (slug: string) => request<Channel>('/channels', 'POST', { platform: 'kick', slug }),
  createProject: (name: string, document: unknown, expectedDataId?:string) => request<Project>('/projects', 'POST', { name, document },expectedDataId),
  saveProject: (id: string, name: string, document: unknown, revision: number, expectedDataId?:string) =>
    request<Project>(`/projects/${idPath(id)}`, 'PUT', { name, document, revision },expectedDataId),
  createJob: (kind: string, key: string, payload: unknown, schedule?: JobSchedule,expectedDataId?:string,expectedInstanceId?:string) =>
    request<Job>('/jobs', 'POST', { kind, idempotency_key: key, payload, ...schedule },expectedDataId,15_000,expectedInstanceId),
  setJobSchedule: (id: string, schedule: JobSchedule, expected: JobSchedule,scope?:WorkflowScope) => request<Job>(`/jobs/${idPath(id)}/schedule`, 'PUT', { ...schedule, expected },scope?.dataId,15_000,scope?.instanceId),
  cancelJob: (id: string,scope:WorkflowScope) => scopedJobMutation<Job>(`/jobs/${idPath(id)}/cancel`,scope),
  cancelQueued: (items:Pick<Job,'id'|'kind'|'attempts'|'updated_at'>[],scope:WorkflowScope) => {
    if(!validWorkflowScope(scope))throw new ApiError(409,'Current Core and data identity required')
    return request<{ids:string[]}>('/jobs/cancel-queued','POST',{items},scope.dataId,15_000,scope.instanceId)
  },
  resumeJob: (id: string,scope:WorkflowScope,timeout=15_000) => scopedJobMutation<Job>(`/jobs/${idPath(id)}/resume`,scope,timeout),
  pause: (paused: boolean) => request<{ paused: boolean }>(`/automation/${paused ? 'pause' : 'resume'}`, 'POST'),
  content: (id: string) => `${base}/assets/${idPath(id)}/content`,
  events: () => new CoreEventStream()
}

// Browser request headers are ByteString; preserve the extension and use a
// conservative ASCII display name for non-ASCII filenames. Core accepts the
// header literally and does not decode RFC5987 names.
export function importFilename(name: string): string {
  const dot = name.lastIndexOf('.')
  const extension = dot >= 0 ? name.slice(dot).replace(/[^.a-zA-Z0-9]/g, '') : ''
  const base = (dot >= 0 ? name.slice(0, dot) : name)
    .replace(/ı/g, 'i').replace(/İ/g, 'I')
    .normalize('NFKD').replace(/[\u0300-\u036f]/g, '')
    .replace(/[^a-zA-Z0-9 _.-]/g, '_').trim().slice(0, 180) || 'media'
  return base + extension
}

export async function importAsset(file: File, name: string, onProgress: (percent: number) => void, signal: AbortSignal): Promise<Asset> {
  // Fetch is required for authenticated imports: unlike XHR, it can forbid
  // redirects and ambient credentials. A streamed File body has no truthful
  // browser upload-progress callback; report only start and confirmed finish.
  if(adminSession.view().mode!=='legacy'){
    const generation=adminSession.view().generation
    try{
      onProgress(0)
      const response=await adminFetch(base+'/assets',{method:'POST',headers:{'Content-Type':'application/octet-stream','X-Filename':name},body:file,signal})
      const data=await response.json().catch(()=>null)
      if(adminSession.view().generation!==generation)throw new ApiError(401,'Admin session changed')
      if(!response.ok||!data)throw new ApiError(response.status,typeof data?.error==='string'?data.error:'Import outcome could not be confirmed')
      onProgress(100);return data as Asset
    }catch(error){sessionError(error)}
  }
  return new Promise((resolve, reject) => {
    if (signal.aborted) { reject(new DOMException('Canceled', 'AbortError')); return }
    const xhr = new XMLHttpRequest()
    const context=adminSession.context(base+'/assets','POST',{'Content-Type':'application/octet-stream','X-Filename':name},signal)
    const abort = () => xhr.abort()
    signal.addEventListener('abort', abort, { once: true })
    const finish = () => signal.removeEventListener('abort', abort)
    xhr.open('POST', base + '/assets')
    for(const [key,value] of context.headers)xhr.setRequestHeader(key,value)
    xhr.upload.onprogress = event => { if (event.lengthComputable) onProgress(Math.floor(event.loaded * 100 / event.total)) }
    xhr.onload = () => {
      finish()
      try{adminSession.response(base+'/assets',context,xhr.status,xhr.getResponseHeader('WWW-Authenticate')==='Bearer')}catch(error){reject(error instanceof AdminSessionError?new ApiError(error.status,error.message):error);return}
      let data: any
      try { data = JSON.parse(xhr.responseText) } catch { reject(new ApiError(xhr.status, 'Invalid response')); return }
      if (xhr.status >= 200 && xhr.status < 300) resolve(data as Asset)
      else reject(new ApiError(xhr.status, data?.error || `HTTP ${xhr.status}`))
    }
    xhr.onerror = () => { finish(); reject(new Error('Network connection interrupted')) }
    xhr.onabort = () => { finish(); reject(new DOMException('Canceled', 'AbortError')) }
    try { xhr.send(file) } catch (error) { finish(); reject(error) }
  })
}
export function mergeItems<T extends { id: string }>(old: T[], updated: T[]): T[] {
  const byId = new Map(old.map(item => [item.id, item]))
  for (const item of updated) byId.set(item.id, item)
  return Array.from(byId.values())
}
