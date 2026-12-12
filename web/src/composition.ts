import type {Asset} from './api.ts'
import {eligibleMediaAssets} from './multitrack.ts'

export type Layer = {kind:'text'|'image';startMS:number;endMS:number;x:number;y:number;width?:number;height?:number;text?:string;color?:string;fontSize?:number;assetId?:string}
export type CompositionClip = {assetId:string;startMS:number;endMS:number}
export const MAX_COMPOSITION_CLIPS=8
export const MAX_COMPOSITION_MS=43200000
export interface CompositionDocument {
 version:1;clips:CompositionClip[];canvas?:{width:number;height:number};
 layers:Layer[];originalVolumePermille:number;
 soundtrack?:{assetId:string;sourceStartMS:number;startMS:number;endMS:number;volumePermille:number};
 fadeInMS:number;fadeOutMS:number
}
export const blankClip=(assetId=''):CompositionClip=>({assetId,startMS:0,endMS:1000})
export const blankComposition=():CompositionDocument=>({version:1,clips:[blankClip()],layers:[],originalVolumePermille:1000,fadeInMS:0,fadeOutMS:0})
export const cloneComposition=(d:CompositionDocument):CompositionDocument=>JSON.parse(JSON.stringify(d))
export type CompositionMediaTarget={kind:'video'|'image';index:number}|{kind:'audio'}
// Share the exact same catalog eligibility rules as the multitrack editor.
// Rebinding changes only the reference, never a timeline/source range or gain.
export function rebindCompositionMedia(d:CompositionDocument,target:CompositionMediaTarget,assetId:string,assets:readonly Asset[]):CompositionDocument|null {
 if(!eligibleMediaAssets(assets,target.kind).some(a=>a.id===assetId))return null
 const next=cloneComposition(d)
 if(target.kind==='audio'){
  if(!next.soundtrack||next.soundtrack.assetId===assetId)return null
  next.soundtrack.assetId=assetId
 }else{
  if(!Number.isSafeInteger(target.index)||target.index<0)return null
  const item=target.kind==='video'?next.clips[target.index]:next.layers[target.index]
  if(!item||target.kind==='image'&&(!('kind' in item)||item.kind!=='image')||item.assetId===assetId)return null
  item.assetId=assetId
 }
 return next
}
// Catalog proof is a client-side identity fence, not a file integrity check.
export function compositionMediaProof(dataId:string,asset:Asset|undefined):string {
 return dataId&&asset?JSON.stringify([dataId,asset.id,asset.sha256,asset.bytes,asset.role??null]):''
}
export function compositionSequenceProof(dataId:string,d:CompositionDocument,assets:readonly Asset[]):string {
 if(!dataId||!d.clips.length)return ''
 const videos=eligibleMediaAssets(assets,'video')
 const pins=d.clips.map(c=>compositionMediaProof(dataId,videos.find(a=>a.id===c.assetId)))
 return pins.every(Boolean)?JSON.stringify([d.clips,pins]):''
}
// Browser events are approximate observations; an early ended event cannot
// silently count a missing tail as played or advance to the next clip.
export function compositionPreviewBoundary(c:CompositionClip,sourceMS:number,ended=false):'continue'|'complete'|'incomplete' {
 if(!Number.isFinite(sourceMS))return ended?'incomplete':'continue'
 if(sourceMS>=c.endMS)return 'complete'
 return ended?'incomplete':'continue'
}
export const compositionDuration=(d:CompositionDocument)=>d.clips.reduce((sum,c)=>sum+c.endMS-c.startMS,0)
export const clipOffset=(d:CompositionDocument,i:number)=>d.clips.slice(0,i).reduce((sum,c)=>sum+c.endMS-c.startMS,0)
export function compositionTimeAt(d:CompositionDocument,i:number,sourceMS:number):number|null {
 const c=d.clips[i]
 return c&&Number.isFinite(sourceMS)&&sourceMS>=c.startMS&&sourceMS<c.endMS?clipOffset(d,i)+sourceMS-c.startMS:null
}
export interface CompositionEdit {document:CompositionDocument;selected:number}
export function captureCompositionEdit(d:CompositionDocument,selected:number):CompositionEdit {
 return {document:cloneComposition(d),selected:Math.min(Math.max(0,selected),d.clips.length-1)}
}
export const compositionSignature=(name:string,document:CompositionDocument)=>JSON.stringify({name:name.trim(),document})
const utf8Length=(s:string)=>new TextEncoder().encode(s).length
export const validCompositionName=(name:string,maxBytes=200)=>!!name.trim()&&utf8Length(name.trim())<=maxBytes
export function compositionCopyName(name:string,suffix:string):string {
 let base=''
 for(const rune of name.trim()){if(utf8Length(base+rune+suffix)>200)break;base+=rune}
 return base.trimEnd()+suffix
}
// An acknowledgement describes the submitted snapshot, not edits made while
// the request was running. A renamed local draft must remain dirty.
export function acknowledgeCompositionSave(currentName:string,submittedName:string,storedName:string,document:CompositionDocument) {
 return {name:currentName===submittedName?storedName:currentName,saved:compositionSignature(storedName,document)}
}
export function shouldAutosaveComposition(s:{projectID:string;dirty:boolean;valid:boolean;available:boolean;busy:boolean;conflict:boolean;failed:boolean}) {
 return !!s.projectID&&s.dirty&&s.valid&&s.available&&!s.busy&&!s.conflict&&!s.failed
}
export type CompositionMediaMetadata = {width:number;height:number;durationMS:number}
// Browser metadata is only a preflight hint. Unreadable/unknown sources are
// still checked by the authoritative FFprobe/FFmpeg render path.
export function compositionMetadataIssues(d:CompositionDocument,known:Record<string,CompositionMediaMetadata>) {
 const issues:('source-duration'|'source-canvas'|'decoder-area')[]=[]
 if(d.clips.some(c=>{const m=known[c.assetId];return m&&m.durationMS>0&&c.endMS>m.durationMS+1}))issues.push('source-duration')
 const first=known[d.clips[0]?.assetId]
 if(!d.canvas&&first?.width>0&&first?.height>0&&!validComposition(d,first))issues.push('source-canvas')
 const area=d.clips.reduce((sum,c)=>{const m=known[c.assetId];return sum+(m?.width>0&&m?.height>0?m.width*m.height:0)},0)
 if(area>4*3840*2160)issues.push('decoder-area')
 return issues
}
export function splitCompositionClip(d:CompositionDocument,i:number,at:number):boolean {
 const c=d.clips[i]
 if(!c||d.clips.length>=MAX_COMPOSITION_CLIPS||!Number.isSafeInteger(at)||at-c.startMS<100||c.endMS-at<100)return false
 d.clips.splice(i,1,{...c,endMS:at},{...c,startMS:at});return true
}
export function moveCompositionClip(d:CompositionDocument,i:number,delta:number):boolean {
 const to=i+delta
 if(!Number.isInteger(i)||!Number.isInteger(to)||i<0||i>=d.clips.length||to<0||to>=d.clips.length||to===i)return false
 const [c]=d.clips.splice(i,1);d.clips.splice(to,0,c);return true
}
export const isCompositionProject=(raw:unknown):boolean=>!!raw&&typeof raw==='object'&&(raw as {kind?:unknown}).kind==='composition-v1'
export function readComposition(raw:unknown):CompositionDocument {
 if(!isCompositionProject(raw)) throw new Error('Not a composition project')
 const stored=(raw as {document:Partial<CompositionDocument>&{clip?:CompositionClip}}).document
 if(!stored||typeof stored!=='object'||stored.version!==1||(Object.hasOwn(stored,'clip')&&Object.hasOwn(stored,'clips'))||(Object.hasOwn(stored,'clips')&&!Array.isArray(stored.clips)))throw new Error('Invalid composition document')
 const {clip,...fields}=stored
 const d={...fields,clips:stored.clips??(clip?[clip]:[]),layers:stored.layers??[],originalVolumePermille:stored.originalVolumePermille??1000,fadeInMS:stored.fadeInMS??0,fadeOutMS:stored.fadeOutMS??0} as CompositionDocument
 if(d.canvas===null)delete d.canvas
 if(d.soundtrack===null)delete d.soundtrack
 if(!validComposition(d))throw new Error('Invalid composition document')
 return cloneComposition(d)
}
export function validComposition(d:CompositionDocument,sourceCanvas?:{width:number;height:number}):boolean {
 const id=(s:unknown)=>typeof s==='string'&&/^[a-f0-9]{32}$/.test(s)
 const integer=(n:unknown,min:number,max:number)=>typeof n==='number'&&Number.isSafeInteger(n)&&n>=min&&n<=max
 const fields=(value:unknown,allowed:string[])=>!!value&&typeof value==='object'&&!Array.isArray(value)&&Object.keys(value).every(k=>allowed.includes(k))
 if(!fields(d,['version','clips','canvas','layers','originalVolumePermille','soundtrack','fadeInMS','fadeOutMS'])||d.version!==1||!Array.isArray(d.clips)||d.clips.length<1||d.clips.length>MAX_COMPOSITION_CLIPS||!d.clips.every(c=>fields(c,['assetId','startMS','endMS'])&&id(c.assetId)&&integer(c.startMS,0,MAX_COMPOSITION_MS)&&integer(c.endMS,c.startMS+100,MAX_COMPOSITION_MS))||!Array.isArray(d.layers))return false
 const duration=compositionDuration(d)
 const range=(s:number,e:number)=>integer(s,0,duration-1)&&integer(e,s+1,duration)
 if(!integer(duration,100,MAX_COMPOSITION_MS)||!integer(d.originalVolumePermille,0,1000)||!integer(d.fadeInMS,0,duration)||!integer(d.fadeOutMS,0,duration-d.fadeInMS)||d.layers.length>8)return false
 const w=d.canvas?.width??sourceCanvas?.width??3840,h=d.canvas?.height??sourceCanvas?.height??3840
 if(d.canvas!==undefined&&(!fields(d.canvas,['width','height'])||!integer(d.canvas.width,64,3840)||!integer(d.canvas.height,64,3840)||w%2!==0||h%2!==0||w*h>3840*2160))return false
 let imageArea=0
 for(const l of d.layers){
  if(!fields(l,['kind','startMS','endMS','x','y','width','height','text','color','fontSize','assetId'])||!range(l.startMS,l.endMS)||!integer(l.x,0,w-1)||!integer(l.y,0,h-1))return false
  if(l.kind==='text'){if(typeof l.text!=='string'||!l.text.trim()||Array.from(l.text).length>512||new TextEncoder().encode(l.text).length>2048||l.text.split('\n').length>3||/[\u0000-\u0009\u000b-\u001f\u007f-\u009f\u2028-\u202e\u2066-\u2069]/u.test(l.text)||l.width||l.height||l.assetId||!/^#[a-f0-9]{6}$/i.test(l.color??'')||!integer(l.fontSize,8,Math.min(256,h-l.y)))return false}
  else if(l.kind==='image'){if(!id(l.assetId)||l.text||l.color||l.fontSize||!integer(l.width,2,w-l.x)||!integer(l.height,2,h-l.y))return false;imageArea+=(l.width??0)*(l.height??0);if(imageArea>2*3840*2160)return false}
  else return false
 }
 const a=d.soundtrack
 if(a!==undefined&&(!fields(a,['assetId','sourceStartMS','startMS','endMS','volumePermille'])||!id(a.assetId)||!range(a.startMS,a.endMS)||!integer(a.sourceStartMS,0,MAX_COMPOSITION_MS-(a.endMS-a.startMS))||!integer(a.volumePermille,0,1000-d.originalVolumePermille)))return false
 return true
}
