# Geliştirme kararı ve devam kaydı — 0.5.1

Tarih: 6 Aralık 2026, Europe/Istanbul.

## Kullanıcının güncel sınırı

Kullanıcının disk alanı sınırlı; yüksek hızlı bağlantısı pazartesiye kadar olmayacak. Gerçek denemeleri şu anda yapmak istemiyor. Sonraki gerçek denemeler kısa ve düşük çözünürlüklü örneklerle yapılmalı. Bu istek mevcut tam yayınların kalite ayarını düşürme veya pazartesi kendiliğinden çalıştırma izni değildir.

Gerçek Kick liste/metadata sorgusu, VOD indirme, YouTube yükleme, model indirme veya yeni paket/tarayıcı kurulumu bu geliştirme turunun kapsamı dışındadır. İzin verilen geliştirme doğrulaması: SQLite, loopback HTTP, sahte platform/model yanıtları ve küçük yerel FFmpeg örnekleri. `automation_paused=true` ve `dry_run=true` korunur; otomatik pazartesi devamı veya başka bir takvim görevi yoktur.

## 0.5.1 bağımsız eleştirmen denetimi

Denetim temiz Windows kaydı `2c22682a7e6ce84b78b65df9c8ea37224e317b8b` ve onunla doğrulanmış 65 kaynak dosyası üzerinden başladı. Üç ayrı incelemeci yayınlama/durum geçişlerini, VOD alımı/kuyruğunu ve panel/API akışlarını ele aldı. Medya dosyası denetimi ve değişikliklerin karşı incelemesi ayrıca yapıldı.

Yedi somut başlangıç hatası tekrar üretildi ve düzeltildi: eski durum sorgusunun yeni Shorts sonucunu ezmesi, indiricinin disk/geçici hata türlerini kaybetmesi, kaydedilmemiş incelemeyle yeniden deneme, eski kanal sekmesinin yeni ayarı ezmesi, bozuk runtime kaydının yanlış görünmesi ve onarım eksikliği, geçersiz başlığın geç kabulü, kapak oluştururken mevcut dosya bağlantısını izleme. Karşı inceleme yeni reset eyleminde oturum kapanınca busy durumunun takılı kalmasını da yakaladı; teslimden önce düzeltildi. Gerçek platformlara bağlanmadan kanıt üretildi.

Kaynak/test değişiklikleri Windows reposuna mevcut içerikle eşleşen yamalarla uygulandı. Ayrıntılı bulgular [AUDIT-0.5.1.md](AUDIT-0.5.1.md), son bütünleşik doğrulama [QA.md](QA.md), ham sonuçlar `QA_REPORT.json` ve `QA_REPORT-0.5.1-cloud.json` içindedir. 0.5.0 sonucu `QA-0.5.0.md` / `QA_REPORT-0.5.0.json` olarak korunur; aşağıdaki önceki geliştirme kayıtları yeni test sonucu sayılmaz.

0.5.1 kaynaklarıyla gerçek yerel durum yeniden okundu: `paused=true`, `revision=1`, `configuration_error=false`, `dry_run=true`, `privacy=private`, kalite politikası `preserve`, 19 `waiting_space` işi ve kapalı 8787 portu. OAuth istemci/token dosyası, hedef kanal kimliği ve kitle seçimi henüz yapılandırılmadı. Bu okuma yeni indirme veya yükleme başlatmadı.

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

## Windows kurulumunun önceki durum kaydı

Aşağıdaki gözlemler 0.4 çalışması sırasında, bağlantı kesilmeden önce kaydedildi. 0.5 kurulumunun veya yeni testlerin sonucu sayılmaz:

- Proje: `C:\Users\zulak\Downloads\vod-automation`.
- Başlangıç Git kaydı: `1d1efc20d2b53b91166852f2ceb3dd9410b74566`, sürüm 0.3.0.
- Ana servis durduruldu; `127.0.0.1:8787` portunun kapalı olduğu doğrulandı.
- Gerçek kuyrukta 19 `waiting_space` işi korundu.
- Veritabanı kopyası `data/pre-0.4-bb855702.sqlite` olarak kaydedildi.
- `runtime_control` kaydı `paused=true`, `revision=1` olarak yazıldı.
- Mevcut özel `config.json` içine `automation_paused=true` eklendi; diğer kullanıcı ayarları korundu.
- Gerçek işlerin kalite politikası değiştirilmedi; üretim kuyruğuna düşük kalite örneği eklenmedi.

Ardından bir dosya yazma isteği ve salt okuma denemeleri MCP zaman aşımı döndürdü. Belirsiz yazma işlemi tekrar gönderilmedi. **0.5 çalışmasında bağlantı geri geldi:** Windows'taki 55 kaynak dosyası değişiklik öncesinde okundu ve ayrı kopyaya alındı; kısmen uygulanmış 0.4 değişiklikleri belirlenerek 0.5 kaynakları mevcut içerik denetlenen yamalarla birleştirildi. Önceki kesinti artık açık bir engel değildir.

## Bu kaynak kopyasının kökeni

Bağlantı kesintisinden sonra son doğrulanmış 0.3 kaynak paketi ayrı bir çalışma kopyasına alındı. Duraklatma, panel, ağ kontrol noktaları, döküm bütünlüğü ve çevrimdışı test değişiklikleri korunmuş uygulama sözleşmeleriyle yeniden oluşturuldu. 0.5 adayı bu kaynak üzerinde yayıncının başlık/kapak ve gizli yükleme gereksinimlerini ekler. Bazı dosyalar önceki kayıtlarla byte düzeyinde aynı değildir; bu kopya Windows çalışma ağacının birebir yedeği diye sunulmaz.

