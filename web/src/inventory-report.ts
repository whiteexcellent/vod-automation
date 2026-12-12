export interface InventoryUsage {
  files: number
  bytes: number
}

export interface InventoryFinding {
  count: number
  examples: string[]
}

export interface InventoryNamedUsage {
  name: string
  usage: InventoryUsage
}

export interface InventoryReport {
  scope: 'media_root_direct_entries'
  accounting: 'logical_metadata_only'
  cleanupAuthorized: false
  catalog: InventoryUsage
  registeredDisk: InventoryUsage
  checkpointArtifacts: InventoryUsage
  byType: InventoryNamedUsage[]
  byRole: InventoryNamedUsage[]
  missing: InventoryFinding
  changed: InventoryFinding
  unregisteredMedia: InventoryFinding
  otherEntries: number
  duplicateCopies: { count: number; bytes: number }
  observedLogical: InventoryUsage
  observedByClass: InventoryNamedUsage[]
  producerChannels: Array<{ channelId: string; usage: InventoryUsage }>
  unassignedCatalog: InventoryUsage
  channelOverflowCatalog: InventoryUsage
  jobAssociatedMedia: InventoryFinding
  unknownEntries: number
  nonRegularEntries: number
}

export type InventoryReportError =
  | 'incomplete'
  | 'malformed'
  | 'oversize'
  | 'unsafe_precision'
  | 'unsupported_scope'
  | 'cleanup_authorized'

export type InventoryReportResult =
  | { ok: true; report: InventoryReport }
  | { ok: false; reason: InventoryReportError }

type Parsed<T> = { value: T } | { reason: InventoryReportError }

const MAX_SCAN_ENTRIES = 100_000
const MAX_CHANNELS = 200
const MAX_CLASSES = 32
const MAX_TYPES = 64
const MAX_ROLES = 32
const MAX_EXAMPLES = 50
const MAX_SAFE_BYTES = Number.MAX_SAFE_INTEGER

const isRecord = (value: unknown): value is Record<string, unknown> =>
  !!value && typeof value === 'object' && !Array.isArray(value)

const bad = (reason: InventoryReportError): Parsed<never> => ({ reason })
const fail = (reason: InventoryReportError): InventoryReportResult => ({ ok: false, reason })

function integer(value: unknown, max: number): Parsed<number> {
  if (typeof value !== 'number' || !Number.isFinite(value) || !Number.isInteger(value) || value < 0) return bad('malformed')
  if (!Number.isSafeInteger(value)) return bad('unsafe_precision')
  if (value > max) return bad('oversize')
  return { value }
}

function usage(value: unknown): Parsed<InventoryUsage> {
  if (!isRecord(value)) return bad('malformed')
  if (!('files' in value) || !('bytes' in value)) return bad('incomplete')
  const files = integer(value.files, MAX_SCAN_ENTRIES)
  if ('reason' in files) return files
  const bytes = integer(value.bytes, MAX_SAFE_BYTES)
  if ('reason' in bytes) return bytes
  return { value: { files: files.value, bytes: bytes.value } }
}

function findings(value: unknown): Parsed<InventoryFinding> {
  if (!isRecord(value)) return bad('malformed')
  if (!('count' in value) || !('examples' in value)) return bad('incomplete')
  const count = integer(value.count, MAX_SCAN_ENTRIES)
  if ('reason' in count) return count
  if (!Array.isArray(value.examples)) return bad('malformed')
  if (value.examples.length > MAX_EXAMPLES) return bad('oversize')
  if (value.examples.some(item =>
    typeof item !== 'string' || item.length < 1 || item.length > 256 || /[\u0000-\u001f\u007f]/.test(item)
  )) return bad('malformed')
  if (value.examples.length > count.value) return bad('malformed')
  return { value: { count: count.value, examples: [...value.examples] as string[] } }
}

function namedUsage(
  value: unknown,
  maxEntries: number,
  validName: (name: string) => boolean
): Parsed<InventoryNamedUsage[]> {
  if (!isRecord(value)) return bad('malformed')
  const entries = Object.entries(value)
  if (entries.length > maxEntries) return bad('oversize')
  const result: InventoryNamedUsage[] = []
  entries.sort(([a], [b]) => a < b ? -1 : a > b ? 1 : 0)
  for (const [name, rawUsage] of entries) {
    if (!validName(name)) return bad('malformed')
    const parsed = usage(rawUsage)
    if ('reason' in parsed) return parsed
    result.push({ name, usage: parsed.value })
  }
  return { value: result }
}

