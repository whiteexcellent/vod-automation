import type {ResourceSettings, ResourcePlan, ResourcePatch, ResourceCustom, ResourceTransfer, ResourceBudgetPeriodStatus, ResourceBudgetStatus} from './api.ts'

type CompleteSettings = Omit<ResourceSettings,'custom'|'transfer'> & {custom: Required<ResourceCustom>; transfer: Required<ResourceTransfer>}
type Numeric = number | undefined
export interface ResourceDraft {
  profile: ResourceSettings['profile']
  downloadKiB: Numeric
  uploadKiB: Numeric
  custom: {threads:Numeric; concurrent_jobs:Numeric; process_priority:Required<ResourceCustom>['process_priority']; proxy_height:Required<ResourceCustom>['proxy_height']}
  transfer: {dailyMiB:Numeric; monthlyMiB:Numeric; time_zone:string; window_enabled:boolean; start_minute:Numeric; end_minute:Numeric; block_metered:boolean; liveKiB:Numeric}
}
const profiles = ['eco','balanced','performance','custom']
const priorities = ['','normal','below_normal','idle']
const heights = [0,360,480,720,1080]
const int = (x:unknown,min:number,max:number): x is number => typeof x==='number' && Number.isSafeInteger(x) && x>=min && x<=max
const rate = (x:unknown): x is number => x===0 || int(x,65536,1073741824)
const zone = (x:unknown): x is string => typeof x==='string' && new TextEncoder().encode(x).length<=128 && x!=='Local'
const isObject = (x:unknown): x is Record<string,unknown> => !!x && typeof x==='object' && !Array.isArray(x)
const keys = (x:Record<string,unknown>,allowed:string[]) => Object.keys(x).every(k=>allowed.includes(k))
const value = <T>(o:Record<string,unknown>, k:string, fallback:T):unknown => k in o ? o[k] : fallback
const safeCount=(x:unknown):x is number=>typeof x==='number'&&Number.isSafeInteger(x)&&x>=0
function utcInstant(x:unknown):x is string {
  if(typeof x!=='string'||!/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z$/.test(x))return false
  const ms=Date.parse(x)
  return Number.isFinite(ms)&&new Date(ms).toISOString().slice(0,19)===x.slice(0,19)
}
const defaultSettings:CompleteSettings = {
  profile:'balanced',download_bytes_per_second:0,upload_bytes_per_second:0,
  custom:{threads:0,concurrent_jobs:0,process_priority:'',proxy_height:0},
  transfer:{daily_bytes:0,monthly_bytes:0,time_zone:'',window_enabled:false,start_minute:0,end_minute:0,block_metered:false,live_bytes_per_second:0}
}

