import { test } from 'node:test'
import assert from 'node:assert/strict'
import { signedObservationEligible } from '../src/workflow-form.ts'
import { workflowReviewProjectEligible } from '../src/workflow-form.ts'
import { blankWorkflowDraft, buildWorkflowRequest, workflowTitle, validWorkflowURL, connectedAccount, thumbnailEligible, resumeAction, localVideoEligible, workflowSourceKind, parseWorkflowProfile, buildWorkflowProfile, applyWorkflowProfile, sameWorkflowProfile, profileSourceCompatible, workflowProfileFields, channelChatPreference } from '../src/workflow-form.ts'

const account = { id: 'a'.repeat(32), label: 'Synthetic account', channel_id: 'UC' + 'X'.repeat(22), created_at: '2026-01-01T00:00:00Z' }
const thumbnail = { id: 'b'.repeat(32), name: 'cover.png', bytes: 2048, sha256: 'f'.repeat(64), created_at: '2026-01-01T00:00:00Z' }
const now = new Date('2026-01-10T12:00:00Z').getTime()
const fixture = () => ({ ...blankWorkflowDraft(), channel: 'synthetic', sourceID: 'vod-123', title: 'Synthetic source', start: '2026-01-02T10:00', end: '2026-01-02T11:00', url: 'https://media.example.invalid/vod.mp4', name: 'video.mp4' })

test('signed stream selection preserves exact nanoseconds; conflicting or foreign observations cannot bind',()=>{
  const row={channel:'synthetic',broadcaster_id:'9007199254740993',title:'Synthetic',started_at:'2026-01-02T10:00:00.123456789Z',ended_at:'2026-01-02T11:00:00.987654321Z',end_source:'signed_webhook',last_observed:'2026-01-02T11:00:01Z',vod_status:'unverified'}
  assert(signedObservationEligible(row,'synthetic',row.broadcaster_id))
  const r=buildWorkflowRequest({...fixture(),signedStream:row},now)
  assert(r.ok);assert.equal(r.payload.start,row.started_at);assert.equal(r.payload.end,row.ended_at);assert.equal(r.payload.stream_broadcaster_id,row.broadcaster_id)
  assert(!signedObservationEligible(row,'synthetic','9007199254740992'))
  assert(!buildWorkflowRequest({...fixture(),signedStream:{...row,vod_status:'lifecycle_conflict'}},now).ok)
  assert(!buildWorkflowRequest({...fixture(),signedStream:{...row,end_source:'observed_offline'}},now).ok)
})

test('edit review is a frozen physical archive opt-in requiring signed interval and matching saved V3 source',()=>{
  const profile={mode:'archive' as const,revision:5,archive_copy:true,post_archive:'edit_review' as const}
  assert.deepEqual(parseWorkflowProfile(profile),profile)
  assert.equal(parseWorkflowProfile({...profile,archive_copy:false}),null)
  assert.equal(parseWorkflowProfile({...profile,mode:'off'}),null)
  assert.equal(parseWorkflowProfile({...profile,post_archive:'auto_render'}),null)
  assert.deepEqual(buildWorkflowProfile(workflowProfileFields('synthetic',profile),'archive',5),profile)
  const applied=applyWorkflowProfile(fixture(),'d'.repeat(32),profile)!
  assert(applied)
  assert(!buildWorkflowRequest(applied,now).ok)
  const signed={channel:'synthetic',broadcaster_id:'9007199254740993',title:'Synthetic',started_at:'2026-01-02T10:00:00.123456789Z',ended_at:'2026-01-02T11:00:00.987654321Z',end_source:'signed_webhook',last_observed:'2026-01-02T11:00:01Z',vod_status:'unverified'}
  const request=buildWorkflowRequest({...applied,signedStream:signed},now)
  assert(request.ok);assert.equal(request.payload.post_archive,'edit_review');assert.equal(request.payload.profile_revision,5)
  assert(!buildWorkflowRequest({...applied,signedStream:signed,postArchive:undefined},now).ok)
  assert(!buildWorkflowRequest({...applied,signedStream:signed,appliedProfile:null},now).ok)
  const id='a'.repeat(32)
  const project={id:'b'.repeat(32),name:'fixture',revision:1,created_at:'2026-01-01T00:00:00Z',updated_at:'2026-01-01T00:00:00Z',document:{kind:'multitrack-v3',document:{version:3,tracks:[{kind:'video',layers:[{assetId:id}]}]}}}
  assert(workflowReviewProjectEligible(project,id))
  assert(!workflowReviewProjectEligible(project,'c'.repeat(32)))
  assert(!workflowReviewProjectEligible({...project,revision:0},id))
  assert(!workflowReviewProjectEligible({...project,document:{...project.document,kind:'multitrack-v2'}},id))
  assert(!workflowReviewProjectEligible({...project,document:{kind:'multitrack-v3',document:{version:3,tracks:[{kind:'audio',layers:[{assetId:id}]}]}}},id))
})

