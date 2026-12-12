import {test} from 'node:test'
import assert from 'node:assert/strict'
import {blankMultitrack,clone,validation,readMultitrack,evaluate,valueAt,quantum,splitLayer,trimLayer,moveLayerTo,reorderTrack,renderPayload,fullSourcePins,fullExportPayload,fullExportJobMatches,previewAsset,stable,defaultMappedChat,validMappedChat,missingLayers,upgradeMultitrack,rangeError,viewportLayers,MT_LONG_KIND,MT_FULL_EXPORT} from '../src/multitrack.ts'
import type {MultitrackDocument,MultitrackProject} from '../src/multitrack.ts'
import {mediaIssues,revealLayer,readFullRenderCheckpoint,fetchFullRenderCheckpoint,exactSavedMultitrack,submitFullRender,validChatGraphics,graphicAssets,missingGraphics} from '../src/multitrack.ts'
import type {ChatGraphicsProfile} from '../src/multitrack.ts'
import type {FullExportPayload} from '../src/multitrack.ts'
import type {Asset,Job} from '../src/api.ts'
import {writeProjectDraft,readProjectDrafts,chooseProjectDraft,clearProjectDraft} from '../src/project-recovery.ts'
import type {DraftStorage,ProjectSnapshot,RecoveryScope} from '../src/project-recovery.ts'

