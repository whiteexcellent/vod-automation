// The distribution boundary is an explicit allowlist, never a repository copy.
// All commands operate on a newly created staging directory or a verified bundle.
import { createHash } from 'node:crypto'
import { createReadStream, constants } from 'node:fs'
import { copyFile, lstat, mkdir, readFile, readdir, unlink, writeFile } from 'node:fs/promises'
import { execFileSync } from 'node:child_process'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { createSBOM, inspectNpm, readSBOM, sbomPath, sbomVersion, writeSBOM } from './sbom.mjs'
import { addDelivery, captureLinuxSource, extraLinuxFiles, readFreeze, runtimeAliases, setupNotices, verifyDelivery } from './linux-delivery.mjs'

const project = fileURLToPath(new URL('../', import.meta.url))
const utf8 = 'utf8'
const files = {
  'windows-amd64': ['vod-core.exe', 'vod-maintenance.exe', 'vod-tray.exe', 'vod-studio.exe', 'README.txt'],
  'linux-amd64': ['vod-core', 'vod-maintenance', 'vod-automation.service', 'README.md']
}
const common = ['FFMPEG.txt', 'THIRD-PARTY-NOTICES.txt']
const asset = /^[a-zA-Z0-9][a-zA-Z0-9_.-]*-[a-zA-Z0-9_-]{6,}\.(?:js|css|svg|png|jpe?g|webp|ico|woff2?)$/
const adminMediaWorker = /^admin-media-worker-[0-9a-f]{16}\.js$/
const legal = /^(?:licen[cs]e|copying|copyright|notice|patents|unlicense)(?:[._-][a-zA-Z0-9._-]+)?$/i
const targetOK = target => Object.hasOwn(files, target)
const versionOK = version => typeof version === 'string' && /^\d+\.\d+\.\d+$/.test(version)
const order = (a, b) => a < b ? -1 : a > b ? 1 : 0
const must = (condition, message) => { if (!condition) throw new Error(message) }

async function regular(path, kind) {
  const s = await lstat(path)
  must(!s.isSymbolicLink() && (kind === 'dir' ? s.isDirectory() : s.isFile() && s.nlink === 1),
    'Non-regular distribution entry: ' + path)
  return s
}

export async function digest(path) {
  const hash = createHash('sha256')
  for await (const part of createReadStream(path)) hash.update(part)
  return hash.digest('hex')
}

async function listTree(root, prefix = '') {
  await regular(root, 'dir')
  const result = []
  for (const name of (await readdir(root)).sort(order)) {
    const rel = prefix + name
    // Avoid case collisions, control characters, and ambiguous checksum paths.
    must(/^[a-zA-Z0-9_.-]+$/.test(name) && !name.startsWith('.') && !name.endsWith('.'),
      'Invalid bundle path: ' + rel)
    const path = join(root, name)
    const stat = await lstat(path)
    must(!stat.isSymbolicLink(), 'Symbolic link or junction in bundle: ' + rel)
    if (stat.isDirectory()) {
      must(['web', 'web/dist', 'web/dist/assets'].includes(rel), 'Unexpected bundle directory: ' + rel)
      result.push(...await listTree(path, rel + '/'))
    } else {
      must(stat.isFile() && stat.nlink === 1 && stat.size > 0, 'Empty, linked or non-regular bundle file: ' + rel)
      result.push({ rel, path, size: stat.size })
    }
  }
  return result.sort((a, b) => order(a.rel, b.rel))
}

