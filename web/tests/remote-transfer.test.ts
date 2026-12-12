import {test} from 'node:test'
import assert from 'node:assert/strict'
import {remoteContext,contextKey,buildRemoteRequest,matchesQueuedJob,canPublish,sealedReceipt,matchesPublishedAsset,resumeJobID,publishPath,resumePath,remoteRequest,remoteToken,MAX_REMOTE_BYTES} from '../src/remote-transfer.ts'
import type {AgentStatus,RemoteForm,RemoteJob} from '../src/remote-transfer.ts'
import type {Health} from '../src/api.ts'
import {adminSession} from '../src/admin-session.ts'
import {restartReviewCandidate,readAgentRecoveryPage,readExactRecoveryProof,recoveryContextKey,recoveryStateKey,canRecoverExact,exactRecoveryCurrent,matchesRecoveryStarted,recoveryPagePath,recoveryDetailPath,recoveryPath,AGENT_RECOVERY_CAPABILITY,RECOVERY_PROOF_TTL_MS,readAgentStatus} from '../src/remote-transfer.ts'

const jobId='A'.repeat(43),deviceId='B'.repeat(42)+'A',sha='a'.repeat(64),prefix='b'.repeat(64)
const scope='studio',name='Movie.mp4',url='https://example.invalid/movie.mp4'
function health(capabilities:Health['capabilities']):Health{return {status:'ok',version:'test',mode:'studio',instance_id:'instance',data_id:'data',paused:false,capabilities:{remote_roles:{available:true},...capabilities}}}
const coordinator=remoteContext(health({remote_resumable:{available:true}}),true,false)!
const metadataOnly=remoteContext(health({}),true,false)!
const agent=remoteContext(health({remote_agent:{available:true},remote_agent_resumable:{available:true}}),true,false)!
const baseForm:RemoteForm={scope,kind:'media_download',key:'job-1',asset:'a'.repeat(32),url,name,authorized:true,resumable:false}
function sealedJob():RemoteJob{
 return {id:jobId,scope,kind:'media_download',key:'job-1',state:'succeeded',owner_id:deviceId,payload:{url,name,authorized:true,resumable:true,resumable_max_bytes:4096},payload_sha256:sha,result:{device_id:deviceId,artifact_location:'coordinator_sealed',local_state:'succeeded',payload_sha256:sha,local_result:{job_id:jobId,scope,device_id:deviceId,size:2048,received:2048,sha256:sha,prefix_proof:prefix,sealed:true}}}
}
test('remote controls require live Core identities and distinct role capabilities',()=>{
 assert.equal(coordinator.resumable,true);assert.equal(coordinator.agentResumable,false)
 assert.equal(metadataOnly.resumable,false)
 assert.equal(agent.agent,true);assert.equal(agent.agentResumable,true);assert.equal(agent.resumable,false)
 assert.equal(remoteContext(health({remote_agent:{available:true},remote_resumable:{available:true}}),true,false)?.agentResumable,false)
 assert.equal(remoteContext(health({remote_agent_resumable:{available:true}}),true,false)?.agentResumable,false)
 assert.equal(remoteContext(health({remote_roles:{available:false}}),true,false),null)
 assert.equal(remoteContext({...health({}),data_id:undefined},true,false),null)
 assert.equal(remoteContext(health({}),false,false),null);assert.equal(remoteContext(health({}),true,true),null)
 assert.notEqual(contextKey(coordinator),contextKey({...coordinator,instanceId:'new'}))
 assert.notEqual(contextKey(coordinator),contextKey(metadataOnly))
})
test('resumable is an explicit top-level opt-in; never set for probe or unavailable capability',()=>{
 const normal=buildRemoteRequest(baseForm,coordinator)
 assert.deepEqual(normal,{scope,kind:'media_download',key:'job-1',payload:{url,name,authorized:true}})
 const opted=buildRemoteRequest({...baseForm,resumable:true},coordinator)
 assert.deepEqual(opted,{scope,kind:'media_download',key:'job-1',resumable:true,payload:{url,name,authorized:true}})
 assert.equal(buildRemoteRequest({...baseForm,resumable:true},metadataOnly),null)
 assert.equal(buildRemoteRequest({...baseForm,resumable:true,authorized:false},coordinator),null)
 assert.equal(buildRemoteRequest({...baseForm,resumable:true,kind:'media_probe'},coordinator),null)
 assert.deepEqual(buildRemoteRequest({...baseForm,kind:'media_probe'},metadataOnly),{scope,kind:'media_probe',key:'job-1',payload:{asset_id:'a'.repeat(32)}})
 assert.equal(buildRemoteRequest({...baseForm,kind:'media_hls_download'},coordinator),null)
 assert.deepEqual(buildRemoteRequest({...baseForm,kind:'media_hls_download',resumable:true,name:'Movie.ts'},coordinator),{scope,kind:'media_hls_download',key:'job-1',resumable:true,payload:{url,name:'Movie.ts',authorized:true}})
 assert.equal(buildRemoteRequest(baseForm,agent),null)
 for(const invalid of [{url:'http://example.invalid/a'},{url:'https://user:secret@example.invalid/a'},{name:'../movie.mp4'},{name:'bad.exe'},{key:'bad key'},{scope:'../a'}])assert.equal(buildRemoteRequest({...baseForm,...invalid},coordinator),null)
 assert.equal(matchesQueuedJob(sealedJob(),opted!),true)
 assert.equal(matchesQueuedJob(sealedJob(),normal!),false)
 assert.equal(matchesQueuedJob({...sealedJob(),key:'different'},opted!),false)
 assert.equal(matchesQueuedJob({...sealedJob(),payload:{url,name,authorized:true}},opted!),false)
})
test('publish requires matching terminal sealed receipt with immutable owner, scope, bytes and digest',()=>{
 const j=sealedJob(),proof=sealedReceipt(j)
 assert.ok(proof);assert.equal(proof.received,2048)
 assert.ok(canPublish(j,coordinator));assert.equal(canPublish(j,metadataOnly),false);assert.equal(canPublish(j,agent),false)
 for(const changed of [{state:'leased'},{state:'needs_review'},{kind:'media_probe'},{id:'bad'},{owner_id:jobId},{scope:'other'},{payload_sha256:prefix},{payload:{url,name,authorized:true}},{payload:{url,name,authorized:true,resumable:true,resumable_max_bytes:1}},{result:null}])assert.equal(sealedReceipt({...j,...changed}),null)
 const r=j.result as Record<string,unknown>,p=r.local_result as Record<string,unknown>
 for(const changed of [{sealed:false},{received:1024},{job_id:deviceId},{device_id:jobId},{scope:'other'},{size:0},{size:MAX_REMOTE_BYTES+1},{sha256:'invalid'},{prefix_proof:'invalid'}])assert.equal(sealedReceipt({...j,result:{...r,local_result:{...p,...changed}}}),null)
 for(const changed of [{artifact_location:'agent_only'},{device_id:jobId},{local_state:'needs_review'},{payload_sha256:prefix}])assert.equal(sealedReceipt({...j,result:{...r,...changed}}),null)
 const asset={id:'c'.repeat(32),name,bytes:2048,sha256:sha,created_at:'2026-12-10T00:00:00Z'}
 assert.ok(matchesPublishedAsset(asset,j))
 for(const changed of [{id:'wrong'},{name:'Other.mp4'},{bytes:2047},{sha256:prefix}])assert.equal(matchesPublishedAsset({...asset,...changed},j),false)
 assert.equal(matchesPublishedAsset(asset,{...j,state:'leased'}),false)
})
test('agent resume is available only for the exact live waiting job, never terminal/restart states',()=>{
 const status:AgentStatus={device_id:deviceId,scope,state:'transfer_waiting_resume',job_id:jobId,progress:75}
 assert.equal(resumeJobID(status,agent),jobId)
 for(const state of ['working','transfer_resume_requested','transferring','lease_lost','idle','finish_uncertain','stopped','paused'])assert.equal(resumeJobID({...status,state},agent),null)
 assert.equal(resumeJobID({...status,job_id:undefined},agent),null)
 assert.equal(resumeJobID({...status,job_id:'x'.repeat(43)},agent),null)
 assert.equal(resumeJobID(status,{...agent,agentResumable:false}),null)
 assert.equal(resumeJobID(status,coordinator),null)
 assert.equal(remoteToken(jobId),true);assert.equal(remoteToken('A'.repeat(42)+'B'),false)
})
test('publish/resume use only same-origin local POST with exact job id, empty JSON body and identity fences',async()=>{
 const requests:{url:string;init:RequestInit}[]=[]
 const fake=async (input:RequestInfo|URL,init?:RequestInit)=>{requests.push({url:String(input),init:init!});return new Response(JSON.stringify({resume_requested:true}),{status:202,headers:{'Content-Type':'application/json'}})}
 await remoteRequest(coordinator,publishPath(jobId),{},true,30*60*1000+15000,fake)
 await remoteRequest(agent,resumePath(jobId),{},true,10000,fake)
 assert.deepEqual(requests.map(r=>r.url),['/api/v1/remote/jobs/'+jobId+'/publish','/api/v1/remote/agent/'+jobId+'/resume-transfer'])
 for(const {init} of requests){assert.equal(init.method,'POST');assert.equal(init.body,'{}');assert.equal(init.credentials,'same-origin');assert.deepEqual(init.headers,{'X-VOD-Instance-ID':'instance','X-VOD-Data-ID':'data','Content-Type':'application/json'})}
 const conflict=async()=>new Response(JSON.stringify({error:'conflict'}),{status:409})
 await assert.rejects(remoteRequest(agent,resumePath(jobId),{},true,10000,conflict),/HTTP 409: conflict/)
})
test('identity change aborts the old local request without an automatic repeat',async()=>{
 const lifecycle=new AbortController()
 let calls=0
 const fake=async (_input:RequestInfo|URL,init?:RequestInit):Promise<Response>=>{
  calls++
  return new Promise((_resolve,reject)=>{init!.signal!.addEventListener('abort',()=>reject(init!.signal!.reason),{once:true})})
 }
 const pending=remoteRequest(coordinator,publishPath(jobId),{},true,30*60*1000+15000,fake,lifecycle.signal)
 lifecycle.abort()
 await assert.rejects(pending,{name:'AbortError'})
 assert.equal(calls,1)
})
test('coordinator expired review candidate requires exact opt-in, owner and absent result; not proof of restart eligibility',()=>{
 const candidate={...sealedJob(),state:'needs_review',reason:'lease_expired',result:undefined}
 assert.equal(restartReviewCandidate(candidate),true)
 for(const changed of [{reason:'canceled'},{state:'leased'},{owner_id:undefined},{scope:'../bad'},{kind:'media_probe'},{id:'wrong'},{result:{}},{payload:{url,name,authorized:true}}])assert.equal(restartReviewCandidate({...candidate,...changed}),false)
})
test('restart recovery is distinct from live transfer resume and requires verified evidence, the same local agent and exact job',async()=>{
 const recovery=remoteContext(health({remote_agent:{available:true},remote_agent_resumable:{available:true},remote_agent_recovery_v1:{available:true}}),true,false)!
 const status:AgentStatus={device_id:deviceId,scope,state:'idle',progress:0}
 const record={job_id:jobId,phase:'downloaded',recovery_available:true,source_verified:true,spool_verified:true,coordinator_proof:false,reason:''}
 assert.equal(recovery.agentRecovery,true)
 assert.equal(agent.agentRecovery,false)
 assert.notEqual(contextKey(agent),contextKey(recovery))
 const envelope=(job:unknown)=>({capability:AGENT_RECOVERY_CAPABILITY,agent:status,job})
 const proof=(r:unknown=record)=>readExactRecoveryProof(envelope(r),jobId,status,recovery,1000)
 const eligible=(r:unknown=record,a=status,c=recovery)=>canRecoverExact(proof(r),jobId,a,c,1001)
 assert.equal(proof()?.record.job_id,jobId)
 assert.equal(readExactRecoveryProof({...envelope(record),agent:{...status,scope:'other'}},jobId,status,recovery,1000),null)
 assert.equal(readExactRecoveryProof({...envelope(record),capability:'old'},jobId,status,recovery,1000),null)
 assert.equal(proof({...record,reason:undefined})?.record.reason,'')
 for(const changed of [{job_id:'bad'},{job_id:deviceId},{phase:'unknown'},{coordinator_proof:'yes'},{source_verified:1},{reason:'x'.repeat(1025)},{bearer:'must-not-be-present'}])assert.equal(proof({...record,...changed}),null)
 assert.equal(eligible(),true)
 assert.equal(eligible(record,status,agent),false)
 assert.equal(eligible(record,{...status,device_id:'bad'}),false)
 assert.notEqual(recoveryContextKey(status,recovery),recoveryContextKey({...status,scope:'other'},recovery))
 for(const changed of [{recovery_available:false},{source_verified:false},{spool_verified:false},{phase:'finished'}])assert.equal(eligible({...record,...changed}),false)
 assert.equal(eligible({...record,phase:'sealed',source_verified:true,spool_verified:false,coordinator_proof:true}),true)
 assert.equal(eligible({...record,phase:'sealed',source_verified:false,spool_verified:false,coordinator_proof:true}),false)
 const publishedPending={...record,phase:'downloading',reason:'published_receipt_pending_recovery'}
 assert.equal(eligible(publishedPending),true)
 for(const changed of [{reason:''},{reason:'local_source_receipt_unverified'},{source_verified:false},{spool_verified:false},{coordinator_proof:true},{recovery_available:false}])assert.equal(eligible({...publishedPending,...changed}),false)
 for(const state of ['working','transfer_waiting_resume','transferring','paused','revoked','stopped']){const a={...status,state};assert.equal(canRecoverExact(readExactRecoveryProof({...envelope(record),agent:a},jobId,a,recovery,1000),jobId,a,recovery,1001),false)}
 assert.equal(resumeJobID({...status,job_id:jobId},recovery),null)
 const calls:{url:string;init?:RequestInit}[]=[]
 const ack={capability:AGENT_RECOVERY_CAPABILITY,recovery_started:true,job_id:jobId}
 assert.equal(matchesRecoveryStarted(ack,jobId),true)
 for(const changed of [{job_id:'bad'},{recovery_started:false},{capability:'old'},{recovery_requested:true}])assert.equal(matchesRecoveryStarted({...ack,...changed},jobId),false)
 const fake=async (input:RequestInfo|URL,init?:RequestInit)=>{calls.push({url:String(input),init});return new Response(JSON.stringify(ack))}
 await remoteRequest(recovery,recoveryPagePath(),undefined,false,15000,fake)
 await remoteRequest(recovery,recoveryPagePath(deviceId),undefined,false,15000,fake)
 await remoteRequest(recovery,recoveryDetailPath(jobId),undefined,false,30*60*1000+15000,fake)
 await remoteRequest(recovery,recoveryPath(jobId),{},true,10000,fake)
 assert.deepEqual(calls.map(x=>x.url),['/api/v1/remote/agent/recovery-page','/api/v1/remote/agent/recovery-page?cursor='+deviceId,'/api/v1/remote/agent/'+jobId+'/recovery','/api/v1/remote/agent/'+jobId+'/recover'])
 for(const call of calls.slice(0,3)){assert.equal(call.init?.method,'GET');assert.equal(call.init?.body,undefined);assert.deepEqual(call.init?.headers,{'X-VOD-Instance-ID':'instance','X-VOD-Data-ID':'data'})}
 assert.equal(calls[3].init?.method,'POST')
 assert.equal(calls[3].init?.body,'{}')
 assert.deepEqual(calls[3].init?.headers,{'X-VOD-Instance-ID':'instance','X-VOD-Data-ID':'data','Content-Type':'application/json'})
})
test('uncertain transfer allows only explicit recovery of the affected job with verified durable evidence',()=>{
 const ctx=remoteContext(health({remote_agent:{available:true},remote_agent_resumable:{available:true},remote_agent_recovery_v1:{available:true}}),true,false)!
 const status:AgentStatus={device_id:deviceId,scope,state:'recovery_uncertain',job_id:jobId,progress:75}
 const record={job_id:jobId,phase:'downloaded',recovery_available:true,source_verified:true,spool_verified:true,coordinator_proof:false,reason:''}
 const proof=(r=record,a=status,id=jobId)=>readExactRecoveryProof({capability:AGENT_RECOVERY_CAPABILITY,agent:a,job:r},id,a,ctx,1000)
 const eligible=(r=record,a=status,c=ctx,id=jobId)=>canRecoverExact(proof(r,a,id),id,a,c,1001)
 assert.equal(eligible(),true)
 assert.equal(resumeJobID(status,ctx),null,'uncertainty is not a live transfer pause')
 assert.equal(eligible(record,{...status,job_id:undefined}),false)
 assert.equal(eligible({...record,job_id:deviceId},status,ctx,deviceId),false)
 assert.equal(eligible(record,status,agent),false)
 for(const change of [{source_verified:false},{spool_verified:false},{recovery_available:false},{phase:'finished'},{phase:'needs_review'}])assert.equal(eligible({...record,...change}),false)
 const pending={...record,phase:'downloading',reason:'published_receipt_pending_recovery'}
 assert.equal(eligible(pending),true)
 assert.equal(eligible({...pending,spool_verified:false}),false)
 assert.equal(eligible({...pending,reason:''}),false)
 const sealed={...record,phase:'sealed',spool_verified:false,coordinator_proof:true}
 assert.equal(eligible(sealed),true)
 assert.equal(eligible({...sealed,source_verified:false}),false)
 assert.equal(eligible({...sealed,coordinator_proof:false}),false)
})
test('advisory pages enforce cursor and bounded envelope; no list row is a verified recovery proof',()=>{
 const ctx=remoteContext(health({remote_agent:{available:true},remote_agent_resumable:{available:true},remote_agent_recovery_v1:{available:true}}),true,false)!
 const status:AgentStatus={device_id:deviceId,scope,state:'idle',progress:0}
 const row={job_id:jobId,phase:'sealed',recovery_available:false,source_verified:false,spool_verified:false,coordinator_proof:true,reason:'inspect_exact_job'}
 const page={capability:AGENT_RECOVERY_CAPABILITY,agent:status,jobs:[row],next_cursor:deviceId,complete:false,advisory:true}
 assert.deepEqual(readAgentRecoveryPage(page,status,ctx),{records:[{job_id:jobId,phase:'sealed',historicalSeal:true,reason:'inspect_exact_job'}],nextCursor:deviceId,complete:false})
 assert.equal(readExactRecoveryProof(page,jobId,status,ctx,1),null)
 assert.equal(readExactRecoveryProof({capability:AGENT_RECOVERY_CAPABILITY,agent:status,jobs:[{...row,recovery_available:true,source_verified:true,spool_verified:true}]},jobId,status,ctx,1),null,'legacy global scan is not exact detail')
 for(const changed of [{advisory:false},{complete:true},{next_cursor:''},{next_cursor:'bad'},{jobs:[{...row,recovery_available:true}]},{jobs:[{...row,source_verified:true}]},{jobs:[{...row,spool_verified:true}]},{jobs:[{...row,bearer:'secret'}]},{jobs:Array(129).fill(row)},{agent:{...status,job_id:jobId}},{agent:{...status,scope:'other'}}])assert.equal(readAgentRecoveryPage({...page,...changed},status,ctx),null)
 assert.equal(readAgentRecoveryPage(page,status,ctx,deviceId),null,'server cannot repeat cursor')
 assert.deepEqual(readAgentRecoveryPage({...page,jobs:[],complete:true,next_cursor:''},status,ctx),{records:[],complete:true,nextCursor:''})
 assert.deepEqual(readAgentRecoveryPage({...page,jobs:[]},status,ctx),{records:[],complete:false,nextCursor:deviceId},'empty page is not end of scan')
 const invalid={job_id:'',phase:'needs_review',recovery_available:false,source_verified:false,spool_verified:false,coordinator_proof:false,reason:'local_checkpoint_invalid'}
 assert.equal(readAgentRecoveryPage({...page,jobs:[invalid,invalid]},status,ctx)?.records.length,2)
 assert.equal(readExactRecoveryProof({capability:AGENT_RECOVERY_CAPABILITY,agent:status,job:invalid},'',status,ctx,1),null)
})
test('exact inspection is time, selected job, data, instance, device, scope and observed agent-state bound',()=>{
 const ctx=remoteContext(health({remote_agent:{available:true},remote_agent_resumable:{available:true},remote_agent_recovery_v1:{available:true}}),true,false)!
 const status:AgentStatus={device_id:deviceId,scope,state:'idle',progress:0}
 const row={job_id:jobId,phase:'downloaded',recovery_available:true,source_verified:true,spool_verified:true,coordinator_proof:false,reason:''}
 const raw={capability:AGENT_RECOVERY_CAPABILITY,agent:status,job:row}
 const proof=readExactRecoveryProof(raw,jobId,status,ctx,1000)!
 assert.equal(canRecoverExact(proof,jobId,status,ctx,1001),true)
 assert.equal(canRecoverExact(proof,jobId,status,ctx,1000+RECOVERY_PROOF_TTL_MS-1),true)
 assert.equal(canRecoverExact(proof,jobId,status,ctx,1000+RECOVERY_PROOF_TTL_MS),false)
 assert.equal(exactRecoveryCurrent(proof,jobId,status,ctx,999),false)
 assert.equal(canRecoverExact(proof,deviceId,status,ctx,1001),false)
 for(const changed of [{dataId:'restored'},{instanceId:'new'},{agentRecovery:false}])assert.equal(canRecoverExact(proof,jobId,status,{...ctx,...changed},1001),false)
 for(const changed of [{device_id:jobId},{scope:'other'},{state:'lease_lost'},{job_id:jobId}])assert.equal(canRecoverExact(proof,jobId,{...status,...changed},ctx,1001),false)
 assert.equal(recoveryStateKey({...status,progress:42,last_contact_ms:10},ctx),recoveryStateKey(status,ctx),'heartbeat is not an operation change')
 assert.equal(readExactRecoveryProof({...raw,agent:{...status,state:'lease_lost'}},jobId,status,ctx,1000),null)
 assert.equal(readExactRecoveryProof({...raw,job:{...row,job_id:deviceId}},jobId,status,ctx,1000),null)
 assert.equal(readAgentStatus({...status,job_id:'bad'}),null)
})

