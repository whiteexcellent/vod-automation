import assert from 'node:assert/strict'
import { createHash, generateKeyPairSync, sign } from 'node:crypto'
import { crc32, deflateRawSync, gzipSync } from 'node:zlib'
import { execFileSync } from 'node:child_process'
import { mkdir, mkdtemp, readFile, writeFile, cp, rm, symlink, link } from 'node:fs/promises'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import test from 'node:test'
import { captureInventory, captureDist, captureGitInventory, captureSource, parseSums, verifyInventory, verifyGitInventory, verifyPackageInputs, readFrozenArtifacts } from './release-evidence.mjs'
import { createSBOM, writeSBOM } from './sbom.mjs'
import { finalizeLinuxDelivery, stageWeb, writeManifest } from './bundle.mjs'
import { setupSources } from './linux-delivery.mjs'
import { entryMode, tarHeader } from './linux-archive.mjs'
import { verifyWindowsZip } from './windows-archive.mjs'
import { verifyWindowsCandidate } from './ci-windows-delivery.mjs'

const hash = raw => createHash('sha256').update(raw).digest('hex')
const json = data => JSON.stringify(data, null, 2) + '\n'
const build = fileURLToPath(new URL('../build/', import.meta.url))
const version = '999.0.0'
const revision = { commit: 'a'.repeat(40), dirty: true }
const sumRows = items => Buffer.from(items.map(([path, data]) => hash(data) + '  ' + path).sort((a,b) => {
  const x = a.slice(66), y = b.slice(66)
  return x < y ? -1 : x > y ? 1 : 0
}).join('\n') + '\n')

async function scratch(t) {
  await mkdir(build, { recursive: true })
  const root = await mkdtemp(join(build, 'release-evidence-test-'))
  // This exact directory is created by this test only; no release files.
  t.after(() => rm(root, { recursive: true, force: true }))
  return root
}

async function webFixture(root) {
  await mkdir(join(root, 'assets'), { recursive: true })
  await writeFile(join(root, 'index.html'), '<script type="module" src="/assets/index-Abc123.js"></script>')
  await writeFile(join(root, 'assets/index-Abc123.js'), 'export const synthetic = 1;')
}

// Small, inert archive fixtures. No real build, native installer, extraction
// or archive-controlled writes. ZIP headers mirror the seekable ZIP32 writer.
async function archiveFixtureEntries(stage) {
  const manifest=JSON.parse(await readFile(join(stage,'MANIFEST.json'),'utf8'))
  const paths=[...manifest.files.map(f=>f.path),'MANIFEST.json','SHA256SUMS.txt'].sort()
  return Promise.all(paths.map(async path=>{
    const raw=await readFile(join(stage,path))
    return {path,raw,bytes:raw.length,sha256:hash(raw)}
  }))
}
function tarFixture(name,entries) {
  return gzipSync(Buffer.concat([...entries.flatMap(e=>[
    tarHeader(name+'/'+e.path,e.raw.length,entryMode(e.path)),e.raw,
    Buffer.alloc((512-e.raw.length%512)%512)
  ]),Buffer.alloc(1024)]))
}
function zipFixture(entries, {stored=false,extraPacked=false}={}) {
  const local=[],central=[]
  let offset=0
  for (const e of entries) {
    const name=Buffer.from(e.path), compressed=stored?e.raw:deflateRawSync(e.raw), crc=crc32(e.raw)
    const data=extraPacked?Buffer.concat([compressed,Buffer.from('EXTRA')]):compressed
    const h=Buffer.alloc(30), c=Buffer.alloc(46), method=stored?0:8
    h.writeUInt32LE(0x04034b50,0); h.writeUInt16LE(20,4);h.writeUInt16LE(method,8)
    h.writeUInt16LE(33,12); h.writeUInt32LE(crc,14);h.writeUInt32LE(data.length,18)
    h.writeUInt32LE(e.raw.length,22);h.writeUInt16LE(name.length,26)
    c.writeUInt32LE(0x02014b50,0);c.writeUInt16LE(20,4);c.writeUInt16LE(20,6)
    c.writeUInt16LE(method,10);c.writeUInt16LE(33,14);c.writeUInt32LE(crc,16)
    c.writeUInt32LE(data.length,20);c.writeUInt32LE(e.raw.length,24);c.writeUInt16LE(name.length,28)
    c.writeUInt32LE(offset,42)
    local.push(h,name,data);central.push(c,name);offset+=h.length+name.length+data.length
  }
  const cd=Buffer.concat(central),end=Buffer.alloc(22)
  end.writeUInt32LE(0x06054b50,0);end.writeUInt16LE(entries.length,8);end.writeUInt16LE(entries.length,10)
  end.writeUInt32LE(cd.length,12);end.writeUInt32LE(offset,16)
  return Buffer.concat([...local,cd,end])
}
// Header-only inert bytes, deliberately not a runnable installer.
function peHeaderFixture() {
  const raw=Buffer.alloc(528),offset=64,optionalBytes=224,table=offset+24+optionalBytes
  raw.writeUInt16LE(0x5a4d,0);raw.writeUInt32LE(offset,60)
  raw.writeUInt32LE(0x4550,offset);raw.writeUInt16LE(0x14c,offset+4);raw.writeUInt16LE(1,offset+6)
  raw.writeUInt16LE(optionalBytes,offset+20);raw.writeUInt16LE(2,offset+22);raw.writeUInt16LE(0x10b,offset+24)
  raw.writeUInt32LE(16,table+16);raw.writeUInt32LE(512,table+20)
  return raw
}

