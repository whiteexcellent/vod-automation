# V1 kabul kaydı

**12 Aralık 2026** · [Güncel çalışma kaydı ve test kanıtları](V1-2026-12-12.md) · 93 işin sıralı dökümü için `node scripts/check-v1.mjs --all` çalıştırın. Önceki tarihli durum sayıları o günkü adaylara aittir.


**11 Aralık 2026 devam oturumu 3:** [güncel izole aday ve kanıt](VALIDATION-2026-12-11-CONTINUATION-3.md) · [önceki teslimatlar](VALIDATION-2026-12-11-CONTINUATION-2.md) · [ilk kayıt](VALIDATION-2026-12-11-CONTINUATION.md). 648 kaynak dosyalık ara aday manifest SHA256 5EB41815B734DF961CD8BC49C2B62CBCE5CCD293ED969E774BE53952CDD52B47; geniş Go exit1 (23 paket PASS, 2 FAIL, 4 test dosyasız; 1908 PASS/40 SKIP test olayları). Core 120s paket timeout, medya concat DTS/VFR/trim üç vaka açık. A03/A05/A31: tek 5M SQLite ve 4h sentetik PASS korunur; 4h son MP4 SHA256 yok, 650 bellek sorgu hatası, temsilî 1080p60 ve fiziksel kabul açık. A11: tek küçük gerçek AMF 90 kare/60 FPS ve native direct/HLS 240 kare/60 FPS PASS, renk/HDR/iç zamanlama/uzun VOD açık. A16/A27: **yeni izole kapak browser exit0, 12/12 desteklenen kontrol**, önceki FAIL korunur; video kare piksel kimliği ve gerçek provider thumbnail kabulü açık. A24: önceki loopback iki süreç PASS fiziksel iki-host değildir, tekrarlanmadı. A28: bağımsız yeni API/media kontratı 15/15 PASS, 62 path/76 operation/85 schema, SHA256 43C235E7FFF7D71B709347E9D7DE01FC27BBA8104605C47E205794640D50E98D, önce/sonra sabit; eski 69 rota ve farklı hash tarihsel. A23/A26/A29/A30/A32: CI/installer/SBOM ve yeni offline CLI alt kapsamları tam ürün kabulü değildir. Sonraki kaynak kopyası byte değişimi nedeniyle reddedildi, final QA yok. **0/32 full gates closed; HOLD.**

Her madde ilgili uçtan uca deneme ve tarihli kanıtla kapatılır. Yerel deneyler [test matrisinde](TEST-MATRIX.md) izlenir.

## Çekirdek ve güvenilirlik

| ID | Şart | Gerekli kanıt | Kabul |
| --- | --- | --- | --- |
| A01 | Kalıcı görev motoru ve çökme kurtarma | Süreç kesintisi ve yeniden başlatmada kalıcı görev ve doğrulanmış sonuç. | Açık |
| A02 | Çifte işlem ve duplicate upload koruması | Yinelenen olaylar ve kayıp son yanıtta tek dış işlem. | Açık |
| A03 | SQLite migration ve veri bütünlüğü | Desteklenen eski şemalardan yükseltme ve integrity_check. | Açık |
| A04 | Disk yönetimi ve güvenli temizlik | Dolu disk, aktif proje ve temizlik sırasında kesinti. | Açık |
| A05 | Ölçülmüş CPU/RAM performansı | Boşta ve uzun VOD yükünde süreç bazında CPU/RAM ölçümü. | Açık |

## Kick ve otomasyon

| ID | Şart | Gerekli kanıt | Kabul |
| --- | --- | --- | --- |
| A06 | Gerçek Kick bağlantısı ve yayın takibi | Yetkili kanal üzerinde gerçek başlangıç ve bitiş kaydı. | Açık |
| A07 | İzinli otomatik VOD keşfi ve indirme | İzinli kaynaktan bulunan VOD’un yayın kimliği ve indirilmiş dosyası. | Açık |
| A08 | Chat toplama ve coverage yönetimi | Gerçek teslimat ve boşluklarla saat aralığı sorgusu. | Açık |
| A09 | Kanal bazlı otomasyon profilleri | İki kanalın kalıcı ve birbirinden bağımsız ayarları. | Açık |
| A10 | Uçtan uca otomatik iş akışı | Yayın bitişinden gizli yüklemeye gerçek kimliklerle izlenebilir zincir. | Açık |

## Medya ve editörler

| ID | Şart | Gerekli kanıt | Kabul |
| --- | --- | --- | --- |
| A11 | Kalite ve FPS koruma | CFR/VFR, ses ve çıktı zamanlaması ile uzun VOD karşılaştırması. | Açık |
| A12 | Çok katmanlı video editörü | Örtüşen video ve diğer katmanlarla yeniden açılan proje ve çıktı. | Açık |
| A13 | Ses, geçiş ve keyframe sistemi | Önizleme ile dışa aktarımda ses, keyframe ve geçiş zamanlaması. | Açık |
| A14 | Proxy ve tahribatsız proje yönetimi | Proxy ile düzenleme ve kaynaktan dışa aktarmada orijinal SHA-256. | Açık |
| A15 | Gelişmiş chat ve senkronizasyon | Chat kayması, boşluklar, rozet/emote ve uzun VOD renderı. | Açık |
| A16 | Gelişmiş kapak ve şablon sistemi | Kaydedilip yeniden açılan şablondan hedefe uygun doğrulanmış kapak. | Açık |

