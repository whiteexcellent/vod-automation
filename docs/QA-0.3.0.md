# Doğrulama raporu — VOD Automation Studio 0.3.0

Tarih: **5 Aralık 2026**, Türkiye saati. Birleşik kontrol 21:44:53'te başladı; son odaklı durum kontrolü 21:47:02'de tamamlandı. Gerçek uygulama taraması 21:47:51'de kaydedildi.

## Sonuç

Kod, `C:\Users\zulak\Downloads\vod-automation` içindeki bağımsız repoda güncellendi. Kanal bağlantısından arşiv keşfi ve otomatik kuyruk, kalıcı kanal ayarları, panel kataloğu, otomatik disk bekleme ve yükleme öncesi dosya bütünlüğü birlikte doğrulandı.

Çalışan gerçek uygulama `https://kick.com/jantoo` bağlantısından **19 erişilebilir VOD** buldu. Hepsi kalıcı bir kuyruk işiyle eşleştirildi; keşif listesinde kuyruğa aktarılmayı bekleyen aday kalmadı. İlk kayıt tarihi 6 Kasım, son kayıt tarihi 4 Aralık 2026. Bu, sağlayıcının erişime sunduğu listedir; kanalın silinmiş veya bütün tarihsel arşivi değildir.

Son kuyruk kontrolünde **19 işin tamamı `waiting_space`**, deneme sayıları **0** ve engellenmiş/başarısız iş sayısı **0** idi. Yaklaşık **13,25 GB** boş alan vardı. Mevcut kaynak tahminleri, hazırlanmış kopya ve 5 GB payla tek iş için gerekli boş alan **19,07–99,02 GB** aralığındaydı. Medya indirme ön kontrolü çalıştı: gerçek iş klasörlerinde MP4/TS/MKV/WebM/part dosyası ve medya baytı oluşmadı. Gerçek YouTube hesabı bağlanmadı; video yüklenmedi.

## Doğrulama tablosu

| Doğrulama | Sonuç | Kapsam |
| --- | --- | --- |
| Python paketi | **201 test; 199 başarılı, 2 atlandı** | SQLite, gerçek yerel HTTP, aktarım, kaynak/hesap doğrulaması, yeniden başlatma, gerçek küçük FFmpeg örnekleri ve kontrollü dış servis yanıtları |
| Panel mantığı | **31 kontrol başarılı** | Kanal/VOD bağlantıları, kalıcı ayar önceliği, güvenli metin, kuyruk/disk durumları, oturum ve hata davranışı |
| Gerçek Chrome | **34 kontrol başarılı** | Masaüstü/mobil, kanal kaydı ve tarama, arşiv kataloğu, ağ hatasında listeyi koruma, kapalı takip, disk bekleme, inceleme, Shorts seçimi ve önizleme |
| Son durum düzeltmesi | **19 ilgili Python testi + 31 mantık + 34 Chrome kontrolü başarılı** | Beklenmedik tarama hatası eski başarılı sağlık bilgisiyle gizlenmiyor |
| Yerel kalite karşılaştırması | **Başarılı** | 59,94 FPS sentetik kaynağın çözümlenen bütün kareleri hazırlanan MP4 ile eşleşti |
| Gerçek kanal taraması | **19 / 19 VOD işe bağlı** | Kanal ayarı API'den kaydedildi; mevcut arşiv içeri alındı; v1 başlangıç kaydı geçişi kullanıldı |
| Gerçek disk beklemesi | **19 / 19 iş otomatik beklemede** | Yetersiz alan medya indirilmeden saptandı, denemeler tüketilmedi |
| Yerel sunucu | **Başarılı** | `/health` 200, yetkisiz `/api/status` 401, admin durum isteği 200, kanal kaydı 202 |

İki atlanan test:

- `test_symbolic_link_outputs_are_rejected_when_supported`
- `test_reset_never_touches_renamed_final_or_outside_file`

Sebep, bu Windows hesabında sembolik bağlantı oluşturma yetkisi bulunmaması. Diğer dosya yolu, içerik bütünlüğü ve aktarım kontrolleri çalıştı.

## Ortam ve tekrar çalıştırma

