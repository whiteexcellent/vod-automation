import assert from 'node:assert/strict'
import test from 'node:test'
import {createHash} from 'node:crypto'
import {readFileSync} from 'node:fs'
import {prepareSupportPreview, MAX_SUPPORT_EVENTS, MAX_SUPPORT_REPORT_BYTES, requestSupportReport, readSupportReport, supportOperations, supportReportRequest} from '../src/support-report.ts'
import type {SupportOperation, SupportSelection} from '../src/support-report.ts'

const selection = (patch: Partial<SupportSelection> = {}): SupportSelection => ({
  consent: true, includeHealth: true, operations: [], maxEvents: 32, includeCorrelation: false, ...patch,
})

test('consent is mandatory; health-only request has no diagnostics or arbitrary fields', () => {
  assert.deepEqual(supportReportRequest(selection()), {consent: true, include_health: true})
  assert.throws(() => supportReportRequest(selection({consent: false})))
  assert.throws(() => supportReportRequest(selection({includeHealth: false})))
  assert.throws(() => supportReportRequest(selection({includeCorrelation: true})))
  const extended = {...selection(), path: 'private-fixture', health: {core: 'ready'}, destination: 'external'}
  assert.deepEqual(supportReportRequest(extended), {consent: true, include_health: true})
})

test('closed operation mask matches Go diagnostics enum and event bounds', () => {
  const source = readFileSync(new URL('../../internal/diagnostics/log.go', import.meta.url), 'utf8')
  const names = /var operationNames = \[\.\.\.\]string\{([^}]+)\}/.exec(source)?.[1]
  assert.ok(names)
  assert.deepEqual(JSON.parse('[' + names + ']').slice(1), [...supportOperations])
  for (let i = 0; i < supportOperations.length; i++) {
    assert.deepEqual(supportReportRequest(selection({includeHealth: false, operations: [supportOperations[i]], maxEvents: 1})),
      {consent: true, operations: 2**i, max_events: 1})
  }
  assert.deepEqual(supportReportRequest(selection({operations: supportOperations, maxEvents: MAX_SUPPORT_EVENTS, includeCorrelation: true})),
    {consent: true, include_health: true, operations: 2047, max_events: 1024, include_correlation: true})
  for (const maxEvents of [0, -1, 1025, 1.5, NaN, Infinity]) {
    assert.throws(() => supportReportRequest(selection({operations: ['core'], maxEvents})))
  }
  assert.throws(() => supportReportRequest(selection({operations: ['core', 'core']})))
  assert.throws(() => supportReportRequest(selection({operations: ['arbitrary' as SupportOperation]})))
})

// Only the response length/signature fence is exercised here. A complete
// ZIP/manifest is validated by the Go handler/module tests; no ZIP extraction.
const zipBytes = new Uint8Array([0x50, 0x4b, 3, 4, 7, 9, 11])
const headers = (length = zipBytes.byteLength): HeadersInit => ({
  'Content-Type': 'application/zip',
  'Content-Disposition': 'attachment; filename="support-report.zip"',
  'Content-Length': String(length),
})
const signal = () => new AbortController().signal

test('one explicit authorized transport call accepts a bounded complete response', async () => {
  let calls = 0
  const controller = new AbortController()
  const transport = async (body: unknown, receivedSignal: AbortSignal) => {
    calls++
    assert.deepEqual(body, {consent: true, include_health: true, operations: 1, max_events: 32})
    assert.equal(receivedSignal, controller.signal)
    return new Response(zipBytes, {headers: headers()})
  }
  await assert.rejects(requestSupportReport(transport, selection({consent: false}), controller.signal))
  assert.equal(calls, 0)
  const blob = await requestSupportReport(transport, selection({operations: ['core']}), controller.signal)
  assert.equal(calls, 1)
  assert.equal(blob.type, 'application/zip')
  assert.deepEqual(new Uint8Array(await blob.arrayBuffer()), zipBytes)
  controller.abort()
  await assert.rejects(requestSupportReport(transport, selection({operations: ['core']}), controller.signal))
  assert.equal(calls, 1)
})

