import type {Asset,Health} from './api.ts'
import {adminFetch,adminSession,AdminSessionError} from './admin-session.ts'

export const REMOTE_CAPABILITY='remote_resumable'
export const AGENT_TRANSFER_CAPABILITY='remote_agent_resumable'
export const AGENT_RECOVERY_CAPABILITY='remote_agent_recovery_v1'
export const MAX_REMOTE_BYTES=32*1024**3
export type RemoteContext={instanceId:string;dataId:string;agent:boolean;resumable:boolean;agentResumable:boolean;agentRecovery:boolean}
export type RemoteJob={id:string;scope:string;kind:string;key:string;payload:unknown;payload_sha256:string;state:string;owner_id?:string;reason?:string;result?:unknown}
export type AgentStatus={device_id:string;scope:string;state:string;job_id?:string;progress:number;last_contact_ms?:number}
export type RemoteForm={scope:string;kind:string;key:string;asset:string;url:string;name:string;authorized:boolean;resumable:boolean}
export type RemoteRequest={scope:string;kind:string;key:string;resumable?:true;payload:{asset_id:string}|{url:string;name:string;authorized:true}}
export type SealedReceipt={job_id:string;scope:string;device_id:string;size:number;sha256:string;received:number;prefix_proof:string;sealed:true}
export type AgentRecoverySummary={job_id:string;phase:string;recovery_available:boolean;source_verified:boolean;spool_verified:boolean;coordinator_proof:boolean;reason:string}
// Inventory rows deliberately have no authorization or verified-byte fields.
export type AgentRecoveryAdvisory={job_id:string;phase:string;historicalSeal:boolean;reason:string}
export type AgentRecoveryPage={records:AgentRecoveryAdvisory[];nextCursor:string;complete:boolean}
export const RECOVERY_CURSOR_TTL_MS=120_000
export const RECOVERY_PROOF_TTL_MS=60_000
export type ExactRecoveryProof={kind:'exact';stateKey:string;record:AgentRecoverySummary;verifiedAt:number}
const obj=(v:unknown):v is Record<string,unknown>=>!!v&&typeof v==='object'&&!Array.isArray(v)
const sha=(v:unknown):v is string=>typeof v==='string'&&/^[a-f0-9]{64}$/.test(v)
const positiveBytes=(v:unknown):v is number=>typeof v==='number'&&Number.isSafeInteger(v)&&v>0&&v<=MAX_REMOTE_BYTES
export const validScope=(v:string)=>/^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/.test(v)
// Coordinator IDs are canonical raw URL-safe base64 of exactly 32 bytes.
export const remoteToken=(v:unknown):v is string=>typeof v==='string'&&/^[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]$/.test(v)
export const downloadKind=(kind:string)=>kind==='media_download'||kind==='media_hls_download'

export function remoteContext(health:Health|null,online:boolean,demo:boolean):RemoteContext|null{
 if(!online||demo||health?.capabilities.remote_roles?.available!==true||!health.instance_id||!health.data_id)return null
 const agent=health.capabilities.remote_agent?.available===true
 const agentResumable=agent&&health.capabilities[AGENT_TRANSFER_CAPABILITY]?.available===true
 return {instanceId:health.instance_id,dataId:health.data_id,agent,resumable:!agent&&health.capabilities[REMOTE_CAPABILITY]?.available===true,agentResumable,agentRecovery:agentResumable&&health.capabilities[AGENT_RECOVERY_CAPABILITY]?.available===true}
}
export const contextKey=(ctx:RemoteContext|null)=>ctx?JSON.stringify([ctx.instanceId,ctx.dataId,ctx.agent,ctx.resumable,ctx.agentResumable,ctx.agentRecovery]):''