// Independent fixture and expectations from Go TestMultitrackValidationAndEvaluation.
const video='1'.repeat(32),other='2'.repeat(32),image='3'.repeat(32),audio='4'.repeat(32)
function fixture():MultitrackDocument{return {
 version:2,canvas:{width:320,height:180},fps:30,durationMS:2000,
 tracks:[
  {id:'main',kind:'video',layers:[{id:'blue',assetId:video,startMS:0,durationMS:2000,sourceStartMS:200,width:320,height:180,gain:.5}]},
  {id:'other',kind:'video',layers:[{id:'red',assetId:other,startMS:500,durationMS:1000,sourceStartMS:200,width:320,height:180,gain:0,fadeInMS:400,fadeOutMS:400,keyframes:{opacity:[{timeMS:0,value:.8},{timeMS:500,value:1}]}}]},
  {id:'pictures',kind:'image',layers:[{id:'logo',assetId:image,startMS:300,durationMS:1400,width:48,height:24,x:50,y:40,scale:1,keyframes:{x:[{timeMS:0,value:50},{timeMS:1000,value:150}],rotation:[{timeMS:0,value:0},{timeMS:500,value:90}],opacity:[{timeMS:0,value:1},{timeMS:1000,value:.5}]}}]},
  {id:'titles',kind:'text',layers:[{id:'title',text:'TEST %{literal}',color:'#FFFFFF',fontSize:18,startMS:700,durationMS:600,width:180,height:36,x:160,y:150,opacity:1}]},
  {id:'sound',kind:'audio',layers:[{id:'tone',assetId:audio,startMS:500,durationMS:1000,sourceStartMS:200,gain:.5,fadeInMS:200,fadeOutMS:200,keyframes:{gain:[{timeMS:0,value:.5},{timeMS:500,value:1}]}}]}
 ]
}}
const near=(a:number,b:number)=>assert.ok(Math.abs(a-b)<1e-9,String(a)+' != '+String(b))
test('Go evaluator parity: half-open intervals, overlay order, defaults, keyframes and audio fades',()=>{
 const d=fixture();assert.equal(validation(d),'')
 const early=evaluate(d,0);assert.equal(early.length,1);assert.equal(early[0].layerId,'blue');assert.equal(early[0].sourceTimeMS,200);assert.equal(early[0].x,160);assert.equal(early[0].y,90);assert.equal(early[0].gain,.5)
 const samples=evaluate(d,750);assert.deepEqual(samples.map(s=>s.layerId),['blue','red','logo','title','tone'])
 near(samples[1].opacity,.9*.625);near(samples[2].x,95);near(samples[2].rotation,81);near(samples[2].opacity,.775);near(samples[4].gain,.75);assert.equal(samples[4].sourceTimeMS,450)
 const end=evaluate(d,1500);assert.deepEqual(end.map(s=>s.layerId),['blue','logo']);assert.equal(end[1].rotation,90);assert.equal(end[1].opacity,.5);assert.equal(end[1].x,150)
 assert.deepEqual(evaluate(d,2000),[]);assert.deepEqual(evaluate(d,NaN),[])
 assert.equal(valueAt(0,[{timeMS:100,value:10}],50),5)
 assert.equal(valueAt(0,[{timeMS:0,value:2},{timeMS:100,value:10}],50),6)
 assert.deepEqual([24,25,30,50,60].map(quantum),[125,40,100,20,50])
})
test('client validation rejects invalid Go contract inputs without changing the source',()=>{
 const changes:((d:MultitrackDocument)=>void)[]=[
  d=>{d.fps=29},d=>{d.durationMS=2001},d=>{d.tracks[0].layers[0].durationMS=1999},
  d=>{d.tracks[1].id=d.tracks[0].id},d=>{d.tracks[1].layers[0].id='blue'},
  d=>{d.tracks[0].layers[0].assetId='https://example.invalid/a'},
  d=>{Object.assign(d.tracks[2].layers[0].keyframes!,{scale:[{timeMS:0,value:1}]})},
  d=>{d.tracks[2].layers[0].keyframes!.x=[{timeMS:500,value:20},{timeMS:300,value:10}]},
  d=>{d.tracks[2].layers[0].gain=0},d=>{d.tracks[4].layers[0].opacity=0},
  d=>{d.tracks[1].layers[0].fadeInMS=800},d=>{d.tracks[2].layers[0].x=NaN},
  d=>{Object.assign(d.tracks[2].layers[0],{width:1920,height:1080,scale:2})},
  d=>{d.tracks[3].layers[0].color='#000000;movie=x'},d=>{d.tracks[0].layers[0].sourceStartMS=Number.MAX_SAFE_INTEGER},
  d=>{Object.assign(d.tracks[0].layers[0],{path:'C:/unsafe'})}
 ]
 for(const change of changes){const d=fixture();change(d);assert.notEqual(validation(d),'',String(change))}
 assert.throws(()=>readMultitrack({kind:'composition-v1',document:fixture()}))
 assert.throws(()=>readMultitrack({kind:'multitrack-v2',document:{...fixture(),tracks:[null]}}))
 assert.equal(validation(blankMultitrack().document),'')
})
test('split keeps static source ranges and rejects fades or invalid cut',()=>{
 const d=fixture(),before=stable(d),next=splitLayer(d,'main','blue',850)
 assert.ok(next);assert.equal(validation(next),'');assert.equal(stable(d),before)
 const [left,right]=next.tracks[0].layers
 assert.equal(left.durationMS,900);assert.equal(right.startMS,900);assert.equal(right.durationMS,1100);assert.equal(right.sourceStartMS,1100);assert.notEqual(left.id,right.id)
 assert.equal(splitLayer(d,'other','red',1000),null);assert.equal(splitLayer(d,'main','blue',0),null)
 assert.equal(evaluate(next,899)[0].sourceTimeMS,1099);assert.equal(evaluate(next,900)[0].sourceTimeMS,1100)
})
test('split and trim preserve the signal at every retained millisecond including interpolated boundaries',()=>{
 const d=fixture(),before=stable(d),l=d.tracks[2].layers[0]
 const split=splitLayer(d,'pictures','logo',947),trim=trimLayer(d,'pictures','logo',547,1351)
 assert.ok(split);assert.ok(trim)
 const [left,right]=split.tracks[2].layers
 assert.equal(right.startMS,900);assert.equal(left.durationMS,600)
 assert.equal(trim.tracks[2].layers[0].startMS,500);assert.equal(trim.tracks[2].layers[0].durationMS,900)
 for(let time=l.startMS;time<l.startMS+l.durationMS;time++){
  const a=evaluate(d,time).find(s=>s.layerId===l.id)!
  const b=evaluate(split,time).find(s=>s.layerId===(time<900?left.id:right.id))!
  for(const k of ['x','y','rotation','opacity'] as const)near(a[k],b[k])
  if(time>=500&&time<1400){
   const c=evaluate(trim,time).find(s=>s.layerId===l.id)!
   for(const k of ['x','y','rotation','opacity'] as const)near(a[k],c[k])
  }
 }
 const videoTrim=trimLayer(d,'main','blue',351,1500)
 assert.equal(videoTrim?.tracks[0].layers[0].sourceStartMS,600)
 assert.equal(trimLayer(d,'other','red',700,1400),null)
 assert.equal(trimLayer(d,'pictures','logo',0,1400),null)
 assert.equal(stable(d),before)
})
test('drag operations snap visual starts, preserve source/curve, reject invalid drops, and reorder overlay priority',()=>{
 const d=fixture(),before=stable(d),moved=moveLayerTo(d,'other','red',749)
 assert.ok(moved);const red=moved.tracks[1].layers[0]
 assert.equal(red.startMS,700);assert.equal(red.sourceStartMS,200);assert.deepEqual(red.keyframes,d.tracks[1].layers[0].keyframes)
 assert.equal(moveLayerTo(d,'other','red',1250),null);assert.equal(moveLayerTo(d,'main','red',0),null);assert.equal(moveLayerTo(d,'other','red',NaN),null)
 const audio=moveLayerTo(d,'sound','tone',749.6);assert.equal(audio?.tracks[4].layers[0].startMS,750)
 const reordered=reorderTrack(d,'other','main');assert.ok(reordered);assert.deepEqual(evaluate(reordered,750).map(s=>s.layerId),['red','blue','logo','title','tone'])
 const cross=moveLayerTo(d,'other','red',749,'main');assert.ok(cross)
 assert.equal(cross.tracks.some(t=>t.id==='other'),false)
 assert.deepEqual(cross.tracks[0].layers.map(l=>l.id),['blue','red'])
 assert.equal(cross.tracks[0].layers[1].startMS,700)
 assert.equal(cross.tracks[0].layers[1].sourceStartMS,200)
 assert.equal(moveLayerTo(d,'other','red',700,'pictures'),null)
 assert.equal(reorderTrack(d,'unknown','main'),null);assert.equal(stable(d),before)
})
function asset(id:string,name:string,bytes=1024):Asset{return {id,name,bytes,sha256:'a'.repeat(64),created_at:'2026-12-10T00:00:00Z'}}
test('whole export requires exact saved V3 revision and every unique source fingerprint, including outside a range',()=>{
 const p=upgradeMultitrack({kind:'multitrack-v2',document:fixture()}),projectId='f'.repeat(32)
 p.document.durationMS=43200000
 p.document.tracks[0].layers.push({...p.document.tracks[0].layers[0],id:'late',startMS:40000000,assetId:'9'.repeat(32)})
 p.document.tracks[0].layers.push({...p.document.tracks[0].layers[0],id:'repeat',startMS:41000000})
 const catalog=[asset('9'.repeat(32),'late.mp4'),asset(audio,'tone.wav'),asset(other,'red.mp4'),asset(video,'blue.mp4'),asset(image,'logo.png'),asset('8'.repeat(32),'unused.mp4')]
 const saved={name:'Movie',document:clone(p)},before=stable(p)
 const payload=fullExportPayload(p,'Movie',projectId,7,saved,catalog)
 assert.ok(payload)
 assert.deepEqual(payload,{document:p.document,name:'Movie',project_id:projectId,project_revision:7,source_pins:[video,other,image,audio,'9'.repeat(32)].map(asset_id=>({asset_id,sha256:'a'.repeat(64),bytes:1024}))})
 assert.deepEqual(fullSourcePins(p.document,[...catalog].reverse()),payload.source_pins)
 assert.deepEqual(missingLayers(p.document,catalog.slice(1),{range_start_ms:0,range_end_ms:2000}),[])
 assert.equal(fullExportPayload(p,'Movie',projectId,7,saved,catalog.slice(1)),null)
 assert.equal(fullExportPayload(p,'Movie',projectId,7,saved,[...catalog,catalog[0]]),null)
 for(const invalid of [{...catalog[0],sha256:'a'.repeat(63)},{...catalog[0],bytes:0},{...catalog[0],bytes:Number.MAX_SAFE_INTEGER+1},{...catalog[0],name:'wrong.png'}])
  assert.equal(fullExportPayload(p,'Movie',projectId,7,saved,[invalid,...catalog.slice(1)]),null)
 for(const rev of [0,-1,1.5,Number.MAX_SAFE_INTEGER+1])assert.equal(fullExportPayload(p,'Movie',projectId,rev,saved,catalog),null)
 assert.equal(fullExportPayload(p,'Movie','',7,saved,catalog),null)
 assert.equal(fullExportPayload(p,'Movie',projectId,7,null,catalog),null)
 assert.equal(fullExportPayload(p,'Changed',projectId,7,saved,catalog),null)
 const edited=clone(p);edited.document.tracks.reverse()
 assert.equal(fullExportPayload(edited,'Movie',projectId,7,saved,catalog),null)
 assert.equal(fullExportPayload({kind:'multitrack-v2',document:fixture()},'Movie',projectId,7,saved,catalog),null)
 assert.equal(stable(p),before)
})
test('whole export preserves mapped chat, allows no-source text projects and matches only the exact job payload',()=>{
 const p=upgradeMultitrack(blankMultitrack()),id='7'.repeat(32)
 p.chat=defaultMappedChat(p.document,'channel','2026-12-10T10:00:00Z',0,1000)
 const saved={name:'Chat',document:clone(p)},payload=fullExportPayload(p,'Chat',id,1,saved,[])
 assert.ok(payload);assert.deepEqual(payload.source_pins,[]);assert.deepEqual(payload.chat,p.chat)
 assert.equal(Object.hasOwn(payload,'range_start_ms'),false);assert.equal(Object.hasOwn(payload,'range_end_ms'),false)
 const job:Job={id,kind:MT_FULL_EXPORT,state:'running',priority:0,progress:50,attempts:1,cancel_requested:false,payload:clone(payload),created_at:'2026-12-10T00:00:00Z',updated_at:'2026-12-10T00:00:00Z'}
 assert.ok(fullExportJobMatches(job,payload))
 assert.equal(fullExportJobMatches({...job,kind:'multitrack_export'},payload),false)
 assert.equal(fullExportJobMatches({...job,id:'bad'},payload),false)
 assert.equal(fullExportJobMatches({...job,payload:{...payload,project_revision:2}},payload),false)
 assert.equal(fullExportJobMatches({...job,payload:{...payload,range_start_ms:0}},payload),false)
 assert.equal(fullExportJobMatches({...job,payload:{...payload,chat:undefined}},payload),false)
 const withoutChat=clone(p);delete withoutChat.chat
 assert.equal(fullExportPayload(withoutChat,'Chat',id,1,saved,[]),null)
})
test('V3 split and trim preserve complete fade ramps, source time and keyed signals; partial ramps remain rejected',()=>{
 const d=fixture();d.version=3
 const split=splitLayer(d,'other','red',1000),trim=trimLayer(d,'other','red',900,1100)
 const leftTrim=trimLayer(d,'other','red',500,1100),rightTrim=trimLayer(d,'other','red',900,1500)
 const splitAudio=splitLayer(d,'sound','tone',900)
 assert.ok(split);assert.ok(trim);assert.ok(leftTrim);assert.ok(rightTrim);assert.ok(splitAudio)
 const [left,right]=split.tracks[1].layers
 assert.equal(left.fadeInMS,400);assert.equal(left.fadeOutMS,0);assert.equal(right.fadeInMS,0);assert.equal(right.fadeOutMS,400)
 const at=(doc:MultitrackDocument,time:number,layerId:string)=>evaluate(doc,time).find(s=>s.layerId===layerId)!
 for(let time=500;time<1500;time++){
  const orig=at(d,time,'red'),next=at(split,time,time<1000?left.id:right.id)
  near(orig.opacity,next.opacity);near(orig.gain,next.gain);assert.equal(orig.sourceTimeMS,next.sourceTimeMS)
  if(time>=900&&time<1100)near(orig.opacity,at(trim,time,'red').opacity)
  if(time<1100)near(orig.opacity,at(leftTrim,time,'red').opacity)
  if(time>=900)near(orig.opacity,at(rightTrim,time,'red').opacity)
  const audioOrig=at(d,time,'tone'),audioNext=at(splitAudio,time,time<900?'tone':splitAudio.tracks[4].layers[1].id)
  near(audioOrig.gain,audioNext.gain);assert.equal(audioOrig.sourceTimeMS,audioNext.sourceTimeMS)
 }
 for(const time of [600,800,1200,1400])assert.equal(splitLayer(d,'other','red',time),null)
 assert.equal(trimLayer(d,'other','red',800,1500),null)
 assert.equal(trimLayer(d,'other','red',500,1200),null)
})
test('real preview requires exact payload, successful kind, bounded registered asset and verified catalog match',()=>{
 const p:MultitrackProject={kind:'multitrack-v2',document:fixture()},payload=renderPayload(p,'Movie')
 const a=asset('5'.repeat(32),'Preview.mp4')
 const job:Job={id:a.id,kind:'multitrack_preview',state:'succeeded',priority:0,progress:100,attempts:1,cancel_requested:false,payload:clone(payload),result:{asset:a,preview:true,quality:{version:2,reencoded:true,expectedDurationMS:2000,output:{sizeBytes:a.bytes}}},created_at:a.created_at,updated_at:a.created_at}
 assert.deepEqual(previewAsset(job,payload,[a]),a)
 const changed=clone(payload);changed.document.tracks.reverse()
 assert.equal(previewAsset(job,changed,[a]),null)
 assert.equal(previewAsset(job,{...payload,name:'Different'},[a]),null)
 for(const edited of [{...job,state:'running' as const},{...job,kind:'multitrack_export'},{...job,cancel_requested:true},{...job,result:{...job.result as object,preview:false}}])assert.equal(previewAsset(edited,payload,[a]),null)
 assert.equal(previewAsset(job,payload,[{...a,sha256:'b'.repeat(64)}]),null)
 assert.equal(previewAsset(job,payload,[]),null)
 assert.deepEqual(missingLayers(p.document,[asset(video,'a.mp4'),asset(other,'b.mkv'),asset(image,'x.webp'),asset(audio,'c.mp3')]),['logo'])
})
test('mapped chat validates unit speed interval, canvas, timestamp, filters and flags',()=>{
 const d=fixture(),chat=defaultMappedChat(d,'channel','2026-12-10T10:00:00Z',500,1000)
 assert.equal(chat.mapping.archive_end,'2026-12-10T10:00:01.000Z');assert.ok(validMappedChat(chat,d))
 assert.ok(validMappedChat({...chat,template:{...chat.template,hide_badges:true,hide_emotes:false}},d))
 assert.equal(validMappedChat({...chat,mapping:{...chat.mapping,timeline_start_ms:1500}},d),false)
 assert.equal(validMappedChat({...chat,template:{...chat.template,canvas_width:640}},d),false)
 assert.equal(validMappedChat({...chat,filter:{username:'x'.repeat(129)}},d),false)
 assert.throws(()=>defaultMappedChat(d,'channel','2026-12-10T10:00:00',0,1000))
})
class Memory implements DraftStorage {
 data=new Map<string,string>()
 get length(){return this.data.size}
 key(i:number){return [...this.data.keys()][i]??null}
 getItem(k:string){return this.data.get(k)??null}
 setItem(k:string,v:string){this.data.set(k,v)}
 removeItem(k:string){this.data.delete(k)}
}
test('multitrack local recovery is exact, isolated and copy-only after revision change',()=>{
 const storage=new Memory(),scope:RecoveryScope<'multitrack-v2'>={dataId:'installation',projectId:'p',kind:'multitrack-v2'}
 const base:ProjectSnapshot<'multitrack-v2'>={name:'Movie',document:{kind:'multitrack-v2',document:fixture()}}
 const changed=clone(base);changed.document.document.tracks.reverse();changed.document.chat=defaultMappedChat(changed.document.document,'channel','2026-12-10T10:00:00Z',0,1000)
 const result=writeProjectDraft(storage,scope,1,changed,base)
 assert.equal(result.status,'ok');if(result.status!=='ok')return
 assert.deepEqual(chooseProjectDraft(result.draft,scope,1,base,'restore',storage),changed)
 assert.equal(chooseProjectDraft(result.draft,scope,2,base,'restore',storage),null)
 assert.deepEqual(chooseProjectDraft(result.draft,scope,2,base,'copy',storage),changed)
 assert.equal(chooseProjectDraft(result.draft,{...scope,dataId:'different'},1,base,'restore',storage),null)
 const other=clone(changed);other.name='Later'
 const saved=writeProjectDraft(storage,scope,1,other,base,result.draft);assert.equal(saved.status,'ok')
 assert.equal(clearProjectDraft(storage,result.draft).status,'conflict')
 const r=readProjectDrafts(storage,scope,1,base);assert.equal(r.status,'ok');if(r.status==='ok')assert.deepEqual(r.candidates[0].draft.snapshot,other)
})

