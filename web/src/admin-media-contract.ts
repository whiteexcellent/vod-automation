// Shared, side-effect-free allowlist for the window and service worker.
export const MEDIA_PROTOCOL='vod-admin-media-v1'
export const mediaTokenOK=(v:unknown):v is string=>typeof v==='string'&&/^[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]$/.test(v)
export const mediaEpochOK=(v:unknown):v is string=>typeof v==='string'&&/^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$/.test(v)
export function validNativeMediaRequest(url:URL,origin:string,method:string,destination:string):boolean {
  return url.origin===origin&&!url.username&&!url.password&&!url.hash&&['GET','HEAD'].includes(method)&&['video','audio','image'].includes(destination)&&/^\/api\/v1\/(?:assets|covers\/media)\/[a-f0-9]{32}\/content$/.test(url.pathname)
}
export function validNativeMediaScope(url:URL,scope:{dataId:string;instanceId:string}):boolean {
  const q=url.searchParams
  if(!url.search)return !url.pathname.startsWith('/api/v1/covers/media/')
  const keys=['data_id','instance_id','sha256','bytes']
  const bytes=q.get('bytes')??''
  return [...q.keys()].length===keys.length&&keys.every(k=>q.getAll(k).length===1)&&q.get('data_id')===scope.dataId&&q.get('instance_id')===scope.instanceId&&/^[a-f0-9]{64}$/.test(q.get('sha256')??'')&&/^[1-9][0-9]{0,15}$/.test(bytes)&&Number.isSafeInteger(Number(bytes))
}
