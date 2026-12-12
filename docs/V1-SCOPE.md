# V1 gereksinimleri

11 Aralık 2026 yürütme notu: 24 aşama, 93 iş ve 32 bağımsız kabul kapısının kapsamı korunur. [Güncel izole aday, PASS/FAIL/SKIP ve sahiplik](VALIDATION-2026-12-11-CONTINUATION-3.md) · [önceki teslimatlar](VALIDATION-2026-12-11-CONTINUATION-2.md) · [uzlaştırma](VALIDATION-2026-12-11-CONTINUATION.md). Küçük gerçek AMF/direct-HLS, yeni 12/12 desteklenen cover browser kontrolleri ve yerel/mock kanıtlar tam ürün kabulü değildir. Ara aday geniş Go koşusu exit1; ikinci kaynak kopyası byte değişimi nedeniyle reddedildi. 32 kapı açık. 5M, 2h, 4h ve iki-process remote tek çalıştırım kanıtları yeniden üretilmeyecek. Gerçek hesap/sağlayıcı, yükleme, fiziksel kurulum, imzalama ve GitHub yayını ayrı açık kullanıcı onayı olmadan yapılmaz. Bu not hiçbir gereksinimi düşürmez.

Kullanıcının V1 planındaki 0–23. aşamalar. Buradaki başlangıç sürümü ve doğrulama ifadeleri planın yazıldığı tarihe aittir. Güncel durum ROADMAP.md ve TEST-MATRIX.md içinde tutulur.

# **3. Aşama 0 — Mevcut geliştirmelerin korunması ve projenin düzenlenmesi**

**Öncelik: P0 — Kritik**

Yeni özellik geliştirmeye devam etmeden önce mevcut çalışmalar güvence altına alınmalı.

### **3.1. Kaynak kod yönetimi**

- Git çalışma ağacındaki tüm yeni Go dosyalarını sınıflandır.
- Eski Python ve Tauri uygulamasının bilinçli olarak kaldırıldığını doğrula.
- Yanlışlıkla silinmiş gerekli dosya olup olmadığını kontrol et.
- `.legacy-local/` dizinine dokunulmadığını doğrula.
- Eski sürümlerin Git geçmişinde korunmasını sağla.
- Derleme dosyalarını kaynak koddan ayır.
- `.cache`, `.tools`, `dist`, loglar ve yerel verilerin Git'e girmesini engelle.
- SQLite veritabanlarının, OAuth dosyalarının ve erişim anahtarlarının Git'e girmesini engelle.
- Geliştirme ve sürüm adayları için anlaşılır Git dal stratejisi oluştur.
- Kod incelemesine uygun küçük ve mantıksal commit grupları hazırla.
- Mevcut 0.3.0 paketlerini değiştirmeden sakla.
- Değişiklikler sonrası yeni paketleri farklı sürüm altında üret.

Commit, push ve yayınlama işlemleri mevcut yetki sınırları içerisinde yapılmalı. Hazırlık ve doğrulama için kullanıcı gereksiz yere uğraştırılmamalı.

### **3.2. Merkezi görev takip sistemi**

Repo içerisinde aşağıdaki belgelerin oluşturulmasını öneriyorum:

| Dosya                       | Görevi                                    |
| --------------------------- | ----------------------------------------- |
| `docs/ROADMAP.md`           | Ana geliştirme planı                      |
| `docs/V1-ACCEPTANCE.md`     | V1.0 kabul kriterleri                     |
| `docs/KNOWN-LIMITATIONS.md` | Bilinen ve açıkça belirtilen sınırlamalar |
| `docs/SECURITY.md`          | Güvenlik modeli                           |
| `docs/TEST-MATRIX.md`       | Test kapsamı ve sonuçları                 |
| `docs/RECOVERY.md`          | Hata ve veri kurtarma                     |
| `docs/RELEASE-CHECKLIST.md` | Sürüm yayınlama şartları                  |
| `docs/PERFORMANCE.md`       | Kaynak tüketimi ve benchmark sonuçları    |
| `docs/HANDOFF.md`           | Başka IDE ve ajanlara devir bilgileri     |

Her işin benzersiz bir kodu, durumu, bağımlılıkları, ilgili dosyaları, test sonucu ve tamamlanma kanıtı olacak.

Durumlar `TODO`, `IN_PROGRESS`, `IMPLEMENTED`, `VERIFIED`, `BLOCKED` ve `DEFERRED` olarak ayrılmalı. Kodun yazılması ile özelliğin gerçek ortamda doğrulanması aynı şey olarak değerlendirilmemeli.

**Tamamlanma şartı:** Çalışmalar kaybolmayacak, başka bir IDE mevcut durumu yanlış anlamadan projeye devam edebilecek.

# **4. Aşama 1 — Görev motoru ve otomasyon altyapısının tamamlanması**

**Öncelik: P0 — Bütün projenin temeli**

Şu anda kalıcı görev kuyruğu ve iş akışı altyapısı bulunuyor. Bunun production güvenilirliğine ulaştırılması gerekiyor.

## **4.1. Görev türleri**

Aşağıdaki görevlerin tamamı ortak görev yönetimi altyapısı üzerinden çalışmalı.

| Görev                | İşlev                             |
| -------------------- | --------------------------------- |
| `discover_vod`       | Desteklenen kaynaktan VOD keşfi   |
| `download_media`     | Medya indirme                     |
| `verify_media`       | İndirilen dosyayı doğrulama       |
| `media_probe`        | Medya özelliklerini analiz etme   |
| `import_chat`        | Sohbet arşivi içeri aktarma       |
| `generate_proxy`     | Düşük maliyetli düzenleme kopyası |
| `generate_thumbnail` | Kapak oluşturma                   |
| `render_video`       | Video render                      |
| `render_chat`        | Sohbet bindirme                   |
| `export_media`       | Nihai medya çıktısı               |
| `upload_youtube`     | YouTube yükleme                   |
| `upload_thumbnail`   | YouTube kapağı yükleme            |
| `update_metadata`    | Başlık ve açıklama güncelleme     |
| `playlist_insert`    | Oynatma listesi yönetimi          |
| `transfer_asset`     | Makineler arası dosya aktarımı    |
| `backup`             | Yedekleme                         |
| `cleanup`            | Güvenli geçici dosya temizliği    |

Bunlar önerilen görev sınırlarıdır. Mevcut başarılı görev adları gereksiz yere değiştirilmemeli.

## **4.2. Kalıcı görev yaşam döngüsü**

Görev oluşturuldu

Kalıcı kimlik ve kayıt

Kuyrukta bekliyor

Ön koşullar ve kaynak kontrolü

**İşleniyor — Lease / Heartbeat**

Başarılı

Sonucu doğrula

Geçici hata

Kontrollü yeniden dene

İptal edildi

Güvenli şekilde durdur

Belirsiz sonuç

İncelemeye ayır

### **Tamamlanacak görev motoru özellikleri**

- Görev öncelikleri.
- Kanal bazlı kuyruk yönetimi.
- Kullanıcı tarafından manuel öncelik değiştirme.
- Başka bir görevin tamamlanmasını bekleme.
- Kalıcı zamanlama.
- Görev bazlı timeout.
- Görev lease süresi ve heartbeat.
- İşlemci sahipliğini kaybeden ajanın sonuç yazmasını engelleme.
- Aynı görevin yanlışlıkla iki kez çalışmasını önleme.
- Uygulama yeniden başlatıldığında görev durumlarını kurtarma.
- Çökme sonrası dosya ve veritabanı uzlaştırması.
- İptal sırasında çalışan FFmpeg alt süreçlerini kapatma.
- Geçici hata ve kalıcı hatayı ayırma.
- Exponential backoff ve jitter.
- API `Retry-After` talimatlarına uyma.
- Maksimum yeniden deneme sınırı.
- Retry işlemlerini disk üzerinde saklama.
- Hatalı görevin tüm kuyruğu bloke etmesini engelleme.
- Başarısız görevler için inceleme ekranı.
- İşlemdeki görevlerin güvenli şekilde duraklatılması.
- Toplu görev iptali.
- Genel duraklatma ile aktif görev iptalini ayrı tutma.

## **4.3. Çifte işlem yapılmasının önlenmesi**

Aynı yayın veya aynı dosya birden fazla webhook, polling sonucu veya kullanıcı işlemi üzerinden gelebilir.

Sistem bunları benzersiz kaynak kimliği, kanal kimliği, hesap kimliği, işlem türü ve gerektiğinde dosya hash'i üzerinden ayırt etmeli.

Özellikle YouTube yüklemesinde ağ bağlantısı son anda koparsa sistem hemen yeni video oluşturmamalı. Önce mevcut yükleme oturumunun sonucunu araştırmalı.

### **Zorunlu test senaryoları**

| Senaryo                            | Beklenen sonuç                           |
| ---------------------------------- | ---------------------------------------- |
| Aynı olay 100 kez geliyor          | Tek mantıksal iş akışı                   |
| Uygulama indirme ortasında çöküyor | Güvenli kurtarma veya yeniden inceleme   |
| Görevi iki ajan aynı anda alıyor   | Yalnızca geçerli sahip sonuç yazabiliyor |
| Upload tamamlandı, cevap kayboldu  | Yeni yükleme körlemesine başlatılmıyor   |
| Disk doldu                         | Kuyruk veri kaybetmeden bekliyor         |
| Kullanıcı iptal etti               | Alt süreçler kapanıyor                   |
| Tüm uygulama kapatılıp açıldı      | Kalıcı görev kayıtları korunuyor         |
| Genel pause açık                   | Yeni otomatik yükleme görevi başlamıyor  |

**Tamamlanma şartı:** Sistem normal bir yeniden başlatma, ağ kesintisi veya çökme nedeniyle VOD kaybetmemeli, aynı videoyu yanlışlıkla tekrar yüklememeli.

# **5. Aşama 2 — Kick entegrasyonunun tamamlanması**

**Öncelik: P0 — Ana işlev**

## **5.1. Güncel API durumunun doğrulanması**

Planı hazırlarken Kick'in güncel resmî API listesini de kontrol ettim.

Resmî API'de kanal, canlı yayın ve webhook işlemleri bulunuyor. Ancak kontrol ettiğim resmî API listesinde tamamlanmış VOD'ları listeleyip indirmeye veya geçmiş sohbeti çekmeye yönelik belgelenmiş bir endpoint bulunmuyor.





Ayrıca 2026 yılında eski livestreams V1 API'sinin kullanımdan kaldırılma süreci başlamış. Mevcut kodun güncel API sözleşmeleriyle uyumu yeniden kontrol edilmeli.





