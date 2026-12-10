<script lang="ts">
 import {onMount} from 'svelte'
 import type {Health} from './api'
 let {lang,health,online,demo}:{lang:'tr'|'en';health:Health|null;online:boolean;demo:boolean}=$props()
 const t=(en:string,tr:string)=>lang==='tr'?tr:en
 const enabled=$derived(online&&!demo&&health?.capabilities.remote_roles?.available===true)
 const agentMode=$derived(health?.capabilities.remote_agent?.available===true)
 type Device={id:string;scope:string;label:string;last_seen_ms:number;revoked_ms?:number}
 type RemoteJob={id:string;scope:string;kind:string;state:string;owner_id?:string;reason?:string;result?:{artifact_location?:string;local_result?:unknown}}
 type AgentStatus={device_id:string;scope:string;state:string;job_id?:string;progress:number;last_contact_ms?:number}
 let devices=$state<Device[]>([]),jobs=$state<RemoteJob[]>([]),agent=$state<AgentStatus|null>(null),busy=$state(false),note=$state(''),code=$state(''),expires=$state(0)
 let scope=$state('default'),kind=$state('media_probe'),asset=$state(''),url=$state(''),name=$state(''),authorized=$state(false),key=$state('')
 let timer:ReturnType<typeof setInterval>
 async function req<T>(path:string,body?:unknown,post=false):Promise<T>{
  const r=await fetch('/api/v1/remote/'+path,{method:post||body!==undefined?'POST':'GET',headers:body===undefined?undefined:{'Content-Type':'application/json'},body:body===undefined?undefined:JSON.stringify(body),cache:'no-store',signal:AbortSignal.timeout(10000)})
  if(!r.ok)throw new Error('HTTP '+r.status)
  return await r.json()
 }
 async function refresh(){
  if(!enabled||busy)return
  busy=true
  try{
   if(agentMode){agent=await req<AgentStatus>('agent')}
   else{const [d,j]=await Promise.all([req<Device[]>('devices'),req<RemoteJob[]>('jobs')]);devices=d;jobs=j}
   note=''
  }catch(e){note=String(e)}finally{busy=false}
 }
 async function enroll(){
  if(!enabled||agentMode||busy||!validScope)return
  busy=true;code='';note=''
  try{const r=await req<{code:string;expires_in_seconds:number}>('enrollments',{scope});code=r.code;expires=Date.now()+r.expires_in_seconds*1000}
  catch(e){note=String(e)}finally{busy=false}
 }
 async function queue(){
  if(!enabled||agentMode||busy||!validScope||!key.trim())return
  if(!confirm(t('Submit this work to the selected agent scope?','Bu iş seçili ajan kapsamına gönderilsin mi?')))return
  busy=true;note=''
  try{await req('jobs',{scope,kind,key:key.trim(),payload:kind==='media_probe'?{asset_id:asset.trim()}:{url:url.trim(),name:name.trim(),authorized}});authorized=false;key='';note=t('Job recorded.','İş kaydedildi.')}
  catch(e){note=String(e)}finally{busy=false}
  await refresh()
 }
 async function action(path:string){
  if(!enabled||busy||!confirm(t('Request cancellation or revocation? Running work may require review.','İptal veya yetki kaldırma istensin mi? Çalışan iş inceleme gerektirebilir.')))return
  busy=true
  try{await req(path,undefined,true)}catch(e){note=String(e)}finally{busy=false}
  await refresh()
 }
 const validScope=$derived(/^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/.test(scope))
 const validJob=$derived(validScope&&/^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$/.test(key)&&(kind==='media_probe'?/^[a-f0-9]{32}$/.test(asset):authorized&&url.startsWith('https://')&&!!name.trim()))
 onMount(()=>{void refresh();timer=setInterval(()=>{if(code&&Date.now()>=expires)code='';void refresh()},10000);return()=>{clearInterval(timer);code=''}})