## YouTube

| ID | Şart | Gerekli kanıt | Kabul |
| --- | --- | --- | --- |
| A17 | Gerçek OAuth ve hedef kanal doğrulaması | Yetkili OAuth ve beklenen gerçek kanal kimliği. | Açık |
| A18 | Private resumable upload | Kopma sonrası aynı oturumdan tamamlanan, gizliliği doğrulanan video. | Açık |
| A19 | Bağımsız thumbnail retry | Kapak hatasından sonra video yüklemesi tekrarlanmadan başarı. | Açık |
| A20 | Video ve playlist yönetimi | Yetkili kanalda geri okunan metadata ve playlist üyeliği. | Açık |

## Kurulum ve dağıtım

| ID | Şart | Gerekli kanıt | Kabul |
| --- | --- | --- | --- |
| A21 | Temiz Windows EXE kurulumu | Temiz Windows makinede standart kullanıcıyla kurulum. | Açık |
| A22 | Tray ve autostart yaşam döngüsü | Oturum açma, arayüz kapatma, tam çıkış ve yeniden başlatma. | Açık |
| A23 | Gerçek Linux sunucu testi | Native Linux ve systemd ile başlatma, durdurma ve kurtarma. | Açık |
| A24 | Hibrit ve makineler arası aktarım | İki ayrı makine, kesilen aktarım, doğru SHA-256 ve kayıt. | Açık |
| A25 | Yedekleme ve felaket kurtarma | Yeni dizine restore, medya doğrulaması ve duraklatılmış otomasyon. | Açık |
| A26 | Güvenli güncelleme ve rollback | İmzalı sürüme yükseltme ve hata sonrası veri kaybetmeden geri dönüş. | Açık |

## Nihai ürün kalitesi

| ID | Şart | Gerekli kanıt | Kabul |
| --- | --- | --- | --- |
| A27 | Türkçe ve İngilizce işlevsel UI | İki dilde gerçek kullanıcı akışları ve klavye erişimi. | Açık |
| A28 | Başka IDE için tasarım devir paketi | API, bileşenler, tema ve örnek verilerle bağımsız tasarım devri. | Açık |
| A29 | Kullanıcı ve geliştirici dokümantasyonu | TR/EN rehberlerle temiz kurulumdan ilk sonuca kullanıcı denemesi. | Açık |
| A30 | Bağımsız güvenlik denetimi | Bağımsız inceleme, kapatılan bulgular ve kapsam raporu. | Açık |
| A31 | Uzun süreli kararlılık ve E2E testleri | Uzun süreli çalıştırma ve A–G senaryolarının ayrı kanıtları. | Açık |
| A32 | İmzalı release paketi ve yayın onayı | İmza, SBOM, lisans, hash ve yayın izniyle aynı commit’ten paket. | Açık |

## 2026-12-10 — aday çalışma ağacı kanıt eşlemesi

`develop/v1`, HEAD `057479e` üzerine yerel değişiklikler; yeni commit, imzalı paket veya yayın yok. **Yerel** gerçek dosya/SQLite/işlem deneyi, **mock** yerel sağlayıcı fixture'ı, **önceki** bu adaydan eski kanıt, **eksik** kabulü gösterecek çalışma henüz yok. Aşağıdaki kayıt kabul sütununu kapatmaz. Komut, sonuç ve kayıt dizini [TEST-MATRIX.md](TEST-MATRIX.md) içinde.