// Validate server evidence before enabling a modern save. Missing optional
// fields mean defaults, never null or a silently coerced malformed value.
export function completeResourceSettings(x:unknown):CompleteSettings|null {
  if(!isObject(x)||!profiles.includes(x.profile as string)||!rate(x.download_bytes_per_second)||!rate(x.upload_bytes_per_second))return null
  const c='custom' in x?x.custom:{}, t='transfer' in x?x.transfer:{}
  if(!isObject(c)||!isObject(t)||!keys(c,Object.keys(defaultSettings.custom))||!keys(t,Object.keys(defaultSettings.transfer)))return null
  const threads=value(c,'threads',0), concurrent=value(c,'concurrent_jobs',0), priority=value(c,'process_priority',''), height=value(c,'proxy_height',0)
  const daily=value(t,'daily_bytes',0), monthly=value(t,'monthly_bytes',0), tz=value(t,'time_zone',''), window=value(t,'window_enabled',false), start=value(t,'start_minute',0), end=value(t,'end_minute',0), metered=value(t,'block_metered',false), live=value(t,'live_bytes_per_second',0)
  if(!int(threads,0,8)||!int(concurrent,0,8)||!priorities.includes(priority as string)||!heights.includes(height as number)||
     !int(daily,0,2**50)||!int(monthly,0,2**50)||!zone(tz)||typeof window!=='boolean'||!int(start,0,1439)||!int(end,0,1439)||(window&&start===end)||typeof metered!=='boolean'||!rate(live))return null
  return {profile:x.profile as ResourceSettings['profile'],download_bytes_per_second:x.download_bytes_per_second,upload_bytes_per_second:x.upload_bytes_per_second,
    custom:{threads,concurrent_jobs:concurrent,process_priority:priority as Required<ResourceCustom>['process_priority'],proxy_height:height as Required<ResourceCustom>['proxy_height']},
    transfer:{daily_bytes:daily,monthly_bytes:monthly,time_zone:tz,window_enabled:window,start_minute:start,end_minute:end,block_metered:metered,live_bytes_per_second:live}}
}
export function resourceScope(dataId?:string,instanceId?:string):string {
  return typeof dataId==='string'&&/^[a-f0-9]{32}$/.test(dataId)&&typeof instanceId==='string'&&instanceId.length>0&&instanceId.length<=128&&!instanceId.includes(',')?JSON.stringify([dataId,instanceId]):''
}
// A disconnect or identity change invalidates an in-flight request even if
// the original identity later returns before that request settles.
export class ResourceScopeFence {
  private scope = ''
  private allowed = false
  private generation = 0
  observe(scope:string,allowed:boolean):number {
    if(scope!==this.scope||allowed!==this.allowed){
      this.scope=scope;this.allowed=allowed;this.generation++
    }
    return this.generation
  }
}
export function validResourcePlan(p:unknown,dataId?:string):p is ResourcePlan {
  if(!isObject(p)||typeof dataId!=='string'||!/^[a-f0-9]{32}$/.test(dataId)||p.data_id!==dataId||!int(p.revision,0,Number.MAX_SAFE_INTEGER))return false
  const s=completeResourceSettings(p)
  if(!s)return false
  // The server's thread plan may be clamped by the host CPU count. All
  // remaining derived values must exactly match the requested profile.
  const custom=s.profile==='custom'
  const threads=s.profile==='eco'?1:s.profile==='performance'?8:custom?s.custom.threads||2:2
  return int(p.threads,1,threads)&&p.concurrent_jobs===(custom?s.custom.concurrent_jobs||1:1)&&
    p.process_priority===(custom?s.custom.process_priority||'normal':'normal')&&p.proxy_height===(custom?s.custom.proxy_height:0)
}
function validBudgetPeriod(x:unknown):x is ResourceBudgetPeriodStatus {
  if(!isObject(x)||!keys(x,['complete','measured_download_bytes','measured_upload_bytes','boundary_download_bytes','boundary_upload_bytes','reserved_download_bytes','reserved_upload_bytes','charge_bytes'])||typeof x.complete!=='boolean')return false
  const amounts=['measured_download_bytes','measured_upload_bytes','boundary_download_bytes','boundary_upload_bytes','reserved_download_bytes','reserved_upload_bytes'] as const
  if(!amounts.every(k=>safeCount(x[k]))||!safeCount(x.charge_bytes))return false
  const total=amounts.reduce((sum,k)=>sum+(x[k] as number),0)
  return Number.isSafeInteger(total)&&total===x.charge_bytes
}
function validPeriodKeys(x:unknown):x is {zone:string;day:string;month:string} {
  if(!isObject(x)||!keys(x,['zone','day','month'])||typeof x.zone!=='string'||x.zone.length<1||x.zone.length>128||typeof x.day!=='string'||typeof x.month!=='string'||!/^\d{4}-\d\d-\d\d$/.test(x.day)||!/^\d{4}-\d\d$/.test(x.month))return false
  const day=Date.parse(x.day+'T00:00:00Z'),month=Date.parse(x.month+'-01T00:00:00Z')
  return Number.isFinite(day)&&new Date(day).toISOString().slice(0,10)===x.day&&Number.isFinite(month)&&new Date(month).toISOString().slice(0,7)===x.month&&x.day.slice(0,7)===x.month
}
// Missing or malformed runtime evidence is unknown. It must never become a
// zero-use meter or a false admission guarantee in the UI.
export function validResourceBudgetStatus(x:unknown):x is ResourceBudgetStatus {
  const required=['state','scope','runtime_opt_in','schema_present','continuity_unverified','rows','download_policy_allows','upload_policy_allows']
  const optional=['coverage_start','period_keys','daily','monthly','reason']
  if(!isObject(x)||!keys(x,[...required,...optional])||!required.every(k=>k in x)||!['blocked','local_payload_accounting','legacy_unmetered'].includes(x.state as string)||x.scope!=='local_media_payload'||typeof x.runtime_opt_in!=='boolean'||typeof x.schema_present!=='boolean'||typeof x.continuity_unverified!=='boolean'||!safeCount(x.rows)||typeof x.download_policy_allows!=='boolean'||typeof x.upload_policy_allows!=='boolean')return false
  if('coverage_start' in x&&!utcInstant(x.coverage_start))return false
  if('reason' in x&&(typeof x.reason!=='string'||x.reason.length>512))return false
  const hasKeys='period_keys' in x,hasDaily='daily' in x,hasMonthly='monthly' in x
  if(hasKeys!==hasDaily||hasKeys!==hasMonthly)return false
  if(!x.schema_present&&(x.rows!==0||hasKeys))return false
  if(hasKeys&&(!validPeriodKeys(x.period_keys)||!validBudgetPeriod(x.daily)||!validBudgetPeriod(x.monthly)))return false
  if(x.continuity_unverified&&hasKeys&&((x.daily as ResourceBudgetPeriodStatus).complete||(x.monthly as ResourceBudgetPeriodStatus).complete))return false
  if(x.state==='local_payload_accounting'&&(!x.runtime_opt_in||!x.schema_present||!x.coverage_start||x.continuity_unverified||!hasKeys))return false
  if(x.state==='legacy_unmetered'&&x.runtime_opt_in)return false
  return true
}
export function resourceDraft(p?:ResourcePlan):ResourceDraft {
  const s=completeResourceSettings(p)??defaultSettings
  const t=s.transfer
  return {profile:s.profile,downloadKiB:s.download_bytes_per_second/1024,uploadKiB:s.upload_bytes_per_second/1024,
    custom:{...s.custom},transfer:{dailyMiB:t.daily_bytes/1048576,monthlyMiB:t.monthly_bytes/1048576,time_zone:t.time_zone,window_enabled:t.window_enabled,
      start_minute:t.start_minute,end_minute:t.end_minute,block_metered:t.block_metered,liveKiB:t.live_bytes_per_second/1024}}
}
function scaled(n:Numeric,factor:number):number|undefined {
  return typeof n==='number'&&Number.isFinite(n)?n*factor:undefined
}
export function draftSettings(d:ResourceDraft):CompleteSettings|null {
  const t=d.transfer
  return completeResourceSettings({profile:d.profile,download_bytes_per_second:scaled(d.downloadKiB,1024),upload_bytes_per_second:scaled(d.uploadKiB,1024),custom:{...d.custom},
    transfer:{daily_bytes:scaled(t.dailyMiB,1048576),monthly_bytes:scaled(t.monthlyMiB,1048576),time_zone:t.time_zone,window_enabled:t.window_enabled,start_minute:t.start_minute,end_minute:t.end_minute,block_metered:t.block_metered,live_bytes_per_second:scaled(t.liveKiB,1024)}})
}
export function sameResourceSettings(a:unknown,b:unknown):boolean {
  const first=completeResourceSettings(a), second=completeResourceSettings(b)
  return first!==null&&second!==null&&JSON.stringify(first)===JSON.stringify(second)
}
// undefined = invalid draft; null = valid unchanged draft. Only changed
// leaves are sent, including explicit zero/false/empty-string clears.
export function resourcePatch(base:ResourcePlan,draft:ResourceDraft):ResourcePatch|null|undefined {
  const old=completeResourceSettings(base), next=draftSettings(draft)
  if(!old||!next||!validResourcePlan(base,base.data_id))return undefined
  const patch:ResourcePatch={expected_revision:base.revision}
  if(old.profile!==next.profile)patch.profile=next.profile
  if(old.download_bytes_per_second!==next.download_bytes_per_second)patch.download_bytes_per_second=next.download_bytes_per_second
  if(old.upload_bytes_per_second!==next.upload_bytes_per_second)patch.upload_bytes_per_second=next.upload_bytes_per_second
  const diff=<T extends object>(a:T,b:T):Partial<T>=>Object.fromEntries(Object.entries(b).filter(([k,v])=>a[k as keyof T]!==v)) as Partial<T>
  const custom=diff(old.custom,next.custom), transfer=diff(old.transfer,next.transfer)
  if(Object.keys(custom).length)patch.custom=custom
  if(Object.keys(transfer).length)patch.transfer=transfer
  return Object.keys(patch).length>1?patch:null
}
// Ignore a lower-revision poll for the same scope. A scope change must
// never cause an old response or dirty draft to be accepted as current.
export function resourceObservation(current:ResourcePlan|undefined,incoming:ResourcePlan):'new'|'same'|'stale'|'conflict' {
  if(!current||current.data_id!==incoming.data_id||incoming.revision>current.revision)return 'new'
  if(incoming.revision<current.revision)return 'stale'
  return sameResourceSettings(current,incoming)&&current.threads===incoming.threads&&current.concurrent_jobs===incoming.concurrent_jobs&&
    current.process_priority===incoming.process_priority&&current.proxy_height===incoming.proxy_height?'same':'conflict'
}

