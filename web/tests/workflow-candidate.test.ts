import {test} from 'node:test'
import assert from 'node:assert/strict'
import {readFileSync} from 'node:fs'
import {api,ApiError,validWorkflowScope} from '../src/api.ts'
import type {Asset,StreamObservation,WorkflowCandidate} from '../src/api.ts'
import {blankWorkflowDraft,buildWorkflowRequest,currentSignedObservation,observationIdentity,signedObservationEligible,workflowObservationState} from '../src/workflow-form.ts'

const channel={id:'a'.repeat(32),slug:'synthetic',broadcaster_id:'9007199254740993'}
const scope={dataId:'b'.repeat(32),instanceId:'synthetic-instance'}
const candidate:WorkflowCandidate={id:'c'.repeat(64),revision:1,state:'waiting_source',channel_id:channel.id,broadcaster_id:channel.broadcaster_id,start:'2026-01-02T10:00:00.123456789Z',end:'2026-01-02T11:00:00.987654321Z'}
const row:StreamObservation={channel:channel.slug,broadcaster_id:channel.broadcaster_id,title:'Synthetic broadcast',started_at:candidate.start,ended_at:candidate.end,end_source:'signed_webhook',last_observed:candidate.end,vod_status:'unverified',workflow_candidate:candidate}
const now=Date.parse('2026-01-10T12:00:00Z')
const draft=()=>({...blankWorkflowDraft(),channel:channel.slug,sourceID:'manual-source-1',title:'Authorized video',url:'https://example.invalid/video.mp4',name:'video.mp4',signedStream:structuredClone(row)})
const video:Asset={id:'d'.repeat(32),sha256:'e'.repeat(64),role:'source',bytes:12345,name:'video.mp4',created_at:candidate.end}

test('waiting candidate requires exact registered identity and sends paired top-level reference and untouched nanoseconds',()=>{
  assert.equal(workflowObservationState(row,channel),'waiting_source')
  assert.equal(buildWorkflowRequest(draft(),now).ok,false)
  const built=buildWorkflowRequest(draft(),now,[],channel)
  assert(built.ok)
  assert.deepEqual(built.payload,{
    channel:channel.slug,source_id:'manual-source-1',source_title:'Authorized video',start:candidate.start,end:candidate.end,
    url:'https://example.invalid/video.mp4',name:'video.mp4',hls:false,authorized:true,
    stream_broadcaster_id:channel.broadcaster_id,candidate_id:candidate.id,candidate_revision:1
  })
  const local=buildWorkflowRequest({...draft(),sourceMode:'local',localAssetID:video.id,url:''},now,[video],channel)
  assert(local.ok)
  assert.equal(local.payload.local_asset_id,video.id)
  assert.equal(local.payload.url,'')
  assert.equal(local.payload.candidate_id,candidate.id)
  assert.equal(local.payload.candidate_revision,1)
  assert(!buildWorkflowRequest({...draft(),sourceMode:'local',localAssetID:video.id,url:''},now,[],channel).ok)
  assert(!buildWorkflowRequest({...draft(),sourceMode:'local',localAssetID:video.id,url:''},now,[{...video,role:'export'} as Asset],channel).ok)
  assert(!buildWorkflowRequest({...draft(),url:''},now,[],channel).ok)
  const upload=buildWorkflowRequest({...draft(),account:'f'.repeat(32),kids:'no'},now,[],channel)
  assert(upload.ok)
  assert.equal(upload.payload.account_id,'f'.repeat(32))
  assert.equal(upload.payload.made_for_kids,false)
  assert(!('privacy' in upload.payload))
  assert(!buildWorkflowRequest({...draft(),account:'f'.repeat(32),kids:''},now,[],channel).ok)
})