async function fixture(t, target = 'windows-amd64', transform = () => {}, options = {}) {
  const reviewed = options.reviewed === true
  const fullLinux = target === 'linux-amd64' && (reviewed || options.fullLinux === true)
  const candidateRevision = { ...revision, dirty: !reviewed }
  const home = await scratch(t)
  const root = join(home, 'evidence')
  await mkdir(root)
  const web = join(root, 'web-fixture')
  await webFixture(web)
  const distRaw = await captureDist(web)
  const name = 'vod-automation-studio-' + version + '-' + target
  const stage = join(root, 'candidate', name)
  const extracted = join(root, 'independent-extraction')
  await mkdir(stage, { recursive: true })
  await stageWeb(web, stage)
  const installer = target === 'windows-amd64'
  const binaryNames = installer
    ? ['vod-core.exe','vod-maintenance.exe','vod-tray.exe','vod-studio.exe']
    : ['vod-core','vod-maintenance']
  const sourceItems = [
    ['go.sum',reviewed?'example.org/dep v1.0.0 h1:YWJjZA==\n':'synthetic go lock'],
    ['web/package-lock.json',reviewed?json({lockfileVersion:3,packages:{'':{name:'synthetic'},
      'node_modules/svelte':{version:'1.0.0',license:'MIT'},'node_modules/vite':{version:'1.0.0',license:'MIT',dev:true}}}):'synthetic npm lock'],
    ['packaging/FFMPEG.txt','synthetic external dependency notice']
  ]
  if (installer) sourceItems.push(['desktop/go.sum',reviewed?'example.org/dep v1.0.0 h1:YWJjZA==\n':'synthetic desktop lock'])
  if (reviewed) sourceItems.push(['LICENSE','INERT SYNTHETIC PROJECT LICENSE FIXTURE\n'])
  const sourceRoot = join(home,'synthetic-source')
  if (fullLinux) for (const [path] of setupSources) sourceItems.push([path,'INERT SYNTHETIC '+path+'\n'])
  options.transformSource?.(sourceItems)
  if (fullLinux) for (const [path,content] of sourceItems) {
    const dest = join(sourceRoot,path)
    await mkdir(join(dest,'..'),{recursive:true}); await writeFile(dest,content)
  }
  const sourceRaw = sumRows(sourceItems)
  const source = parseSums(sourceRaw)
  const locks = ['go.sum','web/package-lock.json', ...(installer ? ['desktop/go.sum'] : [])]
  const module = 'github.com/whiteexcellent/vod-automation'
  const details = {
    target, version, webBuild: reviewed?'fresh':'prebuilt', node: 'v24.19.0', installer, sourceRevision: {...candidateRevision},
    inputLocks: Object.fromEntries(locks.map(path => [path, source.get(path)])),
    binaries: binaryNames.map(file => {
      const program = file.replace(/\.exe$/, '')
      return {
        file, entrypoint: module + (program === 'vod-studio' ? '/desktop' : '/cmd/' + program), go: 'go1.27.5',
        mainModule: { module: module + (program === 'vod-studio' ? '/desktop' : ''), version: '(devel)', integrity: null },
        dependencies: [{ module: 'example.org/dep', version: 'v1.0.0', integrity: 'h1:YWJjZA==' }]
      }
    }),
    notices: { projectLicenseFound: reviewed, missingText: reviewed?[]:[{ dependency: 'svelte@1.0.0', declaredLicense: 'MIT' }] }
  }
  const dep = (name, scope) => ({
    path: 'node_modules/' + name, version: '1.0.0', scope, optional: false,
    lockIntegrity: null, lockDeclaredLicense: 'MIT', name, declaredLicense: 'MIT', concludedLicense: null
  })
  const block = heading => ['='.repeat(72), heading, '', '--- LICENSE ---', 'INERT SYNTHETIC NOTICE TEXT', '']
  let notice = [
    'VOD Automation Studio - third-party notices',
    'FFmpeg, FFprobe and WebView2 are external dependencies and are not distributed in this bundle.',
    ...(reviewed?[]:['No project-level license file was found at build time; distribution rights require separate review.']),
    '',
    ...(reviewed?['='.repeat(72),'Project-provided license/notice files','','--- LICENSE ---','INERT SYNTHETIC PROJECT LICENSE FIXTURE','']:[]),
    ...block('Go standard library and runtime (go1.27.5)'),
    ...block('Go: example.org/dep@v1.0.0'),
    ...(reviewed?block('npm: svelte@1.0.0 (MIT)'):['='.repeat(72),
    'npm: svelte@1.0.0 (declared: MIT)',
    'The installed locked package omits a standalone license/notice file.',
    'Determine whether its code is included and obtain the original notice before public redistribution.',
    '']),
    ...block('npm: vite@1.0.0 (MIT)'),
    ...(installer ? block('NSIS installer runtime (3.13)') : [])
  ].join('\n') + '\n'
  const altered = transform(details, notice)
  if (typeof altered === 'string') notice = altered
  for (const file of [...binaryNames, ...(installer ? ['README.txt'] : ['README.md','vod-automation.service'])])
    await writeFile(join(stage, file), 'INERT SYNTHETIC, NOT AN EXECUTABLE: ' + file)
  if (fullLinux) await writeFile(join(stage,'vod-automation.service'),await readFile(join(sourceRoot,'deploy/vod-automation.service')))
  await writeFile(join(stage, 'FFMPEG.txt'), sourceItems[2][1])
  await writeFile(join(stage, 'THIRD-PARTY-NOTICES.txt'), notice)
  const npm = {
    installed: [dep('svelte','runtime-lock-graph'),dep('vite','build/dev-only')], absentOptional: []
  }
  await writeSBOM(stage, createSBOM(details,npm))
  await writeManifest(stage, details)
  if (fullLinux) await finalizeLinuxDelivery(stage,details,npm,sourceRoot,sourceRaw,hash(sourceRaw))
  await cp(stage, extracted, { recursive: true, force: false, errorOnExist: true })
  const files = installer ? [name + '.zip', name + '-setup.exe'] : [name + '.tar.gz']
  const artifactRoot = join(root, 'candidate')
  const artifactItems = files.map(file => [file, 'INERT SYNTHETIC, NOT AN ARCHIVE OR EXE: ' + file])
  if (fullLinux || reviewed) {
    const entries = await archiveFixtureEntries(stage)
    artifactItems[0][1] = fullLinux ? tarFixture(name,entries) : zipFixture(entries)
  }
  if (reviewed && installer) artifactItems[1][1]=peHeaderFixture()
  for (const [file, content] of artifactItems) await writeFile(join(artifactRoot, file), content)
  const sums = sumRows(artifactItems), sumsPath = join(artifactRoot, name + '-SHA256SUMS.txt')
  await writeFile(sumsPath, sums)
  const plan = {
    schema: reviewed?2:1, target, version, revision: {...candidateRevision},
    source: { path: 'source-before.sha256', sha256: hash(sourceRaw) },
    dist: { path: 'web-dist.sha256', sha256: hash(distRaw), root: 'web-fixture' },
    bundle: { path: 'candidate/' + name, manifestSha256: hash(await readFile(join(stage, 'MANIFEST.json'))) },
    extracted: 'independent-extraction', releaseSumsSha256: hash(sums), signature: { mode: 'unsigned' }
  }
  await writeFile(join(root, plan.source.path), sourceRaw)
  await writeFile(join(root, plan.dist.path), distRaw)
  if (reviewed) {
    for (const [path,content] of sourceItems.filter(([p])=>locks.includes(p)||p==='LICENSE')) {
      const dest = join(root,'source-locks',path)
      await mkdir(join(dest,'..'),{recursive:true}); await writeFile(dest,content)
    }
    await mkdir(join(root,'reviews'))
    const reviews=[]
    for (const kind of ['license','sbom','secret-scan','security']) {
      const path='reviews/'+kind+'.txt', content='INERT SYNTHETIC '+kind+' REVIEW ONLY'
      await writeFile(join(root,path),content)
      reviews.push({kind,reviewer:'synthetic-reviewer',status:'pass',report:{path,sha256:hash(content)}})
    }
    const record=json({schema:1,target,version,sourceSha256:plan.source.sha256,distSha256:plan.dist.sha256,
      bundleManifestSha256:plan.bundle.manifestSha256,releaseSumsSha256:plan.releaseSumsSha256,reviews})
    await writeFile(join(root,'reviews/record.json'),record)
    plan.review={path:'reviews/record.json',sha256:hash(record)}
  }
  return {
    home, root, stage, extracted, files, artifactRoot, sumsPath, plan, sourceRaw, distRaw,
    check(keyFile) { return verifyPackageInputs(root, plan, sourceRaw, distRaw, keyFile) }
  }
}

