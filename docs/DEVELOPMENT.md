# Geliştirme kararı ve devam kaydı — 0.6.0

Tarih: 6 Aralık 2026, Europe/Istanbul.

## Kullanıcının güncel sınırı

Kullanıcının disk alanı sınırlı; yüksek hızlı bağlantısı pazartesiye kadar olmayacak. Gerçek denemeleri şu anda yapmak istemiyor. Sonraki gerçek denemeler kısa ve düşük çözünürlüklü örneklerle yapılmalı. Bu istek mevcut tam yayınların kalite ayarını düşürme veya pazartesi kendiliğinden çalıştırma izni değildir.

Gerçek Kick liste/metadata sorgusu, VOD indirme, YouTube yükleme, model indirme veya yeni paket/tarayıcı kurulumu bu geliştirme turunun kapsamı dışındadır. İzin verilen geliştirme doğrulaması: geçici SQLite/dosya örnekleri, loopback HTTP, sahte platform/model yanıtları ve küçük yerel FFmpeg örnekleri. Ana servis durdurulmuş, `paused=true`, `dry_run=true`, `privacy=private`, `video_reencode_policy=preserve` ve 19 `waiting_space` işi korunmuştur. Gerçek medya temizlenmez ve Windows başlangıç kaydı kurulmaz. Otomatik pazartesi devamı veya başka bir takvim görevi yoktur.

## 0.6.0'da uygulanan işler

| Alan | Uygulanan davranış | Kalan gerçek doğrulama |
| --- | --- | --- |
| Küçük örnek | Ayrı profil/DB, tek kullanımlık plan, 30–60 saniye, 360p/480p tavanı, HTTP gövdesi ve süre bütçesi | Kullanıcı hazır olduğunda tek bir desteklenen gerçek VOD |
| Yerel kurulum | `/maintenance`, `preflight`, mevcut araç ve hesap dosyalarının kontrolü | Gerçek OAuth, hedef kanal ve platform erişimi |
| Depolama | Sınırlı envanter, önizleme planı, doğrulanmış türetilmiş dosyaların açık onayla temizliği; otomatik politika kapalı | Üretim medyasında ancak ayrıca seçilmiş ve incelenmiş işlem |
| Windows başlangıcı | `startup plan/status/install/remove`, HKCU kullanıcı oturum açılışı, gizli başlatıcı ve sınırlı yeniden başlatma | Açık kurulum seçimi ve sonraki gerçek oturum açılışı |

Küçük deneme, üretimin düşük kaliteli bir çalışma seçeneği değildir: kendi veri alanı ve duraklatma kaydı vardır; arşiv/tam VOD/AI/OBS/YouTube işçileri başlatılmaz. İlk örnek için ana panelde `resume` kullanılmaz. `execution.profile` DB rolü, kanonik yol eşleşmesi ve DB/yan dosyalarındaki temel bağlantı kontrolleri yanlışlıkla üretim veritabanının açılmasını engeller. Yerel dosyaları değiştirebilen bir kullanıcıya karşı OS erişim izinlerinin yerini almaz.

Örnek sınırı 1–64 MiB'dır; varsayılan 24 MiB tüm tüketilen HTTP yanıt gövdelerini ve ayrılan küçük POST gövdesini toplar. HTTP başlıkları, DNS/TCP/TLS ve OS/TLS tamponları bu sayaçta değildir. Yalnızca desteklenen tamamlanmış, şifresiz MPEG-TS HLS kaynağı ve sağlayıcıda mevcut düşük çözünürlük kullanılır; HD veya tam VOD indirme geri dönüşü yoktur. Hata, duraklatma ve kapanış sonrasında otomatik indirme devamı yapılmaz. Ayrıntılar: [SAMPLES.md](SAMPLES.md).

Temizleme yalnızca son yerel YouTube kaydı `processed/private` olan, manifest/yükleme/boyut/SHA-256 kanıtları uyuşan tamamlanmış işlerin türetilmiş çıktıları içindir. Yeni YouTube sorgusu yapmaz; uzak taraftaki sonradan değişiklikleri bilemez. Kaynaklar, indirme dosyaları, DB, kimlik bilgileri, kapaklar ve manifestler korunur. Otomatik politika kapalı başlar, genel duraklatma veya `dry_run` açıkken çalışmaz; manuel plan onayı ayrı bir dosya silme eylemidir. Ayrıntılar: [STORAGE.md](STORAGE.md).

