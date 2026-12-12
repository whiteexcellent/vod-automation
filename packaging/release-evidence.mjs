// Offline, read-only QA evidence verifier. Never signs, extracts, executes,
// builds, fetches, publishes or marks a product acceptance gate complete.
import { createHash, createPublicKey, verify as verifySignature } from 'node:crypto'
import { execFileSync } from 'node:child_process'
import { lstat, open, opendir, realpath } from 'node:fs/promises'
import { basename, dirname, isAbsolute, join, relative, resolve, sep } from 'node:path'
import { fileURLToPath } from 'node:url'
import { inspectWeb, verifyBundle } from './bundle.mjs'
import { verifyArchive } from './linux-archive.mjs'
import { verifyWindowsInstallerHeader, verifyWindowsZip } from './windows-archive.mjs'
import { projectNoticePath, validateReviewRecord, verifyLockGraph, verifyProjectNoticeBytes } from './review-contract.mjs'

const MiB = 1024 * 1024
const maxFiles = 10000
const maxSource = 256 * MiB
const maxPackage = 2048 * MiB
const maxMetadata = 16 * MiB
const maxSums = 4 * MiB
const sha = value => typeof value === 'string' && /^[a-f0-9]{64}$/.test(value)
const commitID = value => typeof value === 'string' && /^[a-f0-9]{40}$/.test(value)
const must = (ok, message) => { if (!ok) throw Error('Release evidence: ' + message) }
const hash = bytes => createHash('sha256').update(bytes).digest('hex')
const utf8 = bytes => new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(bytes)
const ordered = values => [...values].sort()
const same = (a, b) => JSON.stringify(a) === JSON.stringify(b)
const fields = (obj, names) => obj && typeof obj === 'object' && !Array.isArray(obj) &&
  same(ordered(Object.keys(obj)), ordered(names.split(',')))
const localPath = value => process.platform === 'win32' ? value.toLowerCase() : value

function safePath(path) {
  return typeof path === 'string' && path.length <= 512 && path.split('/').every(part =>
    /^[a-zA-Z0-9_.-]+$/.test(part) && part !== '.' && part !== '..' &&
    !['.git','.legacy-local','.tools'].includes(part.toLowerCase()) &&
    !part.endsWith('.') && !/^(?:con|prn|aux|nul|com[1-9]|lpt[1-9])(?:\.|$)/i.test(part))
}

function sourcePath(path) {
  if (!safePath(path)) return false
  const parts = path.toLowerCase().split('/')
  // These are never source inputs in this repository. Fail rather than
  // silently skipping unexpected tracked/local files, including obvious secrets.
  return !parts.some(part => ['.git','.legacy-local','.tools','.cache','node_modules','dist','build','data'].includes(part) ||
    (/^\.env(?:\.|$)/.test(part) && part !== '.env.example') ||
    /(?:^client_secret|^credentials|^config\.local\.json$|token.*\.json$)/i.test(part) ||
    /\.(?:pem|key|pfx|p12|sqlite|sqlite3|db|exe|zip|tar|gz|mp4|mkv|dpapi|aesgcm|credential-key)$/i.test(part))
}

async function directory(root) {
  const absolute = resolve(root)
  must(!absolute.split(sep).some(part => part.toLowerCase() === '.legacy-local'), 'Protected evidence directory')
  const st = await lstat(absolute)
  must(st.isDirectory() && !st.isSymbolicLink() &&
    localPath(await realpath(absolute)) === localPath(absolute), 'Indirect directory')
  return absolute
}

async function below(root, path, kind = 'file') {
  must(safePath(path), 'Unsafe relative path')
  let full = root
  const parts = path.split('/')
  for (let i = 0; i < parts.length; i++) {
    full = join(full, parts[i])
    const stat = await lstat(full)
    must(!stat.isSymbolicLink() &&
      (i < parts.length - 1 || kind === 'dir' ? stat.isDirectory() : stat.isFile() && stat.nlink === 1),
    'Non-regular or linked entry: ' + path)
  }
  return full
}

const sameStat = (a, b) => a.dev === b.dev && a.ino === b.ino &&
  a.size === b.size && a.mtimeMs === b.mtimeMs && a.ctimeMs === b.ctimeMs && a.nlink === b.nlink