test('checksum rows reject traversal, duplicate/case aliases, malformed hashes and extra fields', () => {
  const row = 'a'.repeat(64) + '  '
  for (const text of [
    row + '../x\n', row + '/absolute\n', row + 'C:/x\n', row + 'dir\\x\n',
    row + 'x\n' + row + 'x\n', row + 'a\n' + row + 'A\n',
    row + 'x extra\n', row + 'NUL.txt\n', row + 'dir./x\n',
    'A'.repeat(64) + '  x\n', row + 'x', '\ufeff' + row + 'x\n'
  ]) assert.throws(() => parseSums(Buffer.from(text)), /Release evidence/)
  assert.equal(parseSums(Buffer.from(row + '.github/workflows/build.yml\r\n')).size, 1)
})

test('source snapshot checks exact set and same-size mutations', async t => {
  const root = await scratch(t)
  await writeFile(join(root, 'go.mod'), 'synthetic one')
  await writeFile(join(root, 'go.sum'), 'synthetic two')
  const paths = ['go.sum','go.mod']
  const raw = await captureInventory(root, paths, { source: true })
  assert.equal(raw.toString().split('\n')[0].slice(66), 'go.mod')
  assert.equal((await verifyInventory(root, raw, paths, { source: true })).size, 2)
  await assert.rejects(verifyInventory(root, raw, ['go.mod'], { source: true }), /Missing or extra/)
  await writeFile(join(root, 'go.sum'), 'synthetic TWO')
  await assert.rejects(verifyInventory(root, raw, paths, { source: true }), /Inventory hash mismatch/)
  await rm(join(root, 'go.sum'))
  await assert.rejects(verifyInventory(root, raw, paths, { source: true }), /ENOENT/)
})

test('Git inventory includes tracked and nonignored untracked source, rejects post-build drift', async t => {
  const root = await scratch(t)
  const env = Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^GIT_/i.test(key)))
  const git = args => execFileSync('git', ['--no-optional-locks','-c','core.fsmonitor=false','-c','core.autocrlf=false', ...args], {
    cwd: root, windowsHide: true, stdio: 'pipe', timeout: 15000,
    env: { ...env, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: process.platform === 'win32' ? 'NUL' : '/dev/null', GIT_OPTIONAL_LOCKS: '0' }
  })
  // Unborn synthetic repository: only its own scratch index is written.
  // No commits, remote, hooks, user configuration, or real candidate.
  git(['init','--template=','--quiet'])
  await writeFile(join(root,'.gitignore'),'build/\n')
  await writeFile(join(root,'go.mod'),'synthetic tracked')
  await writeFile(join(root,'new.go'),'synthetic untracked')
  git(['add','--','.gitignore','go.mod'])
  await mkdir(join(root,'build'))
  await writeFile(join(root,'build/ignored.txt'),'synthetic generated')
  const before = await captureGitInventory(root)
  assert.deepEqual([...parseSums(before).keys()], ['.gitignore','go.mod','new.go'])
  assert.equal((await verifyGitInventory(root,before)).size, 3)
  git(['update-index','--assume-unchanged','go.mod'])
  await assert.rejects(captureGitInventory(root),/Hidden or nonregular tracked Git index entry/)
  git(['update-index','--no-assume-unchanged','go.mod'])
  git(['update-index','--skip-worktree','go.mod'])
  await assert.rejects(verifyGitInventory(root,before),/Hidden or nonregular tracked Git index entry/)
  git(['update-index','--no-skip-worktree','go.mod'])
  assert.equal((await verifyGitInventory(root,before)).size,3)
  await writeFile(join(root,'build/ignored.txt'),'changed generated output')
  assert.equal((await verifyGitInventory(root,before)).size, 3)
  await writeFile(join(root,'after-build.go'),'unexpected new source')
  await assert.rejects(verifyGitInventory(root,before), /Missing or extra inventory entry/)
  await rm(join(root,'after-build.go'))
  await writeFile(join(root,'new.go'),'synthetic UNTRACKED')
  await assert.rejects(verifyGitInventory(root,before), /Inventory hash mismatch: new.go/)
  await writeFile(join(root,'new.go'),'synthetic untracked')
  await rm(join(root,'go.mod'))
  await assert.rejects(verifyGitInventory(root,before), /ENOENT/)
  await writeFile(join(root,'go.mod'),'synthetic tracked')
  await rm(join(root,'new.go'))
  await assert.rejects(verifyGitInventory(root,before), /Missing or extra inventory entry/)
  await writeFile(join(root,'new.go'),'synthetic untracked')
  assert.equal((await verifyGitInventory(root,before)).size, 3)
  // Full source capture additionally requires an existing reviewed HEAD.
  await assert.rejects(captureSource(root), /rev-parse|HEAD|single revision/i)
})

