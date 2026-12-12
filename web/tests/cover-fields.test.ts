import {test} from 'node:test'
import assert from 'node:assert/strict'
import {blankCoverTemplate,fillCoverHeadings,serializeCoverTemplate} from '../src/cover-template.ts'
const values={channel:'Örnek',source:'$& Türkçe',date:'2024-02-29'}
test('explicit cover fill replaces all heading fields literally without rewriting the reusable design',()=>{
  const t=blankCoverTemplate()
  t.title.text='{source} · {channel}'
  t.subtitle.text='{channel} {date}'
  const original=serializeCoverTemplate(t)
  const result=fillCoverHeadings(t,values)
  assert.equal(result?.title.text,'$& Türkçe · Örnek')
  assert.equal(result?.subtitle.text,'Örnek 2024-02-29')
  assert.equal(serializeCoverTemplate(t),original)
})
test('missing, invalid, recursive or oversized fields reject the entire edit',()=>{
  const t=blankCoverTemplate()
  assert.equal(fillCoverHeadings(t,values),null)
  t.title.text='{date}'
  t.subtitle.text='{channel}'
  for(const overrides of [{date:'2025-02-29'},{channel:'  '},{channel:'{source}'},{channel:'x'.repeat(141)},{channel:'a\nb'}]){
    assert.equal(fillCoverHeadings(t,{...values,...overrides}),null)
  }
  assert.equal(t.title.text,'{date}')
})