function sumUsages(items: readonly InventoryUsage[]): Parsed<InventoryUsage> {
  let files = 0
  let bytes = 0
  for (const item of items) {
    files += item.files
    bytes += item.bytes
    if (!Number.isSafeInteger(files) || !Number.isSafeInteger(bytes)) return bad('unsafe_precision')
    if (files > MAX_SCAN_ENTRIES) return bad('oversize')
  }
  return { value: { files, bytes } }
}

function sameUsage(a: InventoryUsage, b: InventoryUsage): boolean {
  return a.files === b.files && a.bytes === b.bytes
}

function duplicateCopies(value: unknown): Parsed<{ count: number; bytes: number }> {
  if (!isRecord(value)) return bad('malformed')
  if (!('count' in value) || !('bytes' in value)) return bad('incomplete')
  const count = integer(value.count, MAX_SCAN_ENTRIES)
  if ('reason' in count) return count
  const bytes = integer(value.bytes, MAX_SAFE_BYTES)
  if ('reason' in bytes) return bytes
  if ('examples' in value) {
    if (!Array.isArray(value.examples)) return bad('malformed')
    if (value.examples.length > MAX_EXAMPLES) return bad('oversize')
    if (value.examples.length > count.value || value.examples.some(item =>
      typeof item !== 'string' || item.length < 1 || item.length > 256 || /[\u0000-\u001f\u007f]/.test(item)
    )) return bad('malformed')
  }
  return { value: { count: count.value, bytes: bytes.value } }
}