test('source inventory rejects non-source paths and refuses oversized files', async t => {
  const root = await scratch(t)
  await writeFile(join(root, 'go.sum'), '123456')
  await assert.rejects(captureInventory(root, ['go.sum'], { source: true, limit: 5 }), /exceeds evidence limit/)
  for (const path of ['.env.local','web/node_modules/a','dist/core.exe','.legacy-local/readme','secret.key','data/accounts.json','credentials.json','client_secret.json','refresh-token.json','session.dpapi'])
    await assert.rejects(captureInventory(root, [path], { source: true }), /Unsafe or excluded/)
  await assert.rejects(captureInventory(root, ['go.sum','GO.SUM'], { source: true }), /case-colliding/)
})

test('source inventory rejects junctions and multiply linked files', async t => {
  const root = await scratch(t)
  await mkdir(join(root, 'outside'))
  await writeFile(join(root, 'outside', 'go.sum'), 'synthetic')
  await symlink(join(root,'outside'), join(root,'alias'), process.platform === 'win32' ? 'junction' : 'dir')
  await assert.rejects(captureInventory(root, ['alias/go.sum'], { source: true }), /linked entry/)
  await link(join(root,'outside','go.sum'), join(root,'other.sum'))
  await assert.rejects(captureInventory(root, ['other.sum'], { source: true }), /linked entry/)
})

test('dist capture rejects unexpected files, missing referenced assets and empty trees', async t => {
  const root = await scratch(t)
  await webFixture(root)
  assert.equal(parseSums(await captureDist(root)).size, 2)
  await writeFile(join(root,'local.txt'), 'extra')
  await assert.rejects(captureDist(root), /Unexpected files/)
  await rm(join(root,'local.txt'))
  await writeFile(join(root,'index.html'), '<script src="/assets/missing-Abc123.js"></script>')
  await assert.rejects(captureDist(root), /missing assets/)
  await rm(join(root,'assets/index-Abc123.js'))
  await assert.rejects(captureDist(root), /Missing or too many/)
})

test('freeze verifier checks all three source phases and both dist phases, exact Core and web bytes', async t => {
  const root = await scratch(t)
  const source = sumRows([['go.mod','synthetic source']])
  for (const name of ['source-before.sha256','source-after.sha256','source-pre-browser.sha256'])
    await writeFile(join(root,name),source)
  const core = 'INERT SYNTHETIC CORE BYTES'
  await writeFile(join(root,'core.exe'),core)
  const web = join(root,'web/dist')
  await webFixture(web)
  const dist = await captureDist(web)
  for (const name of ['web-dist.sha256','web-dist-after.sha256'])
    await writeFile(join(root,name),dist)
  const pins = { revision, sourceSha256: hash(source), coreSha256: hash(core), distSha256: hash(dist) }
  const result = await readFrozenArtifacts(root,pins)
  assert.equal(result.sourceFiles,1)
  assert.equal(result.distFiles,2)
  assert.equal(result.coreSha256,hash(core))
  await writeFile(join(root,'source-pre-browser.sha256'),sumRows([['go.mod','changed source']]))
  await assert.rejects(readFrozenArtifacts(root,pins), /Pinned hash mismatch/)
  await writeFile(join(root,'source-pre-browser.sha256'),source)
  await rm(join(root,'source-after.sha256'))
  await assert.rejects(readFrozenArtifacts(root,pins), /ENOENT/)
  await writeFile(join(root,'source-after.sha256'),source)
  await writeFile(join(root,'core.exe'),Buffer.alloc(core.length,42))
  await assert.rejects(readFrozenArtifacts(root,pins), /Frozen Core hash mismatch/)
  await writeFile(join(root,'core.exe'),core)
  await rm(join(root,'web-dist-after.sha256'))
  await assert.rejects(readFrozenArtifacts(root,pins), /ENOENT/)
  await writeFile(join(root,'web-dist-after.sha256'),dist)
  await writeFile(join(web,'assets/index-Abc123.js'),'export const synthetic = 2;')
  await assert.rejects(readFrozenArtifacts(root,pins), /Dist hash mismatch/)
})

test('Windows package validates pinned bytes but remains explicitly HOLD', async t => {
  const f = await fixture(t)
  const result = await f.check()
  assert.equal(result.result, 'verified-local-package-integrity')
  assert.equal(result.releaseStatus, 'HOLD')
  assert.equal(result.authenticode, 'not-checked')
  assert.equal(result.binaryMetadata, 'recorded-metadata-only')
  assert.equal(result.sbom, 'schema-2-verified')
  assert.equal(result.notices.projectLicenseFound, false)
  assert.equal(result.notices.missingText, 1)
  assert.equal(result.binaries.length, 4)
  for (const binary of result.binaries) {
    const raw = await readFile(join(f.stage,binary.file))
    assert.equal(binary.bytes,raw.length)
    assert.equal(binary.sha256,hash(raw))
  }
  assert.equal(result.sbomSha256,hash(await readFile(join(f.stage,'SBOM.json'))))
  assert.equal(result.noticeSha256,hash(await readFile(join(f.stage,'THIRD-PARTY-NOTICES.txt'))))
  assert.equal(result.webBuild, 'prebuilt')
  assert.equal(result.archiveExtraction, 'independent-extracted-tree-parity-only')
  assert.deepEqual(result.artifacts.map(a => a.status), ['update-signature-absent','update-signature-absent'])
})

test('Linux package verifies the separate target without claiming native build', async t => {
  const f = await fixture(t, 'linux-amd64')
  const result = await f.check()
  assert.equal(result.authenticode, 'not-applicable')
  assert.equal(result.artifacts.length, 1)
  assert.equal(result.releaseStatus, 'HOLD')
})

test('missing or changed source/dist/manifest pins fail closed', async t => {
  const f = await fixture(t)
  const original = f.plan.source.sha256
  f.plan.source.sha256 = '0'.repeat(64)
  await assert.rejects(f.check(), /Source\/dist input pin mismatch/)
  f.plan.source.sha256 = original
  const dist = f.plan.dist.sha256
  f.plan.dist.sha256 = '0'.repeat(64)
  await assert.rejects(f.check(), /Source\/dist input pin mismatch/)
  f.plan.dist.sha256 = dist
  f.plan.bundle.manifestSha256 = '0'.repeat(64)
  await assert.rejects(f.check(), /Pinned hash mismatch/)
})