| ID | Kanıt düzeyi ve tekrar üretilebilir kaynak | Açık kabul kapısı |
| --- | --- | --- |
| A01 | Yerel + mock: `internal/download` TestDurable*, `internal/jobs` TestP0Download*; gerçek alt süreç kesintisi, kalıcı önek, lease, yeniden açma. | Uzun VOD, güç kaybı, kurulu uygulama yeniden başlatma. |
| A02 | Yerel + mock: jobs/dependencies, lifecycle_fault, download_recovery; YouTube ambiguous checkpoint ve p0_reconciliation testleri; Kick pending lifecycle. | Gerçek sağlayıcı kayıp son yanıt kabulü. |
| A03 | Yerel: jobs migration/schedule/dependencies, backup/p0_schema5 ve foreign_keys testleri; önceki eski şemadan rollback kanıtı. | Aday paketle tüm desteklenen eski kurulumlardan veri bütünlüğü/rollback. |
| A04 | Yerel + mock: download CheckSpace fixture, assets inventory, jobs waiting_space/recovery; salt okunur envanter. | Gerçek disk dolumu, aktif proje ve temizlik kesintisi. |
| A05 | Önceki: dispatch benchmark ve PERFORMANCE.md. | Yeni adayın uzun VOD CPU/RAM ölçümü; regresyon bütçeleri. |
| A06 | Mock: internal/kick, Core kick_tracking ve subscription lifecycle. | Yetkili gerçek kanal başlangıç/bitiş ve webhook relay. |
| A07 | Mock: direct/HLS aktarım; Core imported workflow yerel dosya doğrulaması. | Belgelenmiş/izinli otomatik tamamlanmış VOD listeleme sözleşmesi bulunamadı. |
| A08 | Mock + yerel: imzalı webhook, chat store ve coverage testleri. | Gerçek teslimat boşlukları ve uzun zaman aralığı. |
| A09 | Yerel: Core TestP0ChannelProfiles*, jobs channel_queue; workflow-form profil revizyonu ve iki kanal izolasyonu; güncel browser smoke'da açıkça uygulanmış archive profili ve yerel kaynak doğrulama. | Uzun gerçek kanal zincirleriyle profil kabulü. |
| A10 | Mock: Core imported workflow, jobs bağımlılık/tekil workflow; Private yükleme payload'ı. | Gerçek yayın bitişi -> izinli keşif -> gerçek Private upload. |
| A11 | Yerel: güncel browser smoke gerçek 60 FPS export/overlay/kompozisyon ve Go kısa VFR remux; önceki Media-Quality-Smoke.ps1 paket hash; mock HLS kalite makbuzu. | Aday uzun CFR/VFR, ses ve senkron karşılaştırması. |
| A12 | Yerel: güncel browser smoke ardışık iki klip ve timeline-wide text, gerçek FFmpeg çıktısı. | Örtüşen çoklu video katmanı ve tekrar açılan proje ile tam kabul. |
| A13 | Eksik: temel kompozisyon/ses işlemleri tam ses-keyframe-geçiş sistemi değildir. | Önizleme ve çıktı zamanlama karşılaştırması. |
| A14 | Önceki: timeline proje kaydı ve orijinal SHA-256 korunumu. | Proxy üretme, düzenleme ve kaynaktan nihai çıktı. |
| A15 | Önceki/yerel: chat store, JSONL, render/template fixture. | Uzun VOD kayma, emote/rozet ve boşluk kabulü. |
| A16 | Yerel: cover-template testleri ve güncel browser smoke, gerçek video karesi ve logo ile 1280x720 PNG/JPG 2 MiB altı. | Gerçek hedefe uygun kapak kabulü. |
| A17 | Mock: oauth/p0_refresh, youtube ownership, Core account lifecycle/reauth. | Açık onayla gerçek OAuth ve tam hedef kanal. |
| A18 | Mock: youtube upload, exact-channel checkpoint, premature/final response ve retry testleri. | Gerçek Private resumable upload ve ağ kopması. |
| A19 | Mock: Core youtube_reliability ve tamamlanmış video checkpoint. | Gerçek bağımsız thumbnail retry, video tekrar yüklenmeden. |
| A20 | Mock: youtube p0_reconciliation, Core read-only reconcile, CAS. | Gerçek metadata ve playlist geri okuması. |
| A21 | Önceki: VALIDATION-0.3.2.md yerel paket. | Temiz Windows standart kullanıcı EXE kurulumu. |
| A22 | Önceki: tray yaşam döngüsü ve paket smoke kaydı. | Temiz oturum/autostart/tam çıkış kabulü. |
| A23 | Önceki: Linux kaynak/servis tanımları. | Native Linux systemd ve kesinti kurtarma. |
| A24 | Önceki: Remote-Hybrid-Smoke.go, yerel ayrı süreçler; sınırlı protokol. | İki ayrı makinede gerçek büyük medya transferi; tam artefakt entegrasyonu. |
| A25 | Yerel: backup ve foreign_keys testleri, şema 5 duraklatılmış restore; önceki gerçek ZIP. | Aday kurulu uygulamadan uzun medya restore, felaket senaryosu. |
| A26 | Önceki: paket araçlarının doğrulama testleri. | İmzalı aday ve başarısız güncellemeden gerçek rollback. |
| A27 | Yerel: Svelte check 0/0, Node 50/50 ve güncel tarayıcı smoke 16/16, TR/EN ve sıfır runtime exception. | Yeni kullanıcı akışlarının iki dilde ve klavyeyle tam kabulü. |
| A28 | Yerel: OpenAPI, HANDOFF, web bileşenleri ve tema. | Başka IDE'de bağımsız tasarım devir denemesi. |
| A29 | Yerel: SETUP, KICK-API, RECOVERY, YOUTUBE-SETUP, test kaydı. | Yeni kullanıcıyla TR/EN temiz kurulumdan ilk sonuç. |
| A30 | Yerel: vet, güvenli sınır/kimlik ve redaksiyon testleri. | Bağımsız güvenlik denetimi ve kapatılmış bulgular. |
| A31 | Yerel + mock: süreç kesintisi, retry, eşzamanlılık ve import workflow fixture. | Uzun süreli gerçek A–G uçtan uca kabul, donanım ölçümü. |
| A32 | Önceki: paketleme testleri ve yerel sürüm raporları. | Aynı sabit commit'ten imza, SBOM, lisans, hash ve yayın izni. |

## 2026-12-10 — P0 güvenilirlik / P1 ikinci aday

Yeni kanıt: [ayrıntılı test ve dosya raporu](VALIDATION-2026-12-10-P0-P1.md). 11 etkilenen Go paketi / 585 pass (233 üst düzey), 64 web, 17 yerel browser ve 6 paket aracı kontrolü başarılı. **Yerel**, **mock**, **önceki** ve **eksik** ayrı değerlendirmedir; kabul şartlarının tamamı hâlâ açık.

