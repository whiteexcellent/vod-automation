import type {Asset,Job,MediaInfo} from './api.ts'
import {adminFetch,adminSession} from './admin-session.ts'

export interface ProxyRangeRequest {asset_id:string;height:360|540;start_ms:number;end_ms:number}
export interface ProxyRangePayload extends ProxyRangeRequest {source_sha256:string;source_bytes:number;profile_version:string;range_version:string}
export type ProxySegmentState='ready'|'pending'|'needs_review'|'missing'|'deferred'
export interface ProxyRangeSegment {start_ms:number;end_ms:number;state:ProxySegmentState;reason?:string;job_id?:string;producer_job_id?:string;asset?:Asset;playback_start_ms?:number;playback_end_ms?:number;job_key?:string;payload?:ProxyRangePayload}
export interface ProxyRangePlan extends ProxyRangeRequest {source_sha256:string;source_bytes:number;source_duration_ms:number;source_verified:boolean;profile_version:string;range_version:string;segment_ms:number;catalog_complete:boolean;window_complete:boolean;source_complete:boolean;covered_ms:number;segments:ProxyRangeSegment[]}
export interface RangeScope {dataId:string;instanceId:string}
const id=(x:unknown):x is string=>typeof x==='string'&&/^[a-f0-9]{32}$/.test(x)
const sha=(x:unknown):x is string=>typeof x==='string'&&/^[a-f0-9]{64}$/.test(x)
const ms=(x:unknown):x is number=>typeof x==='number'&&Number.isSafeInteger(x)&&x>=0&&x<=604800000
const bytes=(x:unknown):x is number=>typeof x==='number'&&Number.isSafeInteger(x)&&x>0
export const rangeRequest=(a:Asset,height:360|540,start:number,end:number):ProxyRangeRequest|null=>id(a.id)&&sha(a.sha256)&&bytes(a.bytes)&&ms(start)&&ms(end)&&end>start&&end-start<=600000&&[360,540].includes(height)?{asset_id:a.id,height,start_ms:start,end_ms:end}:null
export function rangePlanMatches(p:ProxyRangePlan,r:ProxyRangeRequest,a:Asset):boolean{
 if(!p||p.asset_id!==a.id||p.asset_id!==r.asset_id||p.source_sha256!==a.sha256||p.source_bytes!==a.bytes||p.height!==r.height||p.start_ms!==r.start_ms||p.end_ms!==r.end_ms||!ms(p.source_duration_ms)||p.source_duration_ms<r.end_ms||!Array.isArray(p.segments)||p.segments.length>12||!ms(p.covered_ms)||p.covered_ms>r.end_ms-r.start_ms)return false
 if(typeof p.source_verified!=='boolean'||typeof p.catalog_complete!=='boolean'||typeof p.window_complete!=='boolean'||typeof p.source_complete!=='boolean'||p.profile_version!=='h264-aac-v1'||typeof p.range_version!=='string'||!p.range_version||!ms(p.segment_ms)||p.segment_ms<100)return false
 if(p.source_complete&&(!p.window_complete||p.start_ms!==0||p.end_ms!==p.source_duration_ms))return false
 let last=-1,covered=0
 const producers=new Set<string>()
 for(const s of p.segments){
  if(!s||!ms(s.start_ms)||!ms(s.end_ms)||s.end_ms<=s.start_ms||s.start_ms<last||s.end_ms>p.source_duration_ms||s.start_ms>=r.end_ms||s.end_ms<=r.start_ms||!['ready','pending','needs_review','missing','deferred'].includes(s.state))return false
  last=s.end_ms
  if(s.state==='ready'){
   if(!p.source_verified||!s.asset||!id(s.asset.id)||s.asset.id!==s.producer_job_id||s.asset.id===a.id||producers.has(s.asset.id)||!sha(s.asset.sha256)||!bytes(s.asset.bytes)||s.asset.bytes>256*1048576||!ms(s.playback_start_ms)||!ms(s.playback_end_ms)||s.playback_end_ms<=s.playback_start_ms||s.playback_end_ms>s.end_ms-s.start_ms)return false
   producers.add(s.asset.id)
   covered+=Math.max(0,Math.min(r.end_ms,s.start_ms+s.playback_end_ms)-Math.max(r.start_ms,s.start_ms+s.playback_start_ms))
  }
  if(s.state==='missing'&&s.payload){
   const q=s.payload
   if(!p.source_verified||!p.catalog_complete||q.asset_id!==a.id||q.source_sha256!==a.sha256||q.source_bytes!==a.bytes||q.start_ms!==s.start_ms||q.end_ms!==s.end_ms||q.height!==p.height||q.profile_version!==p.profile_version||q.range_version!==p.range_version||typeof s.job_key!=='string'||!s.job_key||s.job_key.length>200)return false
  }
 }
 return p.covered_ms===covered&&p.window_complete===(p.source_verified&&covered===r.end_ms-r.start_ms)&&p.source_complete===(p.window_complete&&p.start_ms===0&&p.end_ms===p.source_duration_ms)
}
export function segmentPosition(s:ProxyRangeSegment,localMS:number):number|null{
 if(s.state!=='ready'||!ms(s.playback_start_ms)||!ms(s.playback_end_ms)||!Number.isFinite(localMS)||localMS<s.playback_start_ms||localMS>=s.playback_end_ms)return null
 return s.start_ms+localMS
}
export function nextPlayable(p:ProxyRangePlan,s:ProxyRangeSegment):ProxyRangeSegment|null{
 if(!p.source_verified||!p.catalog_complete||s.state!=='ready'||!ms(s.start_ms)||!ms(s.end_ms)||s.end_ms<=s.start_ms||!ms(s.playback_start_ms)||s.playback_start_ms>=s.end_ms-s.start_ms||!p.segments.some(x=>sameReadyRange(x,s)))return null
 const next=p.segments.find(x=>x.start_ms===s.end_ms)
 return s.playback_end_ms===s.end_ms-s.start_ms&&next?.state==='ready'&&next.asset&&next.asset.id!==s.asset?.id&&ms(next.end_ms)&&next.end_ms>next.start_ms&&next.playback_start_ms===0&&ms(next.playback_end_ms)&&next.playback_end_ms>0&&next.playback_end_ms<=next.end_ms-next.start_ms?next:null
}

