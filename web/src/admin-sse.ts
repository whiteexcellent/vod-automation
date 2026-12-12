import {adminFetch,adminSession} from './admin-session.ts'

// Core's SSE is a notification channel, not a replay log. Limit retained
// framing bytes and discard incomplete events rather than applying a partial
// message after an interrupted or revoked response.
const MAX_EVENT=64*1024
export class CoreEventParser {
  private pending='';private event='message';private data:string[]=[];private bytes=0
  constructor(private readonly emit:(event:string,data:string)=>void){}
  push(text:string){
    this.pending+=text
    if(this.pending.length>MAX_EVENT)throw new Error('Event framing limit exceeded')
    for(;;){
      const i=this.pending.search(/[\r\n]/)
      if(i<0)return
      if(this.pending[i]==='\r'&&i===this.pending.length-1)return
      const line=this.pending.slice(0,i),n=this.pending[i]==='\r'&&this.pending[i+1]==='\n'?2:1
      this.pending=this.pending.slice(i+n)
      this.bytes+=line.length+1
      if(this.bytes>MAX_EVENT)throw new Error('Event framing limit exceeded')
      if(!line){
        if(this.data.length&&['job','automation','refresh'].includes(this.event))this.emit(this.event,this.data.join('\n'))
        this.event='message';this.data=[];this.bytes=0;continue
      }
      if(line.startsWith(':'))continue
      const colon=line.indexOf(':'),field=colon<0?line:line.slice(0,colon),raw=colon<0?'':line.slice(colon+1),value=raw.startsWith(' ')?raw.slice(1):raw
      if(field==='event')this.event=value
      else if(field==='data')this.data.push(value)
    }
  }
}
export class CoreEventStream extends EventTarget {
  onopen:(()=>void)|null=null
  onerror:(()=>void)|null=null
  private readonly life=new AbortController()
  private readonly generation=adminSession.view().generation
  private retry:ReturnType<typeof setTimeout>|undefined
  constructor(){super();void this.connect()}
  private current(){const view=adminSession.view();return !this.life.signal.aborted&&view.generation===this.generation&&['legacy','authenticated'].includes(view.mode)}
  private async connect(){
    if(!this.current())return
    let reader:ReadableStreamDefaultReader<Uint8Array>|undefined
    const connection=new AbortController(),timeout=setTimeout(()=>connection.abort(),15_000)
    const signal=AbortSignal.any([this.life.signal,connection.signal])
    let heartbeat:ReturnType<typeof setTimeout>|undefined
    const arm=()=>{if(heartbeat!==undefined)clearTimeout(heartbeat);heartbeat=setTimeout(()=>connection.abort(),45_000)}
    try{
      const r=await adminFetch('/api/v1/events',{headers:{Accept:'text/event-stream'},signal})
      clearTimeout(timeout)
      if(!this.current()||!r.ok||!r.headers.get('Content-Type')?.toLowerCase().startsWith('text/event-stream')||!r.body){void r.body?.cancel();throw new Error('Core event stream unavailable')}
      reader=r.body.getReader();const decoder=new TextDecoder('utf-8',{fatal:true})
      const parser=new CoreEventParser((event,data)=>{if(this.current())this.dispatchEvent(new MessageEvent(event,{data}))})
      this.onopen?.();arm()
      while(this.current()){
        const chunk=await reader.read()
        if(chunk.done||!this.current())break
        arm()
        // Decode in bounded pieces; a server-controlled chunk may be large.
        for(let i=0;i<chunk.value.length;i+=8192)parser.push(decoder.decode(chunk.value.subarray(i,i+8192),{stream:true}))
      }
    }catch{/* The polling path remains authoritative. */}
    finally{
      clearTimeout(timeout);if(heartbeat!==undefined)clearTimeout(heartbeat);connection.abort()
      if(reader){void reader.cancel().catch(()=>{});reader.releaseLock()}
      if(this.current()){this.onerror?.();this.retry=setTimeout(()=>void this.connect(),5_000)}
    }
  }
  close(){this.life.abort();if(this.retry!==undefined)clearTimeout(this.retry)}
}
