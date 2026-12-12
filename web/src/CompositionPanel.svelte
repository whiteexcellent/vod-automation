<script lang="ts">
 import {tick,untrack} from 'svelte'
 import {api} from './api'
 import {adminSession} from './admin-session.ts'
 import type {Asset,Health,Project} from './api'
 import {blankClip,blankComposition,cloneComposition,isCompositionProject,readComposition,validComposition,compositionDuration,compositionTimeAt,captureCompositionEdit,compositionSignature,validCompositionName,compositionCopyName,acknowledgeCompositionSave,shouldAutosaveComposition,compositionMetadataIssues,splitCompositionClip,moveCompositionClip,MAX_COMPOSITION_CLIPS,rebindCompositionMedia,compositionMediaProof,compositionSequenceProof,compositionPreviewBoundary} from './composition'
 import type {CompositionDocument,CompositionEdit,CompositionMediaMetadata,CompositionMediaTarget,Layer} from './composition'
 import {eligibleMediaAssets} from './multitrack'
 import {browserProjectDraftStorage,chooseProjectDraft,clearProjectDraft,PROJECT_DRAFT_PREFIX,projectSnapshotsEqual,readProjectDrafts,writeProjectDraft} from './project-recovery'
 import type {ProjectDraft,ProjectSnapshot,RecoveryCandidate,RecoveryScope} from './project-recovery'
 let {lang,active,online,demo,health,dataId='',assets,projects,submitting,submit,onSaved}:{
 lang:'tr'|'en';active:boolean;online:boolean;demo:boolean;health:Health|null;dataId?:string;assets:Asset[];projects:Project[];submitting:boolean;submit:(kind:'composition_export',payload:unknown)=>Promise<void>;onSaved:(p:Project)=>void
 }=$props()
 const t=(en:string,tr:string)=>lang==='tr'?tr:en
 let admin=$state(adminSession.view())
 $effect(()=>adminSession.subscribe(v=>admin=v))
 const mediaReady=$derived(admin.mode==='legacy'||admin.mode==='authenticated'&&admin.mediaReady)
 const can=(key:string)=>!demo&&online&&health?.capabilities[key]?.available===true
 const videos=$derived(eligibleMediaAssets(assets,'video'))
 const images=$derived(eligibleMediaAssets(assets,'image'))
 const audio=$derived(eligibleMediaAssets(assets,'audio'))
 let d=$state<CompositionDocument>(blankComposition())
 let past=$state<CompositionEdit[]>([]),future=$state<CompositionEdit[]>([])
 let name=$state('Composition'),projectID=$state(''),revision=$state(0),saved=$state(compositionSignature('Composition',blankComposition()))
 let busy=$state(false),loading=$state(false),conflict=$state(false),saveFailed=$state(false),numericDraft=$state(false),note=$state('')
 const liveDataId=$derived(dataId||health?.data_id||'')
 let projectDataId=$state('')
 let baseSnapshot=$state.raw<ProjectSnapshot<'composition'>|null>(null)
 let ownedDraft:ProjectDraft<'composition'>|undefined
 let recoveryCandidates=$state.raw<RecoveryCandidate<'composition'>[]>([])
 let recoveryHold=$state(false),recoveryReadWarning=$state(''),recoveryWriteWarning=$state('')
 const recoveryPending=$derived(recoveryCandidates.length>0)
 const identityChanged=$derived(!!projectID&&!!liveDataId&&projectDataId!==liveDataId)
 const canSaveProject=$derived(can('projects')&&!!liveDataId&&(!projectID||projectDataId===liveDataId))
 let video=$state<HTMLVideoElement>(),playMS=$state(0),mediaEpoch=$state(0)
 let selected=$state(0)
 let playback=$state<{mode:'range'|'sequence';token:number;pending:'metadata'|'seek'|false;proof:string}|null>(null),playToken=0
 let textEditGroup:number|undefined
 let metadataByProof=$state<Record<string,CompositionMediaMetadata>>({})
 const metadata=$derived(Object.fromEntries(videos.flatMap(a=>{const m=metadataByProof[compositionMediaProof(liveDataId,a)];return m?[[a.id,m] as const]:[]})))
 const currentClip=$derived(d.clips[Math.min(selected,d.clips.length-1)])
 const currentMediaProof=$derived(compositionMediaProof(liveDataId,videos.find(a=>a.id===currentClip.assetId)))
 const duration=$derived(compositionDuration(d))
 const sourceDuration=$derived(metadata[currentClip.assetId]?.durationMS||0)
 const signature=$derived(compositionSignature(name,d))
 const dirty=$derived(signature!==saved)
 const structurallyValid=$derived(validComposition(d))
 const validSave=$derived(structurallyValid&&validCompositionName(name))
 const metadataIssues=$derived(structurallyValid?compositionMetadataIssues(d,metadata):[])
 const missingAssets=$derived(!d.clips.every(c=>videos.some(a=>a.id===c.assetId))||d.layers.some(l=>l.kind==='image'&&!images.some(a=>a.id===l.assetId))||!!d.soundtrack&&!audio.some(a=>a.id===d.soundtrack?.assetId))
 const unsupported=$derived(d.clips.length>1&&!can('composition_multiclip')||d.layers.some(l=>!can(l.kind==='text'?'composition_text':'composition_image'))||!!d.soundtrack&&!can('composition_soundtrack'))
 const validMedia=$derived(structurallyValid&&!missingAssets&&!unsupported&&!metadataIssues.length)
 const valid=$derived(validMedia&&validCompositionName(name,180))
 function stopPreview(){playToken++;playback=null;video?.pause()}
 function selectClip(i:number){if(i<0||i>=d.clips.length)return;stopPreview();if(i!==selected){playMS=0;selected=i}}
 function replaceDocument(next:CompositionDocument,i:number,forceReset=false){
  const nextIndex=Math.min(Math.max(0,i),next.clips.length-1)
  const resetPosition=forceReset||selected!==nextIndex||currentClip.assetId!==next.clips[nextIndex].assetId
  stopPreview();d=next;selected=nextIndex
  if(resetPosition){playMS=0;mediaEpoch++}
 }
 function commit(edit:(x:CompositionDocument)=>void,nextSelection=selected,options?:{textGroup?:number;resetPreview?:boolean}){
  if(loading||demo)return
  const next=cloneComposition(d);edit(next);if(JSON.stringify(next)===JSON.stringify(d))return
  if(options?.textGroup===undefined||options.textGroup!==textEditGroup)past=[...past.slice(-29),captureCompositionEdit(d,selected)]
  textEditGroup=options?.textGroup;future=[];replaceDocument(next,nextSelection,options?.resetPreview)
 }
 function restoreEdit(entry:CompositionEdit){
  const next=cloneComposition(entry.document),clip=next.clips[entry.selected]
  textEditGroup=undefined;replaceDocument(next,entry.selected,clip.startMS!==currentClip.startMS||clip.endMS!==currentClip.endMS)
 }
 function undo(){if(!past.length||loading||demo)return;const entry=past[past.length-1];future=[captureCompositionEdit(d,selected),...future.slice(0,29)];past=past.slice(0,-1);restoreEdit(entry)}
 function redo(){if(!future.length||loading||demo)return;const entry=future[0];past=[...past.slice(-29),captureCompositionEdit(d,selected)];future=future.slice(1);restoreEdit(entry)}
 function finishTextEdit(){textEditGroup=undefined}
 function changeNumber(e:Event,previous:number,apply:(n:number)=>void){
  numericDraft=false
  const input=e.currentTarget as HTMLInputElement,n=input.valueAsNumber
  if(!Number.isSafeInteger(n)){input.value=String(previous);return}apply(n)
 }
 function trackNumberInput(e:Event){if(e.target instanceof HTMLInputElement&&e.target.type==='number')numericDraft=true}
 function finishNumberInput(e:FocusEvent){if(e.target instanceof HTMLInputElement&&e.target.type==='number')numericDraft=false}
 const val=(e:Event)=> (e.currentTarget as HTMLInputElement|HTMLSelectElement).value
 function changeClip(key:'startMS'|'endMS',n:number){commit(x=>x.clips[selected][key]=n)}
 function rebindSource(e:Event,target:CompositionMediaTarget,old:string){
  const input=e.currentTarget as HTMLSelectElement,id=input.value
  const a=(target.kind==='video'?videos:target.kind==='image'?images:audio).find(a=>a.id===id)
  if(!a||id===old||loading||demo||identityChanged){input.value=old;return}
  const next=rebindCompositionMedia(d,target,id,assets)
  if(!next||old&&!confirm(t('Replace the selected media while preserving timing?','Seçilen medya zamanlamayı koruyarak değiştirilsin mi?')+'\n'+a.name+'\nID: '+a.id+'\nSHA-256: '+a.sha256)){input.value=old;return}
  commit(x=>Object.assign(x,next),selected,{resetPreview:target.kind==='video'})
  note=t('Media reference changed. Timing is unchanged; source duration and file integrity must still be checked at render.','Medya referansı değişti. Zamanlama korundu; kaynak süresi ve dosya bütünlüğü render sırasında doğrulanmalıdır.')
 }
 function addClip(){if(!can('composition_multiclip')||d.clips.length>=MAX_COMPOSITION_CLIPS||!videos.length)return;const source=videos.find(a=>a.id===currentClip.assetId)??videos[0];commit(x=>x.clips.push(blankClip(source.id)),d.clips.length)}
 function removeClip(){if(d.clips.length<=1)return;commit(x=>x.clips.splice(selected,1),Math.min(selected,d.clips.length-2),{resetPreview:true})}
 function reorderClip(delta:number){const to=selected+delta;if(to<0||to>=d.clips.length)return;commit(x=>{moveCompositionClip(x,selected,delta)},to)}
 function splitClip(){if(!can('composition_multiclip'))return;const i=selected;commit(x=>{splitCompositionClip(x,i,playMS)})}
 function addLayer(kind:Layer['kind']){
  if(d.layers.length>=8||!can(kind==='text'?'composition_text':'composition_image')||kind==='image'&&!images.length)return
  commit(x=>x.layers.push(kind==='text'?{kind,startMS:0,endMS:Math.max(1,duration),x:20,y:20,text:'Title',color:'#ffffff',fontSize:24}:{kind,startMS:0,endMS:Math.max(1,duration),x:20,y:20,width:120,height:80,assetId:images[0]?.id??''}))
 }
 function layer(i:number,key:keyof Layer,value:string|number){
  if(typeof value==='number'&&!Number.isFinite(value))return
  commit(x=>Object.assign(x.layers[i],{[key]:value}),selected,key==='text'?{textGroup:i}:undefined)
 }
 function move(i:number,delta:number){if(i+delta<0||i+delta>=d.layers.length)return;commit(x=>{const l=x.layers.splice(i,1)[0];x.layers.splice(i+delta,0,l)})}
 function currentPlayer(e:Event):HTMLVideoElement|undefined {
  const player=e.currentTarget as HTMLVideoElement
  return mediaReady&&active&&online&&!demo&&!identityChanged&&!!currentMediaProof&&player===video&&player.dataset.asset===currentClip.assetId&&player.dataset.index===String(selected)&&player.dataset.epoch===String(mediaEpoch)&&player.dataset.proof===currentMediaProof?player:undefined
 }
 function loadMeta(e:Event){
  const player=currentPlayer(e);if(!player)return
  // Bound browser metadata retention and never reuse an ID across data identities.
  if(!Object.hasOwn(metadataByProof,currentMediaProof)&&Object.keys(metadataByProof).length>=64)metadataByProof={}
  metadataByProof[currentMediaProof]={width:player.videoWidth,height:player.videoHeight,durationMS:Number.isFinite(player.duration)&&player.duration>0?Math.round(player.duration*1000):0}
  playMS=Math.round(player.currentTime*1000);seekAndPlay()
 }
 function requestProof(mode:'range'|'sequence',i=selected){
  if(mode==='sequence')return compositionSequenceProof(liveDataId,d,assets)
  const c=d.clips[i],pin=c&&compositionMediaProof(liveDataId,videos.find(a=>a.id===c.assetId))
  return pin?JSON.stringify([c,pin]):''
 }
 function previewCurrent(p:NonNullable<typeof playback>){return mediaReady&&active&&online&&!demo&&!identityChanged&&!!p.proof&&p.proof===requestProof(p.mode)}
 function pauseOnDestroy(player:HTMLVideoElement){return {destroy(){player.pause();player.removeAttribute('src');player.load()}}}
 function playerMatches(player:HTMLVideoElement){return player===video&&player.dataset.asset===currentClip.assetId&&player.dataset.index===String(selected)&&player.dataset.epoch===String(mediaEpoch)&&player.dataset.proof===currentMediaProof}
 function playAfterSeek(player:HTMLVideoElement){
  const p=playback,c=currentClip
  if(p?.pending!=='seek'||!previewCurrent(p)||!playerMatches(player)||player.seeking)return
  if(!Number.isFinite(player.currentTime)||Math.abs(player.currentTime*1000-c.startMS)>1){stopPreview();note=t('Browser could not seek to the requested clip start.','Tarayıcı istenen klip başlangıcına gidemedi.');return}
  p.pending=false;playMS=Math.round(player.currentTime*1000)
  try{void player.play().catch(()=>{if(playback?.token===p.token){stopPreview();note=t('Preview not available','Önizleme kullanılamıyor')}})}
  catch{if(playback?.token===p.token){stopPreview();note=t('Preview not available','Önizleme kullanılamıyor')}}
 }
 function seekAndPlay(){
  const p=playback,player=video,c=currentClip
  if(p?.pending!=='metadata'||!previewCurrent(p)||!player||player.readyState<1||!playerMatches(player))return
  if(!Number.isFinite(player.duration)||c.startMS<0||c.endMS-c.startMS<100||c.endMS>Math.round(player.duration*1000)+1){
   stopPreview();note=t('Preview range exceeds the source or is invalid.','Önizleme aralığı kaynağı aşıyor veya geçersiz.');return
  }
  p.pending='seek'
  try{if(Math.abs(player.currentTime*1000-c.startMS)>0.001)player.currentTime=c.startMS/1000;playAfterSeek(player)}
  catch{if(playback?.token===p.token){stopPreview();note=t('Preview not available','Önizleme kullanılamıyor')}}
 }
 async function startPreview(mode:'range'|'sequence',i:number){
  const proof=requestProof(mode,i)
  if(!mediaReady||!active||!online||demo||loading||identityChanged||!proof||!videos.some(a=>a.id===d.clips[i]?.assetId))return
  stopPreview();if(i!==selected){selected=i;playMS=0}
  const token=++playToken;playback={mode,token,pending:'metadata',proof};note=''
  await tick();if(playback?.token===token)seekAndPlay()
 }
 function playRange(){void startPreview('range',selected)}
 function playAll(){if(validMedia)void startPreview('sequence',0)}
 function advancePreview(){
  const p=playback
  if(!p||p.pending)return
  if(!previewCurrent(p)){stopPreview();return}
  if(p.mode==='sequence'&&selected+1<d.clips.length)void startPreview('sequence',selected+1)
  else stopPreview()
 }
 function timeUpdate(e:Event){
  const player=currentPlayer(e);if(!player)return
  playMS=Math.round(player.currentTime*1000)
  if(playback&&!playback.pending&&compositionPreviewBoundary(currentClip,player.currentTime*1000)==='complete')advancePreview()
 }
 function seeked(e:Event){const player=currentPlayer(e);if(player)playAfterSeek(player)}
 function ended(e:Event){
  const player=currentPlayer(e);if(!player||!playback||playback.pending)return
  const boundary=compositionPreviewBoundary(currentClip,player.currentTime*1000,true)
  if(boundary==='complete')advancePreview()
  else{stopPreview();note=t('Preview stopped before the requested clip end. No next clip was started.','Önizleme istenen klip bitişinden önce durdu. Sonraki klip başlatılmadı.')}
 }
 function previewError(e:Event){if(currentPlayer(e)){stopPreview();note=t('Browser cannot preview this source; export may still work if FFmpeg supports it.','Tarayıcı bu kaynağı önizleyemiyor; FFmpeg destekliyorsa dışa aktarım çalışabilir.')}}
 const relative=$derived(compositionTimeAt(d,selected,playMS))
 const previewW=$derived(d.canvas?.width||metadata[d.clips[0].assetId]?.width||metadata[currentClip.assetId]?.width||1280)
 const previewH=$derived(d.canvas?.height||metadata[d.clips[0].assetId]?.height||metadata[currentClip.assetId]?.height||720)
 function scopeFor(id=projectID,data=projectDataId):RecoveryScope<'composition'>{return {dataId:data,kind:'composition',projectId:id}}
 const snapshotOf=():ProjectSnapshot<'composition'>=>({name,document:cloneComposition(d)})
 function recoveryError(status:string){
  if(status==='quota'||status==='limit')return t('Local recovery storage is full or at its limit. Existing drafts were kept.','Yerel kurtarma alanı dolu veya sınıra ulaştı. Mevcut taslaklar korundu.')
  if(status==='conflict')return t('Another local draft changed. Resolve recovery before saving it.','Başka bir yerel taslak değişti. Kaydetmeden önce kurtarma seçimini yapın.')
  if(status==='malformed')return t('A local draft is invalid. It was kept unchanged.','Yerel taslak geçersiz. Değiştirilmeden korundu.')
  if(status==='invalid')return t('The current draft cannot be stored safely. The last valid draft was kept.','Mevcut taslak güvenle saklanamıyor. Son geçerli taslak korundu.')
  return t('Local recovery storage is unavailable. Save to the server when possible.','Yerel kurtarma alanı kullanılamıyor. Mümkün olduğunda sunucuya kaydedin.')
 }
 function clearRecoveryContext(){
  projectDataId='';baseSnapshot=null;ownedDraft=undefined;recoveryCandidates=[];recoveryHold=false;recoveryReadWarning='';recoveryWriteWarning=''
 }
 function refreshRecovery(serverRevision=revision,serverSnapshot=baseSnapshot){
  if(!projectID||!projectDataId||!serverSnapshot||demo||identityChanged)return
  const storage=browserProjectDraftStorage(), result=readProjectDrafts(storage,scopeFor(),serverRevision,serverSnapshot)
  if(result.status!=='ok'){recoveryReadWarning=recoveryError(result.status);return}
  if(ownedDraft&&!result.candidates.some(c=>c.draft.token===ownedDraft?.token))ownedDraft=undefined
  const pending:RecoveryCandidate<'composition'>[]=[]
  for(const candidate of result.candidates){
   if(candidate.draft.token===ownedDraft?.token)continue
   if(candidate.action==='identical'){
    const cleared=clearProjectDraft(storage,candidate.draft)
    if(cleared.status==='ok'||cleared.status==='absent')continue
   }
   pending.push(candidate)
  }
  recoveryCandidates=pending
  if(pending.length)recoveryHold=true
  recoveryReadWarning=result.malformed? t('Some local recovery records are invalid and were kept unchanged.','Bazı yerel kurtarma kayıtları geçersiz ve değiştirilmeden korundu.'):''
 }
 function persistRecovery(snapshot:ProjectSnapshot<'composition'>,scope:RecoveryScope<'composition'>,rev:number,base:ProjectSnapshot<'composition'>){
  const storage=browserProjectDraftStorage()
  const previous=ownedDraft?.revision===rev&&ownedDraft.scope.projectId===scope.projectId&&ownedDraft.scope.dataId===scope.dataId?ownedDraft:undefined
  const result=writeProjectDraft(storage,scope,rev,snapshot,base,previous)
  if(result.status==='ok'){ownedDraft=result.draft;recoveryWriteWarning='';return result.draft}
  if(result.status==='unchanged'){
   if(previous){
    const cleared=clearProjectDraft(storage,previous)
    if(cleared.status!=='ok'&&cleared.status!=='absent'){recoveryWriteWarning=recoveryError(cleared.status);return}
    ownedDraft=undefined
   }
   recoveryWriteWarning='';return
  }
  recoveryWriteWarning=recoveryError(result.status)
  if(result.status==='conflict'){recoveryHold=true;refreshRecovery()}
 }
 function acceptBase(p:Project,document:CompositionDocument,identity:string){
  projectID=p.id;revision=p.revision;projectDataId=identity;baseSnapshot={name:p.name,document:cloneComposition(document)}
 }
 function verifyProjectResponse(p:Project,id:string,identity:string,expected?:number){
  if(!identity||liveDataId!==identity||!p.id||(id&&p.id!==id)||!Number.isSafeInteger(p.revision)||p.revision<1||expected!==undefined&&p.revision!==expected)
   throw new Error(t('Project or data identity changed. Local edits were retained.','Proje veya veri kimliği değişti. Yerel düzenlemeler korundu.'))
  return readComposition(p.document)
 }
 function verifySaveResponse(p:Project,id:string,identity:string,label:string,document:CompositionDocument,expected?:number){
  const loaded=verifyProjectResponse(p,id,identity,expected)
  if(!projectSnapshotsEqual('composition',{name:p.name,document:loaded},{name:label,document}))
   throw new Error(t('Saved snapshot differs from the submitted composition. Local recovery was retained.','Kaydedilen içerik gönderilen kompozisyondan farklı. Yerel kurtarma korundu.'))
  return loaded
 }
 function canDiscard(){return !dirty&&!numericDraft||confirm(t('Leave unsaved changes? A valid local recovery draft may be retained.','Kaydedilmemiş değişikliklerden çıkılsın mı? Geçerli yerel kurtarma taslağı saklanabilir.'))}
 function reset(){
  if(busy||demo||!canDiscard())return
  clearRecoveryContext()
  replaceDocument(blankComposition(),0,true);past=[];future=[];textEditGroup=undefined;projectID='';revision=0;name='Composition';saved=compositionSignature(name,d);conflict=false;saveFailed=false;numericDraft=false;note=''
 }
 async function open(id:string){
  const identity=liveDataId
  if(!id||!identity||!can('projects')||busy||!canDiscard())return
  busy=true;loading=true;stopPreview();note=''
  try{
   const p=await api.project(id),loaded=verifyProjectResponse(p,id,identity)
   if(p.revision<(projects.find(x=>x.id===id)?.revision??0))throw new Error(t('A newer project revision is known. Reload again.','Daha yeni bir proje sürümü biliniyor. Tekrar yükleyin.'))
   clearRecoveryContext();replaceDocument(loaded,0,true);name=p.name;acceptBase(p,loaded,identity);past=[];future=[];textEditGroup=undefined;conflict=false;saveFailed=false;numericDraft=false;saved=compositionSignature(p.name,d);onSaved(p);refreshRecovery()
  }catch(e){note=String(e)}finally{loading=false;busy=false}
 }
 async function openSelected(e:Event){const select=e.currentTarget as HTMLSelectElement;const id=select.value;await open(id);select.value=projectID}
 async function save(copy=false,automatic=false){
  if(!canSaveProject||busy||recoveryPending||numericDraft||!validSave||conflict&&!copy||automatic&&(!projectID||!dirty||saveFailed||recoveryHold)||projectID&&!dirty&&!copy)return
  busy=true;note=''
  const identity=liveDataId,id=projectID,expected=revision,document=cloneComposition(d),submittedName=name,label=copy?compositionCopyName(name,t(' (copy)',' (kopya)')):name.trim()
  const submitted={name:submittedName,document}
  if(id&&baseSnapshot)persistRecovery(submitted,scopeFor(),expected,baseSnapshot)
  if(recoveryPending||automatic&&recoveryHold){busy=false;return}
  try{
   const raw={kind:'composition-v1',document};const p=id&&!copy?await api.saveProject(id,label,raw,expected,identity):await api.createProject(label,raw,identity)
   if(projectID!==id||revision!==expected||copy&&p.id===id)throw new Error(t('Project context changed. Local recovery was retained.','Proje bağlamı değişti. Yerel kurtarma korundu.'))
   const loaded=verifySaveResponse(p,id&&!copy?id:'',identity,label,document,id&&!copy?expected+1:1)
   const ack=acknowledgeCompositionSave(name,submittedName,p.name,document)
   const previous=ownedDraft
   // Only an acknowledged exact snapshot can remove the old draft. If edits
   // arrived during the request, persist them under the new revision first.
   ownedDraft=undefined;recoveryCandidates=[];recoveryHold=false;recoveryReadWarning='';recoveryWriteWarning=''
   acceptBase(p,loaded,identity);name=ack.name;saved=ack.saved;conflict=false;saveFailed=false;onSaved(p)
   const current=snapshotOf()
   const migrated=baseSnapshot&&!projectSnapshotsEqual('composition',current,baseSnapshot)?persistRecovery(current,scopeFor(),revision,baseSnapshot):undefined
   if(previous&&(projectSnapshotsEqual('composition',previous.snapshot,submitted)||migrated&&projectSnapshotsEqual('composition',previous.snapshot,migrated.snapshot))){
    const cleared=clearProjectDraft(browserProjectDraftStorage(),previous)
    if(cleared.status!=='ok'&&cleared.status!=='absent')recoveryWriteWarning=recoveryError(cleared.status)
   }
   refreshRecovery()
  }catch(e){conflict=conflict||(!copy&&(e as {status?:number}).status===409);saveFailed=true;note=conflict?t('Revision conflict; local changes retained. Save a copy or reload.','Sürüm çakışması; yerel düzenlemeler korundu. Kopya kaydedin veya yeniden yükleyin.')+' '+String(e):String(e)}finally{busy=false}
 }
 async function recover(candidate:RecoveryCandidate<'composition'>,action:'restore'|'copy'){
  if(busy||!canSaveProject||!projectID)return
  if(action==='restore'&&!canDiscard())return
  const id=projectID,identity=projectDataId,scope=scopeFor(),storage=browserProjectDraftStorage()
  busy=true;loading=true;note='';stopPreview()
  try{
   const p=await api.project(id),loaded=verifyProjectResponse(p,id,identity),serverSnapshot={name:p.name,document:loaded}
   const restored=chooseProjectDraft(candidate.draft,scope,p.revision,serverSnapshot,action,storage)
   if(!restored){
    recoveryHold=true
    if(p.revision!==revision||!baseSnapshot||!projectSnapshotsEqual('composition',serverSnapshot,baseSnapshot))conflict=true
    refreshRecovery(p.revision,serverSnapshot)
    note=t('Recovery evidence or server revision changed. Review the updated choices.','Kurtarma kaydı veya sunucu sürümü değişti. Güncellenen seçenekleri inceleyin.')
    return
   }
   if(action==='copy'){
    const label=compositionCopyName(restored.name,t(' (copy)',' (kopya)'))
    const copied=await api.createProject(label,{kind:'composition-v1',document:restored.document},identity)
    if(copied.id===id)throw new Error(t('Unexpected copy identity.','Beklenmeyen kopya kimliği.'))
    verifySaveResponse(copied,'',identity,label,restored.document,1);onSaved(copied)
    const cleared=clearProjectDraft(storage,candidate.draft)
    if(cleared.status!=='ok'&&cleared.status!=='absent')recoveryWriteWarning=recoveryError(cleared.status)
    note=t('Recovery saved as a separate project. Original project unchanged.','Kurtarma ayrı bir proje olarak kaydedildi. Orijinal proje değişmedi.')
   }else{
    acceptBase(p,loaded,identity);replaceDocument(restored.document,0,true);name=restored.name;saved=compositionSignature(p.name,loaded)
    past=[];future=[];textEditGroup=undefined;numericDraft=false;conflict=false;saveFailed=false;ownedDraft=candidate.draft;recoveryHold=true;onSaved(p)
    note=t('Draft restored locally. Choose Save to update the project.','Taslak yerelde geri yüklendi. Projeyi güncellemek için Kaydet’i seçin.')
   }
   refreshRecovery()
  }catch(e){note=String(e);refreshRecovery()}finally{loading=false;busy=false}
 }
 function discardRecovery(candidate:RecoveryCandidate<'composition'>){
  if(busy||!confirm(t('Remove this local recovery record? The stored project will not change.','Bu yerel kurtarma kaydı silinsin mi? Kayıtlı proje değişmeyecek.')))return
  const result=clearProjectDraft(browserProjectDraftStorage(),candidate.draft)
  if(result.status!=='ok'&&result.status!=='absent')recoveryWriteWarning=recoveryError(result.status)
  refreshRecovery()
 }
 $effect(()=>{
  const snapshot=snapshotOf(),base=baseSnapshot,scope=scopeFor(),rev=revision
  if(!demo&&!identityChanged&&scope.projectId&&scope.dataId&&base&&!numericDraft&&!recoveryPending)
   untrack(()=>persistRecovery(snapshot,scope,rev,base))
 })
 $effect(()=>{
  if(!projectID||!projectDataId||demo)return
  const scope=scopeFor(),prefix=PROJECT_DRAFT_PREFIX+scope.dataId+':composition:'+scope.projectId+':'
  const changed=(e:StorageEvent)=>{if(e.key===null||e.key.startsWith(prefix))refreshRecovery()}
  window.addEventListener('storage',changed);return()=>window.removeEventListener('storage',changed)
 })
 $effect(()=>{if(shouldAutosaveComposition({projectID,dirty,valid:validSave&&!numericDraft,available:canSaveProject,busy,conflict,failed:saveFailed||recoveryPending||recoveryHold})){const timer=setTimeout(()=>void save(false,true),800);return()=>clearTimeout(timer)}})
 $effect(()=>{if(!active||demo||!online||identityChanged||!mediaReady)stopPreview()})
 $effect(()=>{admin.generation;untrack(()=>{stopPreview();metadataByProof={};mediaEpoch++;playMS=0})})
 $effect(()=>{const p=playback;if(p&&!previewCurrent(p)){stopPreview();note=t('Preview stopped because the source identity or clip range changed.','Kaynak kimliği veya klip aralığı değiştiği için önizleme durduruldu.')}})
 $effect(()=>{if(dirty||numericDraft){const warn=(e:BeforeUnloadEvent)=>{e.preventDefault();e.returnValue=''};window.addEventListener('beforeunload',warn);return()=>window.removeEventListener('beforeunload',warn)}})
 async function render(){if(!valid||!can('composition_export')||submitting||loading||numericDraft||identityChanged||recoveryPending)return;await submit('composition_export',{document:cloneComposition(d),name:name.trim()})}
