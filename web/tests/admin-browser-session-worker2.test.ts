import {test} from 'node:test'
import assert from 'node:assert/strict'
import {AdminSession,parseAdminGrant} from '../src/admin-session.ts'
import {validNativeMediaRequest,validNativeMediaScope,MEDIA_PROTOCOL} from '../src/admin-media-contract.ts'
import {CoreEventParser} from '../src/admin-sse.ts'
import {beginWorkflowReview,readWorkflowReview,reviewMatches,workflowFingerprint,clearWorkflowReview,WORKFLOW_REVIEW_KEY} from '../src/admin-workflow-recovery.ts'
import {workflowReceiptMatches} from '../src/workflow-form.ts'
import type {WorkflowRequest} from '../src/workflow-form.ts'
import type {Workflow} from '../src/api.ts'

const scope={dataId:'a'.repeat(32),instanceId:'fixture-core'}
const channelId='b'.repeat(32)
const token='A'.repeat(43),csrf='B'.repeat(42)+'A',credential='C'.repeat(42)+'A'
const instant=(n:number)=>new Date(n).toISOString()
const grant=(now:number)=>({session:token,csrf,expires_at:instant(now+60_000),idle_expires_at:instant(now+10_000)})
const json=(value:unknown,status=200)=>new Response(JSON.stringify(value),{status,headers:{'Content-Type':'application/json'}})

test('unknown/ambiguous identity never allows a protected request or a legacy downgrade',async()=>{
  const calls:string[]=[]
  const client=new AdminSession(async url=>{calls.push(String(url));return new Response(null,{status:401,headers:{'WWW-Authenticate':'Bearer'}})})
  await assert.rejects(client.fetch('/api/v1/jobs'),{status:401})
  await assert.rejects(client.fetch('/api/v1/health',{method:'POST'}),{status:401})
  assert.equal(calls.length,0)
  await assert.rejects(client.fetch('/api/v1/health'),{status:401})
  assert.equal(client.view().mode,'locked')
  assert.throws(()=>client.observeHealth('pc',scope),{status:401})
  await assert.rejects(client.fetch('/api/v1/health'),{status:401})
  assert.deepEqual(calls,['/api/v1/health'])
  const ambiguous=new AdminSession()
  assert.throws(()=>ambiguous.observeHealth('pc',{...scope,dataId:'0'.repeat(32)}),{status:409})
  assert.equal(ambiguous.view().mode,'locked')
  const legacy=new AdminSession(async()=>json({}))
  legacy.observeHealth('pc',scope)
  assert.equal(legacy.view().mode,'legacy')
  assert.equal((await legacy.fetch('/api/v1/jobs')).status,200)
  assert.throws(()=>legacy.observeHealth('coordinator',scope),{status:401})
})

test('login uses fixed no-store transport, then verified identity, read bearer and write CSRF; logout aborts and revokes',async()=>{
  let now=Date.now()
  const calls:{url:string;init:RequestInit}[]=[]
  const client=new AdminSession(async(url,init={})=>{
    calls.push({url:String(url),init})
    if(String(url).endsWith('/login'))return json(grant(now))
    if(String(url).endsWith('/revoke'))return new Response(null,{status:204})
    if(String(url).endsWith('/events'))return new Promise((_,reject)=>init.signal!.addEventListener('abort',()=>reject(new Error('aborted')),{once:true}))
    return json({})
  },()=>now)
  try{
    await client.login(credential)
    assert.equal(client.view().mode,'authenticated')
    assert.equal(calls[0].init.body,JSON.stringify({credential}))
    assert(!new Headers(calls[0].init.headers).has('Authorization'))
    await assert.rejects(client.fetch('/api/v1/jobs'),{status:409})
    await client.fetch('/api/v1/health')
    client.observeHealth('pc',scope)
    await client.fetch('/api/v1/jobs')
    await client.fetch('/api/v1/jobs',{method:'POST',headers:{'Content-Type':'application/json'},body:'{}'})
    const read=new Headers(calls[2].init.headers),write=new Headers(calls[3].init.headers)
    assert.equal(read.get('Authorization'),'Bearer '+token);assert(!read.has('X-VOD-Admin-CSRF'))
    assert.equal(write.get('X-VOD-Admin-CSRF'),csrf);assert.equal(write.get('X-VOD-Data-ID'),scope.dataId);assert.equal(write.get('X-VOD-Instance-ID'),scope.instanceId)
    await assert.rejects(client.fetch('/api/v1/jobs',{headers:{'X-VOD-Instance-ID':'foreign'}}),{status:409})
    await assert.rejects(client.fetch('https://foreign.invalid/api/v1/jobs'),{status:403})
    await assert.rejects(client.fetch('/api/v1/../v1/jobs'),{status:403})
    await assert.rejects(client.fetch('/api/v1/admin/session/rotate',{method:'POST'}),{status:403})
    const pending=client.fetch('/api/v1/events')
    const aborted=assert.rejects(pending,/aborted/)
    const revoke=client.logout()
    assert.equal(client.view().mode,'locked');await aborted;assert.equal(await revoke,true)
    assert.equal(calls.at(-1)!.url,'/api/v1/admin/session/revoke')
    assert.equal(new Headers(calls.at(-1)!.init.headers).get('X-VOD-Admin-CSRF'),csrf)
    for(const {init} of calls){assert.equal(init.credentials,'omit');assert.equal(init.redirect,'error');assert.equal(init.cache,'no-store')}
    await assert.rejects(client.fetch('/api/v1/jobs'),{status:401})
    assert(!JSON.stringify(client.view()).includes(token))
  }finally{await client.logout()}
})

