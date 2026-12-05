# Doğrulama raporu — VOD Automation Studio 0.4.0 adayı

Tarih: **6 Aralık 2026**, Europe/Istanbul. Birleşik çevrimdışı kontrol **00:52:09**'da başladı (`2026-12-05T21:52:09Z`).

## Sonuç ve uygulama durumu

Bu rapor, son doğrulanmış 0.3 kaynak kopyası üzerine hazırlanmış **ayrı 0.4 geliştirme adayının** kontrolüdür. Duraklatma, kesintiden devam, aktarım bekleme süreleri, konuşma dökümü bütünlüğü ve panel mantığı birlikte doğrulandı. Windows reposundaki son değişikliklerle birleştirme bağlantı kesintisi nedeniyle tamamlanmadı. Bu aday erişilemeyen Windows çalışma ağacının birebir yedeği değildir.

Windows kurulumunda bağlantı kesilmeden önce ana servis durduruldu, panel portunun kapalı olduğu görüldü, 19 `waiting_space` işi korundu ve hem kalıcı runtime kaydına hem özel yapılandırmaya duraklatma yazıldı. Kaynak kalite politikası korunmuştur. Son salt okuma denemesi Chat On Steroids bağlantı istemcisinin bağlı olmadığını bildirdi; bu turda servis yeniden başlatılmadı ve yerel Git kaydı oluşturulmadı.

Pazartesi veya başka bir tarihte otomatik devam kuralı yoktur. Gerçek Kick/YouTube/model denemeleri kullanıcının internet ve disk kısıtı nedeniyle ertelenmiştir.

## Birleşik çevrimdışı kontrol

Komut: `/usr/bin/python3 -X utf8 tools/verify.py --offline`

Ortam: Linux, Python **3.13.5**, kurulu FFmpeg/ffprobe **7.1.5**, Node **24.22.3**. Yeni paket, model veya tarayıcı kurulmadı.

| Kontrol | Sonuç | Kapsam |
| --- | --- | --- |
| Python test paketi | **276 test; 271 başarılı, 5 atlandı** | SQLite, loopback HTTP, kuyruk/aktarım, kesinti, kaynak bütünlüğü, kontrollü servis/model yanıtları ve küçük yerel FFmpeg örnekleri |
| Panel mantığı | **37 kontrol başarılı** | Duraklat/devam ettir, eski yanıtların elenmesi, kanal/katalog, yetki, önizleme ve kuyruk görünümü |
| Beklenmeyen dış ağ girişimi | **0** | Python testi ve izin verilen alt süreçlerini kapsayan çevrimdışı kontrol |
| Korumanın kendi olumsuz denemeleri | **6 beklenen engelleme; başarılı** | DNS, TCP, UDP, izinsiz süreç, korumayı kapatan Python seçeneği ve korumalı alt süreçte dış DNS |
| Gerçek tarayıcı görünümü | **Çalıştırılmadı** | Bu ortamda tarayıcı çalıştırılabilir dosyası bulunmadı; 41 senaryo kaynakta hazır |
| Windows 0.4 birleşik testi | **Çalıştırılmadı** | Yerel uygulama bağlantısı kesildi |

Python kontrolü 12,157 saniye, panel mantığı 0,122 saniye sürdü. Atlanan kontroller başarılı sayılmamıştır. Ayrıntılı ham sonuçlar `QA_REPORT-0.4.0.json` içindedir.

Beş atlamanın **üçü Google OAuth SDK**, **ikisi yt-dlp** paketinin bu ortamda bulunmamasındandır. Bu kontroller kurulu bağımlılıkların bulunduğu Windows ortamında yeniden çalıştırılmalıdır. Sahte platform yanıtları gerçek hesaba bağlanılmış gibi yorumlanmamalıdır.

## Yeni kontrollerin doğruladıkları

### Kalıcı duraklatma

Duraklatma veritabanında saklanır ve yeniden başlatmada devam eder. Katı JSON tür kontrolü ve sürüm kontrolü vardır. Bozuk, `null` veya okunamayan durum işlemleri kapalı tutar. Kuyruktan iş alma ile disk beklemeden devam, aynı veritabanı işlemi içinde duraklatmayı kontrol eder.

Panelden durumu değiştirmek yönetici yetkisi gerektirir; başka origin'den yazma reddedilir. Kanal ayarı duraklatılmışken kaydedilebilir, tarama isteği saklanır. Açık tarama 409, webhook ve aktarım yazmaları `automation_paused` kodu ve bekleme süresiyle 503 döndürür. Duraklatılmış webhook için imza anahtarı dış sorgusu yapılmaz.