</script>
<div class="page-heading"><div><div class="eyebrow">{t('Non-destructive editing','Tahribatsız kurgu')}</div><h1>{t('Layered composition','Katmanlı kompozisyon')}</h1><p>{can('composition_multiclip')?t('Up to eight sequential clips, with no overlap between clips.','Klipler arasında örtüşme olmadan sekize kadar ardışık klip.'):t('One source clip with the current capabilities.','Mevcut özelliklerle tek kaynak klip.')} {t('Timed text/images, opening and closing fades, and an optional soundtrack depend on the available render features. Export encodes a new MP4.','Zamanlı metin/görseller, açılış ve kapanış solmaları ve isteğe bağlı ses parçası mevcut işleme özelliklerine bağlıdır. Çıktı yeni MP4 olarak kodlanır.')}</p></div></div>
{#if !can('composition_export')}<div class="banner warning">{health?.capabilities.composition_export?.reason||t('Composition is unavailable or demo is active.','Kompozisyon kullanılamıyor veya demo etkin.')}</div>{/if}
{#if identityChanged}<div class="banner warning" role="status">{t('The data installation changed. Open a project again before saving or exporting. Old recovery remains isolated.','Veri kurulumu değişti. Kaydetmeden veya dışa aktarmadan önce projeyi yeniden açın. Eski kurtarma kayıtları ayrı tutulur.')}</div>{/if}
{#if recoveryReadWarning||recoveryWriteWarning}<div class="banner warning" role="status">{recoveryReadWarning} {recoveryWriteWarning}</div>{/if}
{#if recoveryPending}
 <section class="panel padded" aria-label={t('Local composition recovery','Yerel kompozisyon kurtarma')}>
  <h2>{t('Local recovery drafts','Yerel kurtarma taslakları')}</h2>
  <p class="hint">{t('Nothing was restored or saved automatically. A draft from a different revision can only be saved as a separate copy.','Hiçbir taslak otomatik yüklenmedi veya kaydedilmedi. Farklı sürümdeki taslak yalnızca ayrı kopya olarak kaydedilebilir.')}</p>
  {#each recoveryCandidates as candidate (candidate.draft.token)}
   <div class="heading-actions">
    <span>{candidate.draft.snapshot.name} · r{candidate.draft.revision} · {candidate.action==='identical'?t('Already saved','Zaten kayıtlı'):candidate.action==='restore'?t('Matching revision','Eşleşen sürüm'):t('Copy only','Yalnızca kopya')}</span>
    {#if candidate.action==='restore'}<button class="secondary" disabled={busy||!canSaveProject} onclick={()=>void recover(candidate,'restore')}>{t('Restore locally','Yerelde geri yükle')}</button>{/if}
    {#if candidate.action!=='identical'}<button class="secondary" disabled={busy||!canSaveProject} onclick={()=>void recover(candidate,'copy')}>{t('Save recovery copy','Kurtarma kopyasını kaydet')}</button>{/if}
    <button class="secondary" disabled={busy} onclick={()=>discardRecovery(candidate)}>{t('Remove local draft','Yerel taslağı sil')}</button>
   </div>
  {/each}
  <button class="quiet" disabled={busy} onclick={()=>{recoveryCandidates=[];recoveryHold=true}}>{t('Keep drafts for later','Taslakları daha sonra kullanmak üzere sakla')}</button>
 </section>
{/if}
<fieldset class="composition-fields" disabled={loading||demo||recoveryPending} oninput={trackNumberInput} onfocusout={finishNumberInput}>
<div class="channel-grid">
 <section class="panel"><div class="panel-head"><h2>{t('Project and source','Proje ve kaynak')}</h2></div><div class="padded">
 <label class="field">{t('Open composition','Kompozisyon aç')}<select value={projectID} onchange={e=>void openSelected(e)} disabled={busy||!can('projects')}><option value="">—</option>{#each projects.filter(p=>isCompositionProject(p.document)) as p}<option value={p.id}>{p.name}</option>{/each}</select></label>
 <label class="field">{t('Project name','Proje adı')}<input bind:value={name} maxlength="200"/></label>
 <div class="heading-actions"><button class="secondary" onclick={reset} disabled={busy}>{t('New','Yeni')}</button><button class="secondary" onclick={()=>void save()} disabled={!validSave||busy||!canSaveProject||conflict||!!projectID&&!dirty}>{t('Save','Kaydet')}</button>{#if projectID}<button class="secondary" onclick={()=>void open(projectID)} disabled={busy||!can('projects')||!liveDataId}>{t('Reload saved','Kayıtlı sürümü yükle')}</button>{/if}{#if conflict}<button class="secondary" onclick={()=>void save(true)} disabled={busy||!validSave||!canSaveProject}>{t('Save copy','Kopyayı kaydet')}</button>{/if}<button class="secondary" onclick={undo} disabled={!past.length}>{t('Undo','Geri al')}</button><button class="secondary" onclick={redo} disabled={!future.length}>{t('Redo','Yinele')}</button></div>
 {#if recoveryHold&&!recoveryPending}<p class="hint" role="status">{t('Automatic saving is paused after recovery. Save explicitly when ready.','Kurtarmadan sonra otomatik kayıt durduruldu. Hazır olduğunuzda açıkça kaydedin.')}</p>{/if}
 <p class="hint" role="status">{loading?t('Loading project…','Proje yükleniyor…'):busy?t('Saving snapshot…','Anlık görüntü kaydediliyor…'):conflict?t('Revision conflict; local draft retained.','Sürüm çakışması; yerel taslak korundu.'):saveFailed?t('Save failed. Retry manually; automatic retry paused.','Kayıt başarısız. Elle tekrar deneyin; otomatik tekrar durduruldu.'):dirty||numericDraft?(projectID?t('Unsaved changes','Kaydedilmemiş değişiklikler'):t('Unsaved new project','Kaydedilmemiş yeni proje')):projectID?t('All changes saved','Tüm değişiklikler kaydedildi'):t('New project','Yeni proje')}</p>
 {#if !validSave}<p class="hint">{t('Saving requires a valid document and a project name of 1–200 UTF-8 bytes.','Kaydetmek için geçerli bir belge ve 1–200 UTF-8 baytlık proje adı gerekir.')}</p>{/if}
 <h3>{t('Timeline','Zaman çizelgesi')} ({d.clips.length}/{MAX_COMPOSITION_CLIPS}) · {(duration/1000).toFixed(2)} s</h3>
 <div class="clip-list" aria-label={t('Composition clips','Kompozisyon klipleri')}>{#each d.clips as clip,i}<button class="secondary" class:current={selected===i} aria-pressed={selected===i} onclick={()=>selectClip(i)}>{i+1}. {videos.find(a=>a.id===clip.assetId)?.name||t('Select media','Medya seç')} · {Math.max(0,clip.endMS-clip.startMS)/1000}s</button>{/each}</div>
 <div class="heading-actions"><button class="secondary" disabled={!can('composition_multiclip')||d.clips.length>=MAX_COMPOSITION_CLIPS||!videos.length} onclick={addClip}>{t('Add clip','Klip ekle')}</button><button class="quiet" aria-label={t('Move clip earlier','Klibi öne al')} disabled={selected===0} onclick={()=>reorderClip(-1)}>↑</button><button class="quiet" aria-label={t('Move clip later','Klibi sona al')} disabled={selected>=d.clips.length-1} onclick={()=>reorderClip(1)}>↓</button><button class="quiet" disabled={d.clips.length<=1} onclick={removeClip}>{t('Remove clip','Klibi sil')}</button><button class="quiet" disabled={!can('composition_multiclip')||d.clips.length>=MAX_COMPOSITION_CLIPS||playMS-currentClip.startMS<100||currentClip.endMS-playMS<100} onclick={splitClip}>{t('Split at playhead','Oynatma konumunda böl')}</button></div>
 {#if !can('composition_multiclip')}<p class="hint">{t('Add and split require the sequential clip capability. Existing clips can still be removed or reordered.','Klip ekleme ve bölme için ardışık klip desteği gerekir. Mevcut klipler yine silinebilir veya sıralanabilir.')}</p>{/if}
 <label class="field">{t('Source video','Kaynak video')}<select value={currentClip.assetId} onchange={e=>rebindSource(e,{kind:'video',index:selected},currentClip.assetId)}><option value="" disabled>—</option>{#if currentClip.assetId&&!videos.some(a=>a.id===currentClip.assetId)}<option value={currentClip.assetId} disabled>{t('Unavailable source','Kullanılamayan kaynak')} ({currentClip.assetId})</option>{/if}{#each videos as a}<option value={a.id}>{a.name}</option>{/each}</select></label>
 <div class="form-grid"><label class="field">{t('Start ms','Başlangıç ms')}<input type="number" min="0" value={currentClip.startMS} onchange={e=>changeNumber(e,currentClip.startMS,n=>changeClip('startMS',n))}/></label><label class="field">{t('End ms','Bitiş ms')}<input type="number" min="100" value={currentClip.endMS} onchange={e=>changeNumber(e,currentClip.endMS,n=>changeClip('endMS',n))}/></label></div>
 {#if sourceDuration>0}<button class="quiet" disabled={sourceDuration-currentClip.startMS<100} onclick={()=>changeClip('endMS',sourceDuration)}>{t('Use source end','Kaynak bitişini kullan')} ({sourceDuration} ms)</button>{/if}
 <label class="check-label"><input type="checkbox" checked={!!d.canvas} onchange={e=>commit(x=>{if(e.currentTarget.checked)x.canvas={width:1280,height:720};else delete x.canvas})}/>{t('Custom canvas','Özel tuval')}</label>
 {#if d.canvas}<div class="form-grid"><label class="field">{t('Width','Genişlik')}<input type="number" min="64" max="3840" step="2" value={d.canvas.width} onchange={e=>changeNumber(e,d.canvas!.width,n=>commit(x=>x.canvas!.width=n))}/></label><label class="field">{t('Height','Yükseklik')}<input type="number" min="64" max="3840" step="2" value={d.canvas.height} onchange={e=>changeNumber(e,d.canvas!.height,n=>commit(x=>x.canvas!.height=n))}/></label></div>{/if}
 <div class="form-grid"><label class="field">{t('Fade in ms','Açılış solması ms')}<input type="number" min="0" value={d.fadeInMS} onchange={e=>changeNumber(e,d.fadeInMS,n=>commit(x=>x.fadeInMS=n))}/></label><label class="field">{t('Fade out ms','Kapanış solması ms')}<input type="number" min="0" value={d.fadeOutMS} onchange={e=>changeNumber(e,d.fadeOutMS,n=>commit(x=>x.fadeOutMS=n))}/></label></div>
 <p class="hint">{t('Approximate preview; FFmpeg output is authoritative.','Yaklaşık önizleme; FFmpeg çıktısı esas alınır.')}</p>
 {#if active&&online&&!demo&&!identityChanged&&currentMediaProof&&mediaReady}
 <div class="composition-preview" style:aspect-ratio={previewW+'/'+previewH}>
  <!-- svelte-ignore a11y_media_has_caption -->
  {#key mediaEpoch+':'+selected+':'+currentMediaProof}<video bind:this={video} use:pauseOnDestroy data-asset={currentClip.assetId} data-index={selected} data-epoch={mediaEpoch} data-proof={currentMediaProof} src={api.content(currentClip.assetId)} controls preload="metadata" onloadedmetadata={loadMeta} onseeked={seeked} ontimeupdate={timeUpdate} onended={ended} onerror={previewError}></video>{/key}
  {#each d.layers as l}{#if relative!==null&&relative>=l.startMS&&relative<l.endMS}<div class="preview-layer" style:left={(100*l.x/previewW)+'%'} style:top={(100*l.y/previewH)+'%'} style:color={l.color||'#ffffff'} style:font-size={l.kind==='text'?(100*(l.fontSize??24)/previewW)+'cqw':undefined} style:width={l.kind==='image'?(100*(l.width??100)/previewW)+'%':undefined} style:height={l.kind==='image'?(100*(l.height??100)/previewH)+'%':undefined}>{#if l.kind==='text'}{l.text}{:else if l.assetId&&images.some(a=>a.id===l.assetId)}<img src={api.content(l.assetId)} alt="" />{/if}</div>{/if}{/each}
 </div><div class="heading-actions"><button class="secondary" disabled={currentClip.startMS<0||currentClip.endMS-currentClip.startMS<100} onclick={playRange}>{t('Play trimmed range','Kırpılan aralığı oynat')}</button><button class="secondary" disabled={!validMedia} onclick={playAll}>{t('Play sequence','Tüm sıralamayı oynat')}</button>{#if playback}<button class="quiet" onclick={stopPreview}>{t('Stop preview','Önizlemeyi durdur')}</button>{/if}</div>
 <p class="hint">{t('Source position','Kaynak konumu')}: {playMS} ms · {t('Timeline position','Zaman çizelgesi konumu')}: {relative===null?'—':relative+' ms'}</p>
 {#if !d.canvas&&!metadata[d.clips[0].assetId]?.width}<p class="hint">{t('Canvas dimensions are provisional until the first source metadata is loaded.','İlk kaynak bilgisi yüklenene kadar tuval ölçüleri tahminidir.')}</p>{/if}
 {/if}
 </div></section>
 <section class="panel"><div class="panel-head"><h2>{t('Layers','Katmanlar')} ({d.layers.length}/8)</h2></div><div class="padded">
 <div class="heading-actions"><button class="secondary" onclick={()=>addLayer('text')} disabled={d.layers.length>=8||!can('composition_text')}>{t('Add text','Metin ekle')}</button><button class="secondary" onclick={()=>addLayer('image')} disabled={d.layers.length>=8||!can('composition_image')||!images.length}>{t('Add image/logo','Görsel/logo ekle')}</button></div>
 {#each d.layers as l,i}
 <div class="layer-editor"><div class="row"><strong>{i+1}. {l.kind==='text'?t('Text','Metin'):t('Image','Görsel')}</strong><button class="quiet" disabled={i===0} onclick={()=>move(i,-1)}>↑</button><button class="quiet" disabled={i===d.layers.length-1} onclick={()=>move(i,1)}>↓</button><button class="quiet" onclick={()=>commit(x=>x.layers.splice(i,1))}>{t('Remove','Sil')}</button></div>
 <div class="form-grid">{#each ['startMS','endMS','x','y'] as k}<label class="field">{k}<input type="number" min="0" value={l[k as 'x'|'y'|'startMS'|'endMS']} onchange={e=>changeNumber(e,l[k as 'x'|'y'|'startMS'|'endMS'],n=>layer(i,k as keyof Layer,n))}/></label>{/each}</div>
 {#if l.kind==='text'}<label class="field">{t('Text','Metin')}<textarea rows="2" maxlength="512" value={l.text||''} oninput={e=>layer(i,'text',e.currentTarget.value)} onchange={e=>layer(i,'text',e.currentTarget.value)} onblur={finishTextEdit}></textarea></label><div class="form-grid"><label class="field">{t('Color','Renk')}<input type="color" value={l.color||'#ffffff'} onchange={e=>layer(i,'color',val(e))}/></label><label class="field">{t('Font size','Yazı boyutu')}<input type="number" min="8" max="256" value={l.fontSize||24} onchange={e=>changeNumber(e,l.fontSize??24,n=>layer(i,'fontSize',n))}/></label></div>
 {:else}<label class="field">{t('Image asset','Görsel dosyası')}<select value={l.assetId||''} onchange={e=>rebindSource(e,{kind:'image',index:i},l.assetId||'')}><option value="" disabled>—</option>{#if l.assetId&&!images.some(a=>a.id===l.assetId)}<option value={l.assetId} disabled>{t('Unavailable source','Kullanılamayan kaynak')} ({l.assetId})</option>{/if}{#each images as a}<option value={a.id}>{a.name}</option>{/each}</select></label><div class="form-grid"><label class="field">{t('Width','Genişlik')}<input type="number" min="2" value={l.width} onchange={e=>changeNumber(e,l.width??2,n=>layer(i,'width',n))}/></label><label class="field">{t('Height','Yükseklik')}<input type="number" min="2" value={l.height} onchange={e=>changeNumber(e,l.height??2,n=>layer(i,'height',n))}/></label></div>{/if}
 </div>{/each}
 <h3>{t('Sound','Ses')}</h3><label class="field">{t('Original gain (0–1000)','Orijinal ses (0–1000)')}<input type="number" min="0" max="1000" value={d.originalVolumePermille} onchange={e=>changeNumber(e,d.originalVolumePermille,n=>commit(x=>x.originalVolumePermille=n))}/></label>
 <label class="check-label"><input type="checkbox" disabled={!d.soundtrack&&(!can('composition_soundtrack')||!audio.length)} checked={!!d.soundtrack} onchange={e=>commit(x=>{if(e.currentTarget.checked){x.originalVolumePermille=Math.min(x.originalVolumePermille,700);x.soundtrack={assetId:audio[0]?.id??'',sourceStartMS:0,startMS:0,endMS:Math.max(1,duration),volumePermille:300}}else delete x.soundtrack})}/>{t('Mix soundtrack','Ses parçası ekle')}</label>
 {#if d.soundtrack}<label class="field">{t('Audio asset','Ses dosyası')}<select value={d.soundtrack.assetId} onchange={e=>rebindSource(e,{kind:'audio'},d.soundtrack?.assetId||'')}><option value="" disabled>—</option>{#if d.soundtrack.assetId&&!audio.some(a=>a.id===d.soundtrack?.assetId)}<option value={d.soundtrack.assetId} disabled>{t('Unavailable source','Kullanılamayan kaynak')} ({d.soundtrack.assetId})</option>{/if}{#each audio as a}<option value={a.id}>{a.name}</option>{/each}</select></label><div class="form-grid">{#each ['sourceStartMS','startMS','endMS','volumePermille'] as k}<label class="field">{k}<input type="number" min="0" value={d.soundtrack[k as 'sourceStartMS'|'startMS'|'endMS'|'volumePermille']} onchange={e=>changeNumber(e,d.soundtrack![k as 'sourceStartMS'|'startMS'|'endMS'|'volumePermille'],n=>commit(x=>x.soundtrack![k as 'sourceStartMS'|'startMS'|'endMS'|'volumePermille']=n))}/></label>{/each}</div>{/if}
 <p class="hint">{t('Layer and soundtrack times use the combined timeline and stay at their absolute positions when clips are edited. Browser preview plays source audio only and does not reproduce fades or gain settings. Gains together must not exceed 1000. Geometry must fit the canvas.','Katman ve ses zamanları birleşik zaman çizelgesine göredir; klip düzenlenirken mutlak konumları değişmez. Tarayıcı önizlemesi yalnızca kaynak sesini oynatır; solmaları ve ses seviyesi ayarlarını göstermez. Toplam ses seviyesi 1000 değerini aşmamalı. Katmanlar tuvale sığmalıdır.')}</p>
 <button class="primary" disabled={!valid||!can('composition_export')||submitting||identityChanged} onclick={render}>{t('Export composition','Kompozisyonu dışa aktar')}</button>
 {#if !valid}<div class="hint warning-text">
  {#if !structurallyValid}<p>{t('Check clip duration, layer times, canvas, geometry, text and gains.','Klip süresini, katman zamanlarını, tuvali, konumu, metni ve ses seviyelerini kontrol edin.')}</p>{/if}
  {#if !validCompositionName(name,180)}<p>{t('Export name must be 1–180 UTF-8 bytes.','Çıktı adı 1–180 UTF-8 bayt olmalı.')}</p>{/if}
  {#if missingAssets}<p>{t('Some selected media are missing, ambiguous, incompatible, or lack a valid catalog fingerprint. Proxies, previews, review outputs and oversized images cannot be used as render sources. Load more media or choose replacements.','Seçilen bazı medya dosyaları eksik, belirsiz, uyumsuz veya geçerli katalog parmak izi taşımıyor. Proxy, önizleme, inceleme çıktıları ve boyut sınırını aşan görseller render kaynağı olamaz. Daha fazla medya yükleyin veya yerlerine dosya seçin.')}</p>{/if}
  {#if unsupported}<p>{t('Current render capabilities do not support all selected features. The document can still be saved if valid.','Mevcut işleme özellikleri seçilen tüm özellikleri desteklemiyor. Geçerliyse belge yine kaydedilebilir.')}</p>{/if}
  {#if metadataIssues.includes('source-duration')}<p>{t('A clip exceeds the known source duration.','Bir klip bilinen kaynak süresini aşıyor.')}</p>{/if}
  {#if metadataIssues.includes('source-canvas')}<p>{t('A layer does not fit the known first-source canvas.','Bir katman ilk kaynağın bilinen tuvaline sığmıyor.')}</p>{/if}
  {#if metadataIssues.includes('decoder-area')}<p>{t('The known combined video decoder area exceeds the render limit.','Bilinen toplam video çözücü alanı işleme sınırını aşıyor.')}</p>{/if}
 </div>{/if}
 {#if note}<p role="status">{note}</p>{/if}
 </div></section>
</div>
</fieldset>
<style>.composition-fields{border:0;padding:0;margin:0;min-width:0}.layer-editor{border:1px solid var(--border,#444);border-radius:8px;padding:12px;margin:12px 0}.form-grid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:8px}.clip-list{display:flex;flex-wrap:wrap;gap:6px;margin:8px 0}.clip-list button.current{outline:2px solid currentColor}.composition-preview{position:relative;container-type:inline-size;background:#111;overflow:hidden;width:100%}.composition-preview video{width:100%;height:100%;object-fit:contain}.preview-layer{position:absolute;pointer-events:none;white-space:pre;text-shadow:0 1px 4px #111}.preview-layer img{display:block;width:100%;height:100%;object-fit:contain;object-position:left top}</style>
