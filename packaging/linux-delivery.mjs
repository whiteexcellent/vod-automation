// Linux delivery supplement: fixed source-to-package mapping and an independently
// verifiable runtime-only projection. No extraction, signing or activation.
import { createHash } from 'node:crypto'
import { execFileSync } from 'node:child_process'
import { lstat, realpath, open, writeFile } from 'node:fs/promises'
import { basename, dirname, join, resolve, sep } from 'node:path'
import { validateSBOM } from './sbom.mjs'

const MiB = 1024 * 1024
const must = (ok, message) => { if (!ok) throw Error('Linux delivery: ' + message) }
const hash = raw => createHash('sha256').update(raw).digest('hex')
const sha = s => typeof s === 'string' && /^[a-f0-9]{64}$/.test(s)
const keys = (o, names) => o && typeof o === 'object' && !Array.isArray(o) &&
  Object.keys(o).sort().join(',') === [...names].sort().join(',')
const same = (a,b) => JSON.stringify(a) === JSON.stringify(b)
const normalize = path => process.platform === 'win32' ? path.toLowerCase() : path
const decode = bytes => new TextDecoder('utf-8', { fatal:true, ignoreBOM:true }).decode(bytes)
const json = data => Buffer.from(JSON.stringify(data,null,2) + '\n')
const ordered = values => [...values].sort()

// Setup files and optional backup templates; fixed names, no directory copy.
// The backup templates are delivery-only, never part of the runtime projection.
// Their aliases keep the manifest path grammar unchanged; an administrator may
// separately review and copy them to the actual systemd template names.
export const setupSources = Object.freeze([
  ['docs/LINUX-SERVER-SETUP.md','LINUX-SERVER-SETUP.md'],
  ['deploy/linux/install.sh','install.sh'],
  ['deploy/linux/preflight.sh','preflight.sh'],
  ['deploy/linux/uninstall.sh','uninstall.sh'],
  ['deploy/vod-automation.service','vod-automation.service'],
  ['deploy/vod-automation-backup-template.service','vod-automation-backup-template.service'],
  ['deploy/vod-automation-backup-template.timer','vod-automation-backup-template.timer']
].map(Object.freeze))
export const runtimeAliases = Object.freeze({
  'MANIFEST.json':'LINUX-RUNTIME-MANIFEST.json',
  'SBOM.json':'LINUX-RUNTIME-SBOM.json',
  'SHA256SUMS.txt':'LINUX-RUNTIME-SHA256SUMS.txt',
  'THIRD-PARTY-NOTICES.txt':'LINUX-RUNTIME-NOTICES.txt'
})
export const sourceFile = 'SOURCE-SHA256SUMS.txt'
export const instructionsFile = 'LINUX-DELIVERY.txt'
export const extraLinuxFiles = Object.freeze([
  ...setupSources.filter(([,path]) => path !== 'vod-automation.service').map(([,path])=>path),
  ...Object.values(runtimeAliases), sourceFile, instructionsFile
])