test('V3 upgrade is explicit and detached; long documents permit bounded sequential layers, not excess simultaneous layers',()=>{
 const original:MultitrackProject={kind:'multitrack-v2',document:fixture()},before=stable(original)
 const upgraded=upgradeMultitrack(original)
 assert.equal(upgraded.kind,MT_LONG_KIND);assert.equal(upgraded.document.version,3);assert.equal(stable(original),before)
 assert.throws(()=>readMultitrack({...upgraded,kind:'multitrack-v2'}))
 assert.throws(()=>readMultitrack({...original,kind:MT_LONG_KIND}))
 assert.throws(()=>upgradeMultitrack(upgraded))
 const d=upgraded.document
 d.durationMS=43200000
 d.tracks=Array.from({length:16},(_,track)=>({id:'track'+track,kind:'video',layers:Array.from({length:16},(_,i)=>({id:'clip'+track+'_'+i,assetId:video,startMS:(track*16+i)*100000,durationMS:100000,width:320,height:180}))}))
 assert.equal(validation(d),'')
 assert.equal(readMultitrack(upgraded).document.tracks.length,16)
 assert.equal(validation({...d,version:2}),'duration / frame alignment')
 const excess=clone(d);excess.tracks[0].layers.push({...excess.tracks[0].layers[0],id:'extra',startMS:43000000})
 assert.notEqual(validation(excess),'')
 const simultaneous=clone(d);for(let i=0;i<7;i++)simultaneous.tracks[i].layers[0].startMS=0
 assert.equal(validation(simultaneous),'active layer, input or surface budget')
 assert.equal(rangeError(d,{range_start_ms:100000,range_end_ms:200000}),'')
 assert.equal(rangeError(d,{range_start_ms:99900,range_end_ms:100100}),'')
 assert.equal(rangeError(d,{range_start_ms:0,range_end_ms:600000}),'')
 assert.equal(rangeError(d,{range_start_ms:0,range_end_ms:600100}),'range duration limit')
 assert.equal(rangeError(d,{range_start_ms:1,range_end_ms:100000}),'range / frame alignment')
 const rapid=clone(d);rapid.tracks=[{id:'rapid',kind:'video',layers:Array.from({length:7},(_,i)=>({id:'rapid'+i,assetId:video,startMS:i*100,durationMS:100,width:320,height:180}))}]
 assert.equal(validation(rapid),'')
 assert.equal(rangeError(rapid,{range_start_ms:0,range_end_ms:700}),'range graph budget; select a smaller range')
 assert.equal(rangeError(rapid,{range_start_ms:100,range_end_ms:700}),'')
 assert.equal(rangeError(rapid,{range_start_ms:100000,range_end_ms:130000},true),'')
 assert.equal(rangeError(rapid,{range_start_ms:100000,range_end_ms:130100},true),'range duration limit')
 const page=viewportLayers(rapid.tracks[0],0,700,0),next=viewportLayers(rapid.tracks[0],0,700,1)
 assert.equal(page.layers.length,4);assert.equal(next.layers.length,3);assert.equal(page.total,7)
 assert.deepEqual(viewportLayers(rapid.tracks[0],100,200,99).layers.map(x=>x.id),['rapid1'])
 assert.equal(viewportLayers(rapid.tracks[0],700,800,0).layers.length,0)
 assert.equal(stable(original),before)
})

