# Bilinen sınırlamalar

**11 Aralık 2026 P1 full:** V3 tam proje işi ve bölüm checkpoint/final proof uzlaştırması mevcut; 600.1 s küçük sentetik tam motor testi, 61 s gerçek alt süreç kesintisi ve kısa gerçek tarayıcı tam çıktı doğrulandı. 2/4/8/12 saatlik gerçek 1080p/60 VOD, GPU ve geniş VFR/HDR kabulü yok. Encoder içi kareden devam yok; yalnız doğrulanmış tamamlanmış bölüm yeniden kullanılır. Proxy bitişik hazır aralıkları açık tercih ile oynatır ancak gapless A/V garantisi yok. Grafik emote/rozet ve fiziksel kanal klasörü eksik. Hibrit aktarım açık TLS opt-in ile ürün yolunda; yalnız aynı canlı fence altında devam ve ayrı mühürlü yayınlama, lease süresi dolması/process restart ve gerçek iki makine kabulü açık. Native Linux, temiz kurulum, elektrik kesintisi/dolu disk, bağımsız denetim ve imzalı yayın kabul edilmedi. [Güncel kanıt](VALIDATION-2026-12-11-P1-FULL.md). Aşağıdaki aday notları tarihsel kayıttır.

**Güncel P1 scale (10/11 Aralık 2026):** [V3 ve offline proxy bakım sözleşmesi](LONG-TIMELINE.md). 12 saat proje modeli; 30 s preview/600 s export aralıkları, aktif grafik bütçesi. Animasyonlu ölçek ve temsil edilebilir split/trim ile aynı tür cross-track taşıma var; tüm çok saatlik final assembly, kesintili encoder checkpoint, sürekli proxy playback ve tam VFR aralık uyumu yok. 60 s proxy aralıkları yeniden kullanılabilir; yalnız Core kapalı, kesin referans ve SHA kanıtıyla açık tekil GC yapılabilir. Grafik rozet/emote ve fiziksel kanal klasörü yok. Ayrı TLS resumable receiver ürün içinde etkin değil. SBOM ve setup-only yerel adayda var; native/kurulum/yayın açık. Aşağıdaki eski V2 notları V2 için tarihsel sınırları gösterir.

10 Aralık 2026 P1 multitrack: V2 overlap/fade/linear keyframe ve gerçek render önizleme mevcut; timeline 10 dk/1 GiB, preview 30 s/64 MiB, 8 track/12 layer. Scale statik, animated/faded split ve cross-track drag yok; scrub geometrik yaklaşık gösterimdir. Proxy 4 GiB mantıksal kota ve read-only temizlik önizlemesi, gerçek silme yok. Chat rozet/emote metinsel; canlı arşiv coverage bilinmez. Fiziksel profil klasörü, gerçek çok saatlik VOD ve native/hibrit kabulü açık. [V2 sözleşmesi](MULTITRACK.md).

Güncel aday (2026-12-10): 360p/540p proxy en çok 10 dakika/256 MiB ve SDR, rotasyonsuz kaynakla sınırlıdır; master değildir. Büyük/yavaş checkpoint'ler bounded sweep sırasında ertelenir. Kalıcı taslak kurtarma yalnız kaydedilmiş geçerli proje ve aynı data_id/origin için, açık kullanıcı seçimiyle çalışır. Eski duplicate kayıtlar ve sansürlü restore sonrası dış etkiler ayrıca uzlaştırılır. [Ayrıntılı yerel kanıt ve sınırlar](VALIDATION-2026-12-10-P0-P1.md).

| Alan | Kullanılabilen yol | Açık kabul işi |
| --- | --- | --- |
| Kick | Yetkili kanal sorgusu, imzalı olay doğrulama, açık onaylı abonelik yönetimi/uzlaştırma ve mevcut yerel medya iş akışı | İzinli tamamlanmış VOD keşfi, geçmiş chat kaynağı, gerçek abonelik ve teslimat kabulü. [API kaydı](KICK-API.md) |
| YouTube | OAuth ve kalıcı oturumdan devam, varsayılan gizli yükleme | Yetkilendirilmiş gerçek kanalda gizlilik ve video kimliği doğrulaması |
| Medya | FFmpeg kısa CFR/VFR ve temel V1 kompozisyon; sınırlı V2 örtüşen katmanlar, hareket ve proxy reuse | Çok saatlik VOD, animated scale, tam proxy kapsamı ve güvenli GC |
| Hibrit | TLS üzerinden görev ve sonuç bilgisi | İki makine arasında kesilip devam eden gerçek medya aktarımı |
| Kurtarma | Aynı işin kalıcı doğrulanmış indirme checkpoint'i, açık onayla devam; tam/katalog yedeği ve duraklatılmış restore | Gerçek ENOSPC/güç kesintisi, uzun VOD, Linux çalışma zamanı, şifreli/zamanlanmış yedek ve kurulu sürüm kurtarma |
| Dağıtım | Yerel geliştirme paketleri | Temiz Windows yükseltmesi, native Linux servisi, lisans seçimi, imza ve yayın onayı |

Her satırın ayrıntılı uygulama sınırları [yetenek matrisinde](CAPABILITIES.md) yer alır.
