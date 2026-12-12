import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  browserProjectDraftStorage, chooseProjectDraft, clearProjectDraft, MAX_PROJECT_DRAFT_BYTES,
  MAX_PROJECT_DRAFT_REVISIONS, MAX_STORAGE_SCAN, PROJECT_DRAFT_PREFIX, projectSnapshotsEqual,
  readProjectDrafts, writeProjectDraft
} from '../src/project-recovery.ts'
import type { DraftStorage, ProjectDraft, ProjectSnapshot, RecoveryScope } from '../src/project-recovery.ts'

class MemoryStorage implements DraftStorage {
  data = new Map<string, string>()
  get length() { return this.data.size }
  key(i: number) { return Array.from(this.data.keys())[i] ?? null }
  getItem(k: string) { return this.data.get(k) ?? null }
  setItem(k: string, value: string) { this.data.set(k, value) }
  removeItem(k: string) { this.data.delete(k) }
}
const scope: RecoveryScope<'timeline'> = { dataId: 'installation-01', kind: 'timeline', projectId: 'a'.repeat(32) }
const asset = 'b'.repeat(32)
const base: ProjectSnapshot<'timeline'> = { name: 'Project', document: { schema_version: 1, segments: [], export_mode: 'auto' } }
const changed: ProjectSnapshot<'timeline'> = { name: 'Project edited', document: { schema_version: 1, segments: [{id: 'clip-1', asset_id: asset, start_ms: 0, end_ms: 1000}], export_mode: 'encode' } }
const later: ProjectSnapshot<'timeline'> = { ...changed, name: 'Later edits' }
const key = (revision: number, s: RecoveryScope = scope) => PROJECT_DRAFT_PREFIX + s.dataId + ':' + s.kind + ':' + s.projectId + ':' + revision
const mustWrite = (s: DraftStorage, r = 1, snapshot = changed, b = base, previous?: ProjectDraft<'timeline'>) => {
  const result = writeProjectDraft(s, scope, r, snapshot, b, previous)
  if (result.status !== 'ok') assert.fail('unexpected write status ' + result.status)
  return result.draft
}
const mustRead = (s: DraftStorage, r = 1, snapshot = base, sc = scope) => {
  const result = readProjectDrafts(s, sc, r, snapshot)
  if (result.status !== 'ok') assert.fail('unexpected read status ' + result.status)
  return result
}

test('explicit restore is available only for the exact same server revision and base', () => {
  const s = new MemoryStorage()
  const draft = mustWrite(s)
  assert.equal(s.length, 1)
  const result = mustRead(s)
  assert.equal(result.candidates[0].action, 'restore')
  assert.equal(result.malformed, 0)
  assert.deepEqual(chooseProjectDraft(draft, scope, 1, base, 'restore', s), changed)
  for (const [revision, server] of [[2, base], [1, later], [2, later]] as const) {
    assert.equal(mustRead(s, revision, server).candidates[0].action, 'copy')
    assert.equal(chooseProjectDraft(draft, scope, revision, server, 'restore', s), null)
    assert.deepEqual(chooseProjectDraft(draft, scope, revision, server, 'copy', s), changed)
  }
  assert.equal(s.length, 1, 'reading or choosing must not mutate storage')
  assert.equal(mustRead(s, 2, changed).candidates[0].action, 'identical')
  assert.equal(chooseProjectDraft(draft, scope, 2, changed, 'restore', s), null)
  assert.equal(chooseProjectDraft(draft, scope, 2, changed, 'copy', s), null)
})