test('401, scope change, expired or regressed clock and malformed grant fail closed',async()=>{
  let now=Date.now(),status=200
  const client=new AdminSession(async(url)=>String(url).endsWith('/login')?json(grant(now)):String(url).endsWith('/revoke')?new Response(null,{status:204}):json({},status),()=>now)
  try{
    await client.login(credential);client.observeHealth('pc',scope)
    status=401;await assert.rejects(client.fetch('/api/v1/jobs'),{status:401});assert.equal(client.view().mode,'locked')
    await client.login(credential);client.observeHealth('pc',scope)
    assert.throws(()=>client.observeHealth('pc',{...scope,instanceId:'new-core'}),{status:409})
    await client.login(credential);client.observeHealth('pc',scope);now-=1
    assert.equal(client.view().mode,'locked')
    await client.login(credential);client.observeHealth('pc',scope);now+=10_001
    assert.equal(client.view().mode,'locked')
    for(const bad of [{...grant(now),session:'bad'}, {...grant(now),csrf:token},{...grant(now),extra:1},{...grant(now),idle_expires_at:instant(now-1)},{...grant(now),expires_at:instant(now+1)}])assert.equal(parseAdminGrant(bad,now),null)
  }finally{await client.logout()}
})

test('missing, wrong or revoked media epoch never unlocks native playback',async()=>{
  const client=new AdminSession(async url=>String(url).endsWith('/login')?json(grant(Date.now())):new Response(null,{status:204}))
  let epoch='',clear:string[]=[]
  let resolveGrant:(ok:boolean)=>void=()=>{}
  client.attachMedia({legacy(){},set:async g=>{epoch=g.epoch;return new Promise(r=>resolveGrant=r)},clear:e=>clear.push(e)})
  try{
    await client.login(credential);client.observeHealth('pc',scope)
    assert.equal(client.view().mediaReady,false);assert(epoch)
    client.mediaStatus('wrong-epoch','expired');assert.equal(client.view().mode,'authenticated')
    const revoke=client.logout();resolveGrant(true);await revoke;await Promise.resolve()
    assert.equal(client.view().mediaReady,false);assert(clear.includes(epoch));assert.equal(client.view().mode,'locked')
  }finally{await client.logout()}
})

