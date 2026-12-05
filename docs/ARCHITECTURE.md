# Teknik yapı

## Bileşenler

- `runtime.py`: kalıcı genel duraklatma, sürümlü güncelleme, bozuk kayıtta kapalı kalma ve yeni işlem/ağ aşamalarında kontrol.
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

Alan yetersizliği ayrı bir `running → waiting_space → queued` geçişidir. `wait_info`, gereken ve görülen boş baytı, ayrılan payı ve sonraki kontrol bilgisini saklar. İşin hazırlık/yükleme modu ve kalıcı çıktıları korunur; alan bekleyen deneme, ağ hata bütçesini azaltmamak için deneme sayacından düşülür. Depolama işçisi varsayılan 60 saniyelik aralıklarla yalnızca yeniden kontrol zamanı gelmiş işleri inceler. Gereken boş alan sağlandığında işi kuyruğa döndürür; medya aşaması kendi alan tahminini tekrar hesaplar. İş için varsayılan bekleme aralığı 300 saniyedir. Dosyalar otomatik silinmez.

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
| `GET /health` | Açık | Asgari canlılık yanıtı |
| `POST /webhook/kick` | Kick RSA imzası | Ham gövde/zaman/kimlik doğrulaması |
| `POST /api/session` | Admin Bearer | Önizleme için imzalı HttpOnly çerez |
| `POST /api/session/logout` | Admin Bearer | Önizleme çerezini kaldır |
| `GET /api/status` | Admin Bearer | Gizli bilgi içermeyen yetenek/ayar durumu |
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

Her veri klasöründe bir sunucu ve tek medya işleyicisi desteklenir; arşiv, medya ve platform/depolama kontrolleri ayrı iş parçacıklarında yürür. `vod-watch.lock` ayrıca aynı veri klasöründe çakışan arşiv taramalarını engeller. SQLite WAL, tek sunucu/tek etkin yayıncı hedefi içindir. Ajan, sunucu alımı ve medya çıktıları ayrı alan tüketir. Veritabanı kanal tercihlerini ve keşif kayıtlarını da içerir; token dosyaları ve medya ile birlikte yedeklenmelidir. Çıktıların otomatik temizlenmesi uygulanmadı.

Aktarım dosyası `fsync` edildikten sonra DB offset yazılır. Bu arada kesinti olursa sonraki sorgu gerçek dosya boyutunu temel alır. Son dosya adına taşıma ile iş kaydı arasındaki kesinti de yeniden `complete` çağrısıyla uzlaştırılır. Tamamlanan bir transferin reset edilmesine izin verilmez.

Upload yanıtlarıyla tam bir dağıtık işlem garantisi verilemez. Belirsiz final/oturum durumunda yeni YouTube videosu açmak yerine uzlaştırma istenir. Bu, kopya video riskini azaltır fakat bazı hatalarda müdahale gerektirir.

## Kalite yolu

Kick VOD adaptörü çözünürlük, FPS ve bit hızına göre en yüksek uygun kaynak biçimini seçer. İndirme aşamasında yeniden kodlama yoktur. Tamamlanmış indirmenin yeniden kullanımında kaynak/format, dosya boyutu, zaman damgası ve SHA-256 doğrulanır. Hazırlama H.264 için akış kopyasını tercih eder; yeniden kodlama gerektiren dosya varsayılan olarak engellenir. Açık uyumluluk seçeneği CRF 18 ile kodlar ve raporda bu yol ayrılır. Çözünürlük/nominal FPS beklenmedik şekilde değişirse iş durur. Sentetik 59,94 FPS regresyonunda bütün çözümlenen karelerin özetleri önce/sonra karşılaştırılır; üretimde her uzun dosya için bu pahalı karşılaştırma yapılmaz. Kick'in önceden sıkıştırdığı kaynak, yayıncının yerel orijinal kaydı değildir; akış kopyası kaybolmuş ayrıntıyı geri getirmez ve YouTube'un sonraki kodlamasını denetlemez.

## Kurulumda kalan doğrulama

0.5.1, bağımsız denetimin doğruladığı yedi hatayı düzeltir; ayrıntılar `AUDIT-0.5.1.md` içindedir. Güncel Windows ve Linux sonuçları, ortam atlamaları ve kontrolün sınırları `QA.md` içinde tutulur. 0.3/0.4/0.5.0 raporları geçmiş kanıt olarak korunur.

Gerçek OAuth ve doğru kanal, küçük private video, YouTube işlenme durumu, gerçek RP sesinde aday kalitesi ve disk/aktarım hızına göre uzun süreli uçtan uca deneme hâlâ gerekir. OBS yolu seçilirse gerçek OBS WebSocket oturumu ayrıca doğrulanmalıdır. Herkese açık Jantoo listesi ve VOD metadatası önceki 0.3 çalışmasında alınmıştı; 0.5 çalışmasında yeni platform sorgusu yapılmadı. Gerçek kuyruk duraklatılmıştır; tam VOD'un indirme–hazırlama–YouTube aktarımı henüz tamamlanmadı.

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
