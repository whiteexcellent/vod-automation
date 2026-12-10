// Package an explicitly staged Linux bundle on any Node 24 host.
// Fixed POSIX file modes are necessary when the staging filesystem is Windows.
import { createHash } from 'node:crypto'
import { createReadStream, createWriteStream } from 'node:fs'
import { lstat, writeFile } from 'node:fs/promises'
import { basename, dirname, join, resolve } from 'node:path'
import { Readable } from 'node:stream'
import { pipeline } from 'node:stream/promises'
import { createGzip } from 'node:zlib'
import { verifyBundle } from '../packaging/bundle.mjs'
const [source, destination] = process.argv.slice(2)
if (!source || !destination || process.argv.length !== 4) throw Error('Expected staged directory and new archive')
const root=resolve(source), name=basename(root), output=resolve(destination)
const version=/^vod-automation-studio-([0-9]+\.[0-9]+\.[0-9]+)-linux-amd64$/.exec(name)?.[1]
if (!version || dirname(root)!==dirname(output) || basename(output)!==name+'.tar.gz') throw Error('Invalid archive name or location')
const sums=output.replace(/\.tar\.gz$/,'-SHA256SUMS.txt')
for(const path of [output,sums]){
 try { await lstat(path); throw Error('Output already exists: '+path) }
 catch(error){ if(error.code!=='ENOENT')throw error }
}
const manifest=await verifyBundle(root,'linux-amd64',version)
const paths=[...manifest.files.map(file=>file.path),'MANIFEST.json','SHA256SUMS.txt'].sort()
function header(path,size,mode){
 const h=Buffer.alloc(512)
 const put=(offset,len,value)=>{if(Buffer.byteLength(value)>len)throw Error('Tar field overflow');h.write(value,offset,len,'utf8')}
 const oct=(o,l,n)=>put(o,l,n.toString(8).padStart(l-1,'0')+'\0')
 // USTAR supports a separate 155-byte directory prefix.
 let filename=path,prefix=''
 if(Buffer.byteLength(path)>100){
  const split=path.lastIndexOf('/')
  prefix=path.slice(0,split);filename=path.slice(split+1)
  if(split<1||Buffer.byteLength(prefix)>155||Buffer.byteLength(filename)>100)throw Error('Tar path too long: '+path)
 }
 put(0,100,filename);put(345,155,prefix);oct(100,8,mode);oct(108,8,0);oct(116,8,0);oct(124,12,size);oct(136,12,0)
 h.fill(32,148,156);put(156,1,'0');put(257,6,'ustar\0');put(263,2,'00')
 put(148,8,h.reduce((a,b)=>a+b,0).toString(8).padStart(6,'0')+'\0 ')
 return h
}
async function* tar(){
 for(const rel of paths){
  const path=join(root,rel),entry=await lstat(path)
  if(!entry.isFile()||entry.isSymbolicLink())throw Error('Non-regular staging entry: '+rel)
  const {size}=entry
  yield header(name+'/'+rel,size,rel==='vod-core'||rel==='vod-maintenance'?0o755:0o644)
  yield* createReadStream(path)
  if(size%512)yield Buffer.alloc(512-size%512)
 }
 yield Buffer.alloc(1024)
}
await pipeline(Readable.from(tar()),createGzip({level:9}),createWriteStream(output,{flags:'wx'}))
await verifyBundle(root,'linux-amd64',version)
const digest=createHash('sha256');for await(const c of createReadStream(output))digest.update(c)
await writeFile(sums,digest.digest('hex')+'  '+basename(output)+'\n',{flag:'wx'})