| ID | Güncel kanıt düzeyi | Kalan kabul şartı |
| --- | --- | --- |
| A01 | Yerel + mock: fenced commit sonrası cleanup, restart sweep, partial unlink ve yeniden açma; önceki gerçek alt süreç kesinti deneyi. | Kurulu uygulama ve uzun VOD, güç kaybı. |
| A02 | Yerel + mock: iki store, farklı key/aynı URL, içerik+kanal guard, yeniden oluşturulan hesap, kayıp upload yanıtı. | Gerçek sağlayıcı etkisi; eski duplicate ve kaynak alias uzlaştırması. |
| A03 | Yerel: jobs schema 5, chat v0->1, tam backup ve integrity/restore, yeni data_id. | Kurulu eski sürümlerden güncelleme/rollback. |
| A04 | Yerel + mock: exact receipt cleanup, disk reserve, 2 dakikalık fixture ve staging iptal. | Fiziksel disk dolumu, çok büyük receipt ve aktif proje/proxy GC. |
| A05 | Yerel: 120 s proxy 38.78 MiB child peak, 17.914 s; eco/balanced/performance 4 s encode. | Boşta ve saatlerce 1080p+ VOD toplam süreç ölçümü. |
| A06 | Mock: signed exact lifecycle, drift freshness, webhook/poll fencing. | Yetkili canlı kanal ve relay. |
| A07 | Mock + yerel: Range/HLS ve yetkili kaynak/asset, exact lifecycle association. | İzinli otomatik VOD keşfi sözleşmesi yok; gerçek medya kabulü. |
| A08 | Mock + yerel: signed dedup, chat coverage ve gerçek JSONL browser import. | Gerçek olay kaybı/coverage. |
| A09 | Yerel: kalıcı kanal profili, iki kanal bağımsız kuyruk; gerçek Core browser archive policy. | Uzun gerçek kanal zinciri. |
| A10 | Mock + yerel: TestP0WorkflowSignedEndDurablePublicationAndPrivateUpload, seeded ready receipt, gerçek doğrulama ve mock tek Private upload. | Gerçek keşif/transfer/YouTube zinciri; birleşik ağ transferi testi. |
| A11 | Yerel: 60 FPS ve VFR frame/PTS, kısa remux/export, gerçek 120 s proxy. | Saatlerce CFR/VFR, ses senkronu, 1080p+. |
| A12 | Yerel: mevcut ardışık clip/text kompozisyonu ve taslak recovery helper. | Örtüşen çoklu video katmanı; composition recovery browser. |
| A13 | Eksik: temel ses/fade ve split var; tam keyframe/geçiş sistemi yok. | Preview/export zamanlama eşitliği. |
| A14 | Yerel: 360/540 proxy, orijinal hash, browser proxy ile orijinalden export; stale draft reload/save-copy. | Uzun aralık proxy UX, tam GC ve çapraz oturum kabulü. |
| A15 | Yerel: gerçek chat overlay, explicit time alignment, JSONL. | Emote/rozet, uzun VOD kayması ve coverage. |
| A16 | Yerel: gerçek video frame/logo 1280x720 PNG/JPG, 2 MiB sınırı, şablon. | Gerçek hedef ve tasarım kabulü. |
| A17 | Mock: OAuth refresh, exact channel ve sahiplik. | Gerçek yetkili OAuth. |
| A18 | Mock: aynı resumable session ve kayıp final response; Private. | Gerçek kesinti/yükleme. |
| A19 | Mock: 24 yeni thumbnail recovery alt senaryosu, 503 sonrası aynı video. | Gerçek kapak retry; bağımsız belirsiz etkide review. |
| A20 | Mock: metadata/playlist read-only reconcile, kesin kanal. | Gerçek geri okuma ve yetkili değişiklik. |
| A21 | Yerel: Core build ve paket araçları; yeni izole aday derlemesi için test raporu. | Temiz Windows standart kullanıcı kurulumu. |
| A22 | Önceki: tray/launcher testleri ve paket smoke. | Temiz oturum/autostart/tam çıkış. |
| A23 | Yerel kaynak: Linux race CI adımı; çapraz build durumu test raporunda. | Native Linux systemd ve kurtarma. |
| A24 | Önceki: yerel ayrı süreçler ve hibrit protokol. | İki gerçek makine, parçalı büyük medya aktarımı. |
| A25 | Yerel: chat kanıtını koruyan yedek/restore; yeni data_id, replay koruması. | Uzun medya ve kurulu uygulamada felaket deneyi. |
| A26 | Önceki + yerel: paket doğrulama ve schema migration. | İmzalı güncelleme ve gerçek rollback. |
| A27 | Yerel: 64/64 test, 0/0 Svelte, 17/17 browser; TR/EN. | Klavye/tüm akışlar ve composition recovery kabulü. |
| A28 | Yerel: güncellenen OpenAPI, UI ve devir belgeleri. | Bağımsız IDE tasarım devri. |
| A29 | Yerel: yeni kanıt/kurtarma talimatları ve önceki OAuth setup. | Temiz kullanıcı rehber denemesi. |
| A30 | Yerel: vet, sınır/fence/dedup testleri; race gcc yokluğu. | Race CI sonucu ve bağımsız güvenlik denetimi. |
| A31 | Yerel + mock: restart/cleanup/Private zincir ve 120 s kaynak ölçümü. | Uzun süreli gerçek A-G denemeleri. |
| A32 | Yerel: paket testleri ve izole geliştirme adayı; eski paketler korunuyor. | Sabit commit, imza, lisans, SBOM ve yayın onayı. |

