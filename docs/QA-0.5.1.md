# Doğrulama raporu — VOD Automation Studio 0.5.1

Tarih: **6 Aralık 2026**, Europe/Istanbul. Son Linux kontrolü **02:19:14**'te, Windows kontrolü **02:19:22**'de başladı. UTC başlangıçları ham JSON raporlarında saklanır.

## Sonuç

Üç bağımsız eleştirmen ve medya dosyası incelemesi, temiz 0.5.0 kaydı `2c22682a7e6ce84b78b65df9c8ea37224e317b8b` üzerinde **7 somut hata** doğruladı. Bu hatalar düzeltildi ve etkilerini tekrar üreten regresyonlar eklendi. Karşı incelemenin yeni reset eyleminde yakaladığı oturum kilidi sorunu da teslimden önce kapatıldı. Etki, öncelik ve düzeltmeler [AUDIT-0.5.1.md](AUDIT-0.5.1.md) içindedir.

**Windows'taki `tools/verify.py --offline --browser` komutu çıkış kodu 0 ile tamamlandı.** Linux'taki son `tools/verify.py --offline` kontrolü de çıkış kodu 0 verdi. Tam kontrolün ardından yalnızca rapor ve geliştirme belgeleri düzenlendi; doğrulanmış uygulama/test kaynakları değiştirilmedi.

| Kontrol | Windows | Linux |
| --- | --- | --- |
| Python paketi | **349 test; 344 başarılı, 5 atlandı** | **349 test; 344 başarılı, 5 atlandı** |
| Python başarısızlık / hata | **0 / 0** | **0 / 0** |
| Panel mantığı | **54 kontrol + 4 denetim regresyon grubu başarılı** | **54 kontrol + 4 denetim regresyon grubu başarılı** |
| Gerçek Chrome | **59 senaryo grubu başarılı** | Çalıştırılmadı |
| Beklenmeyen dış ağ girişimi | **Python 0; Chrome 0** | **Python 0** |
| Ağ korumasının kendi denemeleri | **6 beklenen engelleme; başarılı** | **6 beklenen engelleme; başarılı** |

Aynı sayıdaki atlamalar farklı testlerdir; başarılı test sayısına katılmadı. Windows'un atladığı dosya sistemi kontrolleri Linux'ta, Linux'un atladığı SDK/adaptör kontrolleri Windows'ta çalıştı. Sonuçlar toplanıp iki katı kadar farklı test varmış gibi sunulmaz.

## Ortamlar ve kanıt

Windows: Windows 11 build 26300, Python 3.12.10 ve önceden kurulu Chrome. Python kontrol adımı 95,094 saniye (paketin kendi süresi 91,408 saniye), panel mantığı 0,422 saniye, Chrome kontrolü 37,375 saniye sürdü.

Linux: Python 3.13.5 ve mevcut yerel bağımlılıklar. Python kontrol adımı 14,058 saniye (paketin kendi süresi 13,543 saniye), panel mantığı 0,155 saniye sürdü. Bu ortamda tarayıcı kurulmadı veya çalıştırılmadı.

Ham kanıt: Windows [QA_REPORT-0.5.1.json](QA_REPORT-0.5.1.json), Linux [QA_REPORT-0.5.1-cloud.json](QA_REPORT-0.5.1-cloud.json). Önceki 0.5.0 raporu [QA-0.5.0.md](QA-0.5.0.md) ve [QA_REPORT-0.5.0.json](QA_REPORT-0.5.0.json) olarak korunur; önceki 0.3/0.4 sonuçları da geçmiş kanıttır.

Windows komutunun çıktısını bekleyen bir bağlantı isteği zaman aşımına uğradı. Test tekrar başlatılmadı. Sonradan diskteki 0.5.1 raporu ve aynı komut oturumunun **çıkış kodu 0** sonucu okundu; raporun üç kontrolü de başarılıydı. Bu iletişim gecikmesi test başarısızlığı diye sayılmadı ve sonuç alınmadan başarı iddia edilmedi.