test('V3 preview and recovery require the exact range, document version, data identity and catalog bytes',()=>{
 const original:MultitrackProject={kind:'multitrack-v2',document:fixture()}
 const p=upgradeMultitrack(original),a=asset('5'.repeat(32),'Range preview.mp4')
 p.document.durationMS=43200000
 const payload=renderPayload(p,'Long',{range_start_ms:100000,range_end_ms:110000})
 const job:Job={id:a.id,kind:'multitrack_preview',state:'succeeded',priority:0,progress:100,attempts:1,cancel_requested:false,payload:clone(payload),result:{asset:a,preview:true,range_start_ms:100000,range_end_ms:110000,quality:{version:3,reencoded:true,expectedDurationMS:10000,output:{sizeBytes:a.bytes}}},created_at:a.created_at,updated_at:a.created_at}
 assert.deepEqual(previewAsset(job,payload,[a]),a)
 const r=job.result as Record<string,unknown>,quality=r.quality as Record<string,unknown>
 assert.equal(previewAsset({...job,result:{...r,range_start_ms:0}},payload,[a]),null)
 assert.equal(previewAsset({...job,result:{...r,quality:{...quality,version:2}}},payload,[a]),null)
 assert.equal(previewAsset({...job,result:{...r,quality:{...quality,expectedDurationMS:43200000}}},payload,[a]),null)
 assert.equal(previewAsset(job,{...payload,range_end_ms:110100},[a]),null)
 assert.equal(previewAsset(job,payload,[{...a,bytes:a.bytes+1}]),null)
 const storage=new Memory(),scope:RecoveryScope<'multitrack-v3'>={dataId:'installation',projectId:'long',kind:'multitrack-v3'}
 const base:ProjectSnapshot<'multitrack-v3'>={name:'Long',document:p},changed=clone(base)
 changed.document.document.tracks[0].layers[0].startMS=100000
 const saved=writeProjectDraft(storage,scope,1,changed,base)
 assert.equal(saved.status,'ok');if(saved.status!=='ok')return
 assert.deepEqual(chooseProjectDraft(saved.draft,scope,1,base,'restore',storage),changed)
 assert.equal(chooseProjectDraft(saved.draft,{...scope,dataId:'different'},1,base,'restore',storage),null)
 assert.equal(writeProjectDraft(storage,{...scope,kind:'multitrack-v2'},1,changed,base).status,'invalid')
 const v2=readProjectDrafts(storage,{...scope,kind:'multitrack-v2'},1,{name:'Long',document:original})
 assert.equal(v2.status,'ok');if(v2.status==='ok')assert.equal(v2.candidates.length,0)
 assert.deepEqual(missingLayers(p.document,[],{range_start_ms:100000,range_end_ms:110000}),[])
})

