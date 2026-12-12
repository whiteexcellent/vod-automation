import test from 'node:test'
import assert from 'node:assert/strict'
import {fullProxyFor,parseProxyResult,proxyRequest} from '../src/proxy-preview.ts'
import type {Asset,Job} from '../src/api.ts'
const asset:Asset={id:'a'.repeat(32),sha256:'b'.repeat(64),name:'original.mp4',bytes:1000,created_at:'2026-12-10T00:00:00Z'}
const proxy:Asset={...asset,id:'c'.repeat(32),sha256:'d'.repeat(64),name:'preview.mp4',bytes:250}
const info={durationSeconds:2,sizeBytes:asset.bytes,format:'mp4',streams:[{type:'video',codec:'h264',averageFrameRate:'60/1'}]}
const result={asset:proxy,source_asset_id:asset.id,source_sha256:asset.sha256,height:360,start_ms:0,end_ms:2000,quality:{input:info,output:{...info,sizeBytes:proxy.bytes},outputSha256:proxy.sha256,reencoded:true,cadenceMode:'passthrough'}}
const job:Job={id:proxy.id,kind:'media_proxy',state:'succeeded',priority:0,attempts:1,progress:100,payload:{},result,cancel_requested:false,created_at:asset.created_at,updated_at:asset.created_at}
test('full proxy uses only same registered source digest and zero-offset duration',()=>{
  assert.equal(fullProxyFor(asset,[job],[asset,proxy])?.asset.id,proxy.id)
  assert.equal(fullProxyFor({...asset,sha256:'e'.repeat(64)},[job],[proxy]),null)
  assert.equal(fullProxyFor(asset,[job],[{...proxy,bytes:251}]),null)
  assert.equal(fullProxyFor(asset,[{...job,result:{...result,start_ms:100,end_ms:2000}}],[proxy]),null)
  assert.equal(fullProxyFor(asset,[{...job,state:'needs_review'}],[proxy]),null)
})
test('invalid output identity and mismatched result bytes rejected',()=>{
  assert.equal(parseProxyResult({...job,id:'e'.repeat(32)}),null)
  assert.equal(parseProxyResult({...job,result:{...result,asset:{...proxy,bytes:999}}}),null)
  assert.equal(parseProxyResult({...job,cancel_requested:true}),null)
})
test('short source proxy preserves original ID; long range remains explicitly bounded',()=>{
  assert.deepEqual(proxyRequest(asset,2000,360),{asset_id:asset.id,height:360,start_ms:0,end_ms:0})
  assert.deepEqual(proxyRequest(asset,3600000,540),{asset_id:asset.id,height:540,start_ms:0,end_ms:60000})
  assert.deepEqual(proxyRequest(asset,3600000,540,{asset_id:asset.id,start_ms:0,end_ms:700000}),{asset_id:asset.id,height:540,start_ms:0,end_ms:600000})
})
test('a reused proxy must bind the original producer identity',()=>{
  const reused={...job,id:'e'.repeat(32),result:{...result,reused:true,reused_from_job_id:proxy.id,profile_version:'h264-aac-v1',requested_start_ms:0,requested_end_ms:0}}
  assert.equal(parseProxyResult(reused)?.asset.id,proxy.id)
  assert.equal(fullProxyFor(asset,[reused],[asset,proxy])?.asset.id,proxy.id)
  assert.equal(parseProxyResult({...reused,result:{...reused.result,reused_from_job_id:'f'.repeat(32)}}),null)
  assert.equal(parseProxyResult({...reused,result:{...reused.result,profile_version:'unknown'}}),null)
})