export async function inspectWeb(root) {
  await regular(root, 'dir')
  const top = (await readdir(root)).sort(order)
  must(top.join(',') === 'assets,index.html', 'Unexpected files in web/dist; rebuild a clean UI')
  const index = join(root, 'index.html')
  await regular(index, 'file')
  await regular(join(root, 'assets'), 'dir')
  const names = (await readdir(join(root, 'assets'))).sort(order)
  must(names.length > 0 && names.length <= 2048, 'Missing or too many web assets')
  const seen = new Set()
  let workerSeen = false
  for (const name of names) {
    must(asset.test(name) && !seen.has(name.toLowerCase()), 'Unexpected or duplicate web asset: ' + name)
    if (name.toLowerCase().startsWith('admin-media-worker')) {
      must(adminMediaWorker.test(name) && !workerSeen, 'Unexpected or duplicate admin media worker asset: ' + name)
      workerSeen = true
    }
    seen.add(name.toLowerCase())
    const stat = await regular(join(root, 'assets', name), 'file')
    must(stat.size > 0, 'Empty web asset: ' + name)
  }
  const html = await readFile(index, utf8)
  const refs = [...html.matchAll(/\b(?:src|href)=["'](?:\/|\.\/)?assets\/([^"']+)["']/g)].map(m => m[1])
  must(refs.some(ref => ref.endsWith('.js')) && refs.every(ref => names.includes(ref)),
    'Web index is missing its bundled JavaScript or references missing assets')
  return ['index.html', ...names.map(name => 'assets/' + name)]
}

export async function stageWeb(source, stage) {
  const entries = await inspectWeb(source)
  await regular(stage, 'dir')
  const output = join(stage, 'web', 'dist')
  await mkdir(join(stage, 'web'))
  await mkdir(output)
  await mkdir(join(output, 'assets'))
  for (const entry of entries) {
    await copyFile(join(source, entry), join(output, entry), constants.COPYFILE_EXCL)
  }
  await inspectWeb(output)
}

export async function checkWebEnvironment(web = join(project, 'web')) {
  // Vite injects VITE_* variables and loads .env files. Refuse to package with
  // local build-time configuration rather than accidentally embedding it.
  must(!Object.keys(process.env).some(key => /^VITE_/i.test(key)), 'Remove VITE_* environment variables before a distribution build')
  must(!(await readdir(web)).some(name => /^\.env(?:\.|$)/i.test(name) && name !== '.env.example'),
    'Local web .env files must be absent for a distribution build')
}

async function inventory(stage, target, finalized, schemaVersion, linuxSetup = false) {
  must(targetOK(target), 'Unsupported bundle target: ' + target)
  await regular(stage, 'dir')
  await regular(join(stage, 'web'), 'dir')
  const web = await inspectWeb(join(stage, 'web', 'dist'))
  const expected = new Set([...files[target], ...common, ...web.map(path => 'web/dist/' + path)])
  if (schemaVersion === 2) expected.add(sbomPath)
  if (linuxSetup) {
    must(target === 'linux-amd64' && schemaVersion === 2, 'Linux setup files require Linux manifest schema 2')
    for (const path of extraLinuxFiles) expected.add(path)
  }
  if (finalized) for (const path of ['MANIFEST.json', 'SHA256SUMS.txt']) expected.add(path)
  const actual = await listTree(stage)
  for (const item of actual) must(expected.delete(item.rel), 'Unexpected file in distribution: ' + item.rel)
  must(expected.size === 0, 'Missing distribution files: ' + [...expected].join(', '))
  return actual
}

async function hashInventory(entries) {
  const result = []
  for (const { rel, path, size } of entries) result.push({ path: rel, bytes: size, sha256: await digest(path) })
  return result
}

function checksums(entries) {
  return entries.map(entry => entry.sha256 + '  ' + entry.path + '\n').join('')
}

export async function writeManifest(stage, details) {
  const { target, version, webBuild } = details
  must(versionOK(version) && ['fresh', 'prebuilt'].includes(webBuild), 'Invalid manifest metadata')
  const metadata = { ...details, schemaVersion: 2, sbom: { path: sbomPath, schemaVersion: sbomVersion } }
  const entries = await inventory(stage, target, false, metadata.schemaVersion, Object.hasOwn(metadata,'linuxSetup'))
  await readSBOM(stage, metadata)
  const payload = await hashInventory(entries)
  await writeFile(join(stage, 'MANIFEST.json'), JSON.stringify({ ...metadata, files: payload }, null, 2) + '\n', { flag: 'wx' })
  const manifestPath = join(stage, 'MANIFEST.json')
  const full = [...payload, { path: 'MANIFEST.json', sha256: await digest(manifestPath) }].sort((a, b) => order(a.path, b.path))
  await writeFile(join(stage, 'SHA256SUMS.txt'), checksums(full), { flag: 'wx' })
  return verifyBundle(stage, target, version, { requireSBOM: true })
}

