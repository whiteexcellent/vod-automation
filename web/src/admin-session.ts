// Session grants are deliberately private, in memory only. No cookie, URL,
// storage, automatic login, or fallback after a protected Core is observed.
export type AdminMode = 'unknown'|'legacy'|'locked'|'authenticated'
export interface AdminScope { dataId:string; instanceId:string }
export interface AdminView { mode:AdminMode; generation:number; mediaReady:boolean; expiresAt?:number }
export class AdminSessionError extends Error {
  constructor(public status:number, message:string){super(message);this.name='AdminSessionError'}
}
const API='/api/v1/'
const tokenOK=(v:unknown):v is string=>typeof v==='string'&&/^[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]$/.test(v)
export const validAdminScope=(v:AdminScope|undefined):v is AdminScope=>!!v&&typeof v.dataId==='string'&&/^[a-f0-9]{32}$/.test(v.dataId)&&!/^0+$/.test(v.dataId)&&typeof v.instanceId==='string'&&v.instanceId.length>0&&v.instanceId.length<=128&&v.instanceId.trim()===v.instanceId&&/^[\x20-\x7e]+$/.test(v.instanceId)
interface Grant { session:string; csrf:string; expiresAt:number; idleExpiresAt:number }
export function parseAdminGrant(raw:unknown, now=Date.now()):Grant|null {
  if(!raw||typeof raw!=='object'||Array.isArray(raw))return null
  const v=raw as Record<string,unknown>
  if(Object.keys(v).length!==4||!tokenOK(v.session)||!tokenOK(v.csrf)||v.session===v.csrf||typeof v.expires_at!=='string'||typeof v.idle_expires_at!=='string')return null
  const instant=(s:string)=>{if(!/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z$/.test(s))return NaN;const n=Date.parse(s);return Number.isFinite(n)&&new Date(n).toISOString().slice(0,19)===s.slice(0,19)?n:NaN}
  const expiresAt=instant(v.expires_at),idleExpiresAt=instant(v.idle_expires_at)
  if(!Number.isFinite(now)||!Number.isFinite(expiresAt)||!Number.isFinite(idleExpiresAt)||idleExpiresAt<=now||expiresAt<idleExpiresAt||expiresAt-now>12*60*60_000||idleExpiresAt-now>30*60_000)return null
  return {session:v.session,csrf:v.csrf,expiresAt,idleExpiresAt}
}
export interface NativeMediaGrant extends AdminScope { session:string; expiresAt:number; epoch:string }
export interface NativeMediaTransport {
  set(grant:NativeMediaGrant):Promise<boolean>
  clear(epoch:string):void
  legacy():void
}
type Context={headers:Headers;generation:number;started:number;signal?:AbortSignal;authenticated:boolean}
const safeMethod=(method:string)=>method==='GET'||method==='HEAD'
function apiPath(input:RequestInfo|URL):string {
  const raw=typeof input==='string'?input:input instanceof URL?input.href:input.url
  const origin=typeof location!=='undefined'?location.origin:'http://localhost'
  if(!raw.includes('#')&&!raw.includes('\\')&&(raw.startsWith(API)||typeof location!=='undefined')){
    const u=new URL(raw,origin)
    if(u.origin===origin&&u.pathname.startsWith(API)&&!u.hash&&!u.username&&!u.password&&(!raw.startsWith('/')||u.pathname===raw.split('?')[0]))return u.pathname
  }
  throw new AdminSessionError(403,'Only direct same-origin Core API requests are allowed')
}
export class AdminSession {
  private mode:AdminMode='unknown'
  private grant:Grant|null=null
  private generation=0
  private lifetime:AbortController|undefined
  private scope:AdminScope|undefined
  private epoch=''
  private timer:ReturnType<typeof setTimeout>|undefined
  private idleWindow=0
  private idleDeadline=0
  private lastClock=0
  private mediaReady=false
  private media:NativeMediaTransport|undefined
  private mediaPending=false
  private busy=false
  private listeners=new Set<(v:AdminView)=>void>()
  constructor(private readonly fetcher:typeof fetch=(input,init)=>fetch(input,init),private readonly clock=()=>Date.now()){}
  view():AdminView{this.check();return {mode:this.mode,generation:this.generation,mediaReady:this.mediaReady,...(this.grant?{expiresAt:this.grant.expiresAt}:{})}}
  subscribe(fn:(v:AdminView)=>void){this.listeners.add(fn);fn(this.view());return ()=>{this.listeners.delete(fn)}}
  private emit(){for(const fn of this.listeners)fn(this.view())}
  private clear(mode:AdminMode){
    this.generation++;this.mode=mode;this.grant=null;this.scope=undefined;this.mediaReady=false;this.mediaPending=false
    this.lifetime?.abort();this.lifetime=undefined
    if(this.timer!==undefined)clearTimeout(this.timer);this.timer=undefined
    if(this.epoch)this.media?.clear(this.epoch)
    this.epoch='';this.emit()
  }
  private check(){
    if(!this.grant)return
    const now=this.clock()
    if(!Number.isFinite(now)||now<this.lastClock||now>=this.grant.expiresAt||now>=this.idleDeadline){this.clear('locked');return}
    this.lastClock=now
  }
  private arm(){
    if(this.timer!==undefined)clearTimeout(this.timer)
    if(!this.grant)return
    this.timer=setTimeout(()=>{this.check();if(this.grant)this.arm()},Math.max(1,Math.min(this.grant.expiresAt,this.idleDeadline)-this.clock()))
  }
  observeHealth(mode:unknown,scope:AdminScope|undefined){
    this.check()
    if(this.mode==='locked')throw new AdminSessionError(401,'Admin authentication required')
    if(!validAdminScope(scope)){this.clear('locked');throw new AdminSessionError(409,'Core or data identity could not be verified')}
    if(this.mode==='unknown'){
      // A successful PC health response is the legacy path. A protected or
      // ambiguous installation is never inferred to be legacy after failure.
      if(mode==='pc'){this.mode='legacy';this.scope={...scope};this.generation++;this.media?.legacy();this.emit()}
      else {this.clear('locked');throw new AdminSessionError(401,'Admin authentication required')}
    }
    if(this.mode==='legacy'&&mode!=='pc'){this.clear('locked');throw new AdminSessionError(401,'Admin authentication required')}
    if(this.mode==='authenticated'){
      if(mode!=='pc'&&mode!=='server'&&mode!=='hybrid'){this.clear('locked');throw new AdminSessionError(409,'Core mode could not be verified')}
      if(!validAdminScope(scope)||(this.scope&&(this.scope.dataId!==scope.dataId||this.scope.instanceId!==scope.instanceId))){this.clear('locked');throw new AdminSessionError(409,'Core or data identity changed; sign in again')}
      this.scope={...scope};void this.enableMedia()
    }
    if(this.mode==='legacy')this.scope={...scope}
  }
  attachMedia(transport:NativeMediaTransport){this.media=transport;if(this.mode==='legacy')transport.legacy();else void this.enableMedia()}
  async enableMedia(){
    this.check()
    if(!this.grant||!this.scope||!this.media||this.mediaReady||this.mediaPending)return
    const generation=this.generation
    this.mediaPending=true
    try{
      const transport=this.media,epoch=this.epoch
      const ready=await transport.set({...this.scope,session:this.grant.session,expiresAt:this.grant.expiresAt,epoch})
      if(generation===this.generation&&this.grant){this.mediaReady=ready;this.emit()}
      else transport.clear(epoch)
    }catch{if(generation===this.generation&&this.grant){this.mediaReady=false;this.emit()}}
    finally{if(generation===this.generation)this.mediaPending=false}
  }
  mediaStatus(epoch:string,status:'missing'|'expired'|'scope'|'activity',started?:number){
    if(!this.grant||(epoch!==this.epoch&&!(status==='missing'&&epoch==='')))return
    if(status==='expired'||status==='scope'){this.clear('locked');return}
    if(status==='missing'){this.mediaReady=false;this.emit();return}
    // Native range requests can refresh server idle lifetime. Only a recent
    // successful response from this exact client grant counts.
    this.check();if(this.grant&&typeof started==='number'&&Number.isFinite(started)&&started<=this.clock()&&started>=this.clock()-30_000){this.idleDeadline=Math.min(this.grant.expiresAt,Math.max(this.idleDeadline,started+this.idleWindow));this.arm()}
  }
  async login(credential:string):Promise<void>{
    this.check()
    if(this.busy||this.mode==='authenticated')throw new AdminSessionError(409,'Admin session operation is already active')
    if(!tokenOK(credential))throw new AdminSessionError(400,'Invalid administrator credential format')
    this.busy=true;this.clear('locked')
    const generation=this.generation
    try{
      const response=await this.fetcher(API+'admin/session/login',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({credential}),credentials:'omit',cache:'no-store',redirect:'error',signal:AbortSignal.timeout(15_000)})
      if(!response.ok)throw new AdminSessionError(response.status,response.status===429?'Login limited; try again later':'Administrator login not accepted')
      const grant=parseAdminGrant(await response.json(),this.clock())
      if(!grant||generation!==this.generation)throw new AdminSessionError(401,'Admin grant could not be verified')
      const epoch=crypto.randomUUID(),lifetime=new AbortController()
      this.grant=grant;this.mode='authenticated';this.generation++;this.epoch=epoch;this.lifetime=lifetime
      this.lastClock=this.clock();this.idleDeadline=grant.idleExpiresAt;this.idleWindow=grant.idleExpiresAt-this.lastClock;this.arm();this.emit()
    }catch(e){if(generation===this.generation)this.clear('locked');throw e instanceof AdminSessionError?e:new AdminSessionError(503,'Administrator login could not be confirmed')}
    finally{this.busy=false}
  }
  async logout():Promise<boolean>{
    this.check()
    if(this.busy)return false
    const grant=this.grant
    if(!grant){if(this.mode!=='legacy')this.clear('locked');return false}
    this.busy=true;this.clear('locked')
    try{
      const response=await this.fetcher(API+'admin/session/revoke',{method:'POST',headers:{Authorization:'Bearer '+grant.session,'X-VOD-Admin-CSRF':grant.csrf},credentials:'omit',cache:'no-store',redirect:'error',signal:AbortSignal.timeout(15_000)})
      return response.status===204
    }catch{return false}finally{this.busy=false}
  }
  // Used by the JSON client and the streaming XHR import. The caller does not
  // retain the grant and the session lifetime cancels active work on logout.
  context(path:string,method:string,headers:HeadersInit={},signal?:AbortSignal|null):Context{
    this.check();const endpoint=apiPath(path),h=new Headers(headers)
    if(h.has('Authorization')||h.has('X-VOD-Admin-CSRF')||endpoint.startsWith(API+'admin/session/'))throw new AdminSessionError(403,'Admin credentials must use the session transport')
    if(this.mode==='locked')throw new AdminSessionError(401,'Admin authentication required')
    if(this.mode==='unknown'&&!(endpoint===API+'health'&&safeMethod(method)))throw new AdminSessionError(401,'Verify Core identity first')
    if(this.grant){
      if(endpoint!==API+'health'&&!this.scope)throw new AdminSessionError(409,'Current Core and data identity required')
      h.set('Authorization','Bearer '+this.grant.session)
      if(!safeMethod(method))h.set('X-VOD-Admin-CSRF',this.grant.csrf)
      if(this.scope){
        for(const [name,value] of [['X-VOD-Data-ID',this.scope.dataId],['X-VOD-Instance-ID',this.scope.instanceId]]){
          if(h.has(name)&&h.get(name)!==value)throw new AdminSessionError(409,'Core or data identity changed')
          h.set(name,value)
        }
      }
    }
    const signals=[signal,this.lifetime?.signal].filter((v):v is AbortSignal=>!!v)
    return {headers:h,generation:this.generation,started:this.clock(),signal:signals.length>1?AbortSignal.any(signals):signals[0],authenticated:!!this.grant}
  }
  response(path:string,context:Context,status:number,bearer=false){
    this.check()
    if(context.generation!==this.generation)throw new AdminSessionError(401,'Admin session changed')
    if(status===401&&(context.authenticated||bearer||apiPath(path)===API+'health')){this.clear('locked');throw new AdminSessionError(401,'Admin authentication required')}
    if(context.authenticated&&status===409&&apiPath(path)===API+'health'){this.clear('locked');throw new AdminSessionError(409,'Core or data identity changed; sign in again')}
    if(context.authenticated&&this.grant&&status>=200&&status<300){
      this.idleDeadline=Math.min(this.grant.expiresAt,Math.max(this.idleDeadline,context.started+this.idleWindow));this.arm()
    }
  }
  async fetch(input:RequestInfo|URL,init:RequestInit={}):Promise<Response>{
    apiPath(input)
    const request=typeof Request!=='undefined'&&input instanceof Request?input:undefined
    const headers=new Headers(request?.headers)
    for(const [k,v] of new Headers(init.headers))headers.set(k,v)
    const method=(init.method??request?.method??'GET').toUpperCase()
    const raw=typeof input==='string'?input:input instanceof URL?input.href:input.url
    const context=this.context(raw,method,headers,init.signal??request?.signal)
    const response=await this.fetcher(input,{...init,method,headers:context.headers,signal:context.signal,mode:'same-origin',credentials:'omit',cache:'no-store',redirect:'error',referrerPolicy:'no-referrer'})
    this.response(raw,context,response.status,response.headers.get('WWW-Authenticate')==='Bearer')
    return response
  }
}
export const adminSession=new AdminSession()
export const adminFetch:typeof fetch=(input,init)=>adminSession.fetch(input,init)
