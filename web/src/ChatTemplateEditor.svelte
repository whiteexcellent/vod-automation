<script lang="ts">
  import {api} from './api'
  import {adminSession} from './admin-session.ts'
  import {defaultChatTemplate,validChatTemplate,decodeChatTemplate,encodeChatTemplate,panelOrigin,rowHeight,fonts} from './chat-template'
  import type {ChatTemplate} from './chat-template'
  let {lang,assetID,sourceProof,value,disabled,onChange}:{lang:'tr'|'en';assetID:string;sourceProof:string;value:ChatTemplate|null;disabled:boolean;onChange:(v:ChatTemplate|null)=>void}=$props()
  const t=(en:string,tr:string)=>lang==='tr'?tr:en
  let admin=$state(adminSession.view())
  $effect(()=>adminSession.subscribe(v=>admin=v))
  const mediaReady=$derived(admin.mode==='legacy'||admin.mode==='authenticated'&&admin.mediaReady)
  let input=$state<HTMLInputElement>()
  let meta=$state({width:0,height:0})
  let status=$state('')
  let loading=$state(false)
  const storageKey='vod-chat-template-v1'
  $effect(()=>{sourceProof;admin.generation;mediaReady;meta={width:0,height:0}})
  function releaseMedia(video:HTMLVideoElement){return {destroy(){video.pause();video.removeAttribute('src');video.load()}}}
  const fields=[
    ['canvas_width','Canvas width','Tuval genişliği',64,8192],['canvas_height','Canvas height','Tuval yüksekliği',64,8192],
    ['width','Panel width','Panel genişliği',1,8192],['height','Panel height','Panel yüksekliği',1,8192],
    ['x','Horizontal margin','Yatay kenar boşluğu',0,8192],['y','Vertical margin','Dikey kenar boşluğu',0,8192],
    ['font_size','Font size','Yazı boyutu',8,256],['max_lines','Maximum rows','En fazla satır',1,32],
    ['message_duration_ms','Display time (ms)','Mesaj süresi (ms)',100,60000],['timestamp_offset_ms','Time offset (ms)','Zaman kaydırma (ms)',-86400000,86400000],
    ['row_spacing','Extra row spacing (px)','Ek satır aralığı (px)',0,64],['fade_ms','Message fade (ms)','Mesaj solması (ms)',0,1000]
  ] as const
  const good=$derived(value!==null&&validChatTemplate(value))
  const origin=$derived(value&&good?panelOrigin(value):null)
  const mismatch=$derived(!!value&&meta.width>0&&(value.canvas_width!==meta.width||value.canvas_height!==meta.height))
  function set(key:keyof ChatTemplate,v:string|number){if(value&&!disabled&&(typeof v==='string'||Number.isFinite(v)))onChange({...value,[key]:v})}
  function reset(){if(!disabled)onChange(defaultChatTemplate(meta.width>=64&&meta.width<=8192?meta.width:1920,meta.height>=64&&meta.height<=8192?meta.height:1080))}
  function loadStored(){try{const raw=localStorage.getItem(storageKey);if(!raw)throw new Error('No saved template');onChange(decodeChatTemplate(raw));status=t('Browser preset loaded.','Tarayıcı şablonu yüklendi.')}catch{status=t('No valid browser preset.','Geçerli tarayıcı şablonu yok.')}}
  function saveStored(){if(!value||!good)return;try{localStorage.setItem(storageKey,encodeChatTemplate(value));status=t('Preset saved in this browser.','Şablon bu tarayıcıda saklandı.')}catch{status=t('Browser storage unavailable. Export JSON instead.','Tarayıcı depolaması kullanılamıyor. JSON dışa aktarın.')}}
  function download(){if(!value||!good)return;const href=URL.createObjectURL(new Blob([encodeChatTemplate(value)],{type:'application/json'}));const a=document.createElement('a');a.href=href;a.download='vod-chat-template.json';a.click();setTimeout(()=>URL.revokeObjectURL(href),1000)}
  async function upload(e:Event){const el=e.currentTarget as HTMLInputElement,file=el.files?.[0];el.value='';if(!file||disabled||loading)return;loading=true;try{if(file.size>16384)throw new Error('Too large');const decoded=decodeChatTemplate(await file.text());if(!disabled){onChange(decoded);status=t('Template imported. Check canvas against source.','Şablon alındı. Tuvali kaynakla karşılaştırın.')}}catch{status=t('Invalid template or file exceeds 16 KiB.','Geçersiz şablon veya dosya 16 KiB sınırını aşıyor.')}finally{loading=false}}