// Read from one handle, with a hard cap and a before/after identity check.
// The caller must still freeze a private tree and exclude concurrent writers.
async function measure(root, path, limit, collect = false) {
  const full = await below(root, path)
  const before = await lstat(full)
  must(before.size <= limit, 'File exceeds evidence limit: ' + path)
  const handle = await open(full, 'r')
  try {
    const start = await handle.stat()
    must(start.isFile() && start.nlink === 1 && sameStat(before, start), 'File changed at open: ' + path)
    const digest = createHash('sha256')
    const buf = Buffer.alloc(64 * 1024), chunks = []
    let bytes = 0
    for (;;) {
      const { bytesRead } = await handle.read(buf, 0, buf.length, null)
      if (!bytesRead) break
      bytes += bytesRead
      must(bytes <= limit && bytes <= start.size, 'File grew during read: ' + path)
      const chunk = buf.subarray(0, bytesRead)
      digest.update(chunk)
      if (collect) chunks.push(Buffer.from(chunk))
    }
    const after = await handle.stat()
    must(bytes === start.size && sameStat(start, after) && sameStat(after, await lstat(await below(root, path))),
      'File changed during read: ' + path)
    return { bytes, sha256: digest.digest('hex'), ...(collect ? { raw: Buffer.concat(chunks) } : {}) }
  } finally { await handle.close() }
}

async function pinned(root, path, expected, limit = maxSums) {
  must(sha(expected), 'Missing or invalid trusted SHA-256 pin')
  const result = await measure(root, path, limit, true)
  must(result.sha256 === expected, 'Pinned hash mismatch: ' + path)
  return result.raw
}

export function parseSums(raw) {
  must(raw.length > 0 && raw.length <= maxSums, 'Invalid checksum manifest size')
  const value = utf8(raw)
  must(/\n$/.test(value), 'Checksum manifest needs a final newline')
  const lines = value.slice(0, -1).split(/\r?\n/)
  must(lines.length <= maxFiles, 'Too many checksum records')
  const result = new Map(), aliases = new Set()
  for (const line of lines) {
    const match = /^([a-f0-9]{64})  (.+)\r?$/.exec(line)
    must(match && safePath(match[2]), 'Invalid checksum record')
    const path = match[2], alias = path.toLowerCase()
    must(!aliases.has(alias), 'Duplicate or case-colliding checksum path: ' + path)
    aliases.add(alias)
    result.set(path, match[1])
  }
  return result
}

function git(root, args) {
  // Do not inherit local Git repository/index redirection or fsmonitor
  // hooks when measuring the explicitly supplied QA checkout.
  const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
    !/^GIT_(?:DIR|WORK_TREE|COMMON_DIR|INDEX_FILE|OBJECT_DIRECTORY|ALTERNATE_OBJECT_DIRECTORIES|CONFIG(?:_|$))/i.test(key)))
  return execFileSync('git', ['--no-optional-locks','-c','core.fsmonitor=false','-c','core.untrackedCache=false', ...args], {
    cwd: root, encoding: 'buffer', windowsHide: true, maxBuffer: maxSums,
    timeout: 15000, env: { ...env, GIT_OPTIONAL_LOCKS: '0' }
  })
}

function requireGitRoot(root) {
  must(localPath(resolve(utf8(git(root, ['rev-parse','--show-toplevel'])).trim())) === localPath(root),
    'Source root is not the Git root')
}

async function revision(root) {
  requireGitRoot(root)
  const commit = utf8(git(root, ['rev-parse','--verify','HEAD'])).trim()
  must(commitID(commit), 'Invalid Git revision')
  return { commit, dirty: git(root, ['status','--porcelain=v1','--untracked-files=normal','-z']).length > 0 }
}

function gitPaths(root) {
  // A clean status is not trustworthy if tracked paths are hidden by
  // skip-worktree or assume-unchanged index flags.
  const visibility = utf8(git(root, ['ls-files','-v','--cached','-z']))
  must(!visibility || (visibility.endsWith('\0') && visibility.slice(0,-1).split('\0').every(row=>row.startsWith('H '))),
    'Hidden or nonregular tracked Git index entry')
  const raw = utf8(git(root, ['ls-files','--cached','--others','--exclude-standard','-z']))
  must(raw.endsWith('\0'), 'Empty or invalid Git source inventory')
  const paths = raw.slice(0, -1).split('\0')
  return checkedPaths(paths, sourcePath)
}

function checkedPaths(paths, predicate = safePath) {
  must(paths.length > 0 && paths.length <= maxFiles, 'Invalid file inventory count')
  const seen = new Set()
  for (const path of paths) {
    must(predicate(path), 'Unsafe or excluded inventory path')
    must(!seen.has(path.toLowerCase()), 'Duplicate or case-colliding inventory path')
    seen.add(path.toLowerCase())
  }
  return ordered(paths)
}

