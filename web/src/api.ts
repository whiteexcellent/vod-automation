export interface Capability { available: boolean; reason?: string }
export interface ResourceSettings { profile: 'eco' | 'balanced' | 'performance'; download_bytes_per_second: number; upload_bytes_per_second: number }
export interface ResourcePlan extends ResourceSettings { threads: number }
export interface Health { status: string; version: string; mode: string; instance_id?: string; paused: boolean; capabilities: Record<string, Capability>; resources?: ResourcePlan }
export interface Page<T> { items: T[]; next_cursor: string }
export interface Asset { id: string; name: string; bytes: number; sha256: string; created_at: string }
export interface Channel { id: string; platform: string; slug: string; created_at: string }
export interface Project { id: string; name: string; document: unknown; revision: number; created_at: string; updated_at: string }
export type JobState = 'queued' | 'running' | 'succeeded' | 'failed' | 'canceled' | 'needs_review' | 'waiting_space'
export interface JobSchedule { priority: number; not_before?: string | null }
export interface Job extends JobSchedule { id: string; kind: string; state: JobState; progress: number; attempts: number; payload: unknown; result?: unknown; error?: string; cancel_requested: boolean; created_at: string; updated_at: string }
export interface Storage { free_bytes: number; reserve_bytes: number; max_import_bytes: number }
export interface YouTubeAccount { id:string;label:string;channel_id:string;created_at:string }
export interface Workflow {id:string;spec:{channel:string;source_id:string;source_title:string;name:string;account_id?:string};download_job_id:string;upload_job_id?:string;download_state:JobState;upload_state?:JobState;canceled:boolean;error?:string;created_at:string;updated_at:string}
export interface Stream { type: string; codec: string; width?: number; height?: number; averageFrameRate?: string; frameRate?: string; attachedPicture?: boolean }
export interface MediaInfo { durationSeconds: number; sizeBytes: number; format: string; streams: Stream[] }
export interface ExportResult { asset: Asset; quality: { reencoded: boolean; mode: string; warnings?: string[]; output: MediaInfo } }

export class ApiError extends Error {
  constructor(public status: number, message: string) { super(message); this.name = 'ApiError' }
}
const base = '/api/v1'
async function request<T>(path: string, method = 'GET', body?: unknown): Promise<T> {
  const response = await fetch(base + path, {
    method, cache: 'no-store', credentials: 'same-origin',
    headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
    signal: AbortSignal.timeout(15_000)
  })
  if (!response.ok) {
    const data = await response.json().catch(() => null)
    throw new ApiError(response.status, typeof data?.error === 'string' ? data.error : `HTTP ${response.status}`)
  }
  return response.json() as Promise<T>
}
function page<T>(path: string, cursor = '', limit = 50) {
  const query = new URLSearchParams({ limit: String(limit) })
  if (cursor) query.set('cursor', cursor)
  return request<Page<T>>(`${path}?${query}`)
}
const idPath = (id: string) => encodeURIComponent(id)
export const api = {
  health: () => request<Health>('/health'),
  resources: () => request<ResourcePlan>('/settings/resources'),
  saveResources: (settings: ResourceSettings) => request<ResourcePlan>('/settings/resources', 'PUT', settings),
  storage: () => request<Storage>('/storage'),
  jobs: (cursor = '') => page<Job>('/jobs', cursor),
  job: (id: string) => request<Job>(`/jobs/${idPath(id)}`),
  assets: (cursor = '') => page<Asset>('/assets', cursor),
  projects: (cursor = '') => page<Project>('/projects', cursor, 20),
  project: (id: string) => request<Project>(`/projects/${idPath(id)}`),
  channels: () => request<{ items: Channel[] }>('/channels'),
  workflows: (cursor='') => page<Workflow>('/workflows',cursor,30),
  createWorkflow: (payload:unknown) => request<Workflow>('/workflows','POST',payload),
  cancelWorkflow: (id:string) => request<Workflow>(`/workflows/${idPath(id)}/cancel`,'POST'),
  youtubeAccounts: () => request<{items:YouTubeAccount[]}>('/youtube/accounts'),
  addChannel: (slug: string) => request<Channel>('/channels', 'POST', { platform: 'kick', slug }),
  createProject: (name: string, document: unknown) => request<Project>('/projects', 'POST', { name, document }),
  saveProject: (id: string, name: string, document: unknown, revision: number) =>
    request<Project>(`/projects/${idPath(id)}`, 'PUT', { name, document, revision }),
  createJob: (kind: string, key: string, payload: unknown, schedule?: JobSchedule) =>
    request<Job>('/jobs', 'POST', { kind, idempotency_key: key, payload, ...schedule }),
  setJobSchedule: (id: string, schedule: JobSchedule, expected: JobSchedule) => request<Job>(`/jobs/${idPath(id)}/schedule`, 'PUT', { ...schedule, expected }),
  cancelJob: (id: string) => request<Job>(`/jobs/${idPath(id)}/cancel`, 'POST'),
  resumeJob: (id: string) => request<Job>(`/jobs/${idPath(id)}/resume`, 'POST'),
  pause: (paused: boolean) => request<{ paused: boolean }>(`/automation/${paused ? 'pause' : 'resume'}`, 'POST'),
  content: (id: string) => `${base}/assets/${idPath(id)}/content`,
  events: () => new EventSource(base + '/events')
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

export function importAsset(file: File, name: string, onProgress: (percent: number) => void, signal: AbortSignal): Promise<Asset> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) { reject(new DOMException('Canceled', 'AbortError')); return }
    const xhr = new XMLHttpRequest()
    const abort = () => xhr.abort()
    signal.addEventListener('abort', abort, { once: true })
    const finish = () => signal.removeEventListener('abort', abort)
    xhr.open('POST', base + '/assets')
    xhr.setRequestHeader('Content-Type', 'application/octet-stream')
    xhr.setRequestHeader('X-Filename', name)
    xhr.upload.onprogress = event => { if (event.lengthComputable) onProgress(Math.floor(event.loaded * 100 / event.total)) }
    xhr.onload = () => {
      finish()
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