test('staged binary same-size tamper and missing SBOM fail even when archive checksums unchanged', async t => {
  const f = await fixture(t)
  const binary = join(f.stage,'vod-core.exe')
  const bytes = await readFile(binary)
  await writeFile(binary, Buffer.alloc(bytes.length, 42))
  await assert.rejects(f.check(), /manifest file\/hash mismatch/)
  await writeFile(binary, bytes)
  await rm(join(f.stage,'SBOM.json'))
  await assert.rejects(f.check(), /Missing distribution files/)
})

test('extra staged or extracted file is refused even if expected payload remains intact', async t => {
  const f = await fixture(t)
  const extra = join(f.stage,'extra.txt')
  await writeFile(extra,'synthetic extra')
  await assert.rejects(f.check(), /Unexpected file/)
  await rm(extra)
  await writeFile(join(f.extracted,'extra.txt'),'synthetic extra')
  await assert.rejects(f.check(), /Unexpected file/)
})

test('extracted bundle tamper or alias is not accepted', async t => {
  const f = await fixture(t)
  const path = join(f.extracted,'web/dist/assets/index-Abc123.js')
  const bytes = await readFile(path)
  await writeFile(path, Buffer.alloc(bytes.length, 33))
  await assert.rejects(f.check(), /manifest file\/hash mismatch/)
  await writeFile(path, bytes)
  f.plan.extracted = f.plan.bundle.path
  await assert.rejects(f.check(), /Invalid staged\/extracted/)
})

test('outer checksum pin, exact expected names and artifact presence are mandatory', async t => {
  const f = await fixture(t)
  const sums = await readFile(f.sumsPath)
  await writeFile(f.sumsPath, sums.toString().split('\n')[0] + '\n')
  await assert.rejects(f.check(), /Pinned hash mismatch/)
  f.plan.releaseSumsSha256 = hash(await readFile(f.sumsPath))
  await assert.rejects(f.check(), /Missing or extra release artifact checksum/)
  const extra = Buffer.concat([sums,sumRows([['extra.zip','synthetic extra']])])
  await writeFile(f.sumsPath,extra)
  f.plan.releaseSumsSha256 = hash(extra)
  await assert.rejects(f.check(), /Missing or extra release artifact checksum/)
  await writeFile(f.sumsPath, sums)
  f.plan.releaseSumsSha256 = hash(sums)
  const artifact = join(f.artifactRoot,f.files[0])
  const bytes = await readFile(artifact)
  await writeFile(artifact, Buffer.alloc(bytes.length, 50))
  await assert.rejects(f.check(), /Release artifact hash mismatch/)
  await rm(artifact)
  await assert.rejects(f.check(), /ENOENT/)
})

test('self-consistent bundle with wrong source revision is refused', async t => {
  const f = await fixture(t, 'windows-amd64', details => { details.sourceRevision.commit = 'b'.repeat(40) })
  await assert.rejects(f.check(), /Bundle source revision mismatch/)
})

test('self-consistent bundle with wrong lock hash is refused', async t => {
  const f = await fixture(t, 'linux-amd64', details => { details.inputLocks['go.sum'] = 'b'.repeat(64) })
  await assert.rejects(f.check(), /Build lock mismatch/)
})

test('self-consistent bundle with wrong binary metadata is refused', async t => {
  const f = await fixture(t, 'windows-amd64', details => { details.binaries[0].entrypoint = 'example.org/other' })
  await assert.rejects(f.check(), /Recorded binary build identity mismatch/)
})

test('self-consistent bundle must contain all expected notice headings', async t => {
  const f = await fixture(t, 'windows-amd64', (_, notice) => notice.replace('Go: example.org/dep@v1.0.0\n', 'OTHER HEADING\n'))
  await assert.rejects(f.check(), /Missing Go dependency notice/)
})

test('notice heading without text and unrecorded license gaps fail closed', async t => {
  const f = await fixture(t, 'windows-amd64', (_, notice) =>
    notice.replace('Go: example.org/dep@v1.0.0\n\n--- LICENSE ---\nINERT SYNTHETIC NOTICE TEXT\n', 'Go: example.org/dep@v1.0.0\n'))
  await assert.rejects(f.check(), /Missing Go dependency notice/)
  const g = await fixture(t, 'linux-amd64', details => { details.notices.missingText = [] })
  await assert.rejects(g.check(), /Missing-notice declarations differ/)
  const h = await fixture(t, 'linux-amd64', details => { details.notices.projectLicenseFound = true })
  await assert.rejects(h.check(), /Project license status differs/)
})

test('self-consistent bundle must retain the frozen web dist bytes', async t => {
  const f = await fixture(t)
  await writeFile(join(f.root,'web-fixture/assets/index-Abc123.js'),'export const synthetic = 2;')
  const raw = await captureDist(join(f.root,'web-fixture'))
  f.plan.dist.sha256 = hash(raw)
  await assert.rejects(verifyPackageInputs(f.root,f.plan,f.sourceRaw,raw), /Bundle web hash mismatch/)
})

test('package verification requires actual frozen dist bytes, not only their recorded hashes', async t => {
  const f = await fixture(t)
  await writeFile(join(f.root,'web-fixture/assets/index-Abc123.js'),'export const synthetic = 2;')
  await assert.rejects(f.check(), /Dist hash mismatch/)
  await rm(join(f.root,'web-fixture/assets/index-Abc123.js'))
  await assert.rejects(f.check(), /Missing or too many/)
})

test('unsigned mode refuses unexpected sidecars and signed mode requires a separate trusted key', async t => {
  const f = await fixture(t)
  await writeFile(join(f.artifactRoot,f.files[0]+'.update.sig'),'synthetic invalid signature')
  await assert.rejects(f.check(), /Unexpected signature sidecar/)
  f.plan.signature = { mode: 'ed25519', keySha256: 'a'.repeat(64) }
  await assert.rejects(f.check(), /Explicit signature policy/)
  const key = join(f.root, 'untrusted-candidate-key')
  await writeFile(key, Buffer.alloc(32))
  await assert.rejects(f.check(key), /Trusted key must be supplied outside/)
})