test('V3 animated scale follows the curve and uses the largest base/key surface; V2 remains static',()=>{
 const d=fixture(),l=d.tracks[2].layers[0]
 l.scale=.5;l.keyframes!.scale=[{timeMS:200,value:1},{timeMS:1000,value:2}]
 assert.equal(validation(d),'unsupported keyframes')
 d.version=3;assert.equal(validation(d),'')
 const at=(doc:MultitrackDocument,time:number,id='logo')=>evaluate(doc,time).find(s=>s.layerId===id)!.scale
 near(at(d,400),.75);near(at(d,900),1.5);near(at(d,1400),2)
 const split=splitLayer(d,'pictures','logo',900),trim=trimLayer(d,'pictures','logo',500,1300)
 assert.ok(split);assert.ok(trim)
 const [left,right]=split.tracks[2].layers
 for(let t=300;t<1700;t++){
  near(at(d,t),at(split,t,t<900?left.id:right.id))
  if(t>=500&&t<1300)near(at(d,t),at(trim,t))
 }
 const invalid=clone(d)
 invalid.tracks[2].layers[0].keyframes!.scale=[{timeMS:200,value:2.1}]
 assert.notEqual(validation(invalid),'')
 const oversized=clone(d)
 Object.assign(oversized.tracks[2].layers[0],{width:1920,height:1080,scale:.25,keyframes:{rotation:[{timeMS:0,value:45}],scale:[{timeMS:1000,value:2}]}})
 assert.equal(validation(oversized),'transformed area')
 const audioInvalid=clone(d);audioInvalid.tracks[4].layers[0].keyframes!.scale=[{timeMS:100,value:1}]
 assert.equal(validation(audioInvalid),'audio visual properties')
})