function safePath(path) {
  return typeof path === 'string' && path.length <= 512 && path.split('/').every(part =>
    /^[A-Za-z0-9_.-]+$/.test(part) && !['.','..'].includes(part) && !part.endsWith('.') &&
    !/^(?:con|prn|aux|nul|com[1-9]|lpt[1-9])(?:\.|$)/i.test(part))
}
function safeSource(path) {
  return safePath(path) && !path.toLowerCase().split('/').some(part =>
    ['.git','.legacy-local','.tools','.cache','node_modules','build','dist','data'].includes(part) ||
    (/^\.env(?:\.|$)/.test(part) && part !== '.env.example') ||
    /(?:^client_secret|^credentials|^config\.local\.json$|token.*\.json$)/i.test(part) ||
    /\.(?:pem|key|pfx|p12|sqlite(?:3)?|db|exe|zip|tar|gz|mp4|mkv|dpapi|aesgcm|credential-key)$/i.test(part))
}
async function canonicalDir(root) {
  const path = resolve(root)
  const st = await lstat(path)
  must(st.isDirectory() && !st.isSymbolicLink() && normalize(await realpath(path)) === normalize(path),
    'Noncanonical directory')
  must(!path.split(sep).some(p => p.toLowerCase()==='.legacy-local'), 'Protected directory')
  return path
}
async function plain(root, path) {
  must(safePath(path),'Unsafe path')
  let full = root
  const parts = path.split('/')
  for (let i=0;i<parts.length;i++) {
    full=join(full,parts[i])
    const st=await lstat(full)
    must(!st.isSymbolicLink() && (i===parts.length-1 ? st.isFile() && st.nlink===1 : st.isDirectory()),
      'Linked or nonregular file: '+path)
  }
  return full
}
function equalStat(a,b) {
  return a.dev===b.dev && a.ino===b.ino && a.size===b.size &&
    a.mtimeMs===b.mtimeMs && a.ctimeMs===b.ctimeMs && a.nlink===b.nlink
}
async function measure(root,path,cap,collect=false) {
  const full=await plain(root,path), before=await lstat(full)
  must(before.size<=cap,'File exceeds cap: '+path)
  const handle=await open(full,'r')
  try {
    const start=await handle.stat()
    must(equalStat(before,start),'File changed at open: '+path)
    const digest=createHash('sha256'), buffer=Buffer.alloc(64*1024), chunks=[]
    let bytes=0
    for (;;) {
      const {bytesRead}=await handle.read(buffer,0,buffer.length,null)
      if (!bytesRead) break
      bytes+=bytesRead
      must(bytes<=cap && bytes<=start.size,'File grew: '+path)
      digest.update(buffer.subarray(0,bytesRead))
      if(collect) chunks.push(Buffer.from(buffer.subarray(0,bytesRead)))
    }
    must(bytes===start.size && equalStat(start,await handle.stat()) &&
      equalStat(start,await lstat(await plain(root,path))),'File changed during read: '+path)
    return {bytes,sha256:digest.digest('hex'),...(collect?{raw:Buffer.concat(chunks)}:{})}
  } finally { await handle.close() }
}
export function parseSourceManifest(raw) {
  must(Buffer.isBuffer(raw) && raw.length>0 && raw.length<=4*MiB,'Invalid source manifest size')
  const value=decode(raw)
  must(value.endsWith('\n') && !value.includes('\r'),'Source manifest requires canonical LF rows')
  const result=new Map(), seen=new Set()
  let previous=''
  for(const row of value.slice(0,-1).split('\n')) {
    const match=/^([a-f0-9]{64})  (.+)$/.exec(row)
    must(match && safeSource(match[2]),'Unsafe source manifest row')
    const [,digest,path]=match
    must(path>previous && !seen.has(path.toLowerCase()) && result.size<10000,'Duplicate or unordered source path')
    previous=path; seen.add(path.toLowerCase()); result.set(path,digest)
  }
  return result
}
function git(root,args) {
  const env=Object.fromEntries(Object.entries(process.env).filter(([k])=>!/^GIT_(?:DIR|WORK_TREE|COMMON_DIR|INDEX_FILE|OBJECT_DIRECTORY|ALTERNATE_OBJECT_DIRECTORIES|CONFIG(?:_|$))/i.test(k)))
  return execFileSync('git',['--no-optional-locks','-c','core.fsmonitor=false','-c','core.untrackedCache=false',...args],{
    cwd:root,encoding:'buffer',windowsHide:true,maxBuffer:4*MiB,timeout:15000,env:{...env,GIT_OPTIONAL_LOCKS:'0'}
  })
}
function gitInventory(root,requireHead) {
  must(normalize(resolve(decode(git(root,['rev-parse','--show-toplevel'])).trim()))===normalize(root),'Not the Git source root')
  const commit=requireHead ? decode(git(root,['rev-parse','--verify','HEAD'])).trim() : null
  must(!requireHead || /^[a-f0-9]{40}$/.test(commit),'Exact Git HEAD required')
  must(git(root,['ls-files','--others','--exclude-standard','-z']).length===0,
    'Untracked source files present; review and track them before distribution')
  const raw=decode(git(root,['ls-files','--cached','-z']))
  must(raw.endsWith('\0'),'Invalid tracked inventory')
  const paths=ordered(raw.slice(0,-1).split('\0'))
  must(paths.length<=10000 && new Set(paths.map(p=>p.toLowerCase())).size===paths.length &&
    paths.every(safeSource),'Unsafe, duplicate or excessive tracked source inventory')
  const dirty=git(root,['status','--porcelain=v1','--untracked-files=no','-z']).length>0
  return { revision:{commit,dirty}, paths }
}
async function captureTracked(root,requireHead) {
  root=await canonicalDir(root)
  const before=gitInventory(root,requireHead)
  let total=0
  const rows=[]
  for(const path of before.paths) {
    const file=await measure(root,path,Math.min(32*MiB,256*MiB-total))
    total+=file.bytes
    rows.push(file.sha256+'  '+path+'\n')
  }
  must(same(before,gitInventory(root,requireHead)),'Source revision or inventory changed')
  const raw=Buffer.from(rows.join(''))
  const source=parseSourceManifest(raw)
  for(const [path] of setupSources) must(source.has(path),'Required setup source is not tracked: '+path)
  return {raw,sha256:hash(raw),revision:before.revision}
}
export function captureLinuxSource(root) { return captureTracked(root,true) }
// Inventory-only operation for unborn synthetic repositories; the build
// CLI always uses captureLinuxSource and requires a reviewed existing HEAD.
export function captureTrackedInventory(root) { return captureTracked(root,false) }
export async function verifyTrackedInventory(root,raw) {
  const actual=await captureTrackedInventory(root)
  must(actual.raw.equals(raw),'Source changed after manifest capture')
  return actual
}
export async function readFreeze(root,file,pin) {
  must(sha(pin),'Independent source pin required')
  must(typeof file==='string','Frozen source manifest required')
  const bytes=(await measure(await canonicalDir(dirname(resolve(file))),basename(file),4*MiB,true)).raw
  must(bytes.length<=4*MiB && hash(bytes)===pin,'Frozen source manifest hash mismatch')
  parseSourceManifest(bytes)
  const actual=await captureLinuxSource(root)
  must(actual.raw.equals(bytes),'Source changed after manifest capture')
  return actual
}
export async function collectSetup(root,raw,pin) {
  root=await canonicalDir(root)
  must(sha(pin) && hash(raw)===pin,'Frozen source pin mismatch')
  const source=parseSourceManifest(raw)
  const files=[]
  for(const [src,path] of setupSources) {
    const f=await measure(root,src,2*MiB,true)
    must(f.bytes>0 && source.get(src)===f.sha256,'Setup source differs from frozen manifest: '+src)
    if(path.endsWith('.sh') || path.endsWith('.service') || path.endsWith('.timer'))
      must(!f.raw.includes(13) && !f.raw.includes(0) && !f.raw.subarray(0,3).equals(Buffer.from([239,187,191])),
        'Script/unit must retain exact LF bytes: '+path)
    files.push({source:src,path,bytes:f.bytes,sha256:f.sha256,concludedLicense:null})
  }
  return files
}
function noticeAppend(files) {
  return Buffer.from('\n'+'='.repeat(72)+'\nLinux setup source inventory (license not concluded)\n'+
    'The following project files are included byte-for-byte; no additional license grant is asserted.\n'+
    'Bash, GNU utilities, systemd, util-linux flock and local account tools are external prerequisites, not bundled.\n'+
    files.map(f=>f.sha256+'  '+f.source+' -> '+f.path+'\n').join(''))
}
function deliveryInstructions(setup,runtime) {
  const rows=runtime.files.filter(f=>!Object.hasOwn(runtimeAliases,f.path)).map(f=>f.path)
  return Buffer.from([
    'Linux offline delivery — HOLD for native acceptance / release.',
    'Read LINUX-SERVER-SETUP.md. Its runtime bundle means the separate projection below.',
    'This delivery includes the setup files; the source guide describes the prior packer without them.',
    'The distribution root contains additional setup/evidence files and is NOT a valid --bundle input.',
    'After independent archive/signature and SHA256SUMS.txt verification, prepare a new empty, canonical',
    'root-owned runtime directory outside this distribution. No arbitrary paths, links or existing files.',
    'Copy ONLY these exact distribution files to the same relative paths (create plain web/dist/assets):',
    ...rows,
    'Copy these exact metadata aliases with the indicated destination names:',
    ...Object.entries(runtimeAliases).map(([path,alias])=>alias+' -> '+path),
    'Verify the independent runtime SHA256SUMS.txt pin from the reviewed delivery manifest:',
    setup.runtimeSumsSha256,
    'Check the projected complete checksum inventory, not only the hash of the list.',
    'Use the unchanged scripts from this distribution, passing the separate runtime tree as --bundle.',
    'Never pass the full distribution root to install.sh or preflight.sh; they intentionally refuse extras.',
    'Optional backup templates are delivery-only: vod-automation-backup-template.service and .timer.',
    'Only after separately reviewing and arming an exact installed encrypted backup binding may an',
    'administrator copy these as vod-automation-backup@.service and vod-automation-backup@.timer.',
    'The install scripts do not copy, enable, start, arm or tick those templates; no scheduler is created.',
    'Do not activate a service, generate keys, expose the management port or publish without separate approval.',
    'The unsigned candidate remains HOLD; this file does not establish trust or confer a license.',
    ''
  ].join('\n'))
}
function canonical(raw,label) {
  const value=JSON.parse(decode(raw))
  must(raw.equals(json(value)),'Noncanonical '+label)
  return value
}
const runtimeBase=['vod-core','vod-maintenance','vod-automation.service','README.md','FFMPEG.txt','THIRD-PARTY-NOTICES.txt','SBOM.json']
export async function verifyDelivery(stage,manifest,expectedSourceSha) {
  stage=await canonicalDir(stage)
  const setup=manifest.linuxSetup
  must(manifest.target==='linux-amd64' && manifest.schemaVersion===2 &&
    keys(setup,['schemaVersion','sourceSha256','files','runtimeSumsSha256']) &&
    setup.schemaVersion===1 && sha(setup.sourceSha256) && sha(setup.runtimeSumsSha256),
    'Missing or invalid Linux setup binding')
  if(expectedSourceSha!==undefined) must(sha(expectedSourceSha) && setup.sourceSha256===expectedSourceSha,'Stale delivery source pin')
  const sourceRaw=(await measure(stage,sourceFile,4*MiB,true)).raw
  must(hash(sourceRaw)===setup.sourceSha256,'Embedded source manifest differs')
  const source=parseSourceManifest(sourceRaw)
  must(Array.isArray(setup.files) && setup.files.length===setupSources.length,'Incomplete setup file inventory')
  for(let i=0;i<setupSources.length;i++) {
    const [src,path]=setupSources[i], item=setup.files[i]
    must(keys(item,['source','path','bytes','sha256','concludedLicense']) && item.source===src && item.path===path &&
      item.concludedLicense===null && sha(item.sha256) && item.sha256===source.get(src),'Invalid source/setup binding: '+path)
    const actual=await measure(stage,path,2*MiB,true)
    must(actual.bytes===item.bytes && actual.sha256===item.sha256 && actual.bytes>0,'Setup file changed: '+path)
    if(path.endsWith('.sh')||path.endsWith('.service')||path.endsWith('.timer'))
      must(!actual.raw.includes(13)&&!actual.raw.includes(0)&&!actual.raw.subarray(0,3).equals(Buffer.from([239,187,191])),'Invalid script/unit line endings')
  }
  const runtimeRaw=(await measure(stage,runtimeAliases['MANIFEST.json'],16*MiB,true)).raw
  const runtime=canonical(runtimeRaw,'runtime manifest')
  const {files:fullFiles,linuxSetup,...base}=manifest
  const {files:runtimeFiles,...runtimeMeta}=runtime
  must(same(base,runtimeMeta)&&Array.isArray(runtimeFiles),'Runtime metadata differs from delivery')
  must(runtime.target==='linux-amd64' && runtime.schemaVersion===2 && runtime.sbom?.path==='SBOM.json',
    'Invalid runtime projection manifest')
  const byPath=new Map(fullFiles.map(f=>[f.path,f]))
  const expected=ordered([...runtimeBase,...fullFiles.filter(f=>f.path.startsWith('web/dist/')).map(f=>f.path)])
  must(same(runtimeFiles.map(f=>f.path),expected),'Invalid runtime projection inventory')
  for(const f of runtimeFiles) {
    const mapped=runtimeAliases[f.path]??f.path
    const actual=byPath.get(mapped)
    must(actual && actual.bytes===f.bytes && actual.sha256===f.sha256,'Runtime projection differs: '+f.path)
  }
  const runtimeSums=(await measure(stage,runtimeAliases['SHA256SUMS.txt'],4*MiB,true)).raw
  const expectedSums=[...runtimeFiles,{path:'MANIFEST.json',sha256:hash(runtimeRaw)}]
    .sort((a,b)=>a.path<b.path?-1:a.path>b.path?1:0).map(f=>f.sha256+'  '+f.path+'\n').join('')
  must(hash(runtimeSums)===setup.runtimeSumsSha256 && runtimeSums.equals(Buffer.from(expectedSums)),'Runtime checksum projection differs')
  validateSBOM(canonical((await measure(stage,runtimeAliases['SBOM.json'],16*MiB,true)).raw,'runtime SBOM'),runtime)
  const notices=(await measure(stage,runtimeAliases['THIRD-PARTY-NOTICES.txt'],16*MiB,true)).raw
  const fullNotices=(await measure(stage,'THIRD-PARTY-NOTICES.txt',16*MiB,true)).raw
  must(fullNotices.equals(Buffer.concat([notices,noticeAppend(setup.files)])),'Linux setup notice inventory differs')
  const instructions=(await measure(stage,instructionsFile,2*MiB,true)).raw
  must(instructions.equals(deliveryInstructions(setup,runtime)),'Linux delivery instructions differ')
  return {sourceSha256:setup.sourceSha256,runtimeSumsSha256:setup.runtimeSumsSha256,releaseStatus:'HOLD'}
}