</script>
<section class="panel"><div class="panel-head"><h2>{t('Hybrid coordinator / agent','Hibrit koordinatör / ajan')}</h2><button class="quiet" disabled={!enabled||busy} onclick={refresh}>{t('Refresh','Yenile')}</button></div>
<div class="stack-form">
<p class="hint">{t('The Studio stays local. Only an explicitly configured TLS agent endpoint accepts remote work. Media stays on the agent; no automatic cross-device transfer or upload.','Stüdyo yerel kalır. Yalnızca açıkça yapılandırılmış TLS ajan ucu uzak iş kabul eder. Medya ajanda kalır; cihazlar arası otomatik aktarım veya yükleme yoktur.')}</p>
{#if !enabled}<p>{health?.capabilities.remote_roles?.reason||t('Configure the coordinator or agent using documented CLI flags.','Koordinatör veya ajanı belgelenmiş komut satırı seçenekleriyle yapılandırın.')}</p>
{:else if agentMode}
 {#if agent}<p><strong>{agent.state}</strong> · {agent.scope} · {agent.device_id.slice(0,8)}</p>{#if agent.job_id}<progress max="100" value={agent.progress}></progress>{/if}<p class="hint">{t('Last successful contact','Son başarılı bağlantı')}: {agent.last_contact_ms?new Date(agent.last_contact_ms).toLocaleString():'—'}</p>{/if}
{:else}
 <label class="field">{t('Agent scope','Ajan kapsamı')}<input bind:value={scope} maxlength="64"/></label>
 <button class="secondary" disabled={busy||!validScope} onclick={enroll}>{t('Generate single-use enrollment code','Tek kullanımlık kayıt kodu oluştur')}</button>
 {#if code}<p class="hint">{t('Sensitive one-time code, expires in ten minutes. Enter via agent stdin; do not share.','Hassas tek kullanımlık kod; on dakika geçerli. Ajanın standart girdisine girin, paylaşmayın.')}</p><input readonly value={code} aria-label={t('Enrollment code','Kayıt kodu')}/>{/if}
 <h3>{t('Devices','Cihazlar')}</h3>
 {#each devices as d}<div class="cap-row"><div><strong>{d.label}</strong><p class="hint">{d.scope} · {d.id.slice(0,8)} · {d.last_seen_ms?new Date(d.last_seen_ms).toLocaleString():'—'}</p></div>{#if d.revoked_ms}<span>{t('Revoked','Yetki kaldırıldı')}</span>{:else}<span>{Date.now()-d.last_seen_ms>60000?t('Last contact stale','Son bağlantı eski'):t('Recently contacted','Yakın zamanda bağlandı')}</span><button class="quiet" disabled={busy} onclick={()=>action('devices/'+encodeURIComponent(d.id)+'/revoke')}>{t('Revoke','Yetkiyi kaldır')}</button>{/if}</div>{:else}<p class="hint">{t('No enrolled devices','Kayıtlı cihaz yok')}</p>{/each}
 <h3>{t('Remote job','Uzak iş')}</h3>
 <label class="field">{t('Job type','İş türü')}<select bind:value={kind}><option value="media_probe">{t('Inspect existing agent asset','Ajandaki mevcut medyayı incele')}</option><option value="media_download">{t('Authorized HTTPS download','İzinli HTTPS indirme')}</option><option value="media_hls_download">{t('Authorized finite HLS','İzinli sonlu HLS')}</option></select></label>
 <label class="field">{t('Stable unique job key','Kalıcı benzersiz iş anahtarı')}<input bind:value={key} maxlength="128" placeholder="vod-123"/></label>
 {#if kind==='media_probe'}<label class="field">{t('Agent asset ID (32 hex)','Ajan medya kimliği (32 hex)')}<input bind:value={asset} maxlength="32"/></label>{:else}<label class="field">HTTPS URL<input bind:value={url} oninput={()=>authorized=false}/></label><label class="field">{t('File name','Dosya adı')}<input bind:value={name}/></label><label class="check-label"><input type="checkbox" bind:checked={authorized}/>{t('I have download permission','İndirme yetkim var')}</label>{/if}
 <button class="primary" disabled={busy||!validJob} onclick={queue}>{t('Submit to coordinator','Koordinatöre gönder')}</button>
 {#each jobs as j}<div class="cap-row"><div><strong>{j.kind} · {j.scope}</strong><p class="hint">{j.id.slice(0,8)} · {j.reason||''}</p>{#if j.result}<div class="hint">{t('Result metadata only; asset on agent.','Yalnızca sonuç bilgisi; dosya ajanda.')}<details><summary>{t('Result','Sonuç')}</summary><pre style="white-space:pre-wrap;overflow-wrap:anywhere">{JSON.stringify(j.result.local_result,null,2)}</pre></details></div>{/if}</div><span>{j.state}</span>{#if ['queued','leased'].includes(j.state)}<button class="quiet" disabled={busy} onclick={()=>action('jobs/'+encodeURIComponent(j.id)+'/cancel')}>{t('Cancel','İptal')}</button>{/if}</div>{/each}
{/if}
{#if note}<p role="status">{note}</p>{/if}
</div></section>
<section class="panel"><div class="panel-head"><h2>{t('Offline backup and recovery','Çevrimdışı yedek ve kurtarma')}</h2></div><div class="stack-form"><p>{t('Stop Studio/Core first. Run the bundled maintenance command with explicit absolute paths. Restore only into a new directory.','Önce Studio/Core uygulamasını kapatın. Paket içindeki bakım komutunu tam dosya yollarıyla çalıştırın. Yalnızca yeni bir klasöre geri yükleyin.')}</p><code>vod-maintenance backup --data-dir PATH --archive NEW.zip</code><code>vod-maintenance verify --archive BACKUP.zip</code><code>vod-maintenance restore --archive BACKUP.zip --data-dir NEW_PATH</code><p class="hint">{t('Backup is not encrypted. Account credentials and remote state are excluded. Restored automation starts paused.','Yedek şifreli değildir. Hesap kimlik bilgileri ve uzak durum hariç tutulur. Geri yüklenen otomasyon duraklatılmış başlar.')}</p></div></section>
