import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { compile } from 'svelte/compiler'
import { render } from 'svelte/server'
import { blank, addClip, exportPayload } from '../src/timeline.ts'
import { HARDWARE_ENCODERS, isHardwareEncoder } from '../src/api.ts'
import { encoderEvidence, qualityGateChecks, qualityGateStatus, mediaExportNonSuccess, parseMediaExportFailure, qualityEvidenceScope, packetEvidenceVerified } from '../src/quality-report.ts'
import { coverMediaURL } from '../src/cover-persistence.ts'
import type { ExportResult, HardwareEncoder, MediaQualityReport, MediaExportFailureResult } from '../src/api.ts'

const openapi = JSON.parse(readFileSync(new URL('../../docs/openapi.json', import.meta.url), 'utf8'))
const source = (relative: string) => readFileSync(new URL(relative, import.meta.url), 'utf8')

test('media export sends only a snake_case explicit hardware choice in encode mode', () => {
  const base = addClip(blank(), 'a'.repeat(32))
  const encode = { ...base, export_mode: 'encode' as const }
  const expected = {
    segments: [{ asset_id: 'a'.repeat(32), start_ms: 0, end_ms: 0 }],
    mode: 'encode',
    name: 'Cut',
    hardware_encoder: 'h264_nvenc'
  }
  assert.deepEqual(exportPayload(encode, ' Cut ', 'h264_nvenc'), expected)
  assert.equal(Object.hasOwn(exportPayload(base, 'Cut', 'h264_nvenc'), 'hardware_encoder'), false)
  assert.equal(Object.hasOwn(exportPayload({ ...base, export_mode: 'copy' }, 'Cut', 'h264_nvenc'), 'hardware_encoder'), false)
  assert.equal(Object.hasOwn(exportPayload(encode, 'Cut', 'not-a-real-encoder' as HardwareEncoder), 'hardware_encoder'), false)
  assert.equal('hardwareEncoder' in exportPayload(encode, 'Cut', 'h264_qsv'), false)
  assert.deepEqual(HARDWARE_ENCODERS, ['h264_nvenc', 'h264_qsv', 'h264_amf', 'h264_vaapi'])
  for (const value of HARDWARE_ENCODERS) assert.equal(isHardwareEncoder(value), true)
  assert.equal(isHardwareEncoder('libx264'), false)
})

test('quality gate preserves unknown and regression as separate states', () => {
  const noGate = { reencoded: true, output: { durationSeconds: 1, sizeBytes: 1, format: 'mp4', streams: [] } } as ExportResult['quality']
  assert.equal(qualityGateStatus(noGate), 'unknown')
  assert.deepEqual(qualityGateChecks(noGate), [])
  const gate: MediaQualityReport = {
    status: 'unknown',
    blocking: false,
    metadataOnly: true,
    packetPtsVerified: false,
    checks: [{ field: 'video.frameCount', status: 'unknown', detail: 'container count unavailable' }]
  }
  const result = { ...noGate, requestedEncoder: 'h264_nvenc', usedEncoder: 'libx264',
    fallbackReason: 'probe_encoder_unavailable',
    hardwareProbe: { encoder: 'h264_nvenc', state: 'unavailable', reason: 'encoder_unavailable' },
    quality: gate }
  assert.equal(qualityGateStatus(result), 'unknown')
  assert.deepEqual(qualityGateChecks(result).map(x => x.status), ['unknown'])
  assert.deepEqual(encoderEvidence(result), {
    requested: 'h264_nvenc',
    used: 'libx264',
    fallbackReason: 'probe_encoder_unavailable',
    probe: { encoder: 'h264_nvenc', state: 'unavailable', reason: 'encoder_unavailable' }
  })
  const regression: MediaQualityReport = { ...gate, status: 'regression', blocking: true,
    checks: [{ field: 'video.colorTransfer', status: 'regression', blocking: true, detail: 'known source tag missing' }] }
  assert.equal(qualityGateStatus({ ...result, quality: regression }), 'regression')
  assert.equal(qualityGateStatus({ ...result, quality: { ...gate, status: 'preserved' } }), 'preserved')
})