test('download-only request contains no upload policy; normalized exact source retry is identical', () => {
  const draft = fixture()
  const one = buildWorkflowRequest(draft,now)
  assert(one.ok)
  assert.deepEqual(buildWorkflowRequest({ ...draft, sourceID: ' vod-123 ', title: ' Synthetic source ', name: ' video.mp4 ' },now),one)
  assert.equal(one.payload.authorized,true)
  assert.equal(one.payload.source_id,'vod-123')
  assert.equal(one.payload.account_id,undefined)
  assert.equal(one.payload.made_for_kids,undefined)
  assert.equal(one.uploadTitle,null)
  assert.equal(one.payload.start,new Date(draft.start).toISOString())
})

test('private workflow policy is explicit, uses stable local identifiers and requires audience answer', () => {
  const draft = { ...fixture(), account: account.id, thumb: thumbnail.id, kids: 'no' }
  const result = buildWorkflowRequest(draft,now)
  assert(result.ok)
  assert.equal(result.payload.account_id,account.id)
  assert.equal(result.payload.thumbnail_asset_id,thumbnail.id)
  assert.equal(result.payload.made_for_kids,false)
  // Core owns the private policy; there is no caller-supplied visibility field.
  assert(!Object.hasOwn(result.payload,'privacy'))
  assert(!buildWorkflowRequest({ ...draft, kids: '' },now).ok)
  assert(!buildWorkflowRequest({ ...draft, account: 'https://example.invalid' },now).ok)
  assert(!buildWorkflowRequest({ ...draft, thumb: '../file.png' },now).ok)
  assert(!buildWorkflowRequest({ ...draft, template: '{unknown}' },now).ok)
})

test('Istanbul title date is independent of browser timezone and substitutions are single-pass', () => {
  assert.equal(workflowTitle('{source_title} | {channel} | {date}','Night {date}','synthetic',new Date('2026-12-10T21:30:00Z')),'Night {date} | synthetic | 2026-12-11')
  assert.equal(workflowTitle('', 'Night', 'synthetic', new Date('2026-12-10T20:59:00Z')), 'Night | 2026-12-10')
  assert.equal(workflowTitle('{date}', 'Night', 'synthetic', new Date('2010-01-01T21:30:00Z')), '2010-01-01')
  assert.equal(workflowTitle('{source_title}','😀'.repeat(100),'synthetic',new Date(now)),'😀'.repeat(100))
  for (const template of ['{date', '{unknown}', '{{date}}', '<title>', 'a'.repeat(101), '\u0000']) assert.equal(workflowTitle(template,'Night','synthetic',new Date(now)),null)
})

test('completed time window, UTF-8 bounds, media name and mode are validated', () => {
  const draft = fixture()
  for (const change of [{ end: draft.start }, { end: '2026-02-01T11:00' }, { end: '2026-01-20T11:00' }, { start: '1999-12-31T10:00' }, { start: '2026-02-30T10:00' }, { sourceID: '../file' }, { title: 'ğ'.repeat(257) }, { name: 'dir/video.mp4' }, { name: 'video.m3u8' }, { url: 'https://media.example.invalid/live.m3u8' }, { hls: true }]) assert(!buildWorkflowRequest({ ...draft, ...change },now).ok)
  assert(buildWorkflowRequest({ ...draft, hls: true, name: 'video.ts', url: 'https://media.example.invalid/finite.m3u8' },now).ok)
  for (const url of ['http://media.example.invalid/v','https://user@media.example.invalid/v','https://media.example.invalid/v?','https://media.example.invalid/v#','https://media.example.invalid:444/v','https://media.example.invalid/a%5cb','https://media.example.invalid/v.mpd']) assert(!validWorkflowURL(url,false))
  assert(!validWorkflowURL('https://kick.com/finite.m3u8',true))
})

