import type { Asset, Job } from './api.ts'
import {adminFetch,adminSession} from './admin-session.ts'

export const WAVEFORM_KIND = 'media_waveform'
export const WAVEFORM_PROFILE = 'waveform-native-f32-48k-v1'
export const WAVEFORM_RUN_PREFIX = 'waveform-run:'
export const WAVEFORM_MAX_MS = 43_200_000
const maxFloat32 = 3.4028234663852886e38
const responseLimit = 512 * 1024
const id = (v: unknown): v is string => typeof v === 'string' && /^[a-f0-9]{32}$/.test(v)
const sha = (v: unknown): v is string => typeof v === 'string' && /^[a-f0-9]{64}$/.test(v)
const int = (v: unknown, lo: number, hi: number): v is number => typeof v === 'number' && Number.isSafeInteger(v) && v >= lo && v <= hi
const obj = (v: unknown): v is Record<string, unknown> => !!v && typeof v === 'object' && !Array.isArray(v)
const exact = (v: unknown, keys: readonly string[]): v is Record<string, unknown> =>
  obj(v) && Object.keys(v).length === keys.length && keys.every(k => Object.hasOwn(v, k))

export interface WaveformScope { dataId: string; instanceId: string }
export interface WaveformPayload {
  version: 1; asset_id: string; source_sha256: string; source_bytes: number
  start_ms: number; end_ms: number; bins: number
}
export interface WaveformStats {
  min: number; max: number; peak: number; rms: number
  full_scale_samples: number; overload_samples: number
}
export interface WaveformBin { start_sample: number; end_sample: number; channel_stats: WaveformStats[] }
export type WaveformAnalysis = { status: 'no_audio' } | {
  status: 'ok'; sample_rate: 48000; channels: 1 | 2; stream_index: number
  start_sample: number; end_sample: number; sample_count: number
  channel_stats: WaveformStats[]; bins: WaveformBin[]
}
export interface WaveformResult {
  version: 1; profile: typeof WAVEFORM_PROFILE; decoder_sha256: string
  asset_id: string; source_sha256: string; source_bytes: number
  start_ms: number; end_ms: number; requested_bins: number; analysis: WaveformAnalysis
}

export function validWaveformScope(s: WaveformScope): boolean {
  return id(s.dataId) && typeof s.instanceId === 'string' && s.instanceId.length > 0 &&
    s.instanceId.length <= 128 && s.instanceId.trim() === s.instanceId && !/[\r\n\x00]/.test(s.instanceId)
}

// Role is authoritative: absent role or a derivative is not a source,
// even if its extension, size and hash otherwise look valid.
export function waveformSource(a: Asset | undefined): a is Asset {
  return !!a && a.role === 'source' && id(a.id) && sha(a.sha256) &&
    int(a.bytes, 1, Number.MAX_SAFE_INTEGER) && typeof a.name === 'string' &&
    /\.(mp4|mkv|mov|webm|ts|mp3|m4a|wav)$/i.test(a.name)
}
export function sameWaveformSource(a: Asset | undefined, b: Asset | undefined): boolean {
  return waveformSource(a) && waveformSource(b) && a.id === b.id && a.sha256 === b.sha256 &&
    a.bytes === b.bytes && a.name === b.name
}

const payloadKeys = ['version','asset_id','source_sha256','source_bytes','start_ms','end_ms','bins'] as const
export function validWaveformPayload(v: unknown): v is WaveformPayload {
  return exact(v, payloadKeys) && v.version === 1 && id(v.asset_id) && sha(v.source_sha256) &&
    int(v.source_bytes, 1, Number.MAX_SAFE_INTEGER) && int(v.start_ms, 0, WAVEFORM_MAX_MS) &&
    int(v.end_ms, v.start_ms + 100, Math.min(WAVEFORM_MAX_MS, v.start_ms + 60000)) && int(v.bins, 1, 512)
}
export function waveformPayload(a: Asset | undefined, start: unknown, end: unknown, bins: unknown, durationMS = 0): WaveformPayload | null {
  if (!waveformSource(a)) return null
  const p: unknown = {version:1, asset_id:a.id, source_sha256:a.sha256, source_bytes:a.bytes, start_ms:start, end_ms:end, bins}
  if (!validWaveformPayload(p) || (Number.isFinite(durationMS) && durationMS > 0 && p.end_ms > Math.floor(durationMS))) return null
  return p
}
export function waveformPayloadMatches(a: unknown, b: WaveformPayload): boolean {
  return validWaveformPayload(a) && validWaveformPayload(b) && payloadKeys.every(k => a[k] === b[k])
}
export function waveformPinMatches(p: WaveformPayload, a: Asset | undefined): boolean {
  return waveformSource(a) && validWaveformPayload(p) && p.asset_id === a.id && p.source_sha256 === a.sha256 && p.source_bytes === a.bytes
}

