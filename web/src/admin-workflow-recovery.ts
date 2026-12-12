import type {WorkflowScope} from './api.ts'
import type {WorkflowRequest} from './workflow-form.ts'
import type {DraftStorage} from './project-recovery.ts'
import {validAdminScope} from './admin-session.ts'

// A durable interlock, not a credential store or a saved submission. Keep no
// source URL, title, account data, source ID, or request body on disk.
export const WORKFLOW_REVIEW_KEY='vod-studio:workflow-review:v1'
const HEX32=/^[a-f0-9]{32}$/
const HEX64=/^[a-f0-9]{64}$/
interface Marker {schemaVersion:1;recordId:string;scope:WorkflowScope;channelId:string;channel:string;savedAt:number;fingerprint:string;candidateId?:string;candidateRevision?:number;profileRevision?:number}
export type WorkflowReview=Marker&{token:string}
export type ReviewRead={status:'none'|'unavailable'|'malformed'}|{status:'ok';record:WorkflowReview}
const rev=(n:unknown):n is number=>typeof n==='number'&&Number.isSafeInteger(n)&&n>0
const fields=(o:unknown,required:string[],optional:string[]=[]):o is Record<string,unknown>=>!!o&&typeof o==='object'&&!Array.isArray(o)&&required.every(k=>Object.hasOwn(o,k))&&Object.keys(o).every(k=>required.includes(k)||optional.includes(k))
const hex=(v:unknown,p:RegExp):v is string=>typeof v==='string'&&p.test(v)
export function readWorkflowReview(storage:DraftStorage|null):ReviewRead{
  if(!storage)return {status:'unavailable'}
  try{
    const token=storage.getItem(WORKFLOW_REVIEW_KEY)
    if(token===null)return {status:'none'}
    if(token.length>4096)return {status:'malformed'}
    let v:unknown
    try{v=JSON.parse(token)}catch{return {status:'malformed'}}
    if(!fields(v,['schemaVersion','recordId','scope','channelId','channel','savedAt','fingerprint'],['candidateId','candidateRevision','profileRevision'])||v.schemaVersion!==1||!hex(v.recordId,HEX32)||!fields(v.scope,['dataId','instanceId'])||!validAdminScope(v.scope as unknown as WorkflowScope)||!hex(v.channelId,HEX32)||typeof v.channel!=='string'||!/^[a-z0-9_][a-z0-9_-]{0,24}$/.test(v.channel)||!rev(v.savedAt)||!hex(v.fingerprint,HEX64)||((v.candidateId!==undefined||v.candidateRevision!==undefined)&&(!hex(v.candidateId,HEX64)||!rev(v.candidateRevision)))||(v.profileRevision!==undefined&&!rev(v.profileRevision)))return {status:'malformed'}
    return {status:'ok',record:{...(v as unknown as Marker),token}}
  }catch{return {status:'unavailable'}}
}
export async function workflowFingerprint(scope:WorkflowScope,channelId:string,payload:WorkflowRequest):Promise<string>{
  if(!validAdminScope(scope)||!HEX32.test(channelId))throw new Error('Workflow identity unavailable')
  // WorkflowRequest has only bounded primitive fields. Sorting their keys
  // makes the exact payload independent of property insertion order.
  const entries=Object.entries(payload).sort(([a],[b])=>a<b?-1:a>b?1:0)
  if(entries.some(([,value])=>!['string','number','boolean'].includes(typeof value)))throw new Error('Invalid workflow request')
  const bytes=new TextEncoder().encode(JSON.stringify([scope.dataId,scope.instanceId,channelId,entries]))
  if(bytes.length>16*1024)throw new Error('Workflow request too large')
  return Array.from(new Uint8Array(await crypto.subtle.digest('SHA-256',bytes)),b=>b.toString(16).padStart(2,'0')).join('')
}
export function reviewMatches(record:WorkflowReview,scope:WorkflowScope|undefined,channelId:string|undefined,fingerprint:string,payload:WorkflowRequest):boolean{
  return !!scope&&scope.dataId===record.scope.dataId&&scope.instanceId===record.scope.instanceId&&channelId===record.channelId&&payload.channel===record.channel&&fingerprint===record.fingerprint&&payload.candidate_id===record.candidateId&&payload.candidate_revision===record.candidateRevision&&payload.profile_revision===record.profileRevision
}
// Caller holds the origin-wide review lock across write, POST and receipt.
// The exact readback interlock survives reload, disconnect and process death.
export function beginWorkflowReview(storage:DraftStorage|null,scope:WorkflowScope,channelId:string,payload:WorkflowRequest,fingerprint:string):WorkflowReview|null{
  if(!storage||!validAdminScope(scope)||!HEX32.test(channelId)||!HEX64.test(fingerprint))return null
  const prior=readWorkflowReview(storage)
  if(prior.status==='ok')return reviewMatches(prior.record,scope,channelId,fingerprint,payload)?prior.record:null
  if(prior.status!=='none')return null
  const record:Marker={schemaVersion:1,recordId:crypto.randomUUID().replaceAll('-',''),scope:{...scope},channelId,channel:payload.channel,savedAt:Date.now(),fingerprint,...(payload.candidate_id?{candidateId:payload.candidate_id,candidateRevision:payload.candidate_revision}:{}),...(payload.profile_revision?{profileRevision:payload.profile_revision}:{})}
  try{
    const token=JSON.stringify(record)
    storage.setItem(WORKFLOW_REVIEW_KEY,token)
    const verified=readWorkflowReview(storage)
    return verified.status==='ok'&&verified.record.token===token?verified.record:null
  }catch{return null}
}
export function clearWorkflowReview(storage:DraftStorage|null,record:WorkflowReview):boolean{
  if(!storage)return false
  try{
    if(storage.getItem(WORKFLOW_REVIEW_KEY)!==record.token)return false
    storage.removeItem(WORKFLOW_REVIEW_KEY)
    return storage.getItem(WORKFLOW_REVIEW_KEY)===null
  }catch{return false}
}
export async function withWorkflowReviewLock<T>(action:()=>Promise<T>):Promise<T>{
  if(typeof navigator==='undefined'||!navigator.locks)throw new Error('Durable workflow review lock unavailable')
  return navigator.locks.request(WORKFLOW_REVIEW_KEY,{mode:'exclusive',ifAvailable:true},async lock=>{
    if(!lock)throw new Error('Workflow review is active in another tab')
    return action()
  })
}