Devam düğmesi internet işlemlerinin açılacağını belirtir. Eski durum sorgusu daha yeni duraklatma kararını geri çeviremez. Bilinmeyen durum yeni işlemleri açmaz. Katalog, iş listesi ve mevcut yerel çıktılar okunabilir.

### Kesinti ve yeniden deneme

Duraklatma deneme bütçesini tüketmez. Disk bekleyen iş, hazırlanmış sonuç, yükleme aşaması ve aktarım kimliği korunur. Tarama sırasında duraklatma genel ağ hatası olarak yutulmaz; bekleyen adaylar/istek korunur. Birkaç aday sıraya alındıktan sonra kesilirse yeniden devam yinelenme kontrolünü kullanır.

YouTube başlangıç işareti yazıldıktan sonra HTTP çağrısı henüz gönderilmeden duraklama olursa `init_not_sent` güvenli devamı sağlar. Taşıyıcıya girdikten sonra sonucu belirsiz kalan çağrı aynı duruma çevrilmez; yeni video açmadan uzlaştırma ister. Duraklatma, belirsiz bir isteği yanlışlıkla yeniden göndermenin gerekçesi olmaz.

Uzak sunucunun açık duraklatma yanıtı ajan kuyruğunda deneme sayısını artırmaz ve bekleme süresi dolmadan yeniden denenmez. Sıradan 503 hataları geçici hata olarak kalır. YouTube işlenme kontrolü de geçerli uzak bekleme süresini korur.

### Konuşma dökümü bütünlüğü

V3 döküm kayıtları kaynağın SHA-256 özeti, ayarlar, parça verileri, final JSON ve altyazıya bağlanır. Aynı boyut/tarihle değiştirilmiş kaynak, bozulan JSON/SRT/parça, geçersiz zamanlar, büyük dosya/JSON sınırları, eski veya yarım kayıtlar kontrollü biçimde durur. Özgün ve şüpheli dosyalar korunur.

Kaynak bütünlüğü başlangıçta ve sonda kontrol edilir; her ses parçasında bütün uzun dosya tekrar okunmaz. Son kontrolde kaynak değişirse veya kontrol tamamlanamazsa ilgili parça önbelleği geçersiz işaretlenir. Shorts ve aday sıralama işlevlerinin mevcut kodu korunmuştur. Gerçek Whisper modeli ve RP konuşma kalitesi bu turda değerlendirilmedi.

## Kontrolün sınırları

Çevrimdışı koruma Python socket/DNS çağrılarını ve izin verilen alt süreçleri kapsar; işletim sistemi güvenlik duvarı değildir. Testten önce kurulur. Uygulamanın dış erişim hatasını yakalaması kontrolü başarılı yapmaz. Python 3.13'ün `posix_spawn` yolu da aynı süreç doğrulamasından geçer. Yerel HTTP ve yapay FFmpeg girişleri kullanılabilir.

Duraklatma iş birliğine dayalıdır: başlamış HTTP, FFmpeg veya model çağrısı ilk uygun kontrol noktasına kadar sürebilir. Yetkili doğrudan dosya yedeği `source.partial` dosyasını korur ancak sonraki denemede indirmeyi baştan yapar; o yol için byte-range devam garantisi yoktur. Kick VOD adaptörü ayrı parça indirme yoludur.

Bu turda yeni gerçek kanal listesi, metadata, VOD veya medya parçası alınmadı. YouTube'a dosya yüklenmedi. Önceki 0.3 Windows Chrome ve Jantoo gözlemleri tarihli olarak `QA-0.3.0.md` içinde korunur; 0.4 için yeni doğrulama diye sayılmaz.

## Bekleyen işler

- Bağlantı geri gelince Windows kaynaklarını salt okunur karşılaştırmak, belirsiz yazmanın sonucunu belirlemek ve bu adayı kullanıcı ayarları/verileri korunarak birleştirmek.
- Kurulu Windows bağımlılıklarıyla `tools/verify.py --offline --browser` ve duraklatılmış panel kontrolünü tamamlamak.
- Kullanıcı hazır olduğunda ayrı veri alanında kısa, düşük çözünürlüklü ve bayt sınırına sahip gerçek örnek modu hazırlamak. Bu mod henüz uygulanmadı; tam yayın kalite ayarını düşürmez.
- Yetkili YouTube OAuth/kanal eşleşmesi, gerçek küçük private yükleme ve nihai görüntü karşılaştırması.
- Uzun süreli gerçek VOD, gerçek ağ kesintisi, RP konuşma/klip seçimi ve isteğe bağlı OBS oturumu.

Çalışma kısıtları, son yerel durum ve birleştirme sırası: `DEVELOPMENT.md`.