test('OpenAPI makes hardware encoder optional and conditional on explicit encode', () => {
  const payload = openapi.components.schemas.MediaExportPayload
  assert.deepEqual(payload.properties.hardware_encoder.enum, HARDWARE_ENCODERS)
  assert.deepEqual(payload.allOf[0].if.required, ['hardware_encoder'])
  assert.equal(payload.allOf[0].then.properties.mode.const, 'encode')
  assert.deepEqual(payload.allOf[0].then.required, ['mode'])
  assert.equal(payload.properties.mode.default, 'auto')
  const job = openapi.components.schemas.Job
  const mediaExport = job.allOf.find((entry: any) => entry.if?.properties?.kind?.const === 'media_export')
  assert(mediaExport)
  assert.equal(mediaExport.then.properties.payload.$ref, '#/components/schemas/MediaExportPayload')
  const success = mediaExport.then.allOf.find((entry:any)=>entry.if.properties.state.const==='succeeded')
  assert.equal(success.then.properties.result.$ref, '#/components/schemas/MediaExportResult')
  assert(success.then.required.includes('result'))
  const failed=mediaExport.then.allOf.find((entry:any)=>entry.if.properties.state.enum?.includes('failed'))
  assert.equal(failed.then.properties.result.$ref,'#/components/schemas/MediaExportFailureResult')
  assert.equal(failed.then.required,undefined) // early failures may lack a receipt
  const report = openapi.components.schemas.MediaExportReport
  assert(report.required.includes('requestedEncoder'))
  assert(report.required.includes('usedEncoder'))
  assert(report.required.includes('quality'))
  assert.deepEqual(openapi.components.schemas.MediaQualityReport.properties.status.enum,
    ['preserved', 'transformed', 'regression', 'unknown'])
  assert.equal(openapi.components.schemas.MediaQualityReport.properties.packetPtsVerified.type,'boolean')
  assert.equal(openapi.components.schemas.MediaQualityReport.properties.packetPtsVerified.const,undefined)
  assert.equal(openapi.components.schemas.MediaQualityReport.properties.metadataOnly.const,undefined)
})

test('cover-specific routes are documented with exact scope and provenance contracts', () => {
  const expected = [
    ['/covers', 'get', 'listCoverDrafts'],
    ['/covers', 'post', 'createCoverDraft'],
    ['/covers/{id}', 'get', 'getCoverDraft'],
    ['/covers/{id}', 'put', 'updateCoverDraft'],
    ['/covers/{id}/export', 'post', 'publishCover'],
    ['/covers/exports/{id}', 'get', 'getCoverExport'],
    ['/covers/media/{id}/content', 'get', 'serveCoverInput']
  ] as const
  for (const [path, method, operationId] of expected) {
    assert.equal(openapi.paths[path]?.[method]?.operationId, operationId, path + ' ' + method)
  }
  for (const [path, method] of expected.slice(0, 6)) {
    const operation = openapi.paths[path][method]
    const parameters = [...(openapi.paths[path].parameters ?? []), ...(operation.parameters ?? [])]
    for (const name of ['X-VOD-Data-ID', 'X-VOD-Instance-ID']) {
      assert(parameters.some((p: any) => p.name === name && p.in === 'header' && p.required === true), path + ' ' + name)
    }
  }
  const media = openapi.paths['/covers/media/{id}/content'].get
  assert.deepEqual(media.parameters.filter((p: any) => p.in === 'query').map((p: any) => p.name),
    ['data_id', 'instance_id', 'sha256', 'bytes'])
  const contentURL = new URL(coverMediaURL({ dataId: 'b'.repeat(32), instanceId: 'local' },
    { id: 'a'.repeat(32), sha256: 'c'.repeat(64), bytes: 123 }), 'https://local.invalid')
  assert.equal(contentURL.pathname, '/api/v1/covers/media/' + 'a'.repeat(32) + '/content')
  assert.deepEqual([...contentURL.searchParams.keys()], ['data_id', 'instance_id', 'sha256', 'bytes'])
  assert.equal(openapi.components.schemas.CoverPublication.properties.asset.$ref, '#/components/schemas/CoverAsset')
  assert(openapi.components.schemas.CoverAsset.allOf.some((part: any) => part.properties?.role?.const === 'cover'))
  assert(openapi.components.schemas.Asset.properties.role.enum.includes('cover'))
  assert.equal(openapi.components.schemas.CoverDraftPage.properties.items.maxItems, 20)
  assert.equal(openapi.components.schemas.CoverExportWrite.properties.image_base64.maxLength, 2796204)
  assert(openapi.components.schemas.Health.properties.capabilities.description.includes('cover_persistence'))
  assert(openapi.paths['/covers/{id}/export'].post.requestBody.content['application/json'].schema.$ref === '#/components/schemas/CoverExportWrite')
  assert(!JSON.stringify(openapi.paths['/assets'].post).includes('CoverExportWrite'),
    'generic asset import must remain separate from cover publication')
})

