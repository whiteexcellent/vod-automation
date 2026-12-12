<script lang="ts">
  type Sample = {value: number | null; observed_at: string | null; state: 'current' | 'stale' | 'unknown' | 'unverified'}
  let {samples, lang}: {samples: Record<string,Sample>; lang: 'tr'|'en'} = $props()
  const names = {
    core_cpu_percent: ['Core CPU (%)','Core CPU (%)'], core_resident_bytes: ['Core RAM (bytes)','Core RAM (bayt)'],
    sqlite_integrity_ok: ['SQLite integrity','SQLite bütünlüğü'], disk_total_bytes: ['Disk capacity (bytes)','Disk kapasitesi (bayt)'], disk_free_bytes: ['Available disk (bytes)','Kullanılabilir disk (bayt)'],
    disk_reserve_bytes: ['Disk reserve (bytes)','Disk rezervi (bayt)'], queue_pending: ['Pending jobs','Bekleyen görevler'],
    ffmpeg_ready: ['FFmpeg','FFmpeg'], ffprobe_ready:['FFprobe','FFprobe'], oauth_connected:['OAuth','OAuth'],
    agents_connected:['Connected agents','Bağlı ajanlar'],backup_healthy:['Backup health','Yedekleme sağlığı'], update_healthy:['Update health','Güncelleme sağlığı']
  }
  const states = {current:['Current','Güncel'],stale:['Stale','Eski'],unverified:['Unverified','Doğrulanmamış'],unknown:['Unknown','Bilinmiyor']}
  const locale = $derived(lang === 'tr' ? 1 : 0)
</script>
<table>
  <caption>{lang === 'tr' ? 'Sistem sağlığı' : 'System health'}</caption>
  <thead><tr>{#each (lang === 'tr' ? ['Ölçüm','Değer','Durum','Son gözlem'] : ['Metric','Value','Status','Last observed']) as title}<th>{title}</th>{/each}</tr></thead>
  <tbody>{#each Object.entries(names) as [key,label]}
    {@const sample=samples[key]}
    <tr><th scope="row">{label[locale]}</th><td>{sample?.value ?? '—'}</td><td>{states[sample?.state ?? 'unknown'][locale]}</td><td>{sample?.observed_at ?? '—'}</td></tr>
  {/each}</tbody>
</table>
