import type { Asset, Job, MediaInfo } from './api'

export type ProxyResult={asset:Asset;source_asset_id:string;source_sha256:string;height:360|540;start_ms:number;end_ms:number;reused?:boolean;reused_from_job_id?:string;profile_version?:string;requested_start_ms?:number;requested_end_ms?:number;quality:{input:MediaInfo;output:MediaInfo;outputSha256:string;reencoded:boolean;cadenceMode:string}}
const id=(v:unknown):v is string=>typeof v==='string'&&/^[a-f0-9]{32}$/.test(v)
const sha=(v:unknown):v is string=>typeof v==='string'&&/^[a-f0-9]{64}$/.test(v)
const duration=(v:unknown):v is number=>typeof v==='number'&&Number.isFinite(v)&&v>0
const media=(v:unknown):v is MediaInfo=>!!v&&typeof v==='object'&&duration((v as MediaInfo).durationSeconds)&&Array.isArray((v as MediaInfo).streams)

export function parseProxyResult(job:Job):ProxyResult|null{
  if(job.kind!=='media_proxy'||job.state!=='succeeded'||job.cancel_requested||!job.result||typeof job.result!=='object')return null
  if(Object.hasOwn(job.result,'proxy_eviction'))return null
  const r=job.result as Partial<ProxyResult>,a=r.asset,q=r.quality
  const identity=a&&(r.reused===true?r.profile_version==='h264-aac-v1'&&id(r.reused_from_job_id)&&r.reused_from_job_id===a.id&&a.id!==job.id:a.id===job.id&&!r.reused_from_job_id)
  if(!a||!id(a.id)||!identity||!sha(a.sha256)||!Number.isSafeInteger(a.bytes)||a.bytes<1||a.bytes>256*1048576||
     !id(r.source_asset_id)||r.source_asset_id===a.id||!sha(r.source_sha256)||![360,540].includes(r.height||0)||
     !Number.isSafeInteger(r.start_ms)||!Number.isSafeInteger(r.end_ms)||r.start_ms!<0||r.end_ms!<=r.start_ms!||r.end_ms!-r.start_ms!>600000||
     !q||!media(q.input)||!media(q.output)||q.outputSha256!==a.sha256||q.reencoded!==true||q.output.sizeBytes!==a.bytes)return null
  return r as ProxyResult
}

// Only a full, zero-offset preview may replace the browser's source URL. The
// edit document always retains the original asset identity and timebase.
export function fullProxyFor(source:Asset|undefined,jobs:readonly Job[],assets:readonly Asset[]):ProxyResult|null{
  if(!source)return null
  for(const j of jobs){
    const r=parseProxyResult(j)
    if(!r||r.source_asset_id!==source.id||r.source_sha256!==source.sha256||r.quality.input.sizeBytes!==source.bytes||r.start_ms!==0||
       Math.abs(r.end_ms-r.quality.input.durationSeconds*1000)>1||
       Math.abs(r.quality.output.durationSeconds*1000-r.end_ms)>50)continue
    const catalog=assets.find(a=>a.id===r.asset.id)
    if(catalog&&catalog.sha256===r.asset.sha256&&catalog.bytes===r.asset.bytes)return r
  }
  return null
}

export function proxyRequest(asset:Asset,durationMS:number,height:360|540,clip?:{asset_id:string;start_ms:number;end_ms:number}){
  if(!id(asset.id)||!sha(asset.sha256)||!Number.isSafeInteger(durationMS)||durationMS<100)return null
  if(durationMS<=600000)return {asset_id:asset.id,height,start_ms:0,end_ms:0}
  const start=clip?.asset_id===asset.id?clip.start_ms:0
  const end=Math.min(durationMS,start+600000,clip?.asset_id===asset.id&&clip.end_ms?clip.end_ms:start+60000)
  if(!Number.isSafeInteger(start)||!Number.isSafeInteger(end)||start<0||end>durationMS||end-start<100||end-start>600000)return null
  return {asset_id:asset.id,height,start_ms:start,end_ms:end}
}
