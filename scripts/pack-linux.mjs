// Package an explicitly staged Linux bundle on any Node 24 host.
// Fixed POSIX file modes are necessary when the staging filesystem is Windows.
import { createReadStream, createWriteStream } from 'node:fs'
import { lstat, writeFile } from 'node:fs/promises'
import { basename, dirname, join, resolve } from 'node:path'
import { Readable } from 'node:stream'
import { pipeline } from 'node:stream/promises'
import { createGzip } from 'node:zlib'
import { digest, verifyBundle } from '../packaging/bundle.mjs'
import { entryMode, tarHeader, verifyArchive } from '../packaging/linux-archive.mjs'
const args=process.argv.slice(2)
const verifyOnly=args[0]==='--verify'
if(verifyOnly)args.shift()
const [source, destination, sourceSha256] = args
if (!source || !destination || args.length!==3 || !/^[a-f0-9]{64}$/.test(sourceSha256??''))
 throw Error('Expected [--verify] staged directory, archive and independent source SHA-256')
const root=resolve(source), name=basename(root), output=resolve(destination)
const version=/^vod-automation-studio-([0-9]+\.[0-9]+\.[0-9]+)-linux-amd64$/.exec(name)?.[1]
if (!version || dirname(root)!==dirname(output) || basename(output)!==name+'.tar.gz') throw Error('Invalid archive name or location')
const sums=output.replace(/\.tar\.gz$/,'-SHA256SUMS.txt')
if(!verifyOnly)for(const path of [output,sums]){
 try { await lstat(path); throw Error('Output already exists: '+path) }
 catch(error){ if(error.code!=='ENOENT')throw error }
}
const options={requireSBOM:true,requireLinuxSetup:true,sourceSha256}
const manifest=await verifyBundle(root,'linux-amd64',version,options)
const entries=[...manifest.files]
for(const path of ['MANIFEST.json','SHA256SUMS.txt']){
 const full=join(root,path),st=await lstat(full)
 entries.push({path,bytes:st.size,sha256:await digest(full)})
}
entries.sort((a,b)=>a.path<b.path?-1:a.path>b.path?1:0)
let total=1024
for(const e of entries){
 tarHeader(name+'/'+e.path,e.bytes,entryMode(e.path))
 total+=512+Math.ceil(e.bytes/512)*512
 if(total>2*1024*1024*1024)throw Error('Archive exceeds byte cap')
}
async function* tar(){
 for(const e of entries){
  const rel=e.path
  const path=join(root,rel),entry=await lstat(path)
  if(!entry.isFile()||entry.isSymbolicLink()||entry.nlink!==1||entry.size!==e.bytes)throw Error('Changed/nonregular staging entry: '+rel)
  const {size}=entry
  yield tarHeader(name+'/'+rel,size,entryMode(rel))
  yield* createReadStream(path)
  if(size%512)yield Buffer.alloc(512-size%512)
 }
 yield Buffer.alloc(1024)
}
if(!verifyOnly)await pipeline(Readable.from(tar()),createGzip({level:9}),createWriteStream(output,{flags:'wx'}))
const archive=await verifyArchive(output,name,entries)
const after=await verifyBundle(root,'linux-amd64',version,options)
if(JSON.stringify(after)!==JSON.stringify(manifest))throw Error('Staging manifest changed during archive operation')
const afterArchive=await lstat(output)
if(!afterArchive.isFile()||afterArchive.isSymbolicLink()||
 Object.entries(archive.identity).some(([key,value])=>afterArchive[key]!==value))throw Error('Archive changed after verification')
if(!verifyOnly)await writeFile(sums,archive.archiveSha256+'  '+basename(output)+'\n',{flag:'wx'})
console.log('Verified deterministic archive against pinned stage; release HOLD')