test('only freshly verified idle status bound to exact account and channel qualifies', () => {
  const status = { account, status: 'connected', busy: false, verified_at: new Date(now - 1).toISOString() }
  assert(connectedAccount(status,account,now))
  for (const change of [{ status: 'saved_token' }, { busy: true }, { verified_at: undefined }, { verified_at: new Date(now + 1).toISOString() }, { verified_at: new Date(now - 5*60_000).toISOString() }, { account: { ...account, id: 'c'.repeat(32) } }, { account: { ...account, channel_id: 'UC' + 'Y'.repeat(22) } }]) assert(!connectedAccount({ ...status, ...change },account,now))
  assert(!connectedAccount(status,undefined,now))
  assert(!connectedAccount(null,account,now))
})

test('thumbnail bounds and distinct safe resume/reconciliation states', () => {
  assert(thumbnailEligible(thumbnail))
  for (const change of [{ bytes: 0 }, { bytes: 2*1024*1024+1 }, { name: 'cover.webp' }, { sha256: '' }, { id: '../cover.png' }]) assert(!thumbnailEligible({ ...thumbnail, ...change }))
  assert.equal(resumeAction('download','needs_review',false),'reconcile')
  assert.equal(resumeAction('upload','needs_review',false),'checkpoint')
  assert.equal(resumeAction('download','waiting_space',false),'space')
  assert.equal(resumeAction('upload','waiting_space',false),'space')
  assert.equal(resumeAction('upload','needs_review',true),null)
  for (const state of ['queued','running','succeeded','failed','canceled'] as const) assert.equal(resumeAction('download',state,false),null)
  assert.equal(resumeAction('download','needs_review',false,true),null)
  assert.equal(resumeAction('download','waiting_space',false,true),null)
  assert.equal(resumeAction('upload','needs_review',false,true),'checkpoint')
})

test('local workflow selects exact existing video identity and stored name, not a new URL', () => {
  const video = { ...thumbnail, id: 'c'.repeat(32), name: ' Imported archive.MKV', bytes: 3_000_000, role: 'source' as const }
  const draft = { ...fixture(), sourceMode: 'local' as const, localAssetID: video.id, name: video.name, url: '' }
  assert(localVideoEligible(video))
  assert(!localVideoEligible(thumbnail))
  assert(!localVideoEligible({ ...video, sha256: '' }))
  for (const role of [undefined,'proxy','preview','render','review'] as const) {
    const derivative = {...video,role}
    assert(!localVideoEligible(derivative))
    assert(!buildWorkflowRequest(draft,now,[derivative]).ok)
  }
  const result = buildWorkflowRequest(draft,now,[video])
  assert(result.ok)
  assert.equal(result.payload.local_asset_id,video.id)
  assert.equal(result.payload.name,video.name)
  assert.equal(result.payload.url,'')
  assert.equal(result.payload.hls,false)
  assert.equal(result.payload.quality_height,undefined)
  assert.equal(result.payload.authorized,true)
  assert.equal(workflowSourceKind(result.payload),'media_verify_import')
  for (const change of [{ name: video.name.trim() }, { url: fixture().url }, { hls:true }, { qualityHeight:1080 }, { localAssetID: thumbnail.id }]) assert(!buildWorkflowRequest({...draft,...change},now,[video,thumbnail]).ok)
  assert(!buildWorkflowRequest(draft,now,[]).ok)
  assert(!buildWorkflowRequest({...fixture(),localAssetID:video.id},now,[video]).ok)
})

test('optional HLS quality is exact integer and cannot leak to direct or local modes', () => {
  const draft = {...fixture(), hls:true, name:'archive.ts',url:'https://example.invalid/finite.m3u8'}
  for (const height of [0,undefined,720,1080,16384]) {
    const result = buildWorkflowRequest({...draft,qualityHeight:height},now)
    assert(result.ok)
    assert.equal(result.payload.quality_height,height || undefined)
    assert.equal(workflowSourceKind(result.payload),'media_hls_download')
  }
  for (const height of [-1,1.5,16385,Infinity,NaN]) assert(!buildWorkflowRequest({...draft,qualityHeight:height},now).ok)
  assert(!buildWorkflowRequest({...fixture(),qualityHeight:1080},now).ok)
  assert.equal(workflowSourceKind({hls:false}),'media_download')
})