test('scope and revision keys isolate installations and projects', () => {
  const s = new MemoryStorage()
  const first = mustWrite(s)
  mustWrite(s, 2, later)
  assert.deepEqual(mustRead(s, 2).candidates.map(c => [c.draft.revision, c.action]), [[2, 'restore'], [1, 'copy']])
  for (const other of [{...scope, dataId:'another-installation'}, {...scope, projectId:'different-project'}]) {
    assert.deepEqual(mustRead(s, 1, base, other).candidates, [])
    assert.equal(chooseProjectDraft(first, other, 1, base, 'restore', s), null)
  }
  assert.equal(readProjectDrafts(s, {...scope,dataId:''}, 1, base).status, 'invalid')
  assert.equal(writeProjectDraft(s, {...scope,dataId:'../../bad'}, 1, changed, base).status, 'invalid')
  assert.equal(writeProjectDraft(s, scope, 0, changed, base).status, 'invalid')
  assert.equal(readProjectDrafts(s, scope, Number.MAX_SAFE_INTEGER + 1, base).status, 'invalid')
  assert.deepEqual([...s.data.keys()], [key(1),key(2)])
})

test('all fields, array ordering, name and whitespace affect exact snapshot equality', () => {
  const reordered = { document: { export_mode:'encode', segments:[{end_ms:1000,start_ms:0,asset_id:asset,id:'clip-1'}],schema_version:1}, name:changed.name } as ProjectSnapshot<'timeline'>
  assert(projectSnapshotsEqual('timeline', changed, reordered))
  assert(!projectSnapshotsEqual('timeline', changed, {...changed, name:'Project edited '}))
  assert(!projectSnapshotsEqual('timeline', changed, {...changed, document:{...changed.document, export_mode:'auto'}}))
  assert(!projectSnapshotsEqual('timeline', changed, {...changed, document:{...changed.document, segments:[{...changed.document.segments[0], end_ms:1001}]}}))
  const two = {...changed, document:{...changed.document, segments:[...changed.document.segments,{id:'clip-2',asset_id:asset,start_ms:1000,end_ms:2000}]}}
  assert(!projectSnapshotsEqual('timeline',two,{...two,document:{...two.document,segments:[...two.document.segments].reverse()}}))
  assert(!projectSnapshotsEqual('timeline', changed, {...changed, document:{...changed.document, extra:1}} as unknown as typeof changed))
  const s = new MemoryStorage()
  const draft = mustWrite(s)
  assert.equal(mustRead(s, 2, reordered).candidates[0].action, 'identical')
  const detached = chooseProjectDraft(draft, scope, 1, base, 'restore', s)!
  detached.document.segments[0].end_ms = 1500
  assert.deepEqual(mustRead(s).candidates[0].draft.snapshot, changed)
})

test('exact acknowledged record can be removed, stale acknowledgement cannot remove later edits', () => {
  const s = new MemoryStorage()
  const first = mustWrite(s)
  assert.equal(writeProjectDraft(s, scope, 1, later, base).status, 'conflict')
  assert.equal(writeProjectDraft(s, scope, 1, changed, later, first).status, 'conflict')
  assert.equal(writeProjectDraft(s, scope, 1, base, base).status, 'unchanged')
  assert.equal(s.getItem(key(1)), first.token)
  const second = mustWrite(s, 1, later, base, first)
  assert.notEqual(first.token, second.token)
  assert.equal(clearProjectDraft(s, first).status, 'conflict')
  assert.equal(chooseProjectDraft(first, scope, 1, base, 'restore', s), null)
  assert.deepEqual(chooseProjectDraft(second, scope, 1, base, 'restore', s), later)
  assert.equal(writeProjectDraft(s, scope, 1, changed, base, first).status, 'conflict')
  assert.equal(clearProjectDraft(s, second).status, 'ok')
  assert.equal(clearProjectDraft(s, second).status, 'absent')
  assert.equal(writeProjectDraft(s, scope, 1, changed, base, second).status, 'conflict')
})

test('a draft that returns to the same snapshot still has a new record identity', () => {
  const s = new MemoryStorage()
  const originalNow = Date.now
  Date.now = () => 1000
  try {
    const first = mustWrite(s)
    const second = mustWrite(s, 1, later, base, first)
    const third = mustWrite(s, 1, changed, base, second)
    assert.equal(first.savedAt, third.savedAt)
    assert(projectSnapshotsEqual('timeline', first.snapshot, third.snapshot))
    assert.notEqual(first.recordId, third.recordId)
    assert.equal(clearProjectDraft(s, first).status, 'conflict')
    assert.equal(s.getItem(key(1)), third.token)
  } finally { Date.now = originalNow }
})

