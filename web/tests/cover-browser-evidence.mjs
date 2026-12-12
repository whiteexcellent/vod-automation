// Offline build-input/output seals for one isolated cover browser run.
// These seals identify the local source and built artifacts, not a release.
import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { constants, createReadStream } from 'node:fs'
import { copyFile, lstat, mkdir, readFile, readdir, realpath, symlink, writeFile } from 'node:fs/promises'
import { basename, dirname, join, relative, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const root = resolve(fileURLToPath(new URL('../../',import.meta.url)))
const digest = bytes => createHash('sha256').update(bytes).digest('hex')
const sourceLimit = 32*1024*1024
const outputLimit = 64*1024*1024
const fileLimit = 2000

export async function coverWorkDir(input) {
  assert(input,'Unique cover browser work directory required')
  const work = await realpath(resolve(input))
  const cache = await realpath(join(root,'.cache'))
  assert.equal(dirname(work).toLowerCase(),cache.toLowerCase())
  assert.match(basename(work),/^cover-browser-w10-persistence-[a-z0-9-]+$/)
  return work
}

async function manifest(base, paths, cap, filter = () => true) {
  const files = []
  let totalBytes = 0
  async function walk(p) {
    const st = await lstat(p)
    assert(!st.isSymbolicLink(),'Unexpected symlink in cover build evidence: '+p)
    if (st.isDirectory()) {
      for (const entry of await readdir(p)) await walk(join(p,entry))
      return
    }
    assert(st.isFile(),'Unexpected nonregular build input/output: '+p)
    const path = relative(base,p).replaceAll('\\','/')
    assert(path && !path.startsWith('../'),'Manifest path escapes base')
    if (!filter(path)) return
    totalBytes += st.size
    assert(totalBytes <= cap && files.length < fileLimit,'Cover build evidence budget exceeded')
    const h = createHash('sha256')
    let bytes = 0
    for await (const chunk of createReadStream(p)) { h.update(chunk); bytes += chunk.length }
    const after = await lstat(p)
    assert(after.isFile() && !after.isSymbolicLink() && bytes===st.size && after.size===st.size &&
      after.mtimeMs===st.mtimeMs && after.ctimeMs===st.ctimeMs,'Build input/output changed while hashing: '+path)
    files.push({path,bytes,sha256:h.digest('hex')})
  }
  for (const p of paths) await walk(p)
  files.sort((a,b)=>a.path < b.path ? -1 : a.path > b.path ? 1 : 0)
  return {sha256:digest(JSON.stringify(files)),files,totalBytes}
}

export async function coverSourceManifest(base = root) {
  const paths = ['go.mod','go.sum','internal','cmd/vod-core','web/src','web/index.html',
    'web/package.json','web/package-lock.json','web/tsconfig.json','web/vite.config.ts',
    'web/tests/cover-browser.mjs','web/tests/cover-browser-evidence.mjs']
  try { if ((await lstat(join(base,'web/public'))).isDirectory()) paths.push('web/public') }
  catch (e) { if (e.code!=='ENOENT') throw e }
  return manifest(base,paths.map(p=>join(base,p)),sourceLimit,p=>!p.endsWith('_test.go'))
}
export function coverOutputManifest(work) {
  return manifest(work,[join(work,'vod-core.exe'),join(work,'web-dist')],outputLimit)
}
async function verifyDependencyLink(work,expected) {
  const link=join(work,'source','web','node_modules')
  assert((await lstat(link)).isSymbolicLink(),'Isolated pinned dependency link missing')
  assert.equal((await realpath(link)).toLowerCase(),expected.toLowerCase(),'Pinned dependency target changed')
  assert.equal((await realpath(join(root,'web','node_modules'))).toLowerCase(),expected.toLowerCase())
}
export async function verifyCoverBuild(work) {
  const sealed = JSON.parse(await readFile(join(work,'build-seal.json'),'utf8'))
  assert.equal(sealed.version,2)
  assert.equal(sealed.mode,'isolated-copy')
  await verifyDependencyLink(work,sealed.dependencyLink)
  assert.deepEqual(await coverSourceManifest(join(work,'source')),sealed.source,'Isolated build source changed since seal')
  // The running harness is outside the copied source tree; its exact bytes
  // must still be the ones included in the isolated build manifest.
  const runnerPaths=['web/tests/cover-browser.mjs','web/tests/cover-browser-evidence.mjs']
  const runner=await manifest(root,runnerPaths.map(p=>join(root,p)),sourceLimit)
  assert.deepEqual(runner.files,sealed.source.files.filter(f=>runnerPaths.includes(f.path)),'Browser harness changed since source copy')
  assert.deepEqual(await coverOutputManifest(work),sealed.output,'Build output changed since seal')
  return sealed
}

const main = process.argv[1] && (await realpath(resolve(process.argv[1]))).toLowerCase()===(await realpath(fileURLToPath(import.meta.url))).toLowerCase()
if (main) {
  const mode = process.argv[2], work = await coverWorkDir(process.argv[3])
  if (mode==='snapshot') {
    const entries = await readdir(work)
    assert.deepEqual(entries,[],'Snapshot requires a fresh empty work directory')
    const source = await coverSourceManifest()
    const copied=join(work,'source')
    await mkdir(copied)
    for (const entry of source.files) {
      const target=join(copied,entry.path)
      await mkdir(dirname(target),{recursive:true})
      await copyFile(join(root,entry.path),target,constants.COPYFILE_EXCL)
    }
    assert.deepEqual(await coverSourceManifest(copied),source,'Copied source differs from original manifest')
    assert.deepEqual(await coverSourceManifest(),source,'Live source changed while copying; no coherent isolated snapshot')
    // Use the existing pinned installation only; no package installation
    // or copying of the dependency tree. The Vite runner config loader
    // avoids writing a bundled temporary config into the linked directory.
    const dependencyLink=await realpath(join(root,'web','node_modules'))
    await symlink(dependencyLink,join(copied,'web','node_modules'),'junction')
    await verifyDependencyLink(work,dependencyLink)
    await writeFile(join(work,'build-input.json'),JSON.stringify({version:2,mode:'isolated-copy',source,dependencyLink},null,2)+'\n',{flag:'wx'})
    console.log('Cover isolated source SHA256='+source.sha256+' files='+source.files.length+' bytes='+source.totalBytes)
  } else if (mode==='seal') {
    const before = JSON.parse(await readFile(join(work,'build-input.json'),'utf8'))
    assert.equal(before.version,2)
    assert.equal(before.mode,'isolated-copy')
    await verifyDependencyLink(work,before.dependencyLink)
    const source = await coverSourceManifest(join(work,'source'))
    assert.deepEqual(source,before.source,'Isolated source changed during build')
    const output = await coverOutputManifest(work)
    assert(output.files.some(f=>f.path==='web-dist/index.html') && output.files.some(f=>f.path==='vod-core.exe'))
    await writeFile(join(work,'build-seal.json'),JSON.stringify({version:2,mode:'isolated-copy',source,dependencyLink:before.dependencyLink,output},null,2)+'\n',{flag:'wx'})
    console.log('Cover build seal source SHA256='+source.sha256+' output SHA256='+output.sha256+' files='+output.files.length+' bytes='+output.totalBytes)
  } else throw new Error('Use snapshot or seal with a unique work directory')
}