test('native content allowlist is exact and rejects unknown query, foreign identity, non-media and redirect targets',()=>{
  const origin='http://127.0.0.1:8123',asset='/api/v1/assets/'+channelId+'/content'
  const u=new URL(asset,origin)
  assert(validNativeMediaRequest(u,origin,'GET','video'));assert(validNativeMediaScope(u,scope))
  for(const url of [new URL(asset,'http://localhost:8123'),new URL(asset+'/extra',origin),new URL('/api/v1/jobs',origin),new URL(asset+'#x',origin)])assert(!validNativeMediaRequest(url,origin,'GET','video'))
  assert(!validNativeMediaRequest(u,origin,'POST','video'));assert(!validNativeMediaRequest(u,origin,'GET',''));assert(!validNativeMediaRequest(u,origin,'GET','document'))
  u.search=new URLSearchParams({data_id:scope.dataId,instance_id:scope.instanceId,sha256:'c'.repeat(64),bytes:'1024'}).toString()
  assert(validNativeMediaScope(u,scope));assert(!validNativeMediaScope(u,{...scope,instanceId:'foreign'}))
  u.searchParams.append('token',token);assert(!validNativeMediaScope(u,scope))
})

test('actual service worker keeps grants per client and aborts live Range body on clear, refuses stale epoch and expired grant',async()=>{
  const origin='http://localhost:8123',listeners=new Map<string,(e:any)=>void>()
  const client=(id:string)=>({id,type:'window',url:origin+'/',postMessage(){}})
  const windows=new Map([['one',client('one')],['two',client('two')]])
  const fake:Record<string,unknown>={location:new URL(origin),clients:{get:async(id:string)=>windows.get(id),claim:async()=>{}},addEventListener:(name:string,fn:(e:any)=>void)=>listeners.set(name,fn),skipWaiting:async()=>{}}
  let lastInit:RequestInit|undefined,fetches=0
  fake.fetch=async(_url:unknown,init:RequestInit)=>{
    lastInit=init;fetches++
    const body=new ReadableStream({start(controller){init.signal!.addEventListener('abort',()=>controller.error(new Error('range revoked')),{once:true})}})
    return new Response(body,{status:206,headers:{'Content-Range':'bytes 0-1/10','Content-Type':'video/mp4'}})
  }
  const descriptors=new Map(Object.keys(fake).map(k=>[k,Object.getOwnPropertyDescriptor(globalThis,k)]))
  for(const [k,v] of Object.entries(fake))Object.defineProperty(globalThis,k,{value:v,configurable:true,writable:true})
  try{
    await import('../src/admin-media-worker.ts')
    const message=async(id:string,data:object)=>{
      const pending:Promise<unknown>[]=[];let reply:any
      listeners.get('message')!({source:windows.get(id),data:{protocol:MEDIA_PROTOCOL,...data},ports:[{postMessage:(value:unknown)=>reply=value}],waitUntil:(p:Promise<unknown>)=>pending.push(p)})
      await Promise.all(pending);return reply
    }
    const range=async(id:string)=>{
      let result:Promise<Response>|undefined
      listeners.get('fetch')!({clientId:id,request:{url:origin+'/api/v1/assets/'+channelId+'/content',method:'GET',destination:'video',headers:new Headers({Range:'bytes=0-1'}),signal:new AbortController().signal},respondWith:(p:Promise<Response>)=>result=p})
      return result!
    }
    const epoch=crypto.randomUUID(),next=crypto.randomUUID()
    const mediaGrant={...scope,session:token,epoch,expiresAt:Date.now()+60_000}
    assert.equal((await message('one',{action:'set',grant:mediaGrant})).ok,true)
    assert.equal((await range('two')).status,503);assert.equal(fetches,0)
    assert.equal((await message('one',{action:'set',grant:{...mediaGrant,session:csrf}})).ok,false)
    const response=await range('one');assert.equal(response.status,206);assert.equal(response.headers.get('Content-Range'),'bytes 0-1/10')
    assert.equal(new Headers(lastInit!.headers).get('Authorization'),'Bearer '+token);assert.equal(new Headers(lastInit!.headers).get('Range'),'bytes=0-1')
    const reader=response.body!.getReader(),pending=assert.rejects(reader.read(),/range revoked/)
    await message('one',{action:'clear',epoch});await pending;assert(lastInit!.signal!.aborted)
    assert.equal((await range('one')).status,503)
    assert.equal((await message('one',{action:'set',grant:{...mediaGrant,epoch:next}})).ok,true)
    await message('one',{action:'clear',epoch})
    const nextResponse=await range('one');assert.equal(nextResponse.status,206)
    await message('one',{action:'clear',epoch:next})
    assert.equal((await message('one',{action:'set',grant:{...mediaGrant,expiresAt:Date.now()-1}})).ok,false)
    assert.equal((await range('one')).status,503)
  }finally{for(const [k,d] of descriptors){if(d)Object.defineProperty(globalThis,k,d);else delete (globalThis as any)[k]}}
})

