import test from 'node:test'
import assert from 'node:assert/strict'
import { blankCoverTemplate, captureCoverEditor } from '../src/cover-template.ts'
import { coverSHA, coverDraftMatches, coverDraftMatchesEditor, coverManifest, prepareCoverCreate, prepareCoverExport, validateCoverDraft, validateCoverPublication, coverMediaURL } from '../src/cover-persistence.ts'
import type { CoverDraft, CoverPublication } from '../src/cover-persistence.ts'

test('cover persistence validates snapshots and exact export retries', async () => {
  const template = blankCoverTemplate()
  const snapshot = captureCoverEditor(template,[])
  const draft: CoverDraft = {
    id:'a'.repeat(32),revision:2,name:'fixture',template:snapshot.template,
    template_sha256:await coverSHA(new TextEncoder().encode(snapshot.template)),
    locks:[],references:[],created_at:'2026-12-11T10:00:00Z',updated_at:'2026-12-11T10:00:00Z'
  }
  assert.deepEqual(await validateCoverDraft(draft),draft)
  assert.equal(coverDraftMatches(draft,'fixture',snapshot),true)
  assert.equal(coverDraftMatches(draft,'other',snapshot),false)
  await assert.rejects(validateCoverDraft({...draft,template_sha256:'b'.repeat(64)}))
  const manifest=coverManifest(template,'en')
  assert.deepEqual(manifest,[])
  const blob=new Blob([new Uint8Array([1,2,3])],{type:'image/jpeg'})
  const a=await prepareCoverExport(draft,'cover.jpg','en',manifest,blob)
  const b=await prepareCoverExport(draft,'cover.jpg','en',manifest,blob)
  assert.deepEqual(a,b)
  assert.notEqual((await prepareCoverExport({...draft,revision:3},'cover.jpg','en',manifest,blob)).write.export_id,a.write.export_id)
  const publication: CoverPublication={
    asset:{id:a.write.export_id,name:'cover.jpg',bytes:3,sha256:a.sha256,created_at:draft.updated_at},
    provenance:{version:1,asset_id:a.write.export_id,name:'cover.jpg',bytes:3,sha256:a.sha256,width:1280,height:720,mime:'image/jpeg',
      renderer:'browser_canvas_declared_v1',input_verification:'catalog_and_raster_sha256_v1',language:'en',draft,inputs:[],created_at:draft.updated_at}
  }
  assert.equal(await validateCoverPublication(publication,draft,a.write,a.sha256,3),publication)
  await assert.rejects(validateCoverPublication({...publication,provenance:{...publication.provenance,width:1}},draft,a.write,a.sha256,3))
  await assert.rejects(validateCoverPublication({...publication,provenance:{...publication.provenance,created_at:'2026-12-11T10:01:00Z'}},draft,a.write,a.sha256,3))
  await assert.rejects(validateCoverPublication({...publication,provenance:{...publication.provenance,draft:{...draft,created_at:'2026-12-11T09:00:00Z'}}},draft,a.write,a.sha256,3))
  const url=coverMediaURL({dataId:'b'.repeat(32),instanceId:'local'},publication.asset)
  assert.match(url,/^\/api\/v1\/covers\/media\/[0-9a-f]{32}\/content\?/)
  assert.ok(url.includes('instance_id=local'))
})

test('reopened minified draft stays saved; exact receipts and ambiguous creates stay fenced', async () => {
  const template = blankCoverTemplate()
  const editor = captureCoverEditor(template,[])
  const minified = JSON.stringify(template)
  const draft: CoverDraft = {
    id:'a'.repeat(32),revision:1,name:'fixture',template:minified,
    template_sha256:await coverSHA(new TextEncoder().encode(minified)),
    locks:[],references:[],created_at:'2026-12-11T10:00:00Z',updated_at:'2026-12-11T10:00:00Z'
  }
  assert.deepEqual(await validateCoverDraft(draft),draft)
  assert.equal(coverDraftMatchesEditor(draft,'fixture',editor),true)
  assert.equal(coverDraftMatches(draft,'fixture',editor),false)
  const pending = prepareCoverCreate(null,'fixture',editor)
  assert.equal(prepareCoverCreate(pending,'fixture',editor),pending)
  const changed = captureCoverEditor({...template,title:{...template.title,text:'changed'}},[])
  assert.equal(coverDraftMatchesEditor(draft,'fixture',changed),false)
  const fresh = prepareCoverCreate(pending,'fixture',changed)
  assert.notEqual(fresh.id,pending.id)
  assert.equal(fresh.expected_revision,0)
  assert.equal(fresh.template,changed.template)
  assert.notEqual(prepareCoverCreate(pending,'other name',editor).id,pending.id)
})