Dolayısıyla otomatik VOD keşfi ve geçmiş chat erişimi, sıradan bir kodlama işi değil; **platform kaynaklı açık bir bağımlılık**.

## **5.2. Çoklu Kick kanal yönetimi**

- Birden fazla Kick kanalı ekleme.
- Kanal URL'sinden slug ayrıştırma.
- Kanalı resmî API üzerinden doğrulama.
- Kalıcı broadcaster ID saklama.
- Kullanıcı adı değişse bile kanal kimliğini koruma.
- Kanal etkin/pasif ayarı.
- Kanal bazlı otomasyon ayarları.
- Kanal bazlı YouTube hesabı seçimi.
- Kanal bazlı indirme ve arşiv dizini.
- Kanal bazlı başlık şablonu.
- Kanal bazlı kapak şablonu.
- Kanal bazlı chat toplama ayarı.
- Kanalın son başarılı kontrol zamanını gösterme.
- Kanal erişim hatalarını diğer kanallardan izole etme.

## **5.3. Canlı yayın başlangıç ve bitiş sistemi**

- Resmî polling adaptörünün canlı ortam testi.
- Güncel API sürümlerinin doğrulanması.
- Birden fazla kanalı verimli şekilde sorgulama.
- Rate-limit yönetimi.
- Geçici API kesintilerinde yayın bitti varsaymama.
- Eski veya yanlış kimlikli yanıtları reddetme.
- Yayın başlangıcını kalıcı olarak kaydetme.
- Yayın kimliğini saklama.
- Başlık ve kategori değişikliklerini kaydetme.
- Yayın bitişini doğrulama.
- Kısa bağlantı kopmalarını gerçek bitişten ayırma.
- Uygulama yayın devam ederken başlatıldığında doğru oturumu oluşturma.
- Uygulama kapalıyken yaşanan bilinmeyen aralıkları işaretleme.
- Yeniden başlatma sonrası yayın durumunu uzlaştırma.

## **5.4. Webhook yönetimi**

Resmî Kick webhook sistemi, internet üzerinden erişilebilen bir HTTPS adresine ihtiyaç duyuyor.





Gereken çalışmalar:

- Webhook kurulum sihirbazı.
- Resmî abonelik oluşturma ve listeleme.
- Abonelik durumunu denetleme.
- Yanlış veya eski abonelikleri tespit etme.
- Kanal kaldırıldığında ilgili aboneliği güvenli şekilde kaldırma.
- İmzaları doğrulama.
- Teslimat tekrarlarını engelleme.
- Sahte ve başka kanala ait olayları reddetme.
- Webhook ile polling sonuçlarını uzlaştırma.
- Webhook kesildiğinde polling ile canlı yayın takibinin devam etmesi.
- Chat kapsamındaki kesintileri ayrı kaydetme.
- Kullanıcıya HTTPS relay yapılandırma rehberi sunma.

PC kullanıcısının her durumda sunucu kiralaması zorunlu olmayacak. Polling desteklenirken, canlı chat webhook'u gibi dış erişim gerektiren özellikler ayrıca yapılandırılacak.

## **5.5. Otomatik VOD keşfi**

Bu iş için izinli bir VOD kaynağı adaptörü oluşturulmalı.

Gerekli kaynak özellikleri:

- VOD kimliği.
- Kanal kimliği.
- Yayın başlangıç ve bitiş zamanı.
- Video başlığı.
- Süresi.
- Kullanılabilir kalite seçenekleri.
- İndirilebilir medya kaynağı.
- Kaynak erişiminin geçerlilik durumu.
- Silinmiş veya erişime kapatılmış VOD bilgisi.

Sistem yayın bittikten hemen sonra VOD'un hazır olduğunu varsaymamalı. Önerilen durumlar: `waiting_source`, `source_available`, `source_expired`, `source_unavailable` ve `access_required`.

Resmî veya izinli kaynak sağlanamıyorsa mevcut manuel dosya ve yetkili doğrudan medya bağlantısı iş akışı korunmalı. Sahte VOD keşfi, erişim engeli aşma veya çalışmayan bir entegrasyonu çalışıyor gibi gösterme yapılmamalı.

**Tamamlanma şartı:** Gerçek otomatik VOD özelliği ancak izinli kaynaktan VOD keşfedilip doğru yayına ait olduğu doğrulanarak indirilebildiğinde tamamlanmış sayılacak.

# **6. Aşama 3 — İndirme motorunun eksiksiz hale getirilmesi**

**Öncelik: P0**

Mevcut doğrudan HTTPS indirme ve sınırlı HLS desteği genişletilecek, ancak güvenli sınırlar korunacak.

## **6.1. Kalite seçimi**

- Mevcut kalite seçeneklerini listeleme.
- Kaynak çözünürlüğü ve FPS bilgilerini doğrulama.
- En yüksek kaliteyi otomatik seçme.
- Kaynak 60 FPS ise 60 FPS'i koruma.
- Kaynak değişken FPS kullanıyorsa zamanlamasını koruma.
- Manuel 1080p, 720p, 480p ve 360p seçimi, gerçekten mevcut olduklarında.
- Otomatik kalite düşürmenin yalnızca açık kullanıcı ayarıyla yapılması.
- Kullanılmayan kalite seçeneklerini arayüzde göstermeme.
- Orijinal ses akışlarını tespit etme.
- İndirme sonunda teknik kalite raporu.

## **6.2. Doğrudan medya indirme**

- Streaming tabanlı disk yazımı.
- Tüm video dosyasının RAM'e yüklenmemesi.
- Güvenli `.part` dosyası yönetimi.
- HTTP Range destekleniyorsa devam ettirme.
- ETag ve Last-Modified ile kaynak değişimini tespit etme.
- Sunucu Range desteğini kaldırdığında güvenli davranış.
- Yanlış `Content-Length` durumunu tespit etme.
- Maksimum dosya boyutu sınırı.
- İndirme sırasında gerçek boş alan kontrolü.
- Bozuk veya eksik dosyayı tamamlanmış olarak işaretlememe.
- İndirme hızı ve kalan süre hesaplama.
- İnternet kesilince kontrollü bekleme.
- Ağ zaman aşımı ve takılmış bağlantı kontrolü.

## **6.3. HLS indirme**

Mevcut sınırlı, şifresiz ve sonlu MPEG-TS HLS desteğini bozmadan:

- İzinli master playlist kalite ayrıştırması.
- Segment sırasının korunması.
- Segment tekrarlarının engellenmesi.
- Eksik segmentlerin tespiti.
- Segment bazlı kalıcı checkpoint.
- İndirmeye kaldığı yerden devam etme.
- Sınırlı sayıda paralel segment indirme.
- Uzun playlist'lerde sınırlı bellek kullanımı.
- Ses ve video zamanlamasının korunması.
- Desteklenen kaynaklarda fMP4 uyumluluğunun değerlendirilmesi.
- Discontinuity ve zaman çizelgesi değişimlerinin güvenli işlenmesi.
- Kaynak URL'si geçersiz olduğunda açık hata.
- Sonuç dosyasının FFmpeg/FFprobe doğrulaması.

Desteklenmeyen, korumalı veya yetkisiz medya kaynakları açıkça reddedilmeli.

## **6.4. İnternet yönetimi**

- Global download hız limiti.
- Global upload hız limiti.
- Kanal veya görev bazlı hız ayarı.
- Günlük ve aylık veri tüketimi.
- İsteğe bağlı veri kotası.
- Yalnızca belirli saatlerde indirme/yükleme.
- Ölçülü bağlantıda otomatik görev başlatmama seçeneği.
- Canlı yayın sırasında internet tüketimini azaltma seçeneği.
- Geçmiş transfer istatistikleri.
- Hız değişikliklerinin aktif görevlere nasıl uygulanacağının tanımlanması.

## **6.5. Disk alanı yönetimi**

Mevcut varsayılan 2 GiB boş alan rezervi ve 64 GiB tekil içe aktarma/indirme sınırı yapılandırılabiliyor. Bunlar uzun yayınlar için gerçek yük altında sınanmalı.

Bir video için yalnızca kaynak dosyanın boyutu değil, muhtemel proxy, render çıktısı, geçici dosyalar ve güvenlik rezervi birlikte hesaplanmalı.

### **VOD disk ve internet ihtiyacı hesaplayıcısı**

Yayın süresi

**6 saat**

Ortalama toplam bitrate

**8 Mbps**

Saklanacak tam boyutlu dosya sayısı

Yalnızca kaynak video

Kaynak + render çıktısı

Kaynak + render + ek kopya

Kaynak video

# **21.6 GB**

Tahmini dosya alanı

# **43.2 GB**

İndirme + aynı boyutta yükleme

## **43.2 GB**

%15 ek rezervle planlanan alan

## **49.7 GB**

Tahmini değerlerdir. Gerçek bitrate, değişken sıkıştırma, proxy, geçici dosyalar ve render ayarlarına göre değişir. %15 burada öneri amaçlıdır; uygulamanın mevcut rezerv kuralı değildir.

**Tamamlanma şartı:** Uzun yayınlar belleğe alınmadan indirilebilmeli; ağ ve disk problemleri dosya bozulmasına veya yanlış başarı kaydına neden olmamalı.

# **7. Aşama 4 — Medya motoru ve görüntü kalitesi**

**Öncelik: P0**

Bu projede görüntü kalitesi en önemli konulardan biri. Uygulama gereksiz yere videoyu yeniden sıkıştırmamalı.

## **7.1. Akıllı medya işleme**

| İşlem                       | Öncelikli yöntem                 |
| --------------------------- | -------------------------------- |
| Ham VOD arşivleme           | Orijinal medya                   |
| Container değiştirme        | Remux / stream copy              |
| Uyumlu klipleri birleştirme | Stream copy mümkünse             |
| Keyframe uyumlu kesme       | Stream copy mümkünse             |
| Kare hassasiyetinde kesme   | Gerektiğinde re-encode           |
| Chat bindirme               | Video re-encode                  |
| Logo/metin bindirme         | Video re-encode                  |
| Video geçişleri             | Video re-encode                  |
| Ses düzenleme               | Yalnızca gerekli akışları işleme |
| Kapak için kare alma        | Kaynağı değiştirmeden decode     |

## **7.2. Kalite koruma sistemi**