test('attached, review, malformed, foreign, stale and conflicting observations refuse a new attachment',()=>{
  const attached={...row,workflow_candidate:{...candidate,revision:2,state:'attached' as const,workflow_id:'f'.repeat(32)}}
  const review={...row,vod_status:'lifecycle_conflict',workflow_candidate:{...candidate,state:'needs_review' as const}}
  assert.equal(workflowObservationState(attached,channel),'attached')
  assert.equal(workflowObservationState(review,channel),'needs_review')
  assert.equal(workflowObservationState({...attached,workflow_candidate:{...attached.workflow_candidate,state:'needs_review'}},channel),'needs_review')
  for(const bad of [attached,review,{...row,matchable:false},{...row,workflow_candidate:null},{...row,workflow_candidate:{...candidate,revision:'1'}},
    {...row,workflow_candidate:{...candidate,revision:2}}, {...row,workflow_candidate:{...candidate,revision:9007199254740992}},
    {...row,workflow_candidate:{...candidate,id:'x'.repeat(64)}},{...row,workflow_candidate:{...candidate,channel_id:'e'.repeat(32)}},
    {...row,workflow_candidate:{...candidate,broadcaster_id:'9007199254740992'}},{...row,workflow_candidate:{...candidate,end:'2026-01-02T11:00:00.987654320Z'}},
    {...row,workflow_candidate:{...candidate,workflow_id:'f'.repeat(32)}}]){
    assert(!buildWorkflowRequest({...draft(),signedStream:bad as StreamObservation},now,[],channel).ok)
    assert(!currentSignedObservation(bad as StreamObservation,[bad as StreamObservation],channel))
  }
  assert(!buildWorkflowRequest(draft(),now,[],{...channel,id:'e'.repeat(32)}).ok)
  assert(!buildWorkflowRequest(draft(),now,[],{...channel,broadcaster_id:'9007199254740992'}).ok)
  assert(currentSignedObservation(row,[structuredClone(row)],channel))
  for(const changed of [[],[attached],[review],[row,row],[{...row,workflow_candidate:{...candidate,id:'e'.repeat(64)}}],[row,{...row,workflow_candidate:undefined}],[row,{...row,broadcaster_id:'9007199254740992',workflow_candidate:undefined}]])assert(!currentSignedObservation(row,changed,channel))
  assert.notEqual(observationIdentity(row),observationIdentity({...row,workflow_candidate:{...candidate,id:'e'.repeat(64)}}))
  const legacy={...row,workflow_candidate:undefined}
  assert.equal(workflowObservationState(legacy,channel),'manual_signed')
  assert(!currentSignedObservation(legacy,[row],channel))
  const legacyRequest=buildWorkflowRequest({...draft(),signedStream:legacy},now,[],channel)
  assert(legacyRequest.ok)
  assert(!('candidate_id' in legacyRequest.payload))
})

test('nanosecond interval bounds are exact, impossible dates and out-of-range decimal identities refuse',()=>{
  const tiny={...row,started_at:'2026-01-02T10:00:00.000000001Z',ended_at:'2026-01-02T10:00:00.000000002Z'}
  tiny.workflow_candidate={...candidate,start:tiny.started_at,end:tiny.ended_at}
  const built=buildWorkflowRequest({...draft(),signedStream:tiny},now,[],channel)
  assert(built.ok)
  assert.equal(built.payload.end,tiny.ended_at)
  for(const malformed of [{...tiny,started_at:'2026-02-30T10:00:00.000000001Z'},{...tiny,ended_at:tiny.started_at},{...tiny,ended_at:'2026-01-09T10:00:00.000000002Z'}]){
    const bad={...malformed,workflow_candidate:{...candidate,start:malformed.started_at,end:malformed.ended_at}}
    assert(!buildWorkflowRequest({...draft(),signedStream:bad},now,[],channel).ok)
  }
  assert(!signedObservationEligible({...row,broadcaster_id:'9223372036854775808'},channel.slug,'9223372036854775808'))
  assert(!signedObservationEligible({...row,broadcaster_id:channel.broadcaster_id+'\n'},channel.slug,channel.broadcaster_id+'\n'))
  assert(!signedObservationEligible({...row,ended_at:row.ended_at+'\n'},channel.slug,channel.broadcaster_id))
  assert.equal(workflowObservationState({...row,workflow_candidate:{...candidate,id:candidate.id+'\n'}},channel),'invalid')
})

test('scoped wire sends exact candidate JSON and stale-context headers on GET/POST and waveform scheduling',async()=>{
  const original=globalThis.fetch
  const calls:{url:string,init:RequestInit}[]=[]
  globalThis.fetch=async (url,init={})=>{if(String(url)==='/api/v1/health')return Response.json({status:'ok',mode:'pc',data_id:scope.dataId,instance_id:scope.instanceId});calls.push({url:String(url),init});return new Response(JSON.stringify({items:[row]}),{status:200,headers:{'Content-Type':'application/json'}})}
  try{
    await assert.rejects(api.streams(channel.slug,scope),{status:401})
    assert.equal(calls.length,0)
    await api.health()
    const built=buildWorkflowRequest(draft(),now,[],channel)
    assert(built.ok)
    await api.streams(channel.slug,scope)
    await api.createWorkflow(built.payload,scope)
    await api.setJobSchedule('a'.repeat(32),{priority:1},{priority:0,not_before:candidate.start},scope)
    assert.equal(calls.length,3)
    assert.equal(calls[0].url,'/api/v1/streams?channel=synthetic&limit=50')
    assert.equal(calls[0].init.method,'GET')
    assert.equal(calls[0].init.body,undefined)
    assert.equal(calls[1].url,'/api/v1/workflows')
    assert.equal(calls[1].init.method,'POST')
    assert.deepEqual(JSON.parse(String(calls[1].init.body)),built.payload)
    assert.equal(calls[2].url,`/api/v1/jobs/${'a'.repeat(32)}/schedule`)
    assert.equal(calls[2].init.method,'PUT')
    assert.deepEqual(JSON.parse(String(calls[2].init.body)),{priority:1,expected:{priority:0,not_before:candidate.start}})
    for(const call of calls){const headers=new Headers(call.init.headers);assert.equal(headers.get('X-VOD-Data-ID'),scope.dataId);assert.equal(headers.get('X-VOD-Instance-ID'),scope.instanceId)}
  }finally{globalThis.fetch=original}
})

