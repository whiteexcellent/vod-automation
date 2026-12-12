import {test} from 'node:test'
import assert from 'node:assert/strict'
import type {Asset} from '../src/api.ts'
import {chatArchiveScope,chatAlignmentKey,chatRangeKey,readChatExport} from '../src/chat-archive.ts'

const data='a'.repeat(32),id='b'.repeat(32),asset:Asset={id,name:'source.mp4',bytes:4096,sha256:'c'.repeat(64),created_at:'2026-12-10T00:00:00Z',role:'source'}
const range={channel:'example',start:'2026-12-10T00:00:00Z',end:'2026-12-10T01:00:00Z'}
const view={mode:'authenticated' as const,generation:7,mediaReady:true}
test('archive scope changes with installation, instance and session; unknown/locked cannot retain a scope',()=>{
 const s=chatArchiveScope(data,'instance',view);assert(s)
 assert.notEqual(s,chatArchiveScope('d'.repeat(32),'instance',view))
 assert.notEqual(s,chatArchiveScope(data,'other',view))
 assert.notEqual(s,chatArchiveScope(data,'instance',{...view,generation:8}))
 assert.equal(chatArchiveScope(data,'instance',{...view,mode:'locked'}),'')
 assert.equal(chatArchiveScope(data,'instance',{...view,mode:'unknown'}),'')
 assert.equal(chatArchiveScope('','instance',view),'')
 assert(chatArchiveScope(data,'instance',{mode:'legacy',generation:1,mediaReady:false}))
})
test('overlay confirmation pins the reviewed range, source fingerprint and template independently of presentation filters',()=>{
 const scope=chatArchiveScope(data,'instance',view)
 const key=(r=range,review=1,assets=[asset],template:unknown=null)=>chatAlignmentKey(scope,r,review,id,assets,template)
 const original=key();assert(original)
 assert.notEqual(key({...range,end:'2026-12-10T02:00:00Z'}),original)
 assert.notEqual(key(range,2),original)
 assert.notEqual(key(range,1,[{...asset,sha256:'d'.repeat(64)}]),original)
 assert.notEqual(key(range,1,[{...asset,bytes:8192}]),original)
 assert.notEqual(key(range,1,[asset],{width:100}),original)
 assert.equal(key(range,1,[{...asset,role:'proxy'}]),'')
 assert.equal(key(range,1,[asset,asset]),'')
 assert.equal(key(range,0),'')
 assert.notEqual(chatRangeKey(range),chatRangeKey({...range,text:'filter'}))
})
const type={'Content-Type':'application/x-ndjson'}
const signal=()=>new AbortController().signal
test('bounded export preserves complete JSONL and empty results, rejects oversized and truncated bodies',async()=>{
 const body='{"message_id":"1"}\n'
 const result=await readChatExport(new Response(body,{headers:type}),signal(),128)
 assert.equal(await result.text(),body)
 assert.equal((await readChatExport(new Response('',{headers:type}),signal(),128)).size,0)
 await assert.rejects(readChatExport(new Response(body,{headers:type}),signal(),4),/limit/)
 await assert.rejects(readChatExport(new Response(body,{headers:{...type,'Content-Length':'1024'}}),signal(),128),/limit/)
 await assert.rejects(readChatExport(new Response(body.trimEnd(),{headers:type}),signal(),128),/Incomplete/)
 await assert.rejects(readChatExport(new Response(body,{headers:{...type,'Content-Length':'100'}}),signal(),128),/Incomplete/)
 await assert.rejects(readChatExport(new Response('login page'),signal(),128),/unavailable/)
})
test('aborted or errored streaming export never produces a partial blob',async()=>{
 const encoder=new TextEncoder(),controller=new AbortController()
 let canceled=false
 const stream=new ReadableStream<Uint8Array>({start(c){c.enqueue(encoder.encode('{}\n'))},cancel(){canceled=true}})
 const pending=readChatExport(new Response(stream,{headers:type}),controller.signal,128)
 controller.abort();await assert.rejects(pending,/abort/i);assert(canceled)
 const broken=new ReadableStream<Uint8Array>({start(c){c.enqueue(encoder.encode('{}\n'));c.error(new Error('broken transport'))}})
 await assert.rejects(readChatExport(new Response(broken,{headers:type}),signal(),128),/broken transport/)
})