- Kaynak çözünürlüğü koruma.
- Kaynak FPS koruma.
- Variable Frame Rate uyumluluğu.
- Doğru PTS ve DTS işleme.
- Ses/video senkronizasyonu.
- Kanal sayısı ve örnekleme hızı kontrolü.
- HDR, SDR ve renk uzayı bilgilerinin doğru algılanması.
- Desteklenmeyen HDR iş akışında açık uyarı.
- Aspect ratio ve rotation metadata desteği.
- Yüksek kaliteli yeniden encode profilleri.
- H.264 uyumlu varsayılan çıktı.
- HEVC ve AV1 kaynak uyumluluğunun test edilmesi.
- Container ve codec uyumluluk tablosu.
- Kaynak ile çıktı arasında teknik karşılaştırma.
- Re-encode gerekçesinin kullanıcıya gösterilmesi.

## **7.3. Medya kalite raporu**

Her export sonrasında aşağıdaki bilgilerin raporlanması öneriliyor:

| Bilgi               | Örnek                 |
| ------------------- | --------------------- |
| Kaynak              | 1920×1080, 60 FPS     |
| Çıktı               | 1920×1080, 60 FPS     |
| İşlem               | Re-encode             |
| Gerekçe             | Chat ve logo bindirme |
| Video codec         | H.264                 |
| Ses codec           | AAC                   |
| Ses senkronizasyonu | Test edildi           |
| Dosya bütünlüğü     | SHA-256 doğrulandı    |
| Kaynak medya        | Değiştirilmedi        |

SSIM, PSNR veya gerektiğinde VMAF gibi karşılaştırma yöntemleri test ortamında kullanılabilir. Bunlar bütün normal kullanıcı işlemlerinde zorunlu hale getirilerek gereksiz işlemci yükü oluşturulmamalı.

## **7.4. Medya regresyon testleri**

Farklı FPS değerleri, değişken FPS, sessiz video, çoklu ses akışı, eksik ses aralığı, bozuk medya, farklı çözünürlükler, uzun kayıtlar, farklı kodekler ve kesme sınırları için kontrollü test dosyaları hazırlanmalı.

**Tamamlanma şartı:** Uygulama kaynak kaliteyi sessizce düşürmemeli. Kayıpsız işlem mümkünse tercih edilmeli; kayıplı işlem gerektiğinde açıkça raporlanmalı.

# **8. Aşama 5 — Gelişmiş video editörü**

**Öncelik: P1 — V1.0 zorunlu**

Bu bölümde şu an çalışan temel editör korunacak ve daha kapsamlı bir düzenleme sistemine dönüştürülecek.

## **8.1. Çok katmanlı timeline sistemi**

**Hedef timeline yapısı**

00:00:08

Planlanan işlevsel katman modeli. Nihai görsel tasarım değil.

Tamamlanacak özellikler:

- Birden fazla bağımsız video katmanı.
- Aynı anda oynatılan video katmanları.
- Birden fazla ses katmanı.
- Metin katmanları.
- Görsel ve logo katmanları.
- Chat katmanları.
- Katman sıralama ve z-index.
- Katmanı gizleme.
- Katmanı kilitleme.
- Katman çoğaltma.
- Sürükle bırak ile taşıma.
- Zaman çizelgesinde yakınlaştırma.
- Kare ve klip sınırlarına hizalama.
- Timeline seçim aralıkları.
- Başlangıç ve bitiş noktası düzenleme.
- Klipleri bölme.
- Klipleri yeniden sıralama.
- Birden fazla seçim.
- Boşluklu ve ardışık düzenleme.
- Klip taşındığında ilişkili chat ve sesin davranışını belirleme.

Mevcut 8 ardışık klip sınırı güvenli bir geliştirme sınırı. Yeni çoklu katman sistemi için klip, katman ve toplam piksel bütçesi benchmark sonuçlarına göre genişletilmeli.

## **8.2. Geçiş efektleri**

İlk sürüm için aşağıdaki temel geçişlerin yeterli olacağını düşünüyorum:

- Cut.
- Fade in.
- Fade out.
- Crossfade.
- Dip to black.
- Basit slide.
- Geçiş süresini değiştirme.
- Geçişin ses ile uyumlu çalışması.
- Geçiş süresi klipten uzun olduğunda güvenli sınırlandırma.

Çok sayıda sinematik efekt eklemek yerine temel efektlerin tutarlı ve güvenilir çalışması daha önemli.

## **8.3. Animasyon ve keyframe**

- Pozisyon animasyonu.
- Scale animasyonu.
- Rotation.
- Opacity.
- Metin giriş ve çıkış animasyonları.
- Logo hareketi.
- Basit easing seçenekleri.
- Keyframe ekleme, silme ve taşıma.
- Animasyonun timeline ile senkronizasyonu.
- Önizleme ile render sonucu arasındaki farkların azaltılması.

## **8.4. Ses editörü**

- Klip ses seviyesini değiştirme.
- Kaynak sesi susturma.
- Haricî müzik ekleme.
- Birden fazla ses kaynağı.
- Ses fade in/out.
- Ses crossfade.
- Ses zaman çizelgesi.
- Düşük maliyetli waveform oluşturma.
- Clipping uyarısı.
- Opsiyonel loudness normalizasyonu.
- Mono/stereo kaynak uyumluluğu.
- Ses olmayan kliplerde senkronizasyonu koruma.

## **8.5. Proxy sistemi**

**Orijinal 1080p60 VOD**

Değiştirilmez

**360p / 480p proxy**

Hafif önizleme ve düzenleme

**Orijinal kaynak**

Nihai yüksek kaliteli render

- Opsiyonel proxy oluşturma.
- Proxy çözünürlük ayarı.
- Proxy ile gerçek kaynak arasında kesin zaman eşleştirmesi.
- Proxy hash ve kaynak kimliği.
- Proxy'nin kaynak yerine upload edilmesini önleme.
- Proxy oluşturma sırasında düşük CPU/RAM profili.
- Proxy cache yönetimi.
- Kullanılmayan proxy'leri güvenle temizleme.
- İstenildiğinde orijinal kaliteye geçerek önizleme.
- Kaynak değiştiğinde eski proxy'yi geçersiz sayma.

## **8.6. Proje kaydetme ve düzenleme geçmişi**

- Otomatik kaydetme.
- Proje revision kontrolü.
- Undo/redo kapsamının genişletilmesi.
- Proje açma ve çoğaltma.
- Eski proje sürümlerini uyumlu şekilde açma.
- Kaynak dosya taşındığında yeniden bağlama.
- Eksik medya uyarısı.
- Render başlamadan proje snapshot oluşturma.
- Render sürerken yapılan düzenlemelerin o render'ı değiştirmemesi.
- Proje import/export.
- Proje kapatılırken kaydedilmemiş değişiklik uyarısı.
- Klavye kısayolları.
- Büyük projelerde yalnızca gerekli timeline verisini yükleme.

**Tamamlanma şartı:** Kullanıcı video, ses, metin, görsel ve chat öğelerini bağımsız olarak düzenleyebilmeli; proje kaybolmamalı, orijinal video değişmemeli.

# **9. Aşama 6 — Chat arşivi ve sohbet editörü**

**Öncelik: P1 — V1.0 zorunlu**

Chat sistemi sadece mesajları indirip videonun köşesine yazdıran bir sistem olmayacak. Kendi arşivi, düzenleyicisi ve senkronizasyon motoru olacak.

## **9.1. Chat toplama**

- Resmî canlı chat webhook bağlantısı.
- Kanal bazlı chat kaydı.
- Kalıcı mesaj kimliği.
- Gönderen kullanıcı kimliği.
- Kullanıcı adı.
- Mesaj zamanı.
- Orijinal mesaj içeriği.
- Kullanıcı rengi.
- Sağlanan rozet bilgileri.
- Sağlanan emote bilgileri.
- Mesaj tekrarlarının engellenmesi.
- Yayın oturumuyla doğru eşleştirme.
- Sırası bozuk gelen mesajların düzenlenmesi.
- Chat kesintilerinin kaydedilmesi.
- Gerekli gizlilik ve saklama politikaları.

Geçmiş chat, resmî veya izinli veri mevcutsa alınacak. Veri bulunmadığında sistem boş sohbet ile eksik sohbeti birbirinden ayıracak.

## **9.2. Chat import/export**

- JSONL import.
- JSON formatı desteğinin değerlendirilmesi.
- Büyük dosyaları akış halinde içe aktarma.
- Kaynak format versiyonu.
- Unicode ve Türkçe karakter desteği.
- Emoji desteği.
- Bozuk satırların raporlanması.
- Duplicate kayıt önleme.
- Tarih ve kanal bazlı export.
- Chat verisini başka makineye taşıma.
- Kişisel veri içeren dışa aktarmalarda kullanıcı uyarısı.

## **9.3. Chat senkronizasyon motoru**

Sohbetin gerçek UTC zamanı ile videonun medya zamanı arasında doğru eşleştirme kurulmalı.

Örneğin VOD'un ilk 30 dakikası kesildiğinde chat mesajları da bu yeni başlangıç noktasına göre düzenlenmeli. Video parçaları yeniden sıralandığında sohbet ilgili video parçasını takip etmeli.

- Yayın başlangıç zamanı.
- Video başlangıç offset'i.
- Milisaniye hassasiyetinde manuel zaman ayarı.
- Chat mesajlarının klip sınırlarına uyarlanması.
- Bölünmüş video ile doğru eşleştirme.
- Klip sırası değiştiğinde chat eşleştirme.
- Birden fazla yayından video kullanıldığında ayrı sohbet kaynakları.
- Zaman boşlukları ve eksik aralıklar.
- Senkronizasyon önizlemesi.
- Uzun yayınlarda drift testi.

## **9.4. Chat görünüm editörü**

Sentetik mesajlarla örnek chat bindirme düzeni.

### **Tamamlanacak düzenleme seçenekleri**

- Chat kutusunun konumu.
- Genişlik ve yükseklik.
- Kenar boşlukları.
- Arka plan rengi.
- Şeffaflık.
- Kenarlık ve köşe yarıçapı.
- Mesaj satır aralıkları.
- Font seçimi ve boyutu.
- Kullanıcı adı rengi.
- Mesaj rengi.
- Zaman göstergesi.
- Rozet gösterimi.
- Emote gösterimi.
- Mesaj kaydırma animasyonu.
- Fade animasyonu.
- Maksimum mesaj sayısı.
- Mesaj ekranda kalma süresi.
- Uzun mesajların satırlara ayrılması.
- Belirli mesajların manuel gizlenmesi.
- İsteğe bağlı kullanıcı adı anonimleştirme.
- Şablon kaydetme.
- Şablon import/export.
- Kanal bazlı varsayılan chat şablonu.
- Gerçek medya üzerinde önizleme.
- Chat'i video composition katmanı olarak kullanma.

## **9.5. Emote ve rozet sistemi**

Burada izinli grafik kaynakları kullanılmalı. Her mesaj için internetten tekrar görsel indirilmemeli.