export async function captureInventory(root, paths, { source = false, limit = maxSource } = {}) {
  root = await directory(root)
  let total = 0
  const rows = []
  for (const path of checkedPaths(paths, source ? sourcePath : safePath)) {
    const file = await measure(root, path, Math.min(limit - total, source ? 32 * MiB : maxPackage))
    total += file.bytes
    rows.push(file.sha256 + '  ' + path)
  }
  return Buffer.from(rows.join('\n') + '\n', 'utf8')
}

export async function verifyInventory(root, raw, paths, options) {
  const expected = parseSums(raw)
  const actual = parseSums(await captureInventory(root, paths, options))
  must(same(ordered(expected.keys()), ordered(actual.keys())), 'Missing or extra inventory entry')
  for (const [path, digest] of expected) must(actual.get(path) === digest, 'Inventory hash mismatch: ' + path)
  return expected
}

export async function captureSource(root) {
  root = await directory(root)
  const before = await revision(root)
  const raw = await captureGitInventory(root)
  must(same(before, await revision(root)), 'Source revision changed')
  return raw
}

// Inventory-only API for synthetic unborn Git repos; a complete freeze
// also requires the exact existing HEAD and dirty-state check.
export async function captureGitInventory(root) {
  root = await directory(root)
  requireGitRoot(root)
  const paths = gitPaths(root)
  const raw = await captureInventory(root, paths, { source: true })
  must(same(paths, gitPaths(root)), 'Source inventory changed')
  return raw
}

export async function verifyGitInventory(root, raw) {
  root = await directory(root)
  requireGitRoot(root)
  const paths = gitPaths(root)
  const result = await verifyInventory(root, raw, paths, { source: true })
  must(same(paths, gitPaths(root)), 'Source inventory changed')
  return result
}

async function verifySource(root, raw, expectedRevision) {
  must(fields(expectedRevision, 'commit,dirty') && commitID(expectedRevision.commit) &&
    typeof expectedRevision.dirty === 'boolean', 'Invalid expected Git revision')
  root = await directory(root)
  must(same(await revision(root), expectedRevision), 'Source revision or dirty state mismatch')
  const result = await verifyGitInventory(root, raw)
  must(same(await revision(root), expectedRevision), 'Source revision changed')
  return result
}

// Enumerate only bounded, regular trees before invoking existing bundle/web
// readers. Do not traverse arbitrary symlinks or allow giant JSON/index files.
async function tree(root, limit, maxDepth) {
  root = await directory(root)
  const result = []
  let entries = 0, total = 0
  async function walk(full, prefix, depth) {
    must(depth <= maxDepth, 'Tree depth exceeds evidence limit')
    for await (const entry of await opendir(full)) {
      must(++entries <= maxFiles, 'Tree exceeds evidence entry limit')
      const path = prefix + entry.name
      must(safePath(path), 'Invalid tree entry')
      const next = join(full, entry.name)
      const st = await lstat(next)
      must(!st.isSymbolicLink(), 'Linked tree entry: ' + path)
      if (st.isDirectory()) {
        must((prefix === '' && ['web','assets'].includes(entry.name)) ||
          path === 'web/dist' || path === 'web/dist/assets', 'Unexpected tree directory: ' + path)
        await walk(next, path + '/', depth + 1)
      } else {
        must(st.isFile() && st.nlink === 1 && st.size > 0, 'Non-regular or empty tree entry: ' + path)
        if (['MANIFEST.json','SBOM.json','SHA256SUMS.txt','THIRD-PARTY-NOTICES.txt','index.html'].includes(entry.name))
          must(st.size <= maxMetadata, 'Oversized metadata: ' + path)
        total += st.size
        must(total <= limit, 'Tree exceeds evidence byte limit')
        result.push(path)
      }
    }
  }
  await walk(root, '', 0)
  return checkedPaths(result)
}

export async function captureDist(root) {
  const paths = await tree(root, maxSource, 1)
  must(same(paths, ordered(await inspectWeb(root))), 'Unexpected dist inventory')
  return captureInventory(root, paths, { limit: maxSource })
}

async function verifyDist(root, raw) {
  const actual = parseSums(await captureDist(root))
  const expected = parseSums(raw)
  must(same(ordered(expected.keys()), ordered(actual.keys())), 'Missing or extra dist entry')
  for (const [path, digest] of actual) must(expected.get(path) === digest, 'Dist hash mismatch: ' + path)
  return expected
}

