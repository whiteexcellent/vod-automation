import {test} from 'node:test'
import assert from 'node:assert/strict'
import type {Asset} from '../src/api.ts'
import type {MultitrackProject} from '../src/multitrack.ts'
import {clone,stable,projectValidation,readMultitrack,renderPayload,fullSourcePins,layerSelection,respectsLayerLocks,selectionDelta,translateSelection,duplicateSelection,removeSelection,rebindLayer,eligibleMediaAssets,mediaIssues,graphicAssets,evaluate} from '../src/multitrack.ts'
import {portableMultitrack,readPortableMultitrack,importPortableMultitrack} from '../src/multitrack.ts'
import {previewWindow,previewTimelinePosition,previewSeekPosition,previewAsset} from '../src/multitrack.ts'
import type {Job} from '../src/api.ts'

const video='1'.repeat(32),audio='2'.repeat(32),replacement='3'.repeat(32),graphic='4'.repeat(32)
const asset=(id:string,name:string,role:Asset['role']='source'):Asset=>({id,name,role,bytes:4096,sha256:'a'.repeat(64),created_at:'2026-12-10T00:00:00Z'})
test('portable saved revision roundtrip and atomic fingerprint rebind',()=>{
 const p=fixture(),catalog=[asset(video,'clip.mp4'),asset(audio,'sound.wav')]
 const manifest=portableMultitrack({name:'Project',document:p},'9'.repeat(32),7,catalog)
 assert.deepEqual(readPortableMultitrack(JSON.parse(JSON.stringify(manifest))),manifest)
 assert.deepEqual(importPortableMultitrack(manifest,catalog),manifest.snapshot)
 const replacementAsset=asset(replacement,'new.mp4')
 const rebound=importPortableMultitrack(manifest,[replacementAsset,catalog[1]])
 assert.equal(rebound.document.document.tracks[0].layers[0].assetId,replacement)
 assert.equal(manifest.snapshot.document.document.tracks[0].layers[0].assetId,video)
 assert.throws(()=>importPortableMultitrack(manifest,[{...replacementAsset,sha256:'b'.repeat(64)},catalog[1]]))
 assert.throws(()=>importPortableMultitrack(manifest,[replacementAsset,{...replacementAsset,id:'8'.repeat(32)},catalog[1]]))
 assert.throws(()=>readPortableMultitrack({...manifest,version:2}))
 assert.throws(()=>readPortableMultitrack({...manifest,source_pins:[]}))
 assert.throws(()=>readPortableMultitrack({...manifest,path:'secret'}))
})
function fixture(version:2|3=3):MultitrackProject{return {kind:version===3?'multitrack-v3':'multitrack-v2',document:{version,canvas:{width:320,height:180},fps:30,durationMS:6000,tracks:[
 {id:'video',kind:'video',layers:[{id:'v',assetId:video,startMS:1000,durationMS:1000,sourceStartMS:200,width:320,height:180,fadeInMS:100,keyframes:{opacity:[{timeMS:300,value:.5},{timeMS:900,value:1}]}}]},
 {id:'audio',kind:'audio',layers:[{id:'a',assetId:audio,startMS:1025,durationMS:700,sourceStartMS:300,fadeOutMS:100,keyframes:{gain:[{timeMS:200,value:.5}]}}]},
 {id:'text',kind:'text',layers:[{id:'t',startMS:3500,durationMS:500,text:'Title',color:'#FFFFFF',fontSize:18,width:180,height:36}]}
]}}}

test('mixed media selection translates on one visual grid; local animation, source and offsets remain exact',()=>{
 for(const version of [2,3] as const){
  const p=fixture(version),before=stable(p)
  assert.equal(projectValidation(p),'')
  assert.deepEqual(layerSelection(p.document,['a','missing','v','a']),['v','a'])
  const moved=translateSelection(p,['a','v'],2333)
  assert.ok(moved)
  assert.equal(moved.document.tracks[0].layers[0].startMS,2300)
  assert.equal(moved.document.tracks[1].layers[0].startMS,2325)
  assert.deepEqual(moved.document.tracks[2],p.document.tracks[2])
  for(const index of [0,1])assert.deepEqual({...moved.document.tracks[index].layers[0],startMS:p.document.tracks[index].layers[0].startMS},p.document.tracks[index].layers[0])
  assert.deepEqual(evaluate(moved.document,2500).map(s=>[s.kind,s.sourceTimeMS,s.opacity,s.gain]),evaluate(p.document,1200).map(s=>[s.kind,s.sourceTimeMS,s.opacity,s.gain]))
  assert.equal(stable(p),before)
  assert.deepEqual(readMultitrack(moved),moved)
 }
})

