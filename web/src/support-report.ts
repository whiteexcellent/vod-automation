// Closed selection and bounded response contract. Transport is supplied by a
// future authenticated local operator session; no default fetch or credentials.
export const SUPPORT_REPORT_PATH = '/api/v1/diagnostics/support-report'
export const SUPPORT_REPORT_FILENAME = 'support-report.zip'
export const MAX_SUPPORT_REPORT_BYTES = 256 * 1024
export const MAX_SUPPORT_EVENTS = 1024

// Must match diagnostics.Mask(Operation) in Go; never pass arbitrary bits.
export const supportOperations = [
  'core', 'queue', 'media', 'workflow', 'archive', 'backup', 'restore',
  'remote', 'update', 'authentication', 'provider',
] as const
export type SupportOperation = typeof supportOperations[number]
export type SupportSelection = {
  consent: boolean
  includeHealth: boolean
  operations: readonly SupportOperation[]
  maxEvents: number
  includeCorrelation: boolean
}
export type SupportReportRequest = {
  consent: true
  include_health?: true
  operations?: number
  max_events?: number
  include_correlation?: true
}

export function supportReportRequest(selection: SupportSelection): SupportReportRequest {
  if (selection.consent !== true || typeof selection.includeHealth !== 'boolean' ||
      typeof selection.includeCorrelation !== 'boolean' || !Array.isArray(selection.operations)) {
    throw new Error('invalid support report selection')
  }
  let mask = 0
  for (const operation of selection.operations) {
    const index = supportOperations.indexOf(operation)
    if (index < 0 || (mask & (1 << index)) !== 0) throw new Error('invalid support report selection')
    mask |= 1 << index
  }
  if (!selection.includeHealth && !mask || !mask && selection.includeCorrelation ||
      mask && (!Number.isSafeInteger(selection.maxEvents) || selection.maxEvents < 1 || selection.maxEvents > MAX_SUPPORT_EVENTS)) {
    throw new Error('invalid support report selection')
  }
  const result: SupportReportRequest = { consent: true }
  if (selection.includeHealth) result.include_health = true
  if (mask) {
    result.operations = mask
    result.max_events = selection.maxEvents
    if (selection.includeCorrelation) result.include_correlation = true
  }
  return result
}

// The caller owns the authenticated same-origin POST transport (including
// CSRF, redirect:error, credentials policy, and no retry). Never supply a URL
// or a transport based only on an online/demo flag. The handler is unmounted.
export type SupportReportTransport = (selection: SupportReportRequest, signal: AbortSignal, format?: "json") => Promise<Response>

export async function readSupportReport(response: Response, signal: AbortSignal, json = false): Promise<Blob> {
  const type = json ? "application/json" : "application/zip"
  const filename = json ? "support-report.json" : SUPPORT_REPORT_FILENAME
  const reject = async (): Promise<never> => {
    // Do not buffer or display server error bodies, even on a bad response.
    void response.body?.cancel().catch(() => {})
    throw new Error('support report unavailable')
  }
  const declared = response.headers.get('Content-Length') ?? ''
  const length = /^[1-9]\d{0,5}$/.test(declared) ? Number(declared) : 0
  if (signal.aborted || response.status !== 200 || response.redirected || response.type === 'opaque' ||
      response.headers.get('Content-Type') !== type ||
      response.headers.get('Content-Disposition') !== `attachment; filename="${filename}"` ||
      response.headers.has('Content-Encoding') || length < 4 || length > MAX_SUPPORT_REPORT_BYTES || !response.body) {
    return reject()
  }
  const bytes = new Uint8Array(length)
  const reader = response.body.getReader()
  let offset = 0
  let finished = false
  const abort = () => { void reader.cancel().catch(() => {}) }
  signal.addEventListener('abort', abort, { once: true })
  try {
    if (signal.aborted) throw new Error('support report unavailable')
    while (true) {
      const {done, value} = await reader.read()
      if (signal.aborted) throw new Error('support report unavailable')
      if (done) break
      if (value.byteLength > length - offset) throw new Error('support report unavailable')
      bytes.set(value, offset)
      offset += value.byteLength
    }
    if (offset !== length || !json && (bytes[0] !== 0x50 || bytes[1] !== 0x4b || bytes[2] !== 3 || bytes[3] !== 4)) {
      throw new Error('support report unavailable')
    }
    // Length/signature fence for the trusted server-generated response, not
    // a general archive validator or an invitation to extract untrusted ZIPs.
    if (json) JSON.parse(new TextDecoder("utf-8", {fatal:true}).decode(bytes))
    finished = true
    return new Blob([bytes.buffer], {type})
  } finally {
    signal.removeEventListener('abort', abort)
    if (!finished) void reader.cancel().catch(() => {})
    reader.releaseLock()
  }
}

