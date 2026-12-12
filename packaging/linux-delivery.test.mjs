import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { execFileSync, spawnSync } from 'node:child_process'
import { cp, link, lstat, mkdir, mkdtemp, readFile, readdir, rm, symlink, writeFile } from 'node:fs/promises'
import { basename, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { gzipSync, gunzipSync } from 'node:zlib'
import test from 'node:test'
import { digest, finalizeLinuxDelivery, stageWeb, verifyBundle, writeManifest } from './bundle.mjs'
import { captureTrackedInventory, collectSetup, parseSourceManifest, runtimeAliases, setupSources, verifyTrackedInventory } from './linux-delivery.mjs'
import { entryMode, tarHeader, verifyArchive } from './linux-archive.mjs'
import { createSBOM, writeSBOM } from './sbom.mjs'
import { captureDist, verifyPackageInputs } from './release-evidence.mjs'

const root=fileURLToPath(new URL('../',import.meta.url))
const scratchRoot=join(root,'build')
const packer=join(root,'scripts/pack-linux.mjs')
const version='999.0.0', target='linux-amd64'
const name='vod-automation-studio-'+version+'-'+target
const revision={commit:'a'.repeat(40),dirty:true}
const hash=raw=>createHash('sha256').update(raw).digest('hex')
const json=data=>JSON.stringify(data,null,2)+'\n'
const opts=pin=>({requireSBOM:true,requireLinuxSetup:true,sourceSha256:pin})
const ordered=values=>[...values].sort()
async function scratch(t){
  await mkdir(scratchRoot,{recursive:true})
  const dir=await mkdtemp(join(scratchRoot,'linux-delivery-test-'))
  t.after(()=>rm(dir,{recursive:true,force:true}))
  return dir
}
async function put(dir,path,raw){
  const file=join(dir,path)
  await mkdir(resolve(file,'..'),{recursive:true})
  await writeFile(file,raw)
}
function git(dir,args){
  const env=Object.fromEntries(Object.entries(process.env).filter(([k])=>!/^GIT_/i.test(k)))
  return execFileSync('git',['--no-optional-locks','-c','core.fsmonitor=false','-c','core.autocrlf=false',...args],{
    cwd:dir,windowsHide:true,stdio:'pipe',timeout:15000,
    env:{...env,GIT_CONFIG_NOSYSTEM:'1',GIT_CONFIG_GLOBAL:process.platform==='win32'?'NUL':'/dev/null',GIT_OPTIONAL_LOCKS:'0'}
  })
}
async function sourceFixture(dir,gitRepo=false){
  await mkdir(dir)
  const paths=[]
  for(const [source] of setupSources){
    await put(dir,source,await readFile(join(root,source)))
    paths.push(source)
  }
  for(const [path,raw] of Object.entries({
    'go.sum':'synthetic go lock\n',
    'web/package-lock.json':'synthetic npm lock\n',
    'packaging/FFMPEG.txt':'synthetic external notice\n',
    '.gitignore':'ignored/\n'
  })){
    await put(dir,path,raw)
    paths.push(path)
  }
  if(gitRepo){
    git(dir,['init','--template=','--quiet'])
    git(dir,['add','--',...paths])
    // No commits, remote, hooks or host settings.
    const captured=await captureTrackedInventory(dir)
    return {...captured,paths}
  }
  const raw=Buffer.from((await Promise.all(paths.sort().map(async path=>await digest(join(dir,path))+'  '+path))).join('\n')+'\n')
  return {raw,sha256:hash(raw),paths}
}
function noticeBlock(heading){
  return ['='.repeat(72),heading,'','--- LICENSE ---','INERT SYNTHETIC NOTICE TEXT','']
}
function noticeFixture(){
  return [
    'VOD Automation Studio - third-party notices',
    'FFmpeg, FFprobe and WebView2 are external dependencies and are not distributed in this bundle.',
    'No project-level license file was found at build time; distribution rights require separate review.',
    '',
    ...noticeBlock('Go standard library and runtime (go1.27.5)'),
    ...noticeBlock('Go: example.org/dep@v1.0.0'),
    ...noticeBlock('npm: svelte@1.0.0 (MIT)'),
    ...noticeBlock('npm: vite@1.0.0 (MIT)')
  ].join('\n')
}
async function fixture(t,{full=true,tracked=false}={}){
  const home=await scratch(t), source=join(home,'source')
  const freeze=await sourceFixture(source,tracked)
  const sourceMap=parseSourceManifest(freeze.raw)
  const evidence=join(home,'evidence'), candidate=join(evidence,'candidate')
  const stage=join(candidate,name), web=join(evidence,'frozen-web')
  await mkdir(stage,{recursive:true})
  await put(web,'index.html','<script type="module" src="/assets/index-Abc123.js"></script>')
  await put(web,'assets/index-Abc123.js','export const synthetic=1;')
  await stageWeb(web,stage)
  for(const path of ['vod-core','vod-maintenance','README.md'])
    await put(stage,path,'INERT SYNTHETIC '+path)
  await put(stage,'vod-automation.service',await readFile(join(source,'deploy/vod-automation.service')))
  await put(stage,'FFMPEG.txt',await readFile(join(source,'packaging/FFMPEG.txt')))
  await put(stage,'THIRD-PARTY-NOTICES.txt',noticeFixture())
  const module='github.com/whiteexcellent/vod-automation'
  const details={
    target,version,webBuild:'prebuilt',node:'v24.19.0',installer:false,sourceRevision:revision,
    inputLocks:Object.fromEntries(['go.sum','web/package-lock.json'].map(p=>[p,sourceMap.get(p)])),
    binaries:['vod-core','vod-maintenance'].map(file=>({
      file,entrypoint:module+'/cmd/'+file,go:'go1.27.5',
      mainModule:{module,version:'(devel)',integrity:null},
      dependencies:[{module:'example.org/dep',version:'v1.0.0',integrity:'h1:YWJjZA=='}]
    })),
    notices:{projectLicenseFound:false,missingText:[]}
  }
  const dep=(name,scope)=>({
    path:'node_modules/'+name,version:'1.0.0',scope,optional:false,
    lockIntegrity:null,lockDeclaredLicense:'MIT',name,declaredLicense:'MIT',concludedLicense:null
  })
  const npm={installed:[dep('svelte','runtime-lock-graph'),dep('vite','build/dev-only')],absentOptional:[]}
  await writeSBOM(stage,createSBOM(details,npm))
  const runtime=await writeManifest(stage,details)
  if(full)await finalizeLinuxDelivery(stage,details,npm,source,freeze.raw,freeze.sha256)
  return {home,source,freeze,stage,web,evidence,candidate,details,npm,runtime,
    archive:stage+'.tar.gz',sums:stage+'-SHA256SUMS.txt',
    verify(){return verifyBundle(stage,target,version,opts(freeze.sha256))}
  }
}
async function rewriteOuter(stage,update){
  const path=join(stage,'MANIFEST.json'), manifest=JSON.parse(await readFile(path,'utf8'))
  await update(manifest)
  await writeFile(path,json(manifest))
  const files=[...manifest.files,{path:'MANIFEST.json',sha256:await digest(path)}]
    .sort((a,b)=>a.path<b.path?-1:a.path>b.path?1:0)
  await writeFile(join(stage,'SHA256SUMS.txt'),files.map(f=>f.sha256+'  '+f.path+'\n').join(''))
}
async function updateFile(stage,path,raw){
  await writeFile(join(stage,path),raw)
  await rewriteOuter(stage,manifest=>{
    const f=manifest.files.find(f=>f.path===path)
    f.bytes=Buffer.byteLength(raw);f.sha256=hash(raw)
  })
}
function runPacker(f,verifyOnly=false,pin=f.freeze.sha256){
  return execFileSync(process.execPath,[packer,...(verifyOnly?['--verify']:[]),f.stage,f.archive,pin],
    {windowsHide:true,stdio:'pipe',timeout:30000})
}
async function archiveEntries(f){
  const manifest=await f.verify()
  const entries=[...manifest.files]
  for(const path of ['MANIFEST.json','SHA256SUMS.txt']){
    const raw=await readFile(join(f.stage,path))
    entries.push({path,bytes:raw.length,sha256:hash(raw)})
  }
  return entries.sort((a,b)=>a.path<b.path?-1:a.path>b.path?1:0)
}
async function projectRuntime(f){
  const runtime=join(f.home,'runtime-projection')
  await mkdir(runtime)
  for(const file of f.runtime.files){
    const source=runtimeAliases[file.path]??file.path
    await put(runtime,file.path,await readFile(join(f.stage,source)))
  }
  for(const path of ['MANIFEST.json','SHA256SUMS.txt'])
    await put(runtime,path,await readFile(join(f.stage,runtimeAliases[path])))
  return runtime
}

test('new delivery binds all seven exact source files and retains runtime-only compatibility',async t=>{
  const f=await fixture(t)
  const manifest=await f.verify()
  assert.equal(manifest.linuxSetup.sourceSha256,f.freeze.sha256)
  assert.equal(manifest.linuxSetup.files.length,7)
  assert.deepEqual(manifest.linuxSetup.files.map(file=>[file.source,file.path]),setupSources)
  for(const entry of manifest.linuxSetup.files){
    assert.equal(entry.concludedLicense,null)
    assert.deepEqual(await readFile(join(f.stage,entry.path)),await readFile(join(f.source,entry.source)))
    assert.equal(entry.sha256,parseSourceManifest(f.freeze.raw).get(entry.source))
  }
  const sbom=JSON.parse(await readFile(join(f.stage,'SBOM.json'),'utf8'))
  assert.deepEqual(sbom.linuxSetup,manifest.linuxSetup)
  assert.ok(sbom.externalPrerequisites.some(dep=>dep.name==='systemd'&&!dep.bundled))
  assert.ok(sbom.externalPrerequisites.every(dep=>!dep.bundled))
  const notices=await readFile(join(f.stage,'THIRD-PARTY-NOTICES.txt'),'utf8')
  for(const entry of manifest.linuxSetup.files)assert.ok(notices.includes(entry.sha256+'  '+entry.source+' -> '+entry.path))
  const projected=await projectRuntime(f)
  assert.deepEqual(await verifyBundle(projected,target,version,{requireSBOM:true}),f.runtime)
  assert.equal(await digest(join(projected,'SHA256SUMS.txt')),manifest.linuxSetup.runtimeSumsSha256)
  assert.ok(!(await readdir(projected)).includes('install.sh'))
  for (const name of ['vod-automation-backup-template.service','vod-automation-backup-template.timer']) {
    assert.ok(!(await readdir(projected)).includes(name), 'optional backup templates must stay out of the installable runtime projection')
    assert.ok((await readdir(f.stage)).includes(name))
  }
  const instructions = await readFile(join(f.stage,'LINUX-DELIVERY.txt'),'utf8')
  assert.match(instructions,/separately reviewing and arming an exact installed encrypted backup binding/)
  assert.match(instructions,/do not copy, enable, start, arm or tick/)
})

test('Git-tracked source freeze excludes ignored files and refuses untracked/source drift',async t=>{
  const dir=await scratch(t), source=join(dir,'synthetic-source')
  const freeze=await sourceFixture(source,true)
  const files=parseSourceManifest(freeze.raw)
  assert.deepEqual(ordered(files.keys()),ordered(freeze.paths))
  await put(source,'ignored/secret.json','INERT IGNORED FIXTURE')
  assert.equal((await verifyTrackedInventory(source,freeze.raw)).sha256,freeze.sha256)
  await put(source,'untracked.sh','INERT UNTRACKED FIXTURE')
  await assert.rejects(captureTrackedInventory(source),/Untracked source files present/)
  await rm(join(source,'untracked.sh'))
  await put(source,'go.sum','modified same source manifest\n')
  await assert.rejects(verifyTrackedInventory(source,freeze.raw),/Source changed after manifest capture/)
  await put(source,'deploy/linux/install.sh','changed after freeze')
  await assert.rejects(collectSetup(source,freeze.raw,freeze.sha256),/Setup source differs/)
})

test('missing tracked setup source and tracked credential path fail closed',async t=>{
  const dir=await scratch(t), source=join(dir,'synthetic-source')
  const freeze=await sourceFixture(source,true)
  await rm(join(source,'deploy/linux/uninstall.sh'))
  await assert.rejects(verifyTrackedInventory(source,freeze.raw),/ENOENT/)
  await put(source,'deploy/linux/uninstall.sh',await readFile(join(root,'deploy/linux/uninstall.sh')))
  await put(source,'credentials.json','INERT SECRET-NAMED FIXTURE')
  git(source,['add','--','credentials.json'])
  await assert.rejects(captureTrackedInventory(source),/Unsafe, duplicate or excessive tracked source inventory/)
})

test('missing or stale Linux delivery rejected by strict verifier and packer',async t=>{
  const f=await fixture(t,{full:false})
  assert.equal((await verifyBundle(f.stage,target,version)).schemaVersion,2)
  await assert.rejects(f.verify(),/Linux delivery and independent source pin required/)
  assert.throws(()=>runPacker(f),/Linux delivery and independent source pin required/)
  assert.equal((await readdir(f.candidate)).length,1)
})

test('missing, changed, extra executable or secret-named file are rejected',async t=>{
  const f=await fixture(t)
  const script=join(f.stage,'install.sh'), original=await readFile(script)
  await rm(script)
  await assert.rejects(f.verify(),/Missing distribution files/)
  await writeFile(script,Buffer.alloc(original.length,65))
  await assert.rejects(f.verify(),/manifest file\/hash mismatch/)
  await writeFile(script,original)
  for(const path of ['extra.sh','token.json','Install.sh']){
    if(path==='Install.sh'&&process.platform==='win32')continue
    await put(f.stage,path,'INERT UNEXPECTED')
    await assert.rejects(f.verify(),/Unexpected file/)
    await rm(join(f.stage,path))
  }
  await f.verify()
})

test('self-consistent outer hashes do not bypass source/setup, SBOM or notice binding',async t=>{
  const f=await fixture(t)
  await updateFile(f.stage,'preflight.sh',Buffer.from('INERT CHANGED SCRIPT'))
  await assert.rejects(f.verify(),/Setup file changed/)
  const g=await fixture(t)
  const sbom=JSON.parse(await readFile(join(g.stage,'SBOM.json'),'utf8'))
  sbom.linuxSetup.files[0].sha256='b'.repeat(64)
  await updateFile(g.stage,'SBOM.json',json(sbom))
  await assert.rejects(g.verify(),/Linux setup source inventory differs/)
  const h=await fixture(t)
  const notices=await readFile(join(h.stage,'THIRD-PARTY-NOTICES.txt'),'utf8')
  await updateFile(h.stage,'THIRD-PARTY-NOTICES.txt',notices.replace('Linux setup source inventory','Other inventory'))
  await assert.rejects(h.verify(),/Linux setup notice inventory differs/)
})

test('source manifest tamper, stale independent pin and runtime projection tamper are refused',async t=>{
  const f=await fixture(t)
  await assert.rejects(verifyBundle(f.stage,target,version,opts('b'.repeat(64))),/Stale delivery source pin/)
  await updateFile(f.stage,'SOURCE-SHA256SUMS.txt',Buffer.from('a'.repeat(64)+'  go.sum\n'))
  await assert.rejects(f.verify(),/Embedded source manifest differs/)
  const g=await fixture(t)
  await updateFile(g.stage,runtimeAliases['SHA256SUMS.txt'],'a'.repeat(64)+'  vod-core\n')
  await assert.rejects(g.verify(),/Runtime checksum projection differs/)
})

test('junction source ancestor and hardlinked setup payload are refused',async t=>{
  const f=await fixture(t)
  const outside=join(f.home,'outside-scripts'), scripts=join(f.source,'deploy/linux')
  await cp(scripts,outside,{recursive:true})
  await rm(scripts,{recursive:true})
  await symlink(outside,scripts,process.platform==='win32'?'junction':'dir')
  await assert.rejects(collectSetup(f.source,f.freeze.raw,f.freeze.sha256),/Linked or nonregular file/)
  const script=join(f.stage,'uninstall.sh'), external=join(f.home,'outside-uninstall')
  await writeFile(external,await readFile(script))
  await rm(script)
  await link(external,script)
  await assert.rejects(f.verify(),/linked or non-regular/i)
})

test('strict archive verifier rejects traversal, duplicate names and noncanonical types before extraction',async t=>{
  const f=await fixture(t)
  runPacker(f)
  const entries=await archiveEntries(f)
  const result=await verifyArchive(f.archive,name,entries)
  assert.equal(result.releaseStatus,'HOLD')
  assert.equal(result.files,entries.length)
  const original=await readFile(f.archive), tar=gunzipSync(original)
  assert.equal(result.archiveSha256,hash(original))
  assert.equal(result.archiveBytes,original.length)
  const first=entries[0], second=entries[1]
  const secondOffset=512+Math.ceil(first.bytes/512)*512
  function recalcHeader(h){h.fill(32,148,156);h.write(h.reduce((a,b)=>a+b,0).toString(8).padStart(6,'0')+'\0 ',148,8,'ascii')}
  const traversal=Buffer.from(tar)
  const firstHeader=traversal.subarray(0,512)
  firstHeader.fill(0,0,100);firstHeader.fill(0,345,500);firstHeader.write(name+'/../outside',0)
  recalcHeader(firstHeader)
  await writeFile(f.archive,gzipSync(traversal))
  await assert.rejects(verifyArchive(f.archive,name,entries),/Unexpected header\/path\/order/)
  const duplicate=Buffer.from(tar)
  tarHeader(name+'/'+first.path,second.bytes,entryMode(second.path)).copy(duplicate,secondOffset)
  await writeFile(f.archive,gzipSync(duplicate))
  await assert.rejects(verifyArchive(f.archive,name,entries),/Unexpected header\/path\/order/)
  const linked=Buffer.from(tar), h=linked.subarray(0,512)
  h[156]=50;h.write('outside',157);recalcHeader(h)
  await writeFile(f.archive,gzipSync(linked))
  await assert.rejects(verifyArchive(f.archive,name,entries),/Unexpected header\/path\/order/)
  await writeFile(f.archive,gzipSync(Buffer.concat([tar,Buffer.from('EXTRA')])))
  await assert.rejects(verifyArchive(f.archive,name,entries),/Extra archive entry or trailing data/)
  await writeFile(f.archive,Buffer.concat([original,Buffer.alloc(512)]))
  await assert.rejects(verifyArchive(f.archive,name,entries),/Unconsumed compressed bytes/)
  await writeFile(f.archive,original)
  assert.match(runPacker(f,true).toString(),/release HOLD/)
  assert.throws(()=>runPacker(f,true,'a'.repeat(64)),/Stale delivery source pin/)
})

test('archive payload change and truncated terminator are rejected',async t=>{
  const f=await fixture(t)
  runPacker(f)
  const entries=await archiveEntries(f), original=gunzipSync(await readFile(f.archive))
  const changed=Buffer.from(original)
  changed[512]^=1
  await writeFile(f.archive,gzipSync(changed))
  await assert.rejects(verifyArchive(f.archive,name,entries),/Archive payload hash mismatch/)
  await writeFile(f.archive,gzipSync(original.subarray(0,original.length-512)))
  await assert.rejects(verifyArchive(f.archive,name,entries),/Truncated archive/)
})

test('archive alias is refused before hashing or decompression',async t=>{
  const f=await fixture(t)
  runPacker(f)
  const entries=await archiveEntries(f)
  const outside=join(f.home,'outside-archive')
  await link(f.archive,outside)
  await assert.rejects(verifyArchive(f.archive,name,entries),/Unsafe archive file/)
  assert.throws(()=>runPacker(f,true),/Unsafe archive file/)
})

test('preserved release verifier accepts the integrated synthetic unsigned evidence only as HOLD',async t=>{
  const f=await fixture(t)
  runPacker(f)
  const extracted=join(f.evidence,'independent-extraction')
  await cp(f.stage,extracted,{recursive:true,force:false,errorOnExist:true})
  const distRaw=await captureDist(f.web)
  const plan={
    schema:1,target,version,revision,
    source:{path:'source-before.sha256',sha256:f.freeze.sha256},
    dist:{path:'web-dist.sha256',sha256:hash(distRaw),root:'frozen-web'},
    bundle:{path:'candidate/'+name,manifestSha256:await digest(join(f.stage,'MANIFEST.json'))},
    extracted:'independent-extraction',releaseSumsSha256:await digest(f.sums),signature:{mode:'unsigned'}
  }
  const result=await verifyPackageInputs(f.evidence,plan,f.freeze.raw,distRaw)
  assert.equal(result.releaseStatus,'HOLD')
  assert.deepEqual(result.artifacts.map(a=>a.status),['update-signature-absent'])
  assert.equal(result.notices.redistribution,'not-established')
  await assert.rejects(verifyBundle(f.stage,target,version,opts('0'.repeat(64))),/Stale delivery source pin/)
})

test('unchanged Linux preflight accepts only the separately projected runtime tree',async t=>{
  const f=await fixture(t)
  const runtime=await projectRuntime(f)
  const host=join(f.home,'fixture-host')
  for(const dir of ['opt','etc/systemd/system','var/lib','usr/bin','usr/sbin'])await mkdir(join(host,dir),{recursive:true})
  for(const path of ['usr/bin/systemctl','usr/bin/systemd-analyze','usr/bin/getent','usr/bin/flock',
    'usr/sbin/useradd','usr/sbin/groupadd','usr/sbin/nologin','usr/bin/passwd','usr/bin/ffmpeg','usr/bin/ffprobe'])
    await put(host,path,'INERT NEVER EXECUTE')
  await put(host,'etc/passwd','')
  await put(host,'etc/group','')
  const bash=process.env.VOD_TEST_BASH||(process.platform==='win32'?'C:\\Program Files\\Git\\bin\\bash.exe':'/bin/bash')
  const posix=p=>process.platform==='win32'?p.replace(/^([A-Za-z]):[\\/]/,(_,drive)=>'/'+drive.toLowerCase()+'/').replaceAll('\\','/'):p
  const args=['--noprofile','--norc',posix(join(f.stage,'preflight.sh')),'--dry-run','--root',posix(host),'--bundle']
  const pin=await digest(join(runtime,'SHA256SUMS.txt'))
  const env=Object.fromEntries(Object.entries(process.env).filter(([key])=>!/^(?:BASH_ENV|ENV|CDPATH|SHELLOPTS|BASHOPTS)$/i.test(key)))
  const run=bundle=>spawnSync(bash,[...args,posix(bundle),'--sums-sha256',pin],{
    cwd:f.home,windowsHide:true,encoding:'utf8',timeout:30000,env
  })
  const good=run(runtime)
  assert.ifError(good.error)
  assert.equal(good.status,0,good.stdout+good.stderr)
  assert.match(good.stdout,/PASS read-only preflight/)
  const wrong=run(f.stage)
  assert.ifError(wrong.error)
  assert.equal(wrong.status,1,wrong.stdout+wrong.stderr)
  assert.match(wrong.stderr,/Unexpected bundle entry/)
  assert.deepEqual(await readdir(join(host,'opt')),[])
})
