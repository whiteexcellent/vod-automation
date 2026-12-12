// Local dependency inventory; deliberately not an SPDX/CycloneDX certification.
// Lock integrity strings describe the locked archives, not verified installed bytes.
import { lstat, readFile, writeFile } from 'node:fs/promises'
import { join } from 'node:path'

export const sbomPath = 'SBOM.json'
export const sbomVersion = 1
const format = 'vod-automation-dependency-inventory'
const order = (a, b) => a < b ? -1 : a > b ? 1 : 0
const must = (ok, message) => { if (!ok) throw new Error('SBOM: ' + message) }
const text = value => typeof value === 'string' && value.length > 0 && value.length <= 1024 && !/[\x00-\x1f\x7f]/.test(value)
const nullableText = value => value === null || text(value)
const sha256 = value => typeof value === 'string' && /^[a-f0-9]{64}$/.test(value)
const keys = (obj, expected) => obj && typeof obj === 'object' && !Array.isArray(obj) &&
  Object.keys(obj).sort().join(',') === expected.split(',').sort().join(',')
const lockedPath = path => typeof path === 'string' &&
  /^node_modules\/(?:@[\w.-]+\/)?[\w.-]+(?:\/node_modules\/(?:@[\w.-]+\/)?[\w.-]+)*$/.test(path) &&
  !path.split('/').some(p => p === '.' || p === '..')
const modulePath = path => typeof path === 'string' && /^[A-Za-z0-9_.~/-]+$/.test(path) &&
  !path.split('/').some(p => p === '.' || p === '..' || !p)
const goVersion = value => typeof value === 'string' && /^v[A-Za-z0-9.+-]+$/.test(value)
const goIntegrity = value => typeof value === 'string' && /^h1:[A-Za-z0-9+/=]+$/.test(value)
const npmIntegrity = value => value === null || (text(value) && /^(?:sha(?:1|256|384|512)-[A-Za-z0-9+/=]+)(?: sha(?:1|256|384|512)-[A-Za-z0-9+/=]+)*$/.test(value))
const declaration = value => text(value) ? value : null
const scope = entry => entry.dev === true ? 'build/dev-only' : 'runtime-lock-graph'
const external = (target, linuxSetup = false) => [
  { name: 'FFmpeg', bundled: false, version: null },
  { name: 'FFprobe', bundled: false, version: null },
  ...(target === 'windows-amd64' ? [{ name: 'Microsoft Edge WebView2 Runtime', bundled: false, version: null }] : []),
  ...(linuxSetup ? ['Bash','GNU coreutils','systemd','local account tools','util-linux flock'].map(name=>({name,bundled:false,version:null})) : [])
]

async function localPackage(web, path) {
  // Reject symlinks/junctions at every path component, not just the package leaf.
  let dir = web
  for (const part of path.split('/')) {
    dir = join(dir, part)
    const stat = await lstat(dir)
    must(stat.isDirectory() && !stat.isSymbolicLink(), 'Non-regular installed package path: ' + path)
  }
  const pkgPath = join(dir, 'package.json')
  const stat = await lstat(pkgPath)
  must(stat.isFile() && !stat.isSymbolicLink() && stat.size <= 2 * 1024 * 1024, 'Invalid installed package metadata: ' + path)
  return JSON.parse(await readFile(pkgPath, 'utf8'))
}

