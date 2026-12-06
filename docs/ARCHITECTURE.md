# Teknik yapı — 0.6.0

## Bileşenler

- `runtime.py`: kalıcı genel duraklatma, sürümlü güncelleme, bozuk kayıtta kapalı kalma ve yeni işlem/ağ aşamalarında kontrol.
- `profiles.py`: ayrı küçük deneme yapılandırması, veri alanı rolü ve üretim komutlarının deneme profilinde engellenmesi.
- `samples.py`: sınırlı anonim HTTPS/HLS okuması, tek kullanımlık plan, HTTP gövde/süre/disk bütçesi ve yerel düşük çözünürlüklü önizleme.
- `storage.py`: sınırlı envanter, sürüme bağlı temizleme planı, yalnızca doğrulanmış türetilmiş dosyaları kaldırma ve kalıcı emeklilik kaydı.
- `startup.py`, `tools/startup_runner.py`: kullanıcıya ait Windows oturum açılışı kaydı, gizli başlatıcı, sınırlı çökme gözetimi ve dönen günlükler.
- `maintenance.py`, `maintenance.html`: yerel hazırlık listesi, tek açık deneme, depolama ve başlangıç yönetim ekranı.
- `publishing.py`: kalıcı başlık/kapak tercihleri, sınırlı başlık şablonları, değişmez JPEG/PNG varlıkları ve işe bağlı yayın planı.
- `channel.py`: kanal URL doğrulaması, SQLite'ta kalıcı takip tercihleri, sürümlü tarama isteği ve etkin yapılandırma kopyası.
- `kick_vod.py`: hedef kanalın herkese açık VOD listesi/bağlantıları, yt-dlp Kick adaptörü, normal HTTPS, en yüksek uygun kaynak seçimi, kısmi aktarım, SHA-256 ve disk kontrolü.
- `vod_watch.py`: varsayılan mevcut arşiv alımı, kanal başına kalıcı katalog/aday listesi, tarama başına en çok 10 kuyruk işlemi, kaynak kimliğiyle yinelenme kontrolü; isteğe bağlı yalnızca yeni VOD modu.
- `agent.py`: OBS olayları, kayıt kararlılığı, yerel SQLite ajan kuyruğu, yeniden başlanabilir gönderim.
- `transfers.py`: sınırlandırılmış parça alımı, dosya/DB offset uzlaştırması, SHA-256, tamamlanmış dosyayı işe dönüştürme.
- `kick.py`: resmî kanal API'si, webhook doğrulama, abonelik ve offline fallback.
- `db.py`: işlemsel iş kuyruğu, kaynak kimlikleri, olay tekrarlarını eleme, upload oturumları, inceleme, günlükler.
- `locking.py`: Linux/Windows OS işlem kilidi; eski bir PID dosyasına güvenmez.
- `media.py`: sınırlı yerel demuxer/protokol kümesi, remux/encode, bölme, metadata kontrolü, kapak.
- `ai.py`: parça parça Whisper, zamanlı metin, açıklanabilir klip adayları, altyazı ve 9:16 video.
- `youtube.py`: OAuth kanal eşleştirmesi, resumable upload, sunucu Range kaydı, işlem durumu.
- `worker.py`: hazırlık/yükleme/durum aşamalarının kalıcı geçişleri.
- `app.py`, `panel.html`: kimlik doğrulanan HTTP API ve Türkçe yönetim paneli.

## Durumlar

Genel duraklatma bir iş durumu değildir. `runtime_control`, `{paused,revision,updated_at}` kaydıyla tüm işçilerin ortak kontrolüdür. SQLite'taki kaydın bulunmaması halinde `automation_paused` dosya ayarı başlangıç değeridir. JSON `null`, bozuk şekil/değer veya okunamayan kayıt işlemleri kapalı tutar. Bozuk kayıt yalnızca `paused=true, expected_revision=0` ile onarılır ve geçerli, duraklatılmış sürüm 1 yazılır. Devam etmek ayrı bir normal güncellemedir; `resume` bozuk kaydı onarıp aynı anda işlemleri açamaz. Panel yapılandırma hatasını sıfır sürümü nedeniyle elemez; eski aktif yanıtların geri gelmesini de engeller.

