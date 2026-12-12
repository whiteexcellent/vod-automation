<script lang="ts">
  import { onMount } from 'svelte'
  import type { Asset, Health } from './api'
  import { adminFetch,adminSession } from './admin-session'
  type Kind = 'youtube_upload' | 'youtube_metadata' | 'youtube_thumbnail' | 'youtube_playlist_add'
  type Account = { id: string; label: string; channel_id: string; created_at: string }
  type Status = { account: Account; status: string; busy: boolean; verified_at?: string }
  let { lang, online, demo, health, assets, submitting, moreAssets, loadAssets, submit }: {
    lang: 'tr' | 'en'; online: boolean; demo: boolean; health: Health | null; assets: Asset[];
    submitting: boolean; moreAssets: boolean; loadAssets: () => Promise<void>;
    submit: (kind: Kind, payload: unknown) => Promise<void>
  } = $props()
  const t = (en: string, tr: string) => lang === 'tr' ? tr : en
  const can = (key: string) => !demo && online && health?.capabilities[key]?.available === true
  const supported = $derived(can('youtube_upload') || can('youtube_metadata') || can('youtube_thumbnail') || can('youtube_library') || can('youtube_playlist_add'))
  const videoAssets = $derived(assets.filter(a => /\.(mp4|mkv|mov|webm|ts)$/i.test(a.name)))
  const images = $derived(assets.filter(a => /\.(png|jpe?g)$/i.test(a.name) && a.bytes <= 2 * 1024 * 1024))
  let accounts = $state<Account[]>([])
  let statuses = $state<Record<string, Status>>({})
  let selected = $state('')
  const selectedStatus = $derived(statuses[selected])
  let label = $state('')
  let channelID = $state('')
  let clientID = $state('')
  let clientSecret = $state('')
  let desktopFile = $state<File | null>(null)
  let desktopFileInput: HTMLInputElement | undefined = $state()
  let busy = $state(false)
  let statusBusy = $state(false)
  let clock = $state(Date.now())
  const verifiedTime = $derived(Date.parse(selectedStatus?.verified_at || ''))
  const freshVerification = $derived(selectedStatus?.status === 'connected' && Number.isFinite(verifiedTime) && clock >= verifiedTime && clock - verifiedTime < 5 * 60_000)
  const ready = $derived(supported && !!selectedStatus && !busy && !statusBusy && !selectedStatus.busy && freshVerification)
  let error = $state('')
  let notice = $state('')
  let authorizations = $state<Record<string, { url: string; expires: number }>>({})
  const selectedAuth = $derived(authorizations[selected])
  let selectionVersion = 0
  let alive = true

  async function request<T>(path: string, body?: unknown, post: boolean | 'DELETE' = false, rawBody = false): Promise<T> {
    const generation=adminSession.view().generation
    const response = await adminFetch('/api/v1' + path, {
      method: post === 'DELETE' ? 'DELETE' : post || body !== undefined ? 'POST' : 'GET',
      headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : rawBody ? body as string : JSON.stringify(body),
      cache: 'no-store', signal: AbortSignal.timeout(15000)
    })
    const data = await response.json().catch(() => null)
    if(generation!==adminSession.view().generation)throw new Error(t('Session changed. Refresh the current state.','Oturum değişti. Güncel durumu yenileyin.'))
    if (!response.ok) throw new Error(typeof data?.error === 'string' ? data.error : `HTTP ${response.status}`)
    if (post === 'DELETE' && response.status !== 204) throw new Error(t('Account removal was not confirmed. Refresh accounts.', 'Hesap silme doğrulanamadı. Hesapları yenileyin.'))
    return data as T
  }
  function fail(err: unknown) { error = err instanceof Error ? err.message : String(err) }
  async function refreshStatus(id = selected) {
    if (!id || !supported || statusBusy) return
    statusBusy = true
    try {
      const result = await request<Status>(`/youtube/accounts/${encodeURIComponent(id)}/status`)
      if (!alive || !supported) return
      if (result?.account?.id !== id || typeof result.status !== 'string' || typeof result.busy !== 'boolean') throw new Error(t('Account status could not be verified.', 'Hesap durumu doğrulanamadı.'))
      statuses[id] = result
      clock = Date.now()
      if (result.status !== 'authorizing') delete authorizations[id]
    } catch (err) {
      delete statuses[id]
      if (alive && selected === id) fail(err)
    } finally { statusBusy = false }
  }
  function switchAccount(id: string) {
    if (selected === id) return
    selected = id; selectionVersion++
    delete statuses[id]
    videoID = ''; editTitle = ''; editDescription = ''; editDescEnabled = false
    editTags = ''; editTagsEnabled = false; editCategory = ''; editThumb = ''
    libraryAccount = ''; libraryVideos = []; libraryPlaylists = []; videoCursor = ''; playlistCursor = ''; chosenPlaylist = ''
    privacy = 'private'; confirmed = false; kids = ''
    error = ''; notice = ''
  }
  async function refreshAccounts() {
    if (!supported || busy || statusBusy) return
    busy = true; error = ''
    try {
      const result = await request<{ items: Account[] }>('/youtube/accounts')
      if (!alive || !supported) return
      accounts = result.items ?? []
      for (const id of Object.keys(statuses)) if (!accounts.some(a => a.id === id)) delete statuses[id]
      for (const id of Object.keys(authorizations)) if (!accounts.some(a => a.id === id)) delete authorizations[id]
      if (!accounts.some(a => a.id === selected)) switchAccount(accounts[0]?.id || '')
      await refreshStatus()
    } catch (err) { delete statuses[selected]; fail(err) } finally { busy = false }
  }
  function clearDesktopFile() {
    desktopFile = null
    if (desktopFileInput) desktopFileInput.value = ''
  }
  function selectDesktopFile(event: Event) {
    const file = (event.currentTarget as HTMLInputElement).files?.[0]
    error = ''
    if (!file) { clearDesktopFile(); return }
    if (file.size === 0 || file.size > 16 * 1024) {
      clearDesktopFile()
      error = t('Choose a nonempty Desktop OAuth JSON file up to 16 KiB.', 'En fazla 16 KiB boyutunda, boş olmayan bir masaüstü OAuth JSON dosyası seçin.')
      return
    }
    desktopFile = file
    clientID = ''; clientSecret = ''
  }
  function validDesktopCredentials(id: unknown, secret: unknown) {
    return typeof id === 'string' && id.length <= 512 && /^[A-Za-z0-9_-]+\.apps\.googleusercontent\.com$/.test(id) &&
      typeof secret === 'string' && /^[\x21-\x7e]{1,512}$/.test(secret)
  }
  async function createAccount() {
    if (!supported || busy || statusBusy) return
    if (!label.trim() || new TextEncoder().encode(label.trim()).length > 128 || !/^UC[A-Za-z0-9_-]{22}$/.test(channelID.trim()) || (!desktopFile && !validDesktopCredentials(clientID.trim(), clientSecret.trim()))) {
      error = t('Enter a label, exact UC channel ID and import a Desktop OAuth JSON file or enter both Google client credentials.', 'Etiket ve tam UC kanal kimliği girin; masaüstü OAuth JSON dosyası seçin veya iki Google istemci kimlik bilgisini de yazın.'); return
    }
    busy = true; error = ''; notice = ''
    const file = desktopFile
    const generation=adminSession.view().generation
    const payload: Record<string, unknown> = { label: label.trim(), channel_id: channelID.trim() }
    try {
      let account: Account
      if (file) {
        const raw = await file.text()
        if(!alive||!supported||generation!==adminSession.view().generation)return
        let imported: unknown
        try { imported = JSON.parse(raw) }
        catch { throw new Error(t('The selected file is not valid JSON.', 'Seçilen dosya geçerli JSON değil.')) }
        const envelopeFields = imported as { installed?: { client_id?: unknown; client_secret?: unknown } } | null
        if (!envelopeFields || typeof envelopeFields !== 'object' || Array.isArray(envelopeFields) || Object.keys(envelopeFields).length !== 1 ||
            !validDesktopCredentials(envelopeFields.installed?.client_id, envelopeFields.installed?.client_secret)) {
          throw new Error(t('Import a Google Desktop app OAuth client JSON (installed credentials, not Web app, service account or token JSON).', 'Google masaüstü uygulamasına ait OAuth istemci JSON dosyası seçin (installed kimlik bilgileri; web uygulaması, hizmet hesabı veya token dosyası değil).'))
        }
        // Preserve the exact JSON so the core can reject duplicate keys instead
        // of receiving the last value silently chosen by JSON.parse/stringify.
        const envelope = JSON.stringify(payload).slice(0, -1) + ',"desktop_client":' + raw + '}'
        account = await request<Account>('/youtube/accounts', envelope, true, true)
      } else {
        payload.client_id = clientID.trim(); payload.client_secret = clientSecret.trim()
        clientSecret = ''
        account = await request<Account>('/youtube/accounts', payload)
      }
      if (!alive) return
      accounts = [...accounts, account]; switchAccount(account.id)
      label = ''; channelID = ''; clientID = ''
      notice = t('Account configuration stored. Authorization is still required.', 'Hesap yapılandırması kaydedildi. Henüz yetkilendirme gerekiyor.')
      await refreshStatus()
    } catch (err) { fail(err) } finally { busy = false; clientSecret = ''; delete payload.client_secret; delete payload.desktop_client; clearDesktopFile() }
  }
  async function authorize() {
    if (!selected || !supported || busy || statusBusy || selectedStatus?.busy || selectedAuth || submitting) return
    const account = selected
    busy = true; error = ''; notice = ''
    try {
      const result = await request<{ authorization_url: string; status: string }>(`/youtube/accounts/${encodeURIComponent(account)}/authorize`, undefined, true)
      const url = new URL(result.authorization_url)
      if (url.origin !== 'https://accounts.google.com' || url.pathname !== '/o/oauth2/v2/auth' || url.username || url.password || url.hash) throw new Error(t('Unexpected OAuth authorization address', 'Beklenmeyen OAuth yetkilendirme adresi'))
      if (!alive) return
      authorizations[account] = { url: url.href, expires: Date.now() + 5 * 60_000 }
      await refreshStatus(account)
    } catch (err) { fail(err) } finally { busy = false }
  }
  function canVerifySaved() {
    return supported && !!selected && !busy && !statusBusy && !selectedStatus?.busy && !selectedAuth && !submitting &&
      ['saved_token', 'connected', 'authorization_failed', 'channel_verification_failed', 'verification_failed'].includes(selectedStatus?.status || '')
  }
  async function verifySavedAccount() {
    if (!canVerifySaved()) return
    const account = selected
    busy = true; error = ''; notice = ''
    try {
      await request<unknown>(`/youtube/accounts/${encodeURIComponent(account)}/verify`, undefined, true)
      await refreshStatus(account)
      if (alive && selected === account && freshVerification) notice = t('The saved account was verified.', 'Kayıtlı hesap doğrulandı.')
    } catch (err) {
      delete statuses[account]
      fail(err)
      await refreshStatus(account)
    } finally { busy = false }
  }
  async function deleteAccount() {
    if (!selected || !supported || busy || statusBusy || selectedStatus?.busy || selectedAuth || submitting) return
    const account = accounts.find(a => a.id === selected)
    if (!account || !confirm(t(`Remove ${account.label} (${account.channel_id}) and its saved local credentials? Existing YouTube videos are unaffected.`, `${account.label} (${account.channel_id}) hesabı ve kayıtlı yerel kimlik bilgileri silinsin mi? Mevcut YouTube videoları etkilenmez.`))) return
    busy = true; error = ''; notice = ''
    try {
      await request<void>(`/youtube/accounts/${encodeURIComponent(account.id)}`, undefined, 'DELETE')
      if (!alive) return
      accounts = accounts.filter(a => a.id !== account.id)
      delete statuses[account.id]; delete authorizations[account.id]
      switchAccount(accounts[0]?.id || '')
      notice = t('Local account configuration removed. Google-side access grants are unchanged.', 'Yerel hesap yapılandırması silindi. Google tarafındaki erişim izinleri değişmedi.')
      await refreshStatus()
    } catch (err) { fail(err) } finally { busy = false }
  }
  const statusText = (status: string) => ({
    not_connected: t('Not connected', 'Bağlı değil'), saved_token: t('Saved credentials; account verification required', 'Kimlik bilgisi kayıtlı; hesap doğrulaması gerekiyor'),
    connected: t('Channel verified by core; operations recheck ownership', 'Kanal çekirdek tarafından doğrulandı; işlemlerde sahiplik tekrar kontrol edilir'), authorizing: t('Authorization in progress', 'Yetkilendirme sürüyor'),
    authorization_failed: t('Authorization failed', 'Yetkilendirme başarısız'), credential_error: t('Credential storage error', 'Kimlik bilgisi depolama hatası'),
    reauthorization_required: t('Permission revoked or reduced; reconnect the exact channel', 'İzin kaldırılmış veya azaltılmış; aynı kanalı yeniden bağlayın'),
    channel_verification_failed: t('Configured channel could not be verified', 'Yapılandırılan kanal doğrulanamadı'),
    verification_failed: t('Saved account verification failed; retry or reconnect', 'Kayıtlı hesap doğrulanamadı; tekrar deneyin veya yeniden bağlanın')
  } as Record<string,string>)[status] || status

  let assetID = $state('')
  let thumbID = $state('')
  let title = $state('')
  let description = $state('')
  let tags = $state('')
  let category = $state('')
  let privacy = $state<'private' | 'unlisted' | 'public'>('private')
  let kids = $state('')
  let confirmed = $state(false)
  let videoID = $state('')
  let editTitle = $state('')
  let editDescription = $state('')
  let editDescEnabled = $state(false)
  let editTags = $state('')
  let editTagsEnabled = $state(false)
  let editCategory = $state('')
  let editThumb = $state('')
  type OwnedVideo={id:string;snippet:{title:string};status:{privacyStatus:string}}
  type OwnedPlaylist={id:string;title:string;privacy:string}
  let libraryVideos=$state<OwnedVideo[]>([]),libraryPlaylists=$state<OwnedPlaylist[]>([]),videoCursor=$state(''),playlistCursor=$state(''),libraryAccount=$state(''),libraryBusy=$state(false),chosenPlaylist=$state('')
  async function library(kind:'videos'|'playlists',more=false){
    if(!can('youtube_library')||!ready||libraryBusy)return
    const account=selected, version=selectionVersion
    if(libraryAccount!==account){libraryVideos=[];libraryPlaylists=[];videoCursor='';playlistCursor='';chosenPlaylist='';libraryAccount=account}
    libraryBusy=true;error=''
    try{
      const cursor=more?(kind==='videos'?videoCursor:playlistCursor):''
      const base='/youtube/accounts/'+encodeURIComponent(account)+'/'+kind+'?cursor='+encodeURIComponent(cursor)
      if(kind==='videos'){const r=await request<{items:OwnedVideo[];next_cursor?:string}>(base);if(!alive||selected!==account||selectionVersion!==version)return;libraryVideos=more?[...libraryVideos,...r.items.filter(v=>!libraryVideos.some(old=>old.id===v.id))]:r.items;videoCursor=r.next_cursor||''}
      else{const r=await request<{items:OwnedPlaylist[];next_cursor?:string}>(base);if(!alive||selected!==account||selectionVersion!==version)return;libraryPlaylists=more?[...libraryPlaylists,...r.items.filter(p=>!libraryPlaylists.some(old=>old.id===p.id))]:r.items;playlistCursor=r.next_cursor||''}
    }catch(e){if(alive&&selected===account&&selectionVersion===version)fail(e)}finally{libraryBusy=false}
  }
  async function playlistAdd(){
    if(!can('youtube_playlist_add')||!ready||libraryAccount!==selected||!libraryPlaylists.some(p=>p.id===chosenPlaylist)||!libraryVideos.some(v=>v.id===videoID)||submitting)return
    const account = accounts.find(a => a.id === selected)
    const playlist = libraryPlaylists.find(p => p.id === chosenPlaylist)
    if(!account || !playlist || !confirm(t(`Add video ${videoID} to ${playlist.title} on ${account.label}?`,`${videoID} videosu ${account.label} hesabında ${playlist.title} listesine eklensin mi?`)))return
    await submit('youtube_playlist_add',{account_id:selected,playlist_id:chosenPlaylist,video_id:videoID})
  }
  const validTitle = (v: string) => !!v.trim() && Array.from(v).length <= 100 && !/[<>]/.test(v)
  const validDescription = (v: string) => new TextEncoder().encode(v).length <= 5000 && !/[<>]/.test(v)
  const tagList = (v: string) => v.split(',').map(x => x.trim()).filter(Boolean)
  const validTags = (v: string) => tagList(v).reduce((sum,x) => sum + Array.from(x).length + 3, 0) <= 500
  const validCategory = (v: string) => !v.trim() || /^[0-9]{1,4}$/.test(v.trim())
  const uploadValid = $derived(ready && videoAssets.some(a => a.id === assetID) && (!thumbID || images.some(a => a.id === thumbID)) &&
    validTitle(title) && validDescription(description) && validTags(tags) && validCategory(category) && ['yes','no'].includes(kids) &&
    (privacy !== 'public' || confirmed))
  async function upload() {
    if (!can('youtube_upload') || submitting || !uploadValid) return
    const account = accounts.find(a => a.id === selected)
    if (!account || !confirm(t(`Queue a real YouTube upload to ${account.label} (${account.channel_id}) with ${privacy} visibility?`, `${account.label} (${account.channel_id}) kanalına ${privacy} görünürlüğüyle gerçek bir YouTube yüklemesi kuyruğa alınsın mı?`))) return
    try {
      await submit('youtube_upload', {
        account_id: selected, asset_id: assetID, title: title.trim(), description,
        tags: tagList(tags), category_id: category.trim(), privacy, made_for_kids: kids === 'yes',
        ...(thumbID ? { thumbnail_asset_id: thumbID } : {}), ...(privacy === 'public' ? { confirm_public: confirmed } : {})
      })
    } finally { privacy = 'private'; confirmed = false }
  }
  async function metadata() {
    if (!can('youtube_metadata') || submitting || !ready || !/^[A-Za-z0-9_-]{11}$/.test(videoID)) return
    if ((editTitle && !validTitle(editTitle)) || (editDescEnabled && !validDescription(editDescription)) ||
        (editTagsEnabled && !validTags(editTags)) || !validCategory(editCategory)) {
      error = t('Invalid metadata values.', 'Geçersiz video bilgisi değerleri.'); return
    }
    const changes = {
      ...(editTitle ? { title: editTitle.trim() } : {}),
      ...(editDescEnabled ? { description: editDescription } : {}),
      ...(editTagsEnabled ? { tags: tagList(editTags) } : {}),
      ...(editCategory.trim() ? { category_id: editCategory.trim() } : {})
    }
    if (!Object.keys(changes).length) { error = t('Choose at least one metadata field.', 'En az bir video bilgisi alanı seçin.'); return }
    const account = accounts.find(a => a.id === selected)
    if (!account || !confirm(t(`Queue metadata changes for video ${videoID} on ${account.label}?`, `${account.label} hesabında ${videoID} videosunun bilgi değişiklikleri kuyruğa alınsın mı?`))) return
    await submit('youtube_metadata', { account_id: selected, video_id: videoID, ...changes })
  }
  async function thumbnail() {
    if (!can('youtube_thumbnail') || submitting || !ready || !/^[A-Za-z0-9_-]{11}$/.test(videoID) || !images.some(a => a.id === editThumb)) return
    const account = accounts.find(a => a.id === selected)
    if (!account || !confirm(t(`Queue thumbnail replacement for video ${videoID} on ${account.label}?`, `${account.label} hesabında ${videoID} videosunun kapağı değiştirilmek üzere kuyruğa alınsın mı?`))) return
    await submit('youtube_thumbnail', { account_id: selected, video_id: videoID, thumbnail_asset_id: editThumb })
  }
  onMount(() => {
    let previouslySupported = false
    let sessionGeneration=adminSession.view().generation
    const unsubscribe=adminSession.subscribe(view=>{
      if(view.generation===sessionGeneration)return
      sessionGeneration=view.generation;previouslySupported=false
      statuses={};authorizations={};accounts=[];switchAccount('');selectionVersion++
      clientID='';clientSecret='';clearDesktopFile();confirmed=false
      libraryAccount='';libraryVideos=[];libraryPlaylists=[];videoCursor='';playlistCursor='';chosenPlaylist=''
    })
    let lastStatusPoll = 0
    const tick = () => {
      clock = Date.now()
      for (const id of Object.keys(authorizations)) if (Date.now() >= authorizations[id].expires) delete authorizations[id]
      if (!supported) {
        if (previouslySupported) { statuses = {}; authorizations = {}; previouslySupported = false }
        return
      }
      if (!previouslySupported) {
        if (busy || statusBusy) return
        previouslySupported = true; lastStatusPoll = Date.now(); void refreshAccounts(); return
      }
      if (!selected || busy || statusBusy) return
      if (selectedStatus?.status === 'authorizing' || selectedStatus?.busy || selectedAuth || Date.now() - lastStatusPoll >= 30_000) {
        lastStatusPoll = Date.now(); void refreshStatus()
      }
    }
    tick()
    const timer = setInterval(tick, 3000)
    return () => { alive = false; unsubscribe(); clearInterval(timer); clientSecret = ''; authorizations = {}; clearDesktopFile() }
  })
