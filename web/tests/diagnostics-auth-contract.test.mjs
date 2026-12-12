import assert from 'node:assert/strict'
import test from 'node:test'
import {readFileSync} from 'node:fs'
import {compile} from 'svelte/compiler'
import {api,ApiError,validDiagnosticsHealth} from '../src/api.ts'
import {adminSession} from '../src/admin-session.ts'
import {SUPPORT_REPORT_PATH,requestSupportReport,supportReportRequest} from '../src/support-report.ts'

const scope={dataId:'a'.repeat(32),instanceId:'diagnostics-core'}
const credential='C'.repeat(42)+'A'
const sessionToken='A'.repeat(43),csrfToken='B'.repeat(42)+'A'
const stamp='2026-12-11T12:00:00Z'
const metrics=['core_cpu_percent','core_resident_bytes','sqlite_integrity_ok','disk_total_bytes','disk_free_bytes','disk_reserve_bytes','queue_pending','ffmpeg_ready','ffprobe_ready','oauth_connected','agents_connected','backup_healthy','update_healthy']
const samples=Object.fromEntries(metrics.map((key,index)=>[key,{value:index,observed_at:stamp,state:'current'}]))
const diagnostics={observed_at:stamp,samples}
const coreHealth={status:'ok',version:'test',mode:'pc',instance_id:scope.instanceId,data_id:scope.dataId,paused:false,capabilities:{support_report:{available:true}}}
const grant={session:sessionToken,csrf:csrfToken,expires_at:new Date(Date.now()+60_000).toISOString(),idle_expires_at:new Date(Date.now()+30_000).toISOString()}
const json=(value,status=200)=>new Response(JSON.stringify(value),{status,headers:{'Content-Type':'application/json'}})
const reportText='{"health.json":{"core":"unknown"}}'
const reportHeaders={'Content-Type':'application/json','Content-Disposition':'attachment; filename="support-report.json"','Content-Length':String(new TextEncoder().encode(reportText).byteLength)}