## 2026-12-10 — P1 multitrack adayının güncel kabul eşlemesi

HEAD `057479e` üzerine kaydedilmemiş değişiklikler. [Tekrar üretilebilir kanıt](VALIDATION-2026-12-10-P1-MULTITRACK.md) ve [ürün/API sözleşmesi](MULTITRACK.md). **Yerel** gerçek dosya, Core, tarayıcı, FFmpeg ve SQLite demektir; **mock** sağlayıcı fixture'ı; **önceki** yeniden çalıştırılmamış eski aday kanıtıdır. Aşağıdaki yerel alt kapsamlar doğrulandı, fakat 32 ürün kapısının tamamı açık kalır. Gerçek hesap, kurulum, dağıtım ve yayın yapılmadı.

| ID | Güncel kanıt ve türü | Açık kalan kabul |
| --- | --- | --- |
| A01 | Yerel: render lease-fenced kayıt, SQLite yeniden açma; download/jobs hedefli regresyonu. | Fiziksel güç kaybı ve kurulu sürümde uzun iş. |
| A02 | Yerel + mock: immutable iş kimliği, proxy producer reuse, mevcut Core dış etki/dedup testleri. | Gerçek sağlayıcı son yanıt kaybı ve alias uzlaştırması. |
| A03 | Yerel: eski şemalar regression; V2 ayrı belge türü, eski V1 belgeleri korunur. | Kurulu uygulamada yükseltme/rollback. |
| A04 | Yerel: proxy 4 GiB mantıksal kota ve referans koruyan salt okunur önizleme; stale/cancel/hash fence. | Gerçek disk dolumu ve kesintili güvenli silme işlemi. |
| A05 | Yerel: TestMultitrackResourceSmoke 120 s, 3600 kare, 29.556 s duvar süresi, FFmpeg child peak 48.61 MiB. | Boşta toplam süreç ve çok saatlik 1080p+ ölçümü. |
| A06 | Mock: önceki Kick lifecycle ve mevcut Core fixture regresyonu. | Yetkili canlı başlangıç/bitiş ve relay. |
| A07 | Mock + yerel: HTTPS/HLS doğrulama, yetkili yerel browser workflow. | Belgelenmiş izinli otomatik tamamlanmış VOD keşfi yok. |
| A08 | Yerel + mock: JSONL import/export, exact literal filtre, snapshot ve observation coverage; Core fixture. | Gerçek webhook teslimatı ve kayıp aralıklar. |
| A09 | Yerel: persisted exact HLS quality, revision fence, eski politika ve İstanbul title; UI testleri. | Gerçek bağımsız kanal zincirleri ve fiziksel klasör routing. |
| A10 | Mock + yerel: önceki private zincir fixture, bu aday Core regresyonu ve yerel workflow browser. | Gerçek izinli VOD keşfi/transfer/Private upload. |
| A11 | Yerel: V2 CFR frame/PTS ve A/V timing, V1 60 FPS/remux/VFR regresyonu, 120 s render. | Saatlerce medya, GPU, geniş codec/HDR kabulü. |
| A12 | Yerel: video/audio/image/text overlap motoru; browser V2 track drag, klip drag, save ve gerçek render. | Çok saatlik timeline, cross-track drag ve kapsamlı kullanıcılı kabul. |
| A13 | Yerel: linear x/y/rotation/opacity/gain, statik scale, fades ve audio overlap, gerçek decoded-frame preview/export eşitliği. | Animated scale, animated split ve daha geniş geçiş motoru. |
| A14 | Yerel: exact producer reuse, SHA-256, bounded range, revision/autosave/recovery fixture, orijinal kaynak korunur. | Çok saatlik parçalı proxy tam kapsama, gerçek GC, uzun recovery. |
| A15 | Yerel: filtre, UTC zaman eşleme, mapped ASS, rozet/emote metinleri ve gerçek burn-in. | Grafik emote/rozet, uzun VOD ve gerçek archive coverage. |
| A16 | Yerel: V1/V2 şablon uyumluluğu, katman order/opacity/rotation, gerçek 1280x720 PNG/JPG <=2 MiB. | Gerçek tasarım/kullanıcı kabulü ve şablon portabilitesi. |
| A17 | Mock: önceki OAuth refresh/exact channel; Core regresyonu, browser hesap yokken gate. | Gerçek yetkili OAuth. |
| A18 | Mock: önceki resumable exact session/Private ve bu aday Core regresyonu. | Gerçek upload/kopma ve doğrulanmış gizlilik. |
| A19 | Mock: önceki thumbnail-only retry; Core regresyonu. | Gerçek kapak retry ve belirsiz etki kabulü. |
| A20 | Mock: önceki metadata/playlist reconciliation; Core regresyonu. | Gerçek owned video/playlist geri okuma. |
| A21 | Yerel: paket build/doğrulama kanıtı; mevcut Studio/tray/Core kaynakları. | Temiz standart kullanıcı kurulumu/upgrade/uninstall. |
| A22 | Önceki: tray ve launcher; bu aday paketlenmiş Core lifecycle. | Gerçek login/autostart/WebView/tray tam kabulü. |
| A23 | Yerel: izole Linux cross-build, manifest ve hash; Linux CI gerçek FFmpeg adımı. | Native Linux/systemd runtime ve CI çalışması. |
| A24 | Önceki: ayrı yerel süreçler, bounded opt-in artifact protocol. | Ürün içinde etkin gerçek büyük transfer ve iki makine; bu turda etkinleştirilmedi. |
| A25 | Yerel: TestMultitrackProjectPortableRestore, proje revision/medya doğrulama, review-only işler, duraklatılmış restore. | Çok saatlik medya ve kurulu uygulamada felaket senaryosu. |
| A26 | Önceki + yerel: migration/backup ve paket doğrulama; imzalı aktivasyon yok. | İmzalı update ve gerçek rollback. |
| A27 | Yerel: 80 web testi, 0/0 Svelte, 21 browser senaryosu (drag/drop dahil), TR/EN. | Tam erişilebilirlik ve kullanıcı kabulü. |
| A28 | Yerel: V2 API, MULTITRACK.md örnek belge, tema/bileşenler ve test fixture. | Başka IDE'de bağımsız tasarım kabulü. |
| A29 | Yerel: güncel setup ve V2 kullanıcı/API rehberi. | Temiz kurulumdan ilk sonuca bağımsız kullanıcı testi. |
| A30 | Yerel: go vet, lease/hash/identity/fail-closed regression; race gcc eksik. | Race CI sonucu ve bağımsız güvenlik denetimi. |
| A31 | Yerel + mock: Go hedefli 532 pass, gerçek browser 21, 120 s overlap, kaynak özeti aynı. | Çok saatli gerçek A-G zincirleri ve soak. |
| A32 | Yerel: izole unsigned 0.3.2 development adayları ve paket kontrolü. | Sabit commit, lisans/notice, SBOM, imza ve açık yayın onayı. |

