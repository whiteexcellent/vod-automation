/* Targeted audit regressions. Uses the actual panel functions, with an in-memory DOM
 * and an in-memory fetch boundary. No browser or network access is performed. */
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import path from 'node:path';
import vm from 'node:vm';
import {fileURLToPath} from 'node:url';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const html = await fs.readFile(path.join(root, 'vod', 'panel.html'), 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];
const marker = "      document.querySelectorAll('[data-tab]')";
assert.ok(script.includes(marker));

class Element {
  constructor(tag = 'div') { this.tagName=tag; this.value=''; this.checked=false; this.disabled=false; this.hidden=false; this.open=true; this.children=[]; this.attrs={}; this.classList={add(){}}; this.dataset={}; }
  append(...items) { this.children.push(...items); }
  prepend(...items) { this.children.unshift(...items); }
  replaceChildren(...items) { this.children=items; }
  setAttribute(key,value) { this.attrs[key]=String(value); }
  removeAttribute(key) { delete this.attrs[key]; }
  addEventListener() {}
  querySelector() { return null; }
  after() {}
  focus() {}
  close() { this.open=false; }
}

function harness(fetchHandler) {
  const elements = new Map([...html.matchAll(/\bid="([^"]+)"/g)].map(m=>[m[1],new Element()]));
  const document = {getElementById:id=>elements.get(id),createElement:tag=>new Element(tag),createElementNS:(_,tag)=>new Element(tag),querySelectorAll:()=>[]};
  const logic = script.slice(0,script.indexOf(marker)) + `
    refresh=async()=>{};
    render=()=>renderRuntime();
    renderIntake=()=>{};
    globalThis.audit={state,submitChannel,scanChannel,markChannelDirty,resetChannel,updateActions,detailAction,acceptRuntimeSnapshot,runtimeBlocked,runtimeView,reviewValues,renderRuntime,toggleRuntime,logout,establishSession};
  })();`;
  const storage=new Map();
  const sandbox = {document,URL,Response,TextEncoder,Intl,Date,AbortController,setTimeout:()=>1,clearTimeout(){},console,location:{href:'http://127.0.0.1:8787/',origin:'http://127.0.0.1:8787'},sessionStorage:{getItem:key=>storage.get(key)||null,setItem:(key,value)=>storage.set(key,value),removeItem:key=>storage.delete(key)},fetch:fetchHandler};
  vm.runInNewContext(logic,sandbox);
  return {...sandbox.audit,elements};
}

const results=[];

// 1. A stale channel form cannot undo a newer disable. Its draft survives until
// the user explicitly reloads saved settings, then saves a fresh revision.
{
  const requests=[];
  const current={url:'https://kick.com/jantoo',enabled:false,import_existing:true,revision:2};
  const p=harness(async(url,opts)=>{
    assert.equal(url,'/api/channel');
    if(opts.method==='GET')return new Response(JSON.stringify(current));
    const body=JSON.parse(opts.body); requests.push(body);
    if(body.expected_revision!==current.revision)return new Response(JSON.stringify({error:'Kanal ayarları değişti; yeniden alın.'}),{status:400});
    Object.assign(current,body,{revision:current.revision+1});
    return new Response(JSON.stringify(current),{status:202});
  });
  Object.assign(p.state,{connected:true,token:'synthetic-test-key',channel:{url:'https://kick.com/jantoo',enabled:true,import_existing:true,revision:1},runtime:{paused:true,revision:0}});
  p.elements.get('channel-url').value='https://kick.com/jantoo';
  p.elements.get('channel-enabled').checked=true;
  p.elements.get('channel-import-existing').checked=false;
  p.markChannelDirty();
  // A polling response must not advance the revision on which this draft began.
  p.state.channel={...current};
  await p.submitChannel({preventDefault(){}});
  assert.equal(requests[0].expected_revision,1);
  assert.equal(current.enabled,false);
  assert.equal(p.state.channelDirty,true);
  assert.equal(p.elements.get('channel-enabled').checked,true);
  assert.equal(p.elements.get('channel-import-existing').checked,false);
  await p.resetChannel();
  assert.equal(p.state.channelDirty,false);
  assert.equal(p.elements.get('channel-enabled').checked,false);
  assert.equal(p.elements.get('channel-import-existing').checked,true);
  p.elements.get('channel-import-existing').checked=false;p.markChannelDirty();
  await p.submitChannel({preventDefault(){}});
  assert.equal(requests[1].expected_revision,2);
  assert.equal(current.enabled,false);
  assert.equal(current.import_existing,false);
  assert.equal(p.state.channelDirty,false);
  results.push({regression:'channel_compare_and_swap',stale_save_rejected:true,draft_preserved:true,explicit_reset_and_fresh_save:true});
}

// 2. Neither a button click nor direct action invocation may retry a blocked
// upload while a review draft is unsaved. A failed review also keeps this gate.
{
  const jid='0123456789abcdef01234567';
  const original='Previously saved title';
  const proposed='Publisher selected replacement';
  const serverJob={id:jid,state:'blocked',mode:'upload',title:original,kind:'kick_vod',created:1,result:{publication:{title:original,description:''},media:[],shorts:[]},review:{title:original}};
  const requests=[];
  let failReview=true;
  const p=harness(async(url,opts)=>{
    requests.push({url,method:opts.method,body:opts.body&&JSON.parse(opts.body)});
    if(opts.method==='POST'&&url.endsWith('/review')) {
      if(failReview)return new Response(JSON.stringify({error:'Review save failed'}),{status:503});
      const body=JSON.parse(opts.body);serverJob.title=body.title;serverJob.review={title:body.title};
      return new Response(JSON.stringify({ok:true,review:serverJob.review,metadata_locked:false}));
    }
    if(opts.method==='POST') { assert.equal(url,`/api/jobs/${jid}/retry`); serverJob.state='queued'; return new Response(JSON.stringify({ok:true,id:jid}),{status:202}); }
    assert.equal(url,`/api/jobs/${jid}`);
    return new Response(JSON.stringify({job:serverJob,metadata_locked:false,artifacts:[],logs:[]}));
  });
  Object.assign(p.state,{connected:true,token:'synthetic-test-key',runtime:{paused:false,revision:1},status:{dry_run:false,privacy:'private',upload_shorts:false,capabilities:{youtube:{ready:true}}},detail:{job:JSON.parse(JSON.stringify(serverJob)),metadata_locked:false},detailId:jid,dirty:true});
  p.elements.get('review-title').value=proposed;
  p.elements.get('review-description').value='';
  p.updateActions();
  assert.equal(p.elements.get('retry-job').disabled,true);
  assert.equal(p.elements.get('upload-job').disabled,true);
  const accepted=await p.detailAction('retry',{},'Retry accepted');
  assert.equal(accepted,false);
  assert.equal(p.state.dirty,true);
  assert.equal(p.elements.get('review-title').value,proposed);
  assert.equal(serverJob.title,original);
  assert.equal(requests.length,0);
  assert.equal(await p.detailAction('review',{title:proposed},'Review saved'),false);
  assert.equal(p.state.dirty,true);
  assert.equal(await p.detailAction('retry',{},'Retry accepted'),false);
  assert.equal(requests.some(r=>r.url.endsWith('/retry')),false);
  failReview=false;
  assert.equal(await p.detailAction('review',{title:proposed},'Review saved'),true);
  assert.equal(p.state.dirty,false);
  assert.equal(p.elements.get('retry-job').disabled,false);
  assert.equal(await p.detailAction('retry',{},'Retry accepted'),true);
  assert.equal(serverJob.title,proposed);
  assert.equal(serverJob.state,'queued');
  results.push({regression:'retry_preserves_review_draft',unsaved_retry_blocked:true,failed_save_retry_blocked:true,retry_after_confirmed_save:true});
}

// 3. Corruption overrides the previously active display, rejects old in-flight
// snapshots, and can be repaired only to paused before a separate resume.
{
  const requests=[];
  const control={paused:true,revision:0,configuration_error:true};
  const p=harness(async(url,opts)=>{
    assert.equal(url,'/api/runtime');const body=JSON.parse(opts.body);requests.push(body);
    assert.equal(body.expected_revision,control.revision);
    if(control.configuration_error)assert.equal(body.paused,true);
    Object.assign(control,{paused:body.paused,revision:control.revision+1,configuration_error:false});
    return new Response(JSON.stringify(control));
  });
  Object.assign(p.state,{connected:true,token:'synthetic-test-key'});
  assert.equal(p.acceptRuntimeSnapshot({paused:false,revision:5}),true);
  const oldEpoch=p.state.runtimeEpoch;
  const accepted=p.acceptRuntimeSnapshot({paused:true,revision:0,configuration_error:true,message:'Runtime state is invalid; processing is paused.'});
  assert.equal(accepted,true);
  assert.equal(p.state.runtime.paused,true);
  assert.equal(p.runtimeBlocked(),true);
  assert.notEqual(p.state.runtimeLoadError,'');
  assert.equal(p.acceptRuntimeSnapshot({paused:false,revision:5},oldEpoch),false);
  p.renderRuntime();
  assert.equal(p.elements.get('runtime-title').textContent,'İşlemler duraklatıldı');
  assert.equal(p.elements.get('runtime-toggle').textContent,'Duraklatma ayarını onar');
  assert.equal(p.elements.get('runtime-toggle').disabled,false);
  const corruptEpoch=p.state.runtimeEpoch;
  await p.toggleRuntime();
  assert.equal(requests.length,1);assert.equal(requests[0].paused,true);
  assert.equal(p.state.runtime.paused,true);assert.equal(p.runtimeBlocked(),true);
  assert.equal(p.state.runtime.configuration_error,false);
  assert.equal(p.elements.get('runtime-toggle').textContent,'İnternet işlemlerini aç');
  await p.toggleRuntime();
  assert.equal(requests.length,2);assert.equal(requests[1].paused,false);
  assert.equal(p.state.runtime.paused,false);assert.equal(p.runtimeBlocked(),false);
  assert.equal(p.acceptRuntimeSnapshot({paused:true,revision:0,configuration_error:true},corruptEpoch),false);
  results.push({regression:'corrupt_runtime_safe_recovery',error_shown_and_work_blocked:true,stale_snapshots_rejected:true,repair_keeps_paused:true,separate_explicit_resume:true});
}

// 4. Logout must release a channel operation's busy flag immediately. A late
// completion from that session cannot release a new session's busy operation.
{
  const verified=[];
  for(const operation of ['reset','submit','scan']) {
    const held=[];
    const p=harness((url,opts)=>{
      if(url==='/api/session/logout'||url==='/api/session')return Promise.resolve(new Response('{"ok":true}'));
      assert.ok(url==='/api/channel'||url==='/api/channel/scan');
      return new Promise(resolve=>held.push({url,method:opts.method,resolve}));
    });
    const oldChannel={url:'https://kick.com/jantoo',enabled:true,import_existing:true,revision:1,scan_requested:false};
    Object.assign(p.state,{connected:true,token:'old-synthetic-session',channel:{...oldChannel},channelDirty:operation!=='scan',channelDraftRevision:1,runtime:{paused:false,revision:1}});
    p.elements.get('channel-url').value=oldChannel.url;
    p.elements.get('channel-enabled').checked=true;
    p.elements.get('channel-import-existing').checked=true;
    const pending=operation==='reset'?p.resetChannel():operation==='submit'?p.submitChannel({preventDefault(){}}):p.scanChannel();
    assert.equal(held.length,1,operation+' must start its request');
    assert.equal(p.state.channelBusy,true);
    await p.logout();
    assert.equal(p.state.channelBusy,false,operation+' must not strand channel controls after logout');
    assert.equal(p.state.connected,false);
    assert.equal(p.state.channel,null);
    assert.equal(await p.establishSession('new-synthetic-session'),true);
    const newChannel={url:'https://kick.com/newchannel',enabled:false,import_existing:false,revision:7,scan_requested:false};
    Object.assign(p.state,{connected:true,channel:{...newChannel},channelDirty:true,channelDraftRevision:7,runtime:{paused:false,revision:2}});
    const newer=p.resetChannel();
    assert.equal(held.length,2,operation+' logout must allow a new session operation');
    assert.equal(p.state.channelBusy,true);
    held[0].resolve(new Response(JSON.stringify({...oldChannel,revision:2,scan_requested:operation==='scan'}),{status:operation==='reset'?200:202}));
    await pending;
    assert.equal(p.state.channelBusy,true,operation+' completion from the old session must not clear the new busy flag');
    assert.equal(p.state.channel.url,newChannel.url);
    assert.equal(p.state.channel.revision,7);
    assert.equal(p.state.channelDirty,true);
    held[1].resolve(new Response(JSON.stringify(newChannel)));
    await newer;
    assert.equal(p.state.channelBusy,false);
    assert.equal(p.state.channelDirty,false);
    assert.equal(p.state.channel.url,newChannel.url);
    verified.push(operation);
  }
  results.push({regression:'channel_session_operation_fences',logout_releases_busy:true,late_completion_preserves_new_busy:true,operations:verified});
}

export const auditRegressionReport={ok:true,network_access:'none; in-memory fetch',proofs:results};
if(path.resolve(process.argv[1]||'')===fileURLToPath(import.meta.url))console.log(JSON.stringify(auditRegressionReport,null,2));