İş alma ve disk beklemeden kuyruğa döndürme, kendi veritabanı işlemleri içinde duraklatmayı yeniden kontrol eder. İşlenirken gelen `Paused`, işi tekrar sıraya bırakır ve harcanmış denemeyi iade eder; hazırlanmış sonuçlar ile yükleme modu korunur. Duraklatma kontrol noktalarında gerçekleşir. Başlamış HTTP isteği, FFmpeg veya model çağrısı bitene kadar sürebilir. Otomatik zamanlı devam yoktur.

`queued → running → prepared` test/hazırlık akışıdır. Gerçek aktarım açıkken `running → uploaded → processing → completed` devam eder. Geçici ağ hatası `retry` durumuna ve `next_at` zamanına gider. Sürekli hata `failed`, insan/config müdahalesi isteyen durum `blocked` olur. Asıl hatanın giderilmesinden sonra tekrar denenebilir.

Kaynak açıkça canlı, yaklaşan veya arşivlenmekte olan yayınsa `SourceNotReady`, `state=retry`, `stage=waiting_source` ve sınırlı `next_at` ile bekletir. Bu bekleme hata denemesini tüketmez. Kaynağı kapalı/silinmiş veya yanlış kanala ait bir VOD bu bekleme yoluna çevrilmez. Doğrulanmış yayın bitiş webhook'u yalnızca etkin ve eşleşen kanal için kalıcı tarama isteği bırakır; tekrarlanan/eski bitiş zamanı yeni istek oluşturmaz. Webhook HTTP çağrısı içinde VOD indirilmez.

Alan yetersizliği ayrı bir `running → waiting_space → queued` geçişidir. `wait_info`, gereken ve görülen boş baytı, ayrılan payı ve sonraki kontrol bilgisini saklar. İşin hazırlık/yükleme modu ve kalıcı çıktıları korunur; alan bekleyen deneme, ağ hata bütçesini azaltmamak için deneme sayacından düşülür. Depolama işçisi varsayılan 60 saniyelik aralıklarla yalnızca yeniden kontrol zamanı gelmiş işleri inceler. Gereken boş alan sağlandığında işi kuyruğa döndürür; medya aşaması kendi alan tahminini tekrar hesaplar. İş için varsayılan bekleme aralığı 300 saniyedir. Bu kontrol dosya silmez; ayrı saklama politikası başlangıçta kapalıdır ve alan bekleyen işleri korur.

YouTube durum kontrolü başlangıçta işin ham `state/result/review` değerlerini aynı satırdan alır. Sonuç, geçici hata veya engellenme yazılırken bu üç değer aynı SQL güncellemesinde karşılaştırılır. Böylece iş arada kuyruğa alınıp yeni Shorts yüklenerek tekrar `uploaded` durumuna dönmüş olsa bile eski sorgu yeni sonucu ezemez. Değişmiş satıra yazma reddedilirse günlük veya sonraki kontrol zamanı da değiştirilmez. İç karşılaştırma verisi public iş yanıtına eklenmez. Paneldeki 200 kayıt sınırı, sunucunun eski yüklemeleri izlemesini sınırlamaz.

## Kanal bağlantısı ve arşiv keşfi

Birincil giriş `https://kick.com/KANAL` veya `https://kick.com/KANAL/videos` bağlantısıdır. Kanal alanı tam VOD bağlantısından ayrıdır. OBS kaydı ve Kick geliştirici hesabı herkese açık arşiv keşfinin koşulu değildir. Özel/abonelik gerektiren kayıtlar ve canlı yayınlar uygun VOD adayları sayılmaz.

`channel_control` ayarı kanal URL'sini, takibin açık/kapalı oluşunu, `import_existing` seçimini ve ayar sürümünü saklar. İlk değerler dosya yapılandırmasından alınır; panelde kaydedilmiş değerler yeniden başlatmada önceliklidir. Kanal formu düzenleme başlangıcındaki sürümü koruyup `expected_revision` gönderir; arka plan yenilemesi taslağın sürümünü ilerletmez. Çakışma taslağı silmez; kullanıcı açıkça kaydedilene dönebilir. API kayıt sırasında `config.json` dosyasını yeniden yazmaz. `kick_vod_scan_limit` ve `kick_vod_watch_seconds` dosya yapılandırmasında kalır.

Kanal kaydı veya açık tarama isteği yalnızca kalıcı bir istek oluşturur; HTTP isteği ağ taramasını beklemez. Arşiv işçisi etkin ayarların kopyasıyla çalışır. Tarama sürerken gelen yeni bir ayar/istek eski taramanın tamamlanmasıyla onaylanmış sayılmaz; sonraki kontrol için korunur. Uzun indirme, YouTube yükleme veya medya kodlama arşiv işçisini durdurmaz. Takibi kapatmak gelecekteki periyodik keşfi durdurur; daha önce oluşturulan işleri iptal etmez. Açık tek seferlik tarama, takip kapalıyken de istenebilir.