test('malformed, oversized or mis-scoped records are reported and never replaced or removed implicitly', () => {
  const s = new MemoryStorage()
  const first = mustWrite(s)
  const values = [
    '{',
    'x'.repeat(MAX_PROJECT_DRAFT_BYTES + 1),
    JSON.stringify({...JSON.parse(first.token),schemaVersion:2}),
    JSON.stringify({...JSON.parse(first.token),revision:2}),
    JSON.stringify({...JSON.parse(first.token),scope:{...scope,dataId:'elsewhere'}}),
    JSON.stringify({...JSON.parse(first.token),accessToken:'must not persist'}),
    JSON.stringify({...JSON.parse(first.token),snapshot:{...changed,secret:'must not persist'}})
  ]
  for (const raw of values) {
    s.setItem(key(1), raw)
    const result = mustRead(s)
    assert.equal(result.malformed, 1)
    assert.deepEqual(result.candidates, [])
    assert.equal(writeProjectDraft(s, scope, 1, later, base).status, 'malformed')
    assert.equal(clearProjectDraft(s, first).status, 'conflict')
    assert.equal(s.getItem(key(1)), raw)
  }
  s.setItem(key(1), first.token)
  s.setItem(key(3), '{')
  s.setItem(key(4), first.token)
  assert.equal(mustRead(s).candidates.length, 1)
  assert.equal(mustRead(s).malformed, 2)
})

test('strict current schemas reject unexpected payload fields, malformed IDs and invalid values', () => {
  const s = new MemoryStorage()
  const first = mustWrite(s)
  const clip = changed.document.segments[0]
  const bad = [
    {...changed, oauth:{access_token:'secret'}},
    {...changed, name:'\ud800'},
    {...changed, name:'ş'.repeat(101)},
    {...changed, document:{...changed.document, api_key:'secret'}},
    {...changed, document:{...changed.document, segments:[{...clip,asset_id:'https://example.test/?token=secret'}]}},
    {...changed, document:{...changed.document, segments:[{...clip,id:'a'.repeat(129)}]}},
    {...changed, document:{...changed.document, segments:[{...clip,end_ms:NaN}]}},
    {...changed, document:{...changed.document, segments:Array(1)}},
    {...changed, document:{...changed.document, segments:[clip,clip]}}
  ]
  for (const value of bad) {
    assert.equal(writeProjectDraft(s,scope,1,value as typeof changed,base,first).status, 'invalid')
    assert.equal(s.getItem(key(1)), first.token)
  }
})

