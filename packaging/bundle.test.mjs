import assert from 'node:assert/strict'
import { test } from 'node:test'
import { execFileSync } from 'node:child_process'
import { mkdir, mkdtemp, readFile, rm, symlink, writeFile } from 'node:fs/promises'
import { basename, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { gunzipSync } from 'node:zlib'
import { checkWebEnvironment, digest, inspectWeb, stageWeb, verifyBundle, writeManifest } from './bundle.mjs'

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

async function bundleFixture(parent, target = 'linux-amd64') {
  const source = join(parent, 'web-input')
  const stage = join(parent, target === 'linux-amd64' ? linuxName : 'windows-fixture')
  await webFixture(source)
  await mkdir(stage)
  await stageWeb(source, stage)
  const files = target === 'linux-amd64'
    ? ['vod-core','vod-maintenance','vod-automation.service','README.md']
    : ['vod-core.exe','vod-maintenance.exe','vod-tray.exe','vod-studio.exe','README.txt']
  for (const path of [...files, 'FFMPEG.txt', 'THIRD-PARTY-NOTICES.txt']) await writeFile(join(stage, path), 'SYNTHETIC ' + path)
  await writeManifest(stage, { target, version: fixtureVersion, webBuild: 'fresh', synthetic: true })
  return stage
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
    const stage = await bundleFixture(parent)
    const archive = stage + '.tar.gz'
    const args = [packer, stage, archive]
    execFileSync(process.execPath, args, { windowsHide: true, stdio: 'pipe' })
    const sums = await readFile(stage + '-SHA256SUMS.txt', 'utf8')
    assert.equal(sums, await digest(archive) + '  ' + basename(archive) + '\n')
    assert.throws(() => execFileSync(process.execPath, args, { windowsHide: true, stdio: 'pipe' }), /Output already exists/)
    archives.push(await readFile(archive))
  }
  assert.deepEqual(archives[0], archives[1])
  const entries = tarEntries(archives[0])
  for (const name of ['vod-core','vod-maintenance']) {
    assert.equal(entries.find(entry => entry.path === linuxName + '/' + name).mode, 0o755)
  }
  assert.equal(entries.find(entry => entry.path === linuxName + '/web/dist/assets/' + longAsset).mode, 0o644)
  assert.ok(entries.every(entry => entry.path.startsWith(linuxName + '/')))
})