test('response rejects errors, encoding, redirected and untrusted representation metadata', async () => {
  for (const [name, value] of [
    ['Content-Type', 'text/html'], ['Content-Disposition', 'attachment; filename="private-fixture.zip"'],
    ['Content-Encoding', 'gzip'], ['Content-Length', '7, 7'], ['Content-Length', '+7'],
    ['Content-Length', String(MAX_SUPPORT_REPORT_BYTES + 1)], ['Content-Length', '0'],
  ]) {
    const invalid = new Headers(headers())
    invalid.set(name, value)
    await assert.rejects(readSupportReport(new Response(zipBytes, {headers: invalid}), signal()), name)
  }
  const missingLength = new Headers(headers())
  missingLength.delete('Content-Length')
  await assert.rejects(readSupportReport(new Response(zipBytes, {headers: missingLength}), signal()))
  const redirected = new Response(zipBytes, {headers: headers()})
  Object.defineProperty(redirected, 'redirected', {value: true})
  await assert.rejects(readSupportReport(redirected, signal()))
  let canceled = false
  const errorBody = new ReadableStream<Uint8Array>({cancel() { canceled = true }})
  await assert.rejects(readSupportReport(new Response(errorBody, {status: 403}), signal()))
  assert.equal(canceled, true)
})

test('bounded stream rejects missing bytes, overrun, non-ZIP bytes and cancellation', async () => {
  await assert.rejects(readSupportReport(new Response(zipBytes, {headers: headers(zipBytes.length + 1)}), signal()))
  await assert.rejects(readSupportReport(new Response(zipBytes, {headers: headers(zipBytes.length - 1)}), signal()))
  await assert.rejects(readSupportReport(new Response(new Uint8Array(7), {headers: headers()}), signal()))
  const full = new Uint8Array(MAX_SUPPORT_REPORT_BYTES)
  full.set(zipBytes)
  assert.equal((await readSupportReport(new Response(full, {headers: headers(full.length)}), signal())).size, full.length)
  const abortController = new AbortController()
  let canceled = false
  const stalled = new ReadableStream<Uint8Array>({
    start(controller) { controller.enqueue(zipBytes.subarray(0, 4)) },
    cancel() { canceled = true },
  })
  const pending = readSupportReport(new Response(stalled, {headers: headers()}), abortController.signal)
  abortController.abort()
  await assert.rejects(pending)
  assert.equal(canceled, true)
})

test('rejection does not wait for underlying cancellation', {timeout: 1000}, async () => {
  const body = new ReadableStream<Uint8Array>({cancel: () => new Promise<void>(() => {})})
  await assert.rejects(readSupportReport(new Response(body, {status: 403}), signal()))
})

test('JSON preview keeps exactly the bytes approved for download', async () => {
  const text = '{"health.json":{"core":"unknown"}}'
  const h = {'Content-Type':'application/json','Content-Length':String(text.length),'Content-Disposition':'attachment; filename="support-report.json"'}
  const blob = await readSupportReport(new Response(text,{headers:h}), signal(), true)
  assert.equal(await blob.text(),text)
  assert.equal(blob.type,'application/json')
  await assert.rejects(readSupportReport(new Response('!'.repeat(text.length),{headers:h}),signal(),true))
})

test('review is fenced by session, consent sections and exact response digest', async () => {
  const data = '{"health.json":{"core":"unknown"}}'
  const digest = (s: string) => createHash('sha256').update(s).digest('hex')
  const response = (text = data, sha = digest(text)) => new Response(text,{headers:{
    'Content-Type':'application/json','Content-Length':String(text.length),
    'Content-Disposition':'attachment; filename="support-report.json"','X-Report-Sha256':sha}})
  const valid = await prepareSupportPreview(async () => response(), selection(), signal(), () => true)
  assert.equal(await valid.blob.text(),valid.text)
  for (const bad of [response(data,digest('different')),response('{"diagnostics.json":{}}'),response('{"health.json":{},"extra":{}}')]) {
    await assert.rejects(prepareSupportPreview(async () => bad,selection(),signal(),()=>true))
  }
  const controller = new AbortController()
  let scope = 'first'
  let deliver!: (r: Response) => void
  const late = prepareSupportPreview(()=>new Promise(resolve=>{deliver=resolve}),selection(),controller.signal,()=>scope==='first')
  scope='second';const stale=response();deliver(stale);await assert.rejects(late);assert.equal(stale.bodyUsed,true)
  const canceled=prepareSupportPreview(()=>new Promise(resolve=>{deliver=resolve}),selection(),controller.signal,()=>true)
  controller.abort();deliver(response());await assert.rejects(canceled)
  let checks=0
  await assert.rejects(prepareSupportPreview(async()=>response(),selection(),signal(),()=>++checks < 4))
})

test('preview cancellation settles even when transport never finishes', {timeout:1000}, async()=>{
  const ctrl=new AbortController()
  const pending=prepareSupportPreview(()=>new Promise<Response>(()=>{}),selection(),ctrl.signal,()=>true)
  ctrl.abort()
  await assert.rejects(pending)
})