function sameAsset(a:Asset|undefined,b:Asset|undefined):boolean{
 return !!a&&!!b&&a.id===b.id&&a.sha256===b.sha256&&a.bytes===b.bytes&&a.name===b.name&&a.created_at===b.created_at
}
export function sameReadyRange(a:ProxyRangeSegment,b:ProxyRangeSegment):boolean{
 return a.state==='ready'&&b.state==='ready'&&a.start_ms===b.start_ms&&a.end_ms===b.end_ms&&a.producer_job_id===b.producer_job_id&&a.playback_start_ms===b.playback_start_ms&&a.playback_end_ms===b.playback_end_ms&&sameAsset(a.asset,b.asset)
}
export function rangeCatalogMatches(s:ProxyRangeSegment,a:Asset):boolean{
 return s.state==='ready'&&a.role==='proxy'&&a.id===s.producer_job_id&&sameAsset(s.asset,a)
}
// The plan already hashed each selected derivative and the source. Recheck
// current catalog and committed producer before opening a native media URL;
// a reuse alias, review/canceled job or eviction receipt is not that producer.
export function rangeProducerMatches(p:ProxyRangePlan,s:ProxyRangeSegment,j:Job):boolean{
 if(!j||j.id!==s.producer_job_id||j.kind!=='media_proxy'||j.state!=='succeeded'||j.cancel_requested||j.progress!==100||!Number.isSafeInteger(j.attempts)||j.attempts<1||!j.payload||typeof j.payload!=='object'||!j.result||typeof j.result!=='object')return false
 const q=j.payload as Partial<ProxyRangePayload>,r=j.result as {asset?:Asset;source_asset_id?:string;source_sha256?:string;height?:number;start_ms?:number;end_ms?:number;requested_start_ms?:number;requested_end_ms?:number;profile_version?:string;reused?:boolean;reused_from_job_id?:string;quality?:{input?:Partial<MediaInfo>;output?:Partial<MediaInfo>;outputSha256?:string}}
 const legacy=!q.range_version&&!q.profile_version&&!q.source_sha256&&!q.source_bytes
 const pinned=q.range_version===p.range_version&&q.profile_version===p.profile_version&&q.source_sha256===p.source_sha256&&q.source_bytes===p.source_bytes
 const output=r.quality?.output,video=Array.isArray(output?.streams)?output.streams.find(v=>v?.type==='video'&&!v.attachedPicture):undefined
 const start=video?.startSeconds,duration=video?.durationSeconds,container=output?.durationSeconds
 if(typeof start!=='number'||typeof duration!=='number'||typeof container!=='number'||![start,duration,container].every(Number.isFinite)||duration<=0||container<=0)return false
 // Match Core's primary-video/container intersection. Do not accept a
 // changed timing report even if the derivative ID and hash still match.
 const lo=Math.max(0,Math.ceil(start*1000)),hi=Math.min(s.end_ms-s.start_ms,Math.floor(Math.min(container,start+duration)*1000))
 return !Object.hasOwn(r,'proxy_eviction')&&!r.reused&&!r.reused_from_job_id&&sameAsset(s.asset,r.asset)&&q.asset_id===p.asset_id&&q.height===p.height&&(q.start_ms??0)===s.start_ms&&q.end_ms===s.end_ms&&(legacy||pinned)&&r.source_asset_id===p.asset_id&&r.source_sha256===p.source_sha256&&r.height===p.height&&r.start_ms===s.start_ms&&r.end_ms===s.end_ms&&r.requested_start_ms===s.start_ms&&r.requested_end_ms===s.end_ms&&r.profile_version===p.profile_version&&r.quality?.input?.sizeBytes===p.source_bytes&&output?.sizeBytes===s.asset?.bytes&&r.quality?.outputSha256===s.asset?.sha256&&hi>lo&&lo===s.playback_start_ms&&hi===s.playback_end_ms
}
export function validRangeScope(s:RangeScope):boolean{
 return id(s.dataId)&&typeof s.instanceId==='string'&&s.instanceId.length>0&&s.instanceId.length<=256&&!/[\r\n\x00]/.test(s.instanceId)
}
export function rangeMediaURL(s:RangeScope,a:Asset):string{
 if(!validRangeScope(s)||!id(a.id)||!sha(a.sha256)||!bytes(a.bytes)||a.role!=='proxy')throw new Error('Invalid proxy playback identity')
 return `/api/v1/assets/${encodeURIComponent(a.id)}/content?${new URLSearchParams({data_id:s.dataId,instance_id:s.instanceId,sha256:a.sha256,bytes:String(a.bytes)})}`
}
export async function rangeJSON<T>(path:string,scope:RangeScope|null,signal:AbortSignal,body?:unknown,timeout=15000):Promise<T>{
 const generation=adminSession.view().generation
 const headers:Record<string,string>={}
 if(scope){if(!validRangeScope(scope))throw new Error('Invalid proxy playback identity');headers['X-VOD-Data-ID']=scope.dataId;headers['X-VOD-Instance-ID']=scope.instanceId}
 if(body!==undefined)headers['Content-Type']='application/json'
 const response=await adminFetch('/api/v1'+path,{method:body===undefined?'GET':'POST',headers,body:body===undefined?undefined:JSON.stringify(body),cache:'no-store',credentials:'same-origin',signal:AbortSignal.any([signal,AbortSignal.timeout(timeout)])})
 if(!response.ok){const e=await response.json().catch(()=>null);throw new Error(typeof e?.error==='string'?e.error:`HTTP ${response.status}`)}
 const result=await response.json() as T
 signal.throwIfAborted()
 if(adminSession.view().generation!==generation)throw new Error('Admin session changed')
 return result
}