// Stage only from a frozen source, after the existing runtime-only bundle has
// been fully verified. The caller writes the final outer manifest/SBOM.
// All new files are exclusive; an interrupted staging tree is never reused.
export async function addDelivery(stage,sourceRoot,raw,pin,runtime) {
  stage=await canonicalDir(stage)
  sourceRoot=await canonicalDir(sourceRoot)
  const files=await collectSetup(sourceRoot,raw,pin)
  const service=files.find(f=>f.path==='vod-automation.service')
  must((await measure(stage,service.path,2*MiB)).sha256===service.sha256,'Staged service differs from frozen source')
  const setup={schemaVersion:1,sourceSha256:pin,files,
    runtimeSumsSha256:(await measure(stage,'SHA256SUMS.txt',4*MiB)).sha256}
  for(const f of files) {
    if(f.path===service.path) continue
    const actual=await measure(sourceRoot,f.source,2*MiB,true)
    must(actual.sha256===f.sha256,'Source changed during staging')
    await writeFile(join(stage,f.path),actual.raw,{flag:'wx'})
  }
  await writeFile(join(stage,sourceFile),raw,{flag:'wx'})
  await writeFile(join(stage,instructionsFile),deliveryInstructions(setup,runtime),{flag:'wx'})
  return setup
}
export function setupNotices(runtimeNotices,setup) {
  return Buffer.concat([runtimeNotices,noticeAppend(setup.files)])
}
