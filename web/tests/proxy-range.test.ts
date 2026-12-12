import {test} from 'node:test'
import assert from 'node:assert/strict'
import {rangeRequest,rangePlanMatches,segmentPosition,nextPlayable,rangeCatalogMatches,rangeProducerMatches,rangeMediaURL,rangeDurationValid,rangeJSON,RangeEpoch,RangePlaybackGate,type ProxyRangePlan,type ProxyRangeSegment} from '../src/proxy-range.ts'
import type {Asset,Job} from '../src/api.ts'
import {adminSession} from '../src/admin-session.ts'
const source:Asset={id:'a'.repeat(32),sha256:'b'.repeat(64),bytes:1234,name:'original.mp4',created_at:'2026-12-10T00:00:00Z',role:'source'}
const req=rangeRequest(source,360,60000,180000)!
const ready:ProxyRangeSegment={start_ms:60000,end_ms:120000,state:'ready',producer_job_id:'c'.repeat(32),asset:{...source,id:'c'.repeat(32),sha256:'d'.repeat(64),role:'proxy'},playback_start_ms:0,playback_end_ms:60000}
const missing:ProxyRangeSegment={start_ms:120000,end_ms:180000,state:'missing',job_key:'range:key',payload:{...req,start_ms:120000,end_ms:180000,source_sha256:source.sha256,source_bytes:source.bytes,profile_version:'h264-aac-v1',range_version:'range-v1'}}
const plan:ProxyRangePlan={...req,source_sha256:source.sha256,source_bytes:source.bytes,source_duration_ms:43200000,source_verified:true,profile_version:'h264-aac-v1',range_version:'range-v1',segment_ms:60000,catalog_complete:true,window_complete:false,source_complete:false,covered_ms:60000,segments:[ready,missing]}
const next:ProxyRangeSegment={...ready,start_ms:120000,end_ms:180000,producer_job_id:'e'.repeat(32),asset:{...ready.asset!,id:'e'.repeat(32),sha256:'f'.repeat(64)}}
const complete:ProxyRangePlan={...plan,segments:[ready,next],window_complete:true,covered_ms:120000}
test('long source plans bind source identity, window, ready output and exact missing request',()=>{
 assert(rangePlanMatches(plan,req,source))
 assert(!rangePlanMatches({...plan,source_sha256:'f'.repeat(64)},req,source))
 assert(!rangePlanMatches({...plan,source_complete:true},req,source))
 assert(!rangePlanMatches({...plan,source_verified:false},req,source))
 assert(!rangePlanMatches({...plan,segments:[ready,{...missing,payload:{...missing.payload!,source_bytes:0}}]},req,source))
 assert(rangePlanMatches(complete,req,source))
 assert(!rangePlanMatches({...complete,covered_ms:119999},req,source))
 assert(!rangePlanMatches({...complete,segments:[ready,{...next,asset:ready.asset,producer_job_id:ready.producer_job_id}]},req,source))
 assert.equal(rangeRequest(source,360,0,600001),null)
})
test('proxy playback maps only verified half-open local interval, never crosses a gap',()=>{
 assert.equal(segmentPosition(ready,0),60000)
 assert.equal(segmentPosition(ready,59999),119999)
 assert.equal(segmentPosition(ready,60000),null)
 assert.equal(nextPlayable(plan,ready),null)
 assert.equal(nextPlayable(complete,ready),next)
 assert.equal(nextPlayable({...complete,catalog_complete:false},ready),null)
 assert.equal(nextPlayable({...complete,segments:[{...ready,playback_end_ms:59999},next]},{...ready,playback_end_ms:59999}),null)
 assert.equal(nextPlayable({...complete,segments:[ready,{...next,playback_start_ms:1}]},ready),null)
 for(const state of ['pending','needs_review','missing','deferred'] as const)assert.equal(nextPlayable({...complete,segments:[ready,{...next,state}]},ready),null)
 assert.equal(nextPlayable({...complete,segments:[ready,{...next,start_ms:120001}]},ready),null)
 assert.equal(nextPlayable(complete,{...ready,producer_job_id:'0'.repeat(32)}),null)
})
test('current producer and catalog checks reject a changed/reused/review/evicted proxy',()=>{
 const job:Job={id:ready.producer_job_id!,kind:'media_proxy',state:'succeeded',progress:100,attempts:1,payload:{...req,start_ms:ready.start_ms,end_ms:ready.end_ms,source_sha256:source.sha256,source_bytes:source.bytes,profile_version:plan.profile_version,range_version:plan.range_version},result:{asset:ready.asset,source_asset_id:source.id,source_sha256:source.sha256,height:360,start_ms:ready.start_ms,end_ms:ready.end_ms,requested_start_ms:ready.start_ms,requested_end_ms:ready.end_ms,profile_version:plan.profile_version,quality:{input:{sizeBytes:source.bytes},output:{sizeBytes:ready.asset!.bytes,durationSeconds:60,streams:[{type:'video',codec:'h264',startSeconds:0,durationSeconds:60}]},outputSha256:ready.asset!.sha256}},cancel_requested:false,created_at:source.created_at,updated_at:source.created_at,priority:0}
 assert(rangeCatalogMatches(ready,ready.asset!))
 assert(!rangeCatalogMatches(ready,{...ready.asset!,role:'review'}))
 assert(!rangeCatalogMatches(ready,{...ready.asset!,bytes:ready.asset!.bytes+1}))
 assert(rangeProducerMatches(plan,ready,job))
 assert(!rangeProducerMatches(plan,ready,{...job,state:'needs_review'}))
 assert(!rangeProducerMatches(plan,ready,{...job,cancel_requested:true}))
 assert(!rangeProducerMatches(plan,ready,{...job,result:{...(job.result as object),reused:true}}))
 assert(!rangeProducerMatches(plan,ready,{...job,result:{...(job.result as object),proxy_eviction:{}}}))
 assert(!rangeProducerMatches(plan,ready,{...job,result:{...(job.result as object),requested_end_ms:ready.end_ms-1}}))
 assert(!rangeProducerMatches(plan,{...ready,playback_end_ms:59999},job))
 assert(!rangeProducerMatches(plan,ready,{...job,payload:{...(job.payload as object),range_version:undefined}}))
})
test('native playback URL and JSON requests carry the complete instance and data fence',async t=>{
 const scope={dataId:'d'.repeat(32),instanceId:'a-b-c'}
 const u=new URL(rangeMediaURL(scope,ready.asset!),'http://127.0.0.1')
 assert.equal(u.pathname,`/api/v1/assets/${ready.asset!.id}/content`)
 assert.deepEqual(Object.fromEntries(u.searchParams),{data_id:scope.dataId,instance_id:scope.instanceId,sha256:ready.asset!.sha256,bytes:String(ready.asset!.bytes)})
 assert.throws(()=>rangeMediaURL({...scope,instanceId:''},ready.asset!))
 assert.throws(()=>rangeMediaURL(scope,{...ready.asset!,role:'review'}))
 const epoch=new RangeEpoch(),signal=epoch.reset()
 const mock=t.mock.method(globalThis,'fetch',async (_url,options)=>{
  assert.equal(_url,'/api/v1/assets/'+ready.asset!.id)
  assert.equal(new Headers(options.headers).get('X-VOD-Data-ID'),scope.dataId)
  assert.equal(new Headers(options.headers).get('X-VOD-Instance-ID'),scope.instanceId)
  assert.equal(new Headers(options.headers).has('Authorization'),false)
  assert.equal(options.signal.aborted,false)
  return Response.json(ready.asset)
 })
 // The real transport refuses protected calls before verified health;
 // establish the same legacy PC session that App establishes in production.
 await assert.rejects(rangeJSON('/assets/'+ready.asset!.id,scope,signal),/Verify Core identity first/)
 assert.equal(mock.mock.callCount(),0)
 adminSession.observeHealth('pc',scope)
 assert.deepEqual(await rangeJSON('/assets/'+ready.asset!.id,scope,signal),ready.asset)
 assert.equal(mock.mock.callCount(),1)
 assert(epoch.current(signal))
 const later=epoch.reset()
 assert(signal.aborted);assert(!epoch.current(signal));assert(epoch.current(later))
 epoch.cancel();assert(!epoch.current(later))
})
test('native duration and natural boundary never infer an unverified missing millisecond',()=>{
 assert(rangeDurationValid(ready,60))
 assert(!rangeDurationValid(ready,59.999))
 assert(!rangeDurationValid(ready,Infinity))
 const g=new RangePlaybackGate()
 g.activate(1);g.playing(1,true)
 assert.equal(g.boundary(1,ready,59999,'timeupdate',false,false,false),'none')
 assert.equal(g.boundary(1,ready,59999,'ended',true,false,true),'early_end')
 assert.equal(g.boundary(1,ready,60000,'ended',true,false,true),'none')
 g.activate(2);g.playing(2,true);g.pause(2,true)
 assert.equal(g.boundary(2,ready,60000,'ended',true,false,true),'advance')
 assert.equal(g.boundary(2,ready,60001,'timeupdate',true,false,true),'none')
})
test('pause, manual boundary seek, stale element and replay are fenced',()=>{
 const g=new RangePlaybackGate()
 g.activate(1);g.playing(1,true);g.pause(1,false)
 assert.equal(g.boundary(1,ready,60000,'timeupdate',true,false,false),'stop')
 g.seek(1,true);g.seeked(1,true,false);g.playing(1,true)
 assert.equal(g.boundary(1,ready,60000,'timeupdate',false,false,false),'advance')
 g.activate(2);g.playing(2,true);g.seek(2,false)
 assert.equal(g.boundary(2,ready,60000,'seeking',true,true,false),'stop')
 g.activate(3);g.playing(3,true)
 assert.equal(g.boundary(2,ready,60000,'ended',true,false,true),'none')
 assert.equal(g.boundary(3,ready,60000,'timeupdate',false,false,false),'advance')
})