// Independent selection and preload lifetimes. Cancellation is observable even
// when an older network response wins a race with an AbortSignal.
export class RangeEpoch {
 private controller=new AbortController()
 reset():AbortSignal{this.controller.abort();this.controller=new AbortController();return this.controller.signal}
 current(signal:AbortSignal):boolean{return this.controller.signal===signal&&!signal.aborted}
 cancel():void{this.controller.abort()}
}
const epsilonMS=.001 // floating point conversion only; never a frame/timing allowance
export function rangeDurationValid(s:ProxyRangeSegment,durationSeconds:number):boolean{
 return s.state==='ready'&&ms(s.playback_start_ms)&&ms(s.playback_end_ms)&&s.playback_end_ms>s.playback_start_ms&&Number.isFinite(durationSeconds)&&durationSeconds*1000+epsilonMS>=s.playback_end_ms
}
export type RangeBoundaryDecision='none'|'stop'|'advance'|'early_end'
// A native end event may be preceded by a pause event. Only a natural,
// armed playback boundary can promote; a manual seek/pause or stale player
// cannot. A boundary is consumed once until the user seeks back inside.
export class RangePlaybackGate {
 private token=0
 private armed=false
 private seeking=false
 private settled=false
 activate(token:number){this.token=token;this.armed=false;this.seeking=false;this.settled=false}
 playing(token:number,inside:boolean){if(token===this.token&&inside&&!this.seeking){this.armed=true;this.settled=false}}
 pause(token:number,ended:boolean){if(token===this.token&&!ended)this.armed=false}
 seek(token:number,inside:boolean){if(token===this.token){this.armed=false;this.seeking=true;if(inside)this.settled=false}}
 seeked(token:number,inside:boolean,playing:boolean){if(token===this.token){this.seeking=false;if(inside){this.settled=false;this.armed=playing}}}
 boundary(token:number,s:ProxyRangeSegment,localMS:number,event:'timeupdate'|'ended'|'seeking'|'play',paused:boolean,nativeSeeking:boolean,nativeEnded:boolean):RangeBoundaryDecision{
  if(token!==this.token||this.settled||!ms(s.playback_end_ms)||!Number.isFinite(localMS))return 'none'
  const reached=localMS+epsilonMS>=s.playback_end_ms
  if(!reached&&event!=='ended')return 'none'
  const natural=reached&&this.armed&&!this.seeking&&!nativeSeeking&&event!=='seeking'&&event!=='play'&&(!paused||nativeEnded)
  this.armed=false;this.settled=true
  return !reached?'early_end':natural?'advance':'stop'
 }
}