## 0.5.1'de eklenen hata kanıtları

Python paketi 335'ten 349 teste çıktı. Yeni 14 regresyon, aşağıdaki somut riskleri geçici verilerle ele alır:

| Alan | Kanıtlanan davranış |
| --- | --- |
| Eski YouTube durum sorgusu | Aynı iş arada yeni Shorts yükleyip tekrar `uploaded` olduğunda eski başarı/geçici hata/engellenme yanıtı yeni sonucu ezemez. Ham JSON karşılaştırması biçim farklarıyla da çalışır; iç kontrol alanı public iş yanıtına çıkmaz. |
| İndirici hata sarmalaması | İlerleme sırasında disk bekleme `waiting_space` olarak ve tüketilmemiş deneme hakkıyla korunur. Geçici süre sınırı yeniden deneme yolunda kalır; kontrol istisnalarının önceliği korunur. |
| İnceleme API'si | NUL, BEL ve geçersiz UTF-8 surrogate içeren başlık HTTP 400 alır; eski başlık ve inceleme kaydı değişmez. |
| Kanal sürümü | Eski form yeni kanal ayarını veya kapatılmış takibi tekrar yazamaz. Çakışma sırasında kullanıcı taslağı saklanır. |
| Runtime onarımı | Bozuk kayıt yalnızca sürüm 0'a bağlı açık duraklatma isteğiyle onarılır. Onarım sonrası da duraklatılmış kalır; normal devam eylemi ayrıdır. CLI `pause` ve `resume` sözleşmesi aynı şekilde korunur. |
| Üretilen kapak | Mevcut hedef bağlantı reddedilir; eski öngörülebilir geçici bağlantı açılmaz. Kodlama hatası eski kapağı değiştirmez ve yarım geçici dosyayı temizler. |

Panelin dört yeni denetim grubu ana kontrol komutunun içindedir:

1. Kanalın başlangıç sürümünü koruma, çakışmada taslağı saklama ve açıkça kaydedilmiş ayara dönme.
2. Kaydedilmemiş veya kaydı başarısız olmuş incelemeyle yeniden denemeyi engelleme; ancak başarılı kayıttan sonra kuyruğa alma.
3. Bozuk runtime durumunu gösterme, eski aktif yanıtları reddetme, duraklatılmış onarım ve ayrı devam eylemi.
4. Kanal reset/kayıt/tarama isteği sürerken gerçek panel çıkışı ve yeniden bağlantı: eski yanıt yeni oturumun verisini veya busy durumunu değiştiremez.

Bu gruplar gerçek panel JavaScript işlevlerini kontrollü DOM ve fetch yanıtlarıyla çalıştırır. Chrome senaryoları yerel test sunucusunda gerçek tarayıcı davranışını kontrol eder; kanal çakışması/reset, başarısız inceleme sonrası retry ve runtime onarım/devam adımları mevcut senaryo gruplarına eklendi. Sonuçtaki 59 grup etiketi, tek tek bütün assertion sayısı değildir.

## Ortama bağlı atlamalar

Windows hesabı sembolik bağlantı oluşturamadığı için şu beş test atlandı:

- `test_symbolic_link_outputs_are_rejected_when_supported`
- `test_generated_cover_rejects_link_without_overwriting_target`
- `test_predictable_old_temporary_link_is_never_followed`
- `test_reset_never_touches_renamed_final_or_outside_file`
- `test_symbolic_cover_files_and_directories_are_not_followed_or_overwritten`

Bu beşi Linux'ta başarılıdır. Linux'ta atlanan beş kontrolün üçü Google OAuth SDK, ikisi yt-dlp bağımlılığının bu ortamda bulunmamasındandır; Windows'ta kurulu bağımlılıklarla başarılıdır. Gerçek hesap girişine veya platform erişimine ihtiyaç duyan test yapılmış sayılmaz.

## Görsel kontrol