test('optional nearby edge snapping is deterministic, preserves frame alignment and never clips group bounds',()=>{
 const d=fixture().document
 assert.equal(selectionDelta(d,['v','a'],2300),1300)
 assert.equal(selectionDelta(d,['v','a'],2300,true),1500) // group end snaps to title start
 assert.equal(selectionDelta(d,['v','a'],5300,true),null)
 assert.equal(selectionDelta(d,['v','a'],-500,true),null)
 assert.equal(selectionDelta(d,['a'],2301),1276) // audio-only millisecond precision
 assert.equal(selectionDelta(d,['v','v'],2000),null)
 assert.equal(selectionDelta(d,['unknown'],2000),null)
 assert.equal(selectionDelta(d,['v'],NaN),null)
 const offGrid=clone(d);offGrid.tracks[2].layers[0].startMS=3700;offGrid.tracks[1].layers.push({...offGrid.tracks[1].layers[0],id:'off',startMS:3327})
 assert.equal(selectionDelta(offGrid,['v','a'],2327,true),1300) // nearest 3327 end is off-grid, rejected
})

test('duplicate preserves track stack and exact animation without changing original or schema; failed duplicates are atomic',()=>{
 const p=fixture(),before=stable(p),ids=['copy-v','copy-a'];let i=0
 const duplicated=duplicateSelection(p,['a','v'],2300,[],false,()=>ids[i++])
 assert.ok(duplicated)
 assert.deepEqual(duplicated.ids,ids)
 assert.deepEqual(duplicated.project.document.tracks[0].layers.map(l=>l.id),['v','copy-v'])
 assert.deepEqual(duplicated.project.document.tracks[1].layers.map(l=>l.id),['a','copy-a'])
 for(let j=0;j<2;j++)assert.deepEqual(duplicated.project.document.tracks[j].layers[1],{...p.document.tracks[j].layers[0],id:ids[j],startMS:p.document.tracks[j].layers[0].startMS+1300})
 assert.equal(stable(p),before)
 assert.deepEqual(readMultitrack(duplicated.project),duplicated.project)
 const payload=renderPayload(duplicated.project,'Example');assert.deepEqual(Object.keys(payload).sort(),['document','name'])
 assert.equal(duplicateSelection(p,['v'],2300,['v'],false,()=> 'copy'),null)
 assert.equal(duplicateSelection(p,['v'],2300,[],false,()=> 'v'),null)
 assert.equal(duplicateSelection(p,['v','a'],2300,[],false,()=> 'same'),null)
 assert.equal(duplicateSelection(p,['v'],5800,[],false,()=> 'copy'),null)
 const crowded=fixture(2)
 for(let j=0;j<4;j++)crowded.document.tracks[0].layers.push({...crowded.document.tracks[0].layers[0],id:'extra'+j})
 assert.equal(projectValidation(crowded),'')
 assert.equal(duplicateSelection(crowded,['v'],2300,[],false,()=> 'overflow'),null) // V2 total input budget
 assert.equal(stable(p),before)
})

test('session locks protect exact layers, deletion, track reordering and undo direction while allowing independent edits',()=>{
 const p=fixture(),before=stable(p),locked=['v']
 assert.equal(translateSelection(p,['v','a'],2000,locked),null)
 assert.equal(removeSelection(p,['v','a'],locked),null)
 const moved=translateSelection(p,['a'],2100,locked);assert.ok(moved)
 assert(respectsLayerLocks(p.document,moved.document,locked))
 const edited=clone(p);edited.document.tracks[0].layers[0].keyframes!.opacity![0].value=.75
 assert(!respectsLayerLocks(p.document,edited.document,locked))
 assert(!respectsLayerLocks(edited.document,p.document,locked)) // undo cannot change locked clip either
 const reordered=clone(p);reordered.document.tracks.reverse()
 assert(!respectsLayerLocks(p.document,reordered.document,locked))
 const deleted=removeSelection(p,['a'],locked);assert.ok(deleted)
 assert.deepEqual(deleted.document.tracks.map(t=>t.id),['video','text'])
 assert.equal(removeSelection(p,['v','t']),null) // no visual layer left
 assert.equal(stable(p),before)
})