Varsayılan `kick_vod_import_existing=true`, ilk başarılı taramadaki erişilebilir VOD'ları da keşfe alır. `false` seçilmiş yeni kanalın ilk taraması yalnızca başlangıç listesi oluşturur. Eski v1 başlangıç listesi v2 duruma taşınır; mevcut arşiv alımı açıldığında başlangıçta atlanan ve hâlâ listede bulunan kayıtlar bir kez yeniden değerlendirilir. İş tablosundaki UUID kimlikleri önceden yüklenmiş bir VOD için yeni iş oluşturulmasını önler. Kanal değiştirilip geri dönüldüğünde önceki aday listesi ve katalog korunur.

`kick_vod.archive(cfg, limit=200)` ile keşif, kuyruğa alma sayısından bağımsızdır. `kick_vod_scan_limit` 1–500 arasıdır; varsayılan 200 uygun VOD saklanır. En çok 2.000 ham satır incelenir. Sağlayıcının sıra düzenine güvenmek yerine uygun kayıtlar zaman damgasına göre sıralanır. Kullanılan yt-dlp VOD çıkarıcısı tek sağlayıcı yanıtı verir; ek geçmiş sayfaları için varsayılan bir sayfalama döngüsü eklenmemiştir.

Katalog alanları `channel`, `url`, `items`, `scanned_at`, `limit`, `scanned_count`, `excluded_count`, `available_count`, `truncated`, `provider_exhausted`, `coverage` ve `history_complete` değerleridir. `coverage=provider_listing`, `history_complete=false` her zaman açıkça döner. `provider_exhausted=true`, alınan listenin sonuna ulaşıldığını belirtir; tüm yayın geçmişinin eksiksiz olduğunu belirtmez. Kendi uygun kayıt/ham satır sınırımız sonucu kısaltıyorsa `truncated=true` olur. Süresi dolmuş, silinmiş veya sağlayıcının hiç döndürmediği kayıtlar bu kapsamın dışındadır.

Doğrulanmış katalog ve en çok 500 bekleyen aday, iş kuyruğuna yazmadan önce aynı SQLite işlemiyle saklanır. Her tur en çok 10 aday, `kick-vod:UUID` parmak iziyle iş tablosuna aktarılır. Kesinti ve kayıp yazma yanıtları bu kimlikle uzlaştırılır. Ağ hatası son başarılı kataloğu silmez; önceden keşfedilmiş adaylar yine sınırlı gruplarla sıraya alınabilir. Katalog HTTP okuması Kick'e yeni istek atmaz; yalnızca güvenli metadata ile güncel iş kimliği/durumunu birleştirir. İmzalı medya URL'si, çerez veya yetkilendirme bilgisi katalogda tutulmaz.

## Kaynak ve yinelenme kuralları

İş kimliği kaynak parmak izinden türetilir; Kick yayın kimliği broadcaster/start zamanından kurulur. Aynı kaynak tekrar gelirse aynı işe bağlanır. Aynı yayın için iki farklı yerel dosya sessizce birleştirilmiş sayılmaz; açıklayıcı hatayla durur. Yerel kaynak, henüz çıktı/YouTube işlemi oluşturmamış başarısız uzak kaynağın yerini alabilir. Uzak kaynak o anda çalışıyorsa ajan tamamlanma bildirimi geçici yeniden denemeye alınır.

İşlenmiş dosyalar manifest ile kaynak/ayarlarına bağlanır. Kaynak veya kritik işlem ayarı değiştiğinde eski yükleme oturumuyla yeni baytlar gönderilmez; yeni iş veya açık uzlaştırma gerekir.

## HTTP uçları