test('candidate POST never sends an unscoped request or retries a rejected scope as legacy',async()=>{
  const original=globalThis.fetch
  const calls:{url:string,init:RequestInit}[]=[]
  const built=buildWorkflowRequest(draft(),now,[],channel)
  assert(built.ok)
  const {candidate_id,candidate_revision,...manual}=built.payload
  globalThis.fetch=async (url,init={})=>{
    if(String(url)==='/api/v1/health')return Response.json({status:'ok',mode:'pc',data_id:scope.dataId,instance_id:scope.instanceId})
    calls.push({url:String(url),init})
    const headers=new Headers(init.headers)
    const body=init.body?JSON.parse(String(init.body)):null
    if(body?.candidate_id&&(headers.get('X-VOD-Data-ID')!==scope.dataId||headers.get('X-VOD-Instance-ID')!==scope.instanceId))return new Response('Core identity changed',{status:409})
    return new Response(JSON.stringify({items:[row]}),{status:200,headers:{'Content-Type':'application/json'}})
  }
  try{
    await api.health()
    for(const invalid of [undefined,{...scope,dataId:''},{...scope,instanceId:''},{...scope,dataId:scope.dataId+'\n'},{...scope,instanceId:scope.instanceId+'\n'},{...scope,instanceId:'x'.repeat(129)},{...scope,instanceId:' synthetic-instance'}]){
      assert(!validWorkflowScope(invalid))
      await assert.rejects(api.createWorkflow(built.payload,invalid),(err:unknown)=>err instanceof ApiError&&err.status===409)
    }
    await assert.rejects(api.createWorkflow({...manual,candidate_id}),{status:409})
    await assert.rejects(api.createWorkflow({...manual,candidate_revision}),{status:409})
    assert.equal(calls.length,0)
    assert(validWorkflowScope(scope))
    await assert.rejects(api.createWorkflow(built.payload,{...scope,instanceId:'stale-instance'}),(err:unknown)=>err instanceof ApiError&&err.status===409)
    assert.equal(calls.length,1,'no unscoped fallback POST')
    assert.deepEqual(JSON.parse(String(calls[0].init.body)),built.payload)
    await api.createWorkflow(manual)
    await api.streams(channel.slug)
    assert.equal(calls.length,3)
    for(const call of calls.slice(1)){const headers=new Headers(call.init.headers);assert(!headers.has('X-VOD-Data-ID'));assert(!headers.has('X-VOD-Instance-ID'))}
    await api.createWorkflow(built.payload,scope)
    assert.equal(calls.length,4)
    const headers=new Headers(calls[3].init.headers)
    assert.deepEqual([...headers].filter(([name])=>name.startsWith('x-vod-')),[['x-vod-data-id',scope.dataId],['x-vod-instance-id',scope.instanceId]])
  }finally{globalThis.fetch=original}
})

test('OpenAPI exposes candidate states, paired exact request reference, and conditional scoped schedule',()=>{
  const doc=JSON.parse(readFileSync('docs/openapi.json','utf8'))
  const schemas=doc.components.schemas
  assert.equal(doc.paths['/streams'].get.responses['200'].content['application/json'].schema.properties.items.items.$ref,'#/components/schemas/StreamObservation')
  assert.equal(schemas.StreamObservation.properties.workflow_candidate.$ref,'#/components/schemas/WorkflowCandidate')
  assert.deepEqual(schemas.WorkflowCandidate.properties.state.enum,['waiting_source','attached','needs_review'])
  assert.equal(schemas.WorkflowCandidate.properties.revision.format,'int64')
  assert.match(candidate.id,new RegExp(schemas.WorkflowCandidate.properties.id.pattern))
  assert.match(candidate.start,new RegExp(schemas.WorkflowCandidate.properties.start.pattern))
  assert.equal(schemas.WorkflowInput.properties.candidate_id.type,'string')
  assert.equal(schemas.WorkflowInput.properties.candidate_revision.type,'integer')
  assert.equal(schemas.WorkflowInput.properties.candidate_revision.format,'int64')
  assert.deepEqual(schemas.WorkflowInput.dependentRequired.candidate_id,['candidate_revision','stream_broadcaster_id'])
  assert.deepEqual(schemas.WorkflowInput.dependentRequired.candidate_revision,['candidate_id','stream_broadcaster_id'])
  assert(doc.paths['/workflows'].post.responses['409'])
  for(const op of [doc.paths['/streams'].get,doc.paths['/workflows'].post,doc.paths['/jobs/{id}/schedule'].put])for(const name of ['X-VOD-Data-ID','X-VOD-Instance-ID'])assert(op.parameters.some((p:{name:string;in:string})=>p.name===name&&p.in==='header'))
  assert.match(doc.paths['/jobs/{id}/schedule'].put.description,/For media_waveform, expected and both current/)
})

