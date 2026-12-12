// Strict deterministic USTAR dialect. Verify against the already reviewed
// allowlisted stage before any extraction; never follow archive path names.
import { createHash } from 'node:crypto'
import { createReadStream } from 'node:fs'
import { lstat, realpath } from 'node:fs/promises'
import { resolve } from 'node:path'
import { createGunzip } from 'node:zlib'

const limit = 2 * 1024 * 1024 * 1024
const must=(ok,message)=>{if(!ok)throw Error('Linux archive: '+message)}
const exe=new Set(['vod-core','vod-maintenance','install.sh','preflight.sh','uninstall.sh'])
export function entryMode(path) { return exe.has(path) ? 0o755 : 0o644 }
export function tarHeader(path,size,mode) {
  must(typeof path==='string' && path.split('/').every(p=>/^[A-Za-z0-9_.-]+$/.test(p) && p!=='.' && p!=='..' && !p.startsWith('.') && !p.endsWith('.')),
    'Unsafe archive path')
  must(Number.isSafeInteger(size)&&size>0&&size<=limit&&(mode===0o644||mode===0o755),'Invalid archive entry')
  const h=Buffer.alloc(512)
  const put=(offset,len,value)=>{must(Buffer.byteLength(value)<=len,'Tar field overflow');h.write(value,offset,len,'utf8')}
  const oct=(o,l,n)=>put(o,l,n.toString(8).padStart(l-1,'0')+'\0')
  let filename=path,prefix=''
  if(Buffer.byteLength(path)>100){
    const split=path.lastIndexOf('/')
    prefix=path.slice(0,split);filename=path.slice(split+1)
    must(split>0&&Buffer.byteLength(prefix)<=155&&Buffer.byteLength(filename)<=100,'Tar path too long')
  }
  put(0,100,filename);put(345,155,prefix);oct(100,8,mode);oct(108,8,0);oct(116,8,0);oct(124,12,size);oct(136,12,0)
  h.fill(32,148,156);put(156,1,'0');put(257,6,'ustar\0');put(263,2,'00')
  put(148,8,h.reduce((a,b)=>a+b,0).toString(8).padStart(6,'0')+'\0 ')
  return h
}
export async function verifyArchive(archive,name,entries) {
  must(/^vod-automation-studio-[0-9]+\.[0-9]+\.[0-9]+-linux-amd64$/.test(name),'Invalid archive root')
  must(Array.isArray(entries)&&entries.length>0&&entries.length<=10000,'Invalid expected archive inventory')
  let previous='', total=1024
  const expected=new Set()
  for(const e of entries){
    must(e.path>previous&&!expected.has(e.path.toLowerCase())&&/^[a-f0-9]{64}$/.test(e.sha256),'Duplicate or unordered expected entry')
    previous=e.path;expected.add(e.path.toLowerCase())
    tarHeader(name+'/'+e.path,e.bytes,entryMode(e.path))
    total+=512+Math.ceil(e.bytes/512)*512
    must(total<=limit,'Archive exceeds byte cap')
  }
  const absolute=resolve(archive), before=await lstat(absolute)
  const normalized=p=>process.platform==='win32'?p.toLowerCase():p
  must(before.isFile()&&!before.isSymbolicLink()&&before.nlink===1&&before.size>0&&before.size<=limit&&
    normalized(await realpath(absolute))===normalized(absolute),'Unsafe archive file')
  const source=createReadStream(absolute), decoder=createGunzip()
  const compressedHash=createHash('sha256')
  let compressedBytes=0
  source.on('data',part=>{
    compressedBytes+=part.length
    if(compressedBytes>before.size || compressedBytes>limit) {
      source.destroy(Error('Archive grew during read'))
      return
    }
    compressedHash.update(part)
  })
  source.on('error',error=>decoder.destroy(error))
  source.pipe(decoder)
  const iterator=decoder[Symbol.asyncIterator]()
  let pending=Buffer.alloc(0), ended=false, consumed=0
  async function chunk(){
    while(pending.length===0&&!ended){
      const next=await iterator.next()
      ended=next.done===true
      if(!ended)pending=next.value
    }
  }
  async function take(n,consume) {
    while(n>0){
      await chunk()
      must(!ended,'Truncated archive')
      const count=Math.min(n,pending.length)
      consume(pending.subarray(0,count));pending=pending.subarray(count)
      n-=count;consumed+=count
      must(consumed<=total,'Excess decompressed data')
    }
  }
  async function exact(bytes,label){
    let offset=0
    await take(bytes.length,part=>{
      must(part.equals(bytes.subarray(offset,offset+part.length)),label)
      offset+=part.length
    })
  }
  try {
    for(const e of entries){
      // Exact header comparison rejects traversal, aliases, duplicate names,
      // reordered entries, symlink/hardlink/PAX/GNU records and extra modes.
      await exact(tarHeader(name+'/'+e.path,e.bytes,entryMode(e.path)),
        'Unexpected header/path/order: '+e.path)
      const hash=createHash('sha256')
      await take(e.bytes,bytes=>hash.update(bytes))
      must(hash.digest('hex')===e.sha256,'Archive payload hash mismatch: '+e.path)
      if(e.bytes%512)await exact(Buffer.alloc(512-e.bytes%512),'Nonzero archive padding')
    }
    await exact(Buffer.alloc(1024),'Missing exact archive terminator')
    await chunk()
    must(ended&&pending.length===0&&consumed===total,'Extra archive entry or trailing data')
    must(compressedBytes===before.size && decoder.bytesWritten===compressedBytes,'Unconsumed compressed bytes')
    const after=await lstat(absolute)
    must(before.dev===after.dev&&before.ino===after.ino&&before.size===after.size&&
      before.mtimeMs===after.mtimeMs&&before.ctimeMs===after.ctimeMs&&after.nlink===1,
      'Archive changed during verification')
    return {files:entries.length,uncompressedBytes:consumed,archiveBytes:compressedBytes,
      archiveSha256:compressedHash.digest('hex'),identity:{dev:after.dev,ino:after.ino,size:after.size,
        mtimeMs:after.mtimeMs,ctimeMs:after.ctimeMs,nlink:after.nlink},releaseStatus:'HOLD'}
  } finally {source.destroy();decoder.destroy()}
}
