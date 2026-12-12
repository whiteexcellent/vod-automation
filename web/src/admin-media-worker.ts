/// <reference lib="webworker" />
import {MEDIA_PROTOCOL,mediaTokenOK,mediaEpochOK,validNativeMediaRequest,validNativeMediaScope} from './admin-media-contract.ts'
import type {NativeMediaGrant} from './admin-session.ts'

const sw=globalThis as unknown as ServiceWorkerGlobalScope
type Slot={mode:'legacy'}|{mode:'authenticated';grant:NativeMediaGrant;controller:AbortController;lastClock:number}
const slots=new Map<string,Slot>()
const maxClients=64
const remove=(id:string)=>{const slot=slots.get(id);if(slot?.mode==='authenticated')slot.controller.abort();slots.delete(id)}
const expired=(slot:Extract<Slot,{mode:'authenticated'}>)=>{const now=Date.now();if(now<slot.lastClock||now>=slot.grant.expiresAt)return true;slot.lastClock=now;return false}
const validGrant=(v:unknown):v is NativeMediaGrant=>{
  if(!v||typeof v!=='object')return false
  const g=v as Partial<NativeMediaGrant>
  return Object.keys(g).length===5&&mediaTokenOK(g.session)&&mediaEpochOK(g.epoch)&&typeof g.expiresAt==='number'&&Number.isFinite(g.expiresAt)&&g.expiresAt>Date.now()&&g.expiresAt-Date.now()<=12*60*60_000&&typeof g.dataId==='string'&&/^[a-f0-9]{32}$/.test(g.dataId)&&!/^0+$/.test(g.dataId)&&typeof g.instanceId==='string'&&g.instanceId.length>0&&g.instanceId.length<=128&&g.instanceId.trim()===g.instanceId&&/^[\x20-\x7e]+$/.test(g.instanceId)
}
async function notify(id:string,epoch:string,status:'missing'|'expired'|'scope'|'activity',started?:number){
  const client=await sw.clients.get(id)
  if(client?.type==='window')client.postMessage({protocol:MEDIA_PROTOCOL,epoch,status,started})
}
function denied(status=401){return new Response(null,{status,headers:{'Cache-Control':'no-store','X-Content-Type-Options':'nosniff'}})}

// Installation performs no network prefetch, persistent storage or caching.
sw.addEventListener('install',e=>e.waitUntil(sw.skipWaiting()))
sw.addEventListener('activate',e=>e.waitUntil(sw.clients.claim()))
sw.addEventListener('message',event=>{
  const source=event.source
  if(!source||!('id' in source)||source.type!=='window'||new URL(source.url).origin!==sw.location.origin||event.ports.length!==1)return
  const id=source.id,port=event.ports[0],msg=event.data
  if(!msg||msg.protocol!==MEDIA_PROTOCOL)return
  // Apply messages in arrival order, synchronously. Asynchronous client
  // lookup must never reorder a logout and a preceding grant handoff.
  for(const [key,slot] of slots){if(slot.mode==='authenticated'&&expired(slot))remove(key)}
  event.waitUntil(Promise.all([...slots].map(async([key,slot])=>{if(!await sw.clients.get(key)&&slots.get(key)===slot)remove(key)})))
  ;(()=>{
    if(msg.action==='clear'){
      const old=slots.get(id)
      if(old?.mode==='authenticated'&&old.grant.epoch===msg.epoch)remove(id)
      port.postMessage({ok:true});return
    }
    if(msg.action==='legacy'){
      remove(id)
      if(slots.size<maxClients){slots.set(id,{mode:'legacy'});port.postMessage({ok:true})}else port.postMessage({ok:false})
      return
    }
    if(msg.action!=='set'||!validGrant(msg.grant)){port.postMessage({ok:false});return}
    const old=slots.get(id)
    if(old?.mode==='authenticated'&&old.grant.epoch===msg.grant.epoch){
      // Never replace an existing grant under the same generation with a
      // different session or scope. Retrying the identical handoff is safe.
      const g=old.grant,n=msg.grant
      port.postMessage({ok:g.session===n.session&&g.dataId===n.dataId&&g.instanceId===n.instanceId&&g.expiresAt===n.expiresAt});return
    }
    remove(id)
    if(slots.size>=maxClients){port.postMessage({ok:false});return}
    slots.set(id,{mode:'authenticated',grant:{...msg.grant},controller:new AbortController(),lastClock:Date.now()})
    port.postMessage({ok:true})
  })()
})

sw.addEventListener('fetch',event=>{
  const req=event.request,url=new URL(req.url)
  if(!validNativeMediaRequest(url,sw.location.origin,req.method,req.destination))return
  // A native media request belongs to its initiating window, never the
  // registration or a shared global credential. Navigation/download and
  // JavaScript fetch do not get an implicitly authenticated request.
  event.respondWith((async()=>{
    const clientId=event.clientId
    if(!clientId)return denied()
    const slot=slots.get(clientId)
    if(!slot){void notify(clientId,'','missing');return denied(503)}
    if(slot.mode==='legacy')return fetch(req,{credentials:'omit',cache:'no-store',redirect:'error'})
    const {grant,controller}=slot
    if(expired(slot)){remove(clientId);void notify(clientId,grant.epoch,'expired');return denied()}
    if(!validNativeMediaScope(url,grant))return denied(409)
    // A same-origin Request can carry Authorization even when the original
    // HTML media element used no-cors mode. Preserve only safe Range and
    // representation negotiation headers, never a caller-controlled token.
    const headers=new Headers()
    for(const name of ['Accept','Range','If-Range','If-None-Match','If-Modified-Since']){const value=req.headers.get(name);if(value!==null)headers.set(name,value)}
    headers.set('Authorization','Bearer '+grant.session)
    headers.set('X-VOD-Data-ID',grant.dataId);headers.set('X-VOD-Instance-ID',grant.instanceId)
    const started=Date.now()
    try{
      const response=await fetch(url.href,{method:req.method,headers,mode:'same-origin',credentials:'omit',cache:'no-store',redirect:'error',referrerPolicy:'no-referrer',signal:AbortSignal.any([controller.signal,req.signal])})
      if(slots.get(clientId)!==slot||expired(slot)){controller.abort();return denied()}
      if(response.status===401||response.status===409){remove(clientId);void notify(clientId,grant.epoch,response.status===401?'expired':'scope');return denied(response.status)}
      if(response.ok||response.status===304)void notify(clientId,grant.epoch,'activity',started)
      // Stream the original response (including Content-Range) through to the
      // browser. No blob, full-file buffering, or persistent cache.
      return response
    }catch{return denied(503)}
  })())
})