// Keep the highest verified revision even when an intervening poll is
// malformed or contradictory. In that case the floor is comparison evidence
// only, not a current editable plan. A lower poll cannot recover validity.
export interface ResourceObservationState {scope:string;floor?:ResourcePlan;current:boolean;conflictingRevision?:boolean}
export function observeResourceSnapshot(previous:ResourceObservationState,scope:string,incoming:unknown,dataId?:string):ResourceObservationState {
  // Missing/malformed identity cannot establish a new scope or erase the
  // last verified floor; only a valid distinct identity may reset it.
  if(!scope)return {...previous,current:false}
  const prior:ResourceObservationState=previous.scope===scope?previous:{scope,current:false}
  if(!validResourcePlan(incoming,dataId))return {...prior,scope,current:false}
  const status=resourceObservation(prior.floor,incoming)
  if(status==='conflict')return {...prior,current:false,conflictingRevision:true}
  if(status==='stale')return prior
  // A contradictory same-revision observation is a protocol violation, not
  // an ordinary lost poll. A matching old value alone cannot resolve it.
  if(status==='same'&&prior.conflictingRevision)return prior
  return {scope,floor:incoming,current:true}
}
export function acceptsResourceSave(scope:string,currentScope:string,base:ResourcePlan,submitted:CompleteSettings,response:unknown,observed?:ResourcePlan):response is ResourcePlan {
  if(!scope||scope!==currentScope||!validResourcePlan(response,base.data_id)||response.revision!==base.revision+1||!sameResourceSettings(response,submitted))return false
  if(observed&&observed.data_id===base.data_id){
    const status=resourceObservation(observed,response)
    if(status==='stale'||status==='conflict')return false
  }
  return true
}