export async function verifyBundle(stage, expectedTarget, expectedVersion, { requireSBOM = false, requireLinuxSetup = false, sourceSha256 } = {}) {
  await regular(stage, 'dir')
  const manifestPath = join(stage, 'MANIFEST.json')
  await regular(manifestPath, 'file')
  const manifest = JSON.parse(await readFile(manifestPath, utf8))
  must([1,2].includes(manifest.schemaVersion) && targetOK(manifest.target) && versionOK(manifest.version) &&
    ['fresh', 'prebuilt'].includes(manifest.webBuild), 'Invalid distribution manifest')
  must(!requireSBOM || manifest.schemaVersion === 2, 'Distribution SBOM required')
  const hasSetup = Object.hasOwn(manifest,'linuxSetup')
  must(!requireLinuxSetup || (hasSetup && manifest.target === 'linux-amd64' && typeof sourceSha256 === 'string'),
    'Linux delivery and independent source pin required')
  must(!hasSetup || (manifest.target === 'linux-amd64' && manifest.schemaVersion === 2), 'Invalid Linux setup scope')
  must(manifest.schemaVersion === 1 ? !Object.hasOwn(manifest, 'sbom') :
    manifest.sbom?.path === sbomPath && manifest.sbom.schemaVersion === sbomVersion &&
    Object.keys(manifest.sbom).length === 2, 'Invalid distribution SBOM reference')
  must(!expectedTarget || manifest.target === expectedTarget, 'Distribution target mismatch')
  must(!expectedVersion || manifest.version === expectedVersion, 'Distribution version mismatch')
  const entries = await inventory(stage, manifest.target, true, manifest.schemaVersion, hasSetup)
  const payload = await hashInventory(entries.filter(entry => !['MANIFEST.json', 'SHA256SUMS.txt'].includes(entry.rel)))
  must(JSON.stringify(payload) === JSON.stringify(manifest.files), 'Distribution manifest file/hash mismatch')
  const full = [...payload, { path: 'MANIFEST.json', sha256: await digest(manifestPath) }].sort((a, b) => order(a.path, b.path))
  must(await readFile(join(stage, 'SHA256SUMS.txt'), utf8) === checksums(full), 'Distribution SHA256SUMS mismatch')
  if (manifest.schemaVersion === 2) await readSBOM(stage, manifest)
  if (hasSetup) await verifyDelivery(stage, manifest, sourceSha256)
  return manifest
}

// Preserve the exact existing runtime-only format for the unchanged setup
// scripts. The full delivery contains that projection's metadata under fixed
// aliases, and the exact additional support files under flat names.
export async function finalizeLinuxDelivery(stage, details, npm, sourceRoot, raw, sourcePin) {
  must(details.target === 'linux-amd64' && !Object.hasOwn(details,'linuxSetup'), 'Invalid Linux delivery inputs')
  const runtime = await verifyBundle(stage, 'linux-amd64', details.version, {requireSBOM:true})
  const setup = await addDelivery(stage,sourceRoot,raw,sourcePin,runtime)
  for (const [path,alias] of Object.entries(runtimeAliases)) {
    await regular(join(stage,path),'file')
    await copyFile(join(stage,path),join(stage,alias),constants.COPYFILE_EXCL)
    await unlink(join(stage,path))
  }
  const full = {...details,linuxSetup:setup}
  await writeFile(join(stage,'THIRD-PARTY-NOTICES.txt'),
    setupNotices(await readFile(join(stage,runtimeAliases['THIRD-PARTY-NOTICES.txt'])),setup),{flag:'wx'})
  await writeSBOM(stage,createSBOM(full,npm))
  await writeManifest(stage,full)
  return verifyBundle(stage,'linux-amd64',details.version,{requireSBOM:true,requireLinuxSetup:true,sourceSha256:sourcePin})
}

