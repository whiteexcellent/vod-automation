import test from 'node:test'
import assert from 'node:assert/strict'
import type { Asset,Job } from '../src/api.ts'
import {
  WAVEFORM_KIND,WAVEFORM_PROFILE,waveformSource,waveformPayload,waveformPayloadMatches,waveformPinMatches,
  validWaveformPayload,validWaveformScope,newWaveformRunKey,validWaveformRunKey,waveformJobMatches,
  parseWaveformResult,verifyWaveformSource,createWaveformJob,getWaveformJob,cancelWaveformJob,
  type WaveformResult,type WaveformStats,type WaveformPayload
} from '../src/audio-waveform.ts'

const source:Asset={id:'a'.repeat(32),sha256:'b'.repeat(64),name:'source.wav',bytes:384044,role:'source',created_at:'fixture'}
const scope={dataId:'c'.repeat(32),instanceId:'current-instance'}
const p=waveformPayload(source,250,750,7)!
const jobID='d'.repeat(32)
const copy=<T>(x:T):T=>structuredClone(x)
const rms=Math.sqrt((1.25**2+1)/2)
const stats=(count:number):WaveformStats[]=>[
  {min:-1.25,max:1,peak:1.25,rms,full_scale_samples:count,overload_samples:Math.floor(count/2)},
  {min:-.25,max:.25,peak:.25,rms:.25,full_scale_samples:0,overload_samples:0}
]
function result(payload:WaveformPayload=p):WaveformResult{
  const lo=payload.start_ms*48,hi=payload.end_ms*48,n=hi-lo
  const bins=Array.from({length:payload.bins},(_,i)=>{
    const start=lo+Math.floor(i*n/payload.bins),end=lo+Math.floor((i+1)*n/payload.bins)
    return {start_sample:start,end_sample:end,channel_stats:stats(end-start)}
  })
  const total=stats(n)
  total[0].overload_samples=bins.reduce((sum,b)=>sum+b.channel_stats[0].overload_samples,0)
  return {version:1,profile:WAVEFORM_PROFILE,decoder_sha256:'e'.repeat(64),asset_id:payload.asset_id,source_sha256:payload.source_sha256,
    source_bytes:payload.source_bytes,start_ms:payload.start_ms,end_ms:payload.end_ms,requested_bins:payload.bins,
    analysis:{status:'ok',sample_rate:48000,channels:2,stream_index:0,start_sample:lo,end_sample:hi,sample_count:n,channel_stats:total,bins}}
}
function job(state:Job['state']='succeeded',payload:WaveformPayload=p):Job{
  return {id:jobID,kind:WAVEFORM_KIND,state,progress:state==='succeeded'?100:0,attempts:state==='queued'?0:1,
    payload,created_at:'fixture',updated_at:'fixture',priority:0,cancel_requested:false,...(state==='succeeded'?{result:result(payload)}:{})}
}
test('only exact original source pins and bounded integer source ranges are admitted',()=>{
  assert(waveformSource(source));assert(validWaveformPayload(p));assert(waveformPinMatches(p,source))
  for(const role of ['proxy','render','preview','review',undefined] as const)assert.equal(waveformPayload({...source,role},0,100,1),null)
  for(const a of [{...source,name:'cover.png'},{...source,sha256:'B'.repeat(64)},{...source,bytes:0},{...source,id:'../escape'}])assert.equal(waveformPayload(a,0,100,1),null)
  for(const r of [[-1,100,1],[0,99,1],[0,60001,1],[0,100,513],[0,100,0],[.5,101,1],[0,Infinity,1],[43_200_000,43_200_100,1]])assert.equal(waveformPayload(source,...r as [number,number,number]),null)
  assert.equal(waveformPayload(source,0,1000,1,999),null)
  assert(waveformPayload(source,43_140_000,43_200_000,512))
  assert(!validWaveformPayload({...p,filter:'anull'}));assert(!validWaveformPayload({...p,start_ms:null}))
  assert(!waveformPayloadMatches({...p,bins:p.bins+1},p))
  assert(!waveformPinMatches(p,{...source,bytes:source.bytes+1}))
})
test('run nonce is explicit, fresh, canonical, and not source-range cache identity',()=>{
  const a=newWaveformRunKey(),b=newWaveformRunKey()
  assert(validWaveformRunKey(a));assert(validWaveformRunKey(b));assert.notEqual(a,b)
  assert(!validWaveformRunKey('waveform-run:'+'A'.repeat(32)));assert(!validWaveformRunKey('a'.repeat(32)))
  assert(validWaveformScope(scope));assert(!validWaveformScope({...scope,instanceId:''}))
  assert(!validWaveformScope({...scope,dataId:'wrong'}))
})
test('exact successful source result verifies bin coverage, stats, and aggregate counts',()=>{
  const j=job()
  assert.deepEqual(parseWaveformResult(j,p,source,jobID),j.result)
  assert.equal((j.result as WaveformResult).analysis.status,'ok')
  const no=job();no.result={...result(),analysis:{status:'no_audio'}}
  assert.equal(parseWaveformResult(no,p,source)?.analysis.status,'no_audio')
  no.result={...result(),analysis:{status:'no_audio',bins:[]}}
  assert.equal(parseWaveformResult(no,p,source),null)
  for(const state of ['queued','running','failed','needs_review','canceled','waiting_space'] as const){
    const x=job(state)
    assert.equal(parseWaveformResult(x,p,source),null)
    x.result=result();assert(!waveformJobMatches(x,p))
  }
  assert.equal(parseWaveformResult({...j,cancel_requested:true},p,source),null)
  assert.equal(parseWaveformResult({...j,attempts:2},p,source),null)
  assert.equal(parseWaveformResult(j,p,{...source,role:'proxy'}),null)
  assert.equal(parseWaveformResult(j,p,source,'f'.repeat(32)),null)
})
test('tampered result identity, gaps, nonfinite and false clipping evidence rejected',()=>{
  const mutations:Array<(j:Job,r:WaveformResult,a:Extract<WaveformResult['analysis'],{status:'ok'}>)=>void>=[
    (_,r)=>{r.profile='other' as typeof WAVEFORM_PROFILE},
    (_,r)=>{r.decoder_sha256='wrong'},
    (_,r)=>{r.source_sha256='f'.repeat(64)},
    (_,r)=>{r.source_bytes++},
    (_,r)=>{r.start_ms++},
    (_,r)=>{r.requested_bins++},
    (j)=>{j.payload={...p,bins:p.bins+1}},
    (_,__,a)=>{a.bins[0].end_sample++},
    (_,__,a)=>{a.bins[1].start_sample--},
    (_,__,a)=>{a.bins.pop()},
    (_,__,a)=>{a.sample_count--},
    (_,__,a)=>{a.channel_stats[0].peak=NaN},
    (_,__,a)=>{a.bins[0].channel_stats[1].rms=Infinity},
    (_,__,a)=>{a.channel_stats[0].overload_samples--},
    (_,__,a)=>{a.bins[0].channel_stats[1].overload_samples=1},
    (_,__,a)=>{a.bins[0].channel_stats[0].rms=2},
    (_,__,a)=>{a.channel_stats[1].rms=.1},
    (_,__,a)=>{a.sample_rate=44100 as 48000},
  ]
  for(const mutate of mutations){
    const j=copy(job()),r=j.result as WaveformResult,a=r.analysis as Extract<WaveformResult['analysis'],{status:'ok'}>
    mutate(j,r,a);assert.equal(parseWaveformResult(j,p,source),null)
  }
})
test('explicit create, read, cancel use both Core fences and one exact run identity',async()=>{
  const calls:Array<{url:string;init?:RequestInit}>=[]
  const queued=job('queued'),done=job(),cancelled={...queued,state:'canceled',cancel_requested:true}
  let replies:unknown[]=[source,queued,done,cancelled]
  const fetcher:typeof fetch=async(input,init)=>{
    calls.push({url:String(input),init})
    const h=new Headers(init?.headers)
    assert.equal(h.get('X-VOD-Data-ID'),scope.dataId)
    assert.equal(h.get('X-VOD-Instance-ID'),scope.instanceId)
    assert.equal(init?.cache,'no-store')
    assert.equal(init?.credentials,'same-origin')
    return Response.json(replies.shift())
  }
  const signal=new AbortController().signal,key=newWaveformRunKey()
  assert.equal((await createWaveformJob(scope,p,key,source,signal,fetcher)).id,jobID)
  assert.deepEqual(JSON.parse(String(calls[1].init?.body)),{kind:WAVEFORM_KIND,idempotency_key:key,payload:p})
  assert.equal(calls[0].url,'/api/v1/assets/'+source.id)
  assert.equal(calls[1].url,'/api/v1/jobs')
  assert.equal((await getWaveformJob(scope,jobID,p,signal,fetcher)).state,'succeeded')
  assert.equal((await cancelWaveformJob(scope,jobID,p,signal,fetcher)).state,'canceled')
  assert.equal(calls[3].init?.method,'POST')
  assert.equal(calls[3].url,'/api/v1/jobs/'+jobID+'/cancel')
  assert.equal(calls.length,4)
  replies=[source,queued]
  await createWaveformJob(scope,p,key,source,signal,fetcher)
  assert.equal(JSON.parse(String(calls[5].init?.body)).idempotency_key,key)
})
test('changed source blocks submission; stale/aborted or mismatched responses never verify',async()=>{
  const signal=new AbortController().signal,key=newWaveformRunKey()
  let n=0
  await assert.rejects(createWaveformJob(scope,p,key,source,signal,async()=>{
    n++;return Response.json({...source,sha256:'f'.repeat(64)})
  }))
  assert.equal(n,1)
  await assert.rejects(getWaveformJob(scope,jobID,p,signal,async()=>Response.json({...job(),id:'f'.repeat(32)})))
  await assert.rejects(cancelWaveformJob(scope,jobID,p,signal,async()=>Response.json(job())))
  await assert.rejects(verifyWaveformSource(scope,source,signal,async()=>new Response('',{status:409})))
  await assert.rejects(getWaveformJob(scope,jobID,p,signal,async()=>new Response('x'.repeat(512*1024+1))))
  const c=new AbortController()
  await assert.rejects(getWaveformJob(scope,jobID,p,c.signal,async()=>{c.abort();return Response.json(job())}))
})
