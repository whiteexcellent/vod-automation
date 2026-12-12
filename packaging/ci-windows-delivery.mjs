// Read-only Windows CI candidate verification, except for the exclusive
// pre-build source snapshot. This is not an installer or release approval.
import { createHash } from 'node:crypto'
import { lstat, readFile, writeFile } from 'node:fs/promises'
import { basename, dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { verifyBundle } from './bundle.mjs'
import { captureInventory, captureSource, parseSums } from './release-evidence.mjs'
import { verifyLockGraph } from './review-contract.mjs'
import { validateSBOM } from './sbom.mjs'
import { verifyWindowsInstallerHeader, verifyWindowsZip } from './windows-archive.mjs'

const MiB = 1024 * 1024
const hash = raw => createHash('sha256').update(raw).digest('hex')
const must = (ok, message) => { if (!ok) throw Error('Windows CI delivery: ' + message) }
const locks = ['desktop/go.sum', 'go.sum', 'web/package-lock.json']
const sorted = values => [...values].sort()

async function boundedBytes(path, limit) {
  const st = await lstat(path)
  must(st.isFile() && !st.isSymbolicLink() && st.nlink === 1 && st.size > 0 && st.size <= limit,
    'Invalid metadata file: ' + basename(path))
  const raw = await readFile(path)
  must(raw.length === st.size, 'Metadata changed during read: ' + basename(path))
  return raw
}

// sourceRaw is captured independently before packaging. The CLI additionally
// checks its externally retained SHA and the whole checkout before/after.
// No extracted tree is accepted as evidence: prove the exact ZIP payload
// directly against the verified staged inventory, including both manifests.
export async function verifyWindowsCandidate(stage, version, head, sourceRoot, sourceRaw) {
  must(/^\d+\.\d+\.\d+$/.test(version) && /^[a-f0-9]{40}$/.test(head), 'Invalid expected revision or version')
  const name = 'vod-automation-studio-' + version + '-windows-amd64'
  stage = resolve(stage)
  must(basename(stage) === name, 'Unexpected staged bundle name')
  const source = parseSums(sourceRaw)
  const manifest = await verifyBundle(stage, 'windows-amd64', version, { requireSBOM: true })
  must(manifest.webBuild === 'fresh' && manifest.installer === true &&
    manifest.sourceRevision?.commit === head && manifest.sourceRevision?.dirty === false,
    'Fresh Windows installer and exact clean source revision required')
  must(JSON.stringify(sorted(Object.keys(manifest.inputLocks ?? {}))) === JSON.stringify(locks),
    'Exact Windows lock inventory required')
  const lockBytes = {}
  for (const path of locks) {
    const raw = await boundedBytes(join(sourceRoot, path), 32 * MiB)
    must(hash(raw) === source.get(path) && manifest.inputLocks[path] === source.get(path),
      'Source lock hash mismatch: ' + path)
    lockBytes[path] = raw
  }
  const sbomRaw = await boundedBytes(join(stage,'SBOM.json'),16*MiB)
  const sbomSha256 = manifest.files.find(file => file.path === 'SBOM.json').sha256
  must(hash(sbomRaw) === sbomSha256, 'Staged SBOM changed')
  const sbom = validateSBOM(JSON.parse(sbomRaw.toString('utf8')),manifest)
  const dependencyLocks = verifyLockGraph(manifest, sbom, lockBytes)

  const archiveEntries = [...manifest.files]
  const metadata = new Map()
  for (const path of ['MANIFEST.json','SHA256SUMS.txt']) {
    const raw = await boundedBytes(join(stage,path),16*MiB)
    metadata.set(path,raw)
    archiveEntries.push({path,bytes:raw.length,sha256:hash(raw)})
  }
  must(JSON.stringify(JSON.parse(metadata.get('MANIFEST.json').toString('utf8'))) === JSON.stringify(manifest),
    'Staged manifest changed')
  archiveEntries.sort((a,b)=>a.path<b.path?-1:a.path>b.path?1:0)
  const stageSums = archiveEntries.filter(entry=>entry.path !== 'SHA256SUMS.txt')
    .map(entry=>entry.sha256+'  '+entry.path+'\n').join('')
  must(metadata.get('SHA256SUMS.txt').equals(Buffer.from(stageSums)), 'Staged checksum file changed')
  const root = dirname(stage), zip = name + '.zip', installer = name + '-setup.exe', sums = name + '-SHA256SUMS.txt'
  const artifactPaths = [zip, installer, sums]
  const before = await captureInventory(root,artifactPaths,{limit:2048*MiB})
  const measured = parseSums(before)
  const rawSums = await boundedBytes(join(root,sums),4*MiB)
  must(hash(rawSums) === measured.get(sums), 'Release checksum file changed')
  const expected = parseSums(rawSums)
  must(expected.size === 2 && expected.has(zip) && expected.has(installer), 'Exact release checksum set required')
  for (const path of [zip,installer]) must(expected.get(path) === measured.get(path),'Release checksum mismatch: ' + path)
  const archive = await verifyWindowsZip(join(root,zip),archiveEntries)
  const installerHeader = await verifyWindowsInstallerHeader(join(root,installer))
  must(before.equals(await captureInventory(root,artifactPaths,{limit:2048*MiB})), 'Release artifacts changed during verification')
  for (const [path,raw] of metadata) must(raw.equals(await boundedBytes(join(stage,path),16*MiB)),
    'Staged metadata changed during verification: ' + path)
  return {
    sourceSha256: hash(sourceRaw), sourceHead: head,
    bundleManifestSha256: hash(metadata.get('MANIFEST.json')),
    sbomSha256,
    releaseSumsSha256: measured.get(sums), archiveProof: archive.status,
    installerFormat: installerHeader.status, dependencyLocks, releaseStatus:'HOLD'
  }
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const [command,...args] = process.argv.slice(2)
  const sourceRoot = fileURLToPath(new URL('../',import.meta.url))
  if (command === 'freeze' && args.length === 1) {
    const raw = await captureSource(sourceRoot)
    await writeFile(args[0],raw,{flag:'wx'})
    console.log(hash(raw))
  } else if (command === 'verify' && args.length === 5) {
    const [stage,version,freeze,pin,head] = args
    const raw = await boundedBytes(freeze,4*MiB)
    must(/^[a-f0-9]{64}$/.test(pin) && hash(raw) === pin,'Independent source snapshot hash mismatch')
    must(raw.equals(await captureSource(sourceRoot)),'Checkout changed after source freeze')
    const proof = await verifyWindowsCandidate(stage,version,head,sourceRoot,raw)
    must(raw.equals(await captureSource(sourceRoot)),'Checkout changed during package verification')
    must(raw.equals(await boundedBytes(freeze,4*MiB)),'Independent source snapshot changed')
    console.log(JSON.stringify(proof))
  } else throw Error('Expected freeze FILE or verify STAGE VERSION FREEZE SHA256 HEAD')
}