Windows başlangıcı kullanıcı oturum açılışına aittir; hizmet veya giriş öncesi açılış değildir. Kurulum uygulamayı hemen çalıştırmaz ve duraklatmayı kaldırmaz. Yerel hazırlık sonucu da canlı bağlantı testi değildir. Güncel platform testleri, atlamalar ve sınırlar [QA.md](QA.md) içindedir; bu kayıt bütün hataların kapandığı veya gerçek sağlayıcı uyumluluğunun doğrulandığı iddiası taşımaz.

## Yayıncının 0.5 için netleştirdiği akış

Hedef, `https://kick.com/jantoo` kanalındaki yayın bittiğinde erişilebilir tamamlanmış VOD'u bulmak, kaynak kalitesini koruyarak hazırlamak ve `https://www.youtube.com/@imjanto` kanalına seçilen başlık/kapakla **Gizli (`private`)** yüklemektir. Moderatörde OBS kaydı bulunması gerekmez. Yayıncının Google hesabını bağlamak ve gerçek aktarımı etkinleştirmek ayrı, henüz tamamlanmamış kurulum adımlarıdır.

Bu adayda ilgili uygulama sözleşmeleri:

- Kanal takibi ve isteğe bağlı doğrulanmış bitiş webhook'u arşiv taraması ister. Bitiş olayı indirilebilir VOD dosyası sağlamaz. Kaynak henüz tamamlanmamışsa `waiting_source` durumunda beklenir; bitiş anında hazır olduğu varsayılmaz.
- VOD ve etkinleştirilmiş Shorts yüklemeleri YouTube isteğine açıkça `privacyStatus=private` koyar. Otomatik herkese açık yayın veya ileri tarihli görünürlük değişimi yapılmaz.
- Panelde kalıcı başlık şablonu ve varsayılan kapak seçilebilir. Şablon `{source_title}`, `{channel}`, `{date}` alanlarını destekler; son YouTube başlığı en çok 100 karakterdir. İlk yüklemeden önce iş bazında başlık/kapak değiştirilebilir; yükleme başladıktan sonra tercihler sabitlenir.
- Özel kapak, uygulama sınırı olarak en çok 2 MiB olan tek kareli JPEG/PNG'dir. Geçerli dosyanın baytları korunur. Dosyayı seçmekle varsayılan tercihi kaydetmek ayrı adımlardır. Bu uygulama sınırı, Google API'nin güncel üst sınırı olarak anlatılmaz.
- Kapak aktarımı yeniden denendiğinde mevcut YouTube video kimliği korunur; aynı VOD için ikinci video oluşturulmaz. Belirsiz veya süresi dolmuş video yükleme oturumu da körlemesine yeniden başlatılmaz.
- Kaynak kalite politikası `preserve` olarak kalır. Uzun VOD'a gereksiz kayıplı yeniden kodlama eklenmez; mevcut kaynağın veya YouTube'un yeniden işlemesinin kaybettiği ayrıntının geri getirildiği iddia edilmez.

Google Cloud, masaüstü OAuth, doğru kanal kimliğinin kaydedilmesi, içerik sahibinin izleyici kitlesi seçimi ve uzun video/özel kapak uygunluğu için [YOUTUBE_SETUP.md](YOUTUBE_SETUP.md) esas alınır. `authorize` genel duraklatma açıkken engellenir. İleride yetkilendirme yapılırken ana sunucu durmuş, `dry_run=true` korunmuş olmalı; `--config config.json` alt komuttan önce verilerek `resume → authorize → pause` sırası izlenmelidir. Son duraklatma, yetkilendirme başarısız olsa bile yapılır. Çalışan sunucuda yalnızca OAuth için genel devam açılmaz; bu işlem gerçek kuyruğu da serbest bırakabilir.

## Kaynak ve önceki teslim kayıtları

0.6.0 çalışması 0.5.1 kaynak tabanı üzerinden sürer. Windows projesi `C:\Users\zulak\Downloads\vod-automation` konumundadır. Özel yapılandırma, gerçek `data`, OAuth dosyaları ve sanal ortam kaynak tesliminin parçası değildir; güncellemede korunmalıdır. Kaynak kopyasının testleri ile Windows kurulumunda yapılan doğrulama ayrı sonuçlardır.

Önceki 0.4 bağlantı kesintisi 0.5 birleştirmesinde giderildi; açık engel olarak taşınmaz. Eski yedek `data/pre-0.4-bb855702.sqlite` ve sonraki tarihli raporlar geçmiş kayıttır. 0.5.1 bağımsız denetimi `2c22682a7e6ce84b78b65df9c8ea37224e317b8b` tabanıyla başladı; doğrulanmış yedi bulgu [AUDIT-0.5.1.md](AUDIT-0.5.1.md) içinde tutulur. 0.5.0 kanıtı [QA-0.5.0.md](QA-0.5.0.md) içindedir. Bu geçmiş sayılar yeni sürümün test sonucu olarak kullanılmaz.