function run(tool, args) {
  return execFileSync(tool, args, { cwd: project, encoding: utf8, windowsHide: true, maxBuffer: 4 * 1024 * 1024 }).trim()
}

function sourceRevision() {
  try {
    if (resolve(run('git', ['rev-parse', '--show-toplevel'])) !== resolve(project)) return null
    const commit = run('git', ['rev-parse', '--verify', 'HEAD'])
    const dirty = run('git', ['status', '--porcelain=v1', '--untracked-files=normal']) !== ''
    return { commit, dirty }
  } catch {
    // Source archives can be built without a Git checkout.
    return null
  }
}

async function inspectBinaries(stage, target, go) {
  const result = []
  const modules = new Map()
  const executables = target.startsWith('windows') ? files[target].filter(name => name.endsWith('.exe')) : ['vod-core', 'vod-maintenance']
  for (const name of executables) {
    const path = join(stage, name)
    await regular(path, 'file')
    const lines = run(go, ['version', '-m', path]).split(/\r?\n/)
    const version = lines[0].match(/: (go[0-9.]+)$/)?.[1]
    const info = Object.fromEntries(lines.filter(line => /^\s+build\t/.test(line)).map(line => {
      const [key, ...value] = line.trim().slice(6).split('=')
      return [key, value.join('=')]
    }))
    const program = name.replace(/\.exe$/, '')
    const entrypoint = lines.find(line => /^\s+path\t/.test(line))?.trim().slice(5)
    const expectedPath = 'github.com/whiteexcellent/vod-automation/' + (program === 'vod-studio' ? 'desktop' : 'cmd/' + program)
    must(version === 'go1.27.5' && info.GOOS === target.split('-')[0] && info.GOARCH === 'amd64' &&
      info.CGO_ENABLED === '0' && info.GOAMD64 === 'v1' && info['-trimpath'] === 'true' &&
      entrypoint === expectedPath && !lines.some(line => /^\s+=>\s/.test(line)),
    'Unexpected Go build metadata for ' + name)
    if (program === 'vod-studio') must(info['-tags'] === 'production', 'Studio must use the production build tag')
    const mainLines = lines.filter(line => /^\s+mod\t/.test(line))
    const [, mainModulePath, mainVersion, mainIntegrity] = mainLines[0]?.trim().split('\t') ?? []
    const expectedMain = 'github.com/whiteexcellent/vod-automation' + (program === 'vod-studio' ? '/desktop' : '')
    must(mainLines.length === 1 && mainModulePath === expectedMain &&
      (mainVersion === '(devel)' || /^v[A-Za-z0-9.+-]+$/.test(mainVersion ?? '')) &&
      (!mainIntegrity || /^h1:[A-Za-z0-9+/=]+$/.test(mainIntegrity)), 'Unexpected Go main module metadata for ' + name)
    const mainModule = { module: mainModulePath, version: mainVersion, integrity: mainIntegrity || null }
    const deps = []
    for (const line of lines.filter(line => /^\s+dep\t/.test(line))) {
      const [, module, version, integrity] = line.trim().split('\t')
      must(/^[A-Za-z0-9_.~/-]+$/.test(module) && !module.split('/').some(p => p === '.' || p === '..' || !p) &&
        /^v[A-Za-z0-9.+-]+$/.test(version) && /^h1:[A-Za-z0-9+/=]+$/.test(integrity ?? ''), 'Unexpected Go dependency metadata')
      const dep = { module, version, integrity }
      modules.set(module + '@' + version, dep)
      deps.push(dep)
    }
    result.push({ file: name, entrypoint, go: version, mainModule, dependencies: deps.sort((a,b) => order(a.module,b.module)) })
  }
  return { binaries: result, modules: [...modules.values()].sort((a,b) => order(a.module + '@' + a.version,b.module + '@' + b.version)) }
}