- Emote kimliği ve metadata.
- Güvenli görsel cache.
- Rozet cache.
- Eksik görsel için metin veya güvenli placeholder.
- Görsel format ve boyut doğrulaması.
- Bozuk grafiklerin render'ı durdurmaması.
- Büyük chat kayıtlarında sınırlı cache.
- Statik ve animasyonlu emote desteğinin performans karşılaştırması.
- Emote ve rozetlerin kullanım/dağıtım şartlarının değerlendirilmesi.

**Tamamlanma şartı:** Chat kaydı, içe aktarma, senkronizasyon, tasarım, önizleme ve video bindirme tek bir tutarlı sistem olarak çalışmalı.

# **10. Aşama 7 — Kapak editörünün tamamlanması**

**Öncelik: P1**

Mevcut kapak editörü video karesi, logo, başlık, alt başlık ve PNG/JPG export işlemlerini destekliyor. Geri kalan hedef daha esnek bir katman ve şablon sistemi.

## **10.1. Kapak kaynakları**

- Videodan herhangi bir kare seçme.
- Kare hassasiyetinde zaman ayarı.
- Tarayıcının desteklemediği kodekler için FFmpeg kare çıkarma.
- Kullanıcı görseli import.
- Birden fazla görsel ekleme.
- Düz renk arka plan.
- Gradient.
- Görsel crop ve zoom.
- Aspect ratio koruma.
- Kaynak dosyayı değiştirmeme.

## **10.2. Katman tabanlı tasarım**

- Birden fazla metin.
- Görsel ve logo katmanları.
- Katman sıralama.
- Katman kilitleme.
- Görsel taşıma ve yeniden boyutlandırma.
- Metin hizalama.
- Font boyutu ve ağırlığı.
- Metin gölgesi.
- Stroke/outline.
- Opacity.
- Basit blur.
- Renk ve parlaklık düzenleme.
- Undo/redo.
- Güvenli alan çizgileri.
- Kapak tasarımını çoğaltma.

## **10.3. Kapak şablonları**

Örneğin bir kanal için logo, font, renkler ve başlığın yerleşimi bir kere ayarlanacak. Sonraki VOD'larda bu şablon otomatik uygulanabilecek.

- Kanal bazlı şablon.
- Kullanıcı tarafından seçilmiş varsayılan şablon.
- `{source_title}` değişkeni.
- `{channel}` değişkeni.
- `{date}` değişkeni.
- Uzun başlıklarda güvenli satır kırma.
- Otomatik yazı boyutu sınırlandırma.
- Yerel şablon saklama.
- Şablon import/export.
- Eksik font veya görsel uyarısı.
- Şablon versiyon kontrolü.

## **10.4. Nihai kapak çıktısı**

- Varsayılan 1280×720.
- PNG ve JPG desteği.
- 2 MiB ürün içi uyumluluk hedefi.
- Kaliteyi kontrollü şekilde ayarlama.
- Görsel dosyanın gerçekten geçerli olduğunu doğrulama.
- YouTube hesabı için kapak yükleme yeteneğini denetleme.
- Kapak hatasında video yüklemesini tekrarlamama.
- Yüklenen kapağın ilgili video ID'si ile eşleşmesi.

Not: Google, Eylül 2026'da API tarafındaki thumbnail boyut sınırını artırdığını duyurmuş. Buna rağmen bizim daha önce belirlediğimiz 2 MiB sınırı V1 için hafif ve uyumlu bir ürün politikası olarak korunabilir.





**Tamamlanma şartı:** Kullanıcı haricî Photoshop veya Canva kullanmak zorunda kalmadan temel ve gelişmiş VOD kapaklarını uygulamadan hazırlayabilmeli.

# **11. Aşama 8 — YouTube entegrasyonu ve kanal yönetimi**

**Öncelik: P0**

## **11.1. Çoklu hesap sistemi**

- Birden fazla Google hesabı bağlama.
- Her hesabın OAuth bilgilerinin ayrı tutulması.
- Aynı Google hesabına bağlı farklı YouTube kanallarını ayırt etme.
- Kanal ID doğrulaması.
- Marka hesabı senaryolarının testi.
- Hesap değiştirme.
- Aktif token durumunu gösterme.
- Token yenileme.
- Yetki iptalini algılama.
- Hesap yeniden bağlama.
- Hesabı kaldırma.
- Hesap kaldırıldığında ilgili otomasyonları durdurma.
- Bir hesabın hatasının diğer hesapları etkilememesi.

## **11.2. Kolay OAuth sihirbazı**

GitHub'dan uygulamayı indiren kişinin geliştirici bilgisi olmadan bağlantı kurabilmesi hedeflenmeli.

Sihirbazda Google Cloud projesi oluşturma, gerekli API'yi açma, OAuth consent ekranı, Desktop application client oluşturma, JSON dosyası içe aktarma, tarayıcı üzerinden onay ve doğru YouTube kanalını doğrulama adımları bulunmalı.

Ayrıca:

- Yanlış OAuth dosyasını açıklayıcı hata ile reddetme.
- Eksik API iznini tespit etme.
- Test kullanıcıları ve OAuth yayın durumu konusunda bilgilendirme.
- Hesap bağlantı testini yükleme yapmadan gerçekleştirme.
- Yeniden yetkilendirmeyi kolaylaştırma.
- OAuth sırlarını güvenli depolama.
- Token ve yükleme oturum URL'lerini loglamama.
- Minimum gerekli izinleri kullanma.

## **11.3. Video yükleme sistemi**

- Yüklemeden önce medya bütünlüğü.
- Gerçek hedef kanal kontrolü.
- Video başlığı ve açıklama.
- Etiketler.
- Kategori.
- İçerik dili.
- Çocuklara yönelik içerik beyanının kullanıcı tarafından belirlenmesi.
- Varsayılan gizlilik ayarı.
- Resumable upload.
- Parça bazlı ilerleme.
- Kesintiden sonra kaldığı yerden devam.
- Geçici YouTube API hatalarında backoff.
- API kota yönetimi.
- Oturumun geçersiz veya süresi dolmuş olduğunu algılama.
- Yükleme tamamlandıktan sonra video ID doğrulaması.
- YouTube işlem durumunu takip etme.
- İşlenemeyen videoları raporlama.

Google'ın resumable upload protokolü, kesintiden sonra sunucunun hangi byte'a kadar dosyayı aldığının sorgulanmasını destekliyor. Bu özellik mevcut devam ettirme motorunun tüm kesinti senaryolarında doğrulanması için kullanılmalı.





## **11.4. Gizlilik politikasının kesinleştirilmesi**

| Yükleme türü         | Politika                       |
| -------------------- | ------------------------------ |
| Tam otomatik yükleme | Private                        |
| Manuel varsayılan    | Private                        |
| Manuel unlisted      | Açık kullanıcı tercihi         |
| Manuel public        | Açık kullanıcı tercihi ve onay |
| Otomatik public      | V1 kapsamında kapalı           |

Bu konu özellikle önemli. YouTube'un 2 Kasım 2026 güncellemesinde doğrulanmamış API projelerinden yapılan yüklemelerdeki zorunlu private kısıtlaması kaldırılmış. Ayrıca gizlilik alanı belirtilmediğinde video public olabiliyor.





Biz gizliliği YouTube'un varsayılan davranışına bırakmayacağız. Otomatik yükleme isteklerinde `privacyStatus=private` açıkça gönderilmeli ve yükleme sonrasında gerçek durum doğrulanmalı.

## **11.5. Video ve playlist yönetimi**

- Bağlı hesaba ait videoları listeleme.
- Video arama ve filtreleme.
- Sayfalama.
- Başlık değiştirme.
- Açıklama değiştirme.
- Kapak değiştirme.
- Gizlilik değiştirme.
- Gerçek sahiplik doğrulaması.
- Playlist listeleme.
- Playlist oluşturma.
- Video ekleme.
- Playlist'e yanlışlıkla iki kez eklemeyi engelleme.
- Playlist'ten çıkarma için açık işlem.
- Video durumunu yenileme.
- API işlemleri için güvenli hata mesajları.

Video silme gibi geri dönüşü olmayan işlemler V1'in temel işlevi değil. Eklenirse mutlaka ayrı onay ve doğru video kimliği kontrolü gerektirmeli.

## **11.6. Gerçek testler**

Test için kullanıcı tarafından yetkilendirilmiş kanal ve ayrı bir küçük video kullanılmalı.

- Gerçek OAuth bağlantısı.
- Doğru kanal kimliği.
- Küçük private video yüklemesi.
- Yükleme sırasında bağlantı kesilmesi.
- Oturumdan devam edilmesi.
- Gerçek YouTube video ID doğrulaması.
- Görünürlüğün private olması.
- Kapak yüklemesi.
- Playlist ekleme.
- Kota ve izin hatalarının doğru gösterilmesi.

**Tamamlanma şartı:** Yanlış kanala yükleme, yanlış görünürlük ve duplicate video oluşumu engellenmeli. Gerçek test yapılmadan YouTube entegrasyonu production-ready sayılmamalı.

# **12. Aşama 9 — Tam otomatik VOD iş akışları**

**Öncelik: P0**

Bu aşama bütün ayrı sistemleri tek otomasyonda birleştirecek.

**1. Yayın başlar**

Kanal ve yayın oturumu kaydedilir

**2. Chat arşivlenir**

Yetkili canlı veri toplanır

**3. Yayın biter**

Bitiş durumu doğrulanır

**4. VOD kaynağı hazır olur**

İzinli kaynak ve kimlik kontrol edilir

**5. İndirme**

Disk, kalite ve bütünlük kontrolleri

**6. Medya işleme**

Gerekliyse chat, logo ve render

**7. Kapak ve metadata**

Kanal şablonları uygulanır

**8. YouTube yükleme**

Doğru hesaba, private olarak

**9. Sonuç doğrulama**

Video ID, görünürlük ve kapak kontrolü

## **12.1. Kanal bazlı otomasyon profili**

Her kanal için aşağıdaki ayarlar ayrı ayrı saklanmalı.

| Ayar                   | Örnek                                           |
| ---------------------- | ----------------------------------------------- |
| Kick kanalı            | jantoo                                          |
| YouTube hedefi         | @imjanto — bağlantı sonrası ID ile doğrulanacak |
| Otomatik indirme       | Açık                                            |
| Video kalitesi         | En yüksek mevcut                                |
| Chat kaydı             | Açık                                            |
| Chat bindirme          | Kullanıcının seçimine bağlı                     |
| Kapak                  | Seçilmiş şablon                                 |
| Başlık                 | `{source_title} - {date}`                       |
| Saat dilimi            | Europe/Istanbul                                 |
| Otomatik yükleme       | Açık veya kapalı                                |
| Görünürlük             | Private                                         |
| Yükleme öncesi onay    | İsteğe bağlı                                    |
| Orijinal dosyayı sakla | Açık                                            |