## 10/11 Aralık 2026 — P1 scale adayının kanıt eşlemesi

HEAD `057479e` + commit edilmemiş çalışma ağacı. [Yeniden üretilebilir komut, ölçüm, dosya manifesti ve paket kanıtı](VALIDATION-2026-12-10-P1-SCALE.md). Yerel = gerçek yerel süreç/dosya/SQLite/tarayıcı/FFmpeg/TLS fixture; mock = gerçek provider olmadan fixture; önceki = önceki adayın kanıtı. 32/32 kayıt güncellendi, **0/32 tam ürün kabulü kapatıldı**. Hiçbir gerçek sağlayıcı/donanım/kurulum onayı varsayılmadı.

| ID | Güncel kanıt düzeyi | Açık kabul kapısı |
| --- | --- | --- |
| A01 | Yerel: jobs/download/core restart, lease ve durable proxy receipt regresyonu. | Kurulu uygulama, güç kaybı ve uzun iş restart. |
| A02 | Yerel + mock: Core/jobs idempotency; yeni proxy producer ve artifact ACK replay; önceki provider guard. | Gerçek provider son yanıt kaybı ve alias. |
| A03 | Yerel: jobs/backup migration ve rollback regresyonu, bağımsız V2/V3 belge; restore. | Desteklenen kurulu sürümlerde migration ve rollback. |
| A04 | Yerel: offline exact proxy GC, DB rollback, referans/lease/root/kimlik kontrolleri. | Gerçek dolu disk, elektrik kesintisi ve uzun dosya kabulü. |
| A05 | Yerel: 620 s kaynak/30 s aralık; 30.53 MiB FFmpeg child, 1.709 s, 6,539,298 B sampled disk. | 1080p+ çok saatlik ve tüm süreç CPU/RAM. |
| A06 | Mock + önceki: signed lifecycle, mevcut Core regresyonu. | Yetkili canlı kanal/relay. |
| A07 | Mock + yerel: mevcut HTTPS/HLS ve yerel media workflow, tarayıcı gate. | Belgelenmiş izinli tamamlanmış VOD otomatik keşfi yok. |
| A08 | Yerel + mock: chat snapshot, provenance/gap, JSONL gerçek browser ve signed fixture. | Gerçek webhook teslimatı/kayıp aralığı. |
| A09 | Yerel: bağımsız revizyonlu profil editörü, tracking/chat ayrımı ve Istanbul template. | Gerçek kanal zincirleri ve fiziksel klasör routing. |
| A10 | Mock + yerel: önceki Private zincir ve bu aday Core/authorized local browser regresyonu. | Gerçek izinli keşif, transfer ve Private upload. |
| A11 | Yerel: H264 60, HEVC/AV1 30 packet/PTS ve CPU proxy; V3 timestamp audit, kalite paneli. | Saatlerce CFR/VFR/HDR, GPU ve A/V kabulü. |
| A12 | Yerel: bağımsız 2h V3 kayıt/viewport/aralık gerçek browser, bounded graph, V2 korunumu. | Çok saatlik tam final assembly ve kullanıcı kabulü. |
| A13 | Yerel: range phase, scale, trim/split ve cross-track helper; decoded frame/audio comparison. | Tüm geçiş tipleri, çok saatlik sınır ve tüm UI işlemleri. |
| A14 | Yerel: 60s plan, 61s fixture coverage, SHA reuse, browser playback, offline GC. | Sürekli çok parçalı playback, encoder checkpoint, uzun VOD. |
| A15 | Yerel: snapshot carry, 10ms/frame grid, gerçek ASS ve filtre; eksik coverage açık. | Grafik emote/rozet ve gerçek uzun arşiv. |
| A16 | Yerel: 1280x720 video frame/logo ve V2 katmanlı PNG/JPG gerçek browser <=2 MiB. | Gerçek tasarım/portabilite kabulü. |
| A17 | Mock + önceki: OAuth/channel fixture ve no-account browser gate. | Gerçek yetkili OAuth/kanal. |
| A18 | Mock + önceki: resumable/private/checkpoint ve Core regression. | Gerçek upload, kesinti ve gizlilik. |
| A19 | Mock + önceki: thumbnail-only retry/review, Core regression. | Gerçek thumbnail retry. |
| A20 | Mock + önceki: read-only metadata/playlist CAS, Core regression. | Gerçek geri okuma/yetkili mutasyon. |
| A21 | Yerel: unsigned Windows EXE/ZIP, SBOM/hash, tray tool readiness. | Temiz standart kullanıcı install/upgrade/uninstall. |
| A22 | Yerel: tray/instance testleri, paket Core restart; setup-only launch contract. | Gerçek login, autostart, WebView, tam çıkış. |
| A23 | Yerel: Linux amd64 çapraz build, SBOM/hash, CI systemd verify adımı. | Native Linux/systemd ve çalıştırılmış CI. |
| A24 | Yerel TLS: 9,437,307 B ACK kaybı, reopen/resume/verify/seal/publish. | Üründe yetkili listener/dispatcher/asset kayıt, iki gerçek makine. |
| A25 | Yerel: V2/V3 12h belge/revision restore, duraklatılmış review-only jobs, backup suite. | Çok saatlik gerçek medya ve kurulu sürüm felaket kurtarma. |
| A26 | Yerel + önceki: manifest/SBOM/checksum ve migration/restore; no activation. | İmzalı gerçek update/rollback. |
| A27 | Yerel: 90 web, 0/0 Svelte, 23 browser, TR/EN, sıfır runtime exception. | Tam klavye/erişilebilirlik ve kullanıcı kabulü. |
| A28 | Yerel: 47 API yolu, 35 şema, V3 bileşenler, örnek/test ve tema korunumu. | Başka IDE bağımsız tasarım devri kabulü. |
| A29 | Yerel: TR/EN uzun timeline/GC, desktop, workflow, resumable receiver rehberi. | Temiz kurulumdan ilk iş bağımsız deneme. |
| A30 | Yerel: 13 test paketi, vet, identity/lease/GC/TLS fail-closed; race gcc eksik. | Race CI, bağımsız güvenlik denetimi. |
| A31 | Yerel + mock: 663 Go olay, 23 browser, 620s fixture ve restore/transfer/restart. | Gerçek A–G ve çok saatli soak. |
| A32 | Yerel: unsigned 0.3.2 paket, schema2 SBOM/hash ve 12 paket testi. | Sabit commit, tamamlanmış lisans/notice, imza ve yayın onayı. |

