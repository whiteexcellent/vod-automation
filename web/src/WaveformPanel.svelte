<script lang="ts">
  import { onDestroy, untrack } from 'svelte'
  import type { Asset, Job } from './api'
  import {
    WAVEFORM_MAX_MS, waveformSource, waveformPayload, waveformPayloadMatches, sameWaveformSource,
    validWaveformScope, newWaveformRunKey, createWaveformJob, getWaveformJob, cancelWaveformJob,
    parseWaveformResult, verifyWaveformSource, WaveformHTTPError,
    type WaveformPayload, type WaveformResult, type WaveformScope
  } from './audio-waveform'

  let { lang, source, durationMS, dataId, instanceId, enabled, unavailableReason, jobs, onChanged }: {
    lang: 'tr'|'en'; source: Asset; durationMS: number; dataId: string; instanceId: string
    enabled: boolean; unavailableReason: string; jobs: readonly Job[]; onChanged: (job: Job) => void
  } = $props()
  const t = (en:string,tr:string) => lang === 'tr' ? tr : en
  let startMS = $state<number|undefined>(0)
  let endMS = $state<number|undefined>(untrack(()=>durationMS>=100 ? Math.min(10000,Math.floor(durationMS)) : 10000))
  let bins = $state<number|undefined>(128)
  let pending = $state<{key:string;payload:WaveformPayload}|null>(null)
  let expected = $state<WaveformPayload|null>(null)
  let job = $state<Job|null>(null)
  let result = $state<WaveformResult|null>(null)
  let busy = $state(false)
  let error = $state('')
  let alive = true
  let controller: AbortController|null = null
  let observed = ''
  const scope = $derived<WaveformScope>({dataId,instanceId})
  const eligible = $derived(enabled && validWaveformScope(scope) && waveformSource(source))
  const request = $derived(waveformPayload(source,startMS,endMS,bins,durationMS))
  const active = $derived(job?.state==='queued'||job?.state==='running'||job?.state==='waiting_space')
  const locked = $derived(busy||!!pending||active)
  const displayedResult = $derived(eligible&&request&&expected&&waveformPayloadMatches(request,expected)?result:null)
  const status = (j:Job) => j.cancel_requested&&j.state==='running'?t('Cancel requested','İptal istendi'):({
    queued:t('Queued','Sırada'),running:t('Running','Çalışıyor'),succeeded:t('Completed','Tamamlandı'),
    failed:t('Failed','Başarısız'),canceled:t('Canceled','İptal edildi'),needs_review:t('Needs review','İnceleme gerekli'),
    waiting_space:t('Waiting for space','Disk alanı bekleniyor')
  })[j.state]
  const stamp = (j:Job) => [j.id,j.updated_at,j.state,j.cancel_requested,j.progress,j.attempts].join(':')
  const number = (v:number) => v===0?'0':v.toPrecision(4)
  const y = (v:number, peak:number) => 40-38*v/Math.max(1,peak)

  function begin(){
    controller?.abort()
    const c=new AbortController()
    controller=c;busy=true;error=''
    const selected=$state.snapshot(source), selectedScope={...scope}
    const current=()=>alive&&controller===c&&!c.signal.aborted&&eligible&&sameWaveformSource(source,selected)&&
      scope.dataId===selectedScope.dataId&&scope.instanceId===selectedScope.instanceId
    return {c,selected,selectedScope,current}
  }
  function finish(c:AbortController){if(alive&&controller===c)busy=false}
  function report(e:unknown,submission=false){
    const code=e instanceof WaveformHTTPError?' (HTTP '+e.status+')':''
    error=(submission
      ? t('Submission could not be confirmed. Check the queue; retry uses the same run identity.','Gönderim doğrulanamadı. Kuyruğu kontrol edin; tekrar deneme aynı işlem kimliğini kullanır.')
      : t('Current analysis or source could not be verified. Refresh before using any result.','Güncel analiz veya kaynak doğrulanamadı. Sonucu kullanmadan önce yenileyin.'))+code
  }
  async function accept(j:Job,p:WaveformPayload,op:ReturnType<typeof begin>){
    if(!op.current())return
    job=j;expected=p;result=null;onChanged(j)
    if(j.state==='succeeded'){
      const verified=await verifyWaveformSource(op.selectedScope,op.selected,op.c.signal)
      if(!op.current())return
      const parsed=parseWaveformResult(j,p,verified,j.id)
      if(!parsed){error=t('Completed job has no valid matching waveform result.','Tamamlanan işin eşleşen geçerli waveform sonucu yok.');return}
      result=parsed
    }
  }
  async function analyze(){
    if(!eligible||busy||active||(!pending&&!request))return
    const op=begin()
    try{
      const submission=pending??{key:newWaveformRunKey(),payload:$state.snapshot(request!)}
      pending=submission;expected=null;job=null;result=null
      const j=await createWaveformJob(op.selectedScope,submission.payload,submission.key,op.selected,op.c.signal)
      if(!op.current())return
      pending=null
      await accept(j,submission.payload,op)
    }catch(e){
      if(op.current()){
        const definitive=e instanceof WaveformHTTPError&&e.status>=400&&e.status<500
        if(definitive)pending=null
        if(pending)report(e,true)
        else report(e)
      }
    }finally{finish(op.c)}
  }
  async function refresh(){
    if(!eligible||busy||!job||!expected)return
    const id=job.id,p=$state.snapshot(expected),op=begin()
    result=null
    try{
      const j=await getWaveformJob(op.selectedScope,id,p,op.c.signal)
      await accept(j,p,op)
    }catch(e){if(op.current())report(e)}finally{finish(op.c)}
  }
  async function cancel(){
    if(!eligible||busy||!job||!expected||!active||job.cancel_requested)return
    const id=job.id,p=$state.snapshot(expected),op=begin()
    result=null
    try{
      const j=await cancelWaveformJob(op.selectedScope,id,p,op.c.signal)
      await accept(j,p,op)
    }catch(e){if(op.current())report(e)}finally{finish(op.c)}
  }

  // Parent SSE/poll records are notifications only. Read the exact job
  // and source through both Core identity fences before displaying results.
  // One refresh per changed notification; failed reads require a user retry.
  $effect(()=>{
    if(!eligible)untrack(()=>{
      controller?.abort()
      controller=null;busy=false;result=null;observed=''
    })
  })
  $effect(()=>{
    if(!eligible||busy||!job||!expected)return
    const latest=jobs.find(j=>j.id===job?.id)
    if(!latest)return
    const key=stamp(latest)
    if(key===observed)return
    observed=key
    if(key!==stamp(job))untrack(()=>void refresh())
  })
  onDestroy(()=>{alive=false;controller?.abort()})
