<script lang="ts">
 import {untrack} from 'svelte'
 import {api} from './api'
 import {adminFetch,adminSession} from './admin-session.ts'
 import type {Asset,Health,Job,Project} from './api'
 import {newID,validProjectName,timelineCopyName} from './timeline'
 import {MT_KIND,MT_LONG_KIND,MT_V3_CAPABILITY,MT_FULL_EXPORT,MT_FULL_CHAT,MT_CHAT_GRAPHICS,MT_GRAPHIC_LIMIT,MT_FPS,MT_KINDS,MT_KEYS,blankMultitrack,readMultitrack,isMultitrack,clone,projectValidation,stable,newLayer,mediaIssues,evaluate,baseValue,valueAt,keyBounds,quantum,snap,splitLayer,trimLayer,moveLayerTo,reorderTrack,renderPayload,fullExportPayload,fullExportJobMatches,previewAsset,validMappedChat,defaultMappedChat,upgradeMultitrack,mtLimits,rangeError,rangeLayers,viewportLayers,revealLayer,fetchFullRenderCheckpoint,exactSavedMultitrack,submitFullRender,validChatGraphics,graphicAssets,missingGraphics} from './multitrack'
 import type {MultitrackProject,MultitrackKind,MultitrackDocument,TrackKind,Track,Layer,KeyProperty,RenderPayload,RenderRange,FullExportPayload,FullRenderCheckpoint,ChatGraphicMapping,ChatGraphicsProfile} from './multitrack'
 import {eligibleMediaAssets,layerSelection,respectsLayerLocks,selectionDelta,translateSelection,duplicateSelection,removeSelection,rebindLayer} from './multitrack'
 import {MT_PORTABLE_BYTES,portableMultitrack,importPortableMultitrack} from './multitrack'
 import {previewWindow,previewTimelinePosition,previewSeekPosition} from './multitrack'
 import {browserProjectDraftStorage,readProjectDrafts,writeProjectDraft,clearProjectDraft,chooseProjectDraft,PROJECT_DRAFT_PREFIX,projectSnapshotsEqual} from './project-recovery'
 import type {ProjectDraft,ProjectSnapshot,RecoveryScope,RecoveryCandidate} from './project-recovery'
 let {lang,active,online,demo,health,assets,projects,jobs,onQueued,onSaved}:{
  lang:'tr'|'en';active:boolean;online:boolean;demo:boolean;health:Health|null;assets:Asset[];projects:Project[];jobs:Job[];onQueued:(job:Job)=>void;onSaved:(project:Project)=>void
 }=$props()
 const t=(en:string,tr:string)=>lang==='tr'?tr:en
 let admin=$state(adminSession.view())
 $effect(()=>adminSession.subscribe(v=>admin=v))
 const mediaReady=$derived(admin.mode==='legacy'||admin.mode==='authenticated'&&admin.mediaReady)
 type Snapshot=ProjectSnapshot<MultitrackKind>
 type Draft=ProjectDraft<MultitrackKind>
 type Candidate=RecoveryCandidate<MultitrackKind>
 type RenderKind='multitrack_export'|'multitrack_preview'
 type PreviewRequest={id:string;dataId:string;payload:RenderPayload;sources:string;initial:Job}
 type FullRequest={id:string;dataId:string;payload:FullExportPayload;initial:Job}
 const initial=blankMultitrack()
 let project=$state.raw<MultitrackProject>(initial),name=$state('Multitrack')
 let selected=$state(initial.document.tracks[0].layers[0].id),playhead=$state(0),addKind=$state<TrackKind>('video'),addAsset=$state('')
 let selection=$state.raw<string[]>([initial.document.tracks[0].layers[0].id]),locked=$state.raw<string[]>([]),multiSelect=$state(false),snapEdges=$state(false)
 let moveTarget=$state('')
 let past=$state.raw<Snapshot[]>([]),future=$state.raw<Snapshot[]>([])
 let projectId=$state(''),projectDataId=$state(''),revision=$state(0)
 let saved=$state.raw<Snapshot|null>({name:'Multitrack',document:initial}),ownedDraft:Draft|undefined
 let candidates=$state.raw<Candidate[]>([]),recoveryHold=$state(false),recoveryWarning=$state('')
 let busy=$state(false),conflict=$state(false),saveFailed=$state(false),note=$state('')
 let lastPreview=$state.raw<PreviewRequest|null>(null)
 let previewVideo=$state<HTMLVideoElement>()
 let previewMetadata=$state.raw<{element:HTMLVideoElement;duration:number}|null>(null),followPreview=$state(false)
 let lastFull=$state.raw<FullRequest|null>(null)
 let checkpoint=$state.raw<FullRenderCheckpoint|null>(null),checkpointError=$state(''),checkpointRefresh=$state(0),checkpointLoading=$state(false)
 let pendingKeys=new Map<string,{key:string;sources:string}>()
 let chatChannel=$state(''),chatStart=$state(''),chatOffset=$state(0),chatDuration=$state(1000),chatUsername=$state(''),chatText=$state('')
 let graphicKind=$state<'badge'|'emote'>('emote'),graphicMetadata=$state(''),graphicAssetId=$state(''),graphicWidth=$state(16),graphicHeight=$state(16)
 let kprop=$state<KeyProperty>('x')
 let rangeStart=$state(0),rangeEnd=$state(5000)
 let viewStart=$state(0),viewSpan=$state(30000),rowPages=$state<Record<string,number>>({})
 let drag:({kind:'track';id:string}|{kind:'clip';trackId:string;layerId:string;grabMS:number})&{snapshot:MultitrackProject}|null=null
 const d=$derived(project.document)
 const long=$derived(project.kind===MT_LONG_KIND)
 const limits=$derived(mtLimits(d.version))
 const viewLength=$derived(long?Math.min(d.durationMS,viewSpan):d.durationMS)
 const viewFrom=$derived(long?Math.max(0,Math.min(d.durationMS-viewLength,viewStart)):0)
 const viewTo=$derived(viewFrom+viewLength)
 const range=$derived<RenderRange|undefined>(long?{range_start_ms:rangeStart,range_end_ms:rangeEnd}:undefined)
 const dataId=$derived(health?.data_id??'')
 const instanceId=$derived(health?.instance_id??'')
 const identityChanged=$derived(!!projectId&&!!dataId&&projectDataId!==dataId)
 const can=(kind:string)=>active&&online&&!demo&&!!dataId&&!identityChanged&&health?.capabilities[kind]?.available===true
 const editDisabled=$derived(demo||busy||identityChanged)
 const snapshot=$derived({name:name.trim(),document:project} satisfies Snapshot)
 const dirty=$derived(saved?stable(snapshot)!==stable(saved):true)
 const invalid=$derived(projectValidation(project))
 const nameOK=$derived(validProjectName(name,180)&&!/[\\/\u0000-\u001f\u007f]/u.test(name))
 const issues=$derived(mediaIssues(d,assets,undefined,true))
 const graphicsIssues=$derived(missingGraphics(project.chat?.graphics,assets))
 const availableGraphics=$derived(graphicAssets(assets))
 const selectedGraphic=$derived(availableGraphics.find(a=>a.id===graphicAssetId))
 const rangeMissing=$derived(mediaIssues(d,assets,range,true).map(issue=>issue.layerId))
 const addAssets=$derived(eligibleMediaAssets(assets,addKind))
 const selectedTrack=$derived(d.tracks.find(tr=>tr.layers.some(l=>l.id===selected)))
 const selectedLayer=$derived(selectedTrack?.layers.find(l=>l.id===selected))
 const selectionLocked=$derived(selection.some(id=>locked.includes(id)))
 const layerEditDisabled=$derived(editDisabled||selectionLocked||selection.length!==1)
 const groupEditDisabled=$derived(editDisabled||!selection.length||selectionLocked)
 const selectionStart=$derived(Math.min(...d.tracks.flatMap(tr=>tr.layers.filter(l=>selection.includes(l.id)).map(l=>l.startMS))))
 const selectionGrid=$derived(d.tracks.some(tr=>tr.kind!=='audio'&&tr.layers.some(l=>selection.includes(l.id)))?quantum(d.fps):1)
 const sourceChoices=$derived(selectedTrack?eligibleMediaAssets(assets,selectedTrack.kind):[])
 const compatibleTarget=$derived(d.tracks.find(tr=>tr.id===moveTarget&&tr.id!==selectedTrack?.id&&tr.kind===selectedTrack?.kind))
 const properties=$derived(MT_KEYS.filter(k=>(long||k!=='scale')&&(selectedTrack?.kind==='audio'?k==='gain':selectedTrack?.kind==='video'||k!=='gain')))
 const selectedKeys=$derived(selectedLayer?.keyframes?.[kprop]??[])
 const samples=$derived(evaluate(d,Math.min(d.durationMS-1,Math.max(0,playhead))))
 const payload=$derived(renderPayload(project,name,range))
 function sourceProof(doc:MultitrackDocument,r?:RenderRange){
  const refs=rangeLayers(doc,r).flatMap(({layer:l})=>l.assetId?[assets.find(a=>a.id===l.assetId)??null]:[])
  for(const mapping of project.chat?.graphics?.mappings??[])refs.push(availableGraphics.find(a=>a.id===mapping.asset_id&&a.sha256===mapping.sha256)??null)
  return stable(refs.map(a=>a?{id:a.id,sha256:a.sha256,bytes:a.bytes,role:a.role}:null))
 }
 const currentProof=$derived(sourceProof(d,range))
 const previewJob=$derived(lastPreview&&(jobs.find(j=>j.id===lastPreview?.id)??lastPreview.initial))
 const previewMatch=$derived(!!lastPreview&&!rangeMissing.length&&!graphicsIssues.length&&lastPreview.dataId===dataId&&lastPreview.sources===currentProof&&stable(lastPreview.payload)===stable(payload))
 const rendered=$derived(previewMatch?previewAsset(previewJob??undefined,payload,assets):null)
 const playbackWindow=$derived(rendered&&lastPreview?previewWindow(lastPreview.payload):null)
 const seekTime=$derived(playbackWindow&&previewVideo&&previewMetadata?.element===previewVideo?previewSeekPosition(playbackWindow,playhead,previewMetadata.duration):null)
 function currentPreview(video:HTMLVideoElement){return mediaReady&&active&&online&&!demo&&previewMatch&&!!rendered&&!!playbackWindow&&video===previewVideo}
 function releasePreview(video:HTMLVideoElement){return {destroy(){video.pause();video.removeAttribute('src');video.load()}}}
 $effect(()=>{admin.generation;untrack(()=>{previewVideo?.pause();previewMetadata=null;followPreview=false;lastPreview=null})})
 function readPreviewMetadata(video:HTMLVideoElement){if(currentPreview(video))previewMetadata={element:video,duration:video.duration}}
 function followPreviewTime(video:HTMLVideoElement){if(!followPreview||!currentPreview(video)||!playbackWindow)return;const ms=previewTimelinePosition(playbackWindow,video.currentTime);if(ms!==null&&ms!==playhead)scrub(ms)}
 function seekPreview(){
  const video=previewVideo
  if(!video||!currentPreview(video)||seekTime===null)return
  try{video.currentTime=seekTime}catch{note=t('The rendered preview could not seek to this position.','Render önizlemesi bu konuma gidemedi.')}
 }
 function previewError(video:HTMLVideoElement){if(currentPreview(video)){previewMetadata=null;note=t('Rendered media could not be played.','Render edilen medya oynatılamadı.')}}
 function renderError(kind:RenderKind){
  if(!range)return kind==='multitrack_preview'&&d.durationMS>30000?'preview duration limit':''
  return rangeError(d,range,kind==='multitrack_preview')||(project.chat&&(range.range_start_ms%10!==0||range.range_end_ms%10!==0)?'chat range must align to 10 ms':'')
 }
 const graphicsReady=$derived(!project.chat?.graphics||long&&can(MT_CHAT_GRAPHICS)&&!graphicsIssues.length)
 const canRender=(kind:RenderKind)=>can(kind)&&(!long||can(MT_V3_CAPABILITY))&&!busy&&!invalid&&nameOK&&!rangeMissing.length&&(!project.chat||can('multitrack_chat'))&&graphicsReady&&!renderError(kind)
 const canSave=$derived(can('projects')&&(!long||can(MT_V3_CAPABILITY)))
 const fullPayload=$derived(fullExportPayload(project,name,projectId,revision,saved,assets))
 const knownProject=$derived(projects.find(p=>p.id===projectId))
 const newerRevision=$derived(!!knownProject&&(knownProject.revision>revision||knownProject.revision===revision&&!exactSavedMultitrack(knownProject,projectId,revision,saved)))
 const canFull=$derived(can(MT_V3_CAPABILITY)&&can(MT_FULL_EXPORT)&&!!instanceId&&(!project.chat||can(MT_FULL_CHAT))&&graphicsReady&&!!fullPayload&&!busy&&!dirty&&!conflict&&!saveFailed&&!recoveryHold&&!candidates.length&&!newerRevision)
 const lastFullHere=$derived(lastFull&&lastFull.dataId===dataId&&lastFull.payload.project_id===projectId?lastFull:null)
 const fullJob=$derived.by(()=>{
  if(identityChanged||!dataId)return undefined
  const p=fullPayload,last=lastFullHere
  return (p?jobs.find(j=>fullExportJobMatches(j,p)):undefined)??(last?(jobs.find(j=>j.id===last.id&&fullExportJobMatches(j,last.payload))??last.initial):undefined)
 })
 const fullJobCurrent=$derived(!!fullPayload&&fullExportJobMatches(fullJob,fullPayload))
 $effect(()=>{
  const job=fullJob,instance=instanceId,data=dataId
  // Refresh whenever the observed job changes, or when explicitly requested.
  void checkpointRefresh;void job?.updated_at;void job?.state;void job?.progress
  checkpoint=null;checkpointError='';checkpointLoading=false
  if(!active||!online||demo||!job||!instance||!data||identityChanged)return
  const controller=new AbortController()
  checkpointLoading=true
  void fetchFullRenderCheckpoint(job,instance,data,controller.signal).then(c=>{
   if(!controller.signal.aborted&&instanceId===instance&&dataId===data&&fullJob?.id===job.id&&stable(fullJob.payload)===stable(job.payload))checkpoint=c
  }).catch(e=>{if(!controller.signal.aborted)checkpointError=String(e)}).finally(()=>{if(!controller.signal.aborted)checkpointLoading=false})
  return ()=>controller.abort()
 })
 function fullDisabledReason(){
  if(!can(MT_FULL_EXPORT)||!can(MT_V3_CAPABILITY)||!instanceId)return health?.capabilities[MT_FULL_EXPORT]?.reason||t('Whole export is unavailable in this installation.','Tam dışa aktarma bu kurulumda kullanılamıyor.')
  if(project.chat&&!can(MT_FULL_CHAT))return health?.capabilities[MT_FULL_CHAT]?.reason||t('Whole export with chat is unavailable. Save a separate project without chat to export without it.','Sohbetli tam dışa aktarma kullanılamıyor. Sohbetsiz aktarmak için ayrı bir sohbet içermeyen proje kaydedin.')
  if(!graphicsReady)return t('Chat graphics capability or exact mapped image assets are unavailable. Remove mappings explicitly for text-only rendering.','Sohbet grafikleri özelliği veya sabitlenmiş görsel dosyaları kullanılamıyor. Yalnızca metin renderı için eşlemeleri açıkça kaldırın.')
  if(!projectId||dirty||conflict||saveFailed||recoveryHold||candidates.length||newerRevision)return t('Save or reload the exact project revision and resolve local recovery first.','Önce tam proje revizyonunu kaydedin veya yeniden yükleyin ve yerel kurtarmayı çözün.')
  if(!fullPayload)return t('The saved document or one of its media fingerprints is invalid or missing.','Kayıtlı belge veya medya parmak izlerinden biri eksik ya da geçersiz.')
  return ''
 }
 const labelKind=(kind:TrackKind)=>({video:t('Video','Video'),image:t('Image','Görsel'),text:t('Text','Metin'),audio:t('Audio','Ses')}[kind])
 const layerLabel=(tr:Track,l:Layer)=>tr.kind==='text'?l.text??'':assets.find(a=>a.id===l.assetId)?.name??t('Missing media','Eksik medya')
 function primarySelection(id:string){if(selected!==id)moveTarget='';selected=id;const tr=d.tracks.find(x=>x.layers.some(l=>l.id===id));if(tr?.kind==='audio')kprop='gain';else if(tr?.kind!=='video'&&kprop==='gain'||!long&&kprop==='scale')kprop='x'}
 function select(id:string,toggle=false){
  if(!layerSelection(d,[id]).length)return
  selection=toggle?layerSelection(d,selection.includes(id)?selection.filter(x=>x!==id):[...selection,id]):[id]
  primarySelection(selection.includes(id)?id:selection[0]??'')
 }
 function reconcileSelection(ids=selection){
  selection=layerSelection(d,ids)
  if(!selection.length&&d.tracks[0]?.layers[0])selection=[d.tracks[0].layers[0].id]
  primarySelection(selection.includes(selected)?selected:selection[0]??'')
  locked=layerSelection(d,locked)
  playhead=Math.min(playhead,d.durationMS-1)
 }
 function toggleLock(){if(editDisabled||!selection.length)return;const all=selection.every(id=>locked.includes(id));locked=layerSelection(d,all?locked.filter(id=>!selection.includes(id)):[...locked,...selection]);drag=null}
 function lockRejected(){note=t('Edit rejected: unlock the affected layer first.','Düzenleme reddedildi: önce etkilenen katmanın kilidini açın.')}
 function groupRejected(){note=t('Selection edit rejected: check locked layers, timeline boundaries and layer/render budgets.','Seçim düzenlemesi reddedildi: kilitleri, timeline sınırlarını ve katman/render bütçelerini kontrol edin.')}
 function moveGroup(target:number,edges=snapEdges){if(groupEditDisabled)return;const next=translateSelection(project,selection,target,locked,edges);if(next)apply(next,selected,selection);else groupRejected()}
 function duplicateGroup(){if(groupEditDisabled)return;const next=duplicateSelection(project,selection,playhead,locked,snapEdges);if(next&&apply(next.project,next.ids[0],next.ids)){const location=revealLayer(d,next.ids[0],viewLength);if(location){viewStart=location.startMS;rowPages={[location.trackId]:location.page};playhead=location.playheadMS}}else groupRejected()}
 function deleteGroup(){if(groupEditDisabled)return;const next=removeSelection(project,selection,locked);if(next)apply(next,'',[]);else groupRejected()}
 function clipKeys(e:KeyboardEvent,id:string){
  if(e.altKey||e.isComposing||editDisabled)return
  const command=e.ctrlKey||e.metaKey,key=e.key.toLowerCase()
  if(command&&key==='z'){e.preventDefault();if(e.shiftKey)redo();else undo();return}
  if(command&&key==='y'){e.preventDefault();redo();return}
  if(command&&key==='a'){e.preventDefault();selection=d.tracks.flatMap(tr=>tr.layers.map(l=>l.id));primarySelection(id);return}
  if(command||e.shiftKey||!['arrowleft','arrowright','delete'].includes(key))return
  e.preventDefault();if(!selection.includes(id))select(id)
  if(key==='delete')deleteGroup();else moveGroup(selectionStart+(key==='arrowleft'?-selectionGrid:selectionGrid),false)
 }
 function resetView(){viewStart=0;viewSpan=30000;rowPages={};rangeStart=0;rangeEnd=Math.min(d.durationMS,snap(30000,d.fps))}
 function setView(start:number){viewStart=Math.max(0,Math.min(d.durationMS-viewLength,snap(start,d.fps)));rowPages={}}
 function showPlayhead(){setView(Math.floor(playhead/quantum(d.fps))*quantum(d.fps))}
 function showLayer(id:string){
  const location=revealLayer(d,id,viewLength)
  if(!location)return
  select(id);playhead=location.playheadMS;viewStart=location.startMS;rowPages={[location.trackId]:location.page}
 }
 function moveSelectedTo(targetId:string,startMS:number,edges=snapEdges){
  if(layerEditDisabled||!selectedTrack||!selectedLayer)return
  const id=selectedLayer.id,delta=selectionDelta(d,[id],startMS,edges),next=delta===null?null:moveLayerTo(d,selectedTrack.id,id,selectedLayer.startMS+delta,targetId)
  if(next&&apply({...project,document:next},id))showLayer(id)
  else note=t('Move rejected: the destination must be compatible and the entire clip must fit.','Taşıma reddedildi: hedef uyumlu olmalı ve klibin tamamı sığmalı.')
 }
 function scrub(ms:number){playhead=Math.max(0,Math.min(d.durationMS-1,Math.round(ms)));if(long&&(playhead<viewFrom||playhead>=viewTo))showPlayhead()}
 function viewPage(tr:Track){return long?viewportLayers(tr,viewFrom,viewTo,rowPages[tr.id]??0):{layers:tr.layers,index:0,pages:1,total:tr.layers.length}}
 function clipLeft(l:Layer){return 100*(Math.max(l.startMS,viewFrom)-viewFrom)/viewLength}
 function clipWidth(l:Layer){return 100*(Math.min(l.startMS+l.durationMS,viewTo)-Math.max(l.startMS,viewFrom))/viewLength}
 function upgrade(){
  if(editDisabled||long||!can(MT_V3_CAPABILITY)||!can('projects')||invalid||candidates.length)return
  if(!confirm(t('Create an independent V3 copy of this timeline? The original saved V2 project and its recovery records remain unchanged.','Bu zaman çizelgesinin bağımsız V3 kopyası oluşturulsun mu? Kayıtlı V2 proje ve kurtarma kayıtları değişmez.')))return
  try{const next=upgradeMultitrack(project),nextName=timelineCopyName(name,' (v3)');if(projectId&&saved)persist(snapshot);clearContext();project=next;name=nextName;resetView();reconcileSelection();loadChatFields();note=t('V3 copy ready. Save it as a new project.','V3 kopyası hazır. Yeni proje olarak kaydedin.')}
  catch(e){note=String(e)}
 }
 function apply(next:MultitrackProject,selectId=selected,ids=selectId===selected?selection:selectId?[selectId]:[]){
  if(editDisabled)return false
  if(!respectsLayerLocks(d,next.document,locked)){lockRejected();return false}
  const error=projectValidation(next)
  if(error){note=t('Edit rejected: ','Düzenleme reddedildi: ')+error;return false}
  if(stable(next)===stable(project))return true
  past=[...past.slice(-29),{name,document:project}];future=[];project=next;primarySelection(selectId);reconcileSelection(ids);note='';return true
 }
 function edit(fn:(p:MultitrackProject)=>void,id=selected){const next=clone(project);fn(next);return apply(next,id)}
 function rename(value:string){if(editDisabled||value===name)return;past=[...past.slice(-29),{name,document:project}];future=[];name=value}
 function undo(){if(editDisabled||!past.length)return;const next=past[past.length-1];if(!respectsLayerLocks(d,next.document.document,locked)){lockRejected();return}future=[{name,document:project},...future.slice(0,29)];project=next.document;name=next.name;past=past.slice(0,-1);reconcileSelection();loadChatFields();note=''}
 function redo(){if(editDisabled||!future.length)return;const next=future[0];if(!respectsLayerLocks(d,next.document.document,locked)){lockRejected();return}past=[...past.slice(-29),{name,document:project}];project=next.document;name=next.name;future=future.slice(1);reconcileSelection();loadChatFields();note=''}
 function placeNew(l:Layer){if(long)l.startMS=Math.min(d.durationMS-l.durationMS,snap(playhead,d.fps));return l}
 function addTrack(){const asset=addAssets.find(a=>a.id===addAsset)??addAssets[0];if(addKind!=='text'&&!asset)return
  const layer=placeNew(newLayer(d,addKind,asset?.id));edit(p=>p.document.tracks.push({id:newID(),kind:addKind,layers:[layer]}),layer.id)
 }
 function addLayer(tr:Track){const asset=eligibleMediaAssets(assets,tr.kind)[0];if(tr.kind!=='text'&&!asset)return
  const layer=placeNew(newLayer(d,tr.kind,asset?.id));edit(p=>p.document.tracks.find(x=>x.id===tr.id)!.layers.push(layer),layer.id)
 }
 function editLayer(fn:(l:Layer)=>void){if(layerEditDisabled||!selectedTrack||!selectedLayer)return false;const trId=selectedTrack.id,lId=selectedLayer.id;return edit(p=>fn(p.document.tracks.find(tr=>tr.id===trId)!.layers.find(l=>l.id===lId)!))}
 function removeTrack(id:string){edit(p=>p.document.tracks=p.document.tracks.filter(tr=>tr.id!==id))}
 function moveTrack(id:string,delta:number){edit(p=>{const arr=p.document.tracks,i=arr.findIndex(tr=>tr.id===id),j=i+delta;if(j>=0&&j<arr.length){const [x]=arr.splice(i,1);arr.splice(j,0,x)}})}
 function moveLayer(delta:number){if(layerEditDisabled||!selectedTrack||!selectedLayer)return;const ti=selectedTrack.id,li=selectedLayer.id;edit(p=>{const arr=p.document.tracks.find(tr=>tr.id===ti)!.layers,i=arr.findIndex(l=>l.id===li),j=i+delta;if(j>=0&&j<arr.length){const [x]=arr.splice(i,1);arr.splice(j,0,x)}})}
 function split(){if(layerEditDisabled||!selectedTrack||!selectedLayer)return;const next=splitLayer(d,selectedTrack.id,selectedLayer.id,playhead);if(next)apply({...project,document:next});else note=long?t('Split requires two valid intervals of at least 100 ms, enough capacity, and a cut outside fade ramps.','Bölme için en az 100 ms iki geçerli aralık, boş kapasite ve fade rampası dışında kesim gerekir.'):t('Split requires two valid intervals of at least 100 ms, enough capacity, and no fades.','Bölme için en az 100 ms iki geçerli aralık, boş kapasite ve fade olmaması gerekir.')}
 function trim(edge:'start'|'end'){
  if(layerEditDisabled||!selectedTrack||!selectedLayer)return
  const l=selectedLayer,next=trimLayer(d,selectedTrack.id,l.id,edge==='start'?playhead:l.startMS,edge==='end'?playhead:l.startMS+l.durationMS)
  if(next)apply({...project,document:next})
  else note=long?t('Trim rejected: keep at least 100 ms and place both edges outside fade ramps.','Kırpma reddedildi: en az 100 ms tutun ve iki kenarı fade rampalarının dışında konumlandırın.'):t('Trim rejected: keep at least 100 ms within the original clip; faded clips cannot be trimmed exactly.','Kırpma reddedildi: orijinal klip içinde en az 100 ms tutun; fade içeren klipler tam doğrulukla kırpılamaz.')
 }
 function sameKindDrop(tr:Track){const from=drag;return from?.kind==='clip'&&d.tracks.find(x=>x.id===from.trackId)?.kind===tr.kind}
 function beginTrackDrag(e:DragEvent,tr:Track){if(editDisabled||!e.dataTransfer){e.preventDefault();return}drag={kind:'track',id:tr.id,snapshot:project};e.dataTransfer.effectAllowed='move';e.dataTransfer.setData('text/plain','studio-track')}
 function beginClipDrag(e:DragEvent,tr:Track,l:Layer){
  const clip=e.currentTarget as HTMLElement,rect=clip.getBoundingClientRect(),lane=clip.parentElement?.getBoundingClientRect()
  if(editDisabled||locked.includes(l.id)||selection.length>1||multiSelect||!e.dataTransfer||!lane||lane.width<=0){e.preventDefault();return}
  drag={kind:'clip',trackId:tr.id,layerId:l.id,snapshot:project,grabMS:Math.max(0,Math.min(l.durationMS,Math.max(0,viewFrom-l.startMS)+(e.clientX-rect.left)*viewLength/lane.width))}
  e.dataTransfer.effectAllowed='move';e.dataTransfer.setData('text/plain','studio-clip');select(l.id)
 }
 function allowDrop(e:DragEvent,tr:Track,kind:'track'|'clip'){
  if(editDisabled||drag?.snapshot!==project||drag.kind!==kind||drag.kind==='clip'&&!sameKindDrop(tr))return
  e.preventDefault();e.stopPropagation();if(e.dataTransfer)e.dataTransfer.dropEffect='move'
 }
 function trackDrop(e:DragEvent,tr:Track){
  if(editDisabled||drag?.snapshot!==project||drag.kind!=='track')return
  e.preventDefault();e.stopPropagation();const next=reorderTrack(d,drag.id,tr.id);drag=null;if(next)apply({...project,document:next})
 }
 function clipDrop(e:DragEvent,tr:Track){
  if(editDisabled||drag?.snapshot!==project||drag.kind!=='clip'||!sameKindDrop(tr))return
  e.preventDefault();e.stopPropagation();const rect=(e.currentTarget as HTMLElement).getBoundingClientRect(),from=drag;drag=null
  if(rect.width<=0)return
  const start=viewFrom+(e.clientX-rect.left)*viewLength/rect.width-from.grabMS,delta=selectionDelta(d,[from.layerId],start,snapEdges),layer=d.tracks.find(t=>t.id===from.trackId)?.layers.find(l=>l.id===from.layerId)
  const next=delta===null||!layer||locked.includes(layer.id)?null:moveLayerTo(d,from.trackId,from.layerId,layer.startMS+delta,tr.id)
  if(next&&apply({...project,document:next},from.layerId))showLayer(from.layerId)
  else note=t('Drop rejected: the snapped interval would be outside the timeline.','Bırakma reddedildi: hizalanmış aralık timeline dışında kalır.')
 }
 function numeric(e:Event,old:number,fn:(n:number)=>boolean|void){const input=e.currentTarget as HTMLInputElement,n=input.valueAsNumber;if(!Number.isFinite(n)||fn(n)===false)input.value=String(old)}
 function numLayer(e:Event,key:keyof Layer,old:number){
  numeric(e,old,n=>{
   const tr=selectedTrack,l=selectedLayer
   if(layerEditDisabled||!tr||!l)return false
   const value=tr.kind!=='audio'&&(key==='startMS'||key==='durationMS')?snap(n,d.fps):n
   if(key==='durationMS'&&value<l.durationMS){
    const next=trimLayer(d,tr.id,l.id,l.startMS,l.startMS+value)
    if(next)return apply({...project,document:next})
    note=long?t('Duration trim rejected; use a valid edge outside fade ramps.','Süre kırpma reddedildi; fade rampası dışında geçerli bir kenar kullanın.'):t('Duration trim rejected; use a valid interval without fades.','Süre kırpma reddedildi; fade içermeyen geçerli aralık kullanın.');return false
   }
   return editLayer(x=>Object.assign(x,{[key]:value}))
  })
 }
 function textLayer(e:Event,key:keyof Layer,old:string){const input=e.currentTarget as HTMLInputElement|HTMLTextAreaElement|HTMLSelectElement;if(!editLayer(l=>Object.assign(l,{[key]:input.value})))input.value=old}
 function replaceSource(e:Event){
  const input=e.currentTarget as HTMLSelectElement,l=selectedLayer,a=sourceChoices.find(a=>a.id===input.value)
  if(!l)return
  if(layerEditDisabled||!a||a.id===l.assetId){input.value=l.assetId??'';return}
  if(!confirm(t('Replace the source reference while preserving clip timing, fades and keyframes? The new media duration and contents are not verified by this action.','Klip zamanlaması, fade ve keyframe değerleri korunarak kaynak referansı değiştirilsin mi? Bu işlem yeni medyanın süresini veya içeriğini doğrulamaz.')+'\n'+(l.assetId??'')+' → '+a.name+' · '+a.id+'\nSHA-256: '+a.sha256)){input.value=l.assetId??'';return}
  const next=rebindLayer(project,l.id,a.id,assets,locked)
  if(!next||!apply(next,l.id)){input.value=l.assetId??'';groupRejected()}
 }
 function setKey(index:number,field:'timeMS'|'value',n:number){return editLayer(l=>{const keys=l.keyframes?.[kprop];if(keys){keys[index][field]=n;keys.sort((a,b)=>a.timeMS-b.timeMS)}})}
 function seekKey(timeMS:number){if(selectedLayer)scrub(selectedLayer.startMS+timeMS)}
 function moveKeyToPlayhead(index:number){
  const l=selectedLayer,k=selectedKeys[index]
  if(layerEditDisabled||!l||!k)return
  const local=playhead-l.startMS
  if(local<0||local>l.durationMS||selectedKeys.some((point,i)=>i!==index&&point.timeMS===local)){note=t('Place the playhead within this clip at a free keyframe time.','Oynatma başını klip içinde boş bir keyframe zamanına yerleştirin.');return}
  setKey(index,'timeMS',local)
 }
 function addKey(){if(!selectedLayer||!properties.includes(kprop)||selectedKeys.length>=8)return;const l=selectedLayer,timeMS=Math.min(l.durationMS,Math.max(0,Math.round(playhead-l.startMS)));if(selectedKeys.some(k=>k.timeMS===timeMS)){note=t('A keyframe already exists at this time.','Bu zamanda bir keyframe var.');return}
  editLayer(l=>{l.keyframes??={};l.keyframes[kprop]=[...(l.keyframes[kprop]??[]),{timeMS,value:valueAt(baseValue(d,l,kprop),l.keyframes[kprop]??[],timeMS)}].sort((a,b)=>a.timeMS-b.timeMS)})
 }
 function deleteKey(i:number){editLayer(l=>{l.keyframes?.[kprop]?.splice(i,1)})}
 function loadChatFields(){graphicMetadata='';graphicAssetId='';const chat=project.chat;if(!chat){chatChannel='';chatStart='';chatOffset=0;chatDuration=Math.min(1000,d.durationMS);chatUsername='';chatText='';return}
  chatChannel=chat.channel;chatStart=chat.mapping.archive_start;chatOffset=chat.mapping.timeline_start_ms;chatDuration=Date.parse(chat.mapping.archive_end)-Date.parse(chat.mapping.archive_start);chatUsername=chat.filter?.username??'';chatText=chat.filter?.text??''
 }
 function applyChat(){
  try{const mapped=defaultMappedChat(d,chatChannel.trim().toLowerCase(),chatStart,chatOffset,chatDuration);mapped.filter={username:chatUsername,text:chatText};if(project.chat){mapped.template=clone(project.chat.template);if(project.chat.graphics)mapped.graphics=clone(project.chat.graphics)}if(!validMappedChat(mapped,d))throw new Error('mapping');edit(p=>p.chat=mapped)}
  catch{note=t('Enter a valid archive start with timezone, channel and mapped interval.','Geçerli saat dilimli arşiv başlangıcı, kanal ve eşlenmiş aralık girin.')}
 }
 function addGraphic(){
  const chat=project.chat,a=selectedGraphic
  if(editDisabled||!long||!can(MT_CHAT_GRAPHICS)||!chat||!a)return
  const mapping:ChatGraphicMapping={kind:graphicKind,metadata_id:graphicMetadata,asset_id:a.id,sha256:a.sha256,width_px:graphicWidth,height_px:graphicHeight}
  const graphics:ChatGraphicsProfile={version:1,mappings:[...(chat.graphics?.mappings??[]),mapping]}
  if(!validChatGraphics(graphics,chat.template)){note=t('Invalid or duplicate metadata ID, image size, or insufficient chat panel width.','Geçersiz veya yinelenen metadata kimliği, görsel boyutu ya da yetersiz sohbet paneli genişliği.');return}
  if(edit(p=>p.chat!.graphics=graphics)){graphicMetadata='';graphicAssetId=''}
 }
 function removeGraphic(kind:ChatGraphicMapping['kind'],metadataId:string){
  if(editDisabled||!project.chat?.graphics)return
  edit(p=>{const graphics=p.chat!.graphics!;graphics.mappings=graphics.mappings.filter(m=>m.kind!==kind||m.metadata_id!==metadataId);if(!graphics.mappings.length)delete p.chat!.graphics})
 }
 function scope():RecoveryScope<MultitrackKind>{return {dataId:projectDataId,kind:saved?.document.kind??project.kind,projectId}}
 function persist(s:Snapshot){
  if(!projectId||!saved||!projectDataId||identityChanged||demo||candidates.length)return
  const prior=ownedDraft?.revision===revision?ownedDraft:undefined,result=writeProjectDraft(browserProjectDraftStorage(),scope(),revision,s,saved,prior)
  if(result.status==='ok'){ownedDraft=result.draft;recoveryWarning=''}
  else if(result.status==='unchanged'){if(prior){const cleared=clearProjectDraft(browserProjectDraftStorage(),prior);if(cleared.status==='ok'||cleared.status==='absent')ownedDraft=undefined;else recoveryWarning=cleared.status}}
  else{recoveryWarning=result.status;if(result.status==='conflict'){recoveryHold=true;refreshDrafts()}}
 }
 function refreshDrafts(server=saved,rev=revision){
  if(!server||!projectId||identityChanged||demo)return
  const r=readProjectDrafts(browserProjectDraftStorage(),scope(),rev,server)
  if(r.status!=='ok'){recoveryWarning=r.status;recoveryHold=true;return}
  if(ownedDraft&&!r.candidates.some(c=>c.draft.token===ownedDraft?.token))ownedDraft=undefined
  const next:Candidate[]=[]
  for(const c of r.candidates){
   if(c.draft.token===ownedDraft?.token)continue
   if(c.action==='identical'){const clear=clearProjectDraft(browserProjectDraftStorage(),c.draft);if(clear.status==='ok'||clear.status==='absent')continue}
   next.push(c)
  }
  candidates=next;recoveryHold=next.length>0||r.malformed>0;recoveryWarning=r.malformed?'malformed':''
 }
 function accept(p:Project,loaded:MultitrackProject,identity:string){
  projectId=p.id;projectDataId=identity;revision=p.revision;saved={name:p.name,document:clone(loaded)}
 }
 function verify(p:Project,identity:string,id='',rev?:number){
  if(identity!==dataId||!p.id||id&&p.id!==id||!Number.isSafeInteger(p.revision)||p.revision<1||rev!==undefined&&p.revision!==rev)throw new Error(t('Data identity or revision changed.','Veri kimliği veya revizyon değişti.'))
  return readMultitrack(p.document)
 }
 function verifySaved(p:Project,identity:string,s:Snapshot,id:string,rev:number){
  const loaded=verify(p,identity,id,rev)
  if(!projectSnapshotsEqual(s.document.kind,{name:p.name,document:loaded},s))throw new Error(t('Saved snapshot differs from submission.','Kayıt gönderilen içerikten farklı.'))
  return loaded
 }
 function canLeave(){
  if(!dirty)return true
  if(projectId&&saved&&nameOK&&!identityChanged)persist(snapshot)
  return confirm(projectId?t('Leave these unsaved changes? Existing valid local recovery records are retained; recovery may be unavailable if storage failed.','Kaydedilmemiş düzenlemelerden çıkılsın mı? Geçerli yerel kurtarma kayıtları korunur; depolama başarısızsa kurtarma kullanılamayabilir.'):t('Leave this unsaved new project? New projects have no saved recovery revision and changes may be lost.','Kaydedilmemiş yeni projeden çıkılsın mı? Yeni projelerin kayıtlı kurtarma revizyonu yoktur; değişiklikler kaybolabilir.'))
 }
 function clearEditorSession(){past=[];future=[];selection=[];locked=[];multiSelect=false;drag=null}
 function clearContext(){projectId='';projectDataId='';revision=0;saved=null;ownedDraft=undefined;candidates=[];recoveryHold=false;recoveryWarning='';conflict=false;saveFailed=false;clearEditorSession();lastPreview=null;previewMetadata=null;followPreview=false;lastFull=null;playhead=0;note=''}
 function reset(){if(busy||demo||!canLeave())return;clearContext();project=blankMultitrack();name='Multitrack';saved={name,document:project};resetView();reconcileSelection();loadChatFields()}
 async function exportPortable(){
  if(!canSave||busy||!saved||!projectId||dirty||conflict||newerRevision||recoveryHold||candidates.length)return
  const identity=dataId,id=projectId,rev=revision,base=clone(saved);busy=true
  try{
   const p=await api.project(id)
   verifySaved(p,identity,base,id,rev)
   refreshDrafts()
   if(identity!==dataId||id!==projectId||rev!==revision||dirty||recoveryHold||candidates.length)throw new Error('Project or recovery state changed')
   const manifest=portableMultitrack(base,id,rev,assets)
   const url=URL.createObjectURL(new Blob([JSON.stringify(manifest)],{type:'application/json'}))
   try{const link=document.createElement('a');link.href=url;link.download='multitrack-'+id+'-r'+rev+'.json';link.click()}finally{setTimeout(()=>URL.revokeObjectURL(url),1000)}
   note=t('Revision manifest prepared; media files are not included.','Revizyon manifesti hazırlandı; medya dosyaları dahil değildir.')
  }catch(e){note=String(e)}finally{busy=false}
 }
 async function importPortable(e:Event){
  const input=e.currentTarget as HTMLInputElement,file=input.files?.[0];input.value=''
  if(!file||editDisabled||candidates.length||recoveryHold)return
  const identity=dataId;busy=true
  try{
   if(file.size>MT_PORTABLE_BYTES)throw new Error('Portable project too large')
   const raw=JSON.parse(await file.text()),next=importPortableMultitrack(raw,assets)
   if(identity!==dataId||identityChanged||candidates.length||recoveryHold)throw new Error('Project context changed')
   if(!confirm(t('Open as an independent unsaved copy? Sources match catalog fingerprints, not verified media files. No server project is overwritten.','Bağımsız kaydedilmemiş kopya olarak açılsın mı? Kaynaklar katalog parmak izleriyle eşleşir; medya dosyaları doğrulanmış değildir. Sunucu projesinin üzerine yazılmaz.'))||!canLeave())return
   clearContext();project=next.document;name=next.name;resetView();reconcileSelection();loadChatFields()
   note=t('Imported as unsaved copy. Review and save explicitly.','Kaydedilmemiş kopya olarak içe aktarıldı. İnceleyip açıkça kaydedin.')
  }catch(e){note=String(e)}finally{busy=false}
 }
 async function open(id:string){
  if(!id||busy||!can('projects')||!canLeave())return
  busy=true;const identity=dataId;note=''
  try{
   const p=await api.project(id),loaded=verify(p,identity,id)
   if(p.revision<(projects.find(x=>x.id===id)?.revision??0))throw new Error(t('A newer revision is already known.','Daha yeni bir revizyon biliniyor.'))
   clearContext();project=loaded;name=p.name;accept(p,loaded,identity);resetView();reconcileSelection();loadChatFields();refreshDrafts();onSaved(p)
  }catch(e){note=String(e)}finally{busy=false}
 }
 async function save(copy=false,automatic=false){
  if(!canSave||busy||invalid||!nameOK||candidates.length||!copy&&(conflict||newerRevision)||automatic&&(saveFailed||recoveryHold||!projectId||!dirty))return
  if(!copy&&projectId&&!dirty)return
  busy=true;note=''
  const identity=dataId,originalId=projectId,expected=revision,s:Snapshot={name:copy?timelineCopyName(name,t(' (copy)',' (kopya)')):name.trim(),document:clone(project)}
  if(projectId&&saved)persist(snapshot)
  if(candidates.length||automatic&&recoveryHold){busy=false;return}
  const previous=ownedDraft
  try{
   const id=copy?'':originalId,p=id?await api.saveProject(id,s.name,s.document,expected,identity):await api.createProject(s.name,s.document,identity)
   if(originalId!==projectId||revision!==expected||copy&&p.id===originalId)throw new Error('Project context changed')
   const loaded=verifySaved(p,identity,s,id,id?expected+1:1)
   // Editors are disabled during a request; only clear the exact acknowledged draft.
   if(previous&&projectSnapshotsEqual(s.document.kind,previous.snapshot,{name:copy?name.trim():s.name,document:s.document})){
    const result=clearProjectDraft(browserProjectDraftStorage(),previous);if(result.status!=='ok'&&result.status!=='absent')recoveryWarning=result.status
   }
   if(copy)clearEditorSession()
   project=loaded;name=p.name;accept(p,loaded,identity);reconcileSelection();ownedDraft=undefined;candidates=[];conflict=false;saveFailed=false;recoveryHold=false;onSaved(p);refreshDrafts();note=t('Project saved.','Proje kaydedildi.')
  }catch(e){conflict=conflict||(!copy&&(e as {status?:number}).status===409);saveFailed=true;note=(conflict?t('Revision conflict. Save a copy or reload; local edits retained. ','Revizyon çakışması. Kopya kaydedin veya yeniden yükleyin; yerel düzenlemeler korundu. '):'')+String(e)}finally{busy=false}
 }
 async function recover(c:Candidate,action:'copy'|'restore'){
  if(!canSave||busy||!projectId||action==='restore'&&!canLeave())return
  busy=true;const id=projectId,identity=projectDataId,storage=browserProjectDraftStorage();note=''
  try{
   const p=await api.project(id),loaded=verify(p,identity,id),server={name:p.name,document:loaded},restored=chooseProjectDraft(c.draft,scope(),p.revision,server,action,storage)
   if(!restored){conflict=true;refreshDrafts(server,p.revision);throw new Error(t('Recovery evidence changed. Review the updated choices.','Kurtarma kaydı değişti. Güncel seçenekleri inceleyin.'))}
   if(action==='copy'){
    const s={name:timelineCopyName(restored.name,t(' (copy)',' (kopya)')),document:restored.document},copied=await api.createProject(s.name,s.document,identity)
    if(copied.id===id)throw new Error('Unexpected copy identity')
    verifySaved(copied,identity,s,'',1);onSaved(copied);const result=clearProjectDraft(storage,c.draft);if(result.status!=='ok'&&result.status!=='absent')recoveryWarning=result.status
   }else{clearEditorSession();project=restored.document;name=restored.name;accept(p,loaded,identity);ownedDraft=c.draft;reconcileSelection();loadChatFields();conflict=false;saveFailed=false;onSaved(p)}
   refreshDrafts();if(action==='restore')recoveryHold=true
  }catch(e){note=String(e)}finally{busy=false}
 }
 function discardDraft(c:Candidate){if(busy||!confirm(t('Delete this local draft? The server project is unchanged.','Bu yerel taslak silinsin mi? Sunucu projesi değişmez.')))return
  const r=clearProjectDraft(browserProjectDraftStorage(),c.draft);if(r.status!=='ok'&&r.status!=='absent')recoveryWarning=r.status;refreshDrafts()
 }
 $effect(()=>{const s=snapshot,id=projectId,rev=revision,base=saved,changed=identityChanged,blocked=candidates.length
  if(id&&rev&&base&&!changed&&!blocked&&!demo&&!busy&&nameOK)untrack(()=>persist(s))
 })
 $effect(()=>{if(!projectId||!projectDataId||demo)return;const prefix=PROJECT_DRAFT_PREFIX+projectDataId+':'+scope().kind+':'+projectId+':'
  const listener=(e:StorageEvent)=>{if(e.key===null||e.key.startsWith(prefix))refreshDrafts()};window.addEventListener('storage',listener);return()=>window.removeEventListener('storage',listener)
 })
 $effect(()=>{if(active&&projectId&&dirty&&nameOK&&!invalid&&canSave&&!busy&&!conflict&&!newerRevision&&!saveFailed&&!recoveryHold&&!candidates.length){const timer=setTimeout(()=>void save(false,true),900);return()=>clearTimeout(timer)}})
 $effect(()=>{if(demo||!dirty)return;const warning=(event:BeforeUnloadEvent)=>{if(!busy&&nameOK)persist(snapshot);event.preventDefault();event.returnValue=''};window.addEventListener('beforeunload',warning);return()=>window.removeEventListener('beforeunload',warning)})
 async function queue(kind:RenderKind){
  if(!canRender(kind))return
  const identity=dataId,p=clone(payload),sources=currentProof,keyOf=stable({identity,kind,p})
  let pending=pendingKeys.get(keyOf)
  if(pending&&pending.sources!==sources){note=t('Source identity changed after an unresolved request. Inspect the previous job first.','Belirsiz isteğin ardından kaynak kimliği değişti. Önce önceki işi inceleyin.');return}
  if(!pending){if(pendingKeys.size>=32){note=t('Too many unresolved requests. Retry an existing snapshot.','Çok fazla belirsiz istek var. Mevcut bir görüntüyü yeniden deneyin.');return}pending={key:newID(),sources};pendingKeys.set(keyOf,pending)}
  busy=true;note=''
  try{
   const j=await api.createJob(kind,pending.key,p,undefined,identity)
   if(identity!==dataId||sources!==currentProof||!(/^[a-f0-9]{32}$/.test(j.id))||j.kind!==kind||stable(j.payload)!==stable(p))throw new Error(t('Job response does not match the submitted snapshot.','İş yanıtı gönderilen görüntüyle eşleşmiyor.'))
   pendingKeys.delete(keyOf);onQueued(j);if(kind==='multitrack_preview')lastPreview={id:j.id,dataId:identity,payload:p,sources,initial:j}
   note=t('Render queued.','Render kuyruğa alındı.')
  }catch(e){note=String(e)+t(' Retry the same snapshot to reuse its request key.',' Aynı görüntü tekrar denenirse istek anahtarı korunur.')}finally{busy=false}
 }
 async function queueFull(){
  if(!canFull||!fullPayload)return
  const identity=dataId,instance=instanceId,generation=admin.generation,p=clone(fullPayload)
  if(!confirm(t('Queue the entire saved V3 project for MP4 export?','Kayıtlı V3 projesinin tamamı MP4 dışa aktarma kuyruğuna alınsın mı?')+'\n'+p.name+' · r'+p.project_revision+' · '+p.document.durationMS/1000+' s · '+p.source_pins.length+' '+t('pinned sources','sabitlenmiş kaynak')+(p.chat?' · '+t('with archived chat','arşiv sohbeti dahil'):'')+'\n'+t('This ignores the selected preview range and may require substantial time and storage.','Seçili önizleme aralığı kullanılmaz; işlem uzun sürebilir ve önemli disk alanı gerektirebilir.')))return
  busy=true;note='';let submitted=false
  try{
   // Read the exact saved revision immediately before submitting, even when
   // the project list is paged or has not observed a newer server revision.
   const response=await adminFetch('/api/v1/projects/'+encodeURIComponent(p.project_id),{headers:{'X-VOD-Instance-ID':instance,'X-VOD-Data-ID':identity},credentials:'same-origin',cache:'no-store',signal:AbortSignal.timeout(15000)})
   if(!response.ok)throw new Error('HTTP '+response.status)
   const server=await response.json()
   if(generation!==adminSession.view().generation)throw new Error(t('Admin session changed. Review before exporting.','Yönetici oturumu değişti. Dışa aktarmadan önce inceleyin.'))
   if(instance!==instanceId||identity!==dataId||!exactSavedMultitrack(server,p.project_id,p.project_revision,saved)){conflict=true;throw new Error(t('Saved revision changed. Reload before exporting.','Kayıtlı revizyon değişti. Dışa aktarmadan önce yeniden yükleyin.'))}
   refreshDrafts()
   if(recoveryHold||candidates.length||newerRevision||!graphicsReady||!fullPayload||stable(fullPayload)!==stable(p))throw new Error(t('Project or recovery state changed. Review before exporting.','Proje veya kurtarma durumu değişti. Dışa aktarmadan önce inceleyin.'))
   // Core derives the durable job key from the entire canonical payload.
   submitted=true
   const j=await submitFullRender(p,instance,identity)
   if(generation!==adminSession.view().generation||instance!==instanceId||identity!==dataId||!fullExportJobMatches(j,p))throw new Error(t('Full export response does not match the submitted snapshot.','Tam dışa aktarma yanıtı gönderilen görüntüyle eşleşmiyor.'))
   lastFull={id:j.id,dataId:identity,payload:p,initial:j};onQueued(j)
   note=t('Whole project export job received. Its current state appears below.','Tam proje dışa aktarma işi alındı. Güncel durumu aşağıda gösterilir.')
  }catch(e){note=String(e)+(submitted?t(' Inspect the job list; requesting the same saved snapshot uses the same server job key.',' İş listesini inceleyin; aynı kayıtlı görüntü istenirse aynı sunucu iş anahtarı kullanılır.'):'')}finally{busy=false}
 }
 const fieldsFor=(tr:Track,l:Layer):{key:keyof Layer;label:string;value:number;step:number}[]=>[
  {key:'startMS',label:t('Start (ms)','Başlangıç (ms)'),value:l.startMS,step:tr.kind==='audio'?1:quantum(d.fps)},
  {key:'durationMS',label:t('Duration (ms)','Süre (ms)'),value:l.durationMS,step:tr.kind==='audio'?1:quantum(d.fps)},
  ...((tr.kind==='video'||tr.kind==='audio')?[{key:'sourceStartMS' as const,label:t('Source start (ms)','Kaynak başlangıcı (ms)'),value:l.sourceStartMS??0,step:1}]:[]),
  {key:'fadeInMS',label:t('Fade in (ms)','Açılma (ms)'),value:l.fadeInMS??0,step:1},
  {key:'fadeOutMS',label:t('Fade out (ms)','Kapanma (ms)'),value:l.fadeOutMS??0,step:1},
  ...(tr.kind!=='audio'?[{key:'width' as const,label:t('Width','Genişlik'),value:l.width??0,step:2},{key:'height' as const,label:t('Height','Yükseklik'),value:l.height??0,step:2},{key:'scale' as const,label:t('Scale','Ölçek'),value:l.scale??1,step:.05}]:[]),
  ...MT_KEYS.filter(k=>k!=='scale'&&(tr.kind==='audio'?k==='gain':tr.kind==='video'||k!=='gain')).map(key=>({key,label:key,value:baseValue(d,l,key),step:key==='opacity'||key==='gain'?.05:1})),
  ...(tr.kind==='text'?[{key:'fontSize' as const,label:t('Font size','Yazı boyutu'),value:l.fontSize??48,step:1}]:[])
 ]