Bu değerler örnek bir hedef yapılandırmadır; gerçek hesaplar bu plan hazırlanırken bağlanmadı.

## **12.2. Çalışma modları**

**Tam otomatik:** İzinli VOD kaynağının hazır olmasıyla indirme, seçili işlemler ve private yükleme başlatılır.

**Yarı otomatik:** Video indirilir, kullanıcı düzenler ve yüklemeyi onaylar.

**Sadece arşivleme:** Kaynak video ve mevcut chat arşivi saklanır. YouTube yüklemesi yapılmaz.

**Manuel Studio:** Kullanıcı istediği izinli medya dosyalarını içe aktarır, düzenler, export veya upload yapar.

## **12.3. Otomasyon güvenlik mekanizmaları**

- Her yeni kanal otomasyonunun başlangıçta kapalı olması.
- Otomatik upload için açık etkinleştirme.
- Dry-run modu.
- Dry-run sırasında hiçbir dış yazma işlemi yapılmaması.
- Eksik medya kaynağında bekleme.
- Eksik hesapta otomatik görevi bloke etme.
- Kanal ayarı değiştiğinde mevcut görevlerin politikasını sessizce değiştirmeme.
- Bekleyen otomasyonları kullanıcıya gösterme.
- Zamanlama çakışmalarını engelleme.
- Uygulama kapalıyken kaçırılan görevleri uzlaştırma.
- Yükleme tamamlanmadan kaynak dosyayı silmeme.
- Private politika ihlalinde işlemi durdurma ve kullanıcıya bildirme.

**Tamamlanma şartı:** Kullanıcı gerekli bağlantıları kurduktan sonra her yayın için manuel olarak aynı işlemleri tekrar etmek zorunda kalmamalı.

# **13. Aşama 10 — Depolama, medya kütüphanesi ve otomatik temizlik**

**Öncelik: P0**

Büyük VOD dosyaları nedeniyle arka planda en önemli sistemlerden biri.

## **13.1. Dosya sınıflandırması**

| Dosya türü                               | Varsayılan davranış    |
| ---------------------------------------- | ---------------------- |
| Orijinal VOD                             | Korunur                |
| Kullanıcı tarafından import edilen medya | Korunur                |
| Nihai export                             | Korunur                |
| Chat arşivi                              | Korunur                |
| Kapak                                    | Proje ile ilişkili     |
| Proxy                                    | Temizlenebilir         |
| Geçici render                            | Temizlenebilir         |
| Başarısız indirme parçası                | Kurtarma durumuna göre |
| Sahipsiz veya belirsiz dosya             | İnceleme bekler        |
| OAuth ve sırlar                          | Ayrı korumalı alan     |

## **13.2. Depolama yönetimi özellikleri**

- Birden fazla depolama dizini.
- Farklı disk seçimi.
- Kullanılan alan analizi.
- Kanal bazlı alan tüketimi.
- Dosya türüne göre alan tüketimi.
- Maksimum depolama limiti.
- Minimum boş disk alanı.
- Büyük dosya işleme.
- Ağ diski kullanılacaksa gerçek uyumluluk testi.
- Aktif projelerin dosyalarının korunması.
- Aktif görevin kullandığı dosyaların kilitlenmesi.
- SHA-256 tabanlı duplicate tespiti.
- Kaynak dosya taşındığında yeniden bağlama.
- Eksik dosya taraması.
- Sahipsiz dosya taraması.
- Veritabanı ve gerçek disk arasındaki farkları raporlama.

## **13.3. Temizlik sistemi**

- Silmeden önce ne kadar alan açılacağını gösterme.
- Geçici dosyalar için zaman bazlı temizlik.
- Proxy cache limiti.
- Hatalı görev dosyalarını inceleme.
- Otomatik orijinal VOD silmeyi varsayılan olarak kapalı tutma.
- Özel saklama politikası etkinleştirildiğinde açık onay.
- Silinecek dosyanın aktif proje tarafından kullanılmadığını doğrulama.
- Sembolik bağlantı, junction ve dizin kaçışı kontrolleri.
- Temizlik sırasında çökme sonrası uzlaştırma.
- Silme işlemlerinin denetim kaydı.

**Tamamlanma şartı:** Uygulama uzun süre çalışırken disk kontrolsüz şekilde dolmamalı ve otomatik temizlik kullanıcının önemli videolarını kaybetmesine yol açmamalı.

# **14. Aşama 11 — Düşük RAM, CPU ve GPU kullanımı**

**Öncelik: P0 — Kullanıcının temel beklentilerinden biri**

Şu ana kadar kısa gerçek testte elde edilen ölçüm:

### **Mevcut FFmpeg kaynak testi**

4 saniyelik sentetik 1080p60 video, aynı H.264/AAC render ayarları

Gözlenen FFmpeg bellek kullanımı

Eco

211.8 MiB

Balanced

261 MiB

Render süresi

Eco

11.59 saniye

Balanced

6.01 saniye

Bu ölçümler doğrudan FFmpeg alt sürecine aittir; tüm uygulamanın toplam RAM tüketimi veya saatler süren VOD testi değildir.

## **14.1. Core optimizasyonu**

- Boştaki Go Core RAM ölçümü.
- Tray RAM ve CPU ölçümü.
- Studio kapalıyken toplam süreç ağacı ölçümü.
- WebView2 açık ve kapalı kullanım karşılaştırması.
- Polling sırasında gereksiz allocation'ların azaltılması.
- Goroutine sızıntısı testi.
- HTTP bağlantı sızıntısı testi.
- SQLite bağlantı yönetimi.
- Sınırlı cache.
- Uzun süreli SSE bağlantı testleri.
- Gereksiz arka plan timer'larının kaldırılması.
- İhtiyaç olmayan frontend bileşenlerini lazy-load etme.

## **14.2. FFmpeg işlem yönetimi**

- Encoder thread sınırı.
- Decoder thread sınırının değerlendirilmesi.
- Filter thread sınırı.
- Maksimum paralel render sayısı.
- Maksimum paralel indirme sayısı.
- Aynı anda çalışan FFmpeg süreçlerinin denetimi.
- Windows process priority.
- Linux nice ve systemd kaynak sınırları.
- İptal sonrası alt süreç temizliği.
- Uzun süre ilerleme üretmeyen render tespiti.
- FFmpeg loglarının sınırlı tutulması.

## **14.3. Kaynak profilleri**

| Profil      | Hedef davranış                                  |
| ----------- | ----------------------------------------------- |
| Eco         | Düşük CPU ve RAM, yavaş çalışabilir             |
| Balanced    | Kalite, hız ve tüketim dengesi                  |
| Performance | Kullanılabilir donanımdan daha fazla yararlanma |
| Custom      | Kullanıcının belirlediği sınırlar               |

İlave ayarlar olarak encoder thread sayısı, eşzamanlı görev sayısı, internet hızı, işlem önceliği ve proxy çözünürlüğü sunulmalı.

Profil değişikliği kaynak kaliteyi otomatik olarak düşürmemeli. Hız ve kalite ayrı ayarlar olmalı.

## **14.4. GPU hızlandırma**

- NVIDIA NVENC capability detection.
- Intel Quick Sync.
- AMD AMF.
- Linux VAAPI.
- Desteklenen donanımlarda decode hızlandırması.
- Uyumlu driver kontrolü.
- Küçük örnek encode ile gerçek yetenek doğrulaması.
- Donanım yoksa yazılımsal fallback.
- Donanım hatasında temiz hata yönetimi.
- Donanım ve yazılım çıktılarının kalite karşılaştırması.
- VRAM ölçümü.
- GPU kullanımının zorunlu olmaması.

FFmpeg'in bir encoder adını listelemesi, o encoder'ın mevcut bilgisayarda gerçekten çalıştığını kanıtlamaz.

## **14.5. Performans hedefleri**

Aşağıdaki değerleri ilk mühendislik hedefi olarak öneriyorum. Bunlar mevcut ölçülmüş sonuç veya garanti değil; gerçek benchmark ile kesinleştirilmeli.

| Ölçüm           | İlk hedef                                           |
| --------------- | --------------------------------------------------- |
| Boştaki Go Core | 100 MiB RAM altında                                 |
| Boştaki tray    | 30 MiB RAM altında                                  |
| Boştaki CPU     | Test makinesinde ortalama %1 civarı veya altında    |
| Eco indirme     | Sabit ve sınırlı bellek                             |
| Uzun VOD işleme | Süre arttıkça RAM'in kontrolsüz artmaması           |
| Arayüz          | Büyük kütüphanelerde takılmadan gezinebilme         |
| Disk kullanımı  | Yapılandırılan sınırların korunması                 |
| İşlem iptali    | Alt süreçlerin kısa ve ölçülebilir sürede kapanması |

## **14.6. Uzun süreli benchmark**

- 30 saniye sentetik test.
- 5 dakika video testi.
- 1 saat eşdeğer iş yükü.
- 6 saat eşdeğer iş yükü.
- Uzun 1080p60 VOD.
- Büyük chat arşivi.
- Birden fazla kanal takibi.
- 24 saat boştaki uygulama testi.
- 72 saat kararlılık testi.
- Disk doluluğu ve ağ kesintisi stresi.
- CPU, RAM, VRAM, disk I/O ve ağ ölçümü.

Disk ve internet kısıtları nedeniyle büyük gerçek dosyalar indirmek yerine öncelikle kısa ve yerel sentetik testler kullanılmalı. Uzun gerçek medya testleri gerekli olduğunda ayrıca kontrollü şekilde yapılmalı.

**Tamamlanma şartı:** Uygulamanın hafif olduğunu söylemek yerine bunu ölçümlerle kanıtlayabilmeliyiz.

# **15. Aşama 12 — Veritabanı altyapısı ve veri bütünlüğü**

**Öncelik: P0**

SQLite mevcut mimari için korunacak. Zorunlu PostgreSQL veya ayrı veritabanı sunucusu eklenmeyecek.

## **15.1. Şema yönetimi**

- Versiyonlu migration sistemi.
- Migration öncesi güvenli yedek.
- Başarısız migration rollback.
- Eski Go sürümlerinden yeni sürüme yükseltme.
- Yeni veritabanı kurulumu.
- Aynı migration'ın tekrar çalıştırılması.
- Geçersiz schema sürümünde güvenli durma.
- Daha yeni veritabanını eski uygulamayla açmayı engelleme.
- Foreign key kontrolleri.
- Unique constraint denetimi.
- Transaction sınırlarının incelenmesi.