export function newWaveformRunKey(): string {
  return WAVEFORM_RUN_PREFIX + Array.from(crypto.getRandomValues(new Uint8Array(16)), x => x.toString(16).padStart(2,'0')).join('')
}
export function validWaveformRunKey(key: unknown): key is string {
  return typeof key === 'string' && key.startsWith(WAVEFORM_RUN_PREFIX) && id(key.slice(WAVEFORM_RUN_PREFIX.length))
}
export function waveformJobMatches(job: unknown, p: WaveformPayload, expectedID?: string): job is Job {
  if (!obj(job) || job.kind !== WAVEFORM_KIND || !id(job.id) || (expectedID !== undefined && job.id !== expectedID) ||
      !waveformPayloadMatches(job.payload,p) || !int(job.progress,0,100) || !int(job.attempts,0,1) ||
      typeof job.cancel_requested !== 'boolean' || typeof job.created_at !== 'string' || typeof job.updated_at !== 'string' ||
      !['queued','running','succeeded','failed','canceled','needs_review','waiting_space'].includes(String(job.state))) return false
  if (job.state === 'succeeded') return job.attempts === 1 && job.progress === 100 && !job.cancel_requested
  // No partial-result path for analysis.
  return job.result === undefined || job.result === null
}

const statKeys = ['min','max','peak','rms','full_scale_samples','overload_samples'] as const
function stats(v: unknown, count: number): v is WaveformStats {
  if (!exact(v,statKeys) || !int(v.full_scale_samples,0,count) || !int(v.overload_samples,0,v.full_scale_samples)) return false
  const {min,max,peak,rms} = v
  if (typeof min !== 'number' || typeof max !== 'number' || typeof peak !== 'number' || typeof rms !== 'number' ||
      ![min,max,peak,rms].every(n => Number.isFinite(n) && Math.abs(n)<=maxFloat32)) return false
  return count>0 && min<=max && peak===Math.max(Math.abs(min),Math.abs(max)) && rms>=0 && rms<=peak*(1+1e-12) &&
    (peak>=1)===(v.full_scale_samples>0) && (peak>1)===(v.overload_samples>0)
}

export function parseWaveformResult(job: unknown, p: WaveformPayload, source: Asset | undefined, expectedID?: string): WaveformResult | null {
  if (!waveformPinMatches(p,source) || !waveformJobMatches(job,p,expectedID) || job.state !== 'succeeded' || job.cancel_requested) return null
  const r = job.result
  if (!exact(r,['version','profile','decoder_sha256','asset_id','source_sha256','source_bytes','start_ms','end_ms','requested_bins','analysis']) ||
      r.version!==1 || r.profile!==WAVEFORM_PROFILE || !sha(r.decoder_sha256) || r.asset_id!==p.asset_id ||
      r.source_sha256!==p.source_sha256 || r.source_bytes!==p.source_bytes || r.start_ms!==p.start_ms ||
      r.end_ms!==p.end_ms || r.requested_bins!==p.bins) return null
  const a = r.analysis
  if (exact(a,['status']) && a.status==='no_audio') return r as unknown as WaveformResult
  const start=p.start_ms*48, end=p.end_ms*48, count=end-start
  if (!exact(a,['status','sample_rate','channels','stream_index','start_sample','end_sample','sample_count','channel_stats','bins']) ||
      a.status!=='ok' || a.sample_rate!==48000 || (a.channels!==1 && a.channels!==2) || !int(a.stream_index,0,1023) ||
      a.start_sample!==start || a.end_sample!==end || a.sample_count!==count ||
      !Array.isArray(a.channel_stats) || a.channel_stats.length!==a.channels || !Array.isArray(a.bins) || a.bins.length!==p.bins) return null
  const totals: WaveformStats[] = []
  for (const s of a.channel_stats) { if (!stats(s,count)) return null; totals.push(s) }
  const extrema = Array.from({length:a.channels},()=>({min:Infinity,max:-Infinity,energy:0,full:0,over:0}))
  for (let i=0;i<a.bins.length;i++) {
    const b: unknown=a.bins[i], lo=start+Math.floor(i*count/p.bins), hi=start+Math.floor((i+1)*count/p.bins)
    if (!exact(b,['start_sample','end_sample','channel_stats']) || b.start_sample!==lo || b.end_sample!==hi ||
        !Array.isArray(b.channel_stats) || b.channel_stats.length!==a.channels) return null
    for (let c=0;c<a.channels;c++) {
      const s: unknown=b.channel_stats[c]
      if (!stats(s,hi-lo)) return null
      const t=extrema[c]
      t.min=Math.min(t.min,s.min); t.max=Math.max(t.max,s.max); t.energy+=s.rms*s.rms*(hi-lo)
      t.full+=s.full_scale_samples; t.over+=s.overload_samples
    }
  }
  for (let c=0;c<a.channels;c++) {
    const t=extrema[c], s=totals[c]
    if(t.min!==s.min || t.max!==s.max || t.full!==s.full_scale_samples || t.over!==s.overload_samples ||
        Math.abs(Math.sqrt(t.energy/count)-s.rms)>Math.max(1e-15,1e-9*s.rms)) return null
  }
  return r as unknown as WaveformResult
}