test('explicit replacement uses unique exact media identities and blocks derivative/unsettled roles',()=>{
 const p=fixture(),before=stable(p),v=asset(video,'old.mp4'),r=asset(replacement,'new.mp4','render'),a=asset(audio,'sound.wav')
 const catalog=[v,r,a]
 for(const role of ['proxy','preview','review'] as const){
  const blocked={...r,role}
  assert.deepEqual(eligibleMediaAssets([v,blocked,a],'video'),[v])
  assert.equal(rebindLayer(p,'v',replacement,[v,blocked,a]),null)
  assert.equal(fullSourcePins(p.document,[{...v,role},r,a]),null)
  assert.deepEqual(mediaIssues(p.document,[{...v,role},r,a]).map(i=>i.reason),['incompatible'])
  assert.deepEqual(graphicAssets([asset(graphic,'logo.png',role)]),[])
 }
 const changed=rebindLayer(p,'v',replacement,catalog);assert.ok(changed)
 assert.deepEqual(changed.document.tracks[0].layers[0],{...p.document.tracks[0].layers[0],assetId:replacement})
 assert.equal(rebindLayer(p,'v',replacement,[...catalog,r]),null)
 assert.equal(rebindLayer(p,'v',replacement,[v,{...r,sha256:'invalid'},a]),null)
 assert.equal(rebindLayer(p,'v',audio,catalog),null)
 assert.equal(rebindLayer(p,'v',replacement,catalog,['v']),null)
 assert.equal(rebindLayer(p,'t',replacement,catalog),null)
 assert.equal(stable(p),before)
 const missing=rebindLayer(p,'v',replacement,[r,a]);assert.ok(missing)
 assert.deepEqual(mediaIssues(missing.document,[r,a],undefined,true),[])
})

test('rendered preview clock maps V2 and offset V3 playback without crossing half-open boundaries',()=>{
 const whole=previewWindow(renderPayload(fixture(2),'Project'))
 assert.deepEqual(whole,{range_start_ms:0,range_end_ms:6000})
 const p=renderPayload(fixture(),'Project',{range_start_ms:1000,range_end_ms:3000})
 const range=previewWindow(p)
 assert.ok(range)
 assert.deepEqual(range,{range_start_ms:1000,range_end_ms:3000})
 assert.equal(previewTimelinePosition(range,0),1000)
 assert.equal(previewTimelinePosition(range,.025),1025)
 assert.equal(evaluate(p.document,previewTimelinePosition(range,.025)!).find(s=>s.kind==='audio')?.sourceTimeMS,300)
 assert.equal(previewTimelinePosition(range,.125),1125)
 assert.equal(evaluate(p.document,previewTimelinePosition(range,.125)!).find(s=>s.kind==='audio')?.sourceTimeMS,400)
 assert.equal(previewTimelinePosition(range,2),2999)
 assert.equal(previewTimelinePosition(range,2.05),2999)
 for(const time of [-1,NaN,Infinity])assert.equal(previewTimelinePosition(range,time),null)
 assert.equal(previewSeekPosition(range,1025,2),.025)
 assert.equal(previewSeekPosition(range,1125,2),.125)
 assert.equal(previewSeekPosition(range,2999,2),1.999)
 for(const time of [999,3000,NaN,1025.5])assert.equal(previewSeekPosition(range,time,2),null)
 assert.equal(previewSeekPosition(range,2999,1.5),null)
 for(const duration of [0,-1,NaN,Infinity])assert.equal(previewSeekPosition(range,1025,duration),null)
 assert.equal(previewWindow({...p,range_start_ms:undefined}),null)
 assert.equal(previewWindow({...p,range_start_ms:1001}),null)
 const oversized=fixture();oversized.document.durationMS=60000
 assert.equal(previewWindow(renderPayload(oversized,'Project')),null)
})

test('rendered preview playback requires one matching registered output with a compatible role',()=>{
 const p=renderPayload(fixture(),'Project',{range_start_ms:1000,range_end_ms:3000})
 const a=asset('5'.repeat(32),'Preview.mp4','preview')
 const job:Job={id:a.id,kind:'multitrack_preview',state:'succeeded',priority:0,progress:100,attempts:1,cancel_requested:false,payload:clone(p),result:{asset:a,preview:true,range_start_ms:1000,range_end_ms:3000,quality:{version:3,reencoded:true,expectedDurationMS:2000,output:{sizeBytes:a.bytes}}},created_at:a.created_at,updated_at:a.created_at}
 assert.equal(previewAsset(job,p,[a]),a)
 for(const role of ['source','render','review','proxy','cover'] as const)assert.equal(previewAsset(job,p,[{...a,role}]),null)
 assert.equal(previewAsset(job,p,[a,a]),null)
 assert.equal(previewAsset(job,p,[a,{...a,sha256:'b'.repeat(64)}]),null)
 assert.equal(previewAsset(job,p,[{...a,bytes:a.bytes+1}]),null)
 assert.equal(previewAsset(job,{...p,range_end_ms:3100},[a]),null)
})