Eski Python veritabanının taşınması, mevcut Go veritabanının sürüm yükseltmelerinden ayrı bir konu. `.legacy-local/` ile ilgili mevcut koruma kararı devam edecek.

## **15.2. Performans ve bakım**

- WAL davranışını doğrulama.
- Busy timeout.
- Eşzamanlı okuma/yazma testleri.
- Büyük chat tablolarında index analizi.
- Sayfalama.
- Uygun sorgu planları.
- Veritabanı büyüme analizi.
- Uzun transaction'ları önleme.
- Güvenli checkpoint ve bakım.
- Disk doluyken SQLite davranışı.
- Veritabanı kilitlenmesi ve kurtarma.
- Integrity check.
- Cache ve geçici alan kullanımı.

## **15.3. Veri tipleri**

- Kimlikler precision kaybına uğramamalı.
- Zaman bilgileri kalıcı olarak UTC tutulmalı.
- Kullanıcıya saat dilimine göre gösterilmeli.
- Dosya boyutlarında 64-bit integer kullanılmalı.
- Video zamanlamasında floating-point yuvarlama hataları kontrol edilmeli.
- API üzerinden büyük sayısal kimlikler gerektiğinde decimal string olarak taşınmalı.

## **15.4. Ölçek testleri**

Önerilen sentetik veri test seviyeleri:

| Veri türü       | Test seviyeleri               |
| --------------- | ----------------------------- |
| Görev kayıtları | 1.000 / 10.000 / 100.000      |
| Chat mesajları  | 100.000 / 1 milyon / 5 milyon |
| Medya kayıtları | 100 / 1.000 / 10.000          |
| Kanal kayıtları | 1 / 10 / 50                   |
| Projeler        | 100 / 1.000                   |

Amaç bütün gerçek dosyaları üretmek değil; metadata ve sorgu ölçeğini gerçek medya gerektirmeden sınamak.

# **16. Aşama 13 — PC, sunucu ve hibrit çalışma modeli**

**Öncelik: P1 — V1 kapsamı**

Mevcut koordinatör ve ajan altyapısının gerçek makineler arası medya iş akışına dönüştürülmesi gerekiyor.

## **16.1. PC modu**

**Kullanıcının bilgisayarı**

İndirme

Chat

Düzenleme

Render

Upload

Depolama

İnternet ve yerel depolama dışında ayrı sunucu gerektirmez. Dış webhook özellikleri ayrıca yapılandırılabilir.

## **16.2. Sunucu modu**

**Web paneli**

**Linux sunucu**

Go Core · SQLite · FFmpeg · systemd

Bilgisayar açık olmasa bile sunucudaki görevler devam edebilir.

## **16.3. Hibrit mod**

**Koordinatör**

Yayın takibi · Kuyruk · Merkezi görev yönetimi

Kimliği doğrulanmış TLS

**PC ajanı**

Render / Düzenleme

**Sunucu ajanı**

İndirme / Upload

## **16.4. Ajan özellikleri**

- Ajan kaydı ve tek kullanımlık enrollment.
- Cihaz isimlendirme.
- Ajan online/offline durumu.
- Heartbeat.
- Kullanılabilir CPU/RAM/GPU bilgisi.
- Depolama kapasitesi.
- FFmpeg yetenekleri.
- Desteklenen görev türleri.
- Ajan bazlı görev limiti.
- Ajan bazlı erişim kapsamı.
- Ajan yetkisini iptal etme.
- Kaybolan ajanın görevlerini güvenli şekilde uzlaştırma.
- Uyumlu sürüm ve protokol kontrolü.

## **16.5. Makineler arası medya transferi**

Şu anda ajan üzerinde oluşan medya dosyasının doğrudan koordinatöre aktarılması tam olarak geliştirilmiş değil.

- Global asset kimliği.
- Dosyanın hangi ajan üzerinde bulunduğunu gösterme.
- SHA-256 ile dosya doğrulama.
- Parçalı aktarım.
- Aktarıma kaldığı yerden devam.
- Aktarım hız limiti.
- Yetkili cihazlar arası erişim.
- Hedef diskin boş alan kontrolü.
- Tam aktarım öncesinde dosyayı kullanılabilir işaretlememe.
- Hatalı veya yarım aktarım temizliği.
- Dosya sahipliği ve referans kayıtları.
- Hedef cihaz erişilemezse bekleme.
- Render edilen dosyayı yükleme ajanına aktarabilme.

## **16.6. Uzak görev yürütme**

- Uzak medya probe.
- Uzak indirme.
- Uzak proxy.
- Uzak render.
- Uzak YouTube upload.
- Uzak görev iptali.
- Kaynak ayarlarının ajana uygulanması.
- Dış servis hesabı yetkisinin ajan bazında sınırlandırılması.
- Koordinatör ile ajanın sonuç kayıtlarını uzlaştırma.
- Aynı YouTube upload'ın iki ajan tarafından başlatılmasını engelleme.

## **16.7. Gerçek ortam testleri**

Son iki süreçli Windows testi başarılı; ancak bu henüz iki ayrı fiziksel makine veya gerçek Linux sunucu testi değil.

- Windows → Windows.
- Windows → Linux.
- Linux → Windows.
- LAN bağlantısı.
- Gecikmeli bağlantı.
- Bağlantı kopması.
- Ajanın görev ortasında kapanması.
- Koordinatörün yeniden başlatılması.
- Yetkisi iptal edilmiş ajan.
- Farklı kanal kapsamındaki ajanın erişiminin engellenmesi.

**Tamamlanma şartı:** Kullanıcı sunucuyu yalnızca indirme, bilgisayarı render, başka bir yetkili cihazı yükleme için kullanabilmeli; bunun için verileri elle taşımak zorunda kalmamalı.

# **17. Aşama 14 — Güvenlik ve gizlilik**

**Öncelik: P0 — Release blocker**

Güvenlik çalışmaları en sona bırakılmamalı. Her geliştirme aşamasının kendi güvenlik kontrolleri olmalı.

## **17.1. Kimlik bilgilerinin korunması**

- Windows DPAPI kullanımının gerçek kurulumda doğrulanması.
- Linux anahtar dosyası izinleri.
- Linux şifreli secret storage.
- Plaintext fallback olmaması.
- Token rotation.
- OAuth state ve PKCE.
- OAuth callback doğrulama.
- Tekrar kullanılan callback'lerin reddedilmesi.
- Erişim token'larının loglara girmemesi.
- Refresh token'ların export edilmemesi.
- Hesap kaldırma ve token silme.
- Şifreleme anahtarının kaybedilmesi durumunun açıklanması.
- Uygulama dağıtım paketlerinde sır bulunmaması.

## **17.2. API güvenliği**

Mevcut localhost yönetim API'si kullanıcı makinesindeki yerel süreçlere karşı tam bir kimlik doğrulama sınırı değil. Özellikle sunucu modu için bu konu tamamlanmalı.

- Yönetim oturumu ve kimlik doğrulama.
- Sunucu için ilk yönetici kurulumu.
- Yerel ve uzak erişimi ayrı değerlendirme.
- Güvenli session yönetimi.
- CSRF koruması.
- Origin ve Host doğrulaması.
- CORS sınırları.
- API rate-limit.
- Request body boyut sınırları.
- Ajan API'si ile admin API'sinin izolasyonu.
- SSE erişim kontrolü.
- Yetkisiz medya erişimini engelleme.
- Hassas işlemler için ayrı onay.
- Login ve yetki denetim logları.

## **17.3. Dosya ve ağ güvenliği**

- Path traversal.
- Zip slip.
- Sembolik bağlantı/junction kaçışı.
- Arşiv açma boyut sınırları.
- Dosya formatı doğrulaması.
- Kötü niyetli medya dosyalarına karşı kontrollü FFmpeg süreçleri.
- SSRF koruması.
- Private IP ve loopback kaynaklarına erişimin kontrolü.
- DNS rebinding.
- Redirect doğrulaması.
- Shell injection.
- FFmpeg argüman ve filter injection.
- ASS subtitle injection.
- Chat ve metadata kaynaklı XSS.
- Güvensiz dosya uzantıları ve MIME tipleri.

## **17.4. Gizlilik kontrolleri**

- Chat verileri için saklama politikası.
- İstenirse arşiv dışa aktarımı.
- Kullanıcı tanımlı veri temizliği.
- Hassas logların maskelenmesi.
- Destek raporlarında token, kişisel dosya yolu ve özel URL'lerin çıkarılması.
- Telemetri varsayılan olarak kapalı veya açık opt-in.
- Gizlilik belgesi.
- Haricî servislere gönderilen verilerin açıklanması.

## **17.5. Bağımsız güvenlik denetimi**

Go, npm, masaüstü, installer, medya işleme, OAuth, uzak erişim ve güncelleme mekanizmalarının ayrı ayrı incelenmesi gerekiyor.

- Go bağımlılık taraması.
- npm bağımlılık taraması.
- Kaynak kod güvenlik taraması.
- Secret taraması.
- Fuzz testleri.
- Race detection.
- API kötü girdi testleri.
- Bağımsız kod incelemesi.
- Bulunan açıkların önem derecesine göre düzeltilmesi.
- Düzeltmeler için regresyon testi.

**Tamamlanma şartı:** Çözülmemiş kritik güvenlik açığı veya yetkisiz dış işlem riski bulunan sürüm V1.0 olarak yayımlanmamalı.

# **18. Aşama 15 — Yedekleme ve felaket kurtarma**

**Öncelik: P0**

Çevrimdışı temel backup/restore aracı mevcut. Operasyonel kullanımı geliştirilmelidir.

## **18.1. Yedekleme sistemi**

- Veritabanı yedekleme.
- Chat veritabanı yedekleme.
- Proje dosyaları.
- Kapak ve chat şablonları.
- Kanal otomasyon ayarları.
- Medya metadata.
- İsteğe bağlı orijinal medya yedeği.
- Büyük yedekleri streaming olarak oluşturma.
- Yedek manifesti.
- SHA-256 bütünlük doğrulaması.
- Yedek şifreleme.
- Otomatik yedekleme zamanlaması.
- Maksimum yedek sayısı.
- Başarısız yedekleme bildirimi.

## **18.2. Restore sistemi**

- Boş veri dizinine geri yükleme.
- Mevcut kullanıcı verilerinin üzerine izinsiz yazmama.
- Şema uyumluluğu.
- Eksik veya bozuk yedeği reddetme.
- Eksik medya dosyalarını raporlama.
- Geri yükleme sonrasında otomasyonun varsayılan olarak duraklatılması.
- Eski upload görevlerini körlemesine yeniden başlatmama.
- OAuth hesaplarının güvenli yeniden bağlantısı.
- Geri yüklenen kaynakların doğrulanması.
- Kullanıcıya sonuç raporu.

