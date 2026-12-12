import {test} from 'node:test'
import assert from 'node:assert/strict'
import type {ResourcePlan,ResourceBudgetStatus,ResourceRuntimeSnapshot} from '../src/api.ts'
import {resourceScope,ResourceScopeFence,validResourcePlan,validResourceBudgetStatus,resourceDraft,draftSettings,resourcePatch,sameResourceSettings,resourceObservation,acceptsResourceSave,observeResourceSnapshot} from '../src/resource-settings.ts'

const id='a'.repeat(32), other='b'.repeat(32)
const plan:ResourcePlan={data_id:id,revision:3,profile:'custom',download_bytes_per_second:65537,upload_bytes_per_second:131072,
  threads:4,concurrent_jobs:2,process_priority:'idle',proxy_height:480,
  custom:{threads:4,concurrent_jobs:2,process_priority:'idle',proxy_height:480},
  transfer:{daily_bytes:1234,monthly_bytes:9999999,time_zone:'Europe/Istanbul',window_enabled:true,start_minute:1380,end_minute:60,block_metered:true,live_bytes_per_second:65536}}
test('versioned snapshot and draft preserve all fields and exact fractional units',()=>{
  assert(validResourcePlan(plan,id))
  assert.equal(resourcePatch(plan,resourceDraft(plan)),null)
  assert(sameResourceSettings(draftSettings(resourceDraft(plan)),plan))
  const defaults={...plan,custom:undefined,transfer:undefined,threads:2,concurrent_jobs:1,process_priority:'normal' as const,proxy_height:0 as const}
  delete defaults.custom;delete defaults.transfer
  assert(validResourcePlan(defaults,id))
  assert.equal(resourcePatch(defaults,resourceDraft(defaults)),null)
  for(const broken of [{...plan,revision:undefined},{...plan,revision:2**53},{...plan,revision:-1},{...plan,data_id:other},{...plan,custom:null},{...plan,transfer:{window_enabled:null}},{...plan,custom:{threads:9}},{...plan,transfer:{future:true}}]){
    assert(!validResourcePlan(broken,id))
  }
  for(const broken of [{...plan,threads:5},{...plan,concurrent_jobs:1},{...plan,process_priority:'normal'},{...plan,proxy_height:720}])assert(!validResourcePlan(broken,id))
  assert(validResourcePlan({...plan,threads:1},id)) // actual host may clamp
})
test('modern patch sends only edited leaves, preserves omitted policy and explicit clears',()=>{
  const draft=resourceDraft(plan)
  draft.profile='eco'
  assert.deepEqual(resourcePatch(plan,draft),{expected_revision:3,profile:'eco'})
  draft.custom.threads=0;draft.custom.process_priority=''
  draft.transfer.dailyMiB=0;draft.transfer.block_metered=false;draft.transfer.time_zone=''
  draft.uploadKiB=0
  assert.deepEqual(resourcePatch(plan,draft),{expected_revision:3,profile:'eco',upload_bytes_per_second:0,
    custom:{threads:0,process_priority:''},transfer:{daily_bytes:0,time_zone:'',block_metered:false}})
  assert.equal(draftSettings(draft)?.transfer.monthly_bytes,9999999)
})
test('invalid edits do not create requests or coerce blank inputs to zero',()=>{
  for(const edit of [
    (d:ReturnType<typeof resourceDraft>)=>{d.downloadKiB=undefined},
    (d:ReturnType<typeof resourceDraft>)=>{d.uploadKiB=63},
    (d:ReturnType<typeof resourceDraft>)=>{d.downloadKiB=64.0001},
    (d:ReturnType<typeof resourceDraft>)=>{d.custom.threads=9},
    (d:ReturnType<typeof resourceDraft>)=>{d.transfer.dailyMiB=2**30+1},
    (d:ReturnType<typeof resourceDraft>)=>{d.transfer.monthlyMiB=-1},
    (d:ReturnType<typeof resourceDraft>)=>{d.transfer.end_minute=1380},
    (d:ReturnType<typeof resourceDraft>)=>{d.transfer.start_minute=1440},
    (d:ReturnType<typeof resourceDraft>)=>{d.transfer.time_zone='Local'},
  ]){
    const draft=resourceDraft(plan);edit(draft)
    assert.equal(resourcePatch(plan,draft),undefined)
  }
})
test('stale or inconsistent observations and late saves are rejected across revisions and identity',()=>{
  const scope=resourceScope(id,'instance-a'), changed=resourceScope(id,'instance-b')
  assert(scope&&scope!==changed&&scope!==resourceScope(other,'instance-a'))
  assert.equal(resourceScope(id,undefined),'')
  assert.equal(resourceObservation(plan,{...plan,revision:2}),'stale')
  assert.equal(resourceObservation(plan,{...plan,revision:4}),'new')
  assert.equal(resourceObservation(plan,{...plan,profile:'eco'}),'conflict')
  assert.equal(resourceObservation(plan,{...plan,threads:2}),'conflict')
  assert.equal(resourceObservation(plan,{...plan}),'same')
  const draft=resourceDraft(plan);draft.profile='eco'
  const submitted=draftSettings(draft)!
  const saved={...plan,...submitted,revision:4,threads:1,concurrent_jobs:1,process_priority:'normal',proxy_height:0}
  assert(acceptsResourceSave(scope,scope,plan,submitted,saved,plan))
  assert(!acceptsResourceSave(scope,changed,plan,submitted,saved,plan))
  assert(!acceptsResourceSave(scope,resourceScope(other,'instance-a'),plan,submitted,saved,plan))
  assert(!acceptsResourceSave(scope,scope,plan,submitted,{...saved,data_id:other},plan))
  assert(!acceptsResourceSave(scope,scope,plan,submitted,{...saved,revision:3},plan))
  assert(!acceptsResourceSave(scope,scope,plan,submitted,{...saved,profile:'performance'},plan))
  assert(!acceptsResourceSave(scope,scope,plan,submitted,saved,{...saved,revision:5}))
  assert(!acceptsResourceSave(scope,scope,plan,submitted,saved,{...saved,profile:'performance'}))
})
test('in-flight request generation rejects a scope or connection ABA',()=>{
  const fence=new ResourceScopeFence()
  const a=resourceScope(id,'instance-a'),b=resourceScope(other,'instance-b')
  const ticket=fence.observe(a,true)
  assert.equal(fence.observe(a,true),ticket)
  fence.observe(b,true)
  assert.notEqual(fence.observe(a,true),ticket)
  const next=fence.observe(a,true)
  fence.observe(a,false)
  assert.notEqual(fence.observe(a,true),next)
})

