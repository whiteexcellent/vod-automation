import workerURL from './admin-media-worker.ts?worker&url'
import {adminSession,type NativeMediaGrant,type NativeMediaTransport} from './admin-session.ts'
import {MEDIA_PROTOCOL,mediaEpochOK} from './admin-media-contract.ts'

// Only the exact build-provided worker URL may receive a grant. Never send a
// credential to a different registration, worker or origin.
const deadline=6_000
function exactWorker(worker:ServiceWorker|null|undefined,url:string):worker is ServiceWorker{return !!worker&&worker.scriptURL===url&&worker.state==='activated'}
export function installAdminMediaTransport():()=>void {
  if(typeof navigator==='undefined'||!navigator.serviceWorker||!globalThis.isSecureContext)return ()=>{}
  const service=navigator.serviceWorker,url=new URL(workerURL,location.href)
  // The static Core allowlist serves only this hashed file and gives it root
  // scope. A development proxy or unexpected worker cannot receive a grant.
  if(url.origin!==location.origin||!/^\/assets\/admin-media-worker-[a-f0-9]{16}\.js$/.test(url.pathname)||url.search||url.hash)return ()=>{}
  let activeEpoch='',legacy=false,closed=false,registering:Promise<ServiceWorker|null>|undefined
  const current=()=>exactWorker(service.controller,url.href)?service.controller:null
  function send(worker:ServiceWorker,msg:object):Promise<boolean>{
    return new Promise(resolve=>{
      const channel=new MessageChannel(),timer=setTimeout(()=>finish(false),deadline)
      const finish=(ok:boolean)=>{clearTimeout(timer);channel.port1.close();resolve(ok)}
      channel.port1.onmessage=e=>finish(e.data?.ok===true)
      try{worker.postMessage({protocol:MEDIA_PROTOCOL,...msg},[channel.port2])}catch{finish(false)}
    })
  }
  async function controller():Promise<ServiceWorker|null>{
    if(closed)return null
    const ready=current();if(ready)return ready
    if(!registering){
      registering=(async()=>{
        try{
          const reg=await service.register(url.href,{scope:'/',type:'module',updateViaCache:'none'})
          if(reg.scope!==location.origin+'/')return null
          const immediate=current();if(immediate)return immediate
          return await new Promise<ServiceWorker|null>(resolve=>{
            const timer=setTimeout(()=>finish(null),deadline)
            const change=()=>{const worker=current();if(worker)finish(worker)}
            const finish=(worker:ServiceWorker|null)=>{clearTimeout(timer);service.removeEventListener('controllerchange',change);resolve(worker)}
            service.addEventListener('controllerchange',change);change()
          })
        }catch{return null}
      })().finally(()=>{registering=undefined})
    }
    return registering
  }
  const transport:NativeMediaTransport={
    async set(grant:NativeMediaGrant){
      activeEpoch=grant.epoch;legacy=false
      const worker=await controller()
      if(closed||activeEpoch!==grant.epoch||!worker||worker!==current())return false
      const accepted=await send(worker,{action:'set',grant})
      if(closed||activeEpoch!==grant.epoch||worker!==current()){void send(worker,{action:'clear',epoch:grant.epoch});return false}
      return accepted
    },
    clear(epoch:string){if(activeEpoch===epoch)activeEpoch='';const worker=current();if(worker)void send(worker,{action:'clear',epoch})},
    legacy(){activeEpoch='';legacy=true;const worker=current();if(worker)void send(worker,{action:'legacy'});else if(service.controller)void controller().then(next=>{if(!closed&&legacy&&next&&next===current())void send(next,{action:'legacy'})})}
  }
  const changed=()=>{
    // A controller replacement or worker termination has no grant. Never
    // keep displaying the prior readiness state or send to an unknown worker.
    if(activeEpoch){adminSession.mediaStatus(activeEpoch,'missing');void adminSession.enableMedia()}
    else if(legacy)transport.legacy()
  }
  const message=(e:MessageEvent)=>{
    if(e.source!==current()||e.data?.protocol!==MEDIA_PROTOCOL)return
    const {epoch,status,started}=e.data
    if(!['missing','expired','scope','activity'].includes(status)||!(mediaEpochOK(epoch)||(status==='missing'&&epoch==='')))return
    adminSession.mediaStatus(epoch,status,started)
    if(status==='missing'){if(activeEpoch)void adminSession.enableMedia();else if(legacy)transport.legacy()}
  }
  service.addEventListener('controllerchange',changed);service.addEventListener('message',message)
  adminSession.attachMedia(transport)
  return ()=>{closed=true;if(activeEpoch)transport.clear(activeEpoch);service.removeEventListener('controllerchange',changed);service.removeEventListener('message',message)}
}
