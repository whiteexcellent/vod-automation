<script lang="ts">
  import { api } from './api'
  import type { ResourcePlan, ResourceSettings } from './api'
  let { lang, allowed, plan, onSaved }: { lang: 'tr'|'en'; allowed: boolean; plan?: ResourcePlan; onSaved: (value: ResourcePlan)=>void } = $props()
  const t = (en: string,tr: string) => lang === 'tr' ? tr : en
  let profile = $state<ResourceSettings['profile']>('balanced')
  let download = $state(0)
  let upload = $state(0)
  let dirty = $state(false)
  let saving = $state(false)
  let message = $state('')
  $effect(() => {
    if(plan && !dirty && !saving) {
      profile=plan.profile
      download=plan.download_bytes_per_second/1024
      upload=plan.upload_bytes_per_second/1024
    }
  })
  const validRate = (v: number) => Number.isFinite(v) && (v===0 || (v>=64 && v<=1048576)) && Number.isSafeInteger(v*1024)
  async function save(){
    if(!allowed || saving || !validRate(download) || !validRate(upload)) return
    saving=true;message=''
    try {
      const value=await api.saveResources({profile,download_bytes_per_second:download*1024,upload_bytes_per_second:upload*1024})
      onSaved(value); dirty=false
      message=t('Saved. Applies to future jobs.','Kaydedildi. Sonraki işlere uygulanır.')
    }catch(e){message=e instanceof Error ? e.message : String(e)}
    finally {saving=false}
  }
</script>
<section class="panel">
  <div class="panel-head"><h2>{t('Resource settings','Kaynak ayarları')}</h2>{#if plan}<span class="subtle">{plan.threads} {t('threads','iş parçacığı')}</span>{/if}</div>
  <div class="padded">
    <form onsubmit={e=>{e.preventDefault();void save()}}>
      <label class="field">{t('Performance profile','Performans profili')}
        <select bind:value={profile} onchange={()=>dirty=true} disabled={!allowed||saving}>
          <option value="eco">{t('Eco','Ekonomik')}</option>
          <option value="balanced">{t('Balanced','Dengeli')}</option>
          <option value="performance">{t('Performance','Performans')}</option>
        </select>
      </label>
      <label class="field">{t('Download cap (KiB/s)','İndirme sınırı (KiB/sn)')}<input type="number" min="0" max="1048576" step="1" bind:value={download} oninput={()=>dirty=true} disabled={!allowed||saving}/></label>
      <label class="field">{t('Upload cap (KiB/s)','Yükleme sınırı (KiB/sn)')}<input type="number" min="0" max="1048576" step="1" bind:value={upload} oninput={()=>dirty=true} disabled={!allowed||saving}/></label>
      <p class="hint">{t('0 = unlimited; other rates must be at least 64 KiB/s. Profiles change future jobs, not resolution or FPS. Thread limits are per codec/filter, not an OS quota.','0 = sınırsız; diğer değerler en az 64 KiB/sn olmalı. Profil sonraki işleri etkiler, çözünürlüğü veya FPS’i değiştirmez. İş parçacığı sınırı kodek/filtre başınadır, işletim sistemi kotası değildir.')}</p>
      <button class="primary" type="submit" disabled={!allowed||saving||!dirty||!validRate(download)||!validRate(upload)}>{saving?t('Saving…','Kaydediliyor…'):t('Save settings','Ayarları kaydet')}</button>
    </form>
    {#if message}<p class="hint" role="status">{message}</p>{/if}
  </div>
</section>
