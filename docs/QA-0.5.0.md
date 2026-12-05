# Doğrulama raporu — VOD Automation Studio 0.5.0

Tarih: **6 Aralık 2026**, Europe/Istanbul. Bulut kontrolü **01:50:38**'de (`2026-12-05T22:50:38.963365+00:00`), Windows kontrolü **01:51:55**'te (`2026-12-05T22:51:55Z`) başladı.

## Sonuç ve kurulum durumu

0.5 adayı; tamamlanan herkese açık Kick VOD'unu otomatik keşfetme, seçilen başlık/kapakla YouTube'a **Gizli (`private`)** yükleme ve kesintilerde aynı video kimliğiyle devam etme gereksinimleri için genişletildi. Hedef kaynak `jantoo`, hedef YouTube kanalı `@imjanto`dur. Hesabın gerçekten bağlandığı veya uzun VOD aktarımının doğrulandığı iddia edilmez.

Windows çalışma alanı bağlantısı geri geldi ve kaynak/panel değişiklikleri yerel repoya birleştirildi. **Windows'ta tam `tools/verify.py --offline --browser` kontrolü çıkış kodu 0 ile geçti:** 332 başarılı Python testi, 54 panel mantık kontrolü ve 59 Chrome senaryosu. Masaüstü/mobil görüntüler elle incelendi. Görsel incelemede saptanan eski duraklatma başarı mesajı düzeltildikten sonra etkilenen 54 mantık ve 59 Chrome kontrolü yeniden geçti. Çevrimdışı sonuçlar gerçek platform doğrulamasından ayrıdır.

Kullanıcının internet/disk sınırı devam ediyor. Gerçek Kick/YouTube/model denemeleri ertelenmiştir; yeni paket, model veya tarayıcı kurulumu yapılmadı. Pazartesi veya başka bir tarihte otomatik devam kuralı yoktur.

## Bulut ortamındaki tamamlanan çevrimdışı kontrol

Ortam: Linux, Python **3.13.5**; kurulu yerel bağımlılıklar. Birleşik kontrol `tools/verify.py --offline`, Python alt kontrolü `tools/offline_check.py`, panel kontrolü `node tests/test_panel.mjs --logic-only` kullanır.

| Kontrol | Gerçek sonuç | Kapsam |
| --- | --- | --- |
| Python test paketi | **335 test; 330 başarılı, 5 atlandı; 0 hata, 0 başarısızlık** | SQLite, loopback HTTP, kontrollü servis/model yanıtları ve küçük yerel medya örnekleri |
| Panel mantığı | **54 kontrol başarılı** | Kanal, kuyruk, duraklatma, yayın tercihleri, kapak, iş incelemesi ve eşzamanlı yanıtlar |
| Beklenmeyen dış ağ girişimi | **0** | Python test süreci ve korumalı alt süreçleri |
| Ağ korumasının kendi olumsuz denemeleri | **6 beklenen engelleme; başarılı** | DNS, TCP, UDP, izinsiz süreç, Python başlangıç korumasını aşma ve korumalı alt süreçte dış DNS |
| Bulutta gerçek tarayıcı görünümü | **Çalıştırılmadı** | Panel sonucu `logic-only` kapsamındadır |
| Native Windows tam kontrolü | **Geçti; aşağıda ayrı raporlandı** | Kurulu Chrome ile çevrimdışı kontrol |

Python kontrol adımı 13,745 saniye, panel mantığı 0,117 saniye sürdü. Atlanan testler başarılı sayılmadı: **üçü Google OAuth SDK**, **ikisi yt-dlp** bağımlılığının bu ortamda bulunmamasından kaynaklandı. Bu beş kontrol Windows'taki kurulu bağımlılıklarla çalıştı; native atlamalar aşağıda belirtilen farklı üç dosya sistemi kontrolüdür.

Ham kanıt: [QA_REPORT-0.5-cloud.json](QA_REPORT-0.5-cloud.json). Önceki sürüm kanıtları [QA-0.4.0.md](QA-0.4.0.md), [QA_REPORT-0.4.0.json](QA_REPORT-0.4.0.json) ve [QA-0.3.0.md](QA-0.3.0.md) içinde korunur; yeni sürüm için yeniden yapılmış test sayılmaz.

## Yeni gereksinimlerin çevrimdışı doğrulaması

### Tamamlanan VOD'u otomatik alma

Kontrollü sağlayıcı yanıtlarıyla canlı veya henüz tamamlanmamış VOD'un medya indirmeden bekletildiği doğrulandı. `waiting_source` beklemesi deneme hakkını tüketmez; hazırlanan sonuç ve iş modu korunur, yeniden kontrol süresi sınırlandırılır. Yayın bitiş olayı VOD dosyası sağlamaz; doğrulanmış olay keşif için tarama isteği bırakır. Duraklatma veya geçersiz imza yeni keşfi başlatamaz.