test('remote requests default to adminFetch and reject a changed admin session generation',async()=>{
 const original=globalThis.fetch
 const session='A'.repeat(42)+'A',csrf='B'.repeat(42)+'A',credential='C'.repeat(42)+'A'
 const dataId='a'.repeat(32),changedDataId='b'.repeat(32)
 const calls:{url:string;init:RequestInit}[]=[]
 let changeGeneration=false
 globalThis.fetch=async(input:RequestInfo|URL,init?:RequestInit)=>{
  const url=String(input);calls.push({url,init:init!})
  if(url.endsWith('/admin/session/login'))return new Response(JSON.stringify({session,csrf,expires_at:new Date(Date.now()+60*60_000).toISOString(),idle_expires_at:new Date(Date.now()+5*60_000).toISOString()}),{status:200,headers:{'Content-Type':'application/json'}})
  if(changeGeneration){try{adminSession.observeHealth('server',{dataId:changedDataId,instanceId:'instance'})}catch{}}
  return new Response(JSON.stringify({ok:true}),{status:200,headers:{'Content-Type':'application/json'}})
 }
 try{
  await adminSession.login(credential)
  adminSession.observeHealth('server',{dataId,instanceId:'instance'})
  const ctx={...coordinator,dataId}
  assert.deepEqual(await remoteRequest(ctx,publishPath(jobId),{},true),{ok:true})
  const request=calls[1],headers=new Headers(request.init.headers)
  assert.equal(request.url,'/api/v1/remote/jobs/'+jobId+'/publish')
  assert.equal(request.init.credentials,'omit')
  assert.equal(request.init.cache,'no-store')
  assert.equal(headers.get('Authorization'),'Bearer '+session)
  assert.equal(headers.get('X-VOD-Admin-CSRF'),csrf)
  assert.equal(headers.get('X-VOD-Instance-ID'),'instance')
  assert.equal(headers.get('X-VOD-Data-ID'),dataId)
  changeGeneration=true
  await assert.rejects(remoteRequest(ctx,publishPath(jobId),{},true),e=>e instanceof Error&&e.name==='AdminSessionError')
 }finally{globalThis.fetch=original}
})