test('SSE accepts split CRLF and multiline notifications, drops unknown/incomplete frames and bounds storage',()=>{
  const out:string[][]=[],p=new CoreEventParser((event,data)=>out.push([event,data]))
  for(const chunk of [': ping\r','\n\r\nevent: job\r\ndata: {\r\ndata: }\r','\n\r\nevent: unknown\ndata: x\n\n','event: refresh\ndata: pending'])p.push(chunk)
  assert.deepEqual(out,[['job','{\n}']]);p.push('\n\n');assert.deepEqual(out.at(-1),['refresh','pending'])
  assert.throws(()=>p.push('x'.repeat(65537)),/limit/)
})

test('durable workflow marker contains no payload or source secret and survives reload; exact scope and revision required',async()=>{
  const data=new Map<string,string>(),storage={get length(){return data.size},key:(i:number)=>[...data.keys()][i]??null,getItem:(k:string)=>data.get(k)??null,setItem:(k:string,v:string)=>{data.set(k,v)},removeItem:(k:string)=>{data.delete(k)}}
  const payload:WorkflowRequest={channel:'fixture',source_id:'private-source-123',source_title:'private title',start:'2026-01-02T10:00:00.123456789Z',end:'2026-01-02T11:00:00.987654321Z',url:'https://example.invalid/secret-path/video.mp4',name:'private.mp4',hls:false,authorized:true,candidate_id:'c'.repeat(64),candidate_revision:1,profile_revision:3}
  const hash=await workflowFingerprint(scope,channelId,payload)
  const record=beginWorkflowReview(storage,scope,channelId,payload,hash)!;assert(record)
  const raw=data.get(WORKFLOW_REVIEW_KEY)!
  for(const secret of [payload.source_id,payload.source_title,payload.url,payload.name,token])assert(!raw.includes(secret))
  const reload=readWorkflowReview(storage);assert.equal(reload.status,'ok');if(reload.status!=='ok')throw new Error()
  assert(reviewMatches(reload.record,scope,channelId,hash,payload))
  for(const changed of [{...payload,candidate_revision:2},{...payload,profile_revision:4},{...payload,url:'https://example.invalid/other.mp4'}]){
    const digest=await workflowFingerprint(scope,channelId,changed)
    assert(!reviewMatches(reload.record,scope,channelId,digest,changed));assert.equal(beginWorkflowReview(storage,scope,channelId,changed,digest),null)
  }
  assert(!reviewMatches(reload.record,{...scope,instanceId:'another'},channelId,hash,payload))
  assert(!reviewMatches(reload.record,{...scope,dataId:'d'.repeat(32)},channelId,hash,payload))
  assert(!reviewMatches(reload.record,scope,'d'.repeat(32),hash,payload))
  assert.equal(beginWorkflowReview(storage,scope,channelId,payload,hash)?.token,raw)
  assert(!clearWorkflowReview(storage,{...record,token:'stale'}));assert(clearWorkflowReview(storage,record));assert.equal(readWorkflowReview(storage).status,'none')
  storage.setItem(WORKFLOW_REVIEW_KEY,'{');assert.equal(readWorkflowReview(storage).status,'malformed');assert.equal(beginWorkflowReview(storage,scope,channelId,payload,hash),null)
  const {candidate_id,candidate_revision,authorized,...spec}=payload
  const receipt={id:'e'.repeat(32),channel_id:channelId,download_job_id:'f'.repeat(32),spec,canceled:false} as Workflow
  assert(workflowReceiptMatches(receipt,payload,channelId,null))
  assert(!workflowReceiptMatches({...receipt,spec:{...spec,start:'2026-01-02T10:00:00.123456788Z'}},payload,channelId,null))
  assert(!workflowReceiptMatches({...receipt,spec:{...spec,profile_revision:4}},payload,channelId,null))
  assert(!workflowReceiptMatches({...receipt,spec:{...spec,url:'different'}},payload,channelId,null))
})