test('media issues distinguish missing, duplicate, incompatible and invalid fingerprint; reveal locates paged offscreen clips',()=>{
 const d=fixture();d.version=3;d.durationMS=43200000
 const v=asset(video,'video.mp4'),im=asset(image,'image.png'),au=asset(audio,'audio.mp3')
 const catalog=[v,v,{...im,name:'invalid.mp4'},{...au,sha256:'bad'}]
 assert.deepEqual(mediaIssues(d,catalog,undefined,true).map(x=>[x.layerId,x.reason]),[['blue','ambiguous'],['red','missing'],['logo','incompatible'],['tone','fingerprint']])
 assert.deepEqual(mediaIssues(d,catalog,{range_start_ms:2000,range_end_ms:3000},true),[])
 assert.deepEqual(missingLayers(d,catalog),['blue','red','logo'])
 d.tracks=[{id:'long',kind:'video',layers:Array.from({length:7},(_,i)=>({id:'clip'+i,assetId:video,startMS:1000000+i*100,durationMS:100,width:320,height:180}))}]
 const location=revealLayer(d,'clip6',30000)!
 assert.deepEqual(location,{trackId:'long',startMS:1000600,page:0,playheadMS:1000600})
 d.tracks[0].layers.forEach(l=>l.startMS=1000000)
 const paged=revealLayer(d,'clip6',30000)!
 assert.equal(paged.page,1)
 assert.ok(viewportLayers(d.tracks[0],paged.startMS,paged.startMS+30000,paged.page).layers.some(l=>l.id==='clip6'))
 assert.equal(revealLayer(d,'not-found',30000),null)
})