test('saved profile mode and optimistic revision explicitly determine stored fields', () => {
  const draft = {...fixture(), account:account.id, thumb:thumbnail.id, kids:'no', template:'  {channel} | {date}  '}
  assert.deepEqual(buildWorkflowProfile(draft,'off',0),{mode:'off',revision:0})
  assert.deepEqual(buildWorkflowProfile(draft,'archive',3),{mode:'archive',revision:3})
  const policy = buildWorkflowProfile(draft,'private_upload',3)
  assert.deepEqual(policy,{mode:'private_upload',revision:3,account_id:account.id,title_template:'{channel} | {date}',thumbnail_asset_id:thumbnail.id,made_for_kids:false})
  assert(!buildWorkflowProfile({...draft,kids:''},'private_upload',3))
  assert(!buildWorkflowProfile({...draft,template:'{unknown}'},'private_upload',3))
  assert(!buildWorkflowProfile(draft,'archive',-1))
  assert(!buildWorkflowProfile(draft,'archive',1.5))
  assert.equal(draft.template,'  {channel} | {date}  ')
  assert.equal(draft.appliedProfile,null)
  assert.deepEqual(parseWorkflowProfile({mode:'off',revision:0}),{mode:'off',revision:0})
  for (const invalid of [{mode:'unknown',revision:1},{mode:'archive',revision:0},{mode:'archive',revision:1,account_id:account.id},{mode:'private_upload',revision:1,account_id:account.id},{mode:'off',revision:'1'},{mode:'archive',revision:1,made_for_kids:false}]) assert.equal(parseWorkflowProfile(invalid),null)
})

test('applied profile snapshots exact fields and revision without silently replacing policy', () => {
  const channelID = 'd'.repeat(32)
  const original = fixture()
  const privatePolicy = parseWorkflowProfile({mode:'private_upload',revision:4,account_id:account.id,made_for_kids:false})
  assert(privatePolicy)
  const applied = applyWorkflowProfile(original,channelID,privatePolicy)
  assert(applied)
  assert.equal(original.appliedProfile,null)
  assert.equal(applied.account,account.id)
  assert.equal(applied.template,'') // omitted by Go, exact empty saved template
  assert.equal(applied.kids,'no')
  const result = buildWorkflowRequest(applied,now)
  assert(result.ok)
  assert.equal(result.payload.profile_revision,4)
  assert.equal(result.payload.title_template,'')
  assert.equal(result.payload.made_for_kids,false)
  assert.equal(result.uploadTitle,workflowTitle('',original.title,original.channel,new Date(original.start)))
  for (const change of [{account:''},{template:'{date}'},{kids:'yes'},{thumb:thumbnail.id},{channel:'other'}]) assert(!buildWorkflowRequest({...applied,...change},now).ok)
  assert(sameWorkflowProfile(privatePolicy,{...privatePolicy,title_template:'',thumbnail_asset_id:''}))
  assert(!sameWorkflowProfile(privatePolicy,{...privatePolicy,revision:5}))
  const archive = applyWorkflowProfile(applied,channelID,{mode:'archive',revision:5})
  assert(archive)
  const archiveRequest = buildWorkflowRequest(archive,now)
  assert(archiveRequest.ok)
  assert.equal(archiveRequest.payload.profile_revision,5)
  assert.equal(archiveRequest.payload.account_id,undefined)
  assert.equal(archiveRequest.payload.made_for_kids,undefined)
  assert.equal(applyWorkflowProfile(original,channelID,{mode:'off',revision:6}),null)
  const manual = buildWorkflowRequest({...archive,appliedProfile:null},now)
  assert(manual.ok)
  assert.equal(manual.payload.profile_revision,undefined)
})

test('saved HLS preference is canonical, bounded, and independent of the current media source', () => {
  const draft = {...fixture(),account:account.id,kids:'no'}
  const archive = buildWorkflowProfile(draft,'archive',3,1080)
  assert.deepEqual(archive,{mode:'archive',revision:3,quality_height:1080})
  const privateProfile = buildWorkflowProfile(draft,'private_upload',3,16384)
  assert(privateProfile)
  assert.equal(privateProfile.quality_height,16384)
  assert.equal(privateProfile.made_for_kids,false)
  assert.deepEqual(buildWorkflowProfile(draft,'off',3,1080),{mode:'off',revision:3})
  assert.deepEqual(parseWorkflowProfile({mode:'archive',revision:3,quality_height:0}),{mode:'archive',revision:3})
  assert.deepEqual(parseWorkflowProfile(archive),archive)
  assert(sameWorkflowProfile({mode:'archive',revision:3},{mode:'archive',revision:3,quality_height:0}))
  assert(!sameWorkflowProfile(archive!,{...archive!,quality_height:720}))
  for (const height of [-1,16385,1.5,NaN,Infinity]) {
    assert.equal(buildWorkflowProfile(draft,'archive',3,height),null)
    assert.equal(parseWorkflowProfile({mode:'archive',revision:3,quality_height:height}),null)
  }
  for (const height of [null,'720',true]) assert.equal(parseWorkflowProfile({mode:'archive',revision:3,quality_height:height}),null)
  assert.equal(parseWorkflowProfile({mode:'off',revision:3,quality_height:720}),null)
})

