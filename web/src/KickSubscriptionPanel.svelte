<script module lang="ts">
  type KickEvent = 'chat.message.sent' | 'livestream.status.updated'
  type LocalState = 'unmanaged' | 'absent' | 'present' | 'create_pending' | 'delete_pending'
  type ObservedState = 'missing' | 'present' | 'conflict'
  type Action = 'create' | 'delete' | 'reconcile'
  type LocalRecord = {
    channel_id: string; app_id: string; broadcaster_id: string; event: KickEvent
    version: 1; state: LocalState; subscription_id?: string; revision: number; updated_at: string
  }
  type View = {local: LocalRecord; observed: ObservedState; matching_ids: string[]}
  type Target = {id: string; broadcaster_id: string; event: KickEvent}
  const idPattern = /^[A-Za-z0-9_-]{1,100}$/
  const channelPattern = /^[a-f0-9]{32}$/
  function validBroadcaster(value: unknown): value is string {
    return typeof value === 'string' && /^[1-9][0-9]{0,18}$/.test(value) &&
      BigInt(value) <= 9223372036854775807n
  }
  // A response for a different channel/event, unsafe JS integer revision,
  // invalid state or incomplete observation must never authorize a POST.
  export function validSubscriptionView(value: unknown, target: Target): value is View {
    if (!value || typeof value !== 'object') return false
    const v = value as View, r = v.local
    if (!r || !channelPattern.test(target.id) || r.channel_id !== target.id ||
        !validBroadcaster(r.broadcaster_id) || r.broadcaster_id !== target.broadcaster_id ||
        r.event !== target.event || r.version !== 1 ||
        typeof r.app_id !== 'string' || !idPattern.test(r.app_id) ||
        !Number.isSafeInteger(r.revision) || r.revision < 0 ||
        typeof r.updated_at !== 'string' ||
        (r.subscription_id !== undefined && (typeof r.subscription_id !== 'string' || !idPattern.test(r.subscription_id)))) return false
    if (r.state === 'unmanaged') {
      if (r.revision !== 0 || r.subscription_id !== undefined) return false
    } else if (r.state === 'create_pending') {
      if (r.revision <= 0) return false
    } else if (r.state === 'absent' || r.state === 'present' || r.state === 'delete_pending') {
      if (r.revision <= 0 || !r.subscription_id) return false
    } else return false
    if (!Array.isArray(v.matching_ids) || v.matching_ids.length > 4096 ||
        v.matching_ids.some(id => typeof id !== 'string' || !idPattern.test(id)) ||
        new Set(v.matching_ids).size !== v.matching_ids.length) return false
    return (v.observed === 'missing' && v.matching_ids.length === 0) ||
      (v.observed === 'present' && v.matching_ids.length === 1) ||
      (v.observed === 'conflict' && v.matching_ids.length > 0)
  }
  export function subscriptionActions(v: View | null, uncertain: boolean, canCreate: boolean) {
    if (!v) return {create: false, deleteID: '', reconcileID: ''}
    const r = v.local
    const match = v.observed === 'present' && v.matching_ids.length === 1 ? v.matching_ids[0] : ''
    const create = !uncertain && canCreate && v.observed === 'missing' &&
      (r.state === 'unmanaged' || r.state === 'absent')
    const deleteID = !uncertain && r.state === 'present' && match === r.subscription_id ? match : ''
    let reconcileID = ''
    if (match && r.state !== 'delete_pending' &&
        (r.state === 'unmanaged' || r.state === 'absent' ||
         (r.state === 'create_pending' && (!r.subscription_id || r.subscription_id === match)) ||
         (r.state === 'present' && r.subscription_id === match))) reconcileID = match
    if (v.observed === 'missing' && (r.state === 'delete_pending' || r.state === 'present')) reconcileID = r.subscription_id || ''
    return {create, deleteID, reconcileID}
  }
</script>

