<script lang="ts">
  import { onDestroy } from 'svelte'
  import { validHLS } from './extra-jobs'
  import { adminFetch,adminSession } from './admin-session'

  let { url, authorized, disabled, t, height = $bindable(0) }: {
    url: string; authorized: boolean; disabled: boolean
    t: (en: string, tr: string) => string; height?: number
  } = $props()
  let heights = $state<number[]>([])
  let phase = $state<'idle' | 'loading' | 'loaded' | 'error'>('idle')
  let controller: AbortController | undefined
  onDestroy(() => controller?.abort())

  // A different playlist or withdrawn authorization invalidates both the
  // displayed variants and the selected quality. Never accept a stale reply.
  $effect(() => {
    const source = url.trim()
    const allowed = authorized
    controller?.abort()
    controller = undefined
    heights = []
    height = 0
    phase = 'idle'
    return () => { if (source || allowed) controller?.abort() }
  })

  async function inspect() {
    if (disabled || !validHLS(url, 'preview.ts', 0, authorized)) return
    const source = url.trim()
    controller?.abort()
    const request = new AbortController()
    const generation=adminSession.view().generation
    controller = request
    heights = []
    height = 0
    phase = 'loading'
    const current = () => controller === request && !request.signal.aborted && authorized && !disabled && generation===adminSession.view().generation && url.trim() === source
    try {
      const response = await adminFetch('/api/v1/downloads/hls/qualities', {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, credentials: 'same-origin',
        cache: 'no-store', body: JSON.stringify({ url: source, authorized: true }), signal: AbortSignal.any([request.signal, AbortSignal.timeout(15_000)])
      })
      if (!response.ok) throw new Error()
      const result: {variants: {height: number}[]} = await response.json()
      if (!current()) return
      heights = [...new Set(result.variants.map(v => v.height).filter(h => Number.isInteger(h) && h > 0 && h <= 16384))].sort((a,b) => b-a)
      if (!heights.includes(height)) height = 0
      phase = 'loaded'
    } catch {
      if (current()) phase = 'error'
    }
  }
</script>

<button type="button" class="secondary" disabled={disabled || phase === 'loading' || !validHLS(url, 'preview.ts', 0, authorized)} onclick={inspect}>
  {phase === 'loading' ? t('Checking qualities…', 'Kaliteler denetleniyor…') : t('List available qualities', 'Mevcut kaliteleri listele')}
</button>
{#if heights.length}
  <label class="field">{t('Source quality', 'Kaynak kalitesi')}
    <select bind:value={height} disabled={disabled || !authorized || phase === 'loading'}>
      <option value={0}>{t('Highest available', 'Mevcut en yüksek')}</option>
      {#each heights as h}<option value={h}>{h}p</option>{/each}
    </select>
  </label>
{:else if phase === 'loaded'}
  <p class="hint" role="status">{t('This playlist has no advertised resolutions.', 'Bu listede çözünürlük bilgisi yok.')}</p>
{/if}
{#if phase === 'error'}
  <p class="hint" role="alert">{t('Could not read playlist qualities.', 'Liste kalite bilgileri okunamadı.')}</p>
{/if}