</script>

<details class="waveform-panel">
  <summary>{t('Original-source audio waveform','Orijinal kaynak ses dalga biçimi')}</summary>
  <div class="waveform-body">
    <p class="hint">{t('Explicit read-only analysis of the original first audio stream. Native 48 kHz mono/stereo and a verified contiguous sample clock are required. No proxy, resampling, silent padding or output file.','Orijinal ilk ses akışının isteğe bağlı salt okunur analizi. Native 48 kHz mono/stereo ve doğrulanmış kesintisiz örnek saati gerekir. Proxy, yeniden örnekleme, sessizlik ekleme veya çıktı dosyası yoktur.')}</p>
    {#if !eligible}
      <p role="status" class="hint">{!waveformSource(source)?t('Select a verified original audio/video source, not a proxy or render.','Proxy veya render değil, doğrulanmış orijinal ses/video kaynağı seçin.'):unavailableReason||t('Analysis unavailable for this Core.','Bu çekirdekte analiz kullanılamıyor.')}</p>
    {:else}
      <p class="hint waveform-source">{source.name} · {source.sha256.slice(0,12)}…</p>
      <div class="waveform-fields">
        <label class="field">{t('Source start (ms)','Kaynak başlangıcı (ms)')}<input data-testid="waveform-start" type="number" min="0" max={WAVEFORM_MAX_MS-100} step="1" bind:value={startMS} disabled={locked}/></label>
        <label class="field">{t('Source end (ms)','Kaynak bitişi (ms)')}<input data-testid="waveform-end" type="number" min="100" max={durationMS>0?Math.min(WAVEFORM_MAX_MS,Math.floor(durationMS)):WAVEFORM_MAX_MS} step="1" bind:value={endMS} disabled={locked}/></label>
        <label class="field">{t('Waveform bins','Dalga biçimi dilimleri')}<input data-testid="waveform-bins" type="number" min="1" max="512" step="1" bind:value={bins} disabled={locked}/></label>
      </div>
      <p class="hint">{t('100–60,000 ms per analysis; 1–512 bins. Unknown duration is checked by the decoder.','Analiz başına 100–60.000 ms; 1–512 dilim. Bilinmeyen süre kod çözücü tarafından kontrol edilir.')}</p>
      <div class="button-group wrap">
        <button data-testid="waveform-analyze" class="secondary" disabled={busy||active||(!pending&&!request)} onclick={analyze}>{pending?t('Retry same submission','Aynı gönderimi tekrar dene'):t('Analyze source audio','Kaynak sesi analiz et')}</button>
        {#if job}
          <button data-testid="waveform-refresh" class="secondary" disabled={busy} onclick={refresh}>{t('Refresh analysis status','Analiz durumunu yenile')}</button>
          {#if active&&!job.cancel_requested}<button data-testid="waveform-cancel" class="secondary" disabled={busy} onclick={cancel}>{t('Cancel analysis','Analizi iptal et')}</button>{/if}
        {/if}
      </div>
      {#if pending}<p class="hint" role="status">{t('An unconfirmed submission retains its run identity. No automatic retry. You may inspect the task queue.','Doğrulanmamış gönderimin işlem kimliği korunur. Otomatik tekrar yoktur. İş kuyruğunu inceleyebilirsiniz.')}</p>{/if}
      {#if busy}<p class="hint" role="status">{t('Checking…','Kontrol ediliyor…')}</p>{/if}
      {#if job}
        <p data-testid="waveform-status" role="status" class="hint">{status(job)} · {job.progress}% · {job.id.slice(0,8)}</p>
        {#if job.error}<p class="hint error-text">{job.error}</p>{/if}
        {#if expected&&request&&!waveformPayloadMatches(request,expected)}<p class="hint">{t('Range changed; analyze explicitly to obtain a new result.','Aralık değişti; yeni sonuç için açıkça analiz başlatın.')}</p>{/if}
      {/if}
      {#if error}<p role="status" class="hint error-text">{error}</p>{/if}
      {#if displayedResult}
        <div data-testid="waveform-result" class="waveform-result">
          {#if displayedResult.analysis.status==='no_audio'}
            <p role="status">{t('No audio stream in the verified source. No waveform was invented.','Doğrulanmış kaynakta ses akışı yok. Yapay dalga biçimi oluşturulmadı.')}</p>
          {:else}
            {@const a=displayedResult.analysis}
            <p class="hint">{a.sample_rate} Hz · {a.channels===1?'Mono':'Stereo'} · {a.sample_count} {t('sample frames per channel','kanal başına örnek karesi')} · {displayedResult.start_ms}–{displayedResult.end_ms} ms</p>
            {#each a.channel_stats as s,c}
              <div class="waveform-channel">
                <strong>{t('Channel','Kanal')} {c+1}</strong>
                <svg viewBox="0 0 512 80" role="img" aria-label={t('Source waveform minimum and maximum per bin','Kaynak dalga biçimi, dilim başına minimum ve maksimum')}>
                  <line x1="0" x2="512" y1="40" y2="40" class="waveform-axis"/>
                  <line x1="0" x2="512" y1={y(1,s.peak)} y2={y(1,s.peak)} class="waveform-threshold"/>
                  <line x1="0" x2="512" y1={y(-1,s.peak)} y2={y(-1,s.peak)} class="waveform-threshold"/>
                  {#each a.bins as b,i}
                    {@const q=b.channel_stats[c]}
                    <line x1={(i+.5)*512/a.bins.length} x2={(i+.5)*512/a.bins.length} y1={y(q.max,s.peak)} y2={y(q.min,s.peak)} stroke-width={Math.min(3,512/a.bins.length)} class:overload={q.overload_samples>0} class="waveform-bin"/>
                  {/each}
                </svg>
                <p class="hint">{t('Min','Min')} {number(s.min)} · {t('Max','Maks')} {number(s.max)} · Peak {number(s.peak)} · RMS {number(s.rms)}</p>
                <p class="hint" class:warning-text={s.overload_samples>0}>{t('Samples at or above full scale','Tam ölçeğe eşit veya üzerindeki örnekler')}: {s.full_scale_samples} · {t('Above full scale','Tam ölçek üzerinde')}: {s.overload_samples}</p>
              </div>
            {/each}
            <p class="hint">{t('Amplitude graph uses the measured channel peak (minimum scale ±1). These are decoded source sample measurements, not proof of previous clipping, true peak, LUFS, loudness normalization or mixed-output clipping.','Genlik grafiği ölçülen kanal tepesini kullanır (en az ±1 ölçek). Bunlar kodu çözülmüş kaynak örnek ölçümleridir; önceki clipping, true peak, LUFS, loudness normalizasyonu veya nihai miks clipping kanıtı değildir.')}</p>
          {/if}
        </div>
      {/if}
      <p class="hint">{t('Leaving this selection does not cancel queued work. Use the task queue to inspect or cancel it.','Bu seçimden ayrılmak kuyruktaki işi iptal etmez. İncelemek veya iptal etmek için iş kuyruğunu kullanın.')}</p>
    {/if}
  </div>
</details>

<style>
  .waveform-panel{margin:0 16px 16px;border:1px solid var(--line,#414550);border-radius:8px;padding:10px}
  summary{cursor:pointer;font-weight:600;font-size:.9rem}
  .waveform-body{display:grid;gap:8px;margin-top:10px;min-width:0}
  .waveform-fields{display:grid;grid-template-columns:repeat(auto-fit,minmax(120px,1fr));gap:8px}
  .waveform-source{overflow-wrap:anywhere}
  .waveform-result,.waveform-channel{display:grid;gap:5px}
  .waveform-channel{border:1px solid var(--line,#414550);border-radius:6px;padding:8px}
  .waveform-channel svg{display:block;width:100%;height:auto;max-height:110px}
  .waveform-axis{stroke:currentColor;opacity:.25;stroke-width:.6}
  .waveform-threshold{stroke:#d99052;opacity:.65;stroke-width:.5;stroke-dasharray:4 3}
  .waveform-bin{stroke:#56b6c2;stroke-linecap:round}
  .waveform-bin.overload{stroke:#e89a57}
</style>
