import type { MediaInfo, Stream, ExportResult, Job, MediaExportFailureResult, MediaExportNonSuccessState, QualityStatus } from './api.ts'
import { isHardwareEncoder } from './api.ts'

export function mainStreams(m:MediaInfo):{video?:Stream;audio?:Stream}{
  return {video:m.streams.find(s=>s.type==='video'&&!s.attachedPicture),audio:m.streams.find(s=>s.type==='audio')}
}
const finite=(n:unknown):n is number=>typeof n==='number'&&Number.isFinite(n)
export function measuredOffsets(m:MediaInfo):{start:number;end?:number}|null{
  const {video:v,audio:a}=mainStreams(m)
  if(!v||!a||!finite(v.startSeconds)||!finite(a.startSeconds))return null
  const start=a.startSeconds-v.startSeconds
  return finite(v.durationSeconds)&&v.durationSeconds>0&&finite(a.durationSeconds)&&a.durationSeconds>0?{start,end:start+a.durationSeconds-v.durationSeconds}:{start}
}
export function qualitySources(q?:ExportResult['quality']):Array<{id?:string;kind?:string;info:MediaInfo}>{
  const list=q?.inputs??(q?.input?[q.input]:[])
  if(!Array.isArray(list))return []
  return list.slice(0,256).flatMap(x=>{
    if(!x||typeof x!=='object')return []
    const wrapped='info' in x?{id:x.assetId,kind:x.kind,info:x.info}:{info:x}
    return wrapped.info&&Array.isArray(wrapped.info.streams)&&finite(wrapped.info.durationSeconds)?[wrapped]:[]
  })
}
export function encodingDecision(kind:string,q?:ExportResult['quality']):'copy'|'cpu-composition'|'encoded'|'unknown'{
  if(!q||typeof q.reencoded!=='boolean')return 'unknown'
  if(!q.reencoded)return 'copy'
  return ['multitrack_export','multitrack_preview','composition_export','multitrack_range','multitrack_full_export'].includes(kind)?'cpu-composition':'encoded'
}

// Missing evidence is explicitly unknown; it must never be rendered as a pass.
export function qualityGateStatus(q?:ExportResult['quality']):NonNullable<ExportResult['quality']['quality']>['status']{
  return q?.quality?.status ?? 'unknown'
}
export function qualityGateChecks(q?:ExportResult['quality']):NonNullable<ExportResult['quality']['quality']>['checks']{
  return q?.quality?.checks ?? []
}
export function encoderEvidence(q?:ExportResult['quality']):{requested:string;used:string;probe:ExportResult['quality']['hardwareProbe'];fallbackReason:string}{
  return {requested:q?.requestedEncoder??'',used:q?.usedEncoder??'',probe:q?.hardwareProbe,fallbackReason:q?.fallbackReason??''}
}

// media_export and chat_overlay share Core's exportMedia handler. Only a
// terminal non-success receipt may use the asset-less, zero-metadata shape.
export function mediaExportAttemptKind(kind:string):boolean {
  return kind==='media_export'||kind==='chat_overlay'
}
export function mediaExportNonSuccess(job:Pick<Job,'kind'|'state'>):boolean {
  const states:MediaExportNonSuccessState[]=['failed','canceled','waiting_space','needs_review']
  return mediaExportAttemptKind(job.kind)&&states.some(s=>s===job.state)
}
const object=(v:unknown):v is Record<string,unknown>=>!!v&&typeof v==='object'&&!Array.isArray(v)
const boundedText=(v:unknown):v is string=>typeof v==='string'&&new TextEncoder().encode(v).length<=240&&!/[\x00-\x1f\x7f\\]/.test(v)&&!v.startsWith('/')&&!v.includes('://')
const optionalText=(v:unknown)=>v===undefined||boundedText(v)
const statuses:QualityStatus[]=['preserved','transformed','regression','unknown']
const onlyKeys=(v:Record<string,unknown>,keys:readonly string[])=>Object.keys(v).every(k=>keys.includes(k))