export async function readFrozenArtifacts(evidence, pins) {
  const root = await directory(evidence)
  must(fields(pins, 'revision,sourceSha256,coreSha256,distSha256'), 'Missing freeze pins')
  const raw = await pinned(root, 'source-before.sha256', pins.sourceSha256)
  for (const name of ['source-after.sha256','source-pre-browser.sha256'])
    must(raw.equals(await pinned(root, name, pins.sourceSha256)), 'Source phase mismatch')
  const source = parseSums(raw)
  must([...source.keys()].every(sourcePath), 'Invalid source inventory path')
  const core = await measure(root, 'core.exe', maxPackage)
  must(sha(pins.coreSha256) && core.bytes > 0 && core.sha256 === pins.coreSha256, 'Frozen Core hash mismatch')
  const dist = await pinned(root, 'web-dist.sha256', pins.distSha256)
  must(dist.equals(await pinned(root, 'web-dist-after.sha256', pins.distSha256)), 'Dist phase mismatch')
  const distRoot = await below(root, 'web/dist', 'dir')
  const expectedDist = await verifyDist(distRoot, dist)
  return { sourceRaw: raw, sourceFiles: source.size, coreSha256: core.sha256, distFiles: expectedDist.size }
}

export async function verifyFreeze(repo, evidence, pins) {
  const root = await directory(evidence)
  must(fields(pins, 'revision,sourceSha256,coreSha256,distSha256'), 'Missing freeze pins')
  const raw = await pinned(root, 'source-before.sha256', pins.sourceSha256)
  await verifySource(repo, raw, pins.revision)
  const frozen = await readFrozenArtifacts(root, pins)
  must(raw.equals(frozen.sourceRaw), 'Source evidence changed')
  await verifySource(repo, frozen.sourceRaw, pins.revision)
  return {
    result: 'verified-local-freeze-bytes', revision: pins.revision, sourceFiles: frozen.sourceFiles,
    sourceSha256: pins.sourceSha256, coreSha256: frozen.coreSha256, distSha256: pins.distSha256,
    distFiles: frozen.distFiles, releaseStatus: 'HOLD'
  }
}

function canonicalJSON(raw, label) {
  const value = JSON.parse(utf8(raw))
  must(raw.equals(Buffer.from(JSON.stringify(value, null, 2) + '\n')), 'Noncanonical or ambiguous ' + label)
  return value
}

function expectedName(target, version) {
  must(['windows-amd64','linux-amd64'].includes(target) &&
    typeof version === 'string' && /^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})$/.test(version),
  'Invalid target or version')
  return 'vod-automation-studio-' + version + '-' + target
}

function validateNoticeMetadata(manifest, sbom, text, source) {
  const notices = manifest.notices
  must(fields(notices, 'projectLicenseFound,missingText') && typeof notices.projectLicenseFound === 'boolean' &&
    Array.isArray(notices.missingText) && notices.missingText.length <= maxFiles, 'Invalid notice metadata')
  const [preamble, ...sections] = text.replace(/\r\n/g, '\n').split(/^={72}\n/m)
  const lines = preamble.split('\n')
  must(lines[0] === 'VOD Automation Studio - third-party notices' &&
    lines.includes('FFmpeg, FFprobe and WebView2 are external dependencies and are not distributed in this bundle.'),
  'Required notice headings missing')
  const blocks = new Map()
  for (const section of sections) {
    const [heading, ...body] = section.split('\n')
    const name = /^npm: /.test(heading) ? heading.split(' (')[0] : heading
    if (!blocks.has(name)) blocks.set(name, [])
    const bodyText = body.join('\n').trim()
    const noticeParts = bodyText.split(/^--- [a-zA-Z0-9._-]+ ---\n?/m)
    const hasText = noticeParts.slice(1).some(part => part.trim().length > 0)
    blocks.get(name).push({ heading, bodyText, hasText })
  }
  const requireText = (heading, message) => {
    const entries = blocks.get(heading)
    must(entries?.length === 1 && entries[0].hasText, message)
  }
  requireText('Go standard library and runtime (go1.27.5)', 'Missing Go runtime notice text')
  if (manifest.installer) requireText('NSIS installer runtime (3.13)', 'Installer notice missing')
  const go = new Set(manifest.binaries.flatMap(binary => binary.dependencies.map(dep => dep.module + '@' + dep.version)))
  for (const dep of go) requireText('Go: ' + dep, 'Missing Go dependency notice')
  const npm = new Map()
  for (const dep of sbom.web.installed) {
    if (dep.scope === 'build/dev-only' && dep.path !== 'node_modules/vite') continue
    const key = dep.name + '@' + dep.version
    if (!npm.has(key)) npm.set(key, [])
    npm.get(key).push(dep.declaredLicense)
  }
  const declaredMissing = []
  for (const [dep, licenses] of npm) {
    const entries = blocks.get('npm: ' + dep)
    must(entries?.length === licenses.length, 'Missing or duplicate npm dependency notice')
    const remaining = [...licenses]
    for (const entry of entries) {
      if (entry.hasText) {
        const index = remaining.findIndex(license=>entry.heading === 'npm: '+dep+(license?' ('+license+')':''))
        must(index >= 0, 'Notice license metadata differs from SBOM: '+dep)
        remaining.splice(index,1)
        continue
      }
      const match = /\(declared: (.+)\)$/.exec(entry.heading)
      const index = match ? remaining.indexOf(match[1]) : -1
      must(match && index >= 0 &&
        entry.bodyText.includes('The installed locked package omits a standalone license/notice file.') &&
        entry.bodyText.includes('Determine whether its code is included and obtain the original notice before public redistribution.'),
      'Missing npm notice text without explicit declaration')
      remaining.splice(index,1)
      declaredMissing.push(JSON.stringify([dep, match[1]]))
    }
  }
  const recordedMissing = []
  for (const entry of notices.missingText) {
    must(fields(entry, 'dependency,declaredLicense') && typeof entry.declaredLicense === 'string' &&
      npm.get(entry.dependency)?.includes(entry.declaredLicense),
    'Missing-notice declaration inconsistent')
    recordedMissing.push(JSON.stringify([entry.dependency, entry.declaredLicense]))
  }
  must(same(ordered(recordedMissing), ordered(declaredMissing)), 'Missing-notice declarations differ from notice file')
  const sourceLicense = [...source.keys()].some(path => !path.includes('/') &&
    /^(?:licen[cs]e|copying|unlicense)(?:[._-]|$)/i.test(path))
  must(notices.projectLicenseFound === sourceLicense, 'Project license status differs from frozen source')
  const warning = 'No project-level license file was found at build time; distribution rights require separate review.'
  if (notices.projectLicenseFound) {
    requireText('Project-provided license/notice files', 'Project license notice missing')
    must(!lines.includes(warning), 'Conflicting project license warning')
  } else must(lines.includes(warning), 'Missing project-license warning')
  return {
    projectLicenseFound: notices.projectLicenseFound, missingText: notices.missingText.length,
    redistribution: 'not-established'
  }
}