async function signFixture(f) {
  // Ephemeral in-process TEST key only; no release key, private key file,
  // network, product archive or installer. Signature tests use inert text.
  const { publicKey, privateKey } = generateKeyPairSync('ed25519')
  const key = publicKey.export({ type: 'spki', format: 'der' }).subarray(-32)
  const keyFile = join(f.home, 'synthetic-test-public-key')
  await writeFile(keyFile,key)
  f.plan.signature = { mode: 'ed25519', keySha256: hash(key) }
  for (const file of f.files) {
    const bytes = await readFile(join(f.artifactRoot,file))
    const raw = Buffer.from(json({
      schema: 1, version, os: f.plan.target.split('-')[0], arch: 'amd64', file, bytes: bytes.length, sha256: hash(bytes)
    }))
    await writeFile(join(f.artifactRoot,file+'.update.json'),raw)
    await writeFile(join(f.artifactRoot,file+'.update.sig'),sign(null,raw,privateKey))
  }
  return { keyFile, privateKey }
}

test('actual Ed25519 verification binds every inert fixture artifact, but release stays HOLD', async t => {
  const f = await fixture(t)
  const { keyFile } = await signFixture(f)
  const result = await f.check(keyFile)
  assert.deepEqual(result.artifacts.map(a => a.status), ['ed25519-verified','ed25519-verified'])
  assert.equal(result.releaseStatus, 'HOLD')
  assert.equal(result.authenticode,'not-checked')
  const signature = join(f.artifactRoot,f.files[1]+'.update.sig')
  const bytes = await readFile(signature)
  bytes[0] ^= 1
  await writeFile(signature,bytes)
  await assert.rejects(f.check(keyFile), /Update signature is not trusted/)
  await rm(signature)
  await assert.rejects(f.check(keyFile), /ENOENT/)
})

test('even a valid synthetic signature over wrong artifact identity or duplicate keys is rejected', async t => {
  const f = await fixture(t,'linux-amd64')
  const { keyFile, privateKey } = await signFixture(f)
  const file = f.files[0], manifest = join(f.artifactRoot,file+'.update.json'), signature = join(f.artifactRoot,file+'.update.sig')
  const original = await readFile(manifest)
  const data = JSON.parse(original)
  data.sha256 = '0'.repeat(64)
  let raw = Buffer.from(json(data))
  await writeFile(manifest,raw)
  await writeFile(signature,sign(null,raw,privateKey))
  await assert.rejects(f.check(keyFile), /does not bind exact artifact/)
  raw = Buffer.from(original.toString().replace('"schema": 1,','"schema": 1, "schema": 1,'))
  await writeFile(manifest,raw)
  await writeFile(signature,sign(null,raw,privateKey))
  await assert.rejects(f.check(keyFile), /does not bind exact artifact/)
})

async function rewriteArtifactPins(f, data,index=0) {
  await writeFile(join(f.artifactRoot,f.files[index]),data)
  const items=[]
  for (const file of f.files) items.push([file,await readFile(join(f.artifactRoot,file))])
  const sums=sumRows(items)
  await writeFile(f.sumsPath,sums);f.plan.releaseSumsSha256=hash(sums)
  if (f.plan.schema===2) await rewriteReview(f,r=>{r.releaseSumsSha256=f.plan.releaseSumsSha256})
}
async function rewriteReview(f, update) {
  const path=join(f.root,f.plan.review.path)
  const record=JSON.parse(await readFile(path,'utf8'))
  update(record)
  const raw=json(record)
  await writeFile(path,raw);f.plan.review.sha256=hash(raw)
}

test('full Linux schema-1 evidence binds independent source and actual USTAR payload, still HOLD',async t=>{
  const f=await fixture(t,'linux-amd64',undefined,{fullLinux:true})
  const good=await f.check()
  assert.equal(good.archiveProof,'ustar-payload-verified')
  assert.equal(good.reviewEvidence.status,'not-checked-legacy-plan')
  assert.equal(good.releaseStatus,'HOLD')
  const other=Buffer.concat([f.sourceRaw,Buffer.from(hash('different source')+'  zz-new.go\n')])
  f.plan.source.sha256=hash(other)
  await assert.rejects(verifyPackageInputs(f.root,f.plan,other,f.distRaw),/Stale delivery source pin/)
  f.plan.source.sha256=hash(f.sourceRaw)
  // Independent outer hash and stage/extracted trees can all be consistent,
  // yet an unrelated artifact must now fail the actual archive check.
  const entries=await archiveFixtureEntries(f.stage)
  entries[0].raw=Buffer.alloc(entries[0].raw.length,42)
  await rewriteArtifactPins(f,tarFixture(f.plan.bundle.path.split('/').at(-1),entries))
  await assert.rejects(f.check(),/Archive payload hash mismatch/)
})

test('reviewed Windows and Linux evidence proves archive payload and lock graph but never authorizes release',async t=>{
  for (const target of ['windows-amd64','linux-amd64']) {
    const f=await fixture(t,target,undefined,{reviewed:true})
    const result=await f.check()
    assert.equal(result.releaseStatus,'HOLD')
    assert.equal(result.archiveProof,target==='windows-amd64'?'zip32-payload-verified':'ustar-payload-verified')
    assert.equal(result.reviewEvidence.status,'pinned-review-records-verified-only')
    assert.deepEqual(result.reviewEvidence.dependencyLocks,{npm:'exact-lock-inventory-verified',go:'recorded-module-checksums-verified'})
    assert.equal(result.reviewEvidence.reviewerAuthenticity,'not-verified')
    assert.equal(result.reviewEvidence.reviewContents,'not-independently-assessed')
    assert.equal(result.notices.redistribution,'not-established')
    assert.equal(result.installerPayload,target==='windows-amd64'?'not-verified':'not-applicable')
    assert.deepEqual(result.installerFormat,target==='windows-amd64'?{status:'pe-header-verified-only',machine:'x86'}:'not-applicable')
    assert.ok(result.artifacts.every(a=>a.status==='update-signature-absent'))
  }
})

