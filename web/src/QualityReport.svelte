<script lang="ts">
 import type { MediaInfo, ExportResult } from './api'
 import { mainStreams,measuredOffsets,qualitySources,encodingDecision,qualityGateStatus,qualityGateChecks,encoderEvidence,qualityEvidenceScope,packetEvidenceVerified } from './quality-report'
 import type { QualityStatus } from './api'
 let {lang,output,quality,kind='',sha='',attemptOnly=false}:{lang:'tr'|'en';output?:MediaInfo;quality?:ExportResult['quality'];kind?:string;sha?:string;attemptOnly?:boolean}=$props()
 const t=(en:string,tr:string)=>lang==='tr'?tr:en
 let sources=$derived(qualitySources(quality))
 let decision=$derived(attemptOnly?'unknown':encodingDecision(kind,quality))
 let gateStatus=$derived(qualityGateStatus(quality))
 let gateChecks=$derived(qualityGateChecks(quality))
 let encoder=$derived(encoderEvidence(quality))
 let scope=$derived(qualityEvidenceScope(quality))
 let packetVerified=$derived(packetEvidenceVerified(quality))
 const fmt=(n:number|undefined,unit='')=>typeof n==='number'&&Number.isFinite(n)?n.toLocaleString(lang,{maximumFractionDigits:3})+unit:'—'
 const digest=(s:string|undefined)=>typeof s==='string'&&/^[a-f0-9]{64}$/.test(s)?s:''
 const gateLabel=(s:QualityStatus)=>({preserved:t('Preserved (reported checks)','Korundu (raporlanan kontroller)'),transformed:t('Transformed','Dönüştürüldü'),regression:t('Regression detected','Gerileme tespit edildi'),unknown:t('Unknown — evidence incomplete','Bilinmiyor — kanıt eksik')})[s]