| Yöntem / yol | Yetki | İşlev |
| --- | --- | --- |
| `GET /` | Açık | Panel giriş ekranı |
| `GET /maintenance` | Açık | Bakım/deneme ekranı; verileri okumak ve işlem yapmak ayrıca admin yetkisi gerektirir |
| `GET /guide/youtube` | Açık | Yerel hesap kurulum rehberi |
| `GET /health` | Açık | Asgari canlılık yanıtı |
| `POST /webhook/kick` | Kick RSA imzası | Ham gövde/zaman/kimlik doğrulaması |
| `POST /api/session` | Admin Bearer | Önizleme için imzalı HttpOnly çerez |
| `POST /api/session/logout` | Admin Bearer | Önizleme çerezini kaldır |
| `GET /api/status` | Admin Bearer | Gizli bilgi içermeyen yetenek/ayar durumu |
| `GET /api/readiness` | Admin Bearer | Yerel araç/hesap ayarları ve son kayıtlı kanal doğrulaması; dış istek yapmaz |
| `GET /api/startup` | Admin Bearer | Bu proje/yapılandırmanın Windows oturum açılışı durumu |
| `POST /api/startup` | Admin Bearer | `{action:"install"\|"remove"}`; yalnızca ilgili başlangıç kaydını değiştirir |
| `GET /api/samples` | Admin Bearer | Yerel deneme listesi, çalışan deneme ve durum |
| `POST /api/samples` | Admin Bearer, deneme profili | Kaynak/sınırlar için yerel plan oluştur; 201 |
| `GET /api/samples/{id}` | Admin Bearer | 32 karakterlik deneme kimliğiyle yerel durum |
| `POST /api/samples/{id}/run` | Admin Bearer, deneme profili | Boş JSON nesnesi; yalnızca planlanmış örneği bir kez çalıştır; 202 |
| `GET/HEAD /media/samples/{id}/sample.mp4` | Admin Bearer veya önizleme çerezi | Hazır örneği boyut/SHA-256 ile doğrula; Range desteği |
| `GET /api/storage` | Admin Bearer | Sınırlı disk envanteri ve uygunluk/koruma nedenleri |
| `GET/POST /api/storage/settings` | Admin Bearer; yazma üretim profili | Saklama ayarlarını oku veya `expected_revision` ile kaydet |
| `POST /api/storage/plan` | Admin Bearer, üretim profili | İsteğe bağlı `job_ids` için incelenecek plan oluştur; dosya silmez |
| `POST /api/storage/cleanup` | Admin Bearer, üretim profili | `{plan_token,confirm:true}` ile kayıtlı planı uygula |
| `GET /api/runtime` | Admin Bearer | Kalıcı genel duraklatma ve ayar sürümü |
| `POST /api/runtime` | Admin Bearer | `{paused,expected_revision?}` kaydet; iş çalıştırmadan arşiv işçisini uyandır |
| `GET /api/channel` | Admin Bearer | Kayıtlı kanal tercihleri, sürüm, tarama durumu ve sonraki kontrol |
| `POST /api/channel` | Admin Bearer | `{url,enabled,import_existing,expected_revision?}` tercihlerini kalıcı kaydet; 202 |
| `POST /api/channel/scan` | Admin Bearer | Tek seferlik tarama isteği bırak; 202 |
| `GET /api/channel/vods` | Admin Bearer | Son başarılı yerel katalog, kapsam bilgisi ve VOD–iş eşleşmeleri |
| `GET /api/jobs` | Admin Bearer | Son 200 iş |
| `GET /api/jobs/{id}` | Admin Bearer | İş, günlük, çıktılar, `metadata_locked` ve seçilmiş kapak bilgisi |
| `GET /api/publishing` | Admin Bearer | Başlık/kapak profili, sürüm, sabit `private` ve örnek başlık |
| `POST /api/publishing` | Admin Bearer | `{title_template?,thumbnail_mode?,thumbnail_asset?,expected_revision?}`; kalıcı yerel tercih |
| `POST /api/publishing/cover` | Admin Bearer | Ham JPEG/PNG gövdesi; en çok 2 MiB; `201` varlık bilgisi; profili değiştirmez |
| `GET/HEAD /media/covers/{asset_id}` | Admin Bearer veya önizleme çerezi | Kayıtlı değişmez kapağın doğrulanan baytları |
| `GET /api/streams` | Admin veya ajan Bearer | Yayın eşleştirme verisi |
| `POST /api/kick-vod` | Admin Bearer | `{url}` ile herkese açık Kick VOD'u kuyruğa al; `{id,created}` |
| `POST /api/jobs/{id}/review` | Admin Bearer | Kısmi `{title?,description?,approved_shorts?,thumbnail_asset?}`; eksik alanlar aynı SQLite işlemi içinde korunur |
| `POST /api/jobs/{id}/retry` | Admin Bearer | Engellenmiş/başarısız/hazır veya alan bekleyen işi yeniden dene |
| `POST /api/jobs/{id}/enqueue-upload` | Admin Bearer | Hazır VOD veya yeni onaylanmış Shorts'u yüklemeye al |
| `POST /api/vod` | Admin Bearer | `{stream_id,url}` ile yetkili doğrudan dosya |
| `POST /api/transfers` | Admin veya ajan Bearer | `{name,size,sha256,stream_id,title}` ile transfer oluştur |
| `GET /api/transfers/{id}` | Admin veya ajan Bearer | Kalıcı offset ve tamamlanma durumu |
| `PUT /api/transfers/{id}` | Admin veya ajan Bearer | `Upload-Offset` başlığı, en çok 16 MiB parça |
| `POST /api/transfers/{id}/complete` | Admin veya ajan Bearer | Tam dosyayı doğrula ve kuyruğa al |
| `POST /api/transfers/{id}/reset` | Yalnızca admin | Tamamlanmamış `.part` dosyasını açıkça sıfırla |
| `GET/HEAD /media/{id}/{name}` | Admin Bearer veya önizleme çerezi | Sadece listelenmiş çıktılar, Range desteği |