export async function inspectNpm(web, lock) {
  const root = await lstat(web)
  must(root.isDirectory() && !root.isSymbolicLink(), 'Invalid web dependency root')
  must(lock?.lockfileVersion === 3 && lock.packages && typeof lock.packages === 'object' &&
    !Array.isArray(lock.packages), 'Expected npm lockfile version 3')
  const installed = [], absentOptional = []
  for (const [path, entry] of Object.entries(lock.packages).sort(([a], [b]) => order(a,b))) {
    if (!path) continue
    must(lockedPath(path) && entry && text(entry.version) && entry.link !== true &&
      npmIntegrity(entry.integrity ?? null), 'Invalid locked dependency: ' + path)
    const record = {
      path, version: entry.version, scope: scope(entry), optional: entry.optional === true,
      lockIntegrity: entry.integrity ?? null, lockDeclaredLicense: declaration(entry.license)
    }
    let pkg
    try { pkg = await localPackage(web, path) } catch (error) {
      // A present package missing package.json is corrupt, not an absent optional dependency.
      if (entry.optional === true && error.code === 'ENOENT') {
        try { await lstat(join(web, path)) } catch (statError) {
          if (statError.code === 'ENOENT') {
            absentOptional.push(record)
            continue
          }
          throw statError
        }
      }
      throw error
    }
    const name = entry.name ?? path.split('node_modules/').at(-1)
    must(pkg.version === entry.version && pkg.name === name && text(pkg.name),
      'Installed web dependency name/version differs from lock: ' + path)
    const declaredLicense = declaration(pkg.license)
    must(declaredLicense === null || record.lockDeclaredLicense === null ||
      declaredLicense === record.lockDeclaredLicense, 'Installed license metadata differs from lock: ' + path)
    installed.push({ ...record, name: pkg.name, declaredLicense, concludedLicense: null })
  }
  return { installed, absentOptional }
}

export function createSBOM(details, npm) {
  return {
    schemaVersion: sbomVersion, format, target: details.target, version: details.version,
    go: {
      evidence: 'go version -m',
      // Keep each binary's separate versions (e.g. Core vs Studio x/sys).
      binaries: details.binaries.map(binary => ({
        ...binary, mainModule: { ...binary.mainModule, concludedLicense: null },
        dependencies: binary.dependencies.map(dep => ({ ...dep, concludedLicense: null })),
        runtimeConcludedLicense: null
      }))
    },
    web: {
      evidence: 'installed locked npm package metadata; not an analysis of emitted assets',
      webBuild: details.webBuild,
      buildProvenance: details.webBuild === 'fresh' ? 'local-graph-at-packaging' : 'prebuilt-assets-build-graph-unverified',
      hostPlatform: process.platform, hostArch: process.arch,
      lockSha256: details.inputLocks['web/package-lock.json'],
      ...npm
    },
    externalPrerequisites: external(details.target, Object.hasOwn(details,'linuxSetup')),
    installer: details.installer ? { name: 'NSIS', version: '3.13', scope: 'separate-installer-runtime', concludedLicense: null } : null,
    licenseReview: 'declarations and notice texts are evidence only; null means unknown or not concluded',
    ...(Object.hasOwn(details,'linuxSetup') ? {linuxSetup:details.linuxSetup} : {})
  }
}

function same(a, b) { return JSON.stringify(a) === JSON.stringify(b) }

function validGoDependency(dep) {
  return keys(dep, 'module,version,integrity') && modulePath(dep.module) && goVersion(dep.version) && goIntegrity(dep.integrity)
}

function validMain(mod) {
  return keys(mod, 'module,version,integrity') && modulePath(mod.module) &&
    (mod.version === '(devel)' || goVersion(mod.version)) && (mod.integrity === null || goIntegrity(mod.integrity))
}