Windows'ta `data/panel-qa-wPgapY/publishing-paused.png` ve `mobile.png` görüntüleri elle incelendi. Başlık/kapak alanları, kaydedilmiş tercih ve duraklatma metni okunabilir; incelenen ekranlarda yatay taşma gözlenmedi. Siyah kapaklar, 52/53 gibi arşiv sayıları ve örnek yayın başlıkları test verisidir.

Mobil görüntüdeki “İşlemler açık” durumu yalnızca ayrı Chrome test verisine aittir. Gerçek uygulama duraklatılmış kaldı. Bu görüntüler kaynak ZIP'ine eklenmedi; yerel QA klasöründe tutulur.

## Gerçek Windows kurulumunun salt okunur kontrolü

| Alan | Okunan durum |
| --- | --- |
| Proje | `C:\Users\zulak\Downloads\vod-automation` |
| Sürüm | **0.5.1** |
| Kick / YouTube hedefi | **jantoo / @imjanto** |
| Gerçek kuyruk | **19 `waiting_space` işi** |
| Genel duraklatma | **`paused=true`, `revision=1`, `configuration_error=false`** |
| Deneme modu | **`dry_run=true`** |
| Görünürlük hedefi | **`private`** |
| Kaynak kalite politikası | **`preserve`** |
| Ana servis | **8787 portu kapalı** |
| YouTube kurulum durumu | **İstemci/token dosyası, hedef kanal kimliği ve izleyici kitlesi seçimi eksik** |

Özel yapılandırmalar, OAuth dosyaları, sanal ortam ve gerçek kuyruk kaynak yamalarıyla değiştirilmedi. Regresyonlar geçici veritabanı, kontrollü sağlayıcı yanıtları, loopback HTTP ve küçük yerel medya örneklerini kullandı. Gerçek kuyruğa düşük kaliteli örnek eklenmedi. Pazartesi veya başka bir tarihte otomatik devam görevi oluşturulmadı.

## Açık kalan işler ve sınırlar

Bu kontrol gerçek Kick liste/metadata/VOD çağrısı, Google OAuth, YouTube yüklemesi, Whisper model indirmesi veya gerçek OBS oturumu içermedi. Yeni paket, model veya tarayıcı kurulmadı.

İlk gerçek kullanım öncesinde yayıncının hesap bağlantısı, doğru kanal kimliği, izleyici kitlesi seçimi ve son başlık/kapak tercihi tamamlanmalıdır. Kullanıcı hazır olduğunda ayrı veri alanında 30–60 saniyelik, 360p/480p seçeneği ve toplam bayt üst sınırı bulunan küçük gerçek deneme modu hazırlanmalıdır; bu mod henüz uygulanmadı.

Windows başlangıç servisi ve otomatik medya temizleme de henüz yoktur. Silinmiş/özel/süresi dolmuş VOD'a erişim ve bütün tarihsel arşivin eksiksiz bulunması garanti edilmez. Sonucu belirsiz YouTube yüklemesinde tekrar video açmak yerine uzlaştırma istemek bilinçli bir davranıştır.

Kaynak kalite politikasının korunması, gerçek Kick ve YouTube görüntülerinin karşılaştırıldığı anlamına gelmez. Uzun süreli bağlantı kesintisi, büyük VOD aktarımı, platformların görüntü işlemesi ve RP bağlamına uygun Shorts seçimi gerçek içerikle ayrıca değerlendirilmelidir.

Ağ koruması Python socket/DNS ve izin verilen alt süreçler ile test tarayıcısının isteklerini kapsar; işletim sistemi güvenlik duvarı değildir. Genel duraklatma kontrol noktalarında uygulanır; başlamış çağrının anında kesildiği veya sıfır bayt aktardığı söylenmez.

Devam kararı [DEVELOPMENT.md](DEVELOPMENT.md), kalite yaklaşımı [QUALITY.md](QUALITY.md), hesap kurulum rehberi [YOUTUBE_SETUP.md](YOUTUBE_SETUP.md) içindedir. Son yerel Git kaydı teslim mesajında ve kaynak paketinin `RELEASE_MANIFEST.json` dosyasında belirtilir.