Panel anahtarı, ajan anahtarı ve OAuth token farklı amaçlara sahiptir. Panelin loopback'ten gelmesi tek başına yetki sağlamaz. Önizleme URL'sine kalıcı anahtar eklenmez. Session çerezi yalnızca medya yolunda kullanılır; mutasyonlar Bearer gerektirir. API açık bir CORS politikası yayımlamaz ve başka origin'den gelen mutasyonları reddeder.

## Ayrı küçük deneme profili

`init-sample`, üretim yapılandırmasının yanına `config.sample.json` yazar; var olan yapılandırma veya veri alanını devralmaz. Yeni profil `execution_profile=sample`, `automation_paused=true` ve `dry_run=true` ile başlar. Veri alanı üretimin yanındaki ayrı `-samples` dizinidir; port varsayılan 8788, üretim bu portu kullanıyorsa 8789 olur. `START_SAMPLE_PANEL.bat` bu profili açar. CLI'da global `--config`, alt komuttan önce gelir.

Başlangıçta ve devam/deneme girişlerinde veri alanı rolü doğrulanır. `execution.profile` kaydı kanonik deneme ve üretim yollarına bağlıdır; ilk bağlama yalnızca üretim tabloları ve ayarlar boşken yapılır. Üretim profili deneme rolü taşıyan DB'yi, deneme profili üretim verisi içeren DB'yi reddeder. Aynı veya iç içe veri yolları, doğrudan bağlı veri dizini, DB ve SQLite yan dosyalarında symlink/reparse, normal dosya olmayan nesne veya birden fazla hardlink kontrol edilir. Bunlar yanlış profil ve temel dosya alias hatalarını engeller; yerel dosyaları değiştirebilen saldırgana karşı ayrı bir işletim sistemi güvenlik sınırı değildir.

Deneme sunucusu üretim kuyruğu kurtarmasını, arşiv, medya/yükleme, platform ve otomatik saklama işçilerini başlatmaz. Üretim kuyruk/kanal/aktarım/yükleme yazma uçları kapalıdır. Kendi devam eylemi yalnızca kendi DB'sindeki duraklatmayı kaldırır. `SampleService`, açık istek üzerine tek bir kapanışı beklenen iş parçacığı başlatır; kapanışta `stop_event` kontrolüyle durur. CLI deneme çalıştırıcısı aynı veri alanının `WorkerLock` kilidini alır; açık deneme paneliyle eş zamanlı çalıştırılmaz.

Her plan 30–60 saniye, 360p veya 480p tavanı, 1–64 MiB toplam HTTP gövdesi ve 30–300 saniye toplam süre sınırına sahiptir. `http_body_bytes`, bütün tüketilen yanıt gövdeleri ile gönderilmek üzere ayrılan küçük POST gövdesini toplar; protokol yükü ve OS/TLS tamponları bu sayıdan ayrıdır. Yalnızca tamamlanmış, desteklenen MPEG-TS HLS alt kümesi alınır; düşük kaynak bulunamazsa HD indirme veya tam VOD geri dönüşü yoktur. FFmpeg yalnızca yerel dosyalarla örneğe özel düşük bitrate/30 fps çıktı üretir; üretimin `preserve` ayarı değişmez.