- Windows 11, yapı 26300; Python 3.12.10, yerel `.venv`.
- FFmpeg/ffprobe 9.1.
- yt-dlp 2026.11.23, normal HTTPS taşıması.
- Playwright 1.65.2 ve kurulu Google Chrome; kişisel tarayıcı profili kullanılmadı.

```bat
.venv\Scripts\python.exe -X utf8 tools\verify.py --browser
```

Birleşik komut çıkışı **0**. Python testlerinin kendi ölçtüğü süre 50,278 saniye; süreç dahil 52,703 saniye. Mantık kontrolü 0,282 saniye; Chrome 17,187 saniye. Son dar durum düzeltmesinden sonra yalnızca etkilenen kanal ve panel kontrolleri yeniden çalıştırıldı; sonuçlar aynı raporun `followup_checks` alanında saklandı.

`docs/QA_REPORT.json`, komutları, ham test sonuçlarını, süreleri ve gerçek uygulama gözlemini içerir. Mantık ve tarayıcı kontrolleri artık ayrı aşamalar olarak çalıştırılır ve ayrı raporlanır.

## Kanal ve kuyruk davranışı

Ana giriş kanal bağlantısıdır; VOD bağlantılarını tek tek bulmak gerekmez. Panel ayarları SQLite içinde kalır. Ayar kaydetme ve elle tarama istekleri HTTP bağlantısını Kick yanıtı boyunca açık tutmaz; arka plan tarayıcısı işi yürütür. Tarama sürerken başka kanal kaydedilmesi yeni isteği kaybettirmez. Her kanalın keşif listesi ve kaldığı yer ayrı korunur.

Varsayılan katalog sınırı 200, ayarlanabilir aralık 1–500'dür. Her taramadaki 10 iş ekleme sınırı keşif sınırından ayrıdır. Örneğin 200 kayıt önce kalıcı keşfe yazılır; kuyruğa henüz geçmeyenler yeniden başlatmada kaybolmaz. Aynı VOD kimliği yeni iş oluşturmaz. Eski başlangıç kaydında atlanmış erişilebilir kayıtlar, mevcut arşiv alma açılınca işlenebilir; önceki veya tamamlanmış işler yeniden açılmaz.

Katalog açıkça `coverage=provider_listing`, `history_complete=false` kullanır. Kurulu Kick VOD adaptörü tek sağlayıcı liste yanıtını tüketir; doğrulanmış bir tarihsel sayfalama sözleşmesi yoktur. `truncated=false`, yalnızca bizim sınırımız nedeniyle listenin kesilmediğini anlatır.

Geçici tarama hatasında son sağlam katalog korunur. Daha önce kalıcı kaydedilmiş adaylar kullanılabilir. Katalog kaydının kendisi okunamazsa API kontrollü hata döndürür; panel bunu başarılı boş arşiv gibi göstermez. Kanal değişirken eski kanalın taraması yeni kanal için çalışıyor etiketi oluşturmaz.

## Disk ve bütünlük

Disk bekleme, kaynak hazırlama/yükleme aşamasını ve mevcut sonuçları korur. Ağ hatası deneme sayısını tüketmez. Varsayılan sunucu disk kontrolü 60 saniyede bir çalışır; her işin bekleme denemesi en erken kendi `next_at` zamanında yapılır. Yeterli alan varsa iş otomatik sıraya alınır ve aşama ön kontrolü yeniden uygulanır.

Doğrulanmış ENOSPC/Windows disk dolu hataları ve FFmpeg'in açık alan yok hatası da beklemeye dönüştürülür. Bilinmeyen I/O veya decode hataları disk dolu varsayılmaz. Gerçek disk dolmasında toplam çıktı boyutu bilinemiyorsa önce yeni alan ve ayrılmış pay aranır; sonraki aşama yine kendi ihtiyacını hesaplar.

Kaynak önbelleği ve hazırlanmış VOD dosyası SHA-256 ile doğrulanır. Shorts için kaynak, video ve ASS altyazı birbirine bağlı manifest kullanır. Aynı dosya boyutu ve tarih korunarak içerik bozulması testlerde yakalandı. Bütün hazırlanmış VOD'lar ve seçilen Shorts, ilk YouTube istemcisi oluşturulmadan önce kontrol edilir.

