// Pure offline checks of recorded dependency and independent review evidence.
// Matching a reviewer-pinned record does not authenticate a reviewer, execute
// a scanner, prove license rights, or authorize publication.
const must = (ok,message) => { if (!ok) throw Error('Release review: ' + message) }
const same = (a,b) => JSON.stringify(a) === JSON.stringify(b)
const keys = (o, expected) => o && typeof o === 'object' && !Array.isArray(o) &&
  same(Object.keys(o).sort(), expected.split(',').sort())
const sha = s => typeof s === 'string' && /^[a-f0-9]{64}$/.test(s)
const text = s => typeof s === 'string' && s.length > 0 && s.length <= 1024 && !/[\x00-\x1f\x7f]/.test(s)
const declaration = value => text(value) ? value : null
const utf8 = raw => new TextDecoder('utf-8',{fatal:true,ignoreBOM:true}).decode(raw)
const requiredKinds = ['license','sbom','secret-scan','security']
export const projectNoticePath = path => !path.includes('/') && /^(?:licen[cs]e|copying|copyright|notice|patents|unlicense)(?:[._-][A-Za-z0-9._-]+)?$/i.test(path)

export function verifyProjectNoticeBytes(noticeText, files) {
  const blocks = noticeText.replace(/\r\n/g,'\n').split(/^={72}\n/m).slice(1)
    .filter(block=>block.split('\n')[0] === 'Project-provided license/notice files')
  must(blocks.length === 1 && files.size > 0,'Missing pinned project notice block')
  const expected = [...files].sort(([a],[b])=>a<b?-1:a>b?1:0).map(([path,raw])=>{
    const text = utf8(raw).replace(/\r\n/g,'\n').trimEnd()
    must(text.length > 0,'Empty pinned project notice: '+path)
    return '\n--- '+path+' ---\n'+text
  }).join('\n').trim()
  must(blocks[0].split('\n').slice(1).join('\n').trim() === expected,'Project notice bytes differ from pinned source files')
}

export function verifyLockGraph(manifest, sbom, locks) {
  const lockText = utf8(locks['web/package-lock.json']).replace(/\r\n/g,'\n')
  const lock = JSON.parse(lockText)
  must(lockText === JSON.stringify(lock,null,2)+'\n','Noncanonical or ambiguous pinned npm lockfile')
  must(lock?.lockfileVersion === 3 && lock.packages && typeof lock.packages === 'object' &&
    !Array.isArray(lock.packages) && Object.hasOwn(lock.packages,''), 'Invalid pinned npm lockfile')
  const paths = Object.keys(lock.packages).filter(Boolean).sort()
  const installed = new Map(sbom.web.installed.map(dep => [dep.path,dep]))
  const optional = new Map(sbom.web.absentOptional.map(dep => [dep.path,dep]))
  must(paths.length > 0 && paths.length <= 10000 && same(paths,[...installed.keys(),...optional.keys()].sort()),
    'SBOM does not cover the exact pinned npm lock graph')
  for (const path of paths) {
    const entry = lock.packages[path], present = installed.has(path), dep = installed.get(path) ?? optional.get(path)
    must(entry && entry.link !== true && text(entry.version) && dep.version === entry.version &&
      dep.scope === (entry.dev === true ? 'build/dev-only' : 'runtime-lock-graph') && dep.optional === (entry.optional === true) &&
      dep.lockIntegrity === (entry.integrity ?? null) && dep.lockDeclaredLicense === declaration(entry.license) &&
      (present ? dep.name === (entry.name ?? path.split('node_modules/').at(-1)) : entry.optional === true),
      'SBOM dependency differs from pinned npm lock: ' + path)
  }
  const sums = new Map()
  for (const [path,raw] of Object.entries(locks)) {
    if (!path.endsWith('go.sum')) continue
    const records = new Map()
    for (const row of utf8(raw).split(/\r?\n/)) {
      if (!row) continue
      const match = /^(\S+) (\S+) (h1:[A-Za-z0-9+/=]+)$/.exec(row)
      must(match, 'Malformed pinned Go checksum row: ' + path)
      const [,module,version,integrity] = match, key = module+' '+version
      must(!records.has(key), 'Duplicate pinned Go checksum row: '+path)
      records.set(key,integrity)
    }
    sums.set(path,records)
  }
  for (const binary of manifest.binaries) {
    const file = binary.file === 'vod-studio.exe' ? 'desktop/go.sum' : 'go.sum'
    const records = sums.get(file)
    must(records, 'Missing pinned Go checksum file: '+file)
    for (const dep of binary.dependencies) must(records.get(dep.module+' '+dep.version) === dep.integrity,
      'Recorded Go dependency differs from pinned '+file+': '+dep.module)
  }
  return { npm:'exact-lock-inventory-verified', go:'recorded-module-checksums-verified' }
}

export function validateReviewRecord(record, plan) {
  must(keys(record,'schema,target,version,sourceSha256,distSha256,bundleManifestSha256,releaseSumsSha256,reviews') &&
    record.schema === 1 && record.target === plan.target && record.version === plan.version &&
    record.sourceSha256 === plan.source.sha256 && record.distSha256 === plan.dist.sha256 &&
    record.bundleManifestSha256 === plan.bundle.manifestSha256 && record.releaseSumsSha256 === plan.releaseSumsSha256,
    'Review record does not bind exact candidate pins')
  must(Array.isArray(record.reviews) && same(record.reviews.map(r=>r?.kind),requiredKinds),
    'Missing, duplicate or unordered independent review categories')
  const paths = new Set()
  for (const review of record.reviews) {
    must(keys(review,'kind,reviewer,status,report') && text(review.reviewer) && review.reviewer.trim().length > 0 && review.status === 'pass' &&
      keys(review.report,'path,sha256') && typeof review.report.path === 'string' && sha(review.report.sha256),
      'Missing or nonpassing review attestation: '+review.kind)
    const path = review.report.path.toLowerCase()
    must(!paths.has(path),'Review categories require distinct report paths')
    paths.add(path)
  }
  return record.reviews
}