async function licenseTexts(dir) {
  const texts = []
  for (const name of (await readdir(dir)).filter(name => legal.test(name)).sort(order)) {
    const path = join(dir, name)
    const s = await lstat(path)
    if (s.isDirectory()) continue
    must(s.isFile() && !s.isSymbolicLink() && s.size > 0 && s.size <= 2 * 1024 * 1024,
      'Invalid dependency notice file: ' + name)
    texts.push({ name, text: (await readFile(path, utf8)).replace(/\r\n/g, '\n').trimEnd() })
  }
  return texts
}

const escapeModule = name => name.replace(/[A-Z]/g, char => '!' + char.toLowerCase())

async function writeNotices(stage, go, dependencies, npm, nsis) {
  const [cache, goroot] = run(go, ['env', 'GOMODCACHE', 'GOROOT']).split(/\r?\n/)
  const missingText = []
  const blocks = [
    'VOD Automation Studio - third-party notices',
    'Go notices are copied from the exact modules reported by the compiled binaries.',
    'Web notices cover the installed locked runtime dependency graph and Vite.',
    'Dependency notices do not grant a license to the project itself or certify redistribution.',
    'FFmpeg, FFprobe and WebView2 are external dependencies and are not distributed in this bundle.'
  ]
  const append = (label, texts, metadata = '') => {
    must(texts.length > 0, 'Missing license/notice text for ' + label)
    blocks.push('\n' + '='.repeat(72), label + (metadata ? ' (' + metadata + ')' : ''),
      ...texts.map(({name,text}) => '\n--- ' + name + ' ---\n' + text))
  }
  const projectNotices = await licenseTexts(project)
  const projectLicenseFound = projectNotices.some(({name}) => /^(?:licen[cs]e|copying|unlicense)(?:[._-]|$)/i.test(name))
  if (projectNotices.length) append('Project-provided license/notice files', projectNotices)
  if (!projectLicenseFound) blocks.push('No project-level license file was found at build time; distribution rights require separate review.')
  append('Go standard library and runtime', await licenseTexts(goroot), 'go1.27.5')
  for (const { module, version } of dependencies) {
    const dir = join(cache, escapeModule(module) + '@' + escapeModule(version))
    append('Go: ' + module + '@' + version, await licenseTexts(dir))
  }
  for (const entry of npm.installed) {
    const { path } = entry
    if (entry.scope === 'build/dev-only' && path !== 'node_modules/vite') continue
    const dir = join(project, 'web', path)
    const label = 'npm: ' + entry.name + '@' + entry.version
    const metadata = entry.declaredLicense ?? ''
    const texts = await licenseTexts(dir)
    if (texts.length) append(label, texts, metadata)
    else {
      // Some compiler/transitive npm tarballs declare a license but omit the
      // license text. Do not invent a copyright notice or fetch mutable text.
      // This is an explicit redistribution review gap, not a verified license.
      must(metadata.length > 0 && metadata === entry.lockDeclaredLicense, 'Missing license metadata for ' + label)
      missingText.push({ dependency: entry.name + '@' + entry.version, declaredLicense: metadata })
      blocks.push('\n' + '='.repeat(72), label + ' (declared: ' + metadata + ')',
        'The installed locked package omits a standalone license/notice file.',
        'Determine whether its code is included and obtain the original notice before public redistribution.')
    }
  }
  if (nsis) append('NSIS installer runtime', await licenseTexts(dirname(nsis)), '3.13')
  await writeFile(join(stage, 'THIRD-PARTY-NOTICES.txt'), blocks.join('\n') + '\n', { flag: 'wx' })
  return { projectLicenseFound, missingText }
}

