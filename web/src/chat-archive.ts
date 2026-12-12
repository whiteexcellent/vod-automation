import type {Asset} from './api.ts'
import type {AdminView} from './admin-session.ts'
import {validAdminScope} from './admin-session.ts'
import {eligibleMediaAssets} from './multitrack.ts'

export const CHAT_BROWSER_EXPORT_LIMIT=16*1024*1024
export interface ChatArchiveRange {channel:string;start:string;end:string;username?:string;text?:string}
export function chatArchiveScope(dataId:string,instanceId:string,view:AdminView):string {
 if(!validAdminScope({dataId,instanceId})||!Number.isSafeInteger(view.generation)||view.generation<0||!['legacy','authenticated'].includes(view.mode))return ''
 return JSON.stringify([dataId,instanceId,view.mode,view.generation])
}
export function chatRangeKey(range:ChatArchiveRange):string {
 return JSON.stringify([range.channel,range.start,range.end,range.username??'',range.text??''])
}
// A user confirmation is only valid for the reviewed archive observation and
// selected catalog identity. Neither is proof of a frozen render snapshot.
export function chatAlignmentKey(scope:string,range:ChatArchiveRange,review:number,assetId:string,assets:readonly Asset[],template:unknown):string {
 if(!scope||!Number.isSafeInteger(review)||review<1)return ''
 const asset=eligibleMediaAssets(assets,'video').find(a=>a.id===assetId)
 return asset?JSON.stringify([scope,range.channel,range.start,range.end,review,asset.id,asset.sha256,asset.bytes,asset.role??null,template]):''
}
// The HTTP route aborts on a partial export. Do not offer a download until
// the whole bounded response has arrived; never use response.blob() on an
// unbounded response. The 16 MiB browser cap is independent of Core's cap.
export async function readChatExport(response:Response,signal:AbortSignal,maxBytes=CHAT_BROWSER_EXPORT_LIMIT):Promise<Blob> {
 if(!Number.isSafeInteger(maxBytes)||maxBytes<1||maxBytes>CHAT_BROWSER_EXPORT_LIMIT)throw new Error('Invalid chat export limit')
 const reader=response.body?.getReader()
 let complete=false
 try{
  signal.throwIfAborted()
  if(!response.ok||response.headers.get('Content-Type')?.split(';')[0].trim().toLowerCase()!=='application/x-ndjson')throw new Error('Chat export response unavailable')
  const size=response.headers.get('Content-Length')
  // Content-Length can describe compressed bytes; it is only an early cap,
  // not proof of the decoded stream size. Check every received chunk too.
  if(size!==null&&(!/^\d+$/.test(size)||Number(size)>maxBytes))throw new Error('Chat export exceeds browser limit')
  if(!reader){if(size==='0'){complete=true;return new Blob([],{type:'application/x-ndjson'})}throw new Error('Chat export stream unavailable')}
  const bytes=new Uint8Array(maxBytes)
  let total=0,last=-1
  const abort=()=>{void reader.cancel().catch(()=>{})}
  signal.addEventListener('abort',abort,{once:true})
  try{
   for(;;){
    signal.throwIfAborted()
    const {done,value}=await reader.read();signal.throwIfAborted()
    if(done)break
    if(!value.length)continue
    total+=value.length
    if(total>maxBytes)throw new Error('Chat export exceeds browser limit')
    // Fixed byte budget also bounds allocation for many tiny chunks.
    bytes.set(value,total-value.length);last=value[value.length-1]
   }
   if(total>0&&last!==10)throw new Error('Incomplete JSONL response')
   if(size!==null&&!response.headers.get('Content-Encoding')&&total!==Number(size))throw new Error('Incomplete chat export response')
   complete=true;return new Blob([bytes.subarray(0,total)],{type:'application/x-ndjson'})
  }finally{signal.removeEventListener('abort',abort)}
 }finally{
  if(reader){if(!complete)void reader.cancel().catch(()=>{});reader.releaseLock()}
 }
}