Planlar tek kullanımlıktır. Başarısız, duraklatılmış veya kesilmiş plan otomatik devam etmez. Bir sabitlenmiş dizin kapsamı çalışma ve kesinti kurtarması boyunca dosya kimliklerini denetler; değişmiş dizin zinciri üzerinden temizlik veya manifest yazılmaz. Manifest yalnızca güvenli istek, sayaçlar ve çıktı kanıtını tutar. Ayrıntılı ağ/dosya sınırları ve kullanıcı komutları: [SAMPLES.md](SAMPLES.md).

`preflight` ve `/api/readiness`, kurulu araçları, yerel OAuth dosyalarının biçimini ve son kayıtlı kanal doğrulamasını gösterir. Yeni OAuth oturumu, token yenileme, Kick/YouTube sorgusu veya indirme başlatmaz; `live_test_performed=false` döner. CLI ilk kullanımında seçilen yerel DB'yi oluşturabilir.

## Gizli yayınlama ve metadata bütünlüğü

`publishing_control` profili `title_template`, `thumbnail_mode`, `thumbnail_asset`, `revision`, `updated_at` alanlarını saklar. Varsayılan şablon `{source_title}`, kapak otomatik, görünürlük daima `private` olur. Şablon yalnızca `{source_title}`, `{channel}`, `{date}` alanlarını ve kaçırılmış süslü parantezleri kabul eder. Son başlık en çok 100 Unicode karakterdir; tarih Türkiye saatine göre hesaplanır.

Özel kapak gerçek tek kare JPEG/PNG olmalıdır; uygulama sınırı 2 MiB, kenar sınırı 8192, toplam piksel sınırı 16 milyondur. Kaydedilen dosya içerik SHA-256 özetiyle adlandırılır. İş klasörüne alınan kapak ayrıca boyut/özet/MIME kaydıyla doğrulanır. Profil kaydı ve varlık yüklemesi ayrı işlemlerdir; kapağı seçmek tek başına varsayılanı değiştirmez.

İnceleme alanı yoksa genel plan miras alınır. `thumbnail_asset=null` o iş için otomatik kapak, varlık kimliği özel kapak seçer; alanın atlanması önceki seçimi korur. Başlık veya açıklama verilmeyen ilk kısmi inceleme bu alanlarda override oluşturmaz. `DB.review` yalnızca gönderilmiş alanları `BEGIN IMMEDIATE` içindeki güncel kayıtla birleştirir. Başlamış yüklemede başlık/açıklama/kapak kilitlidir; izin verilen Shorts seçimi ayrıca kaydedilebilir.

VOD ve etkinleştirilmiş Shorts yüklemeleri açıkça `private` gönderilir. Hazırlanan başlık, açıklama, kapak ve kitle/kategori tercihleri yüklemeden önce kalıcı plana bağlanır. Resumable oturum metadata ve kaynak özetine bağlıdır; başka tercihle sessizce kullanılamaz. Kabul edilen video kimliği kapak çağrısından önce yazılır. Kapak hatası mevcut video kimliği üzerinden tekrar edilir; VOD tekrar gönderilmez. Bütün VOD parçaları, gerekli kapak onayları, başarılı işlenme ve gözlenen `private` görünürlüğü doğrulanmadan iş tamamlanmaz.

Yerel token dosyasının bulunması API doğrulaması sayılmaz. Durum uç noktası ayarların varlığını ve son kaydedilmiş kanal doğrulamasını ayırır; bu okuma Google'a istek atmaz. Her yeni yükleme hesabı/hedef kanalı tekrar kontrol eder. Hesap kurulumu: [YOUTUBE_SETUP.md](YOUTUBE_SETUP.md).

## Depolama ve sınırlar

Duraklatılmış sunucuda webhook ve aktarım yazmaları gövde işlenmeden `503`, `code=automation_paused`, `Retry-After: 300` alır. Ajan bu açık durumu deneme bütçesinden düşmeden `next_at` ile erteler; sıradan 503 hataları geçici hata olarak kalır. Katalog/durum okuma ve yerel inceleme kullanılabilir. Kanal kaydı sırasında yeni tarama isteği saklanabilir fakat duraklatma bitene kadar tüketilmez. Tarama sırasında `Paused` genel ağ hatası olarak yutulmaz; pending adaylar ve istek ACK'i korunur.

YouTube başlangıç kaydı oluşturulduktan sonra yerel kontrol isteğin henüz gönderilmediğini kanıtlarsa `init_not_sent` saklanır; açık devam sonrasında yeni başlangıç güvenlidir. İstek taşıyıcısına girdikten sonraki hata veya belirsiz sonuç bu duruma çevrilmez. `initializing` kaydı uzlaştırma gerektirir. İşlenme kontrolleri sunucunun geçerli bekleme süresini, yapılandırılmış aralıktan kısa olmamak ve en çok bir gün olmak üzere korur.