export function validateSBOM(sbom, manifest) {
  const hasSetup=Object.hasOwn(manifest,'linuxSetup')
  must(!hasSetup || manifest.target === 'linux-amd64','Linux setup inventory scope')
  must(keys(sbom, 'schemaVersion,format,target,version,go,web,externalPrerequisites,installer,licenseReview' +
    (hasSetup ? ',linuxSetup' : '')) &&
    sbom.schemaVersion === sbomVersion && sbom.format === format, 'Unsupported inventory schema or format')
  must(sbom.target === manifest.target && sbom.version === manifest.version, 'Distribution identity mismatch')
  const expectedFiles = manifest.target === 'windows-amd64'
    ? ['vod-core.exe','vod-maintenance.exe','vod-tray.exe','vod-studio.exe'] : ['vod-core','vod-maintenance']
  must(Array.isArray(manifest.binaries) && same(manifest.binaries.map(b => b?.file), expectedFiles),
    'Missing or unexpected Go binary metadata')
  for (const binary of manifest.binaries) {
    must(keys(binary, 'file,entrypoint,go,mainModule,dependencies') && /^go[0-9.]+$/.test(binary.go) &&
      modulePath(binary.entrypoint) && validMain(binary.mainModule) && Array.isArray(binary.dependencies) &&
      binary.dependencies.every(validGoDependency), 'Invalid Go binary module metadata')
    const modules = binary.dependencies.map(dep => dep.module)
    must(modules.every((module,i) => i === 0 || order(modules[i-1],module) < 0), 'Duplicate or unordered Go dependencies')
  }
  const expected = createSBOM(manifest, { installed: [], absentOptional: [] })
  if (hasSetup) must(same(sbom.linuxSetup,expected.linuxSetup),'Linux setup source inventory differs from manifest')
  must(same(sbom.go, expected.go), 'Go binary inventory differs from manifest metadata')
  must(same(sbom.externalPrerequisites, expected.externalPrerequisites) &&
    same(sbom.installer, expected.installer) && sbom.licenseReview === expected.licenseReview,
    'External prerequisite, installer or license-review metadata mismatch')
  const web = sbom.web
  must(keys(web, 'evidence,webBuild,buildProvenance,hostPlatform,hostArch,lockSha256,installed,absentOptional') &&
    web.evidence === expected.web.evidence && web.webBuild === expected.web.webBuild &&
    web.buildProvenance === expected.web.buildProvenance && text(web.hostPlatform) && text(web.hostArch) &&
    sha256(web.lockSha256) && web.lockSha256 === expected.web.lockSha256 &&
    Array.isArray(web.installed) && Array.isArray(web.absentOptional) &&
    web.installed.length > 0 && web.installed.length + web.absentOptional.length <= 10000,
    'Invalid web dependency scope or provenance')
  const paths = new Set()
  for (const [records, present] of [[web.installed,true], [web.absentOptional,false]]) {
    let prior = ''
    for (const dep of records) {
      must(keys(dep, 'path,version,scope,optional,lockIntegrity,lockDeclaredLicense' +
        (present ? ',name,declaredLicense,concludedLicense' : '')) && lockedPath(dep.path) &&
        text(dep.version) && ['runtime-lock-graph','build/dev-only'].includes(dep.scope) &&
        typeof dep.optional === 'boolean' && npmIntegrity(dep.lockIntegrity) && nullableText(dep.lockDeclaredLicense) &&
        order(prior,dep.path) < 0 && !paths.has(dep.path), 'Invalid or duplicate locked npm dependency')
      if (present) must(text(dep.name) && nullableText(dep.declaredLicense) && dep.concludedLicense === null &&
        (dep.declaredLicense === null || dep.lockDeclaredLicense === null || dep.declaredLicense === dep.lockDeclaredLicense),
        'Invalid installed dependency license or name')
      else must(dep.optional, 'Absent npm dependency is not optional')
      paths.add(dep.path)
      prior = dep.path
    }
  }
  must(web.installed.some(dep => dep.scope === 'runtime-lock-graph') &&
    web.installed.some(dep => dep.path === 'node_modules/vite' && dep.name === 'vite'),
    'Required web graph metadata missing')
  return sbom
}

export async function writeSBOM(stage, sbom) {
  await writeFile(join(stage, sbomPath), JSON.stringify(sbom, null, 2) + '\n', { flag: 'wx' })
}

export async function readSBOM(stage, manifest) {
  const path = join(stage, sbomPath)
  const stat = await lstat(path)
  must(stat.isFile() && !stat.isSymbolicLink() && stat.size > 0 && stat.size <= 16 * 1024 * 1024, 'Invalid inventory file')
  return validateSBOM(JSON.parse(await readFile(path, 'utf8')), manifest)
}