## **18.3. Felaket senaryoları**

Elektrik kesintisi, ani uygulama çökmesi, bozuk SQLite dosyası, silinen medya dosyası, kaybolan Linux ajanı, başarısız uygulama güncellemesi ve kaybedilen kimlik bilgileri için gerçek kurtarma senaryoları hazırlanmalı.

**Tamamlanma şartı:** Kullanıcı tek bir disk veya uygulama hatası nedeniyle bütün proje ve arşiv geçmişini kaybetmemeli.

# **19. Aşama 16 — Windows EXE, tray ve kolay kurulum**

**Öncelik: P0 — GitHub dağıtımı için kritik**

Windows setup EXE'si mevcut. Ancak gerçekten temiz Windows ortamına kurulum, yükseltme ve kaldırma süreçleri henüz tam doğrulanmış değil.

## **19.1. Kurulum sihirbazı**

- Windows sürümü kontrolü.
- Kullanıcı veya sistem bazlı kurulum politikasının belirlenmesi.
- Yönetici yetkisi gerektirmeyen varsayılan kurulum.
- Kurulum dizini seçme.
- Medya depolama dizini seçme.
- Boş alan kontrolü.
- FFmpeg kontrolü.
- FFprobe kontrolü.
- WebView2 kontrolü.
- Gerekli bileşenler eksikse açıklayıcı yardım.
- İzinli otomatik bağımlılık kurulumu seçeneği.
- İndirilen bağımlılıklar için sürüm ve bütünlük kontrolü.
- Masaüstü kısayolu.
- Başlat menüsü kısayolu.
- Uygulamayı kurulum sonunda açma seçeneği.
- Kurulum logu.
- Türkçe ve İngilizce.

FFmpeg'i otomatik paketlemek veya indirmek kolaylık sağlar; ancak lisanslar, dağıtım şartları ve kaynak doğrulaması tamamlanmadan rastgele binary dağıtılmamalı.

## **19.2. İlk açılış sihirbazı**

### **Hedef ilk kurulum deneyimi**

1. **Dil seçimi**Türkçe / English
2. **Çalışma modu**PC / Sunucu / Hibrit
3. **Sistem kontrolü**FFmpeg, depolama, ağ
4. **Kick bağlantısı**API bilgileri ve kanal doğrulaması
5. **YouTube bağlantısı**OAuth ve hedef kanal doğrulaması
6. **Kaynak profili**Eco / Balanced / Performance
7. **Güvenli test**Gerçek yükleme olmadan bağlantı kontrolü
8. **Studio hazır**Otomasyon açıkça etkinleştirilir

Kullanıcı Kick veya YouTube bağlantısını atlayarak yalnızca video editörü olarak da uygulamayı kullanabilmeli.

## **19.3. Windows tray**

- Studio aç.
- Web panelini aç.
- Aktif görev sayısını göster.
- Kuyruğu duraklat.
- Kuyruğu devam ettir.
- İndirme ve yükleme hızını göster.
- Görev tamamlanma bildirimi.
- Disk doluluk bildirimi.
- Hesap bağlantı hatası.
- Arka planda çalışma.
- Windows başlangıcında açılma seçeneği.
- Aynı uygulamayı iki kere başlatmayı önleme.
- Core durduğunda güvenli yeniden başlatma.
- Tamamen çıkış yaparken aktif görev uyarısı.
- Windows kapanışında kontrollü kapanma.

## **19.4. Kurulum yaşam döngüsü testleri**

| Senaryo                            | Kabul şartı                                   |
| ---------------------------------- | --------------------------------------------- |
| Temiz Windows kurulumu             | Çalıştırılabilir Studio                       |
| Eksik WebView2                     | Rehber veya tarayıcı fallback                 |
| Eksik FFmpeg                       | Açık uyarı ve kolay kurulum                   |
| Türkçe karakterli kullanıcı dizini | Sorunsuz çalışma                              |
| Boşluklu dosya yolu                | Sorunsuz çalışma                              |
| Uygulama yükseltme                 | Veriler korunur                               |
| Başarısız yükseltme                | Kurtarma mümkün                               |
| Kaldırma                           | Uygulama temiz kaldırılır                     |
| Kullanıcı verileri                 | Açık onay olmadan silinmez                    |
| Windows yeniden başlatma           | Seçilen autostart davranışı                   |
| Studio kapatılması                 | Core, tercih edilen şekilde arka planda kalır |

Mevcut WebView2 kapanış testinde görülen 1412 sınıf kaldırma uyarısı ayrıca incelenmeli. Testi başarısız yapmamış olsa da nihai yaşam döngüsü doğrulamasında açıklığa kavuşturulmalı.

**Tamamlanma şartı:** Kullanıcı setup EXE'sini indirip birkaç anlaşılır adımla uygulamayı kurabilmeli. Node.js, Go veya programlama bilgisi zorunlu olmamalı.

# **20. Aşama 17 — Linux sunucu kurulumu**

**Öncelik: P1**

- Gerçek Linux amd64 runtime testi.
- Ubuntu ve Debian gibi hedef dağıtımların belirlenmesi.
- ARM64 build desteğinin değerlendirilmesi.
- Native Go binary.
- FFmpeg bağımlılık kontrolü.
- Ayrı, düşük yetkili servis kullanıcısı.
- systemd servis kurulumu.
- Restart politikası.
- Otomatik başlangıç.
- Güvenli Linux secret storage.
- Kalıcı data directory.
- Dosya izinleri.
- Log rotation.
- Disk mount ve izin kontrolleri.
- Headless yapılandırma.
- Yönetim paneline güvenli erişim.
- HTTPS/reverse proxy yapılandırma rehberi.
- Ajan kurulumu.
- Linux yükseltme ve kaldırma.
- systemd kaynak sınırları.
- Çökme sonrası yeniden başlatma ve görev kurtarma.

Docker dağıtımı yararlı olabilir ancak V1.0'da zorunlu olmayacak. Native Linux kurulumu temel desteklenen yöntem olarak korunmalı. Docker ancak medya, depolama, FFmpeg ve donanım erişimi testleriyle güvenilir hale getirilebiliyorsa eklenmeli.

# **21. Aşama 18 — Güncelleme, rollback ve sürüm yönetimi**

**Öncelik: P0 — Genel dağıtımdan önce**

İmzalı paket doğrulama altyapısı mevcut. Otomatik güncelleme yaşam döngüsü henüz yok.

## **21.1. Güncelleme sistemi**

- Mevcut sürümü tespit etme.
- GitHub release üzerinden sürüm bilgisi.
- Stable ve development kanallarını ayırma.
- Güncelleme manifesti.
- İmzalı manifest.
- Güvenilir imza anahtarı.
- Dosya hash kontrolü.
- Platform ve mimari kontrolü.
- Geçersiz veya değiştirilmiş paketi reddetme.
- Güvensiz downgrade'i önleme.
- Yeni sürümü kontrollü indirme.
- İndirmeye devam etme.
- Güncelleme öncesi yedek.
- Aktif görevleri güvenli duruma getirme.
- Uygulama binary'lerini güvenli değiştirme.
- Güncelleme sonrası health check.
- Başarısız güncellemede uyumlu geri dönüş.
- Schema değişiminde veri kaybetmeden rollback politikası.
- Güncellemeyi erteleme seçeneği.
- Sürüm notları.

## **21.2. İmzalama**

Burada iki farklı işlem bulunuyor:

| İşlem                 | Amaç                                                |
| --------------------- | --------------------------------------------------- |
| Manifest/paket imzası | İndirilen güncellemenin güvenilirliğini doğrulamak  |
| Windows Authenticode  | EXE'nin yayımlayıcı kimliğini Windows'a doğrulatmak |

Paket imzalama için mevcut Ed25519 yaklaşımı devam edebilir. Authenticode sertifikasının ücretsiz elde edilebilmesi garanti değil. Maliyet oluşacaksa kullanıcıdan habersiz ücretli hizmet satın alınmamalı.

Unsigned dağıtım seçeneği değerlendirilirse bu durum kullanıcılardan gizlenmemeli.

# **22. Aşama 19 — Arayüz altyapısı ve başka IDE'ye tasarım devri**

**Öncelik: P1**

Senin özellikle istediğin gibi nihai tasarımı başka IDE'de yaptırabilirsin. Ancak orada tasarım yapılabilmesi için bizim işlevsel altyapıyı tamamlamamız gerekiyor.

## **22.1. Tamamlanması gereken ekranlar**

| Ekran             | Görevi                           |
| ----------------- | -------------------------------- |
| Dashboard         | Sistem özeti                     |
| Kanallar          | Kick kanal yönetimi              |
| VOD kütüphanesi   | İndirilen ve keşfedilen kayıtlar |
| İndirmeler        | Download queue                   |
| Upload            | YouTube görevleri                |
| Video Studio      | Gelişmiş timeline                |
| Chat Studio       | Sohbet arşivi ve görünüm editörü |
| Thumbnail Studio  | Kapak tasarımı                   |
| YouTube Studio    | Hesap, video, playlist           |
| Otomasyon         | Kanal profilleri                 |
| Görevler          | Tüm görevlerin detayları         |
| Depolama          | Dosyalar ve alan yönetimi        |
| Kaynak yönetimi   | CPU/RAM/GPU profilleri           |
| Ajanlar           | PC/sunucu/hibrit cihazlar        |
| Sistem sağlığı    | Teşhis ve hatalar                |
| Yedekleme         | Backup/restore                   |
| Güncellemeler     | Sürüm yönetimi                   |
| Ayarlar           | Genel yapılandırma               |
| Kurulum sihirbazı | İlk kullanıcı deneyimi           |

## **22.2. Ortak frontend altyapısı**

- API istemcisinin merkezi olması.
- Typed API modelleri.
- API sözleşmelerinin OpenAPI ile eşleşmesi.
- Ortak hata yönetimi.
- Loading durumları.
- Empty state.
- Offline durumu.
- SSE bağlantısının otomatik kurtarılması.
- Event kaybından sonra gerçek durumun tekrar sorgulanması.
- Toast ve bildirim sistemi.
- Geri alınabilir işlemler.
- Hassas işlemler için onay.
- Form doğrulama.
- Büyük tablolarda sayfalama veya virtualization.
- Türkçe/İngilizce çeviri altyapısı.
- Klavye erişilebilirliği.
- Ekran okuyucu uyumluluğu.
- Küçük ekran ve farklı DPI testleri.
- Light/dark theme altyapısı.
- Demo modunun gerçek verileri değiştirememesi.

