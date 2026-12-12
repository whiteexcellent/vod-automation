import type { Asset, Job } from './api.ts'
import {adminFetch,adminSession} from './admin-session.ts'
import { defaultChatTemplate, validChatTemplate } from './chat-template.ts'
import type { ChatTemplate } from './chat-template.ts'
import { newID } from './timeline.ts'

export const MT_KIND = 'multitrack-v2'
export const MT_LONG_KIND = 'multitrack-v3'
export type MultitrackKind=typeof MT_KIND|typeof MT_LONG_KIND
export const MT_V3_CAPABILITY='multitrack_v3'
export const MT_FULL_EXPORT='multitrack_full_export'
export const MT_FULL_CHAT='multitrack_full_chat'
export const MT_CHAT_GRAPHICS='multitrack_chat_graphics'
export const MT_GRAPHIC_LIMIT=64
export const MT_LONG_BYTES=512*1024
export const MT_FPS = [24,25,30,50,60] as const
export const MT_KINDS = ['video','image','text','audio'] as const
export const MT_KEYS = ['x','y','scale','rotation','opacity','gain'] as const
export type TrackKind = typeof MT_KINDS[number]
export type KeyProperty = typeof MT_KEYS[number]
export type Keyframe = {timeMS:number;value:number}
export type Layer = {id:string;assetId?:string;text?:string;color?:string;fontSize?:number;width?:number;height?:number;startMS:number;durationMS:number;sourceStartMS?:number;x?:number;y?:number;scale?:number;rotation?:number;opacity?:number;gain?:number;fadeInMS?:number;fadeOutMS?:number;keyframes?:Partial<Record<KeyProperty,Keyframe[]>>}
export type Track = {id:string;kind:TrackKind;layers:Layer[]}
export type MultitrackDocument = {version:2|3;canvas:{width:number;height:number};fps:number;durationMS:number;background?:string;tracks:Track[]}
export type ChatGraphicMapping={kind:'badge'|'emote';metadata_id:string;asset_id:string;sha256:string;width_px:number;height_px:number}
export type ChatGraphicsProfile={version:1;mappings:ChatGraphicMapping[]}
export type MappedChat = {channel:string;mapping:{archive_start:string;archive_end:string;timeline_start_ms:number;timeline_duration_ms:number};template:ChatTemplate&{hide_badges?:boolean;hide_emotes?:boolean};filter?:{username?:string;text?:string};graphics?:ChatGraphicsProfile}
export type MultitrackProject = {kind:MultitrackKind;document:MultitrackDocument;chat?:MappedChat}
export type RenderRange={range_start_ms:number;range_end_ms:number}
export type RenderPayload = {document:MultitrackDocument;name:string;chat?:MappedChat}&Partial<RenderRange>
export type SourcePin = {asset_id:string;sha256:string;bytes:number}
export type FullExportPayload = {document:MultitrackDocument;name:string;project_id:string;project_revision:number;source_pins:SourcePin[];chat?:MappedChat}
export type SavedMultitrackSnapshot = {name:string;document:MultitrackProject}
export const mtLimits=(version:2|3)=>version===3?{duration:43200000,tracks:16,layers:256}:{duration:600000,tracks:8,layers:12}
export const clone = <T>(v:T):T => JSON.parse(JSON.stringify(v))
const obj = (v:unknown):v is Record<string,unknown> => !!v&&typeof v==='object'&&!Array.isArray(v)
const fields = (v:unknown,required:string[],optional:string[]=[]) => obj(v)&&required.every(k=>Object.hasOwn(v,k))&&Object.keys(v).every(k=>required.includes(k)||optional.includes(k))
const int = (v:unknown,lo:number,hi:number) => typeof v==='number'&&Number.isSafeInteger(v)&&v>=lo&&v<=hi
const num = (v:unknown,lo:number,hi:number) => typeof v==='number'&&Number.isFinite(v)&&v>=lo&&v<=hi
const id = (v:unknown):v is string => typeof v==='string'&&/^[A-Za-z0-9_-]{1,64}$/.test(v)
const assetId = (v:unknown):v is string => typeof v==='string'&&/^[a-f0-9]{32}$/.test(v)
const color = (v:unknown) => typeof v==='string'&&/^#[a-f0-9]{6}$/i.test(v)
const bytes = (v:string) => new TextEncoder().encode(v).length
const validString = (v:unknown,max:number):v is string => typeof v==='string'&&Array.from(v).every(r=>r.length!==1||r.charCodeAt(0)<0xd800||r.charCodeAt(0)>0xdfff)&&bytes(v)<=max
const visual = (k:TrackKind) => k!=='audio'
const audible = (k:TrackKind) => k==='video'||k==='audio'
const area=1920*1080
const aligned = (ms:number,fps:number) => ms*fps%1000===0
export const quantum = (fps:number) => {for(let i=1;i<=1000;i++)if(aligned(i,fps))return i;return 1000}
export const snap = (ms:number,fps:number) => Math.round(ms/quantum(fps))*quantum(fps)
export const keyBounds:Record<KeyProperty,[number,number]> = {x:[-4096,4096],y:[-4096,4096],scale:[.25,2],rotation:[-3600,3600],opacity:[0,1],gain:[0,1]}
export const baseValue = (d:MultitrackDocument,l:Layer,k:KeyProperty) => l[k]??({x:d.canvas.width/2,y:d.canvas.height/2,scale:1,rotation:0,opacity:1,gain:1}[k])
function property(l:Layer,k:KeyProperty) {
 const [lo,hi]=keyBounds[k],ks=l.keyframes?.[k]??[]
 return (l[k]===undefined||num(l[k],lo,hi))&&Array.isArray(ks)&&ks.length<=8&&ks.every((v,i)=>fields(v,['timeMS','value'])&&int(v.timeMS,0,l.durationMS)&&num(v.value,lo,hi)&&(!i||v.timeMS>ks[i-1].timeMS))
}
function textOK(s:unknown) {
 return validString(s,2048)&&!!s.trim()&&Array.from(s).length<=512&&s.split('\n').length<=3&& !/[\u0000-\u0009\u000b-\u001f\u007f-\u009f\u2028\u2029\u202a-\u202e\u2066-\u2069]/u.test(s)
}
function even(v:number){return Math.max(2,2*Math.floor(v/2+.5))}
function surface(l:Layer){const scale=Math.max(l.scale??1,...(l.keyframes?.scale??[]).map(k=>k.value)),w=even(l.width!*scale),h=even(l.height!*scale),rot=!!l.rotation||l.keyframes?.rotation?.some(k=>k.value!==0),n=2*Math.ceil(Math.hypot(w,h)/2);return {size:rot?n:Math.max(w,h),area:rot?n*n:w*h}}
function withinBudget(rows:{kind:TrackKind;layer:Layer}[]){
 let visuals=0,inputs=0,surfaces=0
 if(rows.length>12)return false
 for(const {kind,layer} of rows){
  if(kind!=='text'&&++inputs>6)return false
  if(visual(kind)&&(++visuals>8||(surfaces+=surface(layer).area)>8*area))return false
 }
 return true
}
function layerRows(d:MultitrackDocument){return d.tracks.flatMap(t=>t.layers.map(layer=>({kind:t.kind,layer})))}
export function rangeLayers(d:MultitrackDocument,r?:RenderRange){return layerRows(d).filter(({layer:l})=>!r||l.startMS<r.range_end_ms&&l.startMS+l.durationMS>r.range_start_ms)}
export function rangeError(d:MultitrackDocument,r:RenderRange,preview=false){
 const {range_start_ms:a,range_end_ms:b}=r
 if(!int(a,0,d.durationMS-1)||!int(b,a+1,d.durationMS)||!aligned(a,d.fps)||!aligned(b,d.fps))return 'range / frame alignment'
 if(b-a>(preview?30000:600000))return 'range duration limit'
 if(!withinBudget(rangeLayers(d,r)))return 'range graph budget; select a smaller range'
 return ''
}
export function validation(raw:unknown):string {
 if(!fields(raw,['version','canvas','fps','durationMS','tracks'],['background']))return 'document'
 const d=raw as MultitrackDocument
 if((d.version!==2&&d.version!==3)||!MT_FPS.some(f=>f===d.fps)||!fields(d.canvas,['width','height']))return 'version/canvas/fps'
 const long=d.version===3,limits=mtLimits(d.version)
 const {width:w,height:h}=d.canvas
 if(!int(w,64,1920)||!int(h,64,1920)||w%2||h%2||w*h>area)return 'canvas'
 if(!int(d.durationMS,100,limits.duration)||!aligned(d.durationMS,d.fps))return 'duration / frame alignment'
 if(d.background!==undefined&&d.background!==''&&!color(d.background))return 'background'
 if(!Array.isArray(d.tracks)||d.tracks.length<1||d.tracks.length>limits.tracks)return 'track count'
 const tids=new Set<string>(),lids=new Set<string>();let count=0,visuals=0,inputs=0,surfaces=0
 for(const t of d.tracks){
  if(!fields(t,['id','kind','layers'])||!id(t.id)||tids.has(t.id)||!MT_KINDS.includes(t.kind)||!Array.isArray(t.layers)||!t.layers.length)return 'track'
  tids.add(t.id)
  for(const l of t.layers){
   if(!fields(l,['id','startMS','durationMS'],['assetId','text','color','fontSize','width','height','sourceStartMS','fadeInMS','fadeOutMS','x','y','scale','rotation','opacity','gain','keyframes'])||!id(l.id)||lids.has(l.id)||++count>limits.layers)return 'layer count / identity'
   lids.add(l.id)
   if(!int(l.startMS,0,d.durationMS-1)||!int(l.durationMS,100,d.durationMS-l.startMS)||!int(l.fadeInMS??0,0,l.durationMS)||!int(l.fadeOutMS??0,0,l.durationMS-(l.fadeInMS??0)))return 'interval / fades'
   if(!int(l.sourceStartMS??0,0,audible(t.kind)?43200000-l.durationMS:0))return 'source interval'
   if(t.kind==='text'){
    if(l.assetId||!textOK(l.text)||!color(l.color)||!int(l.fontSize,8,256)||l.fontSize!>l.height!)return 'text'
   }else if((++inputs>6&&!long)||!assetId(l.assetId)||l.text||l.color||l.fontSize)return 'asset / input count'
   if(l.keyframes!==undefined&&(!fields(l.keyframes,[],[...MT_KEYS])||Object.entries(l.keyframes).some(([k,v])=>!Array.isArray(v)||(!long&&k==='scale'&&v.length!==0))))return 'unsupported keyframes'
   if(visual(t.kind)){
    if((++visuals>8&&!long)||!aligned(l.startMS,d.fps)||!aligned(l.durationMS,d.fps)||!int(l.width,2,1920)||!int(l.height,2,1920)||l.width!%2||l.height!%2||l.width!*l.height!>area)return 'visual geometry / frame alignment'
    if(!MT_KEYS.filter(k=>k!=='gain').every(k=>property(l,k)))return 'visual transform / keyframes'
    const s=surface(l)
    if(s.size>4096||((surfaces+=s.area)>8*area&&!long))return 'transformed area'
   }else if(l.width||l.height||l.scale!==undefined||MT_KEYS.filter(k=>k!=='gain').some(k=>l[k]!==undefined||l.keyframes?.[k]?.length))return 'audio visual properties'
   if(audible(t.kind)?!property(l,'gain'):l.gain!==undefined||!!l.keyframes?.gain?.length)return 'gain / keyframes'
  }
 }
 if(!visuals)return 'visual layer required'
 if(long){
  const rows=layerRows(d)
  for(const {layer:l} of rows)if(!withinBudget(rows.filter(({layer:a})=>a.startMS<=l.startMS&&l.startMS<a.startMS+a.durationMS)))return 'active layer, input or surface budget'
 }
 return ''
}
export function validMappedChat(c:unknown,d:MultitrackDocument):c is MappedChat {
 if(!fields(c,['channel','mapping','template'],['filter','graphics']))return false
 const v=c as MappedChat,m=v.mapping,f=v.filter
 if(typeof v.channel!=='string'||!/^[a-z0-9_-]{1,25}$/.test(v.channel)||!fields(m,['archive_start','archive_end','timeline_start_ms','timeline_duration_ms'])||!obj(v.template))return false
 const {hide_badges,hide_emotes,...template}=v.template
 if((hide_badges!==undefined&&typeof hide_badges!=='boolean')||(hide_emotes!==undefined&&typeof hide_emotes!=='boolean')||!validChatTemplate(template)||template.canvas_width!==d.canvas.width||template.canvas_height!==d.canvas.height)return false
 if(v.graphics!==undefined&&(d.version!==3||!validChatGraphics(v.graphics,template)))return false
 if(![m.archive_start,m.archive_end].every(s=>typeof s==='string'&&/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,3})?(?:Z|[+-]\d\d:\d\d)$/.test(s)))return false
 const a=Date.parse(m.archive_start),b=Date.parse(m.archive_end),duration=b-a
 return a>=Date.UTC(2000,0,1)&&a<Date.UTC(2101,0,1)&&b<Date.UTC(2102,0,1)&&m.timeline_duration_ms===d.durationMS&&int(m.timeline_start_ms,0,d.durationMS-1)&&int(duration,10,d.durationMS-m.timeline_start_ms)&&Math.ceil(m.timeline_start_ms/10)<Math.floor((m.timeline_start_ms+duration)/10)&&
 (f===undefined||fields(f,[],['username','text'])&&Object.entries(f).every(([k,v])=>validString(v,k==='username'?128:1024)&&!v.includes('\0')))
}
export function validChatGraphics(raw:unknown,template:Pick<ChatTemplate,'width'|'font_size'>):raw is ChatGraphicsProfile{
 if(!obj(raw)||!fields(raw,['version','mappings'])||raw.version!==1||!Array.isArray(raw.mappings)||raw.mappings.length<1||raw.mappings.length>MT_GRAPHIC_LIMIT)return false
 let maxBadge=0,maxEmote=0
 const seen=new Set<string>()
 for(const m of raw.mappings){
  if(!fields(m,['kind','metadata_id','asset_id','sha256','width_px','height_px'])||(m.kind!=='badge'&&m.kind!=='emote')||!id(m.metadata_id)||!assetId(m.asset_id)||typeof m.sha256!=='string'||!/^[a-f0-9]{64}$/.test(m.sha256)||!int(m.width_px,8,48)||!int(m.height_px,8,48))return false
  const key=m.kind+':'+m.metadata_id
  if(seen.has(key))return false
  seen.add(key)
  if(m.kind==='badge')maxBadge=Math.max(maxBadge,m.width_px)
  else maxEmote=Math.max(maxEmote,m.width_px)
 }
 return template.width>=8+template.font_size+(maxBadge?4*maxBadge+9:0)+(maxEmote?8*maxEmote+21:0)
}
// Older catalog snapshots may omit role; preserve their compatibility. A
// reported derivative or unsettled output is never an editable final source.
const finalSourceRole=(a:Asset)=>a.role===undefined||a.role==='source'||a.role==='render'
export const graphicAsset=(a:Asset)=>finalSourceRole(a)&&assetId(a.id)&&/\.(png|jpe?g)$/i.test(a.name)&&int(a.bytes,1,2*1024**2)&&/^[a-f0-9]{64}$/.test(a.sha256)
export function graphicAssets(assets:readonly Asset[]){
 const counts=new Map<string,number>()
 for(const a of assets)counts.set(a.id,(counts.get(a.id)??0)+1)
 return assets.filter(a=>counts.get(a.id)===1&&graphicAsset(a))
}
export function missingGraphics(profile:ChatGraphicsProfile|undefined,assets:readonly Asset[]){
 if(!profile)return []
 const catalog=new Map(graphicAssets(assets).map(a=>[a.id,a]))
 return profile.mappings.filter(m=>catalog.get(m.asset_id)?.sha256!==m.sha256)
}
export function readMultitrack(raw:unknown):MultitrackProject {
 if(!fields(raw,['kind','document'],['chat']))throw new Error('Invalid multitrack project')
 const p=raw as MultitrackProject
 if(projectValidation(p))throw new Error('Invalid multitrack project')
 return clone(p)
}
export function projectValidation(p:MultitrackProject):string {
 if(!isMultitrack(p))return 'project kind'
 const problem=validation(p.document)
 if(problem)return problem
 if(p.kind!==(p.document.version===3?MT_LONG_KIND:MT_KIND))return 'project version'
 if(p.chat!==undefined&&!validMappedChat(p.chat,p.document))return 'chat mapping'
 if(bytes(JSON.stringify(p))>(p.kind===MT_LONG_KIND?1024*1024:64*1024)||p.kind===MT_LONG_KIND&&bytes(JSON.stringify(p.document))>MT_LONG_BYTES)return 'project size'
 return ''
}
export function isMultitrack(raw:unknown){return obj(raw)&&(raw.kind===MT_KIND||raw.kind===MT_LONG_KIND)}
export function upgradeMultitrack(p:MultitrackProject):MultitrackProject {
 const checked=readMultitrack(p)
 if(checked.kind!==MT_KIND)throw new Error('Only version 2 projects can be upgraded')
 return readMultitrack({...checked,kind:MT_LONG_KIND,document:{...checked.document,version:3}})
}
// A bounded time viewport with at most four rendered layer rows per track.
// Keep the underlying document and stacking order intact; page only the view.
export const MT_VIEW_ROWS=4
export function viewportLayers(track:Track,startMS:number,endMS:number,page:number){
 const size=MT_VIEW_ROWS
 const matches=track.layers.filter(l=>l.startMS<endMS&&l.startMS+l.durationMS>startMS)
 const pages=Math.max(1,Math.ceil(matches.length/size)),index=Math.max(0,Math.min(pages-1,Number.isSafeInteger(page)?page:0))
 return {layers:matches.slice(index*size,(index+1)*size),index,pages,total:matches.length}
}
// Reveal a layer even when its timeline interval or row is outside the viewport.
export function revealLayer(d:MultitrackDocument,layerId:string,span:number){
 const track=d.tracks.find(t=>t.layers.some(l=>l.id===layerId)),layer=track?.layers.find(l=>l.id===layerId)
 if(!track||!layer||!Number.isFinite(span)||span<=0)return null
 const length=d.version===3?Math.min(d.durationMS,Math.max(1,Math.round(span))):d.durationMS
 const start=d.version===3?Math.max(0,Math.min(d.durationMS-length,Math.floor(layer.startMS/quantum(d.fps))*quantum(d.fps))):0
 const visible=track.layers.filter(l=>l.startMS<start+length&&l.startMS+l.durationMS>start)
 const index=visible.findIndex(l=>l.id===layerId)
 if(index<0)return null
 return {trackId:track.id,startMS:start,page:d.version===3?Math.floor(index/MT_VIEW_ROWS):0,playheadMS:layer.startMS}
}
export function blankMultitrack():MultitrackProject {
 const document:MultitrackDocument={version:2,canvas:{width:1280,height:720},fps:30,durationMS:5000,background:'#101018',tracks:[]}
 document.tracks.push({id:newID(),kind:'text',layers:[newLayer(document,'text')]})
 return {kind:MT_KIND,document}
}
export function newLayer(d:MultitrackDocument,kind:TrackKind,asset?:string):Layer {
 const durationMS=Math.min(d.durationMS,snap(2000,d.fps)),l:Layer={id:newID(),startMS:0,durationMS}
 if(kind==='text'){l.text='Title';l.color='#ffffff';l.fontSize=48}
 else l.assetId=asset??''
 if(visual(kind)){l.width=kind==='text'?Math.min(d.canvas.width,640):d.canvas.width;l.height=kind==='text'?Math.min(d.canvas.height,160):d.canvas.height}
 return l
}
export const assetMatches=(a:Asset,kind:TrackKind)=>finalSourceRole(a)&&({video:/\.(mp4|mkv|mov|webm|ts)$/i,audio:/\.(mp3|m4a|wav)$/i,image:/\.(png|jpe?g)$/i,text:/$a/}[kind]).test(a.name)&&(kind!=='image'||a.bytes<=16*1048576)
export function eligibleMediaAssets(assets:readonly Asset[],kind:TrackKind):Asset[]{
 const counts=new Map<string,number>()
 for(const a of assets)counts.set(a.id,(counts.get(a.id)??0)+1)
 return assets.filter(a=>counts.get(a.id)===1&&assetId(a.id)&&assetMatches(a,kind)&&int(a.bytes,1,Number.MAX_SAFE_INTEGER)&&/^[a-f0-9]{64}$/.test(a.sha256))
}
export type MediaIssue={trackId:string;layerId:string;assetId:string;reason:'missing'|'ambiguous'|'incompatible'|'fingerprint'}
export function mediaIssues(d:MultitrackDocument,assets:readonly Asset[],range?:RenderRange,requireFingerprint=false):MediaIssue[]{
 const catalog=new Map<string,Asset|null>()
 for(const a of assets)catalog.set(a.id,catalog.has(a.id)?null:a)
 const issues:MediaIssue[]=[]
 for(const t of d.tracks)for(const l of t.layers){
  if(t.kind==='text'||range&&(l.startMS>=range.range_end_ms||l.startMS+l.durationMS<=range.range_start_ms))continue
  const id=l.assetId??'',a=catalog.get(id)
  const reason=a===undefined?'missing':a===null?'ambiguous':!assetMatches(a,t.kind)?'incompatible':requireFingerprint&&(!/^[a-f0-9]{64}$/.test(a.sha256)||!int(a.bytes,1,Number.MAX_SAFE_INTEGER))?'fingerprint':null
  if(reason)issues.push({trackId:t.id,layerId:l.id,assetId:id,reason})
 }
 return issues
}
export function missingLayers(d:MultitrackDocument,assets:readonly Asset[],range?:RenderRange){return mediaIssues(d,assets,range).map(x=>x.layerId)}
export function valueAt(base:number,keys:readonly Keyframe[],ms:number):number {
 const points=keys[0]?.timeMS===0?keys:[{timeMS:0,value:base},...keys]
 for(let i=1;i<points.length;i++){const a=points[i-1],b=points[i];if(ms<b.timeMS)return a.value+(b.value-a.value)*Math.max(0,Math.min(1,(ms-a.timeMS)/(b.timeMS-a.timeMS)))}
 return points[points.length-1].value
}
export function evaluate(d:MultitrackDocument,timeMS:number) {
 if(!Number.isFinite(timeMS)||timeMS<0||timeMS>=d.durationMS)return []
 return d.tracks.flatMap(t=>t.layers.flatMap(l=>{
  const localTimeMS=timeMS-l.startMS
  if(localTimeMS<0||localTimeMS>=l.durationMS)return []
  const get=(k:KeyProperty)=>valueAt(baseValue(d,l,k),l.keyframes?.[k]??[],localTimeMS)
  const fade=Math.max(0,Math.min(1,l.fadeInMS?localTimeMS/l.fadeInMS:1,l.fadeOutMS?(l.durationMS-localTimeMS)/l.fadeOutMS:1))
  return [{trackId:t.id,layerId:l.id,kind:t.kind,assetId:l.assetId,localTimeMS,sourceTimeMS:audible(t.kind)?(l.sourceStartMS??0)+localTimeMS:0,x:visual(t.kind)?get('x'):0,y:visual(t.kind)?get('y'):0,rotation:visual(t.kind)?get('rotation'):0,scale:visual(t.kind)?get('scale'):0,opacity:visual(t.kind)?get('opacity')*fade:0,gain:audible(t.kind)?get('gain')*fade:0,layer:l}]
 }))
}
// Preserve the original piecewise-linear curve on a subinterval. If the
// ending edge intersects a ramp, keep its interpolated endpoint. The new
// base is the exact value at the beginning of the retained interval.
function sliceLayer(d:MultitrackDocument,kind:TrackKind,l:Layer,from:number,to:number):Layer|null {
 if(from<0||to>l.durationMS||to-from<100||from>=to)return null
 const fadeIn=l.fadeInMS??0,fadeOut=l.fadeOutMS??0,plateauEnd=l.durationMS-fadeOut
 // V3 can retain an entire original ramp or remove it at its exact end.
 // A cut inside a ramp may require multiplying two linear curves, which
 // this model cannot in general represent; reject it rather than approximate.
 if(d.version===2&&(fadeIn||fadeOut))return null
 const safeEdge=(ms:number)=>ms===0||ms===l.durationMS||ms>=fadeIn&&ms<=plateauEnd
 if(!safeEdge(from)||!safeEdge(to))return null
 const out=clone(l)
 out.startMS+=from;out.durationMS=to-from
 if(out.fadeInMS!==undefined)out.fadeInMS=from===0?fadeIn:0
 if(out.fadeOutMS!==undefined)out.fadeOutMS=to===l.durationMS?fadeOut:0
 if(audible(kind))out.sourceStartMS=(l.sourceStartMS??0)+from
 for(const k of MT_KEYS){
  const keys=l.keyframes?.[k]??[]
  if(!keys.length)continue
  const base=baseValue(d,l,k)
  const kept=keys.filter(v=>v.timeMS>from&&v.timeMS<=to).map(v=>({...v,timeMS:v.timeMS-from}))
  if(keys.some(v=>v.timeMS>to)&&!keys.some(v=>v.timeMS===to))kept.push({timeMS:to-from,value:valueAt(base,keys,to)})
  out[k]=valueAt(base,keys,from)
  out.keyframes![k]=kept
 }
 return out
}
export function splitLayer(d:MultitrackDocument,trackId:string,layerId:string,timeMS:number):MultitrackDocument|null {
 if(!Number.isFinite(timeMS))return null
 const next=clone(d),t=next.tracks.find(t=>t.id===trackId),i=t?.layers.findIndex(l=>l.id===layerId)??-1
 if(!t||i<0)return null
 const l=t.layers[i],cut=(visual(t.kind)?snap(timeMS,d.fps):Math.round(timeMS))-l.startMS
 const left=sliceLayer(d,t.kind,l,0,cut),right=sliceLayer(d,t.kind,l,cut,l.durationMS)
 if(!left||!right)return null
 right.id=newID();t.layers.splice(i,1,left,right)
 return validation(next)?null:next
}
// Trim inward on the same frame grid, preserving source time and curves.
export function trimLayer(d:MultitrackDocument,trackId:string,layerId:string,startMS:number,endMS:number):MultitrackDocument|null {
 if(!Number.isFinite(startMS)||!Number.isFinite(endMS))return null
 const next=clone(d),t=next.tracks.find(t=>t.id===trackId),i=t?.layers.findIndex(l=>l.id===layerId)??-1
 if(!t||i<0)return null
 const l=t.layers[i],align=(ms:number)=>visual(t.kind)?snap(ms,d.fps):Math.round(ms)
 const from=align(startMS)-l.startMS,to=align(endMS)-l.startMS
 if(from===0&&to===l.durationMS)return next
 const trimmed=sliceLayer(d,t.kind,l,from,to)
 if(!trimmed)return null
 t.layers[i]=trimmed
 return validation(next)?null:next
}
// Drop/reorder is a bounded, immutable edit. A clip's source offset and local
// animation remain unchanged, and impossible positions are rejected.
export function moveLayerTo(d:MultitrackDocument,trackId:string,layerId:string,startMS:number,targetId=trackId):MultitrackDocument|null {
 if(!Number.isFinite(startMS))return null
 const next=clone(d),tr=next.tracks.find(t=>t.id===trackId),target=next.tracks.find(t=>t.id===targetId),l=tr?.layers.find(l=>l.id===layerId)
 if(!tr||!l||!target||tr.kind!==target.kind)return null
 l.startMS=tr.kind==='audio'?Math.round(startMS):snap(startMS,d.fps)
 if(target!==tr){tr.layers=tr.layers.filter(x=>x.id!==layerId);target.layers.push(l);next.tracks=next.tracks.filter(x=>x.layers.length)}
 return validation(next)?null:next
}
export function reorderTrack(d:MultitrackDocument,sourceId:string,targetId:string):MultitrackDocument|null {
 const from=d.tracks.findIndex(t=>t.id===sourceId),to=d.tracks.findIndex(t=>t.id===targetId)
 if(from<0||to<0)return null
 const next=clone(d),[track]=next.tracks.splice(from,1);next.tracks.splice(to,0,track)
 return validation(next)?null:next
}