Mevcut katalog, kayıp yanıt sonrası yinelenme kontrolü, yeniden başlatmada adayların korunması ve sınırlı kuyruk aktarımı regresyon kapsamındadır. Sağlayıcının döndürdüğü liste bütün geçmişin bulunduğu anlamına gelmez; silinmiş, özel, süresi dolmuş veya listelenmeyen kayıtların geri getirildiği iddia edilmez.

### Seçilen başlık ve kapak

Kalıcı yayın tercihi; `{source_title}`, `{channel}`, `{date}` şablonları, Türkiye tarih hesabı, Unicode başlık ve 100 karakterlik son başlık sınırıyla kontrol edildi. İş bazındaki değişiklikler atlanan alanları silmez; yalnızca kapak değişikliği seçilmiş veya şablondan gelecek başlığı korur. Kaynak metadata yenilenmesi kullanıcının tercihini ezmez.

Özel JPEG/PNG'nin baytları ve algılanan dosya türü korunur. **2 MiB uygulama sınırı**, piksel/kenar sınırları, hareketli/bozuk/uyumsuz görseller, değiştirilmiş varlık, yol dışına çıkma ve sembolik bağlantı durumları kontrol edildi. Bu sınır Google API'nin üst sınırı olarak sunulmaz. Bozuk dosya sessizce başka görselle değiştirilmez.

İlk yükleme sırasında başlık/kapak seçimi sabitlenir; kayıtlı yükleme oturumu farklı metadata ile kullanılmaz. İlk yüklemeden sonra başlık/kapak düzenlemesi kilitlenirken izin verilen Shorts seçimi korunur. Paneldeki kayıp kayıt yanıtı, eski sürüm ve eşzamanlı alan değişikliği durumları ayrıca kontrol edildi.

### Gizli YouTube yüklemesi ve yeniden deneme

Kontrollü YouTube yanıtlarıyla VOD ve etkinleştirilmiş Shorts için açık `private` hedefi doğrulandı. Uzak video `public`/`unlisted` görünürse veya görünürlük bilgisi eksikse özel yükleme akışı tamamlanmış sayılmaz. İşleme başarılı görünse bile eksik VOD parçası veya doğrulanmamış kapak `completed` durumunu engeller.

Kapak hatası ve yeniden başlatma sonrası mevcut video kimliği ve sabitlenmiş tercihler korunur; tekrar deneme aynı VOD'u ikinci kez yüklemez. Kalıcı kapak hatası işi engellerken uzak video kaydını kaybetmez. Gerçek görsel türünden MIME belirlenir ve kapak yanıtının onayı aranır.

Kayıp son yanıt, parçalı yükleme devamı, değişmiş kaynak, yanlış kanal, belirlenmemiş izleyici kitlesi, belirsiz/süresi dolmuş oturum ve eski eksik kayıtlar regresyon kapsamındadır. Gerçek OAuth SDK'ya bağlı üç kontrol bulutta atlandığından gerçek hesap yetkilendirmesi bu sonuçlarla kanıtlanmış değildir. Kurulum sırası ve resmî gereksinimler: [YOUTUBE_SETUP.md](YOUTUBE_SETUP.md).

### Kalıcı duraklatma ve kaynak bütünlüğü

Duraklatma yeniden başlatmada korunur; bozuk/bilinmeyen durum yeni işlemleri açmaz. Yerel başlık/kapak tercihleri ve inceleme, otomasyon duraklatılmışken kullanılabilir. OAuth, tarama, medya ve yükleme aşamalarındaki kontrol noktaları korunur. Duraklatma deneme bütçesi tüketmez; eski panel yanıtı daha yeni kararı geri çeviremez.

Kaynak/çıktı özetleri, konuşma dökümü ve Shorts önbelleği bütünlüğü, disk bekleme, yükleme kimlikleri ve kesintiden kurtarma mevcut regresyon paketiyle birlikte çalıştırıldı. Üretim kalite politikası `preserve` olarak kalır; düşük kalite örneği gerçek iş kuyruğuna eklenmez. Gerçek Kick görüntüsü veya YouTube'un oluşturduğu görüntü sürümleri bu turda karşılaştırılmadı.

## Native Windows sonucu

Ortam: **Windows 11, build 26300; Python 3.12.10; kurulu Google Chrome**. Komut `tools/verify.py --offline --browser`, çıkış kodu **0**. Python kontrol süreci 75,859 saniye (test paketinin kendi süresi 72,143 saniye), panel mantığı 0,25 saniye, Chrome kontrolü 28,469 saniye sürdü.