export async function requestSupportReport(transport: SupportReportTransport, selection: SupportSelection, signal: AbortSignal, format?: "json"): Promise<Blob> {
  const request = supportReportRequest(selection)
  if (signal.aborted) throw new Error('support report unavailable')
  return readSupportReport(await transport(request, signal, format), signal, format === "json")
}

// Only call after the current authenticated scope and request epoch are
// rechecked by the panel. The browser chooses the actual save location.
export function downloadSupportReport(blob: Blob): void {
  if (!['application/zip','application/json'].includes(blob.type) || blob.size < 4 || blob.size > MAX_SUPPORT_REPORT_BYTES) throw new Error('support report unavailable')
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  try {
    link.href = url
    link.download = blob.type === "application/json" ? "support-report.json" : SUPPORT_REPORT_FILENAME
    document.body.append(link)
    link.click()
  } finally {
    link.remove()
    // Give the browser time to consume the object URL; it contains only the
    // bounded archive and is neither stored nor shared by Studio.
    setTimeout(() => URL.revokeObjectURL(url), 1000)
  }
}

/** Return a preview only for the still-current authenticated request. */
export async function prepareSupportPreview(transport: SupportReportTransport, selection: SupportSelection, signal: AbortSignal, current: () => boolean): Promise<{blob: Blob; text: string}> {
  const check = () => { if (signal.aborted || !current()) throw new Error('support report unavailable') }
  check()
  const request = supportReportRequest(selection)
  const response = await new Promise<Response>((resolve,reject) => {
    const abort = () => reject(new Error('support report unavailable'))
    signal.addEventListener('abort', abort, {once: true})
    try {
      transport(request, signal, 'json').then(response => {
        signal.removeEventListener('abort', abort)
        if (signal.aborted) {
          void response.body?.cancel().catch(() => {})
          abort()
        } else resolve(response)
      }, error => { signal.removeEventListener('abort', abort); reject(error) })
    } catch (error) {
      signal.removeEventListener('abort', abort)
      reject(error)
    }
  })
  if (signal.aborted || !current()) {
    void response.body?.cancel().catch(() => {})
    throw new Error('support report unavailable')
  }
  const expected = response.headers.get('X-Report-Sha256') ?? ''
  if (!/^[a-f0-9]{64}$/.test(expected)) {
    void response.body?.cancel().catch(() => {})
    throw new Error('support report unavailable')
  }
  const blob = await readSupportReport(response, signal, true)
  check()
  const bytes = await blob.arrayBuffer()
  const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', bytes))
  if (Array.from(digest, byte => byte.toString(16).padStart(2,'0')).join('') !== expected) throw new Error('support report unavailable')
  const text = new TextDecoder('utf-8', {fatal:true}).decode(bytes)
  const sections = JSON.parse(text)
  const names = [ ...(request.include_health ? ['health.json'] : []), ...(request.operations ? ['diagnostics.json'] : []) ]
  if (!sections || Array.isArray(sections) || typeof sections !== 'object' || Object.keys(sections).length !== names.length ||
      names.some(name => !Object.hasOwn(sections,name) || !sections[name] || typeof sections[name] !== 'object' || Array.isArray(sections[name]))) throw new Error('support report unavailable')
  check()
  return {blob,text}
}
