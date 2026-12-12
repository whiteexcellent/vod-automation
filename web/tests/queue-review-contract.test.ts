import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { compile } from 'svelte/compiler'
import { api, ApiError } from '../src/api.ts'
import { queueRetryEvidence } from '../src/workflow-form.ts'
import type { Job, WorkflowScope } from '../src/api.ts'

const scope={dataId:'a'.repeat(32),instanceId:'fixture-core'}
const id='b'.repeat(32)
const queue=(extra:Partial<Job>={})=>({kind:'media_download',state:'queued',...extra} as Job)
const download='Waiting for transfer policy: local download accounting is unavailable or policy denies admission.'
const upload='Waiting for transfer policy: local YouTube payload accounting is not enabled for this policy.'
test('only exact queued local transfer wait is classified; prior retry diagnostics survive',()=>{
  const tail='Previous retry error\nAnother diagnostic'
  for(const kind of ['media_download','media_hls_download']){
    const result=queueRetryEvidence(queue({kind,error:download+'\n'+tail}))
    assert.equal(result.policyWait,'download')
    assert.equal(result.remainingError,tail)
  }
  for(const kind of ['youtube_upload','youtube_thumbnail']){
    const result=queueRetryEvidence(queue({kind,error:upload+'\n'+tail}))
    assert.equal(result.policyWait,'upload')
    assert.equal(result.remainingError,tail)
  }
  for(const job of [queue({error:tail+'\n'+download}),queue({error:upload}),queue({kind:'media_export',error:download}),queue({state:'running',error:download}),queue({state:'needs_review',error:download}),queue({error:'Waiting for transfer policy: unknown'})]){
    const result=queueRetryEvidence(job)
    assert.equal(result.policyWait,null)
    assert.equal(result.remainingError,job.error)
  }
})
test('retry lower bound and operator schedule stay distinct, including malformed evidence',()=>{
  const retry='2026-12-11T09:00:00.000Z',later='2026-12-11T10:00:00Z'
  const result=queueRetryEvidence(queue({retry_not_before:retry,not_before:later}))
  assert.equal(result.retry,retry)
  assert.equal(result.earliest,later)
  assert.equal(queueRetryEvidence(queue({retry_not_before:later,not_before:retry})).earliest,later)
  assert.equal(queueRetryEvidence(queue({retry_not_before:'invalid'})).invalidRetry,true)
  assert.equal(queueRetryEvidence(queue({retry_not_before:'2026-12-11'})).invalidRetry,true)
  assert.equal(queueRetryEvidence(queue()).invalidRetry,false)
  assert.equal(queueRetryEvidence(queue()).earliest,null)
})
test('job and workflow actions require exact scope headers and do not fall back after conflict',async t=>{
  const calls:{url:string,init:RequestInit}[]=[]
  t.mock.method(globalThis,'fetch',async(url:RequestInfo|URL,init:RequestInit={})=>{
    if(String(url)==='/api/v1/health')return Response.json({status:'ok',mode:'pc',data_id:scope.dataId,instance_id:scope.instanceId})
    calls.push({url:String(url),init})
    return new Response(JSON.stringify({error:'Core changed'}),{status:409})
  })
  await assert.rejects(api.jobs('',scope),{status:401})
  assert.equal(calls.length,0)
  await api.health()
  const effects=[(s:WorkflowScope)=>api.cancelJob(id,s),(s:WorkflowScope)=>api.resumeJob(id,s),(s:WorkflowScope)=>api.cancelWorkflow(id,s)]
  for(const effect of effects){
    for(const invalid of [undefined,{...scope,dataId:''},{...scope,instanceId:''},{...scope,instanceId:' bad'}]){
      await assert.rejects(effect(invalid as WorkflowScope),e=>e instanceof ApiError&&e.status===409)
    }
    assert.equal(calls.length,0)
  }
  for(const effect of effects)await assert.rejects(effect(scope),e=>e instanceof ApiError&&e.status===409)
  await assert.rejects(api.jobs('',scope),{status:409})
  await assert.rejects(api.job(id,scope),{status:409})
  assert.deepEqual(calls.map(c=>[c.init.method,c.url]),[
    ['POST','/api/v1/jobs/'+id+'/cancel'],['POST','/api/v1/jobs/'+id+'/resume'],['POST','/api/v1/workflows/'+id+'/cancel'],
    ['GET','/api/v1/jobs?limit=50'],['GET','/api/v1/jobs/'+id]
  ])
  for(const c of calls){
    const headers=new Headers(c.init.headers)
    assert.equal(headers.get('X-VOD-Data-ID'),scope.dataId)
    assert.equal(headers.get('X-VOD-Instance-ID'),scope.instanceId)
    assert.equal(c.init.body,undefined)
  }
})
const source=(path:string)=>readFileSync(new URL(path,import.meta.url),'utf8')
test('real App and workflow Svelte compile and wire explicit scope and lazy editors',()=>{
  const app=source('../src/App.svelte'),workflow=source('../src/WorkflowPanel.svelte')
  for(const [filename,code] of [['App.svelte',app],['WorkflowPanel.svelte',workflow]]){
    const result=compile(code,{filename,generate:'client'})
    assert.deepEqual(result.warnings,[])
  }
  for(const panel of ['CompositionPanel','MultitrackPanel']){
    assert(!app.includes(`import ${panel} from`))
    assert(app.includes(`await import('./${panel}.svelte')`))
    assert(app.includes(`{#if ${panel}}<div hidden=`))
  }
  assert.match(app,/if\(next==='composition'\|\|next==='multitrack'\)void loadEditor\(next\)/)
  assert.match(app,/api\.resumeJob\(job\.id,scope,/)
  assert.match(app,/api\.cancelJob\(job\.id,scope\)/)
  assert.match(app,/await api\.job\(job\.id,scope\)/)
  assert.match(app,/\{#if retry\.remainingError\}/)
  assert.match(app,/data-testid="transfer-policy-wait"/)
  assert.match(workflow,/api\.cancelWorkflow\(w\.id,expectedScope\)/)
  assert.match(workflow,/api\.resumeJob\(jobID,expectedScope,/)
  assert.doesNotMatch(workflow,/if \(uncertain\?\.instance !== instance/)
  assert.match(workflow,/Import before filling this form/)
  const vite=source('../vite.config.ts')
  assert.match(vite,/chunkFileNames: 'assets\/index-\[hash\]\.js'/)
  assert.match(vite,/assetFileNames: 'assets\/index-\[hash\]\[extname\]'/)
})
test('published queue contract preserves optional server identity fences and explains local policy evidence',()=>{
  const doc=JSON.parse(source('../../docs/openapi.json'))
  for(const [path,method] of [['/jobs','get'],['/jobs/{id}','get'],['/jobs/{id}/resume','post'],['/jobs/{id}/cancel','post'],['/workflows/{id}/cancel','post']]){
    const op=doc.paths[path][method]
    for(const name of ['X-VOD-Data-ID','X-VOD-Instance-ID'])assert(op.parameters.some((p:{name:string;in:string;required:boolean})=>p.name===name&&p.in==='header'&&p.required===false))
    assert(op.responses['409'])
  }
  assert.match(doc.components.schemas.Job.properties.retry_not_before.description,/does not clear the retry fence/)
  assert.match(doc.components.schemas.Job.properties.error.description,/not a separate job state/)
  assert.match(doc.paths['/settings/resources'].get.description,/current local Runner admission/i)
})
test('browser fixtures explicitly choose PC legacy-local mode, never admin credentials',()=>{
  for(const name of ['browser-candidate-recovery','browser-recovery','browser-range-continuity','browser-smoke','cover-browser','multitrack-browser']){
    const code=source('./'+name+'.mjs')
    assert.match(code,/'--mode',\s*'pc',\s*'--admin-auth-legacy-local'/,name)
    assert.match(code,/'--listen',\s*await localCoreListen\(\)/,name)
    assert.match(code,/localMutationHeaders\(/,name)
    assert.doesNotMatch(code,/'127\.0\.0\.1:0'/,name)
  }
})