function verifyRecordedBuild(manifest, revision, source, target, dist) {
  must(fields(manifest.sourceRevision, 'commit,dirty') &&
    manifest.sourceRevision.commit === revision.commit && manifest.sourceRevision.dirty === revision.dirty,
  'Bundle source revision mismatch')
  must(manifest.node === 'v24.19.0' && manifest.installer === target.startsWith('windows'), 'Build tool or installer status mismatch')
  const locks = ['go.sum','web/package-lock.json', ...(manifest.installer ? ['desktop/go.sum'] : [])]
  must(fields(manifest.inputLocks, locks.join(',')), 'Missing or extra build lock')
  for (const path of locks) must(sha(manifest.inputLocks[path]) && manifest.inputLocks[path] === source.get(path), 'Build lock mismatch: ' + path)
  for (const binary of manifest.binaries) {
    const program = binary.file.replace(/\.exe$/, '')
    const module = 'github.com/whiteexcellent/vod-automation'
    must(binary.go === 'go1.27.5' &&
      binary.entrypoint === module + (program === 'vod-studio' ? '/desktop' : '/cmd/' + program) &&
      binary.mainModule.module === module + (program === 'vod-studio' ? '/desktop' : ''),
    'Recorded binary build identity mismatch: ' + binary.file)
  }
  const web = manifest.files.filter(file => file.path.startsWith('web/dist/'))
  must(web.length === dist.size, 'Bundle web inventory mismatch')
  for (const file of web) must(file.sha256 === dist.get(file.path.slice('web/dist/'.length)), 'Bundle web hash mismatch: ' + file.path)
  must(sha(source.get('packaging/FFMPEG.txt')) &&
    manifest.files.find(file => file.path === 'FFMPEG.txt')?.sha256 === source.get('packaging/FFMPEG.txt'),
  'External dependency notice differs from source')
}

async function absent(root, path) {
  must(safePath(path), 'Unsafe signature path')
  try { await lstat(join(root, path)); return false }
  catch (error) { if (error.code === 'ENOENT') return true; throw error }
}