export function parseInventoryReport(value: unknown): InventoryReportResult {
  if (!isRecord(value)) return fail('malformed')
  const required = [
    'scope', 'accounting', 'cleanup_authorized', 'catalog', 'registered_disk', 'checkpoint_artifacts',
    'by_type', 'missing', 'changed', 'orphans', 'other_entries', 'duplicate_copies',
    'observed_logical', 'observed_by_class', 'by_producer_channel', 'unassigned_catalog',
    'channel_overflow_catalog', 'job_associated_media', 'unknown_entries', 'non_regular_entries'
  ]
  if (required.some(key => !(key in value))) return fail('incomplete')
  if (value.scope !== 'media_root_direct_entries' || value.accounting !== 'logical_metadata_only') return fail('unsupported_scope')
  if (typeof value.cleanup_authorized !== 'boolean') return fail('malformed')
  if (value.cleanup_authorized) return fail('cleanup_authorized')

  const catalog = usage(value.catalog)
  const registeredDisk = usage(value.registered_disk)
  const checkpointArtifacts = usage(value.checkpoint_artifacts)
  const byType = namedUsage(value.by_type, MAX_TYPES, name =>
    name.length <= 128 && /^[a-z0-9][a-z0-9.+-]*\/[a-z0-9][a-z0-9.+-]*$/i.test(name)
  )
  const missing = findings(value.missing)
  const changed = findings(value.changed)
  const unregisteredMedia = findings(value.orphans)
  const duplicate = duplicateCopies(value.duplicate_copies)
  const observedLogical = usage(value.observed_logical)
  const observedByClass = namedUsage(value.observed_by_class, MAX_CLASSES, name =>
    /^[a-z][a-z0-9_]{0,63}$/.test(name)
  )
  const producerChannels = namedUsage(value.by_producer_channel, MAX_CHANNELS, name =>
    /^[a-f0-9]{32}$/.test(name)
  )
  const unassignedCatalog = usage(value.unassigned_catalog)
  const channelOverflowCatalog = usage(value.channel_overflow_catalog)
  const jobAssociatedMedia = findings(value.job_associated_media)
  const otherEntries = integer(value.other_entries, MAX_SCAN_ENTRIES)
  const unknownEntries = integer(value.unknown_entries, MAX_SCAN_ENTRIES)
  const nonRegularEntries = integer(value.non_regular_entries, MAX_SCAN_ENTRIES)

  const parsed = [
    catalog, registeredDisk, checkpointArtifacts, byType, missing, changed, unregisteredMedia,
    duplicate, observedLogical, observedByClass, producerChannels, unassignedCatalog,
    channelOverflowCatalog, jobAssociatedMedia, otherEntries, unknownEntries, nonRegularEntries
  ]
  const invalid = parsed.find(item => 'reason' in item)
  if (invalid && 'reason' in invalid) return fail(invalid.reason)

  let byRole: InventoryNamedUsage[] = []
  let byRolePresent = false
  if ('by_role' in value) {
    byRolePresent = true
    const result = namedUsage(value.by_role, MAX_ROLES, name => /^[a-z][a-z0-9_]{0,63}$/.test(name))
    if ('reason' in result) return fail(result.reason)
    byRole = result.value
  }

  if ('reason' in catalog || 'reason' in registeredDisk || 'reason' in checkpointArtifacts ||
      'reason' in byType || 'reason' in missing || 'reason' in changed || 'reason' in unregisteredMedia ||
      'reason' in duplicate || 'reason' in observedLogical || 'reason' in observedByClass ||
      'reason' in producerChannels || 'reason' in unassignedCatalog || 'reason' in channelOverflowCatalog ||
      'reason' in jobAssociatedMedia || 'reason' in otherEntries || 'reason' in unknownEntries ||
      'reason' in nonRegularEntries) return fail('malformed')

  const observedSum = sumUsages(observedByClass.value.map(item => item.usage))
  if ('reason' in observedSum) return fail(observedSum.reason)
  if (!sameUsage(observedSum.value, observedLogical.value)) return fail('malformed')

  const channelSum = sumUsages(producerChannels.value.map(item => item.usage))
  if ('reason' in channelSum) return fail(channelSum.reason)
  const catalogParts = sumUsages([channelSum.value, unassignedCatalog.value, channelOverflowCatalog.value])
  if ('reason' in catalogParts) return fail(catalogParts.reason)
  if (!sameUsage(catalogParts.value, catalog.value)) return fail('malformed')

  const typeSum = sumUsages(byType.value.map(item => item.usage))
  if ('reason' in typeSum) return fail(typeSum.reason)
  if (!sameUsage(typeSum.value, catalog.value)) return fail('malformed')
  if (byRolePresent) {
    const roleSum = sumUsages(byRole.map(item => item.usage))
    if ('reason' in roleSum) return fail(roleSum.reason)
    if (!sameUsage(roleSum.value, catalog.value)) return fail('malformed')
  }

  const classFiles = (name: string) => observedByClass.value.find(item => item.name === name)?.usage.files ?? 0
  if (classFiles('orphan_media_candidate') !== unregisteredMedia.value.count ||
      classFiles('job_associated_media_candidate') !== jobAssociatedMedia.value.count) return fail('malformed')
  if (missing.value.count + changed.value.count > catalog.value.files) return fail('malformed')
  if (registeredDisk.value.files > observedLogical.value.files ||
      registeredDisk.value.bytes > observedLogical.value.bytes ||
      checkpointArtifacts.value.files > observedLogical.value.files ||
      checkpointArtifacts.value.bytes > observedLogical.value.bytes) return fail('malformed')
  if (duplicate.value.count > catalog.value.files || duplicate.value.bytes > catalog.value.bytes) return fail('malformed')
  if (nonRegularEntries.value > unknownEntries.value || otherEntries.value < unknownEntries.value) return fail('malformed')

  return {
    ok: true,
    report: {
      scope: 'media_root_direct_entries',
      accounting: 'logical_metadata_only',
      cleanupAuthorized: false,
      catalog: catalog.value,
      registeredDisk: registeredDisk.value,
      checkpointArtifacts: checkpointArtifacts.value,
      byType: byType.value,
      byRole,
      missing: missing.value,
      changed: changed.value,
      unregisteredMedia: unregisteredMedia.value,
      otherEntries: otherEntries.value,
      duplicateCopies: duplicate.value,
      observedLogical: observedLogical.value,
      observedByClass: observedByClass.value,
      producerChannels: producerChannels.value.map(item => ({ channelId: item.name, usage: item.usage })),
      unassignedCatalog: unassignedCatalog.value,
      channelOverflowCatalog: channelOverflowCatalog.value,
      jobAssociatedMedia: jobAssociatedMedia.value,
      unknownEntries: unknownEntries.value,
      nonRegularEntries: nonRegularEntries.value
    }
  }
}

export function isInventoryEmpty(report: InventoryReport): boolean {
  return report.catalog.files === 0 &&
    report.observedLogical.files === 0 &&
    report.missing.count === 0 &&
    report.changed.count === 0 &&
    report.unregisteredMedia.count === 0 &&
    report.jobAssociatedMedia.count === 0 &&
    report.otherEntries === 0 &&
    report.duplicateCopies.count === 0 &&
    report.unknownEntries === 0 &&
    report.nonRegularEntries === 0
}

// A permission change invalidates in-flight responses, including a disable /
// re-enable cycle that happens before an older request finishes.
export class InventoryRequestFence {
  private generation = 0
  private enabled = false

  observe(enabled: boolean): number {
    if (enabled !== this.enabled) {
      this.enabled = enabled
      this.generation++
    }
    return this.generation
  }

  begin(enabled: boolean): number {
    this.observe(enabled)
    this.generation++
    return this.generation
  }

  accepts(ticket: number, enabled: boolean): boolean {
    this.observe(enabled)
    return enabled && ticket === this.generation
  }
}