test('strict review refuses a missing category, failed review or stale candidate binding despite re-pinned record',async t=>{
  const f=await fixture(t,undefined,undefined,{reviewed:true})
  const path=join(f.root,f.plan.review.path), original=await readFile(path), originalPin=f.plan.review.sha256
  for (const [mutate,error] of [
    [r=>r.reviews.pop(),/Missing, duplicate or unordered/],
    [r=>{r.reviews[0].status='hold'},/nonpassing review/],
    [r=>{r.sourceSha256='0'.repeat(64)},/does not bind exact candidate/],
    [r=>{r.bundleManifestSha256='0'.repeat(64)},/does not bind exact candidate/],
    [r=>{r.reviews[1].report={...r.reviews[0].report}},/distinct report paths/],
    [r=>{r.reviews[1].report.path='candidate/outside.txt'},/separate reviews\/ file/]
  ]) {
    await writeFile(path,original);f.plan.review.sha256=originalPin
    await rewriteReview(f,mutate)
    await assert.rejects(f.check(),error)
  }
  await writeFile(path,original);f.plan.review.sha256=originalPin
  await writeFile(join(f.root,'reviews/security.txt'),'different report')
  await assert.rejects(f.check(),/Pinned hash mismatch/)
  await rm(path)
  await assert.rejects(f.check(),/ENOENT/)
})

test('strict review refuses absent/tampered lock snapshots and false license metadata',async t=>{
  const f=await fixture(t,undefined,undefined,{reviewed:true})
  await writeFile(join(f.root,'source-locks/go.sum'),'tampered')
  await assert.rejects(f.check(),/Pinned hash mismatch/)
  await rm(join(f.root,'source-locks/go.sum'))
  await assert.rejects(f.check(),/ENOENT/)
  const wrong=await fixture(t,undefined,(_,notice)=>notice.replace('INERT SYNTHETIC PROJECT LICENSE FIXTURE','ALTERED PROJECT LICENSE'),{reviewed:true})
  await assert.rejects(wrong.check(),/Project notice bytes differ/)
  const bad=await fixture(t,undefined,(_,notice)=>notice.replace('npm: vite@1.0.0 (MIT)','npm: vite@1.0.0 (Apache-2.0)'),{reviewed:true})
  await assert.rejects(bad.check(),/Notice license metadata differs/)
  const legacy=await fixture(t)
  legacy.plan.schema=2;legacy.plan.review={path:'reviews/record.json',sha256:'a'.repeat(64)}
  await assert.rejects(legacy.check(),/clean source and fresh web build/)
  const unresolved=await fixture(t,undefined,(details,notice)=>{
    details.notices.missingText=[{dependency:'svelte@1.0.0',declaredLicense:'MIT'}]
    return notice.replace('npm: svelte@1.0.0 (MIT)\n\n--- LICENSE ---\nINERT SYNTHETIC NOTICE TEXT',
      'npm: svelte@1.0.0 (declared: MIT)\nThe installed locked package omits a standalone license/notice file.\nDetermine whether its code is included and obtain the original notice before public redistribution.')
  },{reviewed:true})
  await assert.rejects(unresolved.check(),/Unresolved project or dependency license evidence/)
})

test('re-pinned npm and Go lock graphs must cover actual recorded dependencies',async t=>{
  const f=await fixture(t,undefined,undefined,{reviewed:true,transformSource:items=>{
    const entry=items.find(([p])=>p==='web/package-lock.json'),lock=JSON.parse(entry[1])
    lock.packages['node_modules/unreported']={version:'1.0.0',optional:true}
    entry[1]=json(lock)
  }})
  await assert.rejects(f.check(),/exact pinned npm lock graph/)
  const g=await fixture(t,undefined,undefined,{reviewed:true,transformSource:items=>{
    const entry=items.find(([p])=>p==='web/package-lock.json'),lock=JSON.parse(entry[1])
    lock.packages['node_modules/svelte'].license='Apache-2.0';entry[1]=json(lock)
  }})
  await assert.rejects(g.check(),/dependency differs from pinned npm lock/)
  const h=await fixture(t,undefined,undefined,{reviewed:true,transformSource:items=>{
    items.find(([p])=>p==='desktop/go.sum')[1]='example.org/dep v1.0.0 h1:AAAA\n'
  }})
  await assert.rejects(h.check(),/differs from pinned desktop\/go.sum/)
})

test('ZIP32 verifier rejects payload, path, alias, extra record and header mutations without extraction',async t=>{
  const root=await scratch(t), path=join(root,'fixture.zip')
  const entries=['a.txt','web/dist/index.html'].map(path=>{
    const raw=Buffer.from('INERT '+path);return {path,raw,bytes:raw.length,sha256:hash(raw)}
  })
  for (const stored of [true,false]) {
    await writeFile(path,zipFixture(entries,{stored}))
    assert.equal((await verifyWindowsZip(path,entries)).status,'zip32-payload-verified')
  }
  const original=zipFixture(entries,{stored:true}), cd=original.readUInt32LE(original.length-6)
  const badPayload=Buffer.from(original);badPayload[30+entries[0].path.length]^=1
  const badLocal=Buffer.from(original);badLocal[30]=46
  const badCentral=Buffer.from(original);badCentral[cd+46]=46
  const linked=Buffer.from(original);linked.writeUInt32LE(0xa0000000,cd+38)
  const encrypted=Buffer.from(original);encrypted.writeUInt16LE(1,cd+8)
  for (const [data,error] of [[badPayload,/ZIP payload mismatch/],[badLocal,/Local\/central/],[badCentral,/Unexpected central path/],
    [linked,/nonregular payload/],[encrypted,/Unsupported central entry/],[Buffer.concat([original,Buffer.from('EXTRA')]),/Invalid ZIP32 end record/],
    [zipFixture([entries[0],entries[0]]),/Unexpected central path|Unsupported central entry/],
    [original.subarray(0,-1),/Invalid ZIP32 end record/]]) {
    await writeFile(path,data);await assert.rejects(verifyWindowsZip(path,entries),error)
  }
  await writeFile(path,original)
  await link(path,join(root,'alias.zip'))
  await assert.rejects(verifyWindowsZip(path,entries),/Unsafe archive file/)
})

test('reviewed Windows rejects unrelated ZIP even with re-pinned outer sums and review records',async t=>{
  const f=await fixture(t,undefined,undefined,{reviewed:true})
  const entries=await archiveFixtureEntries(f.stage)
  entries[0].raw=Buffer.alloc(entries[0].raw.length,42)
  await rewriteArtifactPins(f,zipFixture(entries))
  await assert.rejects(f.check(),/ZIP payload mismatch/)
})