export function buildRemoteRequest(form:RemoteForm,ctx:RemoteContext|null):RemoteRequest|null{
 if(!ctx||ctx.agent||!validScope(form.scope)||!/^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$/.test(form.key.trim()))return null
 const base={scope:form.scope,kind:form.kind,key:form.key.trim()}
 if(form.kind==='media_probe')return !form.resumable&&/^[a-f0-9]{32}$/.test(form.asset.trim())?{...base,payload:{asset_id:form.asset.trim()}}:null
 if(!downloadKind(form.kind)||!form.authorized||form.resumable&&!ctx.resumable)return null
 const name=form.name.trim(),url=form.url.trim()
 if(!name||new TextEncoder().encode(name).length>180||/[\\/\u0000-\u001f\u007f]/u.test(name)||!(form.kind==='media_hls_download'?/\.ts$/i:/\.(mp4|mkv|mov|webm|ts)$/i).test(name))return null
 try{const u=new URL(url);if(!url.startsWith('https://')||u.protocol!=='https:'||!u.hostname||u.username||u.password||u.hash)return null}catch{return null}
 return {...base,...(form.resumable?{resumable:true as const}:{}),payload:{url,name,authorized:true}}
}
export function resumableJob(job:RemoteJob):boolean {
 return downloadKind(job.kind)&&obj(job.payload)&&job.payload.authorized===true&&job.payload.resumable===true&&positiveBytes(job.payload.resumable_max_bytes)
}
// Coordinator review is only a candidate for same-device recovery; it is
// not evidence that a verified local source or sealed proof still exists.
export function restartReviewCandidate(job:RemoteJob):boolean{
	return resumableJob(job)&&sha(job.payload_sha256)&&job.state==='needs_review'&&job.reason==='lease_expired'&&remoteToken(job.id)&&remoteToken(job.owner_id)&&validScope(job.scope)&&(job.result===undefined||job.result===null)
}
export function matchesQueuedJob(job:RemoteJob,request:RemoteRequest):boolean{
	if(!job||!remoteToken(job.id)||!sha(job.payload_sha256)||job.scope!==request.scope||job.key!==request.key||job.kind!==request.kind||!obj(job.payload))return false
 if('asset_id' in request.payload)return job.payload.asset_id===request.payload.asset_id&&!job.payload.resumable
 return job.payload.url===request.payload.url&&job.payload.name===request.payload.name&&job.payload.authorized===true&&(request.resumable?resumableJob(job):job.payload.resumable!==true&&!job.payload.resumable_max_bytes)
}
// A sealed terminal receipt proves transfer completion, not local publication
// or present bytes. Only the explicit local publish endpoint can register it.
export function sealedReceipt(job:RemoteJob):SealedReceipt|null{
	if(!resumableJob(job)||!sha(job.payload_sha256)||job.state!=='succeeded'||!remoteToken(job.id)||!remoteToken(job.owner_id)||!validScope(job.scope)||!obj(job.result)||!obj(job.payload))return null
 const r=job.result,p=r.local_result
	if(r.artifact_location!=='coordinator_sealed'||r.local_state!=='succeeded'||r.device_id!==job.owner_id||r.payload_sha256!==job.payload_sha256||!obj(p))return null
 if(p.job_id!==job.id||p.scope!==job.scope||p.device_id!==job.owner_id||p.sealed!==true||!positiveBytes(p.size)||!positiveBytes(job.payload.resumable_max_bytes)||p.size>job.payload.resumable_max_bytes||p.received!==p.size||!sha(p.sha256)||!sha(p.prefix_proof))return null
 return {job_id:p.job_id,scope:p.scope,device_id:p.device_id,size:p.size,sha256:p.sha256,received:p.received,prefix_proof:p.prefix_proof,sealed:true} as SealedReceipt
}
export function canPublish(job:RemoteJob,ctx:RemoteContext|null):boolean{
 return !!ctx&&!ctx.agent&&ctx.resumable&&sealedReceipt(job)!==null
}
export function matchesPublishedAsset(asset:unknown,job:RemoteJob):asset is Asset {
 const proof=sealedReceipt(job)
 return !!proof&&obj(job.payload)&&obj(asset)&&typeof asset.id==='string'&&/^[a-f0-9]{32}$/.test(asset.id)&&asset.name===job.payload.name&&asset.bytes===proof.size&&asset.sha256===proof.sha256
}
export function resumeJobID(agent:AgentStatus|null,ctx:RemoteContext|null):string|null{
 return ctx?.agent&&ctx.agentResumable&&agent?.state==='transfer_waiting_resume'&&remoteToken(agent.job_id)&&remoteToken(agent.device_id)&&validScope(agent.scope)?agent.job_id:null
}
export function recoveryContextKey(agent:AgentStatus|null,ctx:RemoteContext|null):string{
 return ctx?.agent&&ctx.agentRecovery&&agent&&remoteToken(agent.device_id)&&validScope(agent.scope)?JSON.stringify([contextKey(ctx),agent.device_id,agent.scope]):''
}
export function readAgentStatus(raw:unknown):AgentStatus|null{
 if(!obj(raw)||!remoteToken(raw.device_id)||typeof raw.scope!=='string'||!validScope(raw.scope)||typeof raw.state!=='string'||!raw.state||raw.state.length>128||typeof raw.progress!=='number'||!Number.isFinite(raw.progress)||raw.progress<0||raw.progress>100||raw.job_id!==undefined&&raw.job_id!==''&&!remoteToken(raw.job_id)||raw.last_contact_ms!==undefined&&(typeof raw.last_contact_ms!=='number'||!Number.isSafeInteger(raw.last_contact_ms)||raw.last_contact_ms<0))return null
 return {device_id:raw.device_id,scope:raw.scope,state:raw.state,progress:raw.progress,job_id:typeof raw.job_id==='string'?raw.job_id:undefined,last_contact_ms:raw.last_contact_ms as number|undefined}
}
// Heartbeats/progress are not operation identities. Any observed state or job
// change invalidates the exact inspection, even when the device is unchanged.
export function recoveryStateKey(agent:AgentStatus|null,ctx:RemoteContext|null):string{
 const key=recoveryContextKey(agent,ctx)
 return key&&agent&&readAgentStatus(agent)?JSON.stringify([key,agent.state,agent.job_id||'']):''
}
function sameRecoveryAgent(raw:unknown,agent:AgentStatus|null,ctx:RemoteContext|null):boolean{
 const key=recoveryStateKey(agent,ctx)
 return !!key&&recoveryStateKey(readAgentStatus(raw),ctx)===key
}
function readRecoveryRecord(v:unknown):AgentRecoverySummary|null{
 if(!obj(v)||typeof v.phase!=='string'||!['downloading','downloaded','transferring','sealed','finished','needs_review'].includes(v.phase)||typeof v.recovery_available!=='boolean'||typeof v.source_verified!=='boolean'||typeof v.spool_verified!=='boolean'||typeof v.coordinator_proof!=='boolean'||v.reason!==undefined&&(typeof v.reason!=='string'||v.reason.length>1024))return null
 if(Object.keys(v).some(k=>!['job_id','phase','recovery_available','source_verified','spool_verified','coordinator_proof','reason'].includes(k)))return null
 const unidentified=v.job_id===''&&v.phase==='needs_review'&&v.reason==='local_checkpoint_invalid'&&!v.recovery_available&&!v.source_verified&&!v.spool_verified&&!v.coordinator_proof
 if(!unidentified&&!remoteToken(v.job_id))return null
 return {job_id:v.job_id as string,phase:v.phase,recovery_available:v.recovery_available,source_verified:v.source_verified,spool_verified:v.spool_verified,coordinator_proof:v.coordinator_proof,reason:typeof v.reason==='string'?v.reason:''}
}
export function readAgentRecoveryPage(raw:unknown,agent:AgentStatus|null,ctx:RemoteContext|null,requestedCursor=''):AgentRecoveryPage|null{
 if(!obj(raw)||raw.capability!==AGENT_RECOVERY_CAPABILITY||!sameRecoveryAgent(raw.agent,agent,ctx)||raw.advisory!==true||typeof raw.complete!=='boolean'||typeof raw.next_cursor!=='string'||raw.complete!==(raw.next_cursor==='')||(!raw.complete&&(!remoteToken(raw.next_cursor)||raw.next_cursor===requestedCursor))||!Array.isArray(raw.jobs)||raw.jobs.length>128||Object.keys(raw).some(k=>!['capability','agent','jobs','next_cursor','complete','advisory'].includes(k)))return null
 const records:AgentRecoveryAdvisory[]=[]
 for(const v of raw.jobs){
  const record=readRecoveryRecord(v)
  if(!record||record.recovery_available||record.source_verified||record.spool_verified)return null
  records.push({job_id:record.job_id,phase:record.phase,historicalSeal:record.coordinator_proof,reason:record.reason})
 }
 return {records,nextCursor:raw.next_cursor,complete:raw.complete}
}
export function readExactRecoveryProof(raw:unknown,jobId:string,agent:AgentStatus|null,ctx:RemoteContext|null,now:number):ExactRecoveryProof|null{
 const stateKey=recoveryStateKey(agent,ctx)
 if(!stateKey||!remoteToken(jobId)||!Number.isFinite(now)||now<0||!obj(raw)||raw.capability!==AGENT_RECOVERY_CAPABILITY||!sameRecoveryAgent(raw.agent,agent,ctx)||Object.keys(raw).some(k=>!['capability','agent','job'].includes(k)))return null
 const record=readRecoveryRecord(raw.job)
 return record?.job_id===jobId?{kind:'exact',stateKey,record,verifiedAt:now}:null
}
function eligibleRecoveryRecord(record:AgentRecoverySummary,agent:AgentStatus|null,ctx:RemoteContext|null):boolean{
 // A crash after the downloader published its complete receipt but before
 // the agent upgraded its checkpoint leaves the record in downloading.
 // Only the explicit positive inspection of that receipt and exact spool
 // makes this state eligible; an interrupted/partial download never does.
 const publishedPending=record.phase==='downloading'&&record.reason==='published_receipt_pending_recovery'&&record.spool_verified&&!record.coordinator_proof
 return !!recoveryContextKey(agent,ctx)&&!!agent&&['idle','lease_lost','finish_uncertain','offline_or_uncertain','recovery_uncertain'].includes(agent.state)&&remoteToken(record.job_id)&&(agent.state!=='recovery_uncertain'||agent.job_id===record.job_id)&&(['downloaded','transferring','sealed'].includes(record.phase)||publishedPending)&&record.recovery_available&&record.source_verified&&(record.spool_verified||record.phase==='sealed'&&record.coordinator_proof)
}
export function exactRecoveryCurrent(proof:ExactRecoveryProof|null,jobId:string,agent:AgentStatus|null,ctx:RemoteContext|null,now:number):boolean{
 return !!proof&&proof.kind==='exact'&&!!proof.stateKey&&proof.stateKey===recoveryStateKey(agent,ctx)&&proof.record.job_id===jobId&&Number.isFinite(now)&&now>=proof.verifiedAt&&now-proof.verifiedAt<RECOVERY_PROOF_TTL_MS
}
export function canRecoverExact(proof:ExactRecoveryProof|null,jobId:string,agent:AgentStatus|null,ctx:RemoteContext|null,now:number):boolean{
 return !!proof&&exactRecoveryCurrent(proof,jobId,agent,ctx,now)&&eligibleRecoveryRecord(proof.record,agent,ctx)
}
export function matchesRecoveryStarted(raw:unknown,jobId:string):boolean{
 return remoteToken(jobId)&&obj(raw)&&raw.capability===AGENT_RECOVERY_CAPABILITY&&raw.recovery_started===true&&raw.job_id===jobId&&Object.keys(raw).every(k=>['capability','recovery_started','job_id'].includes(k))
}
export const publishPath=(id:string)=>'jobs/'+encodeURIComponent(id)+'/publish'
export const resumePath=(id:string)=>'agent/'+encodeURIComponent(id)+'/resume-transfer'
export const recoveryPagePath=(cursor='')=>'agent/recovery-page'+(cursor?'?cursor='+encodeURIComponent(cursor):'')
export const recoveryDetailPath=(id:string)=>'agent/'+encodeURIComponent(id)+'/recovery'
export const recoveryPath=(id:string)=>'agent/'+encodeURIComponent(id)+'/recover'