export async function verifyArtifactSignature(root, file, measured, target, version, key) {
  const raw = (await measure(root, file + '.update.json', 16 * 1024, true)).raw
  const signature = (await measure(root, file + '.update.sig', 64, true)).raw
  must(key.length === 32 && signature.length === 64, 'Invalid Ed25519 key/signature length')
  const publicKey = createPublicKey({ key: Buffer.concat([Buffer.from('302a300506032b6570032100','hex'), key]), format: 'der', type: 'spki' })
  must(verifySignature(null, raw, publicKey, signature), 'Update signature is not trusted: ' + file)
  const json = utf8(raw), data = JSON.parse(json)
  const expected = { schema: 1, version, os: target.split('-')[0], arch: 'amd64', file, bytes: measured.bytes, sha256: measured.sha256 }
  // All expected values are ASCII, with no whitespace in strings. Reject
  // duplicate/escaped keys, noncanonical numbers and ambiguous representations.
  must(fields(data, Object.keys(expected).join(',')) &&
    Object.entries(expected).every(([key, value]) => data[key] === value) &&
    json.replace(/[ \t\r\n]/g, '') === JSON.stringify(data),
  'Signed update manifest does not bind exact artifact: ' + file)
  return { file, status: 'ed25519-verified', manifestSha256: hash(raw), signatureSha256: hash(signature) }
}