test('revision floor survives malformed or conflicting health polls and a later stale response',()=>{
  const key=resourceScope(id,'instance-a')
  let view=observeResourceSnapshot({scope:'',current:false},key,plan,id)
  assert.equal(view.current,true)
  assert.equal(view.floor?.revision,3)
  const stale={...plan,revision:2}
  assert.equal(observeResourceSnapshot(view,key,stale,id).floor?.revision,3)
  view=observeResourceSnapshot(view,key,{...plan,revision:undefined},id)
  assert.equal(view.current,false)
  assert.equal(view.floor?.revision,3)
  view=observeResourceSnapshot(view,key,stale,id)
  assert.equal(view.current,false)
  assert.equal(view.floor?.revision,3)
  view=observeResourceSnapshot(view,key,plan,id)
  assert.equal(view.current,true)
  view=observeResourceSnapshot(view,'',undefined,undefined)
  assert.equal(view.current,false)
  assert.equal(view.floor?.revision,3)
  assert.equal(observeResourceSnapshot(view,key,stale,id).current,false)
  view=observeResourceSnapshot(view,key,plan,id)
  assert.equal(view.current,true)
  view=observeResourceSnapshot(view,key,{...plan,threads:2},id)
  assert.equal(view.current,false)
  assert.equal(view.floor?.threads,4)
  assert.equal(observeResourceSnapshot(view,key,stale,id).current,false)
  assert.equal(observeResourceSnapshot(view,key,plan,id).current,false)
  assert.equal(view.conflictingRevision,true)
  const newer={...plan,revision:4}
  view=observeResourceSnapshot(view,key,newer,id)
  assert.equal(view.current,true)
  assert.equal(view.floor?.revision,4)
  const restored=resourceScope(other,'instance-b')
  view=observeResourceSnapshot(view,restored,{...plan,data_id:other,revision:0},other)
  assert.equal(view.current,true)
  assert.equal(view.floor?.revision,0)
})