// All requests remain on Core's same-origin loopback administration API.
// A local publish can take up to 30 minutes hashing/copying; other requests
// keep the short timeout. Never retry an operation automatically.
export async function remoteRequest<T>(ctx:RemoteContext,path:string,body?:unknown,post=false,timeout=10000,fetcher:typeof fetch=adminFetch,lifecycle?:AbortSignal):Promise<T>{
 const headers:Record<string,string>={'X-VOD-Instance-ID':ctx.instanceId,'X-VOD-Data-ID':ctx.dataId}
 if(body!==undefined)headers['Content-Type']='application/json'
	const generation=adminSession.view().generation
 const deadline=AbortSignal.timeout(timeout)
 const r=await fetcher('/api/v1/remote/'+path,{method:post||body!==undefined?'POST':'GET',headers,body:body===undefined?undefined:JSON.stringify(body),credentials:'same-origin',cache:'no-store',signal:lifecycle?AbortSignal.any([deadline,lifecycle]):deadline})
	if(adminSession.view().generation!==generation)throw new AdminSessionError(401,'Admin session changed')
	if(!r.ok){const v=await r.json().catch(()=>null);if(adminSession.view().generation!==generation)throw new AdminSessionError(401,'Admin session changed');throw new Error('HTTP '+r.status+(obj(v)&&typeof v.error==='string'?': '+v.error:''))}
	const value=await r.json() as T
	if(adminSession.view().generation!==generation)throw new AdminSessionError(401,'Admin session changed')
	return value
}