Yetkili doğrudan dosya yedeği `source.partial` dosyasını duraklatmada korur ancak bu yol byte-range indirme devamı uygulamaz; sonraki denemede baştan indirir. Kick VOD adaptörünün kendi parça devamı ayrı bir yoldur. Bu fark disk ve veri bütçesi hesabında dikkate alınmalıdır.

Her üretim veri klasöründe bir sunucu ve tek medya işleyicisi desteklenir; arşiv, medya, platform/depolama kontrolü ve saklama bakımı ayrı iş parçacıklarında yürür. `vod-watch.lock` ayrıca aynı veri klasöründe çakışan arşiv taramalarını engeller. SQLite WAL, tek sunucu/tek etkin yayıncı hedefi içindir. Ajan, sunucu alımı ve medya çıktıları ayrı alan tüketir. Veritabanı kanal tercihlerini ve keşif kayıtlarını da içerir; token dosyaları ve medya ile birlikte yedeklenmelidir.

Saklama politikası ilk kurulumda kapalıdır; otomatik bakım genel duraklatma veya `dry_run` açıkken çalışmaz. Manuel temizlik, incelenmiş ve süresi geçmemiş plan ile açık onay ister; bu ayrı eylem duraklatılmışken de uygulanabilir. Adaylar yalnızca `completed` işlerin manifestlerinde kayıtlı türetilmiş VOD ve onaylı Shorts dosyalarıdır. Bütün uzak video kimlikleri, yerel yükleme kayıtları, son kaydedilmiş `processed`/`private` yanıtları, VOD kapak onayı, boyutlar ve SHA-256 değerleri uyuşmalıdır. Temizleme yeni uzak durum sorgusu yapmaz; son kayıttan sonraki YouTube değişikliklerini bilemez. Kaynaklar, alımlar, DB/kimlik dosyaları, kapaklar, altyazılar ve manifestler korunur.

Sunucu temizlemeye tuttuğu gerçek `WorkerLock` nesnesini verir; CLI kendi kilidini alır. Dosya değişikliğinden önce kalıcı emeklilik niyeti yazılır. Son iş/ayar/kaynak kontrolleri SQLite yazma işlemi içindedir; yeniden deneme, inceleme ve yeni dosya kaynağı ekleme aynı korumaya uyar. Windows'ta hash alınan dosyanın yazma/silme paylaşımını reddeden handle'ı silmeye kadar tutulur. POSIX'te sabitlenmiş dizinler ve tek dosyalı özel karantina kullanılır. Kesinti kısmi sonuç bırakabilir; kalan karantina otomatik silinmez. Sınırlar ve uzlaştırma: [STORAGE.md](STORAGE.md).

Aktarım dosyası `fsync` edildikten sonra DB offset yazılır. Bu arada kesinti olursa sonraki sorgu gerçek dosya boyutunu temel alır. Son dosya adına taşıma ile iş kaydı arasındaki kesinti de yeniden `complete` çağrısıyla uzlaştırılır. Tamamlanan bir transferin reset edilmesine izin verilmez.

Upload yanıtlarıyla tam bir dağıtık işlem garantisi verilemez. Belirsiz final/oturum durumunda yeni YouTube videosu açmak yerine uzlaştırma istenir. Bu, kopya video riskini azaltır fakat bazı hatalarda müdahale gerektirir.

## Windows oturum açılışı

`startup plan/status/install/remove`, uygulama yapılandırmasını/DB'yi açmadan yönetilir. Yalnızca mevcut kullanıcının HKCU Run alanında kanonik proje/yapılandırma kimliğine ait kayıt kullanılır; başka kayıtların üzerine yazılmaz veya silinmez. Kurulum süreci hemen çalıştırmaz. Oturum açılışında mevcut `.venv` içindeki `pythonw.exe` başlatıcıyı, başlatıcı da sabit argümanlarla `python.exe -m vod.app --config ... serve` sürecini gizli açar; shell kullanılmaz. Kalıcı duraklatma aynen geçerlidir.