<script lang="ts">
  import { onDestroy } from 'svelte'
  import type { Channel } from './api'
  import { adminFetch,adminSession } from './admin-session'
  let {channels, enabled, lang}: {channels: Channel[]; enabled: boolean; lang: 'tr' | 'en'} = $props()
  const t = (en: string, tr: string) => lang === 'tr' ? tr : en
  let channelID = $state('')
  let event = $state<KickEvent>('chat.message.sent')
  let view = $state<View | null>(null)
  let inspectedKey = $state('')
  let busy = $state(false)
  let notice = $state('')
  let failure = $state(false)
  // Keep failures scoped by stable registration and event even when the
  // selection changes. Core's durable pending intent protects across reloads.
  let uncertain = $state<string[]>([])
  let cooldown = $state(false)
  let cooldownTimer: ReturnType<typeof setTimeout> | undefined
  let alive = true
  const eligible = $derived(channels.filter(c => c.platform === 'kick' &&
    channelPattern.test(c.id) && validBroadcaster(c.broadcaster_id)))
  const selected = $derived(eligible.find(c => c.id === channelID))
  const targetKey = $derived(enabled && selected ? selected.id + ':' + selected.broadcaster_id + ':' + event : '')
  const current = $derived(targetKey && targetKey === inspectedKey ? view : null)
  const locked = $derived(!!targetKey && uncertain.includes(targetKey))
  const canCreate = $derived(selected?.enabled !== false && (event !== 'chat.message.sent' || selected?.collect_chat !== false))
  const actions = $derived(subscriptionActions(current, locked, canCreate))
  // Changes to identity or capability invalidate the previous plan. No
  // effect, mount hook, or timer starts a network request.
  $effect(() => {
    const key = targetKey
    if (key !== inspectedKey) {
      view = null
      inspectedKey = ''
    }
  })
  onDestroy(() => {
    alive = false
    if (cooldownTimer !== undefined) clearTimeout(cooldownTimer)
  })

  function selectionChanged() {
    view = null
    inspectedKey = ''
    notice = ''
    failure = false
  }
  function lock(key: string) {
    if (!uncertain.includes(key)) uncertain = [...uncertain, key]
  }
  function retryAfter(response: Response) {
    const raw = response.headers.get('Retry-After')
    if (!raw) return
    const delay = /^\d+$/.test(raw) ? Number(raw) * 1000 : Date.parse(raw) - Date.now()
    if (!Number.isFinite(delay) || delay <= 0) return
    // Long waits remain conservative (timer max ~24 days). The timer merely
    // unlocks controls; a new explicit click is always required.
    cooldown = true
    if (cooldownTimer !== undefined) clearTimeout(cooldownTimer)
    cooldownTimer = setTimeout(() => { if (alive) cooldown = false }, Math.min(delay, 2_147_483_647))
  }
  async function run(action?: Action) {
    if (!enabled || !selected || !targetKey || busy || cooldown) return
    const target: Target = {id: selected.id, broadcaster_id: selected.broadcaster_id!, event}
    const key = targetKey
    const prior = current
    let subscriptionID = ''
    if (action) {
      if (!prior) return
      if (action === 'create' && !actions.create) return
      if (action === 'delete') { subscriptionID = actions.deleteID; if (!subscriptionID) return }
      if (action === 'reconcile') { subscriptionID = actions.reconcileID; if (!subscriptionID) return }
      const detail = '\n' + selected.slug + ' · ' + target.broadcaster_id + '\n' + event + ' · v1' +
        (subscriptionID ? '\n' + subscriptionID : '')
      const question = action === 'create'
        ? t('Create this exact Kick webhook subscription? This sends a provider write.', 'Bu Kick webhook aboneliği oluşturulsun mu? Sağlayıcıya yazma isteği gönderilir.')
        : action === 'delete'
          ? t('Delete this exact Kick webhook subscription? This sends a provider write.', 'Bu Kick webhook aboneliği silinsin mi? Sağlayıcıya yazma isteği gönderilir.')
          : t('Reconcile this exact subscription with the local record? This may change the local binding, but does not create or delete a provider subscription.', 'Bu abonelik yerel kayıtla uzlaştırılsın mı? Yerel bağlantı değişebilir; sağlayıcı aboneliği oluşturulmaz veya silinmez.')
      if (!confirm(question + detail)) return
    }
    busy = true
    failure = false
    notice = ''
    view = null
    inspectedKey = ''
    const path = '/api/v1/channels/' + encodeURIComponent(target.id) + '/subscriptions'
    const generation=adminSession.view().generation
    try {
      const response = await adminFetch(action ? path : path + '?' + new URLSearchParams({event: target.event}), {
        method: action ? 'POST' : 'GET',
        credentials: 'same-origin', cache: 'no-store',
        headers: action ? {'Content-Type': 'application/json'} : undefined,
        body: action ? JSON.stringify({event: target.event, action, expected_revision: prior!.local.revision,
          ...(subscriptionID ? {subscription_id: subscriptionID} : {}), authorized: true}) : undefined,
        signal: AbortSignal.timeout(action ? 85_000 : 35_000)
      })
      if (response.status !== 200) {
        if (response.status === 429) retryAfter(response)
        throw new Error('HTTP ' + response.status)
      }
      const data: unknown = await response.json()
      if(generation!==adminSession.view().generation)throw new Error('Session changed')
      if (!validSubscriptionView(data, target)) throw new Error('Invalid subscription response')
      if (action && prior) {
        const expectedPresent = action === 'create' || (action === 'reconcile' && prior.observed === 'present')
        const matched = expectedPresent
          ? data.local.state === 'present' && data.observed === 'present' &&
            data.local.subscription_id === data.matching_ids[0] &&
            (!subscriptionID || data.local.subscription_id === subscriptionID)
          : data.local.state === 'absent' && data.observed === 'missing' && data.local.subscription_id === subscriptionID
        if (!matched || data.local.app_id !== prior.local.app_id || data.local.revision <= prior.local.revision) {
          throw new Error('Unconfirmed subscription result')
        }
        uncertain = uncertain.filter(k => k !== key)
      }
      if (alive && targetKey === key) {
        inspectedKey = key
        view = data
        notice = action
          ? t('Local record reconciled. This does not prove webhook delivery.', 'Yerel kayıt uzlaştırıldı. Bu, webhook teslimatını kanıtlamaz.')
          : t('Read-only observation complete. No subscription was created or deleted.', 'Salt okunur kontrol tamamlandı. Abonelik oluşturulmadı veya silinmedi.')
      }
    } catch {
      if (action) lock(key)
      if (alive && targetKey === key) {
        failure = true
        notice = action
          ? t('Action result is uncertain or unconfirmed. Do not repeat it. Inspect again, then reconcile if the exact evidence permits.', 'İşlem sonucu belirsiz veya doğrulanamadı. Tekrarlamayın. Yeniden kontrol edin ve yalnızca kesin kanıt izin verirse uzlaştırın.')
          : t('Subscription observation unavailable. No write was requested. Check configuration and try a manual inspection later.', 'Abonelik bilgisi alınamadı. Yazma isteği gönderilmedi. Yapılandırmayı kontrol edip daha sonra elle yeniden sorgulayın.')
      }
    } finally {
      if (alive) busy = false
    }
  }