</script>

<section class="mt-panel" data-testid="multitrack-panel">
 <div class="mt-heading"><div><h2>{t('Multitrack editor','Çok kanallı video editörü')} · V{d.version}</h2><p>{t('Non-destructive timeline · Later tracks and layers appear above earlier ones.','Kaynakları değiştirmeyen timeline · Sonraki parçalar ve katmanlar önde görünür.')}</p></div><span>{d.durationMS/1000}s · {d.canvas.width}×{d.canvas.height} · {d.fps} FPS</span></div>
 <div class="mt-toolbar">
  <button class="secondary" disabled={busy||demo} onclick={reset}>{t('New','Yeni')}</button>
  <label>{t('Open project','Proje aç')}<select value={projectId} disabled={busy||!can('projects')} onchange={async e=>{const el=e.currentTarget;await open(el.value);el.value=projectId}}><option value="">{t('Choose…','Seç…')}</option>{#each projects.filter(p=>isMultitrack(p.document)) as p(p.id)}<option value={p.id}>{p.name} · r{p.revision}</option>{/each}</select></label>
  <label>{t('Name','Ad')}<input data-testid="mt-name" value={name} maxlength="180" disabled={editDisabled} onchange={e=>rename(e.currentTarget.value)}/></label>
  <button data-testid="mt-save" disabled={!canSave||busy||!!invalid||!nameOK||conflict||newerRevision||!!candidates.length||!!projectId&&!dirty} onclick={()=>save()}>{t('Save','Kaydet')}</button>
  <button class="secondary" disabled={!canSave||busy||!!invalid||!nameOK||!!candidates.length} onclick={()=>save(true)}>{t('Save copy','Kopya kaydet')}</button>
  {#if !long}<button class="secondary" data-testid="mt-upgrade-v3" disabled={editDisabled||!can(MT_V3_CAPABILITY)||!can('projects')||!!invalid||!!candidates.length} onclick={upgrade}>{t('Upgrade as V3 copy','V3 kopyasına yükselt')}</button>{/if}
  <button class="secondary" data-testid="mt-undo" disabled={editDisabled||!past.length} onclick={undo}>{t('Undo','Geri al')}</button>
  <button class="secondary" data-testid="mt-redo" disabled={editDisabled||!future.length} onclick={redo}>{t('Redo','Yinele')}</button>
  {#if projectId}<button class="secondary" disabled={busy||!can('projects')} onclick={()=>open(projectId)}>{t('Reload saved revision','Kayıtlı revizyonu yeniden aç')}</button>{/if}
  <button class="secondary" disabled={!canSave||busy||!projectId||dirty||conflict||newerRevision||recoveryHold||!!candidates.length} onclick={exportPortable}>{t('Export saved revision JSON','Kayıtlı revizyonu JSON aktar')}</button>
  <label>{t('Import independent JSON copy','Bağımsız JSON kopyası içe aktar')}<input type="file" accept=".json,application/json" disabled={editDisabled||recoveryHold||!!candidates.length} onchange={importPortable}/></label>
 </div>
 <p class="mt-muted">{projectId?'r'+revision+' · ':''}{!projectId?t('Not yet saved to Core','Henüz Core’a kaydedilmedi'):dirty?t('Unsaved changes','Kaydedilmemiş düzenlemeler'):t('Saved','Kaydedildi')}{identityChanged?' · '+t('Data identity changed: start a new project.','Veri kimliği değişti: yeni proje başlatın.'):''}</p>
 {#if newerRevision}<p role="status" class="mt-warning">{t('The known server revision or snapshot differs. Reload or save a separate copy.','Bilinen sunucu revizyonu veya içeriği farklı. Yeniden yükleyin veya ayrı kopya kaydedin.')}</p>{/if}
 {#if recoveryWarning}<p role="status" class="mt-warning">{t('Local recovery: ','Yerel kurtarma: ')}{recoveryWarning}. {t('Existing records retained.','Mevcut kayıtlar korundu.')}</p>{/if}
 {#each candidates as c(c.draft.recordId)}
  <div class="mt-recovery"><span>{t('Local recovery draft','Yerel kurtarma taslağı')} · r{c.draft.revision} · {c.draft.snapshot.name}</span><button disabled={busy||!canSave||c.action!=='restore'} onclick={()=>recover(c,'restore')}>{t('Restore','Geri yükle')}</button><button class="secondary" disabled={busy||!canSave||c.action==='identical'} onclick={()=>recover(c,'copy')}>{t('Recover as copy','Kopya olarak kurtar')}</button><button class="secondary" disabled={busy} onclick={()=>discardDraft(c)}>{t('Discard local draft','Yerel taslağı sil')}</button></div>
 {/each}
 <div class="mt-fields">
  <label>{t('Canvas width','Tuval genişliği')}<input data-testid="mt-canvas-width" type="number" min="64" max="1920" step="2" value={d.canvas.width} disabled={editDisabled} onchange={e=>numeric(e,d.canvas.width,n=>edit(p=>p.document.canvas.width=n))}/></label>
  <label>{t('Canvas height','Tuval yüksekliği')}<input type="number" min="64" max="1920" step="2" value={d.canvas.height} disabled={editDisabled} onchange={e=>numeric(e,d.canvas.height,n=>edit(p=>p.document.canvas.height=n))}/></label>
  <label>FPS<select value={d.fps} disabled={editDisabled} onchange={e=>{const el=e.currentTarget;if(!edit(p=>p.document.fps=Number(el.value)))el.value=String(d.fps)}}>{#each MT_FPS as fps}<option value={fps}>{fps}</option>{/each}</select></label>
  <label>{t('Timeline duration (ms)','Timeline süresi (ms)')}<input data-testid="mt-duration" type="number" min="100" max={limits.duration} step={quantum(d.fps)} value={d.durationMS} disabled={editDisabled} onchange={e=>numeric(e,d.durationMS,n=>edit(p=>p.document.durationMS=n))}/></label>
  <label>{t('Background','Arka plan')}<input type="color" value={d.background||'#000000'} disabled={editDisabled} onchange={e=>edit(p=>p.document.background=e.currentTarget.value)}/></label>
 </div>
 <p class="mt-muted">{t('Visual intervals use a ','Görsel aralıkların hizası: ')}{quantum(d.fps)} ms {t('grid; maximum ','adım; en fazla ')}{limits.duration/60000} {t('minutes','dakika')} / {limits.tracks} {t('tracks','parça')} / {limits.layers} {t('layers','katman')}.{#if long} {t('Simultaneous and selected-range render budgets are still limited.','Eşzamanlı ve seçili aralık render kapasiteleri sınırlıdır.')}{/if}</p>
 <div class="mt-workspace">
  <div>
   <h3>{t('Layout scrub (approximate)','Yerleşim önizlemesi (yaklaşık)')}</h3>
   <div class="mt-canvas" style:aspect-ratio={d.canvas.width+'/'+d.canvas.height} style:background={d.background||'#000000'}>
    {#each samples.filter(s=>s.kind!=='audio') as s(s.layerId)}
     <div class="mt-box" class:mt-text={s.kind==='text'} style:left={s.x/d.canvas.width*100+'%'} style:top={s.y/d.canvas.height*100+'%'} style:width={(s.layer.width??2)*s.scale/d.canvas.width*100+'%'} style:height={(s.layer.height??2)*s.scale/d.canvas.height*100+'%'} style:transform={'translate(-50%, -50%) rotate('+s.rotation+'deg)'} style:opacity={s.opacity} style:color={s.layer.color??'#e8e8ee'} style:font-size={(s.layer.fontSize??24)*s.scale/d.canvas.width*100+'cqw'}>
      {s.kind==='text'?s.layer.text:assets.find(a=>a.id===s.assetId)?.name??labelKind(s.kind)}
     </div>
    {/each}
   </div>
   <label class="mt-scrub">{t('Playhead','Oynatma başı')} · {(playhead/1000).toFixed(3)} s<input data-testid="mt-scrub" type="range" min="0" max={d.durationMS-1} step="1" value={playhead} oninput={e=>scrub(e.currentTarget.valueAsNumber)}/></label>
   {#if long}<label>{t('Exact playhead (ms)','Tam oynatma başı (ms)')}<input data-testid="mt-playhead-ms" type="number" min="0" max={d.durationMS-1} step="1" value={playhead} onchange={e=>numeric(e,playhead,scrub)}/></label>{/if}
   <p class="mt-muted">{t('Boxes show evaluated positions, opacity and approximate text. They are not decoded video frames or actual audio.','Kutular hesaplanan konum, opaklık ve yaklaşık metni gösterir. Bunlar gerçek video karesi veya ses değildir.')}</p>
  </div>
  <div>
   <h3>{t('Rendered preview','Gerçek render önizlemesi')}</h3>
   {#if long}
    <div class="mt-fields">
     <label>{t('Range start (ms)','Aralık başlangıcı (ms)')}<input data-testid="mt-range-start" type="number" min="0" max={d.durationMS-1} step={quantum(d.fps)} value={rangeStart} disabled={editDisabled} onchange={e=>numeric(e,rangeStart,n=>{rangeStart=snap(n,d.fps)})}/></label>
     <label>{t('Range end (ms, exclusive)','Aralık sonu (ms, hariç)')}<input data-testid="mt-range-end" type="number" min="1" max={d.durationMS} step={quantum(d.fps)} value={rangeEnd} disabled={editDisabled} onchange={e=>numeric(e,rangeEnd,n=>{rangeEnd=snap(n,d.fps)})}/></label>
    </div>
    <div class="mt-buttons"><button class="secondary" disabled={editDisabled} onclick={()=>{rangeStart=snap(playhead,d.fps)}}>{t('Start at playhead','Oynatma başından başlat')}</button><button class="secondary" disabled={editDisabled} onclick={()=>{rangeEnd=snap(playhead,d.fps)}}>{t('End at playhead','Oynatma başında bitir')}</button><button class="secondary" disabled={editDisabled} onclick={()=>{rangeStart=snap(viewFrom,d.fps);rangeEnd=snap(viewTo,d.fps)}}>{t('Use visible window','Görünen pencereyi kullan')}</button></div>
    {#if renderError('multitrack_export')}<p class="mt-warning" role="status">{renderError('multitrack_export')}</p>{:else if renderError('multitrack_preview')}<p class="mt-muted">{t('Preview unavailable: ','Önizleme kullanılamıyor: ')}{renderError('multitrack_preview')}</p>{/if}
   {/if}
   <div class="mt-buttons"><button data-testid="mt-preview" disabled={!canRender('multitrack_preview')} onclick={()=>queue('multitrack_preview')}>{long?t('Preview selected range','Seçili aralığı önizle'):t('Render preview','Önizlemeyi render et')}</button><button data-testid="mt-export" disabled={!canRender('multitrack_export')} onclick={()=>queue('multitrack_export')}>{long?t('Export selected range as MP4','Seçili aralığı MP4 dışa aktar'):t('Export MP4','MP4 dışa aktar')}</button></div>
   <p class="mt-muted">{long?t('Independent range MP4; preview up to 30 seconds / 64 MiB, export up to 10 minutes, subject to layer budget and verified source cadence/audio grid.','Bağımsız aralık MP4; önizleme en fazla 30 saniye / 64 MiB, dışa aktarma 10 dakika; katman kapasitesi, doğrulanmış kaynak kare ve ses hizasına bağlıdır.'):t('Preview renders the entire current timeline using the export engine; up to 30 seconds / 64 MiB.','Önizleme dışa aktarma motoruyla mevcut timeline’ın tamamını render eder; en fazla 30 saniye / 64 MiB.')}</p>
   {#if lastPreview&&previewMatch&&previewJob}<p role="status">{previewJob.state} · {previewJob.progress}% {previewJob.error??''}</p>{:else if lastPreview}<p>{t('Timeline or source snapshot changed. Render again.','Timeline veya kaynak görüntüsü değişti. Yeniden render edin.')}</p>{/if}
   {#if rendered&&active&&online&&!demo&&mediaReady}
    {#key rendered.id}
     <!-- svelte-ignore a11y_media_has_caption -->
     <video data-testid="mt-preview-video" src={api.content(rendered.id)} bind:this={previewVideo} use:releasePreview controls preload="metadata" onloadedmetadata={e=>readPreviewMetadata(e.currentTarget)} ondurationchange={e=>readPreviewMetadata(e.currentTarget)} ontimeupdate={e=>followPreviewTime(e.currentTarget)} onseeked={e=>followPreviewTime(e.currentTarget)} onended={e=>followPreviewTime(e.currentTarget)} onerror={e=>{if(e.currentTarget instanceof HTMLVideoElement)previewError(e.currentTarget)}}></video>
    {/key}
    {#if playbackWindow}
     <p class="mt-muted">{t('Rendered timeline interval','Render edilen timeline aralığı')}: {(playbackWindow.range_start_ms/1000).toFixed(3)} – {(playbackWindow.range_end_ms/1000).toFixed(3)} s ({t('end excluded','son hariç')})</p>
     <div class="mt-buttons"><label class="mt-check"><input data-testid="mt-preview-follow" type="checkbox" checked={followPreview} onchange={e=>{followPreview=e.currentTarget.checked;if(previewVideo)followPreviewTime(previewVideo)}}/>{t('Follow playback on timeline','Oynatmayı timeline üzerinde takip et')}</label><button class="secondary" data-testid="mt-preview-seek" disabled={seekTime===null} onclick={seekPreview}>{t('Seek preview to playhead','Önizlemeyi oynatma başına getir')}</button></div>
     <p class="mt-muted">{t('Playback uses the browser media clock; seek is available only inside this rendered interval when media metadata is loaded.','Oynatma tarayıcının medya saatini kullanır; konuma gitme yalnızca medya bilgisi yüklendiğinde ve render edilen aralık içinde kullanılabilir.')}</p>
    {/if}
   {:else if rendered&&!mediaReady}<p>{t('Media session unavailable. Sign in or restore media access to play.','Medya oturumu kullanılamıyor. Oynatmak için oturum açın veya medya erişimini geri yükleyin.')}</p>{:else if previewMatch&&previewJob?.state==='succeeded'}<p>{t('Waiting for matching registered output in the media catalog.','Medya kataloğunda eşleşen kayıtlı çıktı bekleniyor.')}</p>{/if}
   {#if issues.length}<details data-testid="mt-media-issues"><summary class="mt-warning">{issues.length} {t('media issues in the document','belgede medya sorunu')}</summary>
    <p class="mt-muted">{rangeMissing.length?rangeMissing.length+' '+t('intersect the render selection; range rendering is disabled.','render aralığına denk geliyor; aralık renderı devre dışı.'):t('No unavailable or incompatible layer intersects the selected range.','Eksik veya uyumsuz katman seçili aralığa denk gelmiyor.')}</p>
    {#each issues as issue(issue.layerId)}
     <p><button class="secondary" onclick={()=>showLayer(issue.layerId)}>{t('Reveal layer','Katmanı göster')} {issue.layerId}</button> · {issue.assetId} · {{missing:t('Not in loaded catalog','Yüklenen katalogda yok'),ambiguous:t('Duplicate catalog identity','Yinelenen katalog kimliği'),incompatible:t('Incompatible media','Uyumsuz medya'),fingerprint:t('Invalid media fingerprint','Geçersiz medya parmak izi')}[issue.reason]}</p>
    {/each}
   </details>{/if}
   {#if !graphicsReady}<p class="mt-warning" role="status">{t('Mapped chat graphics are unavailable or their exact assets are missing. Rendering is disabled until fixed or explicitly removed.','Eşlenmiş sohbet grafikleri kullanılamıyor veya tam görsel dosyaları eksik. Düzeltilene veya açıkça kaldırılana kadar render devre dışı.')}</p>{/if}
   {#if long}
    <div class="mt-full-export">
     <h3>{t('Whole saved project export','Kayıtlı projenin tamamını dışa aktar')}</h3>
     <p class="mt-muted">{t('Exports the entire saved V3 timeline from 0 to its end in bounded sections. The selected range does not apply. All source fingerprints and the project revision are pinned. The server verifies media, section boundaries and storage.','Kayıtlı V3 timeline’ının 0’dan sona kadar tamamını sınırlı bölümler halinde dışa aktarır. Seçili aralık kullanılmaz. Tüm kaynak parmak izleri ve proje revizyonu sabitlenir. Sunucu medya, bölüm sınırları ve disk alanını doğrular.')}</p>
     <button data-testid="mt-full-export" disabled={!canFull} onclick={queueFull}>{t('Export entire saved project as MP4','Kayıtlı projenin tamamını MP4 dışa aktar')}</button>
     {#if fullDisabledReason()}<p class="mt-muted" data-testid="mt-full-export-reason">{fullDisabledReason()}</p>{:else if fullPayload}<p class="mt-muted">r{fullPayload.project_revision} · {d.durationMS/1000} s · {fullPayload.source_pins.length} {t('sources','kaynak')}{fullPayload.chat?' · '+t('archived chat included','arşiv sohbeti dahil'):''}</p>{/if}
     {#if fullJob}
      <div role="status" data-testid="mt-full-export-status">
       <p>{fullJobCurrent?t('Whole export','Tam dışa aktarma'):t('Previous snapshot export','Önceki görüntünün dışa aktarımı')} · {fullJob.state} · {fullJob.progress}%{fullJob.cancel_requested?' · '+t('Cancellation requested','İptal istendi'):''}</p>
       {#if Number.isFinite(fullJob.progress)&&fullJob.progress>=0&&fullJob.progress<=100}<progress aria-label={t('Whole export progress','Tam dışa aktarma ilerlemesi')} data-testid="mt-full-export-progress" max="100" value={fullJob.progress}></progress>{/if}
       {#if fullJob.error}<p class="mt-warning">{fullJob.error}</p>{/if}
       <p class="mt-muted">{t('Job','İş')} {fullJob.id} · {t('Last reported server state. Inspect the Jobs list for recovery or cancellation.','Sunucunun son bildirdiği durum. Kurtarma veya iptal için İşler listesini inceleyin.')}</p>
       <button class="secondary" disabled={!active||!online||checkpointLoading||!instanceId||identityChanged} onclick={()=>checkpointRefresh++}>{t('Refresh durable checkpoint','Kalıcı kontrol noktasını yenile')}</button>
       {#if checkpointLoading}<p class="mt-muted">{t('Reading checkpoint…','Kontrol noktası okunuyor…')}</p>
       {:else if checkpointError}<p class="mt-warning">{t('Checkpoint not confirmed: ','Kontrol noktası doğrulanmadı: ')}{checkpointError}</p>
       {:else if checkpoint?.job_id===fullJob.id}
        <div data-testid="mt-full-checkpoint">
         {#if checkpoint.initialized}
          <p>{checkpoint.completed_sections}/{checkpoint.section_count} {t('durable section receipts','kalıcı bölüm kaydı')} · {checkpoint.through_ms}/{checkpoint.duration_ms} ms · {checkpoint.staged_bytes.toLocaleString()} B</p>
          <progress aria-label={t('Durable section receipts','Kalıcı bölüm kayıtları')} max={checkpoint.section_count} value={checkpoint.completed_sections}></progress>
          <p class="mt-muted">{t('Plan SHA-256','Plan SHA-256')}: {checkpoint.plan_sha256}</p>
          <p class="mt-muted">{checkpoint.final_proof?t('Final proof recorded. Publication and current file integrity are separate checks.','Final kanıtı kaydedildi. Yayım ve mevcut dosya bütünlüğü ayrı doğrulamalardır.'):t('No final proof recorded.','Final kanıtı kaydedilmedi.')}</p>
         {:else}<p class="mt-muted">{t('No initialized durable checkpoint was reported.','Başlatılmış kalıcı kontrol noktası bildirilmedi.')}</p>{/if}
         <p class="mt-muted">{t('Checkpoint state','Kontrol noktası durumu')}: {checkpoint.state}</p>
        </div>
       {/if}
      </div>
     {/if}
    </div>
   {/if}
  </div>
 </div>
 <div class="mt-toolbar">
  <label>{t('Track type','Parça türü')}<select data-testid="mt-track-kind" value={addKind} disabled={editDisabled} onchange={e=>{addKind=e.currentTarget.value as TrackKind;addAsset=''}}>{#each MT_KINDS as kind}<option value={kind}>{labelKind(kind)}</option>{/each}</select></label>
  {#if addKind!=='text'}<label>{t('Source','Kaynak')}<select data-testid="mt-track-source" value={addAsset||addAssets[0]?.id||''} disabled={editDisabled} onchange={e=>addAsset=e.currentTarget.value}>{#each addAssets as a(a.id)}<option value={a.id}>{a.name}</option>{/each}</select></label>{/if}
  <button data-testid="mt-add-track" disabled={editDisabled||d.tracks.length>=limits.tracks||addKind!=='text'&&!addAssets.length} onclick={addTrack}>{t('Add track','Parça ekle')}</button>
  <label>{t('Find and reveal layer','Katmanı bul ve göster')}<select data-testid="mt-reveal-layer" value={selected} onchange={e=>showLayer(e.currentTarget.value)}>{#each d.tracks as tr,i(tr.id)}<optgroup label={(i+1)+'. '+labelKind(tr.kind)}>{#each tr.layers as l(l.id)}<option value={l.id}>{layerLabel(tr,l)} · {l.startMS} ms</option>{/each}</optgroup>{/each}</select></label>
  <button class="secondary" disabled={!selectedLayer} onclick={()=>showLayer(selected)}>{t('Reveal selection','Seçimi göster')}</button>
 </div>
 <div class="mt-toolbar mt-selection" aria-label={t('Clip selection controls','Klip seçim kontrolleri')}>
  <label class="mt-check"><input type="checkbox" bind:checked={multiSelect} disabled={editDisabled}/>{t('Multi-select clips','Birden fazla klip seç')}</label>
  <label class="mt-check"><input type="checkbox" bind:checked={snapEdges} disabled={editDisabled}/>{t('Snap group edges to nearby clip boundaries (250 ms)','Grup kenarlarını yakın klip sınırlarına hizala (250 ms)')}</label>
  <span role="status">{selection.length} {t('selected','seçili')} · {locked.length} {t('locked in session','oturumda kilitli')}</span>
  <button class="secondary" disabled={editDisabled||!selection.length} onclick={toggleLock}>{selection.length&&selection.every(id=>locked.includes(id))?t('Unlock selection','Seçimin kilidini aç'):t('Lock selection','Seçimi kilitle')}</button>
  <button class="secondary" disabled={groupEditDisabled} onclick={duplicateGroup}>{t('Duplicate selection at playhead','Seçimi oynatma başında çoğalt')}</button>
  <button class="secondary" disabled={groupEditDisabled} onclick={()=>moveGroup(playhead)}>{t('Move selection to playhead','Seçimi oynatma başına taşı')}</button>
  <button class="secondary" disabled={groupEditDisabled} onclick={()=>moveGroup(selectionStart-selectionGrid,false)}>{t('Nudge selection earlier','Seçimi bir adım önceye taşı')}</button>
  <button class="secondary" disabled={groupEditDisabled} onclick={()=>moveGroup(selectionStart+selectionGrid,false)}>{t('Nudge selection later','Seçimi bir adım sonraya taşı')}</button>
  <button class="secondary" disabled={groupEditDisabled} onclick={deleteGroup}>{t('Remove selection','Seçimi sil')}</button>
 </div>
 <p class="mt-muted">{t('Enable multi-select and activate clips to toggle them, including across windows. Drag and inspector edits require one clip. Arrow keys nudge, Delete removes, Ctrl/⌘+Z or Ctrl/⌘+Shift+Z undo/redo when a clip has focus. Locks and selection are session-only; they do not change rendering or persist on reopen. Audio and mapped chat move only when explicitly edited; grouped clips retain relative offsets.','Çoklu seçimi açıp kliplere basarak seçimi değiştirin; farklı pencerelerde de seçebilirsiniz. Sürükleme ve denetçi düzenlemeleri tek klip gerektirir. Klip odaktayken oklar taşır, Delete siler, Ctrl/⌘+Z veya Ctrl/⌘+Shift+Z geri alır/yineler. Kilitler ve seçim oturuma özeldir; renderı değiştirmez ve yeniden açıldığında korunmaz. Ses ve eşlenmiş sohbet yalnızca açıkça düzenlendiğinde taşınır; gruplu klipler göreli konumlarını korur.')}</p>
 {#if long}
  <div class="mt-toolbar">
   <label>{t('Visible start (ms)','Görünen başlangıç (ms)')}<input data-testid="mt-viewport-start" type="number" min="0" max={Math.max(0,d.durationMS-viewLength)} step={quantum(d.fps)} value={viewFrom} onchange={e=>numeric(e,viewFrom,setView)}/></label>
   <label>{t('Window size','Pencere boyutu')}<select data-testid="mt-viewport-span" value={viewSpan} onchange={e=>{viewSpan=Number(e.currentTarget.value);rowPages={}}}>{#each [5000,30000,60000,300000,600000] as span}<option value={span}>{span/1000} s</option>{/each}</select></label>
   <button class="secondary" disabled={viewFrom===0} onclick={()=>setView(viewFrom-viewLength)}>{t('Previous window','Önceki pencere')}</button>
   <button class="secondary" disabled={viewTo>=d.durationMS} onclick={()=>setView(viewTo)}>{t('Next window','Sonraki pencere')}</button>
   <button class="secondary" onclick={showPlayhead}>{t('Show playhead','Oynatma başını göster')}</button>
  </div>
  <p class="mt-muted">{t('Only intersecting layers are displayed; four rows per track at a time.','Yalnızca kesişen katmanlar gösterilir; her parçada aynı anda dört satır.')}</p>
 {/if}
 <div class="mt-timeline" data-testid="mt-timeline">
  <div class="mt-ruler"><span>{viewFrom/1000}s</span><span>{(viewFrom+viewLength/2)/1000}s</span><span>{viewTo/1000}s</span></div>
  {#each d.tracks as tr,i(tr.id)}
   {@const page=viewPage(tr)}
   <div class="mt-track">
    <div class="mt-track-controls" role="presentation" ondragover={e=>allowDrop(e,tr,'track')} ondrop={e=>trackDrop(e,tr)}><strong>{i+1}. {labelKind(tr.kind)}</strong><div class="mt-buttons">
     <button class="secondary mt-drag" data-testid="mt-track-drag" aria-label={t('Drag to reorder track','Parçayı sürükleyerek sırala')} title={t('Drag to reorder track','Parçayı sürükleyerek sırala')} draggable={!editDisabled} disabled={editDisabled} ondragstart={e=>beginTrackDrag(e,tr)} ondragend={()=>drag=null}>↕</button>
     <button class="secondary" aria-label={t('Move track earlier','Parçayı önceye al')} disabled={editDisabled||i===0} onclick={()=>moveTrack(tr.id,-1)}>↑</button>
     <button class="secondary" aria-label={t('Move track later','Parçayı sonraya al')} disabled={editDisabled||i===d.tracks.length-1} onclick={()=>moveTrack(tr.id,1)}>↓</button>
     <button class="secondary" data-testid="mt-add-layer" disabled={editDisabled||tr.kind!=='text'&&!eligibleMediaAssets(assets,tr.kind).length} onclick={()=>addLayer(tr)}>+ {t('Layer','Katman')}</button>
     {#if long&&page.pages>1}<button class="secondary" disabled={page.index===0} onclick={()=>rowPages[tr.id]=page.index-1} aria-label={t('Previous layer rows','Önceki katman satırları')}>‹</button><span>{page.index+1}/{page.pages} · {page.total}</span><button class="secondary" disabled={page.index===page.pages-1} onclick={()=>rowPages[tr.id]=page.index+1} aria-label={t('Next layer rows','Sonraki katman satırları')}>›</button>{/if}
     <button class="secondary" disabled={editDisabled||tr.layers.some(l=>locked.includes(l.id))} onclick={()=>removeTrack(tr.id)}>{t('Remove','Sil')}</button>
    </div></div>
    <div class="mt-lane" role="presentation" ondragover={e=>allowDrop(e,tr,'clip')} ondrop={e=>clipDrop(e,tr)}>
     {#each page.layers as l(l.id)}
      <div class="mt-lane-row"><button class:selected={selection.includes(l.id)} class:locked={locked.includes(l.id)} class="mt-clip" data-testid="mt-layer" aria-pressed={selection.includes(l.id)} aria-label={layerLabel(tr,l)+' · '+l.startMS+' ms · '+l.durationMS+' ms'+(locked.includes(l.id)?' · '+t('Locked','Kilitli'):'')} title={layerLabel(tr,l)} style:left={clipLeft(l)+'%'} style:width={clipWidth(l)+'%'} draggable={!editDisabled&&!locked.includes(l.id)&&selection.length<=1&&!multiSelect} ondragstart={e=>beginClipDrag(e,tr,l)} ondragend={()=>drag=null} onclick={e=>select(l.id,multiSelect||e.ctrlKey||e.metaKey)} onkeydown={e=>clipKeys(e,l.id)}>{locked.includes(l.id)?'🔒 ':''}{layerLabel(tr,l)}</button>{#if playhead>=viewFrom&&playhead<viewTo}<span class="mt-playline" style:left={(playhead-viewFrom)/viewLength*100+'%'}></span>{/if}</div>
     {:else}
      <div class="mt-lane-row mt-muted">{t('No layers in this window','Bu pencerede katman yok')}</div>
     {/each}
    </div>
   </div>
  {/each}
 </div>
 {#if selectedTrack&&selectedLayer}
  {@const tr=selectedTrack}
  {@const l=selectedLayer}
  <div class="mt-inspector" data-testid="mt-inspector">
   <h3>{t('Selected layer','Seçili katman')} · {layerLabel(tr,l)}</h3>
   {#if selection.length>1||selectionLocked}<p class="mt-muted" role="status">{selection.length>1?t('Select one unlocked clip for inspector edits.','Denetçi düzenlemeleri için tek kilitsiz klip seçin.'):t('Unlock this clip to edit it.','Düzenlemek için klibin kilidini açın.')}</p>{/if}
   <div class="mt-buttons">
    <button class="secondary" disabled={layerEditDisabled} onclick={()=>moveLayer(-1)}>{t('Move behind','Arkaya al')}</button>
    <button class="secondary" disabled={layerEditDisabled} onclick={()=>moveLayer(1)}>{t('Move in front','Öne al')}</button>
    <button class="secondary" data-testid="mt-move" disabled={layerEditDisabled} onclick={()=>moveSelectedTo(tr.id,playhead)}>{t('Move to playhead','Oynatma başına taşı')}</button>
    <button class="secondary" disabled={layerEditDisabled||l.startMS<(tr.kind==='audio'?1:quantum(d.fps))} onclick={()=>moveSelectedTo(tr.id,l.startMS-(tr.kind==='audio'?1:quantum(d.fps)),false)}>{t('Nudge earlier','Bir adım önceye taşı')}</button>
    <button class="secondary" disabled={layerEditDisabled||l.startMS+l.durationMS+(tr.kind==='audio'?1:quantum(d.fps))>d.durationMS} onclick={()=>moveSelectedTo(tr.id,l.startMS+(tr.kind==='audio'?1:quantum(d.fps)),false)}>{t('Nudge later','Bir adım sonraya taşı')}</button>
    {#if d.tracks.some(x=>x.id!==tr.id&&x.kind===tr.kind)}
     <label>{t('Destination track (same kind)','Hedef parça (aynı tür)')}<select data-testid="mt-move-track" value={compatibleTarget?.id??''} disabled={layerEditDisabled} onchange={e=>moveTarget=e.currentTarget.value}><option value="">{t('Choose…','Seç…')}</option>{#each d.tracks as dest,i(dest.id)}{#if dest.id!==tr.id&&dest.kind===tr.kind}<option value={dest.id}>{i+1}. {labelKind(dest.kind)}</option>{/if}{/each}</select></label>
     <button class="secondary" data-testid="mt-move-track-apply" disabled={layerEditDisabled||!compatibleTarget} onclick={()=>{if(compatibleTarget){moveSelectedTo(compatibleTarget.id,l.startMS,false);moveTarget=''}}}>{t('Move to destination track','Hedef parçaya taşı')}</button>
    {/if}
    <button class="secondary" data-testid="mt-split" disabled={layerEditDisabled} onclick={split}>{t('Split at playhead','Oynatma başında böl')}</button>
    <button class="secondary" data-testid="mt-trim-start" disabled={layerEditDisabled} onclick={()=>trim('start')}>{t('Trim start to playhead','Başlangıcı oynatma başına kırp')}</button>
    <button class="secondary" data-testid="mt-trim-end" disabled={layerEditDisabled} onclick={()=>trim('end')}>{t('Trim end to playhead','Sonu oynatma başına kırp')}</button>
    <button class="secondary" disabled={layerEditDisabled} onclick={deleteGroup}>{t('Remove layer','Katmanı sil')}</button>
   </div>
   {#if tr.kind==='text'}<label>{t('Text','Metin')}<textarea data-testid="mt-text" rows="2" maxlength="512" value={l.text??''} disabled={layerEditDisabled} onchange={e=>textLayer(e,'text',l.text??'')}></textarea></label><label>{t('Text color','Metin rengi')}<input type="color" value={l.color??'#ffffff'} disabled={layerEditDisabled} onchange={e=>textLayer(e,'color',l.color??'#ffffff')}/></label>
   {:else}<label>{t('Media source (explicit replacement)','Medya kaynağı (açık değiştirme)')}<select value={l.assetId??''} disabled={layerEditDisabled||!sourceChoices.length} onchange={replaceSource}>{#if !sourceChoices.some(a=>a.id===l.assetId)}<option value={l.assetId}>{t('Unavailable in loaded catalog','Yüklenen katalogda kullanılamıyor')} · {l.assetId}</option>{/if}{#each sourceChoices as a(a.id)}<option value={a.id}>{a.name} · {a.id.slice(0,8)}</option>{/each}</select></label><p class="mt-muted">{t('Replacement uses an exact selected catalog ID; timing is retained. Media duration is checked by Core on rendering.','Değiştirme kesin seçili katalog kimliğini kullanır; zamanlama korunur. Medya süresi render sırasında Core tarafından kontrol edilir.')}</p>{/if}
   <div class="mt-fields">{#each fieldsFor(tr,l) as f(f.key)}<label>{f.label}<input data-testid={'mt-field-'+f.key} type="number" step={f.step} value={f.value} disabled={layerEditDisabled} onchange={e=>numLayer(e,f.key,f.value)}/></label>{/each}</div>
   <h4>{t('Keyframes (layer-local time)','Keyframe (katman yerel zamanı)')}</h4>
   <div class="mt-buttons"><label>{t('Property','Özellik')}<select data-testid="mt-key-property" value={kprop} disabled={layerEditDisabled} onchange={e=>kprop=e.currentTarget.value as KeyProperty}>{#each properties as k}<option value={k}>{k}</option>{/each}</select></label>
   <button class="secondary" data-testid="mt-add-key" disabled={layerEditDisabled||selectedKeys.length>=8} onclick={addKey}>{t('Add key at playhead','Oynatma başına key ekle')}</button></div>
   {#each selectedKeys as k,i(k.timeMS)}
    <div class="mt-key"><label>{t('Time (ms)','Zaman (ms)')}<input type="number" min="0" max={l.durationMS} value={k.timeMS} disabled={layerEditDisabled} onchange={e=>numeric(e,k.timeMS,n=>setKey(i,'timeMS',n))}/></label><label>{t('Value','Değer')}<input type="number" step="any" min={keyBounds[kprop][0]} max={keyBounds[kprop][1]} value={k.value} disabled={layerEditDisabled} onchange={e=>numeric(e,k.value,n=>setKey(i,'value',n))}/></label><button class="secondary" onclick={()=>seekKey(k.timeMS)}>{t('Seek to key','Key konumuna git')}</button><button class="secondary" disabled={layerEditDisabled} onclick={()=>moveKeyToPlayhead(i)}>{t('Move key to playhead','Key’i oynatma başına taşı')}</button><button class="secondary" disabled={layerEditDisabled} onclick={()=>deleteKey(i)}>{t('Remove key','Key sil')}</button></div>
   {/each}
   <p class="mt-muted">{long?t('Linear interpolation, including scale. Overlap layers and use fades for transitions. Split and trim preserve keyframes and complete fade ramps; cuts through ramps are rejected.','Ölçek dahil doğrusal interpolasyon. Geçiş için katmanları örtüştürün ve fade kullanın. Bölme ve kırpma keyframe değerlerini ve tam fade rampalarını korur; rampaların içindeki kesimler reddedilir.'):t('Linear interpolation; scale is static. Overlap layers and use fades for transitions. Split and trim preserve keyframes; clips with fades are rejected.','Doğrusal interpolasyon; ölçek sabittir. Geçiş için katmanları örtüştürün ve fade kullanın. Bölme ve kırpma keyframe değerlerini korur; fade içeren klipler reddedilir.')}</p>
  </div>
 {/if}
 <details class="mt-chat">
  <summary>{t('Mapped archived chat','Eşlenmiş arşiv sohbeti')} {project.chat?'✓':''}</summary>
  <p class="mt-muted">{t('Only locally observed messages; coverage is unknown. Enter a timezone-qualified timestamp. The chat is burned above the timeline.','Yalnızca yerel olarak gözlenen mesajlar; kapsam bilinmiyor. Saat dilimi içeren zaman girin. Sohbet timeline üzerine render edilir.')}</p>
  <div class="mt-fields">
   <label>{t('Channel','Kanal')}<input bind:value={chatChannel} placeholder="channel" maxlength="25" disabled={editDisabled}/></label>
   <label>{t('Archive start (ISO timestamp)','Arşiv başlangıcı (ISO zaman)')}<input bind:value={chatStart} placeholder="2026-12-10T12:00:00Z" disabled={editDisabled}/></label>
   <label>{t('Timeline offset (ms)','Timeline başlangıcı (ms)')}<input type="number" bind:value={chatOffset} min="0" disabled={editDisabled}/></label>
   <label>{t('Archive duration (ms)','Arşiv süresi (ms)')}<input type="number" bind:value={chatDuration} min="10" disabled={editDisabled}/></label>
   <label>{t('Username (literal)','Kullanıcı adı (tam eşleşme)')}<input bind:value={chatUsername} disabled={editDisabled}/></label>
   <label>{t('Text contains','Metin içerir')}<input bind:value={chatText} disabled={editDisabled}/></label>
  </div>
  <button class="secondary" disabled={editDisabled||!can('multitrack_chat')} onclick={applyChat}>{t('Apply chat mapping','Sohbet eşlemesini uygula')}</button>
  <button class="secondary" disabled={editDisabled||!project.chat} onclick={()=>{if(edit(p=>delete p.chat))loadChatFields()}}>{t('Remove chat','Sohbeti kaldır')}</button>
  {#if project.chat}<p>{project.chat.channel} · {project.chat.mapping.archive_start} – {project.chat.mapping.archive_end} · +{project.chat.mapping.timeline_start_ms} ms</p>{/if}
  {#if long&&project.chat}
   <h4>{t('Local badge / emote graphics','Yerel rozet / ifade grafikleri')}</h4>
   <p class="mt-muted">{t('Optional exact metadata-ID mappings to local catalog PNG/JPEG images (up to 2 MiB, server checks dimensions and SHA-256). No network lookup or historical coverage claim. Unmapped messages retain text fallback.','Metadata kimliğine tam eşlenen isteğe bağlı yerel katalog PNG/JPEG görselleri (en fazla 2 MiB; sunucu boyutları ve SHA-256 değerini doğrular). Ağdan arama veya tarihsel kapsam iddiası yoktur. Eşlenmeyen mesajlar metin olarak kalır.')}</p>
   {#if !can(MT_CHAT_GRAPHICS)}<p class="mt-muted">{t('Graphic rendering is unavailable in this installation. Existing mappings are preserved until explicitly removed.','Bu kurulumda grafik renderı kullanılamıyor. Mevcut eşlemeler açıkça kaldırılana kadar korunur.')}</p>{/if}
   {#each project.chat.graphics?.mappings??[] as mapping(mapping.kind+':'+mapping.metadata_id)}
    <div class="mt-recovery" data-testid="mt-chat-graphic-mapping">
     <div><strong>{mapping.kind} · {mapping.metadata_id} · {mapping.width_px}×{mapping.height_px}</strong><p class="mt-muted">{assets.find(a=>a.id===mapping.asset_id)?.name??mapping.asset_id} · SHA-256: {mapping.sha256}</p>
      {#if graphicsIssues.some(m=>m.kind===mapping.kind&&m.metadata_id===mapping.metadata_id)}<p class="mt-warning">{t('Exact image missing, changed or incompatible.','Tam görsel eksik, değişmiş veya uyumsuz.')}</p>{/if}
     </div><button class="secondary" disabled={editDisabled} onclick={()=>removeGraphic(mapping.kind,mapping.metadata_id)}>{t('Remove mapping','Eşlemeyi kaldır')}</button>
    </div>
   {/each}
   {#if can(MT_CHAT_GRAPHICS)}
    <div class="mt-fields">
     <label>{t('Chat panel width (px)','Sohbet paneli genişliği (px)')}<input type="number" min="1" max={d.canvas.width-project.chat.template.x} value={project.chat.template.width} disabled={editDisabled} onchange={e=>numeric(e,project.chat!.template.width,n=>edit(p=>p.chat!.template.width=n))}/></label>
     <label>{t('Graphic kind','Grafik türü')}<select bind:value={graphicKind} disabled={editDisabled}><option value="emote">{t('Emote','İfade')}</option><option value="badge">{t('Badge','Rozet')}</option></select></label>
     <label>{t('Exact metadata ID','Tam metadata kimliği')}<input bind:value={graphicMetadata} maxlength="64" disabled={editDisabled}/></label>
     <label>{t('Local image','Yerel görsel')}<select bind:value={graphicAssetId} disabled={editDisabled}><option value="">{t('Choose…','Seç…')}</option>{#each availableGraphics as a(a.id)}<option value={a.id}>{a.name} · {a.bytes} B</option>{/each}</select></label>
     <label>{t('Width (px)','Genişlik (px)')}<input type="number" min="8" max="48" bind:value={graphicWidth} disabled={editDisabled}/></label>
     <label>{t('Height (px)','Yükseklik (px)')}<input type="number" min="8" max="48" bind:value={graphicHeight} disabled={editDisabled}/></label>
    </div>
    {#if selectedGraphic}<p class="mt-muted">SHA-256: {selectedGraphic.sha256}</p>{/if}
    <button class="secondary" data-testid="mt-chat-add-graphic" disabled={editDisabled||!selectedGraphic||!graphicMetadata||!Number.isSafeInteger(graphicWidth)||!Number.isSafeInteger(graphicHeight)||(project.chat.graphics?.mappings.length??0)>=MT_GRAPHIC_LIMIT} onclick={addGraphic}>{t('Add exact local mapping','Tam yerel eşlemeyi ekle')}</button>
   {/if}
  {/if}
 </details>
 {#if invalid}<p class="mt-warning" role="status">{t('Invalid timeline: ','Geçersiz timeline: ')}{invalid}</p>{/if}
 {#if note}<p role="status" class="mt-note">{note}</p>{/if}
</section>

<style>
 .mt-panel{display:grid;gap:16px;padding:16px;min-width:0}
 .mt-heading{display:flex;justify-content:space-between;align-items:flex-start;gap:12px;flex-wrap:wrap}
 .mt-heading h2,.mt-heading p,.mt-panel h3,.mt-panel h4{margin:0}
 .mt-heading p,.mt-muted{font-size:.85rem;opacity:.78;margin:4px 0}
 .mt-toolbar,.mt-buttons,.mt-key,.mt-recovery{display:flex;gap:8px;align-items:end;flex-wrap:wrap}
 .mt-fields{display:grid;grid-template-columns:repeat(auto-fit,minmax(130px,1fr));gap:8px}
 .mt-panel label{display:grid;gap:4px;font-size:.85rem;min-width:0}
 .mt-panel input,.mt-panel textarea,.mt-panel select{width:100%;min-width:0;box-sizing:border-box}
 .mt-panel button{white-space:normal}
 .mt-full-export{display:grid;gap:6px;margin-top:16px;padding-top:12px;border-top:1px solid currentColor}
 .mt-full-export button{justify-self:start}
 .mt-full-export progress{width:100%}
 .mt-workspace{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(100%,300px),1fr));gap:16px}
 .mt-workspace>div{min-width:0;display:grid;gap:8px;align-content:start}
 .mt-workspace video,.mt-canvas{width:100%;max-height:380px;background:#101018;border:1px solid var(--border,#555);border-radius:8px}
 .mt-canvas{position:relative;overflow:hidden;container-type:inline-size}
 .mt-box{position:absolute;display:flex;align-items:center;justify-content:center;text-align:center;overflow:hidden;border:1px solid #a2b4d3;background:#415775bb;box-sizing:border-box;white-space:pre-wrap;overflow-wrap:anywhere}
 .mt-box.mt-text{border:none;background:transparent}
 .mt-timeline{display:grid;gap:7px;border:1px solid var(--border,#555);padding:10px;border-radius:8px}
 .mt-ruler{display:flex;justify-content:space-between;opacity:.75;font-size:.8rem}
 .mt-track{display:grid;gap:5px}
 .mt-track-controls{display:flex;align-items:center;gap:8px;justify-content:space-between;flex-wrap:wrap}
 .mt-track-controls button{font-size:.78rem;padding:4px 8px}
 .mt-lane{background:#1e2530;border-radius:5px;overflow:hidden}
 .mt-lane-row{position:relative;height:31px;margin:2px 0}
 .mt-clip{position:absolute;top:1px;bottom:1px;min-width:2px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap!important;padding:2px 5px;text-align:left;font-size:.8rem;background:#486887;color:white;border:1px solid #9ab3d1;border-radius:4px}
 .mt-drag[draggable=true],.mt-clip[draggable=true]{cursor:grab}
 .mt-clip.selected{border:2px solid #ffd272;background:#5b4a2d}
 .mt-clip.locked{border-style:dashed}
 .mt-check{display:flex;align-items:center;gap:6px}
 .mt-check input{width:auto}
 .mt-selection{flex-wrap:wrap}
 .mt-playline{position:absolute;top:0;bottom:0;width:2px;background:#e99f62;pointer-events:none}
 .mt-inspector,.mt-chat,.mt-recovery{display:grid;gap:10px;border:1px solid var(--border,#555);border-radius:8px;padding:12px}
 .mt-chat summary{cursor:pointer;margin-bottom:8px}
 .mt-chat button{margin-top:8px}
 .mt-recovery{display:flex}
 .mt-warning,.mt-note{overflow-wrap:anywhere;font-size:.9rem}
 .mt-warning{color:#e4a75f}
</style>