async function finalize(stage, target, version, webBuild, go, nsis, sourceFreeze, sourcePin) {
  must(targetOK(target) && versionOK(version) && ['fresh','prebuilt'].includes(webBuild) && go,
    'Usage: finalize STAGE TARGET VERSION fresh|prebuilt GO [NSIS]')
  await regular(stage, 'dir')
  // A new Linux delivery must use the pre-build source snapshot. Historical
  // runtime-only packages can still be verified, but cannot be newly packed.
  const freeze = target === 'linux-amd64' ? await readFreeze(project,sourceFreeze,sourcePin) : null
  const { binaries, modules } = await inspectBinaries(stage, target, go)
  const lockBytes = await readFile(join(project, 'web', 'package-lock.json'))
  const npm = await inspectNpm(join(project, 'web'), JSON.parse(lockBytes.toString(utf8)))
  const notices = await writeNotices(stage, go, modules, npm, nsis)
  await copyFile(join(project, 'packaging', 'FFMPEG.txt'), join(stage, 'FFMPEG.txt'), constants.COPYFILE_EXCL)
  const lockfiles = ['go.sum', 'web/package-lock.json']
  if (target.startsWith('windows')) lockfiles.push('desktop/go.sum')
  const inputLocks = {}
  for (const path of lockfiles) inputLocks[path] = path === 'web/package-lock.json'
    ? createHash('sha256').update(lockBytes).digest('hex') : await digest(join(project, path))
  const details = {
    target, version, webBuild, node: process.version, installer: Boolean(nsis),
    sourceRevision: freeze ? freeze.revision : sourceRevision(), inputLocks, binaries, notices
  }
  await writeSBOM(stage, createSBOM(details, npm))
  await writeManifest(stage, details)
  if (freeze) {
    await finalizeLinuxDelivery(stage,details,npm,project,freeze.raw,freeze.sha256)
    const after = await readFreeze(project,sourceFreeze,sourcePin)
    must(JSON.stringify(after.revision)===JSON.stringify(freeze.revision),'Source revision changed during finalization')
  }
  if (!notices.projectLicenseFound || notices.missingText.length) {
    console.warn('Development artifact: unresolved licensing review items are recorded in MANIFEST.json and THIRD-PARTY-NOTICES.txt.')
  }
  console.log('Verified bundle: ' + target + ' ' + version + ' (' + webBuild + ' web)')
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const [command, ...args] = process.argv.slice(2)
  if (command === 'check-web-env' && args.length === 0) await checkWebEnvironment()
  else if (command === 'stage-web' && args.length === 2) await stageWeb(...args)
  else if (command === 'capture-linux-source' && args.length === 1) {
    const freeze=await captureLinuxSource(project)
    await writeFile(args[0],freeze.raw,{flag:'wx'})
    console.log(freeze.sha256)
  } else if (command === 'check-linux-source' && args.length === 2) {
    await readFreeze(project,...args)
    console.log('Frozen Linux source matches')
  } else if (command === 'finalize' && args[1] === 'linux-amd64' && args.length === 7) {
    await finalize(...args.slice(0,5),undefined,args[5],args[6])
  } else if (command === 'finalize' && args[1] === 'windows-amd64' && (args.length === 5 || args.length === 6)) await finalize(...args)
  else if (command === 'verify-linux-delivery' && args.length === 3) {
    await verifyBundle(args[0],'linux-amd64',args[1],{requireSBOM:true,requireLinuxSetup:true,sourceSha256:args[2]})
    console.log('Verified Linux delivery/source binding; release HOLD')
  }
  else if (command === 'verify' && args.length === 3) {
    const manifest = await verifyBundle(...args)
    console.log('Verified manifest, SHA-256 hashes and allowlisted bundle contents')
    console.log(manifest.schemaVersion === 2 ? 'Verified SBOM schema and manifest consistency' :
      'Legacy manifest schema 1: no dependency SBOM available')
  } else throw new Error('Expected check-web-env, stage-web, finalize, verify, capture-linux-source, check-linux-source or verify-linux-delivery')
}