</script>
{#snippet streamInfo(m:MediaInfo)}
 {@const streams=mainStreams(m)}
 {@const v=streams.video}
 {@const a=streams.audio}
 {@const offsets=measuredOffsets(m)}
 <dl class="qr">
  <dt>{t('Container / duration','Konteyner / süre')}</dt><dd>{m.format} · {fmt(m.durationSeconds,' s')}</dd>
  {#if v}
   <dt>{t('Video codec / profile','Video codec / profil')}</dt><dd>{v.codec} {v.profile??''}</dd>
   <dt>{t('Resolution / pixel format','Çözünürlük / piksel biçimi')}</dt><dd>{v.width??'—'} × {v.height??'—'} · {v.pixelFormat??'—'}</dd>
   <dt>{t('Sample / display aspect','Piksel / görüntü oranı')}</dt><dd>{v.sampleAspectRatio??'—'} / {v.displayAspectRatio??'—'}</dd>
   <dt>{t('Avg / reported FPS ratio','Ortalama / bildirilen FPS oranı')}</dt><dd>{v.averageFrameRate??'—'} / {v.frameRate??'—'}</dd>
   <dt>{t('Frame count (metadata)','Kare sayısı (metadata)')}</dt><dd>{v.frameCount?fmt(v.frameCount):'—'}</dd>
   <dt>{t('Video timebase / start','Video zaman tabanı / başlangıç')}</dt><dd>{v.timeBase??'—'} · {fmt(v.startSeconds,' s')}</dd>
  {/if}
  {#if a}
   <dt>{t('Audio codec / format','Ses codec / biçim')}</dt><dd>{a.codec} · {fmt(a.sampleRate,' Hz')} · {a.channelLayout??fmt(a.channels)}</dd>
   <dt>{t('Audio timebase / start','Ses zaman tabanı / başlangıç')}</dt><dd>{a.timeBase??'—'} · {fmt(a.startSeconds,' s')}</dd>
  {/if}
  <dt>{t('A/V start / end offset','Ses-video başlangıç / bitiş farkı')}</dt><dd>{offsets?fmt(offsets.start,' s')+' / '+fmt(offsets.end,' s'):'—'}</dd>
 </dl>
{/snippet}
<details class="quality-report" data-testid="quality-report" data-attempt-only={attemptOnly}>
 <summary>{attemptOnly?t('Export attempt evidence','Dışa aktarma girişimi kanıtı'):t('Media quality report','Medya kalite raporu')}</summary>
 {#if attemptOnly}<p class="hint">{t('These are observations from an unsuccessful attempt. Output metadata and published-file identity are unavailable in this receipt.','Bunlar tamamlanmamış bir girişimin gözlemleridir. Bu makbuzda çıktı metadatası ve yayınlanan dosya kimliği yoktur.')}</p>{/if}
 {#if decision!=='unknown'}
  <p>{decision==='copy'?t('Stream copy: no video re-encoding.','Akış kopyalama: video yeniden kodlanmadı.'):decision==='cpu-composition'?t('CPU composite encoding; effects and timing require new frames.','CPU kompozisyon kodlaması; efektler ve zamanlama yeni kare üretir.'):t('Re-encoded output.','Yeniden kodlanan çıktı.')}</p>
 {/if}
 {#if quality?.reason}<p class="hint">{quality.reason}</p>{/if}
 {#if quality?.cadenceMode}<p>{t('Cadence policy','Kare ritmi politikası')}: {quality.cadenceMode}</p>{/if}
 {#if encoder.requested||encoder.used}
  <dl class="qr encoder-evidence">
   <dt>{t('Requested encoder','İstenen kodlayıcı')}</dt><dd>{encoder.requested||t('Not reported','Raporlanmadı')}</dd>
   <dt>{attemptOnly?t('Encoder reported for attempt','Girişimde bildirilen kodlayıcı'):t('Used encoder','Kullanılan kodlayıcı')}</dt><dd>{encoder.used||t('Not reported','Raporlanmadı')}</dd>
  </dl>
 {/if}
 {#if encoder.probe}
  <p class="hint" data-testid="hardware-probe-evidence">{t('Hardware sample','Donanım örnek testi')}: {encoder.probe.encoder??''} · {encoder.probe.state} · {encoder.probe.reason}</p>
  {#if encoder.probe.state==='sample_verified'}<p class="hint">{t('The 12-frame synthetic sample was decoded successfully. This does not prove full-export quality or performance.','12 karelik sentetik örnek başarıyla çözüldü. Bu sonuç tam çıktı kalitesini veya performansını kanıtlamaz.')}</p>{/if}
 {/if}
 {#if encoder.fallbackReason}<p class="hint" data-testid="encoder-fallback">{t('CPU fallback reason','CPU yedeklemesine geçiş nedeni')}: {encoder.fallbackReason}</p>{/if}
 {#if kind==='media_export'||quality?.quality}
  <section class="quality-gate" data-testid="quality-gate-status" data-status={gateStatus}>
   <p class:gate-regression={gateStatus==='regression'} class:gate-unknown={gateStatus==='unknown'}><strong>{t('Quality gate','Kalite kapısı')}:</strong> {gateLabel(gateStatus)}</p>
   {#if quality?.quality?.blocking}<p class="gate-regression">{attemptOnly?t('A critical quality or completion check failed or could not be verified; no successful output receipt was recorded.','Kritik kalite veya tamamlanma kontrolü başarısız oldu ya da doğrulanamadı; başarılı çıktı makbuzu kaydedilmedi.'):t('A critical quality check failed or could not be verified.','Kritik kalite kontrolü başarısız oldu veya doğrulanamadı.')}</p>{/if}
   {#if scope==='metadata'}<p class="hint">{t('Metadata-only evidence. Packet and decoded-frame comparisons are not established.','Yalnızca metadata kanıtı. Paket ve çözülmüş kare karşılaştırmaları doğrulanmadı.')}</p>
   {:else if scope==='bounded'}<p class="hint">{t('Includes bounded packet or decoded-frame observations. Refer to individual checks for coverage.','Sınırlı paket veya çözülmüş kare gözlemleri içerir. Kapsam için ayrı kontrolleri inceleyin.')}</p>{/if}
   {#if packetVerified}<p class="hint" data-testid="packet-pts-evidence">{t('Complete packet/PTS comparison was verified for the examined full single-input copy. This is not a perceptual quality guarantee.','İncelenen tam tek kaynaklı akış kopyasında paket/PTS karşılaştırması doğrulandı. Bu, algısal kalite garantisi değildir.')}</p>{/if}
   {#if gateChecks.length}
    <details><summary>{t('Quality evidence checks','Kalite kanıtı kontrolleri')} ({gateChecks.length})</summary>
     <ul class="quality-checks">
      {#each gateChecks as check,i}
       <li data-status={check.status}><strong>{check.status}</strong> · {check.field}{check.blocking?' · '+t('blocking','engelleyici'):''}{#if check.expected!==undefined}<p>{t('Expected','Beklenen')}: {check.expected}</p>{/if}{#if check.actual!==undefined}<p>{t('Observed','Gözlemlenen')}: {check.actual}</p>{/if}{#if check.detail}<p>{check.detail}</p>{/if}</li>
      {/each}
     </ul>
    </details>
   {:else if gateStatus==='unknown'}<p class="hint">{t('No quality-gate evidence was included in this result.','Bu sonuçta kalite kapısı kanıtı bulunmuyor.')}</p>{/if}
  </section>
 {/if}
 {#if !attemptOnly&&digest(sha)}<p class="hint digest">SHA-256: {sha}</p>{/if}
 {#if !attemptOnly&&output}{@render streamInfo(output)}{/if}
 {#if !attemptOnly&&sources.length}
  <details><summary>{t('Source streams','Kaynak akışları')} ({sources.length})</summary>
   {#each sources as source,i}<p class="hint">{i+1}. {source.kind??''} {source.id??''}</p>{@render streamInfo(source.info)}{/each}
  </details>
 {/if}
 <p class="hint">{t('Metadata and timestamp measurements are not a decoded-frame cadence, perceptual quality or lip-sync guarantee.','Metadata ve zaman damgası ölçümleri, çözülmüş kare ritmi, algısal kalite veya dudak senkronu garantisi değildir.')}</p>
</details>
<style>
 .quality-report{padding:6px 0;min-width:0}
 .qr{display:grid;grid-template-columns:minmax(0,1fr) minmax(0,1fr);gap:4px 12px;font-size:.82rem}
 .qr dt,.qr dd{margin:0;overflow-wrap:anywhere}
 .qr dt{opacity:.75}
 .digest{overflow-wrap:anywhere}
 .quality-gate{margin:8px 0}
 .gate-regression{color:var(--danger,#b42318)}
 .gate-unknown{color:var(--muted,#667085)}
 .quality-checks{padding-left:20px;max-height:240px;overflow:auto;font-size:.82rem}
 .quality-checks li{margin:5px 0;overflow-wrap:anywhere}
 .quality-checks p{margin:2px 0 0;opacity:.8}
</style>