async function verifyPackages(root, plan, source, dist, keyFile) {
  const name = expectedName(plan.target, plan.version)
  must(fields(plan.bundle, 'path,manifestSha256') && safePath(plan.bundle.path) &&
    basename(plan.bundle.path) === name && safePath(plan.extracted) && plan.extracted !== plan.bundle.path,
  'Invalid staged/extracted bundle paths')
  const stage = await below(root, plan.bundle.path, 'dir')
  const extracted = await below(root, plan.extracted, 'dir')
  must(localPath(stage) !== localPath(extracted) &&
    !localPath(stage + sep).startsWith(localPath(extracted + sep)) &&
    !localPath(extracted + sep).startsWith(localPath(stage + sep)), 'Extracted tree is not independent')
  for (const dir of [stage, extracted]) await tree(dir, maxPackage, 3)
  const manifestRaw = await pinned(stage, 'MANIFEST.json', plan.bundle.manifestSha256, maxMetadata)
  must(manifestRaw.equals(await pinned(extracted, 'MANIFEST.json', plan.bundle.manifestSha256, maxMetadata)),
    'Extracted manifest differs')
  const manifest = canonicalJSON(manifestRaw, 'bundle manifest')
  const fullLinux = plan.target === 'linux-amd64' && Object.hasOwn(manifest,'linuxSetup')
  const strict = plan.schema === 2
  // A full delivery must never use its own embedded source hash as trust.
  const options = { requireSBOM:true, ...(fullLinux || (strict && plan.target === 'linux-amd64') ?
    { requireLinuxSetup:true, sourceSha256:plan.source.sha256 } : {}) }
  const actual = await verifyBundle(stage, plan.target, plan.version, options)
  const extractedManifest = await verifyBundle(extracted, plan.target, plan.version, options)
  must(same(manifest, actual) && same(actual, extractedManifest), 'Bundle manifests differ')
  verifyRecordedBuild(manifest, plan.revision, source, plan.target, dist)
  const sbom = canonicalJSON((await measure(stage, 'SBOM.json', maxMetadata, true)).raw, 'SBOM')
  const noticeText = utf8((await measure(stage, 'THIRD-PARTY-NOTICES.txt', maxMetadata, true)).raw)
  const notices = validateNoticeMetadata(manifest, sbom, noticeText, source)
  let reviewEvidence = { status:'not-checked-legacy-plan', dependencyLocks:'not-checked' }
  if (strict) {
    must(plan.revision.dirty === false && manifest.webBuild === 'fresh', 'Reviewed evidence requires clean source and fresh web build')
    must(notices.projectLicenseFound && notices.missingText === 0, 'Unresolved project or dependency license evidence')
    const locks = {}
    for (const path of Object.keys(manifest.inputLocks)) {
      locks[path] = await pinned(root, 'source-locks/'+path, source.get(path), 32*MiB)
    }
    const dependencyLocks = verifyLockGraph(manifest,sbom,locks)
    const projectFiles = new Map()
    for (const path of [...source.keys()].filter(projectNoticePath)) {
      projectFiles.set(path,await pinned(root,'source-locks/'+path,source.get(path),2*MiB))
    }
    verifyProjectNoticeBytes(noticeText,projectFiles)
    must(safePath(plan.review.path) && plan.review.path.startsWith('reviews/'), 'Review record must be under reviews/')
    const reviewRoot = await below(root,'reviews','dir')
    const inTree = (p,base) => localPath(p) === localPath(base) || localPath(p).startsWith(localPath(base+sep))
    must(!inTree(reviewRoot,stage) && !inTree(stage,reviewRoot) && !inTree(reviewRoot,extracted) &&
      !inTree(extracted,reviewRoot) && !inTree(reviewRoot,dirname(stage)) && !inTree(dirname(stage),reviewRoot),
      'Review records must be separate from artifact and extracted trees')
    const record = canonicalJSON(await pinned(root,plan.review.path,plan.review.sha256,maxSums),'review record')
    const reviewed = validateReviewRecord(record,plan)
    const usedHashes = new Set()
    for (const item of reviewed) {
      must(safePath(item.report.path) && item.report.path.startsWith('reviews/') &&
        item.report.path.toLowerCase() !== plan.review.path.toLowerCase(), 'Review report must be a separate reviews/ file')
      const report = await pinned(root,item.report.path,item.report.sha256,maxMetadata)
      must(report.length > 0 && !usedHashes.has(item.report.sha256), 'Empty or reused review report')
      usedHashes.add(item.report.sha256)
    }
    reviewEvidence = { status:'pinned-review-records-verified-only', dependencyLocks,
      reviewRecordSha256:plan.review.sha256, categories:reviewed.map(({kind,reviewer,status,report})=>({kind,reviewer,declaredStatus:status,reportSha256:report.sha256})),
      reviewerAuthenticity:'not-verified', reviewContents:'not-independently-assessed' }
  }
  const sumsRoot = await directory(dirname(stage))
  const sums = parseSums(await pinned(sumsRoot, name + '-SHA256SUMS.txt', plan.releaseSumsSha256))
  const expected = plan.target === 'windows-amd64' ? [name + '.zip', name + '-setup.exe'] : [name + '.tar.gz']
  must(same(ordered(sums.keys()), ordered(expected)), 'Missing or extra release artifact checksum')
  const mode = plan.signature?.mode
  must(mode === 'unsigned' ? fields(plan.signature, 'mode') && keyFile === undefined :
    mode === 'ed25519' && fields(plan.signature, 'mode,keySha256') && sha(plan.signature.keySha256) && typeof keyFile === 'string',
  'Explicit signature policy and independent key required')
  let key
  if (mode === 'ed25519') {
    const keyPath = resolve(keyFile)
    const rel = relative(root, keyPath)
    must(rel === '..' || rel.startsWith('..' + sep) || isAbsolute(rel),
      'Trusted key must be supplied outside candidate evidence root')
    key = await pinned(await directory(dirname(keyPath)), basename(keyPath), plan.signature.keySha256, 32)
    must(key.length === 32, 'Invalid trusted key length')
  }
  const artifacts = []
  const archiveEntries = [...manifest.files]
  for (const path of ['MANIFEST.json','SHA256SUMS.txt']) archiveEntries.push({path,...await measure(stage,path,maxMetadata)})
  archiveEntries.sort((a,b)=>a.path<b.path?-1:a.path>b.path?1:0)
  let archiveProof = 'not-checked-legacy-plan'
  let installerFormat = plan.target.startsWith('windows') ? 'not-checked-legacy-plan' : 'not-applicable'
  for (const file of expected) {
    const measured = await measure(sumsRoot, file, maxPackage)
    must(measured.bytes > 0 && measured.sha256 === sums.get(file), 'Release artifact hash mismatch: ' + file)
    if (fullLinux && file.endsWith('.tar.gz')) {
      const verified = await verifyArchive(join(sumsRoot,file),name,archiveEntries)
      must(verified.archiveSha256 === measured.sha256 && verified.archiveBytes === measured.bytes, 'Linux archive changed since independent hash check')
      archiveProof = 'ustar-payload-verified'
    } else if (strict && file.endsWith('.zip')) {
      await verifyWindowsZip(join(sumsRoot,file),archiveEntries)
      must(same(await measure(sumsRoot,file,maxPackage),measured),'Windows ZIP changed since independent hash check')
      archiveProof = 'zip32-payload-verified'
    } else if (strict && file.endsWith('-setup.exe')) {
      installerFormat = await verifyWindowsInstallerHeader(join(sumsRoot,file))
      must(same(await measure(sumsRoot,file,maxPackage),measured),'Installer changed since independent hash check')
    }
    let signature
    if (mode === 'ed25519') signature = await verifyArtifactSignature(sumsRoot, file, measured, plan.target, plan.version, key)
    else {
      must(await absent(sumsRoot, file + '.update.json') && await absent(sumsRoot, file + '.update.sig'),
        'Unexpected signature sidecar in unsigned mode')
      signature = { file, status: 'update-signature-absent' }
    }
    artifacts.push({ ...measured, ...signature })
  }
  return {
    result: 'verified-local-package-integrity', target: plan.target, version: plan.version,
    revision: plan.revision, sourceSha256: plan.source.sha256, distSha256: plan.dist.sha256,
    bundleManifestSha256: plan.bundle.manifestSha256, releaseSumsSha256: plan.releaseSumsSha256,
    webBuild: manifest.webBuild, binaryMetadata: 'recorded-metadata-only', sbom: 'schema-2-verified',
    binaries: manifest.binaries.map(binary => {
      const file = manifest.files.find(entry => entry.path === binary.file)
      return { file: binary.file, bytes: file.bytes, sha256: file.sha256 }
    }),
    sbomSha256: manifest.files.find(file => file.path === 'SBOM.json').sha256,
    noticeSha256: manifest.files.find(file => file.path === 'THIRD-PARTY-NOTICES.txt').sha256,
    notices, artifacts, archiveExtraction: 'independent-extracted-tree-parity-only', archiveProof,
    reviewEvidence, installerFormat, installerPayload:plan.target.startsWith('windows') ? 'not-verified' : 'not-applicable',
    authenticode: plan.target.startsWith('windows') ? 'not-checked' : 'not-applicable',
    releaseStatus: 'HOLD'
  }
}