test('reviewed Windows refuses invalid installer format even with independently re-pinned sums and review record',async t=>{
  const f=await fixture(t,undefined,undefined,{reviewed:true})
  await rewriteArtifactPins(f,Buffer.alloc(528,65),1)
  await assert.rejects(f.check(),/Invalid DOS\/PE installer header/)
  const invalid=peHeaderFixture();invalid.writeUInt32LE(999999,64+24+224+20)
  await rewriteArtifactPins(f,invalid,1)
  await assert.rejects(f.check(),/Installer PE section outside file/)
})

test('reviewed CLI refuses legacy plan even with a valid independently supplied plan hash',async t=>{
  const f=await fixture(t)
  const raw=json(f.plan), plan=join(f.root,'plan.json')
  await writeFile(plan,raw)
  const helper=fileURLToPath(new URL('./release-evidence.mjs',import.meta.url))
  assert.throws(()=>execFileSync(process.execPath,[helper,'verify-reviewed-package',join(f.home,'nonexistent-repo'),plan,hash(raw)],{
    windowsHide:true,stdio:'pipe',timeout:15000
  }),/Reviewed plan schema 2 required/)
})

test('ZIP32 rejects hidden deflate bytes and oversized expansion within a self-consistent header',async t=>{
  const root=await scratch(t), path=join(root,'fixture.zip')
  const raw=Buffer.from('INERT synthetic data'), entry={path:'a.txt',raw,bytes:raw.length,sha256:hash(raw)}
  await writeFile(path,zipFixture([entry],{extraPacked:true}))
  await assert.rejects(verifyWindowsZip(path,[entry]),/ZIP payload mismatch/)
  const oversized=zipFixture([{...entry,raw:Buffer.alloc(100000,65)}])
  const cd=oversized.readUInt32LE(oversized.length-6)
  oversized.writeUInt32LE(raw.length,22);oversized.writeUInt32LE(raw.length,cd+24)
  await writeFile(path,oversized)
  await assert.rejects(verifyWindowsZip(path,[entry]),/Decompressed entry exceeds expected size/)
})

const checkWindowsCI = f => verifyWindowsCandidate(f.stage,version,revision.commit,join(f.root,'source-locks'),f.sourceRaw)

test('Windows CI candidate proves actual archive payload and pinned dependency locks while retaining HOLD',async t=>{
  const f=await fixture(t,undefined,undefined,{reviewed:true})
  const proof=await checkWindowsCI(f)
  assert.equal(proof.releaseStatus,'HOLD')
  assert.equal(proof.archiveProof,'zip32-payload-verified')
  assert.equal(proof.installerFormat,'pe-header-verified-only')
  assert.equal(proof.sourceSha256,hash(f.sourceRaw))
  assert.equal(proof.sourceHead,revision.commit)
  assert.equal(proof.bundleManifestSha256,hash(await readFile(join(f.stage,'MANIFEST.json'))))
  assert.equal(proof.sbomSha256,hash(await readFile(join(f.stage,'SBOM.json'))))
  assert.equal(proof.releaseSumsSha256,hash(await readFile(f.sumsPath)))
  assert.equal(proof.dependencyLocks.npm,'exact-lock-inventory-verified')
  assert.equal(proof.dependencyLocks.go,'recorded-module-checksums-verified')
  await assert.rejects(verifyWindowsCandidate(f.stage,version,'b'.repeat(40),join(f.root,'source-locks'),f.sourceRaw),/exact clean source revision/)
  await writeFile(join(f.root,'source-locks/go.sum'),'tampered')
  await assert.rejects(checkWindowsCI(f),/Source lock hash mismatch/)
})

test('Windows CI candidate refuses unrelated ZIP and invalid setup even after outer hashes are recomputed',async t=>{
  const f=await fixture(t,undefined,undefined,{reviewed:true})
  const entries=await archiveFixtureEntries(f.stage)
  entries[0].raw=Buffer.alloc(entries[0].raw.length,42)
  await rewriteArtifactPins(f,zipFixture(entries))
  await assert.rejects(checkWindowsCI(f),/ZIP payload mismatch/)
  await rewriteArtifactPins(f,zipFixture(await archiveFixtureEntries(f.stage)))
  await rewriteArtifactPins(f,Buffer.alloc(528,65),1)
  await assert.rejects(checkWindowsCI(f),/Invalid DOS\/PE installer header/)
})

test('Windows CI candidate rejects incomplete SBOM lock graph and prebuilt or dirty source',async t=>{
  const bad=await fixture(t,undefined,undefined,{reviewed:true,transformSource:items=>{
    const entry=items.find(([p])=>p==='web/package-lock.json'),lock=JSON.parse(entry[1])
    lock.packages['node_modules/unreported']={version:'1.0.0',optional:true}
    entry[1]=json(lock)
  }})
  await assert.rejects(checkWindowsCI(bad),/exact pinned npm lock graph/)
  const old=await fixture(t)
  await assert.rejects(checkWindowsCI(old),/Fresh Windows installer and exact clean source revision/)
})

test('Windows CI candidate fails checksum set and requires an SBOM even for a self-consistent legacy bundle',async t=>{
  const f=await fixture(t,undefined,undefined,{reviewed:true})
  await writeFile(f.sumsPath,hash(await readFile(join(f.artifactRoot,f.files[0])))+'  '+f.files[0]+'\n')
  await assert.rejects(checkWindowsCI(f),/Exact release checksum set required/)
  const manifest=JSON.parse(await readFile(join(f.stage,'MANIFEST.json'),'utf8'))
  manifest.schemaVersion=1;delete manifest.sbom
  manifest.files=manifest.files.filter(file=>file.path!=='SBOM.json')
  await rm(join(f.stage,'SBOM.json'))
  const raw=json(manifest)
  await writeFile(join(f.stage,'MANIFEST.json'),raw)
  const rows=[...manifest.files,{path:'MANIFEST.json',sha256:hash(raw)}].sort((a,b)=>a.path<b.path?-1:a.path>b.path?1:0)
  await writeFile(join(f.stage,'SHA256SUMS.txt'),rows.map(row=>row.sha256+'  '+row.path+'\n').join(''))
  await assert.rejects(checkWindowsCI(f),/Distribution SBOM required/)
})