## Kalıcı duraklatmanın davranışı

Panel ve CLI aynı veritabanı kaydını kullanır. Sunucu yeniden başlasa da açıkça devam ettirilene kadar yeni kanal sorguları, medya indirmeleri, yüklemeler, OAuth yetkilendirmesi, model işleme aşamaları ve platform durum sorguları başlamaz. Ayar okunamazsa işlemler kapalı kalır.

Duraklatma sırasında katalog, iş listesi ve mevcut çıktıların yerel önizlemesi okunabilir; kanal ayarı, başlık/kapak tercihleri ve inceleme bilgisi kaydedilebilir. Yeni tarama isteği bekletilir. Başlamış ağ/FFmpeg/model çağrısı ilk uygun kontrol noktasına kadar sürebilir. Tam anlık iptal veya sıfır baytlık bir in-flight kesinti garantisi verilmez.

Bir işi duraklatmak hata denemesi tüketmez. Depolama beklemesi, yükleme aşaması, hazırlanmış dosyalar, keşif adayları ve aktarım kimlikleri korunur. Doğrudan dosya yedek indirmesi kısmi dosyayı saklasa da sonraki denemeye baştan başlar; Kick adaptörünün parça devamıyla aynı davranış değildir.

## Kullanıcı hazır olduğunda ilk küçük örnek

Özellik uygulanmıştır; bu geliştirme sırasında gerçek örnek başlatılmaz. Sonraki kullanım sırası:

1. `START_SAMPLE_PANEL.bat` ile ayrı, duraklatılmış deneme panelini açın. Oluşturulan `config.sample.json`, ayrı veri alanı ve kanal seçimini kontrol edin. Varsayılan sayfa `http://127.0.0.1:8788/maintenance` olur.
2. Tamamlanmış VOD bağlantısını, 30 saniye/360p seçimini, 24 MiB HTTP gövde bütçesini ve süre sınırını kaydedip planı inceleyin. Plan oluşturmak ağ isteği yapmaz.
3. Yalnızca deneme profilinin internetini açın, sonra tek planı çalıştırın. Ana üretim profilini devam ettirmeyin. Sonucu, sayaçları ve yerel MP4'ü inceleyip deneme profilini tekrar duraklatın.
4. Desteklenmeyen kaynak veya sınır hatasında açıklamayı inceleyin; otomatik yeniden deneme/kalite yükseltme yoktur. Yeni deneme yeni açık plan ve bütçe gerektirir.
5. Google hesabı ayrıca bağlandıktan sonra private aktarım ayrı bir test olarak seçilir. Örnek modu kendiliğinden yükleme yapmaz.

CLI eşdeğerlerinde `--config` alt komuttan önce gelir:

```bat
.venv\Scripts\python.exe -m vod.app --config config.json init-sample
.venv\Scripts\python.exe -m vod.app --config config.sample.json preflight
.venv\Scripts\python.exe -m vod.app --config config.sample.json sample list
.venv\Scripts\python.exe -m vod.app --config config.json storage inventory
.venv\Scripts\python.exe -m vod.app --config config.json startup plan
```

`init-sample` bir kez kullanılır; mevcut dosyanın üzerine yazmaz. `sample plan/run/show`, güvenli devam/duraklatma sırası ve panel/CLI kilidi [SAMPLES.md](SAMPLES.md) içinde açıklanır. `startup plan` kayıt kurmaz, `storage inventory` medya silmez; sırf bu kontroller için üretim internetini açmak gerekmez.

## Kalan gerçek kurulum ve içerik değerlendirmesi

Yayıncının Google OAuth bağlantısı, hedef kanal kimliği, izleyici kitlesi seçimi ve son başlık/kapak tercihi henüz tamamlanmamıştır. İlk gerçek küçük örnek, ardından ayrıca seçilmiş private aktarım, uzun VOD, gerçek ağ kesintisi, YouTube görüntü kalitesi ve RP aday seçimi için içerik doğrulaması gerekir. İsteğe bağlı OBS ve Windows oturum açılışı gerçek ortamda ayrıca sınanır. Kurulu kaynakların son yerel doğrulaması ve teslim kayıt kimliği [QA.md](QA.md) ile teslim mesajında tutulur. Bu devam kaydı işlemleri açmaz, medya silmez veya takvim görevi oluşturmaz.