test('runtime payload accounting validates completeness and separates mutable usage from settings revision',()=>{
  const period={complete:false,measured_download_bytes:10,measured_upload_bytes:20,boundary_download_bytes:3,boundary_upload_bytes:4,reserved_download_bytes:5,reserved_upload_bytes:6,charge_bytes:48}
  const status:ResourceBudgetStatus={state:'local_payload_accounting',scope:'local_media_payload',runtime_opt_in:true,schema_present:true,continuity_unverified:false,
    coverage_start:'2026-12-01T00:00:00Z',rows:12,download_policy_allows:true,upload_policy_allows:false,
    period_keys:{zone:'Europe/Istanbul',day:'2026-12-11',month:'2026-12'},daily:{...period,complete:true},monthly:{...period}}
  assert(validResourceBudgetStatus(status))
  assert.equal(status.daily?.complete,true)
  assert.equal(status.monthly?.complete,false)
  assert.equal(status.monthly?.charge_bytes,48,'incomplete periods may still report recorded measured, boundary and reserved bytes')
  for(const broken of [
    {...status,state:'global_meter'},
    {...status,scope:'global_network'},
    {...status,rows:-1},
    {...status,coverage_start:'2026-02-30T00:00:00Z'},
    {...status,period_keys:{...status.period_keys,day:'2026-02-30'}},
    {...status,daily:{...period,charge_bytes:47}},
    {...status,daily:{...period,reserved_upload_bytes:Number.MAX_SAFE_INTEGER}},
    {...status,monthly:{...period,complete:'false'}},
    {...status,download_policy_allows:1},
    {...status,reason:'x'.repeat(513)},
    {...status,extra:true},
    {...status,state:'local_payload_accounting',coverage_start:undefined},
    {...status,state:'legacy_unmetered',runtime_opt_in:true},
  ])assert(!validResourceBudgetStatus(broken))
  assert(!validResourceBudgetStatus(undefined))
  const first={...plan,transfer_budget_status:status} as ResourceRuntimeSnapshot
  const changed={...status,daily:{...status.daily!,measured_download_bytes:100,charge_bytes:138}}
  const next={...plan,transfer_budget_status:changed} as ResourceRuntimeSnapshot
  assert.equal(resourceObservation(first,next),'same','runtime usage changes without a settings revision must not become a settings conflict')
  assert.equal(resourceObservation(first,{...next,revision:4}),'new')
  assert.equal(resourceObservation(first,{...next,profile:'eco'}),'conflict')
  const legacy:ResourceBudgetStatus={state:'legacy_unmetered',scope:'local_media_payload',runtime_opt_in:false,schema_present:false,continuity_unverified:false,rows:0,download_policy_allows:true,upload_policy_allows:true}
  assert(validResourceBudgetStatus(legacy))
  assert(!validResourceBudgetStatus({...legacy,period_keys:{zone:'UTC',day:'2026-12-11',month:'2026-12'},daily:period,monthly:period}))
  assert(validResourceBudgetStatus({...status,state:'blocked',continuity_unverified:true,daily:{...status.daily!,complete:false},monthly:{...status.monthly!,complete:false}}))
})