</script>

<section class="panel">
  <div class="panel-head"><h2>{t('Kick webhook subscriptions', 'Kick webhook abonelikleri')}</h2></div>
  <div class="stack-form">
    <p class="hint">{t('Manage only the configured application and verified registered broadcaster. A provider subscription is not proof of delivered events or historical coverage.', 'Yalnızca yapılandırılmış uygulama ve doğrulanmış kayıtlı yayıncı yönetilir. Sağlayıcı aboneliği olay teslimatının veya geçmiş kapsamın kanıtı değildir.')}</p>
    {#if !enabled}
      <p class="hint">{t('Managed subscriptions are unavailable. Configure the local Core and webhook listener first.', 'Yönetilen abonelikler kullanılamıyor. Önce yerel Core ve webhook dinleyicisini yapılandırın.')}</p>
    {:else}
      <label class="field">
        {t('Verified channel', 'Doğrulanmış kanal')}
        <select bind:value={channelID} onchange={selectionChanged} disabled={busy}>
          <option value="">{t('Select a channel', 'Kanal seçin')}</option>
          {#each eligible as c (c.id)}
            <option value={c.id}>{c.slug} · {c.broadcaster_id}</option>
          {/each}
        </select>
      </label>
      {#if !eligible.length}<p class="hint">{t('No verified registered broadcaster yet.', 'Henüz doğrulanmış kayıtlı yayıncı yok.')}</p>{/if}
      <label class="field">
        {t('Event (version 1)', 'Olay (sürüm 1)')}
        <select bind:value={event} onchange={selectionChanged} disabled={busy}>
          <option value="chat.message.sent">chat.message.sent</option>
          <option value="livestream.status.updated">livestream.status.updated</option>
        </select>
      </label>
      <button type="button" class="secondary" disabled={!targetKey || busy || cooldown} onclick={() => run()}>
        {busy ? t('Checking…', 'Kontrol ediliyor…') : t('Inspect subscriptions (read-only)', 'Abonelikleri kontrol et (salt okunur)')}
      </button>
      {#if cooldown}<p role="status" class="hint">{t('Rate limited. Wait for Retry-After; no automatic request will be sent.', 'İstek sınırına ulaşıldı. Retry-After süresini bekleyin; otomatik istek gönderilmeyecek.')}</p>{/if}
      {#if current}
        <div class="cap-row"><div><strong>{t('Local record', 'Yerel kayıt')}</strong><p>{current.local.state} · {t('Revision', 'Revizyon')} {current.local.revision}</p></div></div>
        <div class="cap-row"><div><strong>{t('Provider observation', 'Sağlayıcı gözlemi')}</strong><p>{current.observed}</p></div></div>
        <p class="hint">{t('Application ID', 'Uygulama kimliği')}: <code>{current.local.app_id}</code></p>
        {#if current.local.subscription_id}<p class="hint">{t('Recorded ID', 'Kayıtlı kimlik')}: <code>{current.local.subscription_id}</code></p>{/if}
        {#if current.matching_ids.length}
          <details open={current.matching_ids.length === 1}><summary>{t('Observed IDs', 'Gözlenen kimlikler')} ({current.matching_ids.length})</summary>
            {#each current.matching_ids.slice(0, 20) as id (id)}<div class="hint"><code>{id}</code></div>{/each}
            {#if current.matching_ids.length > 20}<p class="hint">{t('Only the first 20 IDs are displayed.', 'Yalnızca ilk 20 kimlik gösteriliyor.')}</p>{/if}
          </details>
        {/if}
        {#if current.local.state === 'create_pending' || current.local.state === 'delete_pending' || locked || current.observed === 'conflict'}
          <p class="hint" role="alert">{t('Unresolved or conflicting evidence. Do not repeat a provider write. Reconcile only an exact matching observation; absence after a pending create is not proof of failure.', 'Çözümlenmemiş veya çelişkili kanıt var. Sağlayıcı yazma işlemini tekrarlamayın. Yalnızca kesin eşleşen gözlemi uzlaştırın; bekleyen oluşturma sonrasındaki yokluk, başarısızlık kanıtı değildir.')}</p>
        {/if}
        <button type="button" class="secondary" disabled={busy || cooldown || !actions.reconcileID} onclick={() => run('reconcile')}>
          {t('Reconcile local record (no provider write)', 'Yerel kaydı uzlaştır (sağlayıcıya yazmaz)')}
        </button>
        <button type="button" class="primary" disabled={busy || cooldown || !actions.create} onclick={() => run('create')}>{t('Create subscription', 'Abonelik oluştur')}</button>
        <button type="button" class="secondary" disabled={busy || cooldown || !actions.deleteID} onclick={() => run('delete')}>{t('Delete exact subscription', 'Kesin aboneliği sil')}</button>
        {#if !canCreate}<p class="hint">{t('Channel tracking or chat collection is disabled; creation is blocked.', 'Kanal takibi veya sohbet toplama kapalı; oluşturma engellendi.')}</p>{/if}
      {:else if locked}
        <p role="alert" class="hint">{t('A prior action is unresolved. Inspect and reconcile; do not repeat the write.', 'Önceki işlem çözümlenmedi. Kontrol edip uzlaştırın; yazmayı tekrarlamayın.')}</p>
      {/if}
      {#if notice}<p role={failure ? 'alert' : 'status'}>{notice}</p>{/if}
    {/if}
  </div>
</section>