## **22.3. Tasarım devri paketi**

Başka IDE'ye aşağıdaki bilgileri verebilmeliyiz:

- Tam ekran listesi ve ekranların görevleri.
- Kullanıcı akışları.
- OpenAPI sözleşmesi.
- TypeScript veri modelleri.
- Örnek API yanıtları.
- Gerçek hesaba ihtiyaç duymayan demo verileri.
- Component yapısı.
- Renk ve tipografi değişkenleri.
- Durum, hata ve yetkilendirme kuralları.
- Değiştirilemez güvenlik davranışları.
- Frontend E2E testleri.

**Tamamlanma şartı:** Tasarım değiştirilirken çekirdek, video motoru, OAuth, görev kuyruğu ve depolama yeniden yazılmamalı.

# **23. Aşama 20 — Loglama, izleme ve hata teşhisi**

**Öncelik: P1**

Kullanıcı bir sorun yaşadığında ne olduğunu anlamak için veritabanını açmak veya kod okumak zorunda kalmamalı.

## **23.1. Yapılandırılmış loglar**

Her önemli olay uygun olduğu ölçüde zaman, seviye, bileşen, görev ID, kanal ID, ajan ID, correlation ID, hata kodu ve işlem süresi içermeli.

- Debug/info/warn/error seviyeleri.
- Log rotation.
- Maksimum log dosya boyutu.
- Gizli veri maskelenmesi.
- Uzun FFmpeg çıktılarının sınırlanması.
- API hatalarının sınıflandırılması.
- Son başarılı işlem.
- Son başarısız işlem.
- Retry durumu.
- Görev geçmişi.
- Uzak ajan hata kayıtlarının erişim kontrolü.

## **23.2. Sistem sağlık paneli**

- Core durumu.
- Veritabanı erişimi.
- FFmpeg ve FFprobe durumu.
- Disk boş alanı.
- CPU kullanımı.
- RAM kullanımı.
- Aktif alt süreçler.
- İnternet transfer hızı.
- Kick API durumu.
- Webhook son teslimat zamanı.
- Chat coverage.
- YouTube OAuth durumu.
- API kota uyarıları.
- Uzak ajan durumları.
- Son yedekleme.
- Mevcut uygulama sürümü.

## **23.3. Destek raporu**

Tek tıkla dışa aktarılabilecek, hassas verileri temizlenmiş bir teşhis paketi hazırlanmalı. Uygulama sürümü, işletim sistemi, FFmpeg bilgisi, hata geçmişi, görev durumları ve anonimleştirilmiş yapılandırma bilgilerini içerebilir.

OAuth token, secret, özel medya bağlantıları ve chat mesajlarının içeriği varsayılan destek raporuna eklenmemeli.

# **24. Aşama 21 — GitHub ve CI/CD altyapısı**

**Öncelik: P0 — Genel dağıtım öncesi**

Şu anda Windows ve Linux için CI tanımı bulunuyor. Bunun gerçek, tekrar üretilebilir bir release hattı haline getirilmesi gerekiyor.

## **24.1. Otomatik kontroller**

- Go format kontrolü.
- `go test ./...`
- `go vet ./...`
- Desteklenen ortamda race detection.
- Go mod verify.
- Bağımlılık bütünlük kontrolü.
- Desktop module testleri.
- Svelte check.
- TypeScript kontrolü.
- npm test.
- Frontend production build.
- Gerçek FFmpeg testleri.
- Browser E2E.
- API sözleşme doğrulaması.
- Windows portable build.
- Windows installer build.
- Linux native build.
- Güvenlik taraması.
- Secret taraması.
- Paket hash doğrulaması.

## **24.2. Release pipeline**

İncelenmiş kaynak kod

Otomatik testler

Güvenlik kontrolleri

Windows ve Linux build

Paket bütünlüğü ve smoke test

İmzalı release manifesti

Onaylı GitHub Release

- Sabit Go ve Node sürümleri.
- Sabit lockfile.
- Build komutlarının dokümantasyonu.
- SBOM.
- Lisans bildirimleri.
- SHA-256 dosyaları.
- Sürüm notları.
- Paketlerin eski sürümlerin üzerine yazılmaması.
- Git commit ile artifact bağlantısı.
- Build kanıtlarının saklanması.
- GitHub Release sayfası.
- Otomatik güncelleme manifesti.

Mevcut private GitHub reposu: [whiteexcellent/vod-automation](https://github.com/whiteexcellent/vod-automation?utm_source=chatgpt.com).

Repo herkese açık hale getirilmeden önce secret taraması, lisans seçimi, kişisel verilerin temizlenmesi ve yayınlama yetkisi doğrulanmalı. GitHub Actions veya diğer servislerde zorunlu ücretli altyapı bağımlılığı oluşturulmamalı.

# **25. Aşama 22 — Dokümantasyon ve kullanım kolaylığı**

**Öncelik: P1**

GitHub'da paylaşacağımız uygulamanın README dosyası yalnızca geliştiricilere yönelik olmamalı.

## **25.1. Normal kullanıcı rehberleri**

- Windows kurulum rehberi.
- İlk açılış rehberi.
- Kick Developer API kurulumu.
- Google Cloud ve YouTube OAuth kurulumu.
- Kanal ekleme.
- İlk VOD import.
- İzinli otomatik VOD kaynağı kurulumu.
- Chat kaydı ve import.
- Video editörü kullanımı.
- Kapak oluşturma.
- YouTube yükleme.
- Otomasyon profili oluşturma.
- Proxy kullanımı.
- Disk alanı yönetimi.
- Düşük kaynak profilleri.
- Yedekleme.
- Uygulama güncelleme.
- Sık karşılaşılan hata ve çözümler.

## **25.2. Sunucu rehberleri**

- Linux kurulum.
- systemd.
- Reverse proxy.
- HTTPS.
- Güvenli yönetim erişimi.
- Webhook relay.
- Ajan kaydı.
- Hibrit çalışma.
- Disk mount.
- Yedekleme ve kurtarma.

## **25.3. Geliştirici rehberleri**

- Mimari.
- Modül sorumlulukları.
- API sözleşmesi.
- Veritabanı migration.
- Görev motoru.
- Media adapter geliştirme.
- Yeni sağlayıcı entegrasyonu.
- Frontend tema ve tasarım geliştirme.
- Test fixture oluşturma.
- Release hazırlama.
- Güvenlik kuralları.
- Ajan protokolü.
- Başka IDE'ye devir.

Türkçe ve İngilizce temel dokümantasyon hazır olmalı. Kullanıcıya özel API anahtarları örnek dosyalara konulmamalı.

# **26. Aşama 23 — Eksiksiz test ve kalite güvence sistemi**

**Öncelik: P0 — Sürekli yürütülecek**

Bu aşamayı en sona kadar bekletmeyeceğiz. Her modül geliştirilirken testleri de eklenecek.

## **26.1. Test matrisi**

| Test kategorisi | Kapsam                            |
| --------------- | --------------------------------- |
| Unit            | Fonksiyon ve iş kuralları         |
| Integration     | Go, SQLite, FFmpeg                |
| API contract    | Frontend-backend uyumu            |
| E2E             | Gerçek tarayıcıda kullanıcı akışı |
| Native desktop  | Wails/WebView2                    |
| Tray            | Arka plan ve lifecycle            |
| Installer       | Kurulum/yükseltme/kaldırma        |
| Provider mock   | Kick ve Google hata senaryoları   |
| Real provider   | Yetkili canlı hesaplar            |
| Fault injection | Ağ, disk, çökme                   |
| Security        | Yetkilendirme ve kötü girdiler    |
| Performance     | CPU/RAM/GPU ve disk               |
| Soak            | Uzun süreli kararlılık            |
| Compatibility   | İşletim sistemi ve codec          |
| Recovery        | Backup/restore                    |
| Remote          | Ajan, TLS, transfer               |
| Release         | Paket, hash, imza                 |

## **26.2. Uçtan uca kullanıcı senaryoları**

**Senaryo A — Normal Windows kullanıcısı:** EXE kurulur, gerekli bileşenler doğrulanır, Kick ve YouTube kurulumu yapılır, izinli medya kaynağı eklenir, VOD düzenlenir, kapak oluşturulur ve video private yüklenir.

**Senaryo B — Düşük donanımlı bilgisayar:** Eco profili seçilir, büyük VOD için proxy oluşturulur, video düzenlenir, gerçek kaynak üzerinden yüksek kaliteli çıktı alınır ve sistemin RAM tüketimi ölçülür.

**Senaryo C — İnternet kesintisi:** İndirme ve upload sırasında bağlantı kesilir, uygulama yeniden başlatılır, kayıtların korunduğu ve duplicate upload yapılmadığı doğrulanır.

**Senaryo D — Disk dolması:** Görev bekleme durumuna geçer, kullanıcı disk alanı açar, işlem kontrollü şekilde devam eder.

**Senaryo E — Hibrit kullanım:** Sunucu izinli VOD'u indirir, PC'ye aktarır, PC render yapar, çıktı yetkili upload ajanına iletilir, tüm süreç merkezi panelden görülür.

**Senaryo F — Güncelleme:** Eski Go sürümü kurulur, örnek projeler oluşturulur, yeni sürüme geçilir; medya, chat, ayarlar ve proje geçmişi korunur.

**Senaryo G — Felaket kurtarma:** Bir yedek oluşturulur, izole yeni veri dizinine restore edilir, geçmiş kayıtlar doğrulanır ve otomatik görevlerin kontrolsüz başlamadığı kontrol edilir.

## **26.3. Hata enjeksiyonları**

- HTTP 401, 403, 404, 429 ve 5xx.
- Bağlantının ortada kesilmesi.
- Yanlış veya eksik response.
- Geçersiz JSON.
- Eski OAuth token.
- Süresi dolmuş upload session.
- Disk yazma hatası.
- Dolu disk.
- Veritabanı kilidi.
- Bozuk medya.
- FFmpeg çökmesi.
- FFmpeg timeout.
- Uygulamanın zorla kapatılması.
- Saat değişikliği.
- Ajan bağlantısının kaybı.
- Duplicate webhook.
- Aynı göreve eşzamanlı istek.
- Eksik kapak ve font dosyaları.

## **26.4. Testlerin gerçeklik şartı**

Mock test başarısı canlı servis başarısı sayılmayacak. Cross-build başarısı Linux runtime başarısı sayılmayacak. Installer'ın üretilmesi kurulum başarısı sayılmayacak. Dört saniyelik video testi altı saatlik VOD performansı sayılmayacak.

Bu ayrım final raporda özellikle korunacak.
