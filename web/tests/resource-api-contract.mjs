// Run explicitly with Node --experimental-transform-types: the existing
// ApiError parameter property needs transformation beyond strip-only mode.
import {test} from 'node:test'
import assert from 'node:assert/strict'
import {readFileSync} from 'node:fs'
import {compile} from 'svelte/compiler'
import {api,ApiError} from '../src/api.ts'

test('resource API requires verified legacy health, then reads scoped runtime evidence and preserves settings CAS',async t=>{
  const id='a'.repeat(32), scope={dataId:id,instanceId:'core-instance-a'}
  let calls=0,healthCalls=0
  t.mock.method(globalThis,'fetch',async (path,init)=>{
    if(path==='/api/v1/health'){
      healthCalls++
      assert.equal(init.method,'GET')
      return new Response(JSON.stringify({status:'ok',mode:'pc',data_id:id,instance_id:scope.instanceId,paused:false,capabilities:{}}),{status:200})
    }
    calls++
    assert.equal(path,'/api/v1/settings/resources')
    const headers=new Headers(init.headers)
    assert.equal(headers.get('X-VOD-Data-ID'),id)
    assert.equal(headers.get('X-VOD-Instance-ID'),scope.instanceId)
    if(init.method==='PUT')assert.deepEqual(JSON.parse(init.body),{expected_revision:3,transfer:{daily_bytes:0}})
    else assert.equal(init.method,'GET')
    if(calls===2)return new Response(JSON.stringify({revision:4,data_id:id,transfer_budget_status:{
      state:'local_payload_accounting',scope:'local_media_payload',runtime_opt_in:true,schema_present:true,continuity_unverified:false,
      coverage_start:'2026-12-01T00:00:00Z',rows:12,download_policy_allows:true,upload_policy_allows:false,
      period_keys:{zone:'Europe/Istanbul',day:'2026-12-11',month:'2026-12'},
      daily:{complete:true,measured_download_bytes:10,measured_upload_bytes:2,boundary_download_bytes:3,boundary_upload_bytes:4,reserved_download_bytes:5,reserved_upload_bytes:6,charge_bytes:30},
      monthly:{complete:false,measured_download_bytes:10,measured_upload_bytes:2,boundary_download_bytes:3,boundary_upload_bytes:4,reserved_download_bytes:5,reserved_upload_bytes:6,charge_bytes:30}
    }}),{status:200})
    return calls===3?new Response(JSON.stringify({error:'conflict'}),{status:409}):new Response(JSON.stringify({revision:4,data_id:id}),{status:200})
  })
  await assert.rejects(()=>api.resources(scope),e=>e instanceof ApiError&&e.status===401)
  assert.equal(calls,0,'unknown session cannot access a protected resource route')
  assert.equal(healthCalls,0,'unknown refusal happens before network access')
  const health=await api.health()
  assert.equal(health.data_id,id)
  assert.equal(healthCalls,1)
  assert.equal((await api.saveResources({expected_revision:3,transfer:{daily_bytes:0}},scope)).revision,4)
  const runtime=await api.resources(scope)
  assert.equal(runtime.transfer_budget_status?.state,'local_payload_accounting')
  assert.equal(runtime.transfer_budget_status?.download_policy_allows,true)
  assert.equal(runtime.transfer_budget_status?.upload_policy_allows,false)
  assert.equal(runtime.transfer_budget_status?.daily?.charge_bytes,30)
  assert.equal(runtime.transfer_budget_status?.monthly?.complete,false)
  await assert.rejects(()=>api.saveResources({expected_revision:3,transfer:{daily_bytes:0}},scope),e=>e instanceof ApiError&&e.status===409)
  assert.equal(calls,3)
})

test('resource OpenAPI documents optional legacy identity headers, CAS and GET-only runtime evidence',()=>{
  const doc=JSON.parse(readFileSync(new URL('../../docs/openapi.json',import.meta.url),'utf8'))
  for(const [path,method] of [['/settings/resources','get'],['/settings/resources','put'],['/settings/resources/profile/{profile}','post']]){
    const op=doc.paths[path][method]
    for(const name of ['X-VOD-Data-ID','X-VOD-Instance-ID'])assert(op.parameters.some(p=>p.name===name&&p.in==='header'&&p.required===false))
    assert(op.responses['400'])
    assert(op.responses['409'])
  }
  const get=doc.paths['/settings/resources'].get,put=doc.paths['/settings/resources'].put
  assert.equal(get.responses['200'].content['application/json'].schema.$ref,'#/components/schemas/ResourceRuntimeSnapshot')
  assert.equal(put.responses['200'].content['application/json'].schema.$ref,'#/components/schemas/ResourcePlan')
  assert(!put.responses['200'].content['application/json'].schema.properties?.transfer_budget_status)
  assert.match(put.description,/expected_revision/)
  assert.match(put.description,/does not activate.*runtime opt-in/i)
  assert.match(get.description,/one SQLite read transaction/i)
  assert.match(get.description,/local media payload/i)
  assert.match(get.description,/not a global bandwidth meter/i)
  const runtime=doc.components.schemas.ResourceBudgetRuntimeStatus,period=doc.components.schemas.ResourceBudgetPeriodView
  assert(runtime&&period)
  assert.deepEqual(runtime.required,['state','scope','runtime_opt_in','schema_present','continuity_unverified','rows','download_policy_allows','upload_policy_allows'])
  for(const field of ['measured_download_bytes','measured_upload_bytes','boundary_download_bytes','boundary_upload_bytes','reserved_download_bytes','reserved_upload_bytes','charge_bytes'])assert(period.properties[field])
  assert.equal(period.properties.complete.type,'boolean')
  assert.equal(runtime.properties.scope.const,'local_media_payload')
  assert.match(runtime.properties.download_policy_allows.description,/current local Runner policy/i)
  assert.match(period.properties.boundary_download_bytes.description,/ambiguous period attribution/i)
})

test('ResourcePanel compiles and keeps runtime usage separate from the settings revision fence',()=>{
  const panel=readFileSync(new URL('../src/ResourcePanel.svelte',import.meta.url),'utf8')
  const compiled=compile(panel,{filename:'ResourcePanel.svelte',generate:'client'})
  assert.deepEqual(compiled.warnings,[])
  assert.match(panel,/api\.resources\(\{dataId:id,instanceId:instance\},controller\.signal\)/)
  assert.match(panel,/snapshot\.revision!==expectedRevision\|\|observedPlan!=='same'/)
  assert.match(panel,/resourceObservation\(base,snapshot\)/)
  assert.match(panel,/setInterval\(\(\)=>\{if\(allowed&&verified\)void refreshRuntime\(\)\},30_000\)/)
  assert.match(panel,/validResourceBudgetStatus\(snapshot\.transfer_budget_status\)/)
  assert.match(panel,/Runtime status unknown/)
  assert.match(panel,/No zero-use value is inferred/)
})