| Kanıt | Durum |
| --- | --- |
| Kaynak/panel birleşimi | **Uygulandı**; özel kullanıcı ayarları ve gerçek işler korundu |
| Python test paketi | **335 test; 332 başarılı, 3 atlandı** |
| Panel mantığı | **54 kontrol başarılı** |
| Gerçek Chrome senaryoları | **59 senaryo başarılı**; yerel yapay kayıtlar ve çevrimdışı sınır |
| Ağ sınırı | **Python: 0 beklenmeyen dış ağ girişimi; Chrome: 0 engellenen dış istek** |
| Python ağ korumasının kendi denemeleri | **6 beklenen engelleme; başarılı** |
| Ekran görüntüleri | **Masaüstü/mobil elle incelendi; son mesaj düzeltmesi ayrıca kontrol edildi** |
| Son native sürüm | **0.5.0** |
| Son kuyruk okuması | **19 `waiting_space` işi korunuyor** |
| Duraklatma ve deneme modu | **`paused=true`, `revision=1`, `dry_run=true`** |
| Görünürlük ve kalite | **`privacy=private`, kalite politikası `preserve`** |
| Ana servis | **8787 portu kapalı** |
| YouTube hesap kurulumu | **OAuth, istemci dosyası, kanal kimliği ve izleyici kitlesi seçimi henüz yapılandırılmadı** |
| Kaynak kayıt kimliği | Teslim mesajında ve kaynak paketinin `RELEASE_MANIFEST.json` dosyasında belirtilir |

Windows'ta atlanan üç test, hesabın sembolik bağlantı oluşturma iznine bağlıdır: `test_symbolic_link_outputs_are_rejected_when_supported`, `test_reset_never_touches_renamed_final_or_outside_file` ve `test_symbolic_cover_files_and_directories_are_not_followed_or_overwritten`. Bu üç kontrol bulutta çalıştı. İki ortamın sonuçları ayrı tutulur; atlamalar başarılı test olarak sayılmaz.

İlk Chrome kontrolünün `data/panel-qa-GD0R7H/publishing-paused.png` ve `mobile.png` görüntüleri incelendi. Başlık/kapak alanları masaüstü ve mobilde okunabilir; yatay taşma gözlenmedi. Devam sonrasında kalan eski kanal başarı mesajı düzeltildi. Yalnızca değişen panel için `node tests/test_panel.mjs --logic-only` ve `node tests/test_panel.mjs` yeniden çalıştırıldı: **54/54 ve 59/59 başarılı, dış istek 0, çıkış kodu 0**. Son `data/panel-qa-wd8jC7/mobile.png` görüntüsünde eski duraklatma mesajının kalktığı elle de doğrulandı. Bu takip kontrolü `QA_REPORT-0.5.0.json` içindeki `followup_checks` alanında saklanır; Python paketi UI metin düzeltmesi nedeniyle gereksiz yere tekrarlanmadı.

Görüntülerdeki siyah küçük kapaklar ve kuyruk satırları test verisidir; gerçek yayın/YouTube sonucunu göstermez. Gerçek uygulamanın ayrı yerel okuması, 19 alan bekleyen işin duraklatılmış halde korunduğunu gösterir; test verileri gerçek kuyruğa eklenmedi.

## Kontrolün sınırları ve bekleyen gerçek çalışmalar

Çevrimdışı koruma Python socket/DNS çağrıları ve izin verilen alt süreçleri kapsar; işletim sistemi güvenlik duvarı değildir. Beklenmeyen dış erişim, uygulama hatayı yakalasa bile kontrolü başarısız yapar. Yerel HTTP ve yapay FFmpeg girişleri kullanılabilir. Duraklatma iş birliğine dayalıdır; başlamış çağrı ilk uygun kontrol noktasına kadar sürebilir.

Bu turda gerçek Kick liste/metadata/VOD çağrısı, YouTube OAuth/yüklemesi, Whisper model denemesi veya gerçek OBS oturumu yapılmadı. API genel işleme başarısı, oynatıcıdaki belirli çözünürlüğün hazır olduğunu veya telif/reklam uygunluğunu kanıtlamaz. Üretilen Shorts'un RP bağlamını doğru seçtiği gerçek içerikle değerlendirilmelidir.

Kullanıcı hazır olduğunda ayrı veri alanında kısa, 360p/480p ve toplam bayt sınırı olan gerçek örnek modu hazırlanmalıdır; bu mod henüz uygulanmadı. Sonrasında yetkili kanal bağlantısı, seçilen başlık/kapakla küçük bir private yükleme, görüntü karşılaştırması ve uzun süreli aktarım ölçümü ayrıca yapılır. Bu liste otomasyonu açmaz ve takvim görevi oluşturmaz.

Çalışma kısıtları ve devam sırası: [DEVELOPMENT.md](DEVELOPMENT.md). Kaynak kalitesinin korunması ve sınırları: [QUALITY.md](QUALITY.md).