// All editor-only state lives outside the persisted strict V2/V3 schema.
// Selection is ordered in timeline stack order and ignores absent IDs.
export function layerSelection(d:MultitrackDocument,ids:readonly string[]):string[]{
 const wanted=new Set(ids)
 return d.tracks.flatMap(t=>t.layers.filter(l=>wanted.has(l.id)).map(l=>l.id))
}
function selectedRows(d:MultitrackDocument,ids:readonly string[]){
 const wanted=new Set(ids)
 return d.tracks.flatMap(t=>t.layers.filter(l=>wanted.has(l.id)).map(layer=>({track:t,layer})))
}
// A lock protects the exact clip and its track/stack relationship to surviving
// clips. Adding or removing unrelated clips is allowed. Global canvas and chat
// settings are independent. Locks are session only, including during undo/redo.
export function respectsLayerLocks(before:MultitrackDocument,after:MultitrackDocument,locked:readonly string[]):boolean{
 if(!locked.length)return true
 const old=before.tracks.flatMap(t=>t.layers.map(l=>({track:t.id,layer:l})))
 const next=after.tracks.flatMap(t=>t.layers.map(l=>({track:t.id,layer:l})))
 const positions=new Map(next.map((row,i)=>[row.layer.id,{...row,i}]))
 for(const lock of locked){
  const i=old.findIndex(row=>row.layer.id===lock)
  if(i<0)continue
  const previous=old[i],current=positions.get(lock)
  if(!current||current.track!==previous.track||stable(current.layer)!==stable(previous.layer))return false
  for(let j=0;j<old.length;j++){
   const other=positions.get(old[j].layer.id)
   if(other&&j!==i&&(j<i)!==(other.i<current.i))return false
  }
 }
 return true
}
// Translate the selection by one common delta. Mixed audio/video groups use
// the visual frame grid and preserve the original audio millisecond offset.
// Optional edge snapping never substitutes an off-grid visual start.
export function selectionDelta(d:MultitrackDocument,ids:readonly string[],targetStartMS:number,snapEdges=false):number|null{
 const rows=selectedRows(d,ids)
 if(!ids.length||new Set(ids).size!==ids.length||rows.length!==ids.length||!Number.isFinite(targetStartMS))return null
 const start=Math.min(...rows.map(r=>r.layer.startMS)),end=Math.max(...rows.map(r=>r.layer.startMS+r.layer.durationMS))
 const grid=rows.some(r=>visual(r.track.kind))?quantum(d.fps):1
 const desired=targetStartMS-start
 const rounded=Math.round(desired/grid)*grid
 const fits=(delta:number)=>Number.isSafeInteger(delta)&&start+delta>=0&&end+delta<=d.durationMS
 if(!fits(rounded))return null
 if(!snapEdges)return rounded
 const wanted=new Set(ids),edges=[0,d.durationMS,...d.tracks.flatMap(t=>t.layers.filter(l=>!wanted.has(l.id)).flatMap(l=>[l.startMS,l.startMS+l.durationMS]))]
 // A deterministic nearest boundary within 250 ms; tie goes to the earlier
 // resulting anchor. Search only group outer edges, not arbitrary keyframes.
 let best=rounded,distance=Infinity
 for(const edge of edges)for(const own of [start,end]){
  const delta=edge-own,dist=Math.abs(delta-desired)
  if(delta%grid===0&&fits(delta)&&dist<=250&&(dist<distance||dist===distance&&delta<best)){best=delta;distance=dist}
 }
 return best
}
export function translateSelection(p:MultitrackProject,ids:readonly string[],targetStartMS:number,locked:readonly string[]=[],snapEdges=false):MultitrackProject|null{
 const delta=selectionDelta(p.document,ids,targetStartMS,snapEdges)
 if(delta===null||ids.some(id=>locked.includes(id)))return null
 const next=clone(p)
 for(const {layer} of selectedRows(next.document,ids))layer.startMS+=delta
 return projectValidation(next)||!respectsLayerLocks(p.document,next.document,locked)?null:next
}
export function duplicateSelection(p:MultitrackProject,ids:readonly string[],targetStartMS:number,locked:readonly string[]=[],snapEdges=false,makeId:()=>string=newID):{project:MultitrackProject;ids:string[]}|null{
 const delta=selectionDelta(p.document,ids,targetStartMS,snapEdges)
 if(delta===null||ids.some(id=>locked.includes(id)))return null
 const next=clone(p),wanted=new Set(ids),created:string[]=[],used=new Set(next.document.tracks.flatMap(t=>t.layers.map(l=>l.id)))
 for(const track of next.document.tracks){
  const layers:Layer[]=[]
  for(const layer of track.layers){
   layers.push(layer)
   if(!wanted.has(layer.id))continue
   const copy=clone(layer),id=makeId()
   if(used.has(id))return null
   used.add(id);copy.id=id;copy.startMS+=delta;layers.push(copy);created.push(id)
  }
  track.layers=layers
 }
 return projectValidation(next)||!respectsLayerLocks(p.document,next.document,locked)?null:{project:next,ids:created}
}
export function removeSelection(p:MultitrackProject,ids:readonly string[],locked:readonly string[]=[]):MultitrackProject|null{
 if(!ids.length||layerSelection(p.document,ids).length!==ids.length||ids.some(id=>locked.includes(id)))return null
 const next=clone(p),wanted=new Set(ids)
 for(const track of next.document.tracks)track.layers=track.layers.filter(l=>!wanted.has(l.id))
 next.document.tracks=next.document.tracks.filter(t=>t.layers.length)
 return projectValidation(next)||!respectsLayerLocks(p.document,next.document,locked)?null:next
}
export function rebindLayer(p:MultitrackProject,layerId:string,assetId:string,assets:readonly Asset[],locked:readonly string[]=[]):MultitrackProject|null{
 const row=selectedRows(p.document,[layerId])[0]
 if(!row||row.track.kind==='text'||locked.includes(layerId)||!eligibleMediaAssets(assets,row.track.kind).some(a=>a.id===assetId))return null
 const next=clone(p)
 selectedRows(next.document,[layerId])[0].layer.assetId=assetId
 return projectValidation(next)||!respectsLayerLocks(p.document,next.document,locked)?null:next
}
export function stable(v:unknown):string {
 if(v===null||typeof v==='string'||typeof v==='boolean'||typeof v==='number'&&Number.isFinite(v))return JSON.stringify(v)
 if(Array.isArray(v))return '['+v.map(stable).join(',')+']'
 if(obj(v))return '{'+Object.keys(v).filter(k=>v[k]!==undefined).sort().map(k=>JSON.stringify(k)+':'+stable(v[k])).join(',')+'}'
 throw new Error('Invalid snapshot')
}
export function renderPayload(p:MultitrackProject,name:string,range?:RenderRange):RenderPayload{return {document:clone(p.document),name:name.trim(),...(p.chat?{chat:clone(p.chat)}:{}),...(range?{range_start_ms:range.range_start_ms,range_end_ms:range.range_end_ms}:{})}}
// A full export pins every referenced asset, including those outside the
// selected viewport/range. Duplicate catalog identities are ambiguous.
export function fullSourcePins(d:MultitrackDocument,assets:readonly Asset[],graphics?:ChatGraphicsProfile):SourcePin[]|null {
 const byId=new Map<string,Asset|null>()
 for(const a of assets)byId.set(a.id,byId.has(a.id)?null:a)
 const pins=new Map<string,SourcePin>()
 for(const {kind,layer} of rangeLayers(d)){
  if(kind==='text')continue
  const id=layer.assetId
  if(!assetId(id))return null
  const a=byId.get(id)
  if(!a||!assetMatches(a,kind)||!/^[a-f0-9]{64}$/.test(a.sha256)||!int(a.bytes,1,Number.MAX_SAFE_INTEGER))return null
  pins.set(id,{asset_id:id,sha256:a.sha256,bytes:a.bytes})
 }
 if(graphics){
  for(const m of graphics.mappings){
   const a=byId.get(m.asset_id)
   if(!a||!graphicAsset(a)||a.sha256!==m.sha256)return null
   pins.set(a.id,{asset_id:a.id,sha256:a.sha256,bytes:a.bytes})
  }
 }
 if(pins.size>320)return null
 return [...pins.values()].sort((a,b)=>a.asset_id<b.asset_id?-1:a.asset_id>b.asset_id?1:0)
}
// Local interchange only. The origin revision is provenance, never authority
// to overwrite a server project. No paths, credentials or media bytes.
export const MT_PORTABLE_BYTES=1024*1024
export type PortableMultitrack={format:'vod-multitrack-project';version:1;origin:{project_id:string;revision:number};snapshot:SavedMultitrackSnapshot;source_pins:SourcePin[]}
export function readPortableMultitrack(raw:unknown):PortableMultitrack{
 if(!fields(raw,['format','version','origin','snapshot','source_pins']))throw new Error('Invalid portable project')
 const p=raw as PortableMultitrack
 if(p.format!=='vod-multitrack-project'||p.version!==1||!fields(p.origin,['project_id','revision'])||!assetId(p.origin.project_id)||!int(p.origin.revision,1,Number.MAX_SAFE_INTEGER)||!fields(p.snapshot,['name','document'])||!validString(p.snapshot.name,180)||!p.snapshot.name.trim()||p.snapshot.name!==p.snapshot.name.trim()||/[\\/\u0000-\u001f\u007f]/u.test(p.snapshot.name))throw new Error('Invalid portable revision or name')
 const project=readMultitrack(p.snapshot.document)
 const refs=new Set(rangeLayers(project.document).flatMap(({layer})=>layer.assetId?[layer.assetId]:[]))
 for(const m of project.chat?.graphics?.mappings??[])refs.add(m.asset_id)
 if(!Array.isArray(p.source_pins)||p.source_pins.length!==refs.size||refs.size>320)throw new Error('Incomplete source pins')
 for(const pin of p.source_pins){
  if(!fields(pin,['asset_id','sha256','bytes'])||!refs.delete(pin.asset_id)||typeof pin.sha256!=='string'||!/^[a-f0-9]{64}$/.test(pin.sha256)||!int(pin.bytes,1,Number.MAX_SAFE_INTEGER))throw new Error('Invalid source pin')
  if(project.chat?.graphics?.mappings.some(m=>m.asset_id===pin.asset_id&&m.sha256!==pin.sha256))throw new Error('Graphic fingerprint mismatch')
 }
 if(bytes(stable(p))>MT_PORTABLE_BYTES)throw new Error('Portable project too large')
 return clone(p)
}
export function portableMultitrack(saved:SavedMultitrackSnapshot,projectId:string,revision:number,assets:readonly Asset[]):PortableMultitrack{
 const source_pins=fullSourcePins(saved.document.document,assets,saved.document.chat?.graphics)
 if(!source_pins)throw new Error('Source fingerprints unavailable')
 return readPortableMultitrack({format:'vod-multitrack-project',version:1,origin:{project_id:projectId,revision},snapshot:saved,source_pins})
}
// Rebind atomically to unique compatible catalog fingerprints. A reused ID
// with different bytes is never trusted. Ambiguity requires catalog review.
export function importPortableMultitrack(raw:unknown,assets:readonly Asset[]):SavedMultitrackSnapshot{
 const p=readPortableMultitrack(raw),next=clone(p.snapshot),mapping=new Map<string,string>()
 for(const pin of p.source_pins){
  const kinds=rangeLayers(next.document.document).filter(r=>r.layer.assetId===pin.asset_id).map(r=>r.kind)
  const graphic=next.document.chat?.graphics?.mappings.some(m=>m.asset_id===pin.asset_id)
  const matches=assets.filter(a=>a.sha256===pin.sha256&&a.bytes===pin.bytes&&assets.filter(b=>b.id===a.id).length===1&&kinds.every(k=>eligibleMediaAssets([a],k).length===1)&&(!graphic||graphicAssets([a]).length===1))
  const exact=matches.find(a=>a.id===pin.asset_id),chosen=exact??(matches.length===1?matches[0]:undefined)
  if(!chosen)throw new Error('Missing or ambiguous source: '+pin.asset_id)
  mapping.set(pin.asset_id,chosen.id)
 }
 for(const {layer} of rangeLayers(next.document.document))if(layer.assetId)layer.assetId=mapping.get(layer.assetId)!
 for(const m of next.document.chat?.graphics?.mappings??[])m.asset_id=mapping.get(m.asset_id)!
 if(projectValidation(next.document)||!fullSourcePins(next.document.document,assets,next.document.chat?.graphics))throw new Error('Invalid rebound project')
 return next
}
export function fullExportPayload(p:MultitrackProject,name:string,projectId:string,revision:number,saved:SavedMultitrackSnapshot|null,assets:readonly Asset[]):FullExportPayload|null {
 if(p.kind!==MT_LONG_KIND||p.document.version!==3||!assetId(projectId)||!int(revision,1,Number.MAX_SAFE_INTEGER)||!saved||projectValidation(p))return null
 const cleanName=name.trim()
 if(!cleanName||bytes(cleanName)>180||/[\\/\u0000-\u001f\u007f]/u.test(cleanName))return null
 if(stable({name:cleanName,document:p})!==stable(saved))return null
 const source_pins=fullSourcePins(p.document,assets,p.chat?.graphics)
 if(source_pins===null)return null
 return {...renderPayload(p,cleanName),project_id:projectId,project_revision:revision,source_pins}
}
export function fullExportJobMatches(job:Job|undefined,payload:FullExportPayload):job is Job {
 if(!job||job.kind!==MT_FULL_EXPORT||!assetId(job.id))return false
 try{return stable(job.payload)===stable(payload)}catch{return false}
}
export type FullRenderCheckpoint={job_id:string;state:Job['state'];initialized:false}|{job_id:string;state:Job['state'];initialized:true;plan_sha256:string;completed_sections:number;section_count:number;through_ms:number;duration_ms:number;staged_bytes:number;final_proof:boolean}
const JOB_STATES=['queued','running','succeeded','failed','canceled','needs_review','waiting_space']
// The endpoint returns only metadata; even final_proof does not prove that
// the final asset was registered or that a staged file still exists.
export function readFullRenderCheckpoint(raw:unknown,job:Job):FullRenderCheckpoint|null{
 if(job.kind!==MT_FULL_EXPORT||!assetId(job.id)||!obj(job.payload)||!obj(job.payload.document)||!obj(raw)||raw.job_id!==job.id||typeof raw.state!=='string'||!JOB_STATES.includes(raw.state))return null
 if(raw.initialized===false)return fields(raw,['job_id','state','initialized'])?raw as FullRenderCheckpoint:null
 if(raw.initialized!==true||!fields(raw,['job_id','state','initialized','plan_sha256','completed_sections','section_count','through_ms','duration_ms','staged_bytes','final_proof']))return null
 const c=raw as Extract<FullRenderCheckpoint,{initialized:true}>
 if(!int(c.duration_ms,1,43200000)||c.duration_ms!==job.payload.document.durationMS||typeof c.plan_sha256!=='string'||!/^[a-f0-9]{64}$/.test(c.plan_sha256)||!int(c.section_count,1,4096)||!int(c.completed_sections,0,c.section_count)||!int(c.through_ms,0,c.duration_ms)||!int(c.staged_bytes,0,128*1024**3)||typeof c.final_proof!=='boolean')return null
 if(c.completed_sections===0?(c.through_ms!==0||c.staged_bytes!==0):(c.through_ms<c.completed_sections||c.staged_bytes<c.completed_sections))return null
 if((c.completed_sections===c.section_count)!==(c.through_ms===c.duration_ms)||c.final_proof&&c.completed_sections!==c.section_count||c.staged_bytes>c.completed_sections*1024**3)return null
 const result=obj(job.result)&&obj(job.result.full_render)?job.result.full_render:null
 if(result&&(result.plan_sha256!==c.plan_sha256||result.section_count!==c.section_count))return null
 return c
}
export async function fetchFullRenderCheckpoint(job:Job,instanceId:string,dataId:string,signal:AbortSignal,fetcher:typeof fetch=adminFetch):Promise<FullRenderCheckpoint>{
 const generation=adminSession.view().generation
 if(!instanceId||!dataId||job.kind!==MT_FULL_EXPORT||!assetId(job.id))throw new Error('Invalid checkpoint identity')
 const r=await fetcher('/api/v1/jobs/'+encodeURIComponent(job.id)+'/render-checkpoint',{headers:{'X-VOD-Instance-ID':instanceId,'X-VOD-Data-ID':dataId},cache:'no-store',credentials:'same-origin',signal:AbortSignal.any([signal,AbortSignal.timeout(15000)])})
 if(!r.ok)throw new Error('HTTP '+r.status)
 const checkpoint=readFullRenderCheckpoint(await r.json(),job)
 signal.throwIfAborted()
 if(fetcher===adminFetch&&adminSession.view().generation!==generation)throw new Error('Admin session changed')
 if(!checkpoint)throw new Error('Checkpoint identity or receipt summary mismatch')
 return checkpoint
}
export function exactSavedMultitrack(p:unknown,projectId:string,revision:number,saved:SavedMultitrackSnapshot|null){
 if(!saved||!obj(p)||p.id!==projectId||p.revision!==revision)return false
 try{return stable({name:p.name,document:readMultitrack(p.document)})===stable(saved)}catch{return false}
}
export async function submitFullRender(payload:FullExportPayload,instanceId:string,dataId:string,fetcher:typeof fetch=adminFetch):Promise<Job>{
 const generation=adminSession.view().generation
 if(!instanceId||!dataId)throw new Error('Invalid Core identity')
 const r=await fetcher('/api/v1/jobs',{method:'POST',headers:{'Content-Type':'application/json','X-VOD-Instance-ID':instanceId,'X-VOD-Data-ID':dataId},body:JSON.stringify({kind:MT_FULL_EXPORT,idempotency_key:'full-render-request',payload}),cache:'no-store',credentials:'same-origin',signal:AbortSignal.timeout(15000)})
 if(!r.ok){const error=await r.json().catch(()=>null);throw new Error('HTTP '+r.status+(obj(error)&&typeof error.error==='string'?': '+error.error:''))}
 const j=await r.json() as Job
 if(fetcher===adminFetch&&adminSession.view().generation!==generation)throw new Error('Admin session changed')
 if(!fullExportJobMatches(j,payload))throw new Error('Full export response does not match the submitted snapshot')
 return j
}
// The preview MP4 is zero-based even when it renders a later timeline
// window. Use its submitted half-open range, never the current viewport.
export function previewWindow(p:RenderPayload):RenderRange|null{
 const start=p.range_start_ms,end=p.range_end_ms,d=p.document
 if((start===undefined)!==(end===undefined))return null
 const r={range_start_ms:start??0,range_end_ms:end??d.durationMS}
 return rangeError(d,r,true)?null:r
}
export function previewTimelinePosition(window:RenderRange,seconds:number):number|null{
 const {range_start_ms:start,range_end_ms:end}=window
 if(!int(start,0,43200000)||!int(end,start+1,43200000)||!Number.isFinite(seconds)||seconds<0)return null
 // An ended video or encoded audio tail must not enter the next clip.
 return start+Math.min(end-start-1,Math.floor(seconds*1000+1e-7))
}
export function previewSeekPosition(window:RenderRange,playheadMS:number,mediaDuration:number):number|null{
 const {range_start_ms:start,range_end_ms:end}=window
 if(!int(start,0,43200000)||!int(end,start+1,43200000)||!int(playheadMS,start,end-1)||!Number.isFinite(mediaDuration)||mediaDuration<=0)return null
 const seconds=(playheadMS-start)/1000
 return seconds<mediaDuration?seconds:null
}
export function previewAsset(job:Job|undefined,p:RenderPayload,assets:readonly Asset[]):Asset|null {
 if(!job||job.kind!=='multitrack_preview'||job.state!=='succeeded'||job.cancel_requested)return null
 try{
  if(stable(job.payload)!==stable(p))return null
  const r=job.result as {preview?:boolean;asset?:Asset;range_start_ms?:number;range_end_ms?:number;quality?:{version?:number;expectedDurationMS?:number;reencoded?:boolean;output?:{sizeBytes?:number}}}
  const a=r?.asset
  const window=previewWindow(p)
  if(!window)return null
  const duration=window.range_end_ms-window.range_start_ms
  if(r?.preview!==true||r.range_start_ms!==p.range_start_ms||r.range_end_ms!==p.range_end_ms||!a||a.id!==job.id||!assetId(a.id)||!/^[a-f0-9]{64}$/.test(a.sha256)||!int(a.bytes,1,64*1048576)||r.quality?.version!==p.document.version||r.quality.expectedDurationMS!==duration||r.quality.reencoded!==true||r.quality.output?.sizeBytes!==a.bytes)return null
  const matches=assets.filter(x=>x.id===a.id)
  const catalog=matches[0]
  // Old catalogs may omit role; a known non-preview role or duplicate ID
  // cannot authorize playback of this job's output.
  return matches.length===1&&catalog.sha256===a.sha256&&catalog.bytes===a.bytes&&(catalog.role===undefined||catalog.role==='preview')?catalog:null
 }catch{return null}
}
export function defaultMappedChat(d:MultitrackDocument,channel:string,start:string,offset:number,duration:number):MappedChat {
 if(!/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,3})?(?:Z|[+-]\d\d:\d\d)$/.test(start)||!int(duration,10,d.durationMS))throw new Error('Invalid archive timestamp or duration')
 const a=new Date(start),b=new Date(a.getTime()+duration)
 return {channel,mapping:{archive_start:a.toISOString(),archive_end:b.toISOString(),timeline_start_ms:offset,timeline_duration_ms:d.durationMS},template:defaultChatTemplate(d.canvas.width,d.canvas.height),filter:{}}
}
