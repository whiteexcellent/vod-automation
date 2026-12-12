# Kurulum / Setup

[İlk yerel deneme ve sorun giderme · First local run and troubleshooting](LOCAL-WALKTHROUGH.md)

**Durum / Status: 0.3.2-dev — local development only.** Existing binaries are historical development artifacts. Real Kick/Google access, external-media download, production service activation, installation acceptance and public distribution remain **HOLD** until separately authorized and validated. This guide documents available setup interfaces; following the guide is not itself a test result.

- [Türkçe hızlı başlangıç](#türkçe-hızlı-başlangıç)
- [English quick start](#english-quick-start)
- [Core CLI reference / Ortak komutlar](#core-cli-reference)
- [Developer builds / Geliştirici derlemeleri](#developer-builds)
- [Offline maintenance / Çevrimdışı bakım](#offline-maintenance)

## Türkçe hızlı başlangıç

### 1. Windows: taşınabilir ZIP veya kurulum

1. Yalnızca güvenilir ve yerel kullanım için onaylanmış bir Windows x64 paketi kullanın. Önce dış SHA-256 listesindeki değer ile ZIP/EXE hash'ini karşılaştırın. Güncel paket yoksa eski 0.3.0 çıktısını yeni özelliklerin kanıtı saymayın.
2. ZIP için tüm dosyaları yeni bir klasöre açın; sadece tek EXE'yi taşımayın. Kurulum EXE'si kullanıcı başına `%LOCALAPPDATA%\Programs\VOD Automation Studio` konumuna kurulum yapacak şekilde tasarlanmıştır. Kurulum ve yükseltme bu aşamada kabul testi bekliyor; geliştirme için taşınabilir paket veya kaynaktan Core tercih edin.
3. `vod-tray.exe` çalıştırın. Sistem tepsisinden Studio açılır, duraklatma/sürdürme, durum, varsayılan tarayıcı, Core'u durdurma ve çıkış kullanılabilir. `--background` yalnızca tepsiyi ve Core'u başlatır; otomatik başlangıç açık değildir.
4. Arayüz adresi http://127.0.0.1:18765. Yerel Studio penceresi için [Microsoft WebView2 Evergreen Runtime](https://developer.microsoft.com/microsoft-edge/webview2/) gerekir. Kurulumunu kendiniz yönetirsiniz; tarayıcı arayüzü alternatiftir.
5. Kapatma: Studio penceresini kapatmak işleri durdurmaz. Tepsi menüsündeki çıkış seçeneği kendi Core sürecini sonlandırır. Aynı portta başka Core/tepsi çalışıyorsa ikinci birini başlatmayın. Oturum açılışında başlatma isteğe bağlıdır; bu geliştirme aşamasında etkinleştirmeyin.

Varsayılan tepsi veri konumu `%LOCALAPPDATA%\VODAutomationStudio\data`; EXE klasörü değildir. Doğrudan Core'un varsayılanı işletim sisteminin kullanıcı yapılandırma dizini altında `VODAutomationStudio` olduğundan aynı olmayabilir. Ayrı test için yeni ve açıkça belirtilen veri dizini kullanın. Kaldırma tasarımı kullanıcı verisini saklar; bu davranış kurulum üzerinde henüz kabul edilmiş değildir.

### 2. FFmpeg ve ilk yerel deneme

[FFmpeg / FFprobe](https://ffmpeg.org/download.html) ayrı edinilir. Her iki aracın PATH üzerinde olduğunu `ffmpeg -version` ve `ffprobe -version` ile kontrol edin. Alternatif olarak doğrudan Core'a `--ffmpeg` ve `--ffprobe` ile tam EXE yolu verin. H.264/AAC yazılım kodlama ve chat için libass gereksinimlerini kullandığınız dağıtımın desteklediğini doğrulayın. Yeniden başlatınca Sağlık/Health yanıtındaki özellikler tespit edilen araçlara göre değişir. Paket FFmpeg kurmaz veya indirmez.

İlk denemede kendi küçük yerel medya dosyanızı kullanın: Medya'ya aktarın, önizleyin, proje oluşturun ve kesme/dışa aktarma sonucunu kontrol edin. Kapak için JPG/PNG 1280×720 ve en fazla 2 MiB hedefleyin. Chat için izinli JSONL dosyası ve UTC yayın başlangıç/bitiş aralığı kullanın. Her satır bir JSON nesnesi, kimlikler metin olmalıdır. Hata veya iptal önceki kabul edilmiş satırları geri almaz; çakışan kayıtları düzeltin. Gözlem olmayan dönemler kayıp mesaj kanıtı değildir. Chat veya önizlemenin tamamlığı garanti edilmez. Kaynak dosyalar yerel kütüphaneye alınır; yeterli boş alan bırakın.

### 3. YouTube OAuth (yalnızca sonraki yetkilendirilmiş canlı test)

Aşağıdaki adımları gerçek sağlayıcı işlemleri için açık onay verilene kadar uygulamayın.

1. Kendi Google Cloud projenizde YouTube Data API v3'ü etkinleştirin. OAuth onay ekranını, kullanıcı kitlesini ve gerekiyorsa test kullanıcılarını yapılandırın. [Google masaüstü OAuth kılavuzu](https://developers.google.com/identity/protocols/oauth2/native-app) sağlayıcı tarafındaki güncel ayrıntıları açıklar.
2. **Desktop app / Masaüstü uygulaması** türünde OAuth istemcisi oluşturun ve istemci JSON dosyasını güvenli yerel konuma kaydedin. Web istemcisi veya service-account JSON desteklenmez. Dosyayı GitHub'a, sohbete veya loglara koymayın. Uygulama Google hesabı şifresi istemez.
3. YouTube ekranında hesap etiketi ve hedef kanalın tam kanal kimliğini girin: UC + 22 karakter. `@handle`, kanal URL'si veya görüntülenen ad yeterli değildir. İndirilen JSON'u seçin ya da istemci kimliği ve gizli anahtarı elle girin. Yapılandırmayı kaydetmek bağlantı kurmak değildir.
4. Yetkilendirme hazırla → Google yetkilendirmesini tarayıcıda aç. Core ve sistem tarayıcısı aynı makinede olmalıdır; yerel geri dönüş rastgele loopback portunu kullanır. PKCE S256 ve tek kullanımlık state vardır. Bağlantı beş dakika sonra sona erer. Yerleşik WebView2 yerine tepsinin varsayılan tarayıcı seçeneğini kullanın. İstenen tam YouTube yönetim kapsamını (`https://www.googleapis.com/auth/youtube`) ancak hesabın sahibi olarak kabul edin.
5. Uygulamaya geri dönün, durumu kontrol edin. Yanlış kanal mevcut çalışan hesabın belirteçlerini değiştirmemelidir. `saved_token` yalnızca saklanmış belirteçtir; Kayıtlı hesabı doğrula ile hedef kanalı yeniden doğrulayın. `connected` durumu kısa süreli (5 dakika) doğrulamayı temsil eder, API erişiminin sürekli garantisi değildir. Yeniden bağlanmadan önce hesabı, kota ve izinleri kontrol edin.
6. İleride onaylı yükleme testinde doğru hesap/video seçin, başlık, isteğe bağlı JPG/PNG kapak ve zorunlu çocuklara özel kitle tercihini belirleyin. Varsayılan `private` (gizli) korunur. `unlisted` (liste dışı) bağlantıyı bilenlere erişim verebilir; `public` (herkese açık) açık onay ister ve mevcut release politikası kapsamında HOLD'dur. Elle oluşturulan tamamlanmış kaynak zinciri yalnızca private yükleme oluşturur. Gerçek görünürlüğü YouTube'da kontrol edin; isteğin gönderilmesi tamamlandığı anlamına gelmez.

Yerel hesabı silme, Google'daki yetkiyi iptal etmez veya video/oynatma listesi silmez. Bekleyen ve belirsiz ilişkili işler varsa silme engellenir. Sağlayıcı iznini kaldırmak istendiğinde Google hesabı üzerinden ayrı işlem gerekir. Windows DPAPI, Linux özel AES-GCM anahtarı kullanır; eski makineden token/anahtar dosyası kopyalamayın. Headless OAuth desteklenmez.

### 4. Kick ve otomasyon

Çevrimdışı kullanım için hiçbir Kick yapılandırma bayrağı vermeyin. Mevcut güvenli yaklaşım izinli yerel medya, doğrudan HTTPS veya kısıtlı sonlu şifresiz MPEG-TS HLS kaynağını elle eklemek ve varsa izinli chat JSONL aktarmaktır. İş akışında kayıtlı kanal, sabit kaynak kimliği, tamamlanmış başlangıç/bitiş zamanı ve kaynak URL'si açıkça belirtilir. Bir yayının bitmesi VOD bulunduğunu kanıtlamaz. Aynı kaynak yeni bir zincir oluşturmaz; farklı veri çakışma verir.

Tamamlanan VOD otomasyonu ekranında kayıtlı kanal seçip **Kayıtlı profili yükle** düğmesine basın. Sadece arşiv veya özel yükleme modunda kaydedilecek HLS kalite yüksekliğini belirleyin: 0/boş değer en yüksek mevcut varyant, 1–16384 arasında tam sayı ise listede bulunması gereken kesin yüksekliktir (ör. 1080). Bu bir dönüştürme veya yaklaşık kalite seçimi değildir; pozitif tercih doğrudan HTTPS ve yerel dosya modlarıyla kullanılamaz. Pozitif profil için önce HLS kaynak türünü seçin, ardından **Kayıtlı profili uygula** düğmesini kullanın. İlgili kalite ve yükleme alanları kilitlenir; değiştirmek için manuel politikaya geçin veya yeni profil revizyonunu uygulayın. Profil kaydetmek kaynak izni vermez, kaynak sorgulamaz ve iş kuyruğu oluşturmaz. Kaynağı ayrıca seçip yetkinizi onaylayın. Sonradan yapılan profil değişiklikleri önceden oluşturulan işleri değiştirmez; eski revizyonla yeni iş oluşturulamaz.

Resmi Kick uygulama belirteciyle canlı kanal sorgulama ve imzalı chat/durum webhook alıcısı kodda bulunmaktadır; gerçek sağlayıcı erişimi, abonelik oluşturma ve HTTPS relay kurulumu HOLD'dur. Otomatik VOD keşfi, özel/korumalı uç noktalardan indirme ve geçmiş chat çekme desteklenmiş değildir. `channel.followed` mevcut webhook yapılandırmasında kabul edilmez.

## English quick start

### 1. Windows portable or per-user installer

1. Use a trusted, explicitly approved local development bundle. Compare the external SHA-256 file with the ZIP/EXE hash; earlier 0.3.0 artifacts are not evidence for newer source.
2. Extract the entire portable ZIP to a new directory. The unsigned per-user installer targets `%LOCALAPPDATA%\Programs\VOD Automation Studio`. Installation, upgrade and uninstall acceptance are still HOLD; prefer portable or source-based local development.
3. Launch `vod-tray.exe`. The notification area controls Core, pause/resume, status, browser/Studio launch and exit. `--background` starts the tray without opening Studio. Login startup is optional and should remain disabled for this development stage.
4. Visit http://127.0.0.1:18765. Native Studio needs [Microsoft WebView2 Evergreen Runtime](https://developer.microsoft.com/microsoft-edge/webview2/); a regular browser is an alternative. Closing Studio leaves jobs running. Exit using the owning tray; do not launch a second Core on the same port.

Tray data normally lives at `%LOCALAPPDATA%\VODAutomationStudio\data`. Direct Core defaults to the OS user configuration directory under `VODAutomationStudio`, which may differ. Use an explicit fresh data path for isolated development. Portable is not a self-contained data-directory mode. Uninstall is designed to preserve data; installed lifecycle is unverified.

### 2. FFmpeg / FFprobe

Obtain trusted [FFmpeg and FFprobe](https://ffmpeg.org/download.html) independently, place both on PATH, and check `ffmpeg -version` / `ffprobe -version`. Direct Core can take absolute tool paths through `--ffmpeg` / `--ffprobe`. Software H.264/AAC encoding and libass support are needed for corresponding features. Health reports available capabilities; the application does not bundle, fetch or install FFmpeg.

Start with a small permitted local file, import it into Media, preview, trim and inspect the export. A cover can use local assets/video frames, with 1280×720 JPG/PNG up to 2 MiB for upload. Import permitted chat JSONL with explicit UTC bounds; missing intervals are unknown. Keep enough disk space and retain originals.

Chat JSONL example (synthetic, one object per line; IDs remain strings):

~~~json
{"channel":"example","message_id":"message-1","user_id":"123456789012345678","username":"viewer","content":"Hello","timestamp":"2026-01-01T20:00:00Z"}
~~~

The importer treats rows as imported observations, not signed webhook events.
Accepted lines remain stored if a later line fails or import is interrupted.
Fix the reported line before retrying; identical messages deduplicate, and
conflicting same-identity data is rejected. Gap reporting cannot distinguish
silence from delivery loss. Inspect the exact interval and acknowledge that the
start matches video time zero before chat overlay. An interrupted export is
not a complete archive.

### 3. YouTube OAuth and private policy (future authorized validation)

Do not initiate real consent or uploads until that validation is explicitly approved.

1. In your own Google Cloud project, enable YouTube Data API v3, configure the OAuth consent screen/audience and add test users if required. See [Google's native OAuth guide](https://developers.google.com/identity/protocols/oauth2/native-app).
2. Create a **Desktop app** OAuth client and download its JSON to a private location. Do not commit or share credentials. Web and service-account JSON are rejected. No Google password should be entered into Studio.
3. In Studio's YouTube account setup enter a label and the exact channel ID (UC followed by 22 characters), not a handle or URL. Import the JSON or enter its client ID and secret manually. Saving configuration does not connect an account.
4. Prepare authorization and open the Google link using the system browser on the Core machine. The random loopback callback uses PKCE S256 and single-use state; consent expires after five minutes. The requested scope is `https://www.googleapis.com/auth/youtube`, used for the implemented upload and management operations. Review permissions and only consent as the account owner.
5. Check account status. A `saved_token` is not verified authorization. Use Verify saved account to check the exact configured channel. `connected` represents recent verification (five-minute lifetime), not persistent provider availability. Reconnect when necessary. The implementation uses protected local storage (DPAPI on Windows, an explicit private AES-GCM key on Linux), not plaintext. Headless OAuth is unsupported.
6. In an approved test choose the correct video and channel, title, optional thumbnail and required made-for-kids selection. Default `private` is the appropriate test setting; `unlisted` is accessible to people with the link, and `public` requires explicit confirmation and remains HOLD. The manually supplied source workflow can only create private upload children. Confirm actual returned visibility and ownership; do not duplicate an upload when its outcome is uncertain.

Local account deletion blocks unresolved associated work and does not revoke the remote Google grant or delete videos/playlists. Remote revocation is a separate account action.

### 4. Kick and source workflows

With no Kick flags supplied, Core is usable offline. Import authorized local media and permitted chat JSONL. The source workflow also accepts an explicitly authorized completed source (registered channel, stable source ID, UTC interval and eligible URL), with an optional private-upload child. Repeating identical inputs deduplicates; changing the same identity conflicts. Direct HTTPS and restricted finite unencrypted same-origin MPEG-TS HLS are the implemented download types. No real external fetch is authorized by this guide.

In Completed VOD automation, choose a registered channel and **Load saved profile**. For archive-only or private-upload mode, set the HLS quality to save: 0/blank means the highest available variant, and an integer from 1 to 16384 requires that exact advertised height (e.g. 1080). It is not a transcode or a nearest-quality fallback. Positive preferences cannot be applied to direct HTTPS or imported local sources. For a positive preference, select HLS source mode first, then **Apply saved profile**. The applied quality and upload fields are locked; detach to manual policy or explicitly apply a newly saved revision to change them. Saving a profile neither authorizes a source, inspects a playlist nor queues work. Select and authorize each source separately. Later profile edits do not change existing workflows, and an old revision cannot authorize new work.

Official live-channel polling and signed chat/status webhook ingress are configurable source features. Live access, subscription provisioning and relay deployment remain HOLD. No supported official completed-VOD listing/playback/download or historical chat endpoint has been established. An ended stream is not proof of VOD availability, and a follower event is not a completion event.

## Core CLI reference

All flags below come from `cmd/vod-core/main.go`. A profile alone does not enable a network service, connect an account or discover a VOD. Optional features appear in Health only when configured/detected. Use `vod-core --help` (or `.\vod-core.exe --help`) to check the exact binary in hand.

| Flag | Default / constraint |
| --- | --- |
| `--mode pc\|server\|hybrid` | `pc`. Server/hybrid require authenticated management with a pre-enrolled verifier store; no legacy unauthenticated server/hybrid mode exists. |
| `--listen IP:PORT` | `127.0.0.1:18765`. Explicit IPv4/IPv6 loopback IP only; no `0.0.0.0` or public management listener. |
| `--admin-auth-required` / `--admin-auth-store PATH` | Required together for authenticated management. PATH must be an existing absolute canonical private verifier directory outside Core data, already enrolled and StoreReady. Empty, missing, unsafe or unsupported storage stops startup before any listener. Core does not create or enroll the store. Windows OpenStore is currently unsupported. |
| `--admin-auth-legacy-local` | Explicitly selects the historical unauthenticated loopback policy for PC mode only. It is not authentication or proof of never-enrollment; never use it for an enrolled installation. Exactly one of this flag or `--admin-auth-required` is required. With neither, startup refuses. |
| `--data-dir PATH` | `os.UserConfigDir()/VODAutomationStudio`. Use a separate fresh path per instance; never legacy data. |
| `--web-dir PATH` | `web/dist`. Built Studio assets; choose an absolute path for detached launches. |
| `--ffmpeg PATH` / `--ffprobe PATH` | `ffmpeg` / `ffprobe`. External executables. |
| `--reserve-mib N` / `--max-import-mib N` | `2048` / `65536` MiB. Reserve 0–1,073,741,824; import limit 1–1,048,576. Guards, not OS quotas. |
| `--shutdown-stdin` / `--instance-id ID` | Launcher lifecycle options; not needed for ordinary manual startup. Instance ID is a fence, not an authentication token. |
| `--kick-client-file FILE` | Optional newly created private JSON. Enables official app-token/channel polling. HOLD for real access. |
| `--kick-webhook-listen IP:PORT` / `--kick-webhook-config FILE` | Both required together; separate loopback listener. HOLD for real subscriptions/relay. |
| `--credential-key-file FILE` | Private existing 32-byte Linux AES-GCM key for protected credentials. No plaintext fallback. |
| `--generate-credential-key FILE` | Linux-only explicit new key generation and exit; parent must be private and key must not exist. |
| `--remote-tls-listen IP:PORT` / `--remote-cert FILE` / `--remote-key FILE` | All three required; server/hybrid coordinator only, cannot also specify agent origin. Separate TLS listener, no management API exposure. |
| `--agent-origin HTTPS_ORIGIN` / `--agent-ca FILE` | Hybrid outbound agent only; optional CA PEM, trusted TLS required. |
| `--agent-enroll` / `--agent-label LABEL` | Enrollment once and exit; requires hybrid origin, nonempty label and one-use code via stdin; no `--shutdown-stdin` during enrollment. |

### PC / Windows local Core

In an extracted directory containing all files, with tray/Core stopped, start a separate local Core:

This example explicitly selects the legacy local-only policy. It has no admin sessions or CSRF protection; local loopback, Host and Origin checks remain in force.

~~~powershell
$data = Join-Path $env:LOCALAPPDATA 'VODAutomationStudio\docs-local-test'
$web = (Resolve-Path 'web/dist').Path
.\vod-core.exe --mode pc --listen 127.0.0.1:18765 --data-dir $data --web-dir $web --admin-auth-legacy-local
~~~

Open the local browser; in another terminal, a read-only health check is:

~~~powershell
curl.exe --noproxy "*" http://127.0.0.1:18765/api/v1/health
~~~

Use Ctrl+C for manually started Core. Stop it before starting a tray on the same port. Tray supports `--background`, `--quit`, `--remove-autostart`, `--data-dir` and `--web-dir`; it explicitly selects the PC legacy policy and refuses server/hybrid because its management client has no authenticated session UI. It does **not** forward all optional Core flags (Kick/remote/credential configuration requires direct Core invocation). Do not launch native `vod-studio.exe` independently; it expects its owning tray's verified instance ID and an explicit WebView2 profile.

### Server / Linux local Core

An extracted Linux amd64 development bundle contains Core, maintenance and static web assets; no Win32 tray or Wails window. Authenticated mode requires a pre-enrolled ready verifier store. The trusted offline enrollment console and Linux native-runtime acceptance are not yet available, so this is a future command shape rather than a runnable smoke test:

~~~bash
./vod-core --mode server --listen 127.0.0.1:18765 --data-dir "$HOME/.local/state/vod-automation-local-test" --web-dir "$PWD/web/dist" --admin-auth-required --admin-auth-store "$HOME/.local/state/vod-admin-auth"
~~~

The verifier directory must already exist, be OS-verified and contain a valid enrolled record bound to that exact Core data directory and identity. No automatic enrollment or fallback is performed. Do not substitute the PC legacy flag for a server/hybrid profile.

The historical Remote-Hybrid-Smoke harness is currently blocked before build or listener creation. It does not manufacture verifier records or send unauthenticated management requests; a future revision must use separate synthetic verifier stores and authenticated clients for each Core process before the TLS smoke can run again.

Local media operations do not need provider credentials. For a later separately authorized protected-credential configuration on Linux, create a user-owned private parent directory (0700) and generate a new key once:

~~~bash
mkdir -m 700 "$HOME/.vod-credentials-test"
./vod-core --generate-credential-key "$HOME/.vod-credentials-test/key"
~~~

Add `--credential-key-file "$HOME/.vod-credentials-test/key"` to subsequent starts that need protected storage. Never replace a key relied on by existing credentials. Key files are not part of backups. Do not transfer protected state between OS users/machines. The example uses a fresh parent; if it already exists, inspect it rather than replacing it.

The systemd unit is an example only. Production service installation, activation, firewall/TLS exposure and actual Linux runtime acceptance remain HOLD; do not run privileged service commands as part of the setup smoke test.

### Hybrid / scoped TLS lab (HOLD for real deployment)

The current implementation supports a separate TLS coordinator and enrolled outbound agent. Existing same-machine fixture evidence is recorded in the prior validation document. A real multi-host rollout and public listener are not accepted. The command shapes below are for a future explicitly authorized local lab with already provisioned trusted test certificates; they do not create certificates, enroll real devices or open public ports.

Coordinator (server or hybrid), independent data and management port:

~~~bash
./vod-core --mode server --listen 127.0.0.1:18765 --data-dir "$PWD/coordinator-test-data" --web-dir "$PWD/web/dist" --admin-auth-required --admin-auth-store /absolute/pre-enrolled-admin-store --remote-tls-listen 127.0.0.1:18766 --remote-cert /absolute/test-cert.pem --remote-key /absolute/test-key.pem
~~~

Use the coordinator's local Devices panel to issue a scope-specific one-use enrollment code (600 seconds). The agent runs with a different data directory and management port. The cert must be trusted and valid for the actual origin. On Linux supply a private credential key for the agent; on Windows protected storage uses DPAPI. Linux example:

~~~bash
./vod-core --mode hybrid --listen 127.0.0.1:18767 --data-dir "$PWD/agent-test-data" --web-dir "$PWD/web/dist" --admin-auth-required --admin-auth-store /absolute/pre-enrolled-agent-admin-store --credential-key-file /absolute/private/agent-key --agent-origin https://127.0.0.1:18766 --agent-ca /absolute/test-ca.pem --agent-enroll --agent-label local-test-agent
~~~

Supply the code through stdin and EOF (on an interactive POSIX terminal Ctrl+D after the input). Do not place the code in shell arguments, saved scripts or logs. Restart the same command without `--agent-enroll` and `--agent-label` to run the enrolled agent. Do not combine coordinator flags with agent origin. The agent needs FFmpeg and FFprobe. Only scoped media probes and explicitly authorized direct/HLS downloads can be dispatched. Assets stay on that agent, not in a unified shared media library. A bounded small-artifact protocol foundation exists in `internal/remote` (8 MiB per file, 32 MiB total reserved logical bytes, 48 KiB chunks), but the main app passes `Config.Artifacts=nil`, exposes `remote_artifact_transfer.available=false` in Health, and does not connect the protocol to the agent, UI or Core media library. Only isolated package tests opt in directly. There is no application-level remote file transfer; remote upload, remote rendering, user login and automatic failover are outside the supported contract. No headless Google OAuth.

### Kick optional configuration shape (HOLD)

This is reference syntax only. No live config is supplied and no subscriptions are created here. If a real owner-authorized test is later approved, register the intended channel locally and provide a private new config:

~~~json
{"client_id":"REPLACE_WITH_OWN_CLIENT_ID","client_secret":"REPLACE_WITH_OWN_SECRET"}
~~~

Use `--kick-client-file /absolute/private/kick-client.json`. The optional separate signed webhook listener accepts both config and listener flags; its configuration shape is:

~~~json
{
  "subscriptions": {
    "REPLACE_WITH_OFFICIAL_SUBSCRIPTION_ID": {
      "broadcaster_id": "123456",
      "channel": "example",
      "event": "chat.message.sent"
    }
  }
}
~~~

`livestream.status.updated` is also supported; `channel.followed` is not. Each configured subscription is associated with its exact broadcaster and channel. `--kick-webhook-config /absolute/private/kick-webhook.json --kick-webhook-listen 127.0.0.1:8766` enables only the dedicated `POST /webhooks/kick` listener, not automatic provider subscription or HTTPS relay provisioning. No public relay deployment is included.

## Developer builds

Do not package the changing worktree before source stabilization. Commands describe the intended developer workflow after the build is explicitly authorized. Pinned toolchain: Go 1.27.5, Node 24.19.0, npm 11.17.0, Windows NSIS 3.13. FFmpeg is external. Use the lockfiles and do not commit generated data or secrets.

Root module and desktop module verification (PowerShell from root):

~~~powershell
go mod verify
go test -p 2 -count=1 ./...
go vet ./...
Push-Location desktop
go mod verify
go test -tags production ./...
go vet -tags production ./...
Pop-Location
Push-Location web
npm ci --no-audit --no-fund
npm run check
npm test
npm run build
Pop-Location
node --test packaging/bundle.test.mjs
~~~

Use a fresh output version to avoid collisions with existing historical artifacts. Windows:

~~~powershell
powershell -NoProfile -File scripts/Build-Windows.ps1 -Version 0.3.2
~~~

For portable-only local artifact use `-SkipInstaller`; `-SkipWebBuild` reuses existing UI assets and labels the package as prebuilt, not a fresh release. To use the pinned portable tools explicitly pass `-GoExe`, `-NodeDir` and `-NsisExe` with their actual paths. Linux native build, or Windows cross-build after independently building/testing web assets:

~~~bash
bash scripts/build-linux.sh 0.3.2
~~~

~~~powershell
powershell -NoProfile -File scripts/Build-LinuxCross.ps1 -Version 0.3.2
~~~

The source version is 0.3.2-dev and the default numeric package/update-comparator version is 0.3.2. This is a development candidate, not an approved public release. Bundle scripts stage an allowlisted file set and record toolchain, lockfile and payload hashes in `MANIFEST.json` and `SHA256SUMS.txt`. Compare the outer archive checksum separately. For a fresh expanded bundle, use the manifest verification helper:

~~~powershell
node packaging/bundle.mjs verify "dist/vod-automation-studio-0.3.2-windows-amd64" windows-amd64 0.3.2
~~~

On Linux, `sha256sum -c SHA256SUMS.txt` in the extracted bundle checks the listed payloads; the Node helper also checks the exact inventory. This is integrity checking, not release-signature verification. Licensing gaps are recorded in the manifest/notices; no project root license has been selected. Public distribution remains HOLD.

## Offline maintenance

**Core/Tray must be stopped**. Backup uses the same data-directory lock; it does not make a live database backup while the Core owns it. Use absolute paths, a new archive outside the data directory, and a new restore destination. Windows example, substitute your own paths:

~~~powershell
.\vod-maintenance.exe backup --data-dir "C:\example\vod-data" --archive "C:\example\backup-new.zip"
.\vod-maintenance.exe verify --archive "C:\example\backup-new.zip"
.\vod-maintenance.exe restore --archive "C:\example\backup-new.zip" --data-dir "C:\example\restored-new"
~~~

Linux uses the same flags on `./vod-maintenance` with POSIX absolute paths. Review the manifest/redactions/orphan report. Only registered media and selected sanitized databases are archived; no original job payload/result/idempotency key, YouTube accounts/credentials/checkpoints, workflow/lease/remote state, unknown files or private key. Restored nonterminal jobs become `needs_review` and queue is paused. Restore is not a mechanism to resume a protected provider upload, recover orphan media, transfer device identity or migrate legacy databases. Archives contain private media/chat in **unencrypted** form; a crash can leave temporary raw DB scratch. Handle both privately.

Offline signed update check (only with a trusted operator-supplied key and independently signed package):

~~~powershell
.\vod-maintenance.exe verify-update --manifest "C:\example\update-manifest.json" --signature "C:\example\update.sig" --public-key "C:\example\trusted-public-key.bin" --package "C:\example\vod-automation-studio-0.3.3-windows-amd64.zip"
~~~

The verifier expects a raw 32-byte Ed25519 public key, raw 64-byte signature and exact JSON bytes. Its schema is separate from the distribution inventory. Fields: `schema` (1), `version` (strictly greater than compiled current version 0.3.2; 0.3.3 is only a hypothetical example), `os`, `arch`, `file` (canonical package basename), `bytes` and lowercase `sha256`. It accepts matching amd64 Windows ZIP/setup or Linux tar.gz, subject to the 2 GiB package ceiling. It never downloads, installs, replaces or rolls back a package. An unsigned build or a locally generated checksum is not a signed update.

**Legacy / eski sistem:** `.legacy-local` korunur ve yeni veri/yapılandırma dizini olarak kullanılamaz. Otomatik eski veritabanı, token, iş kuyruğu veya checkpoint geçişi yoktur. Eski medyayı/veriyi taşımadan önce ayrı izin ve doğrulanmış dışa aktarım gerekir; yalnızca izinli medya ve JSONL yeni kütüphaneye aktarılmalıdır. Yeni uygulamanın önceki projelerdeki tek klip belge biçimini okuyabilmesi, eski sistemin tamamını taşıyabildiği anlamına gelmez.

See [CAPABILITIES.md](CAPABILITIES.md) for source-level feature status and open acceptance gates.