test('conditional candidate scope in OpenAPI and Studio agrees with current Go handler and optional middleware',()=>{
  const doc=JSON.parse(readFileSync('docs/openapi.json','utf8'))
  const post=doc.paths['/workflows'].post,get=doc.paths['/streams'].get
  for(const [name,field] of [['X-VOD-Data-ID','data_id'],['X-VOD-Instance-ID','instance_id']]){
    const p=post.parameters.find((p:{name:string})=>p.name===name)
    const g=get.parameters.find((p:{name:string})=>p.name===name)
    assert.equal(p.required,false,'OpenAPI cannot express conditional header requiredness with a boolean')
    assert.match(p.description,/Conditionally required exactly once/)
    assert(p.description.includes(`current /health ${field}`))
    assert.match(p.description,/Missing, duplicate, malformed or stale returns 409/)
    assert.match(p.description,/Optional for a legacy manual request/)
    assert.equal(g.required,false)
    assert.match(g.description,/Optional for GET \/streams/)
    assert.equal(typeof p.example,'string')
    assert.equal(typeof g.example,'string')
  }
  assert.match(post.description,/including exact replay, require exactly one X-VOD-Data-ID and exactly one X-VOD-Instance-ID/)
  assert.match(post.responses['409'].description,/missing, duplicate, malformed or stale scope/)
  assert(post.responses['400'])
  const examples=post.requestBody.content['application/json'].examples
  assert(!('candidate_id' in examples.manual.value))
  assert.equal(examples.candidate.value.candidate_id.length,64)
  assert.equal(examples.candidate.value.candidate_revision,1)
  assert.equal(examples.candidate.value.stream_broadcaster_id,channel.broadcaster_id)
  // Source contract audit: Core's conditional handler requires both exact
  // values and delegates single-header syntax to the shared scope guard.
  // The global middleware accepts omitted headers on legacy POST/GET.
  const workflows=readFileSync('internal/core/workflows.go','utf8')
  const http=readFileSync('internal/core/http.go','utf8')
  const kickchat=readFileSync('internal/core/kickchat.go','utf8')
  const candidateBranch=workflows.slice(workflows.indexOf('if len(in.CandidateID) != 0 {'),workflows.indexOf('p := in.WorkflowSpec'))
  assert.match(candidateBranch,/!waveformRequestScope\(r\)\s*\|\|\s*s\.InstanceID == ""\s*\|\|\s*r\.Header\.Get\("X-VOD-Instance-ID"\) != s\.InstanceID\s*\{\s*s\.failure\(w, jobs\.ErrConflict\)/)
  assert.match(candidateBranch,/dataID, err := s\.Store\.DataID\(r\.Context\(\)\)/)
  assert.match(candidateBranch,/if r\.Header\.Get\("X-VOD-Data-ID"\) != dataID \{\s*s\.failure\(w, jobs\.ErrConflict\)/)
  assert.match(workflows,/\(len\(in\.CandidateID\) == 0\) != \(len\(in\.CandidateRevision\) == 0\) \{\s*s\.failure\(w, jobs\.ErrInvalid\)/)
  const guard=http.slice(http.indexOf('func waveformRequestScope('),http.indexOf('func (s *Server) getJob('))
  assert.match(guard,/r\.Header\.Values\("X-VOD-Data-ID"\),\s*r\.Header\.Values\("X-VOD-Instance-ID"\)/)
  assert.match(guard,/len\(data\) == 1 && localID\.MatchString\(data\[0\]\) && len\(instance\) == 1/)
  assert.match(http,/if id := r\.Header\.Get\("X-VOD-Instance-ID"\); id != "" && id != s\.InstanceID/)
  assert.match(http,/if expected := r\.Header\.Get\("X-VOD-Data-ID"\); expected != ""/)
  const streamHandler=kickchat.slice(kickchat.indexOf('func (s *Server) streams('),kickchat.indexOf('func chatError('))
  assert(!streamHandler.includes('waveformRequestScope('))
  assert(!streamHandler.includes('X-VOD-Data-ID'))
  assert(!streamHandler.includes('X-VOD-Instance-ID'))
})