// Exported for bounded synthetic tests; production CLI always obtains the
// source inventory and revision from Git, not a caller-supplied path list.
export async function verifyPackageInputs(root, plan, sourceRaw, distRaw, keyFile) {
  root = await directory(root)
  const strict = plan?.schema === 2
  must(fields(plan, 'schema,target,version,revision,source,dist,bundle,extracted,releaseSumsSha256,signature'+(strict?',review':'')) &&
    [1,2].includes(plan.schema) && (!strict || (fields(plan.review,'path,sha256') && sha(plan.review.sha256))) &&
    fields(plan.source,'path,sha256') && fields(plan.dist,'path,sha256,root') &&
    sha(plan.source.sha256) && sha(plan.dist.sha256) && sha(plan.releaseSumsSha256) &&
    fields(plan.revision,'commit,dirty') && commitID(plan.revision.commit) && typeof plan.revision.dirty === 'boolean',
  'Invalid evidence plan')
  must(hash(sourceRaw) === plan.source.sha256 && hash(distRaw) === plan.dist.sha256, 'Source/dist input pin mismatch')
  const source = parseSums(sourceRaw)
  must([...source.keys()].every(sourcePath), 'Invalid source inventory path')
  const distRoot = await below(root, plan.dist.root, 'dir')
  const dist = await verifyDist(distRoot, distRaw)
  const result = await verifyPackages(root, plan, source, dist, keyFile)
  await verifyDist(distRoot, distRaw)
  return result
}

export async function verifyPackage(repo, planPath, planSha, keyFile, {requireReviewed=false}={}) {
  const root = await directory(dirname(resolve(planPath)))
  const raw = await pinned(root, basename(planPath), planSha, maxSums)
  const plan = canonicalJSON(raw, 'reviewed evidence plan')
  must(!requireReviewed || plan?.schema === 2, 'Reviewed plan schema 2 required')
  must(plan?.source && plan?.dist, 'Missing plan inputs')
  const sourceRaw = await pinned(root, plan.source.path, plan.source.sha256)
  const distRaw = await pinned(root, plan.dist.path, plan.dist.sha256)
  await verifySource(repo, sourceRaw, plan.revision)
  const result = await verifyPackageInputs(root, plan, sourceRaw, distRaw, keyFile)
  await verifySource(repo, sourceRaw, plan.revision)
  return result
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  try {
    const [command, ...args] = process.argv.slice(2)
    if (command === 'capture-source' && args.length === 1) process.stdout.write(await captureSource(args[0]))
    else if (command === 'capture-dist' && args.length === 1) process.stdout.write(await captureDist(args[0]))
    else if (command === 'verify-freeze' && args.length === 7 && ['clean','dirty'].includes(args[3])) {
      const [repo, evidence, commit, state, sourceSha256, coreSha256, distSha256] = args
      console.log(JSON.stringify(await verifyFreeze(repo, evidence, {
        revision: { commit, dirty: state === 'dirty' }, sourceSha256, coreSha256, distSha256
      }), null, 2))
    } else if (['verify-package','verify-reviewed-package'].includes(command) && [3,4].includes(args.length)) {
      const [repo,plan,planSha,keyFile]=args
      console.log(JSON.stringify(await verifyPackage(repo,plan,planSha,keyFile,{requireReviewed:command==='verify-reviewed-package'}), null, 2))
    } else throw Error('Expected capture-source REPO | capture-dist DIST | verify-freeze REPO EVIDENCE COMMIT clean|dirty SOURCE_SHA CORE_SHA DIST_SHA | verify-package|verify-reviewed-package REPO PLAN PLAN_SHA [TRUSTED_PUBLIC_KEY]')
  } catch (error) {
    console.error(String(error.message))
    process.exitCode = 1
  }
}