test('UI exposes explicit candidate evidence and the registered cover role', () => {
  const app = source('../src/App.svelte')
  const report = source('../src/QualityReport.svelte')
  const inventory = source('../src/InventoryPanel.svelte')
  assert.match(app, /doc\.export_mode === 'encode'[\s\S]*data-testid="hardware-encoder"/)
  assert.match(app, /if \(mode !== 'encode'\) hardwareEncoder = ''/)
  assert.match(app, /hardwareEncoder \|\| undefined/)
  assert.match(app, /CPU remains the default/)
  assert.match(report, /data-testid="quality-gate-status"/)
  assert.match(report, /data-testid="encoder-fallback"/)
  assert.match(report, /A critical quality or completion check failed or could not be verified/)
  assert.match(report, /Requested encoder/)
  assert.match(report, /Used encoder/)
  assert.match(report, /Hardware sample/)
  assert.match(report, /Unknown — evidence incomplete/)
  assert.match(app, /cover:t\('Cover','Kapak'\)/)
  assert.match(inventory, /registered_cover:/)
  assert.match(inventory, /cover_reference:/)
})

test('new OpenAPI component references resolve to declared schemas', () => {
  const seen = new Set<object>()
  const visit = (value: unknown) => {
    if (!value || typeof value !== 'object' || seen.has(value as object)) return
    seen.add(value as object)
    if ('$ref' in value && typeof (value as { $ref?: unknown }).$ref === 'string') {
      const ref = (value as { $ref: string }).$ref
      if (ref.startsWith('#/components/schemas/')) {
        const name = ref.slice('#/components/schemas/'.length)
        assert(openapi.components.schemas[name], 'unresolved schema ref ' + ref)
      }
    }
    for (const child of Object.values(value)) visit(child)
  }
  for (const name of ['MediaExportPayload', 'MediaExportResult', 'MediaExportReport', 'MediaQualityReport', 'MediaExportFailureReport', 'MediaExportFailureResult', 'AudioWaveformPayload', 'AudioWaveformResult', 'AudioWaveformAnalysis', 'AudioWaveformBin', 'AudioWaveformStats',
    'HardwareProbeResult', 'CoverDraftWrite', 'CoverDraft', 'CoverDraftPage', 'CoverExportWrite', 'CoverExport', 'CoverPublication']) {
    visit(openapi.components.schemas[name])
  }
})

const attempt:MediaExportFailureResult={quality:{mode:'encode',reason:'explicit encode',reencoded:true,inputs:[],
  output:{path:'',format:'',durationSeconds:0,sizeBytes:0,streams:[]},requestedEncoder:'h264_nvenc',usedEncoder:'libx264',fallbackReason:'hardware_encode_failed',
  hardwareProbe:{encoder:'h264_nvenc',state:'sample_verified',reason:'decoded_sample_matches'},quality:{status:'regression',blocking:true,metadataOnly:false,packetPtsVerified:false,checks:[
    {field:'video[0].frameCount',status:'regression',expected:'120',actual:'60',blocking:true},
    {field:'evidence.receiptBudget',status:'unknown',detail:'additional quality checks omitted from bounded failure receipt'},
    {field:'evidence.exportCompletion',status:'unknown',detail:'quality gate blocked publication',blocking:true}
  ]}},sources:[{asset_id:'a'.repeat(32),sha256:'b'.repeat(64),bytes:1024}]}

