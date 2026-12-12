// Usage: go test -json -count=1 ./... > results.jsonl
//        node scripts/v1-go-evidence.mjs results.jsonl
// Reads test names and statuses only. The raw test output can contain local
// paths. Keep it outside Git. Use the same checkout for the run and report.
import {readFileSync,createReadStream} from 'node:fs'
import {createInterface} from 'node:readline'
import {execFileSync} from 'node:child_process'
import {fileURLToPath} from 'node:url'
import assert from 'node:assert/strict'

const mapping=`3.1 -
3.2 -
4.1 core/integrity_job core/cleanup_job core/chat_import_job jobs/chat_import
4.2 jobs/cancel_batch core/cancel_batch jobs/lifecycle_fault
4.3 jobs/workflow jobs/transfer_identity
5.1 kick/client
5.2 core/kick_tracking_p0 core/channel_archive
5.3 chat/stream_evidence_p0 core/kick_tracking_p0
5.4 kick/subscriptions_p0 kick/webhook_reconcile_p0 core/kick_subscription_drift_p0
5.5 core/workflow_candidate
6.1 download/authorized_quality core/authorized_download_quality
6.2 download/checkpoint download/authorized_quality_native
6.3 download/hls download/authorized_quality_native
6.4 download/transfer_accounting core/download_budget_integration
6.5 core/fullrender_storage core/fullrender_workspace
7.1 media/codec_matrix
7.2 media/quality_validation
7.3 media/quality core/media_export_failure
7.4 media/export_evidence composition/composition
8.1 composition/multitrack core/multitrack_overlap_native
8.2 composition/multitrack_range
8.3 composition/multitrack_graphics
8.4 composition/audio_waveform core/audio_waveform_http
8.5 core/proxy_reuse core/proxy_gc core/proxy_ranges
8.6 jobs/store
9.1 chat/coverage_snapshot_p1 kick/webhook
9.2 chat/store chat/filter_p1
9.3 chatrender/mapping_p1 core/chat_layer_range_p1
9.4 chatrender/render chatrender/window_p1
9.5 chatrender/graphics_p1 core/chat_graphics_dense
10.1 core/cover
10.2 cover/design
10.3 jobs/cover
10.4 assets/cover core/cover
11.1 core/youtube_account_lifecycle
11.2 core/youtube_onboarding youtube/desktop_client
11.3 core/youtube_retry_checkpoint core/youtube_reliability
11.4 youtube/thumbnail_privacy youtube/mutation_guard
11.5 youtube/library youtube/ownership
11.6 core/provider_mock_chain
12.1 core/workflow_profiles jobs/workflow_profile_tracking
12.2 core/workflow_e2e_p0 core/workflow_archive
12.3 core/workflow_candidate jobs/workflow_edit_review
13.1 assets/inventory
13.2 core/storage_inventory_v1
13.3 core/proxy_gc download/checkpoint_cleanup
14.1 diagnostics/core_sample_windows
14.2 childproc/run
14.3 resource/profile jobs/runner_resource_admission
14.4 media/hardware_probe core/hardware_export_jobs
14.5 diagnostics/history
14.6 composition/multitrack_assembly_budget
15.1 backup/p0_schema5 backup/foreign_keys
15.2 jobs/v1_scale
15.3 chat/fingerprint_p0 chat/v1_scale
15.4 jobs/v1_scale chat/v1_scale
16.1 cmd/vod-tray/controller
16.2 cmd/vod-core/admin_auth
16.3 remote/local_e2e
16.4 core/remote_agent_inventory core/remote_agent_process_recovery
16.5 core/remote_resumable remote/resumable_sealed_fences
16.6 core/remote_lease_identity remote/claim_payload_fence
16.7 remote/local_e2e core/remote_resumable
17.1 oauth/dpapi_windows backupkey/provider_windows
17.2 core/admin_auth adminauth/session_lifetime
17.3 download/p0_regression remote/resumable_path_identity
17.4 diagnostics/support_report core/support_report
17.5 -
18.1 backup/encrypted backupschedule/journal
18.2 backup/backup backup/resource_budget_roundtrip
18.3 backupschedule/journal_recovery backup/zipcheck
19.1 cmd/vod-tray/media_setup
19.2 instance/setup_windows
19.3 cmd/vod-tray/alerts cmd/vod-tray/process_windows
19.4 -
20 backupkey/systemd_format
21.1 update/activation_recovery update/slot_adapter cmd/vod-maintenance/update_cli
21.2 update/verify
22.1 core/cancel_batch
22.2 core/http jobs/queue_observation
22.3 -
23.1 diagnostics/log
23.2 diagnostics/health
23.3 core/support_report diagnostics/support_report
24.1 -
24.2 -
25.1 -
25.2 -
25.3 -
26.1 core/fullrender_integration
26.2 core/workflow_e2e_p0 core/provider_mock_chain
26.3 jobs/lifecycle_fault update/activation_process
26.4 -`.split('\n').map(s=>s.split(' '))
const tracker=fileURLToPath(new URL('./check-v1.mjs',import.meta.url))
const {items}=JSON.parse(execFileSync(process.execPath,[tracker,'--json'],{encoding:'utf8'}))
assert.deepEqual(mapping.map(([key])=>'V1-'+key),items.map(i=>i.id))
const module='github.com/whiteexcellent/vod-automation/'
const events=new Map(),packages=new Map()
let failures=0
for await(const line of createInterface({input:createReadStream(process.argv[2]),crlfDelay:Infinity})){
  const {Action,Package,Test}=JSON.parse(line)
  if(Action==='fail'||Action==='build-fail')failures++
  if(!Package?.startsWith(module)||!['pass','skip','fail'].includes(Action))continue
  const pkg=Package.slice(module.length)
  if(!Test)packages.set(pkg,Action)
  else if(!Test.includes('/'))events.set(pkg+'/'+Test,Action)
}
assert.ok(packages.size&&events.size,'no test results')
const ids=new Set()
const results=mapping.map(([, ...files],i)=>{
  const {id,title,state}=items[i]
  const tests=new Set()
  for(const file of files){
    if(file==='-')continue
    const src=(file.startsWith('cmd/')?'':'internal/')+file
    const pkg=src.slice(0,src.lastIndexOf('/'))
    assert.ok(packages.has(pkg),'incomplete run, missing '+pkg)
    const data=readFileSync(new URL('../'+src+'_test.go',import.meta.url),'utf8')
    const names=[...data.matchAll(/^func (Test\w+)\(/gm)]
    assert.ok(names.length,src)
    for(const [,name] of names)tests.add(pkg+'/'+name)
  }
  const passed=[],skipped=[],missing=[],failed=[]
  for(const test of tests){
    ids.add(test)
    const status=events.get(test)
    if(status==='pass')passed.push(test)
    else if(status==='skip')skipped.push(test)
    else if(status==='fail')failed.push(test)
    else missing.push(test)
  }
  return {id,title,state,passed,skipped,missing,failed}
})
// Counts are unique top-level tests. Multiple tasks can share a regression.
const count=(keys,status)=>[...keys].filter(k=>events.get(k)===status).length
const stats={tasks:results.length,withLocalPass:results.filter(r=>r.passed.length).length,
  linkedPassed:count(ids,'pass'),totalPassed:count(events.keys(),'pass'),totalSkipped:count(events.keys(),'skip'),failures}
if(process.argv.includes('--json')) console.log(JSON.stringify({stats,results},null,2))
else {
  console.log(stats)
  for(const r of results)console.log(r.id,r.state,r.passed.length+' passed',r.skipped.length+' skipped',r.missing.length+' unobserved',r.title)
}
if(failures)process.exitCode=1