test('checkpoint validates exact job, duration, bounded contiguous receipt summary and final proof; identity is fenced',async()=>{
 const p=upgradeMultitrack({kind:'multitrack-v2',document:fixture()}),saved={name:'Long',document:p}
 const projectId='a'.repeat(32),jobId='b'.repeat(32),plan='c'.repeat(64)
 const j:Job={id:jobId,kind:MT_FULL_EXPORT,state:'running',priority:0,progress:50,attempts:1,cancel_requested:false,payload:{...renderPayload(p,'Long'),project_id:projectId,project_revision:2,source_pins:[]},created_at:'',updated_at:''}
 const cp={job_id:jobId,state:'running',initialized:true,plan_sha256:plan,completed_sections:1,section_count:2,through_ms:1000,duration_ms:2000,staged_bytes:512,final_proof:false}
 assert.deepEqual(readFullRenderCheckpoint(cp,j),cp)
 assert.ok(readFullRenderCheckpoint({job_id:jobId,state:'queued',initialized:false},j))
 for(const changed of [{job_id:projectId},{duration_ms:1999},{completed_sections:0},{through_ms:2000},{through_ms:0},{staged_bytes:0},{section_count:4097},{final_proof:true},{plan_sha256:'bad'},{state:'unknown'},{filename:'private'},{staged_bytes:2**30+1}])assert.equal(readFullRenderCheckpoint({...cp,...changed},j),null)
 const complete={...cp,completed_sections:2,through_ms:2000,final_proof:true}
 assert.ok(readFullRenderCheckpoint(complete,j))
 assert.equal(readFullRenderCheckpoint(complete,{...j,result:{full_render:{plan_sha256:'d'.repeat(64),section_count:2}}}),null)
 const calls:{url:string;init?:RequestInit}[]=[]
 const fake=async (input:RequestInfo|URL,init?:RequestInit)=>{calls.push({url:String(input),init});return new Response(JSON.stringify(cp))}
 assert.deepEqual(await fetchFullRenderCheckpoint(j,'instance','data',new AbortController().signal,fake),cp)
 assert.equal(calls[0].url,'/api/v1/jobs/'+jobId+'/render-checkpoint')
 assert.deepEqual(calls[0].init?.headers,{'X-VOD-Instance-ID':'instance','X-VOD-Data-ID':'data'})
 assert.equal(calls[0].init?.cache,'no-store')
 assert.equal(exactSavedMultitrack({id:projectId,revision:2,...saved},projectId,2,saved),true)
 assert.equal(exactSavedMultitrack({id:projectId,revision:3,...saved},projectId,2,saved),false)
 assert.equal(exactSavedMultitrack({id:projectId,revision:2,...saved,name:'Different'},projectId,2,saved),false)
 const payload=j.payload as FullExportPayload
 const submit=async (input:RequestInfo|URL,init?:RequestInit)=>{calls.push({url:String(input),init});return new Response(JSON.stringify(j))}
 assert.deepEqual(await submitFullRender(payload,'instance','data',submit),j)
 assert.equal(calls[1].url,'/api/v1/jobs')
 assert.deepEqual(calls[1].init?.headers,{'Content-Type':'application/json','X-VOD-Instance-ID':'instance','X-VOD-Data-ID':'data'})
 assert.equal(calls[1].init?.method,'POST')
 assert.deepEqual(JSON.parse(String(calls[1].init?.body)),{kind:MT_FULL_EXPORT,idempotency_key:'full-render-request',payload})
 await assert.rejects(submitFullRender({...payload,project_revision:3},'instance','data',submit),/response does not match/)
})