test('non-success media export and chat overlay consume exact attempt evidence, never a published asset',()=>{
  for(const kind of ['media_export','chat_overlay'])for(const state of ['failed','canceled','waiting_space','needs_review'] as const){
    const job={kind,state,result:attempt}
    assert(mediaExportNonSuccess(job));assert.deepEqual(parseMediaExportFailure(job),attempt)
    assert.equal(parseMediaExportFailure({...job,result:undefined}),null)
    assert.equal(qualityGateStatus(attempt.quality),'regression')
    assert.equal(qualityEvidenceScope(attempt.quality),'bounded')
    assert.equal(packetEvidenceVerified(attempt.quality),false)
  }
  for(const state of ['queued','running','succeeded'] as const)assert.equal(parseMediaExportFailure({kind:'media_export',state,result:attempt}),null)
  assert.equal(parseMediaExportFailure({kind:'composition_export',state:'failed',result:attempt}),null)
  const bad=[{...attempt,asset:{id:'x'}},{...attempt,quality:{...attempt.quality,outputSha256:'b'.repeat(64)}},
    {...attempt,quality:{...attempt.quality,output:{...attempt.quality.output,durationSeconds:1}}},
    {...attempt,quality:{...attempt.quality,inputs:[{}]}},
    {...attempt,quality:{...attempt.quality,quality:{...attempt.quality.quality,status:'preserved'}}},
    {...attempt,quality:{...attempt.quality,quality:{...attempt.quality.quality,blocking:false}}},
    {...attempt,quality:{...attempt.quality,quality:{...attempt.quality.quality,checks:attempt.quality.quality.checks.slice(0,-1)}}},
    {...attempt,quality:{...attempt.quality,quality:{...attempt.quality.quality,checks:Array(259).fill(attempt.quality.quality.checks.at(-1))}}},
    {...attempt,quality:{...attempt.quality,mode:{toString:'bad'}}},
    {...attempt,quality:{...attempt.quality,reason:'C:\\private\\source.mp4'}},
    {...attempt,quality:{...attempt.quality,quality:{...attempt.quality.quality,checks:[{field:'tool.error',status:'unknown',detail:'https://private.invalid/path'},...attempt.quality.quality.checks]}}}]
  for(const result of bad)assert.equal(parseMediaExportFailure({kind:'media_export',state:'failed',result}),null)
})

test('Core fixed fallback is accepted without source pins or a measured output',()=>{
  const core=source('../../internal/core/mediajobs.go')
  const literal=core.match(/return json\.RawMessage\(`([^`]*Failure receipt could not be serialized[^`]*)`\)/)?.[1]
  assert(literal,'actual Core fallback wire not found')
  const fallback=JSON.parse(literal)
  const parsed=parseMediaExportFailure({kind:'media_export',state:'failed',result:fallback})
  assert(parsed);assert.equal(parsed.sources,undefined);assert.equal(qualityGateStatus(parsed.quality),'unknown')
  assert.equal(qualityEvidenceScope(parsed.quality),'metadata');assert.equal(packetEvidenceVerified(parsed.quality),false)
  const app=source('../src/App.svelte'), panel=source('../src/QualityReport.svelte')
  assert.match(app,/quality=\{failureReceipt\.quality\} kind=\{job\.kind\} attemptOnly=\{true\}/)
  assert.match(app,/No successful export receipt/)
  assert.match(panel,/!attemptOnly&&output/)
  assert.match(panel,/!attemptOnly&&digest\(sha\)/)
  assert.match(panel,/Encoder reported for attempt/)
})

