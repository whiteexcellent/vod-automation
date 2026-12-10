import {test} from 'node:test'
import assert from 'node:assert/strict'
import {blankComposition,blankClip,cloneComposition,readComposition,validComposition,compositionDuration,clipOffset,splitCompositionClip,moveCompositionClip,MAX_COMPOSITION_MS,compositionTimeAt,captureCompositionEdit,compositionSignature,acknowledgeCompositionSave,shouldAutosaveComposition,validCompositionName,compositionCopyName,compositionMetadataIssues} from '../src/composition.ts'

const a='a'.repeat(32), b='b'.repeat(32)
function fixture(){const d=blankComposition();d.clips=[{assetId:a,startMS:200,endMS:1200},{assetId:b,startMS:400,endMS:2400}];return d}

test('legacy single-clip project migrates without mutating stored document',()=>{
 const old={kind:'composition-v1',document:{version:1,clip:{assetId:a,startMS:0,endMS:1000},layers:[],originalVolumePermille:1000,fadeInMS:0,fadeOutMS:0}}
 const d=readComposition(old)
 assert.deepEqual(d.clips,[old.document.clip]);assert(validComposition(d));assert.equal(compositionDuration(d),1000)
 d.clips[0].startMS=500;assert.equal(old.document.clip.startMS,0)
 assert.throws(()=>readComposition({...old,document:{...old.document,clips:[old.document.clip]}}))
 assert.throws(()=>readComposition({...old,document:{...old.document,clip:null}}))
})
test('split and reorder retain total timeline duration and originals',()=>{
 const original=fixture(), d=cloneComposition(original)
 assert.equal(compositionDuration(d),3000);assert.equal(clipOffset(d,1),1000)
 assert(splitCompositionClip(d,1,1400));assert.equal(d.clips.length,3);assert.equal(compositionDuration(d),3000)
 assert.deepEqual(d.clips.slice(1),[{assetId:b,startMS:400,endMS:1400},{assetId:b,startMS:1400,endMS:2400}])
 assert(moveCompositionClip(d,2,-2));assert.equal(d.clips[0].startMS,1400);assert.equal(clipOffset(d,2),2000)
 assert(!splitCompositionClip(d,0,1450));assert(!moveCompositionClip(d,0,-1));assert.equal(original.clips.length,2)
 assert.deepEqual(readComposition({kind:'composition-v1',document:d}),d)
})
test('combined layer time, duration and count caps are enforced',()=>{
 const d=fixture();d.layers=[{kind:'text',startMS:900,endMS:2500,x:10,y:10,text:'Layer',color:'#ffffff',fontSize:24}]
 assert(validComposition(d));d.layers[0].endMS=3001;assert(!validComposition(d));d.layers[0].endMS=3000;assert(validComposition(d))
 d.clips[0].endMS=MAX_COMPOSITION_MS;assert(!validComposition(d))
 const tooMany=fixture();tooMany.clips=Array.from({length:9},()=>blankClip(a));assert(!validComposition(tooMany))
 const bad=fixture();bad.clips[1].assetId='';assert(!validComposition(bad))
 const fades=fixture();fades.fadeInMS=2000;fades.fadeOutMS=1001;assert(!validComposition(fades))
})

test('legacy and array fields cannot coexist even when one is null; unknown engine fields fail closed',()=>{
 const d=fixture()
 for(const extra of [{clip:null},{clip:undefined},{animation:{duration:100}},{clips:null}]){
  assert.throws(()=>readComposition({kind:'composition-v1',document:{...d,...extra}}))
 }
 assert(!validComposition({...d,clips:[{...d.clips[0],transition:'crossfade'}]} as typeof d))
 const layer={kind:'text' as const,startMS:0,endMS:100,x:0,y:0,text:'Title',color:'#ffffff',fontSize:24,animation:'slide'}
 assert(!validComposition({...d,layers:[layer]}))
 assert.deepEqual(readComposition({kind:'composition-v1',document:{...d,canvas:null,soundtrack:null}}),d)
})