Kaynak kopyasının kontrolleri ile Windows kurulumunun doğrulanması ayrı sonuçlardır. Önceki 0.5.0 birleştirmesinde Linux'ta 335 testin 330'u, Windows'ta 335 testin 332'si geçti; ortama bağlı atlamalar ayrı raporlandı. O sürümde ayrıca 54 panel mantık kontrolü ve 59 gerçek Chrome senaryosu geçti. Bu geçmiş kanıt [QA-0.5.0.md](QA-0.5.0.md), `QA_REPORT-0.5.0.json` ve `QA_REPORT-0.5-cloud.json` içindedir. 0.5.1'in son sonucu güncel [QA.md](QA.md) içindedir.

## Kalıcı duraklatmanın davranışı

Panel ve CLI aynı veritabanı kaydını kullanır. Sunucu yeniden başlasa da açıkça devam ettirilene kadar yeni kanal sorguları, medya indirmeleri, yüklemeler, OAuth yetkilendirmesi, model işleme aşamaları ve platform durum sorguları başlamaz. Ayar okunamazsa işlemler kapalı kalır.

Duraklatma sırasında katalog, iş listesi ve mevcut çıktıların yerel önizlemesi okunabilir; kanal ayarı, başlık/kapak tercihleri ve inceleme bilgisi kaydedilebilir. Yeni tarama isteği bekletilir. Başlamış ağ/FFmpeg/model çağrısı ilk uygun kontrol noktasına kadar sürebilir. Tam anlık iptal veya sıfır baytlık bir in-flight kesinti garantisi verilmez.

Bir işi duraklatmak hata denemesi tüketmez. Depolama beklemesi, yükleme aşaması, hazırlanmış dosyalar, keşif adayları ve aktarım kimlikleri korunur. Doğrudan dosya yedek indirmesi kısmi dosyayı saklasa da sonraki denemeye baştan başlar; Kick adaptörünün parça devamıyla aynı davranış değildir.

## Sonraki gerçek küçük örnek modu — henüz uygulanmadı

İlk gerçek deneme kullanıcı hazır olduğunda şu koşullarla ayrıca hazırlanmalı:

1. Sağlayıcıda bulunan en fazla 360p veya 480p görüntü sürümü seçilsin. İstenilen sürüm yoksa bütün yüksek kaliteli video indirilmesin; kontrollü açıklamayla durulsun.
2. Tek örnek yaklaşık 30–60 saniye olsun. Yalnızca gereken HLS parçaları alınsın; tam yayını indirip sonra küçültme yapılmasın.
3. Örnek için açık bir toplam indirme baytı üst sınırı ve disk payı olsun. Çıktı küçük olsa bile uzak verinin tamamını tüketebilecek bir uygulama kabul edilmesin.
4. Ayrı veri klasörü, iş kimliği ve kaynak/ayar imzası kullanılsın. Kısa örnek tam VOD olarak tamamlanmış sayılmasın; üretim önbelleğine veya 19 gerçek işe karışmasın.
5. İlk örnek yükleme kapalı hazırlanabilsin. Yetkili hesap bağlandıktan sonra ayrıca seçilmiş private yükleme ile hedef davranışı ölçülsün.
6. Örnek silme veya yeniden indirme açıkça görünür olsun. Mevcut özgün kayıtlar otomatik silinmesin.

Bu listenin varlığı gerçek denemeyi başlatmaz. Takvim görevi veya otomatik pazartesi devamı oluşturulmadı.

## Önceki yerel birleştirme ve kalan gerçek işler

Windows kaynakları karşılaştırıldı ve birleştirildi. Kurulu bağımlılıklarla `tools/verify.py --offline --browser` çıkış kodu 0 ile tamamlandı; yeni paket, model veya tarayıcı indirilmedi. Python testleri ve Chrome kontrolünde beklenmeyen dış ağ girişimi yoktur. Gerçek kuyruk son yerel uygulama okumasında hâlâ 19 `waiting_space` işinden oluşmaktadır; `paused=true`, `revision=1`, `dry_run=true`, `privacy=private` ve `video_reencode_policy=preserve` korunmuştur. Ana servis başlatılmadı; 8787 portu kapalıdır.

`config.json`, `config.agent.json`, gerçek işler, OAuth dosyaları ve sanal ortam kaynak kopyasından değiştirilmedi. Testler geçici veriler kullandı; ekran görüntüleri ayrı `data/panel-qa-*` klasörlerindedir. Teslim kaynak paketinde özel ayarlar, veritabanı, kimlik bilgileri, bağımlılıklar ve medya yoktur. Yerel Git kayıt kimliği teslim mesajında ve paket manifestinde belirtilir.

Kalan gerçek çalışmalar: yayıncının Google OAuth bağlantısı, hedef kanal kimliği, izleyici kitlesi seçimi ve son başlık/kapak tercihi; ardından kullanıcı hazır olduğunda ayrı küçük örnek modu ve kontrollü private aktarım. Uzun VOD, gerçek ağ kesintisi, YouTube görüntü kalitesi ve RP aday seçimi için gerçek içerik doğrulaması hâlâ gereklidir. Bu devam kaydı işlemleri açmaz veya takvim görevi oluşturmaz.