test('packet verification flag remains scoped and independent of overall completion',()=>{
  const q={...attempt.quality,mode:'copy',quality:{...attempt.quality.quality,status:'unknown' as const,packetPtsVerified:true}}
  assert(packetEvidenceVerified(q));assert.equal(qualityGateStatus(q),'unknown')
  assert(!packetEvidenceVerified({...q,mode:'encode'}))
  assert(!packetEvidenceVerified({...q,quality:{...q.quality,metadataOnly:true}}))
  assert.equal(qualityEvidenceScope(undefined),'unknown')
})

test('actual Svelte server render omits placeholder metadata and success labels from attempt evidence',async()=>{
  const compiled=compile(source('../src/QualityReport.svelte'),{filename:'QualityReport.svelte',generate:'server'})
  assert.deepEqual(compiled.warnings,[])
  // Resolve only the two imports generated for this component. No bundle,
  // browser, filesystem writes or mock component implementation is needed.
  const code=compiled.js.code.replace("'svelte/internal/server'",JSON.stringify(import.meta.resolve('svelte/internal/server')))
    .replace("'./quality-report'",JSON.stringify(new URL('../src/quality-report.ts',import.meta.url).href))
  const {default:Component}=await import('data:text/javascript;base64,'+Buffer.from(code).toString('base64'))
  const failed=await render(Component,{props:{lang:'en',kind:'media_export',attemptOnly:true,quality:attempt.quality,output:attempt.quality.output,sha:'a'.repeat(64)}})
  assert.match(failed.body,/Export attempt evidence/)
  assert.match(failed.body,/Regression detected/)
  assert.match(failed.body,/Encoder reported for attempt/)
  assert.match(failed.body,/hardware_encode_failed/)
  assert.match(failed.body,/quality gate blocked publication/)
  assert.doesNotMatch(failed.body,/Container \/ duration|Re-encoded output\.|SHA-256:|a{64}/)
  const successOutput={format:'mp4',durationSeconds:2,sizeBytes:1024,streams:[{type:'video',codec:'h264'}]}
  const success=await render(Component,{props:{lang:'en',kind:'media_export',quality:{...attempt.quality,output:successOutput},output:successOutput,sha:'a'.repeat(64)}})
  assert.match(success.body,/Container \/ duration/)
  assert.match(success.body,/Re-encoded output\./)
  assert.match(success.body,/SHA-256:.*a{64}/)
})

test('OpenAPI declares failure receipt separately from successful asset and waveform product contract',()=>{
  const s=openapi.components.schemas, receipt=s.MediaExportFailureResult
  assert.deepEqual(receipt.required,['quality']);assert.equal(receipt.properties.asset,undefined)
  assert.equal(s.MediaExportFailureReport.properties.outputSha256,undefined)
  assert.equal(s.MediaExportFailureReport.properties.output.properties.durationSeconds.const,0)
  assert.equal(s.MediaExportFailureReport.properties.inputs.maxItems,0)
  assert.equal(s.MediaExportFailureReport.properties.quality.allOf[1].properties.checks.maxItems,258)
  assert(s.Job.allOf.some((x:any)=>x.if.properties.kind.const==='chat_overlay'&&x.then.properties.result.$ref.endsWith('MediaExportFailureResult')))
  const wave=s.JobRequest.oneOf.find((x:any)=>x.properties.kind.const==='media_waveform')
  assert.deepEqual(Object.keys(wave.properties),['kind','idempotency_key','payload'])
  assert.equal(wave.properties.idempotency_key.pattern,'^waveform-run:[a-f0-9]{32}$')
  assert.equal(s.AudioWaveformPayload.properties.bins.maximum,512)
  assert.equal(s.AudioWaveformAnalysis.oneOf[1].properties.sample_rate.const,48000)
  assert(s.Job.allOf.some((x:any)=>x.if.properties.kind.const==='media_waveform'))
  for(const [path,method] of [['/jobs','post'],['/jobs/{id}','get'],['/jobs/{id}/cancel','post']]){
    const names=openapi.paths[path][method].parameters.map((p:any)=>p.name)
    assert(names.includes('X-VOD-Data-ID')&&names.includes('X-VOD-Instance-ID'))
  }
  assert.match(openapi.paths['/jobs/{id}/schedule'].put.description,/permits scheduling a queued media_waveform/)
})