test('diagnostics and support transport require authenticated exact identity, abort stale work, and preserve preview bytes',async t=>{
  const calls=[]
  let holdDiagnostics=false,holdSupport=false,diagnosticsUnavailable=false
  const deferred=(init)=>new Promise((resolve,reject)=>{
    const signal=init.signal
    if(signal.aborted){reject(new DOMException('Aborted','AbortError'));return}
    signal.addEventListener('abort',()=>reject(new DOMException('Aborted','AbortError')),{once:true})
  })
  t.mock.method(globalThis,'fetch',async(input,init={})=>{
    const path=String(input)
    calls.push({path,init})
    if(path==='/api/v1/admin/session/login')return json(grant)
    if(path==='/api/v1/admin/session/revoke')return new Response(null,{status:204})
    if(path==='/api/v1/health')return json(coreHealth)
    if(path==='/api/v1/diagnostics/health')return holdDiagnostics?deferred(init):diagnosticsUnavailable?json({error:'not found'},404):json(diagnostics)
    if(path===SUPPORT_REPORT_PATH)return holdSupport?deferred(init):new Response(reportText,{headers:reportHeaders})
    throw new Error('unexpected request '+path)
  })

  assert.equal(adminSession.view().mode,'unknown')
  await assert.rejects(()=>api.diagnosticsHealth(scope),e=>e instanceof ApiError&&e.status===401)
  await assert.rejects(()=>api.supportReport({consent:true,include_health:true},scope,adminSession.view().generation,new AbortController().signal,'json'),e=>e instanceof ApiError&&e.status===401)
  assert.equal(calls.length,0,'unknown session is refused before network access')

  await api.health()
  assert.equal(adminSession.view().mode,'legacy')
  await assert.rejects(()=>api.diagnosticsHealth(scope),e=>e instanceof ApiError&&e.status===401)
  await assert.rejects(()=>api.supportReport({consent:true,include_health:true},scope,adminSession.view().generation,new AbortController().signal,'json'),e=>e instanceof ApiError&&e.status===401)
  assert.deepEqual(calls.map(x=>x.path),['/api/v1/health'],'legacy PC may read legacy health only; diagnostics routes are not fetched')

  await adminSession.login(credential)
  await api.health()
  assert.equal(adminSession.view().mode,'authenticated')
  const generation=adminSession.view().generation
  const beforeWrongScope=calls.length
  await assert.rejects(()=>api.diagnosticsHealth({...scope,dataId:'b'.repeat(32)}),e=>e instanceof ApiError&&e.status===409)
  await assert.rejects(()=>api.diagnosticsHealth({...scope,instanceId:'another-core'}),e=>e instanceof ApiError&&e.status===409)
  await assert.rejects(()=>api.supportReport({consent:true,include_health:true},{...scope,dataId:'b'.repeat(32)},generation,new AbortController().signal,'json'),e=>e instanceof ApiError&&e.status===409)
  await assert.rejects(()=>api.supportReport({consent:true,include_health:true},{...scope,instanceId:'another-core'},generation,new AbortController().signal,'json'),e=>e instanceof ApiError&&e.status===409)
  assert.equal(calls.length,beforeWrongScope,'wrong data and instance IDs are rejected by the authenticated session before fetch')

  const observed=await api.diagnosticsHealth(scope)
  assert(validDiagnosticsHealth(observed))
  assert.deepEqual(observed,diagnostics)
  const healthCall=calls.filter(x=>x.path==='/api/v1/diagnostics/health').at(-1)
  const healthHeaders=new Headers(healthCall.init.headers)
  assert.equal(healthCall.init.method,'GET')
  assert.equal(healthHeaders.get('X-VOD-Data-ID'),scope.dataId)
  assert.equal(healthHeaders.get('X-VOD-Instance-ID'),scope.instanceId)
  assert.equal(healthHeaders.get('Authorization'),'Bearer '+sessionToken)
  assert(!healthHeaders.has('X-VOD-Admin-CSRF'))
  diagnosticsUnavailable=true
  await assert.rejects(()=>api.diagnosticsHealth(scope),e=>e instanceof ApiError&&e.status===404)
  diagnosticsUnavailable=false

  const selection={consent:true,includeHealth:true,operations:['core'],maxEvents:32,includeCorrelation:false}
  const request=supportReportRequest(selection)
  holdSupport=true
  const cancel=new AbortController()
  const supportCallsBefore=calls.filter(x=>x.path===SUPPORT_REPORT_PATH).length
  const canceled=api.supportReport(request,scope,generation,cancel.signal,'json')
  await Promise.resolve()
  const canceledCall=calls.filter(x=>x.path===SUPPORT_REPORT_PATH).at(-1)
  cancel.abort()
  await assert.rejects(canceled)
  assert.equal(canceledCall.init.signal.aborted,true,'explicit cancel aborts the actual authenticated request')
  assert.equal(calls.filter(x=>x.path===SUPPORT_REPORT_PATH).length,supportCallsBefore+1,'no automatic retry')

  holdSupport=false
  const preview=await requestSupportReport((body,signal,format)=>api.supportReport(body,scope,generation,signal,format),selection,new AbortController().signal,'json')
  assert.equal(preview.type,'application/json')
  assert.equal(await preview.text(),reportText)
  assert.deepEqual(new Uint8Array(await preview.arrayBuffer()),new TextEncoder().encode(reportText),'the preview Blob contains exactly the response bytes available for download')
  const successfulCall=calls.filter(x=>x.path===SUPPORT_REPORT_PATH).at(-1)
  const reportHeadersSent=new Headers(successfulCall.init.headers)
  assert.equal(successfulCall.init.method,'POST')
  assert.equal(successfulCall.init.body,JSON.stringify(request))
  assert.equal(reportHeadersSent.get('Accept'),'application/json')
  assert.equal(reportHeadersSent.get('Content-Type'),'application/json')
  assert.equal(reportHeadersSent.get('X-VOD-Data-ID'),scope.dataId)
  assert.equal(reportHeadersSent.get('X-VOD-Instance-ID'),scope.instanceId)
  assert.equal(reportHeadersSent.get('Authorization'),'Bearer '+sessionToken)
  assert.equal(reportHeadersSent.get('X-VOD-Admin-CSRF'),csrfToken)
  assert.equal(successfulCall.init.redirect,'error')
  assert.equal(successfulCall.init.credentials,'omit')

  holdDiagnostics=true
  holdSupport=true
  const staleSupport=api.supportReport(request,scope,generation,new AbortController().signal,'json')
  await Promise.resolve()
  const staleSupportCall=calls.filter(x=>x.path===SUPPORT_REPORT_PATH).at(-1)
  const stale=api.diagnosticsHealth(scope)
  await Promise.resolve()
  const staleCall=calls.filter(x=>x.path==='/api/v1/diagnostics/health').at(-1)
  const rejected=assert.rejects(stale),supportRejected=assert.rejects(staleSupport)
  await adminSession.logout()
  await Promise.all([rejected,supportRejected])
  assert.equal(staleCall.init.signal.aborted,true,'a session generation change aborts an in-flight diagnostics response')
  assert.equal(staleSupportCall.init.signal.aborted,true,'a session generation change aborts an in-flight support report response')
  assert.equal(adminSession.view().mode,'locked')
})