test('graphics mappings match exact metadata IDs and SHA, enforce rails and V3, and pin deduplicated local assets',()=>{
 const p=upgradeMultitrack({kind:'multitrack-v2',document:fixture()})
 p.chat=defaultMappedChat(p.document,'channel','2026-12-10T12:00:00Z',0,1000)
 p.chat.template.width=300;p.chat.template.x=0
 const a=asset(image,'logo.png'),extra=asset('e'.repeat(32),'badge.jpg')
 const graphics:ChatGraphicsProfile={version:1,mappings:[{kind:'emote',metadata_id:'Exact_1',asset_id:a.id,sha256:a.sha256,width_px:12,height_px:12},{kind:'badge',metadata_id:'Exact_1',asset_id:extra.id,sha256:extra.sha256,width_px:8,height_px:8}]}
 p.chat.graphics=graphics
 assert.equal(validMappedChat(p.chat,p.document),true)
 assert.equal(validMappedChat(p.chat,{...p.document,version:2}),false)
 assert.equal(validChatGraphics(graphics,{width:174,font_size:8}),true)
 assert.equal(validChatGraphics(graphics,{width:173,font_size:8}),false)
 for(const changed of [{metadata_id:'../invalid'},{asset_id:'url'},{sha256:'bad'},{width_px:49},{height_px:7},{path:'private'}])assert.equal(validChatGraphics({...graphics,mappings:[{...graphics.mappings[0],...changed}]},p.chat.template),false)
 assert.equal(validChatGraphics({...graphics,mappings:[graphics.mappings[0],graphics.mappings[0]]},p.chat.template),false)
 assert.deepEqual(readMultitrack(p).chat?.graphics,graphics)
 const catalog=[asset(video,'v.mp4'),asset(other,'o.mp4'),a,asset(audio,'a.mp3'),extra]
 assert.equal(graphicAssets([...catalog,a]).some(x=>x.id===a.id),false)
 assert.deepEqual(missingGraphics(graphics,catalog),[])
 assert.deepEqual(missingGraphics(graphics,catalog.map(x=>x.id===a.id?{...x,sha256:'b'.repeat(64)}:x)).map(x=>x.asset_id),[a.id])
 const saved={name:'Graphic',document:clone(p)}
 const payload=fullExportPayload(p,'Graphic','f'.repeat(32),1,saved,catalog)
 assert.ok(payload);assert.equal(payload.source_pins.length,5);assert.equal(payload.source_pins.filter(x=>x.asset_id===a.id).length,1)
 assert.deepEqual(payload.chat?.graphics,graphics)
 assert.equal(fullExportPayload(p,'Graphic','f'.repeat(32),1,saved,catalog.filter(x=>x.id!==extra.id)),null)
 assert.equal(fullExportPayload(p,'Graphic','f'.repeat(32),1,saved,catalog.map(x=>x.id===extra.id?{...x,bytes:2*1024**2+1}:x)),null)
})