export function parseMediaExportFailure(job:Pick<Job,'kind'|'state'|'result'>):MediaExportFailureResult|null {
  const r=job.result
  if(!mediaExportNonSuccess(job)||!object(r)||!onlyKeys(r,['quality','sources']))return null
  const q=r.quality
  if(!object(q)||!onlyKeys(q,['mode','reason','audioMode','reencoded','threads','expectedDurationSeconds','inputs','output','requestedEncoder','usedEncoder','encoderParameters','hardwareProbe','fallbackReason','quality'])||
    typeof q.mode!=='string'||!['','auto','copy','encode'].includes(q.mode)||!boundedText(q.reason)||typeof q.reencoded!=='boolean'||!Array.isArray(q.inputs)||q.inputs.length!==0||
    !optionalText(q.requestedEncoder)||!optionalText(q.usedEncoder)||!optionalText(q.fallbackReason))return null
  const out=q.output,g=q.quality
  if(!object(out)||!onlyKeys(out,['path','format','durationSeconds','sizeBytes','streams'])||out.path!==''||out.format!==''||out.durationSeconds!==0||out.sizeBytes!==0||!Array.isArray(out.streams)||out.streams.length!==0)return null
  if(!object(g)||!onlyKeys(g,['status','blocking','metadataOnly','packetPtsVerified','checks'])||
    (g.status!=='unknown'&&g.status!=='regression')||g.blocking!==true||typeof g.metadataOnly!=='boolean'||typeof g.packetPtsVerified!=='boolean'||
    (g.metadataOnly&&g.packetPtsVerified)||!Array.isArray(g.checks)||g.checks.length<1||g.checks.length>258)return null
  for(const c of g.checks){
    if(!object(c)||!onlyKeys(c,['field','status','expected','actual','detail','blocking'])||!boundedText(c.field)||!statuses.includes(c.status as QualityStatus)||
      !optionalText(c.expected)||!optionalText(c.actual)||!optionalText(c.detail)||(c.blocking!==undefined&&typeof c.blocking!=='boolean'))return null
  }
  const completion=g.checks.at(-1)
  if(completion.field!=='evidence.exportCompletion'||completion.status!=='unknown'||completion.blocking!==true)return null
  if(q.audioMode!==undefined&&(typeof q.audioMode!=='string'||!['auto','copy','encode'].includes(q.audioMode)))return null
  if(q.threads!==undefined&&(typeof q.threads!=='number'||!Number.isInteger(q.threads)||q.threads<0||q.threads>8))return null
  if(q.expectedDurationSeconds!==undefined&&(!finite(q.expectedDurationSeconds)||q.expectedDurationSeconds<0))return null
  if(q.encoderParameters!==undefined&&(!Array.isArray(q.encoderParameters)||q.encoderParameters.length>32||!q.encoderParameters.every(boundedText)))return null
  if(q.hardwareProbe!==undefined){
    const p=q.hardwareProbe
    if(!object(p)||!onlyKeys(p,['encoder','state','reason'])||typeof p.state!=='string'||!['unknown','unavailable','sample_verified'].includes(p.state)||!boundedText(p.reason)||(p.encoder!==undefined&&!isHardwareEncoder(p.encoder)))return null
  }
  if(r.sources!==undefined&&(!Array.isArray(r.sources)||r.sources.length>32||!r.sources.every(p=>object(p)&&onlyKeys(p,['asset_id','sha256','bytes'])&&typeof p.asset_id==='string'&&/^[a-f0-9]{32}$/.test(p.asset_id)&&typeof p.sha256==='string'&&/^[a-f0-9]{64}$/.test(p.sha256)&&typeof p.bytes==='number'&&Number.isSafeInteger(p.bytes)&&p.bytes>0)))return null
  return r as unknown as MediaExportFailureResult
}

export function qualityEvidenceScope(q?:ExportResult['quality']):'metadata'|'bounded'|'unknown'{
  return q?.quality?.metadataOnly===true?'metadata':q?.quality?.metadataOnly===false?'bounded':'unknown'
}
export function packetEvidenceVerified(q?:ExportResult['quality']):boolean{
  return q?.quality?.metadataOnly===false&&q.quality.packetPtsVerified===true&&q.mode==='copy'
}