Manifest oluşmadan kalan final dosyalar ve eski hash'siz manifestler otomatik güvenilir sayılmaz; mevcut baytlar korunur ve inceleme için durulur. Bu, her kesintinin kendiliğinden onarılacağı anlamına gelmez. Hiçbir özgün video otomatik silinmez veya yer kazanmak için kalitesi düşürülmez.

İşleyicinin terminal veritabanı yazısı hata verirse dış döngü, tek işlem kilidini koruyarak yarım kalmış `running` kaydını sonraki işten önce geri alır. Kick API hatası, ayrı YouTube işlenme kontrolünü durdurmaz.

## Görüntü kalitesi ve içerik testleri

Uyumlu uzun VOD görüntüsü yeniden kodlanmadan taşınır. Çözünürlük/FPS farkı kalite kapısında yakalanır. Yeniden kodlama gerektiğinde varsayılan koruma politikası işi durdurur; açık uyumluluk seçeneği ayrıca vardır. Bu yerel garanti, Kick'in zaten sıkıştırdığı görüntüde kaybolmuş ayrıntıyı geri getirmez ve YouTube oynatıcısının nihai görüntüsünü tek başına doğrulamaz.

Gerçek örnek metadata: `https://kick.com/jantoo/videos/01a1bc5a-50f0-7c46-bf5a-c23a3b1cacc1`; 8.799 saniye, 1920×1080/60 FPS, H.264/AAC, manifest toplam bit hızı yaklaşık 5,56 Mbps. Kaynak tahmini 6.115.704.254 bayt; bu kurulumda yaklaşık 19,07 GB boş alan gerekir. Manifest bit hızı tam dosyadan ölçülmüş ortalama değildir. Ayrıntılar `docs/QUALITY.md` içindedir.

Gerçek küçük FFmpeg örnekleri Windows sürücü harfi, Türkçe karakter, boşluk ve kesme işareti içeren yollarda; VOD bölme, kapak, dikey altyazı ve önbellek davranışıyla test edildi. Whisper için kontrollü test yanıtları kullanıldı; gerçek modelin RP konuşmalarını çözümleme ve olay seçme kalitesi değerlendirilmedi.

Tarayıcı testleri ayrı bir yerel test API'si ve yapay kayıtlar kullanır. Birleşik koşunun `data/panel-qa-Cmf2xN/desktop.png` ve `mobile.png` görüntüleri görsel olarak incelendi. Son odaklı koşu `data/panel-qa-B63sGW` altında aynı görünüm kontrollerini geçti. Bu örnek ekrandaki yüklenmiş video durumları gerçek hesap yüklemeleri değildir; gerçek uygulama ayrıca yukarıdaki HTTP ve jantoo taramasıyla kontrol edildi.

## Hâlâ doğrulanması gerekenler

- Saatlerce uzun gerçek bir Kick VOD'un bütün medya parçalarının indirilmesi ve gerçek ağ kesintisinden devamı.
- Yetkili YouTube OAuth, `@imjanto` ile resmî kanal kimliği eşleşmesi ve gerçek küçük private yükleme.
- YouTube'da hedef çözünürlük hazır olduktan sonra aynı sahnenin kaynak/yerel çıktı/hedef karşılaştırması.
- Gerçek RP sesiyle Whisper ve aday Shorts seçiminin editoryal kalitesi.
- İsteğe bağlı yayıncı OBS ajanı ve resmî Kick webhook teslimi.
- Günlerce kullanım ve çok sayıda uzun VOD altında disk/CPU/aktarım yükü.

## Kullanım durumu

Sunucu `http://127.0.0.1:8787` adresinde açıldı. Kick hedefi `jantoo`, YouTube handle hedefi `@imjanto`. Otomatik takip ve mevcut arşiv alma açık; kontrol aralığı 300 saniye, katalog sınırı 200. `dry_run=true`, görünürlük `private`, kalite politikası `preserve`. Disk alanı açılınca hazırlama devam edebilir; YouTube hesap bağlantısı ve kitle ayarı tamamlanmadan gerçek yükleme hazır değildir.

Başlatma `START_PANEL.bat` ile yapılır; bu sürüm Windows başlangıç servisi kurmaz. Program kapalıyken periyodik kontrol çalışmaz. Bu rapor geliştirme sürümünün doğrulanan kapsamını gösterir; uçtan uca üretim tamamlandı iddiası değildir.