test('preview uses half-open trimmed ranges and the assembled timeline, never untrimmed source time',()=>{
 const d=fixture()
 assert.equal(compositionTimeAt(d,0,199),null)
 assert.equal(compositionTimeAt(d,0,200),0)
 assert.equal(compositionTimeAt(d,0,1199),999)
 assert.equal(compositionTimeAt(d,0,1200),null)
 assert.equal(compositionTimeAt(d,1,399),null)
 assert.equal(compositionTimeAt(d,1,400),1000)
 assert.equal(compositionTimeAt(d,1,2399),2999)
 assert.equal(compositionTimeAt(d,1,2400),null)
 assert.equal(compositionTimeAt(d,1,NaN),null)
 assert.equal(compositionTimeAt(d,7,1000),null)
})

test('history captures selection and a detached document, including duplicate sources',()=>{
 const d=fixture()
 const before=captureCompositionEdit(d,1)
 moveCompositionClip(d,1,-1)
 d.clips[0].startMS=500
 assert.equal(before.selected,1)
 assert.equal(before.document.clips[1].assetId,b)
 assert.equal(before.document.clips[1].startMS,400)
 assert.equal(captureCompositionEdit(d,8).selected,1)
 assert.equal(captureCompositionEdit(d,-2).selected,0)
})

test('a save response never makes later name or document edits appear persisted',()=>{
 const submitted=fixture(),latest=cloneComposition(submitted)
 latest.fadeInMS=100
 const ack=acknowledgeCompositionSave('new local name','submitted name','submitted name',submitted)
 assert.equal(ack.name,'new local name')
 assert.equal(ack.saved,compositionSignature('submitted name',submitted))
 assert.notEqual(ack.saved,compositionSignature(ack.name,latest))
 const docOnly=acknowledgeCompositionSave('submitted name','submitted name','submitted name',submitted)
 assert.notEqual(docOnly.saved,compositionSignature(docOnly.name,latest))
 const copied=acknowledgeCompositionSave('submitted name','submitted name','submitted name (copy)',submitted)
 assert.equal(copied.name,'submitted name (copy)')
 assert.equal(copied.saved,compositionSignature(copied.name,submitted))
})

test('autosave only updates a valid dirty project and suspends on conflict, busy or save error',()=>{
 const state={projectID:a,dirty:true,valid:true,available:true,busy:false,conflict:false,failed:false}
 assert(shouldAutosaveComposition(state))
 for(const changed of [{projectID:''},{dirty:false},{valid:false},{available:false},{busy:true},{conflict:true},{failed:true}]){
  assert(!shouldAutosaveComposition({...state,...changed}))
 }
})

test('project and export names have distinct UTF-8 byte limits; copy suffix stays valid',()=>{
 assert(validCompositionName('ş'.repeat(100)))
 assert(!validCompositionName('ş'.repeat(101)))
 assert(!validCompositionName('ş'.repeat(91),180))
 assert(validCompositionName('ş'.repeat(90),180))
 assert(!validCompositionName('  '))
 const name=compositionCopyName('🎬'.repeat(50),' (kopya)')
 assert(validCompositionName(name))
 assert(name.endsWith(' (kopya)'))
 assert(!name.includes('\ufffd'))
})

test('known media preflight finds out-of-source cuts, actual first-canvas layer bounds and repeated decoder area',()=>{
 const d=fixture()
 d.layers=[{kind:'image',assetId:b,startMS:0,endMS:3000,x:250,y:100,width:100,height:60}]
 assert(validComposition(d))
 assert.deepEqual(compositionMetadataIssues(d,{}),[])
 const known={[a]:{width:320,height:180,durationMS:1200},[b]:{width:320,height:180,durationMS:2300}}
 assert.deepEqual(compositionMetadataIssues(d,known),['source-duration','source-canvas'])
 d.canvas={width:640,height:360}
 assert.deepEqual(compositionMetadataIssues(d,known),['source-duration'])
 const repeated=fixture()
 repeated.clips=Array.from({length:5},()=>blankClip(a))
 assert.deepEqual(compositionMetadataIssues(repeated,{[a]:{width:3840,height:2160,durationMS:1000}}),['decoder-area'])
})