</script>
<div class="template-editor">
  <label class="check-label"><input type="checkbox" checked={value!==null} {disabled} onchange={e=>e.currentTarget.checked?reset():onChange(null)}/>{t('Custom chat template','Özel sohbet şablonu')}</label>
  {#if value}
    {#if /^[a-f0-9]{32}$/.test(assetID)&&sourceProof&&mediaReady&&!disabled}
      {#key sourceProof}
        <!-- svelte-ignore a11y_media_has_caption -->
        <video class="metadata-video" data-source={sourceProof} src={api.content(assetID)} use:releaseMedia preload="metadata" onloadedmetadata={e=>{if(mediaReady&&e.currentTarget.dataset.source===sourceProof)meta={width:e.currentTarget.videoWidth,height:e.currentTarget.videoHeight}}} onerror={e=>{if((e.currentTarget as HTMLVideoElement).dataset.source===sourceProof)meta={width:0,height:0}}}></video>
      {/key}
    {/if}
    <p class="hint">{t('Canvas must exactly match the source video. Unsupported browser formats may require manual dimensions.','Tuval kaynak videoyla birebir aynı olmalı. Tarayıcının desteklemediği biçimlerde çözünürlüğü elle girin.')}</p>
    {#if meta.width>0}<p class="hint">{t('Source','Kaynak')}: {meta.width} × {meta.height}{mismatch?' · '+t('Mismatch: core will reject this template.','Uyumsuz: çekirdek şablonu reddeder.'):''}</p>{/if}
    <div class="button-group wrap"><button class="secondary" {disabled} onclick={reset}>{t('Reset to source defaults','Kaynak varsayılanlarına dön')}</button><button class="secondary" {disabled} onclick={loadStored}>{t('Load browser preset','Tarayıcı şablonunu yükle')}</button><button class="secondary" disabled={disabled||!good} onclick={saveStored}>{t('Save browser preset','Tarayıcı şablonunu kaydet')}</button><button class="secondary" disabled={disabled||!good} onclick={download}>{t('Export template JSON','Şablonu JSON dışa aktar')}</button><button class="secondary" disabled={disabled||loading} onclick={()=>input?.click()}>{t('Import template JSON','Şablonu JSON içe aktar')}</button><input class="hidden" type="file" accept=".json,application/json" bind:this={input} onchange={upload}/></div>
    <label class="field">{t('Panel anchor','Panel köşesi')}<select {disabled} value={value.position} onchange={e=>set('position',e.currentTarget.value)}><option value="top_left">{t('Top left','Sol üst')}</option><option value="top_right">{t('Top right','Sağ üst')}</option><option value="bottom_left">{t('Bottom left','Sol alt')}</option><option value="bottom_right">{t('Bottom right','Sağ alt')}</option></select></label>
    <div class="template-fields">{#each fields as [key,en,tr,min,max]}<label class="field">{t(en,tr)}<input type="number" {min} {max} step="1" value={value[key]??0} {disabled} onchange={e=>set(key,e.currentTarget.valueAsNumber)}/></label>{/each}</div>
    <label class="field">{t('Font family (installed fonts)','Yazı tipi (sistem fontları)')}<select {disabled} value={value.font_family??'Arial'} onchange={e=>set('font_family',e.currentTarget.value)}>{#each fonts as font}<option value={font}>{font}</option>{/each}</select></label>
    <div class="template-fields">
      <label class="field">{t('Font color (RGB/RGBA)','Yazı rengi (RGB/RGBA)')}<input value={value.font_color} maxlength="9" {disabled} oninput={e=>set('font_color',e.currentTarget.value)}/></label>
      <label class="field">{t('Panel color (last two hex digits = opacity)','Panel rengi (son iki hex basamak = opaklık)')}<input value={value.background_color} maxlength="9" {disabled} oninput={e=>set('background_color',e.currentTarget.value)}/></label>
    </div>
    {#if good&&origin}
      <div class="chat-template-preview" style:aspect-ratio={value.canvas_width+'/'+value.canvas_height}>
        <div class="preview-chat" style:left={(origin.left/value.canvas_width*100)+'%'} style:top={(origin.top/value.canvas_height*100)+'%'} style:width={(value.width/value.canvas_width*100)+'%'} style:height={(value.height/value.canvas_height*100)+'%'} style:background={value.background_color} style:color={value.font_color} style:font-family={(value.font_family??'Arial')+',sans-serif'} style:font-size={(value.font_size/value.canvas_width*100)+'cqw'} style:line-height={(rowHeight(value.font_size)+(value.row_spacing??0))/value.font_size} style:padding={(4/value.canvas_width*100)+'cqw'}>
          {#each Array.from({length:Math.min(value.max_lines,8)},(_,i)=>i+1) as n}<div>Viewer{n}: {t('Sample message','Örnek mesaj')}</div>{/each}
        </div>
      </div>
      <p class="hint">{t('Approximate geometry preview with sample messages. Actual text uses libass and installed fonts.','Örnek mesajlarla yaklaşık yerleşim. Gerçek yazı libass ve sistem fontlarını kullanır.')}</p>
    {:else}<p class="hint warning-text">{t('Invalid dimensions, colors, row capacity or timing.','Çözünürlük, renk, satır kapasitesi veya zamanlama geçersiz.')}</p>{/if}
    {#if status}<p class="hint" role="status">{status}</p>{/if}
  {/if}
</div>
<style>
  .template-editor{display:grid;gap:.7rem;border:1px solid var(--border,#555);padding:12px;border-radius:8px}
  .template-fields{display:grid;grid-template-columns:repeat(auto-fit,minmax(145px,1fr));gap:.6rem}
  .metadata-video{display:none}
  .chat-template-preview{position:relative;width:100%;max-width:500px;background:#242a31;container-type:inline-size;overflow:hidden}
  .preview-chat{position:absolute;box-sizing:border-box;overflow:hidden;font-family:Arial,sans-serif}
  .preview-chat div{white-space:nowrap;overflow:hidden}
</style>