test('diagnostics payload validator rejects missing, extra, malformed and unverified metric states',()=>{
  assert(validDiagnosticsHealth(diagnostics))
  assert(!validDiagnosticsHealth(undefined))
  assert(!validDiagnosticsHealth({...diagnostics,observed_at:'yesterday'}))
  assert(!validDiagnosticsHealth({...diagnostics,samples:{}}))
  assert(!validDiagnosticsHealth({...diagnostics,samples:{...samples,unexpected:{value:1,observed_at:stamp,state:'current'}}}))
  assert(!validDiagnosticsHealth({...diagnostics,samples:{...samples,core_cpu_percent:{value:-1,observed_at:stamp,state:'current'}}}))
  assert(!validDiagnosticsHealth({...diagnostics,samples:{...samples,core_cpu_percent:{value:null,observed_at:'bad',state:'unknown'}}}))
  assert(!validDiagnosticsHealth({...diagnostics,samples:{...samples,core_cpu_percent:{value:1,observed_at:stamp,state:'healthy'}}}))
})

test('App mounts diagnostics components only in the authenticated local first-run workspace and preserves cancel/preview fencing',()=>{
  const app=readFileSync(new URL('../src/App.svelte',import.meta.url),'utf8')
  const panel=readFileSync(new URL('../src/SupportReportPanel.svelte',import.meta.url),'utf8')
  const compiled=compile(app,{filename:'App.svelte',generate:'client'})
  assert.ok(compiled.js.code.length>0)
  assert.match(app,/section!=='first-run'\|\|adminView\.mode!=='authenticated'\|\|!online\|\|!adminReady\|\|demo/)
  assert.match(app,/diagnosticsHealthState==='available'&&supportReportCapability/)
  assert.match(app,/Unavailable: the authenticated diagnostics-health endpoint is not available/)
  assert.match(app,/<HealthObservations samples=\{diagnosticsHealth\.samples\} \{lang\}\/>/)
  assert.match(app,/<SupportReportPanel \{lang\} \{online\} \{demo\} available=\{supportReportAvailable\}/)
  assert.match(app,/JSON\.stringify\(\[diagnosticsLocalScope\.dataId,diagnosticsLocalScope\.instanceId,adminView\.generation\]\)/)
  assert.match(panel,/active\?\.abort\(\)/)
  assert.match(panel,/scope === expected && transport === send/)
  assert.match(panel,/downloadSupportReport\(preview\.blob\)/)
})
