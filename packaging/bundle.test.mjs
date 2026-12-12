import assert from 'node:assert/strict'
import { test } from 'node:test'
import { execFileSync } from 'node:child_process'
import { mkdir, mkdtemp, readFile, rm, symlink, writeFile } from 'node:fs/promises'
import { basename, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { gunzipSync } from 'node:zlib'
import { checkWebEnvironment, digest, finalizeLinuxDelivery, inspectWeb, stageWeb, verifyBundle, writeManifest } from './bundle.mjs'
import { createSBOM, writeSBOM } from './sbom.mjs'
import { setupSources } from './linux-delivery.mjs'
import { createHash } from 'node:crypto'

const dist = fileURLToPath(new URL('../dist', import.meta.url))
const packer = fileURLToPath(new URL('../scripts/pack-linux.mjs', import.meta.url))
const fixtureVersion = '999.0.0'
const linuxName = 'vod-automation-studio-' + fixtureVersion + '-linux-amd64'
const longAsset = 'a'.repeat(65) + '-abcDEF12.js'

async function scratch(t) {
  await mkdir(dist, { recursive: true })
  const root = await mkdtemp(join(dist, '.pack-test-'))
  // Only the unique test directory created by this invocation is removed.
  t.after(() => rm(root, { recursive: true, force: true }))
  return root
}

async function webFixture(root) {
  await mkdir(join(root, 'assets'), { recursive: true })
  await writeFile(join(root, 'index.html'), '<html><script type="module" src="/assets/index-Abc123.js"></script></html>')
  await writeFile(join(root, 'assets', 'index-Abc123.js'), 'console.log("synthetic");')
  await writeFile(join(root, 'assets', longAsset), 'export const synthetic = 1;')
}

async function bundleFixture(parent, target = 'linux-amd64', delivery = false) {
  const source = join(parent, 'web-input')
  const stage = join(parent, target === 'linux-amd64' ? linuxName : 'windows-fixture')
  await webFixture(source)
  await mkdir(stage)
  await stageWeb(source, stage)
  const files = target === 'linux-amd64'
    ? ['vod-core','vod-maintenance','vod-automation.service','README.md']
    : ['vod-core.exe','vod-maintenance.exe','vod-tray.exe','vod-studio.exe','README.txt']
  for (const path of [...files, 'FFMPEG.txt', 'THIRD-PARTY-NOTICES.txt']) await writeFile(join(stage, path), 'SYNTHETIC ' + path)
  const sourceRoot = fileURLToPath(new URL('../', import.meta.url))
  if (delivery) await writeFile(join(stage,'vod-automation.service'),await readFile(join(sourceRoot,'deploy/vod-automation.service')))
  const details = {
    target, version: fixtureVersion, webBuild: 'fresh', synthetic: true, installer: target === 'windows-amd64',
    inputLocks: { 'web/package-lock.json': 'a'.repeat(64) },
    binaries: files.filter(name => /^vod-\w+(?:\.exe)?$/.test(name)).map(file => ({
      file, entrypoint: 'example.org/cmd/' + file.replace(/\.exe$/, ''), go: 'go1.27.5',
      mainModule: { module: 'example.org', version: '(devel)', integrity: null },
      dependencies: [{ module: 'example.org/dep', version: 'v1.0.0', integrity: 'h1:YWJjZA==' }]
    }))
  }
  const entry = (name, scope) => ({
    path: 'node_modules/' + name, version: '1.0.0', scope, optional: false,
    lockIntegrity: null, lockDeclaredLicense: null, name, declaredLicense: null, concludedLicense: null
  })
  const npm = {
    installed: [entry('svelte','runtime-lock-graph'), entry('vite','build/dev-only')], absentOptional: []
  }
  await writeSBOM(stage, createSBOM(details, npm))
  await writeManifest(stage, details)
  if (delivery) {
    const rows=[]
    for (const [source] of setupSources) rows.push(await digest(join(sourceRoot,source))+'  '+source)
    const raw=Buffer.from(rows.sort((a,b)=>a.slice(66)<b.slice(66)?-1:1).join('\n')+'\n')
    await finalizeLinuxDelivery(stage,details,npm,sourceRoot,raw,createHash('sha256').update(raw).digest('hex'))
  }
  return stage
}

// Deliberately rewrite the unsigned fixture's hashes to test semantic validation
// independently of the ordinary checksum gate.
async function rewriteManifest(stage, update) {
  const path = join(stage, 'MANIFEST.json')
  const manifest = JSON.parse(await readFile(path, 'utf8'))
  await update(manifest)
  await writeFile(path, JSON.stringify(manifest, null, 2) + '\n')
  const full = [...manifest.files, { path: 'MANIFEST.json', sha256: await digest(path) }]
    .sort((a,b) => a.path < b.path ? -1 : a.path > b.path ? 1 : 0)
  await writeFile(join(stage, 'SHA256SUMS.txt'), full.map(entry => entry.sha256 + '  ' + entry.path + '\n').join(''))
}

async function rewriteSBOM(stage, update) {
  const path = join(stage, 'SBOM.json')
  const sbom = JSON.parse(await readFile(path, 'utf8'))
  update(sbom)
  const bytes = JSON.stringify(sbom, null, 2) + '\n'
  await writeFile(path, bytes)
  await rewriteManifest(stage, async manifest => {
    const entry = manifest.files.find(entry => entry.path === 'SBOM.json')
    entry.bytes = Buffer.byteLength(bytes)
    entry.sha256 = await digest(path)
  })
}

test('only Vite output assets are accepted; source maps and local files are refused', async t => {
  const root = await scratch(t)
  await webFixture(root)
  assert.equal((await inspectWeb(root)).length, 3)
  await writeFile(join(root, '.env'), 'SYNTHETIC=fixture')
  await assert.rejects(inspectWeb(root), /Unexpected files/)
  await rm(join(root, '.env'))
  await writeFile(join(root, 'assets', 'index-Abc123.js.map'), '{}')
  await assert.rejects(inspectWeb(root), /Unexpected or duplicate/)
  await rm(join(root, 'assets', 'index-Abc123.js.map'))
  await writeFile(join(root, 'index.html'), '<script src="/assets/missing-Abc123.js"></script>')
  await assert.rejects(inspectWeb(root), /missing assets/)
})

test('only one exact lowercase hashed admin media worker may enter a fresh bundle', async t => {
  const root = await scratch(t)
  await webFixture(root)
  const assets = join(root, 'assets')
  const valid = 'admin-media-worker-0123456789abcdef.js'
  await writeFile(join(assets, valid), 'self.addEventListener("fetch",()=>{});')
  assert.ok((await inspectWeb(root)).includes('assets/' + valid))
  for (const name of ['admin-media-worker-0123456789abcdee.js', 'admin-media-worker-01234567.js', 'admin-media-worker-0123456789abcdeZ.js', 'admin-media-worker-0123456789abcdef.css', 'admin-media-worker-copy-0123456789abcdef.js']) {
    await writeFile(join(assets, name), 'invalid worker fixture')
    await assert.rejects(inspectWeb(root), /Unexpected or duplicate admin media worker asset/)
    await rm(join(assets, name))
  }
})

test('rejects a junction/symlink in the static tree', async t => {
  const root = await scratch(t)
  const source = join(root, 'input')
  await webFixture(source)
  const external = join(root, 'outside')
  await mkdir(external)
  await rm(join(source, 'assets'), { recursive: true })
  await symlink(external, join(source, 'assets'), process.platform === 'win32' ? 'junction' : 'dir')
  await assert.rejects(inspectWeb(source), /Non-regular/)
})

test('refuses local Vite inputs without reading their contents', async t => {
  const root = await scratch(t)
  await writeFile(join(root, '.env.example'), 'SYNTHETIC=example')
  await checkWebEnvironment(root)
  await writeFile(join(root, '.env.production.local'), 'SYNTHETIC=fixture')
  await assert.rejects(checkWebEnvironment(root), /Local web .env/)
  await rm(join(root, '.env.production.local'))
  process.env.VITE_PACKAGING_SYNTHETIC = 'fixture'
  try { await assert.rejects(checkWebEnvironment(root), /VITE_\*/) }
  finally { delete process.env.VITE_PACKAGING_SYNTHETIC }
})

test('Windows manifest requires tray, Core, Studio, maintenance and exact hashes', async t => {
  const root = await scratch(t)
  const stage = await bundleFixture(root, 'windows-amd64')
  const manifest = await verifyBundle(stage, 'windows-amd64', fixtureVersion)
  assert.equal(manifest.files.filter(entry => entry.path.endsWith('.exe')).length, 4)
  assert.equal(manifest.schemaVersion, 2)
  assert.ok(manifest.files.some(entry => entry.path === 'SBOM.json'))
  await writeFile(join(stage, 'vod-tray.exe'), 'changed')
  await assert.rejects(verifyBundle(stage), /manifest file\/hash mismatch/)
})

test('manifest rejects unexpected or missing files, mismatched target and tampered sums', async t => {
  const root = await scratch(t)
  const stage = await bundleFixture(root)
  await assert.rejects(verifyBundle(stage, 'windows-amd64'), /target mismatch/)
  await writeFile(join(stage, 'token.json'), '{}')
  await assert.rejects(verifyBundle(stage), /Unexpected file/)
  await rm(join(stage, 'token.json'))
  const sums = await readFile(join(stage, 'SHA256SUMS.txt'))
  await writeFile(join(stage, 'SHA256SUMS.txt'), 'bad sums')
  await assert.rejects(verifyBundle(stage), /SHA256SUMS mismatch/)
  await writeFile(join(stage, 'SHA256SUMS.txt'), sums)
  await rm(join(stage, 'vod-maintenance'))
  await assert.rejects(verifyBundle(stage), /Missing distribution files/)
})

test('schema 2 requires an SBOM even if manifest and sums are rewritten to omit it', async t => {
  const stage = await bundleFixture(await scratch(t))
  await rm(join(stage, 'SBOM.json'))
  await rewriteManifest(stage, manifest => { manifest.files = manifest.files.filter(entry => entry.path !== 'SBOM.json') })
  await assert.rejects(verifyBundle(stage), /Missing distribution files: SBOM.json/)
})

test('SBOM hash tampering, unsupported schema and semantic inconsistency are rejected', async t => {
  const stage = await bundleFixture(await scratch(t))
  const path = join(stage, 'SBOM.json')
  const original = await readFile(path)
  await writeFile(path, Buffer.concat([original, Buffer.from(' ')]))
  await assert.rejects(verifyBundle(stage), /manifest file\/hash mismatch/)
  await writeFile(path, original)
  await rewriteSBOM(stage, sbom => { sbom.schemaVersion = 99 })
  await assert.rejects(verifyBundle(stage), /Unsupported inventory schema/)
  await rewriteSBOM(stage, sbom => {
    sbom.schemaVersion = 1
    sbom.go.binaries[0].dependencies[0].version = 'v99.0.0'
  })
  await assert.rejects(verifyBundle(stage), /Go binary inventory differs/)
  await rewriteSBOM(stage, sbom => {
    sbom.go.binaries[0].dependencies[0].version = 'v1.0.0'
    sbom.externalPrerequisites[0].bundled = true
  })
  await assert.rejects(verifyBundle(stage), /External prerequisite/)
})

test('legacy schema 1 has its original exact allowlist; new verification can require SBOM', async t => {
  const stage = await bundleFixture(await scratch(t))
  const sbom = await readFile(join(stage, 'SBOM.json'))
  await rm(join(stage, 'SBOM.json'))
  await rewriteManifest(stage, manifest => {
    manifest.schemaVersion = 1
    delete manifest.sbom
    manifest.files = manifest.files.filter(entry => entry.path !== 'SBOM.json')
  })
  assert.equal((await verifyBundle(stage)).schemaVersion, 1)
  await assert.rejects(verifyBundle(stage, undefined, undefined, { requireSBOM: true }), /SBOM required/)
  await writeFile(join(stage, 'SBOM.json'), sbom)
  await assert.rejects(verifyBundle(stage), /Unexpected file/)
  await rm(join(stage, 'SBOM.json'))
  await rewriteManifest(stage, manifest => { manifest.schemaVersion = 99 })
  await assert.rejects(verifyBundle(stage), /Invalid distribution manifest/)
})

function tarEntries(bytes) {
  const data = gunzipSync(bytes), entries = []
  for (let offset = 0; offset + 512 <= data.length;) {
    const header = data.subarray(offset, offset + 512)
    if (header.every(byte => byte === 0)) break
    const str = (start, end) => header.subarray(start, end).toString().split('\0')[0]
    const oct = (start, end) => parseInt(str(start, end).trim(), 8)
    const size = oct(124, 136), prefix = str(345, 500)
    const check = Buffer.from(header)
    check.fill(32, 148, 156)
    assert.equal(oct(148,156), check.reduce((a,b) => a+b, 0))
    assert.equal(oct(108,116), 0)
    assert.equal(oct(116,124), 0)
    assert.equal(oct(136,148), 0)
    entries.push({ path: (prefix ? prefix + '/' : '') + str(0,100), mode: oct(100,108) })
    offset += 512 + Math.ceil(size / 512) * 512
  }
  return entries
}

test('Linux archives are deterministic, preserve executable modes and reject overwrite', async t => {
  const root = await scratch(t)
  const parents = [join(root, 'first'), join(root, 'second')]
  const archives = []
  for (const parent of parents) {
    await mkdir(parent)
    const stage = await bundleFixture(parent,'linux-amd64',true)
    const archive = stage + '.tar.gz'
    const manifest=await verifyBundle(stage)
    const args = [packer, stage, archive, manifest.linuxSetup.sourceSha256]
    execFileSync(process.execPath, args, { windowsHide: true, stdio: 'pipe' })
    const sums = await readFile(stage + '-SHA256SUMS.txt', 'utf8')
    assert.equal(sums, await digest(archive) + '  ' + basename(archive) + '\n')
    assert.throws(() => execFileSync(process.execPath, args, { windowsHide: true, stdio: 'pipe' }), /Output already exists/)
    archives.push(await readFile(archive))
  }
  assert.deepEqual(archives[0], archives[1])
  const entries = tarEntries(archives[0])
  for (const name of ['vod-core','vod-maintenance','install.sh','preflight.sh','uninstall.sh']) {
    assert.equal(entries.find(entry => entry.path === linuxName + '/' + name).mode, 0o755)
  }
  assert.equal(entries.find(entry => entry.path === linuxName + '/web/dist/assets/' + longAsset).mode, 0o644)
  assert.equal(entries.find(entry => entry.path === linuxName + '/SBOM.json').mode, 0o644)
  assert.equal(entries.find(entry => entry.path === linuxName + '/LINUX-SERVER-SETUP.md').mode, 0o644)
  assert.equal(entries.find(entry => entry.path === linuxName + '/vod-automation.service').mode, 0o644)
  assert.ok(entries.every(entry => entry.path.startsWith(linuxName + '/')))
})