test('applied quality preference requires exact HLS mode and can only be overridden after detaching', () => {
  const channelID='d'.repeat(32)
  const profile = {mode:'archive' as const,revision:4,quality_height:1080}
  const direct=fixture()
  const video={...thumbnail,id:'c'.repeat(32),name:'video.mp4',role:'source' as const}
  const local={...direct,sourceMode:'local' as const,localAssetID:video.id,url:'',name:video.name}
  assert(!profileSourceCompatible(direct,profile))
  assert(!profileSourceCompatible(local,profile))
  assert.equal(applyWorkflowProfile(direct,channelID,profile),null)
  assert.equal(applyWorkflowProfile(local,channelID,profile),null)
  const source={...direct,hls:true,qualityHeight:720,url:'https://example.invalid/finite.m3u8',name:'video.ts'}
  const applied=applyWorkflowProfile(source,channelID,profile)
  assert(applied)
  assert.equal(source.qualityHeight,720)
  const request=buildWorkflowRequest(applied,now)
  assert(request.ok)
  assert.equal(request.payload.quality_height,1080)
  assert.equal(request.payload.profile_revision,4)
  for (const height of [0,720,undefined]) assert.deepEqual(buildWorkflowRequest({...applied,qualityHeight:height},now),{ok:false,error:'profile'})
  assert(!buildWorkflowRequest({...applied,hls:false,url:direct.url,name:direct.name,qualityHeight:0},now).ok)
  assert.deepEqual(buildWorkflowRequest({...applied,...local,appliedProfile:applied.appliedProfile,qualityHeight:0},now,[video]),{ok:false,error:'profile'})
  const manual=buildWorkflowRequest({...applied,appliedProfile:null,qualityHeight:720},now)
  assert(manual.ok)
  assert.equal(manual.payload.profile_revision,undefined)
  assert.equal(manual.payload.quality_height,720)
  const automatic=applyWorkflowProfile(applied,channelID,{mode:'archive',revision:5})
  assert(automatic)
  const highest=buildWorkflowRequest(automatic,now)
  assert(highest.ok)
  assert.equal(highest.payload.quality_height,undefined)
  assert(!buildWorkflowRequest({...automatic,qualityHeight:1080},now).ok)
})

test('loaded private policy can change only its quality without taking fields from another draft', () => {
  const saved = parseWorkflowProfile({ mode: 'private_upload', revision: 7, quality_height: 720, account_id: account.id, thumbnail_asset_id: thumbnail.id, made_for_kids: false })
  assert(saved)
  const unrelated = { ...fixture(), account: 'e'.repeat(32), thumb: '', template: '{channel}', kids: 'yes' }
  const original = structuredClone(unrelated)
  const fields = workflowProfileFields(unrelated.channel, saved)
  fields.qualityHeight = 1080
  const candidate = buildWorkflowProfile(fields, saved.mode, saved.revision)
  assert(candidate)
  assert(sameWorkflowProfile(candidate, { ...saved, quality_height: 1080 }))
  assert.equal(candidate.title_template, '')
  assert.deepEqual(unrelated, original)
  const nextChannel = workflowProfileFields('another', { mode: 'off', revision: 0 })
  assert.equal(nextChannel.account, '')
  assert.equal(nextChannel.thumb, '')
  assert.equal(nextChannel.kids, '')
  assert.equal(buildWorkflowProfile(nextChannel, 'private_upload', 0), null)
  assert.deepEqual(buildWorkflowProfile(fields, 'off', 7), { mode: 'off', revision: 7 })
})

test('capture preference reports tracking and chat gates separately without inferring delivery', () => {
  assert.equal(channelChatPreference(undefined), 'unknown')
  assert.equal(channelChatPreference({ enabled: true }), 'unknown')
  assert.equal(channelChatPreference({ enabled: false, collect_chat: true }), 'tracking_disabled')
  assert.equal(channelChatPreference({ enabled: true, collect_chat: false }), 'chat_disabled')
  assert.equal(channelChatPreference({ enabled: true, collect_chat: true }), 'enabled')
})