export class WaveformHTTPError extends Error {
  readonly status:number
  constructor(status:number, message:string){super(message);this.status=status;this.name='WaveformHTTPError'}
}

async function boundedJSON(response:Response):Promise<unknown>{
  const size=response.headers.get('Content-Length')
  if(size!==null && (!/^\d+$/.test(size)||Number(size)>responseLimit)) throw new Error('Waveform response exceeds the bounded size')
  if(!response.body)throw new Error('Missing waveform response')
  const reader=response.body.getReader(), decoder=new TextDecoder('utf-8',{fatal:true})
  let total=0, text=''
  try{
    for(;;){
      const {done,value}=await reader.read()
      if(done)break
      total+=value.byteLength
      if(total>responseLimit)throw new Error('Waveform response exceeds the bounded size')
      text+=decoder.decode(value,{stream:true})
    }
    text+=decoder.decode()
    return JSON.parse(text)
  }catch(e){void reader.cancel().catch(()=>{});throw e}
  finally{reader.releaseLock()}
}

async function waveformJSON(path:string, scope:WaveformScope, signal:AbortSignal, method:'GET'|'POST'='GET', body?:unknown, fetcher:typeof fetch=adminFetch):Promise<unknown>{
  const generation=adminSession.view().generation
  if(!validWaveformScope(scope))throw new Error('Invalid Core analysis identity')
  const headers:Record<string,string>={'X-VOD-Data-ID':scope.dataId,'X-VOD-Instance-ID':scope.instanceId}
  if(body!==undefined)headers['Content-Type']='application/json'
  const r=await fetcher('/api/v1'+path,{method,headers,cache:'no-store',credentials:'same-origin',
    body:body===undefined?undefined:JSON.stringify(body),signal:AbortSignal.any([signal,AbortSignal.timeout(15000)])})
  if(!r.ok)throw new WaveformHTTPError(r.status,'HTTP '+r.status)
  const data=await boundedJSON(r)
  signal.throwIfAborted()
  if(fetcher===adminFetch&&adminSession.view().generation!==generation)throw new WaveformHTTPError(401,'Admin session changed')
  return data
}

export async function verifyWaveformSource(scope:WaveformScope,source:Asset,signal:AbortSignal,fetcher:typeof fetch=adminFetch):Promise<Asset>{
  if(!waveformSource(source))throw new Error('Original source required')
  const current=await waveformJSON('/assets/'+source.id,scope,signal,'GET',undefined,fetcher) as Asset
  if(!sameWaveformSource(source,current))throw new Error('Original source identity changed')
  return current
}
export async function createWaveformJob(scope:WaveformScope,p:WaveformPayload,key:string,source:Asset,signal:AbortSignal,fetcher:typeof fetch=adminFetch):Promise<Job>{
  const generation=adminSession.view().generation
  if(!waveformPinMatches(p,source)||!validWaveformRunKey(key))throw new Error('Invalid waveform request')
  await verifyWaveformSource(scope,source,signal,fetcher)
  if(fetcher===adminFetch&&adminSession.view().generation!==generation)throw new WaveformHTTPError(401,'Admin session changed')
  const j=await waveformJSON('/jobs',scope,signal,'POST',{kind:WAVEFORM_KIND,idempotency_key:key,payload:p},fetcher)
  if(!waveformJobMatches(j,p))throw new Error('Waveform job identity mismatch')
  return j
}
export async function getWaveformJob(scope:WaveformScope,jobID:string,p:WaveformPayload,signal:AbortSignal,fetcher:typeof fetch=adminFetch):Promise<Job>{
  if(!id(jobID)||!validWaveformPayload(p))throw new Error('Invalid waveform job identity')
  const j=await waveformJSON('/jobs/'+jobID,scope,signal,'GET',undefined,fetcher)
  if(!waveformJobMatches(j,p,jobID))throw new Error('Waveform job identity mismatch')
  return j
}
export async function cancelWaveformJob(scope:WaveformScope,jobID:string,p:WaveformPayload,signal:AbortSignal,fetcher:typeof fetch=adminFetch):Promise<Job>{
  if(!id(jobID)||!validWaveformPayload(p))throw new Error('Invalid waveform job identity')
  const j=await waveformJSON('/jobs/'+jobID+'/cancel',scope,signal,'POST',undefined,fetcher)
  if(!waveformJobMatches(j,p,jobID)||!j.cancel_requested||(j.state!=='running'&&j.state!=='canceled'))throw new Error('Waveform cancellation not confirmed')
  return j
}