Bu mekanizma Windows hizmeti, oturum öncesi açılış veya takvim görevi değildir. Kayıt bulunması Task Manager/politika tarafından çalışmasına izin verildiğini kanıtlamaz. Günlükler sınırlı döndürülür; beklenmeyen çıkışlarda 10/30/60 saniyelik en fazla üç tekrar vardır, normal çıkış ve durdurma kodları yeniden başlatılmaz. Ayrıntılar ve yerel yol sınırları: [WINDOWS_STARTUP.md](WINDOWS_STARTUP.md). Bu geliştirme turunda gerçek kullanıcıya başlangıç kaydı kurulmaz.

## Kalite yolu

Kick VOD adaptörü çözünürlük, FPS ve bit hızına göre en yüksek uygun kaynak biçimini seçer. İndirme aşamasında yeniden kodlama yoktur. Tamamlanmış indirmenin yeniden kullanımında kaynak/format, dosya boyutu, zaman damgası ve SHA-256 doğrulanır. Hazırlama H.264 için akış kopyasını tercih eder; yeniden kodlama gerektiren dosya varsayılan olarak engellenir. Açık uyumluluk seçeneği CRF 18 ile kodlar ve raporda bu yol ayrılır. Çözünürlük/nominal FPS beklenmedik şekilde değişirse iş durur. Sentetik 59,94 FPS regresyonunda bütün çözümlenen karelerin özetleri önce/sonra karşılaştırılır; üretimde her uzun dosya için bu pahalı karşılaştırma yapılmaz. Kick'in önceden sıkıştırdığı kaynak, yayıncının yerel orijinal kaydı değildir; akış kopyası kaybolmuş ayrıntıyı geri getirmez ve YouTube'un sonraki kodlamasını denetlemez.

## Kurulumda kalan doğrulama

0.6.0'ın Windows/Linux sonuçları, ortam atlamaları ve kontrolün sınırları [QA.md](QA.md) içinde tutulur. Önceki denetim [AUDIT-0.5.1.md](AUDIT-0.5.1.md) ve tarihli raporlar geçmiş kanıt olarak korunur. Test sayısının tamamlanması canlı sağlayıcı uyumluluğu veya bütün olası hataların giderildiği anlamına gelmez.

Kullanıcı hazır olduğunda ilk gerçek düşük çözünürlüklü örnek, Google OAuth/doğru kanal, ayrıca seçilmiş küçük private yükleme, YouTube işlenme durumu ve uzun süreli uçtan uca aktarım sınanmalıdır. Örnek modu kendi başına YouTube'a yüklemez. Gerçek RP aday kalitesi ve seçilirse OBS WebSocket oturumu ayrıca değerlendirilir. Windows başlangıcı gerçek oturum açılışında, temizleme ise ancak ayrı açık seçimle doğrulanabilir. Mevcut ana servis durdurulmuş, 19 alan bekleyen iş duraklatılmıştır; bu tur gerçek platform isteği, medya temizliği veya başlangıç kurulumu yapmaz.

## Birincil teknik kaynaklar

- [Kick webhook payloads](https://github.com/KickEngineering/KickDevDocs/blob/main/events/event-types.md)
- [Kick webhook security](https://github.com/KickEngineering/KickDevDocs/blob/main/events/webhook-security.md)
- [Kick OpenAPI](https://api.kick.com/swagger/doc.yaml)
- [OBS WebSocket protocol](https://github.com/obsproject/obs-websocket/blob/master/docs/generated/protocol.md)
- [YouTube resumable uploads](https://developers.google.com/youtube/data/guides/using_resumable_upload_protocol)
- [YouTube revision history](https://developers.google.com/youtube/data/revision_history)
- [Google OAuth](https://developers.google.com/identity/protocols/oauth2)
- [FFmpeg ASS filter](https://ffmpeg.org/ffmpeg-filters.html#ass)
- [faster-whisper](https://github.com/SYSTRAN/faster-whisper)
- [yt-dlp Kick adaptörü](https://github.com/yt-dlp/yt-dlp/blob/master/yt_dlp/extractor/kick.py)
- [YouTube yükleme sonrası kalite](https://support.google.com/youtube/answer/71674)
- [FFmpeg streamcopy](https://ffmpeg.org/ffmpeg.html#Streamcopy)

Önceki araştırma mesajında tarihle ilgili hata vardı: doğrulanmamış API projelerine uygulanan private-upload kısıtının kaldırılması, resmî YouTube değişiklik günlüğünde 2 Kasım 2026 olarak listelenir; Ekim diye aktarılmıştı. Proje davranışı bu tarihe güvenmek yerine seçilen kanal/izinler ve gerçek API yanıtıyla doğrulanmalıdır.