test('composition recovery validates and preserves canvas, layers, soundtrack and exact timing', () => {
  const s = new MemoryStorage()
  const compScope: RecoveryScope<'composition'> = {...scope,kind:'composition'}
  const compBase: ProjectSnapshot<'composition'> = {
    name:'Composition', document:{version:1, clips:[{assetId:asset,startMS:100,endMS:2100}], layers:[],originalVolumePermille:1000,fadeInMS:0,fadeOutMS:0}
  }
  const comp: ProjectSnapshot<'composition'> = {name:'Composition draft',document:{
    ...compBase.document, canvas:{width:320,height:240}, originalVolumePermille:700, fadeInMS:100, fadeOutMS:200,
    layers:[
      {kind:'text',startMS:0,endMS:1000,x:10,y:20,text:'First line\nSecond line',color:'#ffffff',fontSize:24},
      {kind:'image',startMS:100,endMS:1800,x:20,y:20,assetId:'c'.repeat(32),width:80,height:80}
    ],
    soundtrack:{assetId:'d'.repeat(32),sourceStartMS:300,startMS:0,endMS:2000,volumePermille:300}
  }}
  const written = writeProjectDraft(s, compScope, 1, comp, compBase)
  if (written.status !== 'ok') assert.fail('unexpected write ' + written.status)
  const read = readProjectDrafts(s,compScope,1,compBase)
  if (read.status !== 'ok') assert.fail('unexpected read ' + read.status)
  assert.equal(read.candidates[0].action,'restore')
  assert.deepEqual(chooseProjectDraft(written.draft,compScope,1,compBase,'restore',s),comp)
  assert.deepEqual(mustRead(s).candidates, [])
  for (const doc of [
    {...comp.document, animation:{credential:'secret'}},
    {...comp.document, layers:[{...comp.document.layers[0],color:['#ffffff']}]},
    {...comp.document, layers:[{...comp.document.layers[0],assetId:'secret'}]},
    {...comp.document, soundtrack:{...comp.document.soundtrack,volumePermille:301}},
    {...comp.document, fadeInMS:2001},
    {...comp.document, clips:[{assetId:'file:///secret',startMS:100,endMS:2100}]},
    {...comp.document, layers:[{...comp.document.layers[0],text:'a'.repeat(513)}]},
  ]) {
    assert.equal(writeProjectDraft(s,compScope,1,{name:comp.name,document:doc} as unknown as typeof comp,compBase,written.draft).status,'invalid')
  }
  assert.equal(s.getItem(key(1,compScope)),written.draft.token)
})

test('per-project revision and total scan caps are enforced without deleting evidence', () => {
  const s = new MemoryStorage()
  for (let r=1;r<=MAX_PROJECT_DRAFT_REVISIONS;r++) mustWrite(s,r)
  assert.equal(writeProjectDraft(s,scope,MAX_PROJECT_DRAFT_REVISIONS+1,changed,base).status,'limit')
  assert.equal(mustRead(s).candidates.length,MAX_PROJECT_DRAFT_REVISIONS)
  s.setItem(key(MAX_PROJECT_DRAFT_REVISIONS+1),'{')
  assert.equal(readProjectDrafts(s,scope,1,base).status,'limit')
  assert.equal(s.length,MAX_PROJECT_DRAFT_REVISIONS+1)
  const unrelated = new MemoryStorage()
  for (let i=0;i<=MAX_STORAGE_SCAN;i++) unrelated.setItem('foreign-'+i,'')
  assert.equal(readProjectDrafts(unrelated,scope,1,base).status,'limit')
  assert.equal(writeProjectDraft(unrelated,scope,1,changed,base).status,'limit')
  assert.equal(unrelated.length,MAX_STORAGE_SCAN+1)
})

test('quota, disabled storage, and racing readbacks return statuses and keep prior evidence', () => {
  assert.equal(browserProjectDraftStorage(),null)
  assert.equal(writeProjectDraft(null,scope,1,changed,base).status,'unavailable')
  assert.equal(readProjectDrafts(null,scope,1,base).status,'unavailable')
  class Broken extends MemoryStorage { override get length(): number { throw new DOMException('blocked','SecurityError') } }
  assert.equal(readProjectDrafts(new Broken(),scope,1,base).status,'unavailable')
  assert.equal(writeProjectDraft(new Broken(),scope,1,changed,base).status,'unavailable')
  class Quota extends MemoryStorage {
    full=false
    override setItem(k:string,v:string) { if(this.full) throw new DOMException('full','QuotaExceededError');super.setItem(k,v) }
  }
  const s=new Quota(), first=mustWrite(s)
  s.full=true
  assert.equal(writeProjectDraft(s,scope,1,later,base,first).status,'quota')
  assert.equal(s.getItem(key(1)),first.token)
  class Race extends MemoryStorage {
    override setItem(k:string,v:string) { super.setItem(k,v); super.setItem(k,'other writer') }
  }
  assert.equal(writeProjectDraft(new Race(),scope,1,changed,base).status,'conflict')
})