## 2026-12-11 — P1 full adayının güncel kanıt eşlemesi

HEAD `057479e` üzerine commit edilmemiş çalışma ağacı. Önceki 362 kaynak hash'i başlangıçta eşleşti. [Komutlar, ölçümler ve dosya kanıtı](VALIDATION-2026-12-11-P1-FULL.md). Yerel sentetik gerçek FFmpeg/SQLite/TLS/tarayıcı; mock sağlayıcı fixture; önceki tekrar çalıştırılmamış kanıt ayrı tutulur. **32/32 kayıt güncellendi; 0/32 tam ürün kabulü kapatıldı.**

| ID | Kanıt düzeyi | Açık kalan kabul |
| --- | --- | --- |
| A01 | Yerel: TestFullRenderCrashResume gerçek alt süreç öldürme, 1/2 bölüm yeniden kullanım ve final proof uzlaştırma. | Fiziksel güç kaybı ve kurulu sürümde çok saatlik iş. |
| A02 | Yerel + mock: revision idempotency, lease/fence, tam çıktı CAS, remote kayıp ACK, mevcut Core regresyonu. | Gerçek sağlayıcı son yanıt kaybı. |
| A03 | Yerel: jobs/backup regresyonu; checkpoint şema artışı olmadan fenced setting; redacted restore. | Kurulu eski sürümden migration/rollback. |
| A04 | Yerel: receipt sonrası cleanup, hash bozulma reddi, proxy GC ve remote reserve testleri. | Fiziksel ENOSPC, elektrik kesintisi ve büyük staging kabulü. |
| A05 | Yerel: önceki 120 s 160x90/30; yeni tek çalıştırımlı 4h 64x64/60: 160 bölüm, 864k kare, 691.2M ses örneği, 11m18s; sampled scratch 115,982,946B, test-child tree WS 185.73MiB; bağımsız Go/test/child CPU alt sınırı 1,102.734s (1.62 core ortalama), tree WS 213,729,280B. | Boşta Core/tray, representative 1080p+ çok saatlik, tam süreç I/O/VRAM ve process sampler eksikleri. |
| A06 | Mock + önceki: Core signed lifecycle regresyonu, Kick sözleşmesi korunuyor. | Gerçek yetkili kanal/relay. |
| A07 | Mock + yerel: mevcut HTTPS/HLS Core iş akışı, izin formu; gerçek TLS aktarımda kaynak fetch fixture. | İzinli tamamlanmış VOD otomatik keşfi ve gerçek indirme. |
| A08 | Yerel + mock: chat JSONL/coverage, dondurulmuş arşiv fingerprint, signed fixture. | Canlı teslimat/gerçek arşiv boşlukları. |
| A09 | Yerel + önceki: profil revizyonu, İstanbul title, kaynak ve ayrı chat gate regresyonu. | Fiziksel kanal klasörü ve gerçek iki kanal zinciri. |
| A10 | Mock + yerel: Core workflow regresyonu ve gerçek yerel kaynak browser; Private gate. | Gerçek yayın -> izinli keşif -> Private upload. |
| A11 | Yerel: 30/60 CFR birleştirme, decoded frame/sample, 600.1 s motor; önceki VFR/codec; yeni 4h 64x64/60 PASS: 864,000 decoded frames, 691,200,000 audio samples, 160 sections, 48,755,680B section aggregate, 66,909,000B final, source SHA256 `0619be818e9474f77e02bfebce08d4d24036a3a848003c2b2636a16372189058` unchanged; H26460/HEVC30/AV1 30 remux packet hashes and CPU proxy pass; VFR/CFR PTS test pass. | 4h final MP4 SHA256 not captured before temp cleanup; 1080p/60 multi-hour, GPU runtime, broad VFR/HDR and direct/HLS long A/V remain open. No 4h rerun. |
| A12 | Yerel: bütün kaydedilmiş V3 revizyonundan gerçek browser MP4, iki saatlik belge/aralık ve V2 korunumu. | Çok saatlik gerçek medya tam çıktı ve kullanıcı kabulü. |
| A13 | Yerel: 30/60 sınır piksel/ses, temsil edilebilir fade split/trim, scale/keyframe. | Tüm geçiş tipleri ve uzun kapsamlı kullanıcı akışı. |
| A14 | Yerel: 181 s bitişik proxy gerçek browser, boşlukta durma, exact source/identity, GC regresyonu. | Gapless A/V ve kesilmiş encoder bölüm kurtarma; uzun VOD. |
| A15 | Yerel: frozen chat snapshot/ASS üç bölüm, değişmiş arşiv reddi, filter/JSONL. | Grafik emote/rozet ve gerçek çok saatli archive coverage. |
| A16 | Yerel: video-frame/logo ve katmanlı PNG/JPG gerçek browser <=2 MiB regresyonu. | Gerçek tasarım ve portabilite kabulü. |
| A17 | Mock + önceki: exact OAuth/channel, mevcut Core ve no-account gate. | Gerçek yetkili OAuth. |
| A18 | Mock + önceki: Private resumable/checkpoint ve Core regression. | Gerçek upload/kopma/visibility. |
| A19 | Mock + önceki: thumbnail-only retry/review ve Core regression. | Gerçek kapak retry. |
| A20 | Mock + önceki: metadata/playlist reconciliation ve Core regression. | Gerçek owned video/playlist geri okuma. |
| A21 | Yerel: paket adayları ve paket testleri; gerçek kurulum yapılmadı. | Temiz Windows kullanıcı install/upgrade/uninstall. |
| A22 | Önceki: tray setup-only ve lifecycle; yeni Core browser restart fixture. | Gerçek autostart/login/WebView ve tray yaşam döngüsü. |
| A23 | Yerel: çapraz derleme; native runtime değildir. | Native Linux/systemd ve çalıştırılmış CI. |
| A24 | Yerel TLS + mock fetch: opt-in Core agent/coordinator kayıp ACK, aynı fence resume, sealed yayın/katalog/hash. | İki gerçek host, uzun transfer, lease/process restart ve retention. |
| A25 | Yerel: tam render operasyonel checkpoint redaksiyonu, restore review-only, mevcut backup suite. | Kurulu sürüm ve çok saatlik felaket kurtarma. |
| A26 | Yerel + önceki: migration/restore ve paket bütünlüğü. | İmzalı upgrade/rollback gerçek kurulumu. |
| A27 | Yerel: 103 web testi, Svelte 0/0, 24 ana browser PASS ve ayrı proxy browser. | Remote panel gerçek iki-host UI, klavye/erişilebilirlik ve kullanıcı kabulü. |
| A28 | Yerel: OpenAPI 50 yol/37 şema JSON/ref kontrolü, V3/remote UI ve mevcut devir paketi. | Bağımsız IDE tasarım devri kabulü. |
| A29 | Yerel: TR/EN tam render, proxy ve TLS sözleşmesi; mevcut setup rehberi. | Temiz kullanıcı kurulumu ve ilk sonuç. |
| A30 | Yerel: vet, tam render SHA/fence, GC ve TLS denial testleri. | Race ve bağımsız güvenlik denetimi. |
| A31 | Yerel + mock: 513 Go test/alt test kaydı, 244 üst düzey, 24 browser, 600.1 s motor, 61 s crash fixture. | Gerçek çok saatli A-G ve soak. |
| A32 | Yerel: 12/12 bundle/SBOM testi; imzasız aday, ayrıntılı paket kanıtı ayrı. | Sabit commit, lisans/notice, imza, açık release onayı. |