test('physical archive opt-in is explicit, archive-only, and legacy false is canonical', () => {
  const initial = fixture()
  const policy = { mode: 'archive' as const, revision: 8, archive_copy: true }
  assert.deepEqual(parseWorkflowProfile(policy), policy)
  assert(sameWorkflowProfile({ mode: 'archive', revision: 8 }, { mode: 'archive', revision: 8, archive_copy: false }))
  assert(!sameWorkflowProfile({ mode: 'archive', revision: 8 }, policy))
  for (const invalid of [null, 'true', 1]) assert.equal(parseWorkflowProfile({ mode: 'archive', revision: 8, archive_copy: invalid }), null)
  assert.equal(parseWorkflowProfile({ mode: 'off', revision: 8, archive_copy: true }), null)
  assert.equal(parseWorkflowProfile({ mode: 'private_upload', revision: 8, account_id: account.id, made_for_kids: false, archive_copy: true }), null)
  const fields = workflowProfileFields(initial.channel, policy)
  assert.equal(fields.archiveCopy, true)
  assert.deepEqual(buildWorkflowProfile(fields, 'archive', 8), policy)
  assert.equal(buildWorkflowProfile(fields, 'off', 8), null)
  assert.equal(buildWorkflowProfile({ ...fields, account: account.id, kids: 'no' }, 'private_upload', 8), null)
  assert.equal(initial.archiveCopy, false)
  assert.equal(initial.appliedProfile, null)
  assert.deepEqual(buildWorkflowProfile({ ...fields, archiveCopy: false }, 'archive', 8), { mode: 'archive', revision: 8 })
  assert.equal(workflowProfileFields(initial.channel, { mode: 'archive', revision: 8 }).archiveCopy, false)
})

test('archive request requires exact applied revision and cannot leak to a detached manual or private workflow', () => {
  const original = fixture()
  const profile = { mode: 'archive' as const, revision: 8, archive_copy: true }
  const applied = applyWorkflowProfile(original, 'd'.repeat(32), profile)
  assert(applied)
  const request = buildWorkflowRequest(applied, now)
  assert(request.ok)
  assert.equal(request.payload.archive_copy, true)
  assert.equal(request.payload.profile_revision, 8)
  assert.equal(request.payload.account_id, undefined)
  assert.equal(request.payload.made_for_kids, undefined)
  assert.deepEqual(buildWorkflowRequest({ ...applied, archiveCopy: false }, now), { ok: false, error: 'profile' })
  assert.deepEqual(buildWorkflowRequest({ ...applied, appliedProfile: null }, now), { ok: false, error: 'profile' })
  assert(!buildWorkflowRequest({ ...applied, account: account.id, kids: 'no' }, now).ok)
  const detached = buildWorkflowRequest({ ...applied, appliedProfile: null, archiveCopy: false }, now)
  assert(detached.ok)
  assert.equal(detached.payload.archive_copy, undefined)
  assert.equal(detached.payload.profile_revision, undefined)
  const legacy = applyWorkflowProfile(applied, 'd'.repeat(32), { mode: 'archive', revision: 9 })
  assert(legacy)
  const legacyRequest = buildWorkflowRequest(legacy, now)
  assert(legacyRequest.ok)
  assert.equal(legacyRequest.payload.archive_copy, undefined)
  assert.equal(legacyRequest.payload.profile_revision, 9)
  const video = { ...thumbnail, id: 'c'.repeat(32), name: 'video.mp4', role:'source' as const }
  const local = applyWorkflowProfile({ ...original, sourceMode: 'local', localAssetID: video.id, name: video.name, url: '' }, 'd'.repeat(32), profile)
  assert(local)
  const localRequest = buildWorkflowRequest(local, now, [video])
  assert(localRequest.ok)
  assert.equal(localRequest.payload.archive_copy, true)
  assert.equal(localRequest.payload.local_asset_id, video.id)
  assert.equal(resumeAction('archive', 'needs_review', false, true), 'reconcile')
  assert.equal(resumeAction('archive', 'waiting_space', false), 'space')
  assert.equal(resumeAction('archive', 'needs_review', true), null)
  assert.equal(resumeAction('archive', 'succeeded', false), null)
})
