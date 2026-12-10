import { test } from 'node:test'
import assert from 'node:assert/strict'
import { blankWorkflowDraft, buildWorkflowRequest, workflowTitle, validWorkflowURL, connectedAccount, thumbnailEligible, resumeAction } from '../src/workflow-form.ts'

const account = { id: 'a'.repeat(32), label: 'Synthetic account', channel_id: 'UC' + 'X'.repeat(22), created_at: '2026-01-01T00:00:00Z' }
const thumbnail = { id: 'b'.repeat(32), name: 'cover.png', bytes: 2048, sha256: 'f'.repeat(64), created_at: '2026-01-01T00:00:00Z' }
const now = new Date('2026-01-10T12:00:00Z').getTime()
const fixture = () => ({ ...blankWorkflowDraft(), channel: 'synthetic', sourceID: 'vod-123', title: 'Synthetic source', start: '2026-01-02T10:00', end: '2026-01-02T11:00', url: 'https://media.example.invalid/vod.mp4', name: 'video.mp4' })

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
})