</script>

<div class="page-heading"><div><div class="eyebrow">{t('Publishing', 'Yayınlama')}</div><h1>YouTube</h1><p>{t('Connect your own desktop OAuth client and queue deliberate uploads or edits. No account is connected by default.', 'Kendi masaüstü OAuth istemcinizi bağlayıp bilinçli yükleme ve düzenleme işleri oluşturun. Varsayılan olarak bağlı hesap yoktur.')}</p></div><button class="secondary" disabled={!supported || busy || statusBusy} onclick={refreshAccounts}>{t('Refresh accounts', 'Hesapları yenile')}</button></div>
{#if !supported}<div class="banner warning">{demo ? t('No remote actions are available in demo.', 'Demoda uzak işlemler kullanılamaz.') : health?.capabilities.youtube_upload?.reason || t('YouTube capabilities are unavailable.', 'YouTube özellikleri kullanılamıyor.')}</div>{/if}
{#if error}<div class="banner warning" role="alert">{error}</div>{/if}
{#if notice}<div class="banner" role="status">{notice}</div>{/if}
<div class="channel-grid">
  <section class="panel youtube-panel">
    <div class="panel-head"><h2>{t('Account setup', 'Hesap kurulumu')}</h2></div>
    <form class="stack-form" onsubmit={e => { e.preventDefault(); void createAccount() }} autocomplete="off">
      <p class="hint">{t('In Google Cloud, enable YouTube Data API v3, configure the OAuth consent screen and add your Google account as a test user if required. Create a Desktop app OAuth client and download its JSON file. The core stores only the credentials in protected local storage.', 'Google Cloud’da YouTube Data API v3’ü etkinleştirin, OAuth onay ekranını yapılandırın ve gerekiyorsa Google hesabınızı test kullanıcısı olarak ekleyin. Masaüstü uygulaması türünde OAuth istemcisi oluşturup JSON dosyasını indirin. Çekirdek yalnızca kimlik bilgilerini korumalı yerel depoda saklar.')}</p>
      <a class="download-link" href="https://developers.google.com/identity/protocols/oauth2/native-app" target="_blank" rel="noopener noreferrer">{t('Google Desktop OAuth setup guide', 'Google masaüstü OAuth kurulum kılavuzu')}</a>
      <label class="field">{t('Account label', 'Hesap etiketi')}<input bind:value={label} maxlength="64" disabled={!supported || busy} /></label>
      <label class="field">{t('Channel ID', 'Kanal kimliği')}<input bind:value={channelID} maxlength="24" placeholder="UC…" disabled={!supported || busy} /></label>
      <p class="hint">{t('Copy the full channel ID (UC followed by 22 characters) from your YouTube account settings. Do not enter your @handle or a channel URL.', 'YouTube hesap ayarlarından tam kanal kimliğini (UC ve ardından 22 karakter) kopyalayın. @kullanıcı adınızı veya kanal bağlantısını girmeyin.')}</p>
      <label class="field">{t('Google Desktop OAuth JSON file', 'Google masaüstü OAuth JSON dosyası')}<input type="file" accept=".json,application/json" bind:this={desktopFileInput} onchange={selectDesktopFile} disabled={!supported || busy} /></label>
      {#if desktopFile}<button class="quiet" type="button" disabled={busy} onclick={clearDesktopFile}>{t('Remove file and enter credentials manually', 'Dosyayı kaldır ve kimlik bilgilerini elle gir')}</button>{:else}<p class="hint">{t('Or enter the client credentials manually.', 'Veya istemci kimlik bilgilerini elle girin.')}</p>{/if}
      <label class="field">{t('OAuth client ID', 'OAuth istemci kimliği')}<input bind:value={clientID} maxlength="512" disabled={!supported || busy || !!desktopFile} /></label>
      <label class="field">{t('OAuth client secret', 'OAuth istemci gizli anahtarı')}<input type="password" bind:value={clientSecret} maxlength="512" autocomplete="new-password" disabled={!supported || busy || !!desktopFile} /></label>
      <button class="primary" type="submit" disabled={!supported || busy || statusBusy}>{t('Store configuration', 'Yapılandırmayı kaydet')}</button>
    </form>
    <div class="panel-head"><h2>{t('Choose account', 'Hesap seç')}</h2></div>
    <div class="stack-form">
      <label class="field">{t('Configured account', 'Yapılandırılan hesap')}<select value={selected} onchange={e => { switchAccount(e.currentTarget.value); void refreshStatus() }} disabled={!supported || busy || statusBusy || submitting}><option value="">{t('Select account', 'Hesap seç')}</option>{#each accounts as account (account.id)}<option value={account.id}>{account.label} · {account.channel_id}</option>{/each}</select></label>
      {#if selectedStatus}<p class="hint">{statusText(selectedStatus.status === 'connected' && !freshVerification ? 'saved_token' : selectedStatus.status)}{selectedStatus.busy ? ' · ' + t('Busy', 'Meşgul') : ''}</p>{/if}
      <div class="button-group wrap"><button class="secondary" disabled={!canVerifySaved()} onclick={verifySavedAccount}>{t('Verify saved account', 'Kayıtlı hesabı doğrula')}</button><button class="secondary" disabled={!supported || !selected || busy || statusBusy || selectedStatus?.busy || !!selectedAuth || submitting} onclick={authorize}>{['connected','saved_token','authorization_failed','channel_verification_failed','verification_failed'].includes(selectedStatus?.status || '') ? t('Reconnect account', 'Hesabı yeniden bağla') : t('Prepare authorization', 'Yetkilendirme hazırla')}</button><button class="secondary" disabled={!supported || !selected || busy || statusBusy} onclick={() => refreshStatus()}>{t('Check local status', 'Yerel durumu kontrol et')}</button><button class="secondary" disabled={!supported || !selected || busy || statusBusy || selectedStatus?.busy || !!selectedAuth || submitting} onclick={deleteAccount}>{t('Remove local account', 'Yerel hesabı sil')}</button></div>
      {#if selectedAuth}<a class="download-link" href={selectedAuth.url} target="_blank" rel="noopener noreferrer">{t('Open Google authorization in browser', 'Google yetkilendirmesini tarayıcıda aç')}</a><p class="hint">{t('The link expires after five minutes. Complete consent in your browser, then check status.', 'Bağlantı beş dakika sonra sona erer. Tarayıcıda onayı tamamlayıp durumu kontrol edin.')}</p>{/if}
    </div>
  </section>
  <section class="panel youtube-panel">
    <div class="panel-head"><h2>{t('Upload video', 'Video yükle')}</h2><span class="subtle">{t('Default: private', 'Varsayılan: gizli')}</span></div>
    <form class="stack-form" onsubmit={e => { e.preventDefault(); void upload() }}>
      <label class="field">{t('Video asset', 'Video medyası')}<select bind:value={assetID} disabled={!supported || submitting}><option value="">{t('Select video', 'Video seç')}</option>{#each videoAssets as asset (asset.id)}<option value={asset.id}>{asset.name}</option>{/each}</select></label>
      <label class="field">{t('Optional thumbnail (JPG/PNG ≤ 2 MiB)', 'İsteğe bağlı kapak (JPG/PNG ≤ 2 MiB)')}<select bind:value={thumbID} disabled={!supported || submitting}><option value="">{t('None', 'Yok')}</option>{#each images as asset (asset.id)}<option value={asset.id}>{asset.name}</option>{/each}</select></label>
      {#if moreAssets}<button class="quiet" type="button" disabled={!supported} onclick={loadAssets}>{t('Load more media', 'Daha fazla medya yükle')}</button>{/if}
      <label class="field">{t('Title', 'Başlık')}<input bind:value={title} maxlength="100" disabled={!supported || submitting} /></label>
      <label class="field">{t('Description', 'Açıklama')}<textarea bind:value={description} rows="4" maxlength="5000" disabled={!supported || submitting}></textarea></label>
      <label class="field">{t('Tags (comma separated)', 'Etiketler (virgülle ayırın)')}<input bind:value={tags} maxlength="500" disabled={!supported || submitting} /></label>
      <label class="field">{t('Category ID (optional)', 'Kategori kimliği (isteğe bağlı)')}<input bind:value={category} maxlength="4" inputmode="numeric" disabled={!supported || submitting} /></label>
      <label class="field">{t('Audience (required)', 'Kitle (zorunlu)')}<select bind:value={kids} disabled={!supported || submitting}><option value="">{t('Choose explicitly', 'Açıkça seçin')}</option><option value="no">{t('Not made for kids', 'Çocuklara özel değil')}</option><option value="yes">{t('Made for kids', 'Çocuklara özel')}</option></select></label>
      <label class="field">{t('Visibility', 'Görünürlük')}<select value={privacy} onchange={e => { privacy = e.currentTarget.value as typeof privacy; confirmed = false }} disabled={!supported || submitting}><option value="private">{t('Private', 'Gizli')}</option><option value="unlisted">{t('Unlisted', 'Liste dışı')}</option><option value="public">{t('Public', 'Herkese açık')}</option></select></label>
      {#if privacy === 'public'}<label class="check-label"><input type="checkbox" bind:checked={confirmed} />{t('I explicitly authorize public visibility.', 'Herkese açık görünürlüğü açıkça onaylıyorum.')}</label>{/if}
      {#if !ready}<p class="hint">{t('Select a configured account and verify its authorization first.', 'Önce yapılandırılmış bir hesap seçip yetkilendirmesini doğrulayın.')}</p>{/if}
      <button type="submit" class="primary" disabled={!can('youtube_upload') || submitting || !uploadValid}>{t('Queue YouTube upload', 'YouTube yüklemesini kuyruğa al')}</button>
      <p class="hint">{t('If the video uploaded but its thumbnail failed, use Resume checkpoint in Jobs. The core verifies the existing video and retries the thumbnail without uploading the video again.', 'Video yüklenip kapak başarısız olursa İşler bölümündeki Kontrol noktasından sürdür seçeneğini kullanın. Çekirdek mevcut videoyu doğrular ve videoyu yeniden yüklemeden kapağı dener.')}</p>
    </form>
  </section>
</div>
<section class="panel youtube-panel chat-panel">
  <div class="panel-head"><h2>{t('Owned video library','Kanal video arşivi')}</h2></div>
  <div class="stack-form">
    <p class="hint">{t('Listings are fetched only when requested from the selected verified account.','Listeler yalnızca isteğinizle seçili ve doğrulanmış hesaptan alınır.')}</p>
    <div class="button-group wrap"><button class="secondary" disabled={!can('youtube_library')||!ready||libraryBusy} onclick={()=>library('videos')}>{t('Load videos','Videoları getir')}</button><button class="secondary" disabled={!can('youtube_library')||!ready||libraryBusy} onclick={()=>library('playlists')}>{t('Load playlists','Oynatma listelerini getir')}</button></div>
    {#if libraryAccount===selected}
      <label class="field">{t('Owned video','Kanal videosu')}<select bind:value={videoID}><option value="">{t('Select video','Video seç')}</option>{#each libraryVideos as v}<option value={v.id}>{v.snippet.title} · {v.status.privacyStatus}</option>{/each}</select></label>
      {#if videoCursor}<button class="quiet" disabled={libraryBusy} onclick={()=>library('videos',true)}>{t('More videos','Daha fazla video')}</button>{/if}
      <label class="field">{t('Owned playlist','Kanal oynatma listesi')}<select bind:value={chosenPlaylist}><option value="">{t('Select playlist','Oynatma listesi seç')}</option>{#each libraryPlaylists as p}<option value={p.id}>{p.title} · {p.privacy}</option>{/each}</select></label>
      {#if playlistCursor}<button class="quiet" disabled={libraryBusy} onclick={()=>library('playlists',true)}>{t('More playlists','Daha fazla liste')}</button>{/if}
      <button class="secondary" disabled={!can('youtube_playlist_add')||!ready||submitting||!libraryPlaylists.some(p=>p.id===chosenPlaylist)||!libraryVideos.some(v=>v.id===videoID)} onclick={playlistAdd}>{t('Queue playlist addition','Listeye eklemeyi kuyruğa al')}</button>
    {/if}
  </div>
</section>
<section class="panel youtube-panel chat-panel">
  <div class="panel-head"><h2>{t('Edit an existing video', 'Mevcut videoyu düzenle')}</h2></div>
  <div class="stack-form">
    <p class="hint">{t('The core verifies ownership of the video before making remote changes. Empty optional fields are left unchanged unless selected.', 'Çekirdek uzak değişiklik yapmadan önce video sahipliğini doğrular. Seçilmedikçe boş isteğe bağlı alanlar değişmez.')}</p>
    <label class="field">{t('Video ID (11 characters)', 'Video kimliği (11 karakter)')}<input bind:value={videoID} maxlength="11" disabled={!supported || submitting} /></label>
    <label class="field">{t('New title (optional)', 'Yeni başlık (isteğe bağlı)')}<input bind:value={editTitle} maxlength="100" disabled={!supported || submitting} /></label>
    <label class="check-label"><input type="checkbox" bind:checked={editDescEnabled} disabled={!supported || submitting} />{t('Replace description', 'Açıklamayı değiştir')}</label>
    {#if editDescEnabled}<textarea bind:value={editDescription} rows="3" maxlength="5000" aria-label={t('New description', 'Yeni açıklama')}></textarea>{/if}
    <label class="check-label"><input type="checkbox" bind:checked={editTagsEnabled} disabled={!supported || submitting} />{t('Replace tags', 'Etiketleri değiştir')}</label>
    {#if editTagsEnabled}<input bind:value={editTags} maxlength="500" aria-label={t('New comma-separated tags', 'Virgülle ayrılan yeni etiketler')} />{/if}
    <label class="field">{t('New category ID (optional)', 'Yeni kategori kimliği (isteğe bağlı)')}<input bind:value={editCategory} maxlength="4" disabled={!supported || submitting} /></label>
    <button class="secondary" disabled={!can('youtube_metadata') || !ready || submitting || !/^[A-Za-z0-9_-]{11}$/.test(videoID)} onclick={metadata}>{t('Queue metadata changes', 'Bilgi değişikliklerini kuyruğa al')}</button>
    <label class="field">{t('Replacement thumbnail', 'Yeni kapak')}<select bind:value={editThumb} disabled={!supported || submitting}><option value="">{t('Select JPG/PNG', 'JPG/PNG seç')}</option>{#each images as asset (asset.id)}<option value={asset.id}>{asset.name}</option>{/each}</select></label>
    <button class="secondary" disabled={!can('youtube_thumbnail') || !ready || submitting || !/^[A-Za-z0-9_-]{11}$/.test(videoID) || !editThumb} onclick={thumbnail}>{t('Queue thumbnail change', 'Kapak değişikliğini kuyruğa al')}</button>
  </div>
</section>
