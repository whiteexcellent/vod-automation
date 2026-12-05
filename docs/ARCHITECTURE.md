# Teknik yapı

## Bileşenler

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

`queued → running → prepared` test/hazırlık akışıdır. Gerçek aktarım açıkken `running → uploaded → processing → completed` devam eder. Geçici ağ hatası `retry` durumuna ve `next_at` zamanına gider. Sürekli hata `failed`, insan/config müdahalesi isteyen durum `blocked` olur. Asıl hatanın giderilmesinden sonra tekrar denenebilir.

Alan yetersizliği ayrı bir `running → waiting_space → queued` geçişidir. `wait_info`, gereken ve görülen boş baytı, ayrılan payı ve sonraki kontrol bilgisini saklar. İşin hazırlık/yükleme modu ve kalıcı çıktıları korunur; alan bekleyen deneme, ağ hata bütçesini azaltmamak için deneme sayacından düşülür. Depolama işçisi varsayılan 60 saniyelik aralıklarla yalnızca yeniden kontrol zamanı gelmiş işleri inceler. Gereken boş alan sağlandığında işi kuyruğa döndürür; medya aşaması kendi alan tahminini tekrar hesaplar. İş için varsayılan bekleme aralığı 300 saniyedir. Dosyalar otomatik silinmez.

YouTube durum kontrolü, eski bir yanıtın yeniden kuyruğa alınmış işi ezmemesi için yalnızca hâlâ `uploaded/processing` durumundaki satırı günceller. Paneldeki 200 kayıt sınırı, sunucunun eski yüklemeleri izlemesini sınırlamaz.

## Kanal bağlantısı ve arşiv keşfi

Birincil giriş `https://kick.com/KANAL` veya `https://kick.com/KANAL/videos` bağlantısıdır. Kanal alanı tam VOD bağlantısından ayrıdır. OBS kaydı ve Kick geliştirici hesabı herkese açık arşiv keşfinin koşulu değildir. Özel/abonelik gerektiren kayıtlar ve canlı yayınlar uygun VOD adayları sayılmaz.

`channel_control` ayarı kanal URL'sini, takibin açık/kapalı oluşunu, `import_existing` seçimini ve ayar sürümünü saklar. İlk değerler dosya yapılandırmasından alınır; panelde kaydedilmiş değerler yeniden başlatmada önceliklidir. API kayıt sırasında `config.json` dosyasını yeniden yazmaz. `kick_vod_scan_limit` ve `kick_vod_watch_seconds` dosya yapılandırmasında kalır.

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
| `GET /api/channel` | Admin Bearer | Kayıtlı kanal tercihleri, sürüm, tarama durumu ve sonraki kontrol |
| `POST /api/channel` | Admin Bearer | `{url,enabled,import_existing,expected_revision?}` tercihlerini kalıcı kaydet; 202 |
| `POST /api/channel/scan` | Admin Bearer | Tek seferlik tarama isteği bırak; 202 |
| `GET /api/channel/vods` | Admin Bearer | Son başarılı yerel katalog, kapsam bilgisi ve VOD–iş eşleşmeleri |
| `GET /api/jobs` | Admin Bearer | Son 200 iş |
| `GET /api/jobs/{id}` | Admin Bearer | İş, günlük ve çıktı listesi |
| `GET /api/streams` | Admin veya ajan Bearer | Yayın eşleştirme verisi |
| `POST /api/kick-vod` | Admin Bearer | `{url}` ile herkese açık Kick VOD'u kuyruğa al; `{id,created}` |
| `POST /api/jobs/{id}/review` | Admin Bearer | Başlık/açıklama/Shorts seçimi |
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

## Depolama ve sınırlar

Her veri klasöründe bir sunucu ve tek medya işleyicisi desteklenir; arşiv, medya ve platform/depolama kontrolleri ayrı iş parçacıklarında yürür. `vod-watch.lock` ayrıca aynı veri klasöründe çakışan arşiv taramalarını engeller. SQLite WAL, tek sunucu/tek etkin yayıncı hedefi içindir. Ajan, sunucu alımı ve medya çıktıları ayrı alan tüketir. Veritabanı kanal tercihlerini ve keşif kayıtlarını da içerir; token dosyaları ve medya ile birlikte yedeklenmelidir. Çıktıların otomatik temizlenmesi uygulanmadı.

Aktarım dosyası `fsync` edildikten sonra DB offset yazılır. Bu arada kesinti olursa sonraki sorgu gerçek dosya boyutunu temel alır. Son dosya adına taşıma ile iş kaydı arasındaki kesinti de yeniden `complete` çağrısıyla uzlaştırılır. Tamamlanan bir transferin reset edilmesine izin verilmez.

Upload yanıtlarıyla tam bir dağıtık işlem garantisi verilemez. Belirsiz final/oturum durumunda yeni YouTube videosu açmak yerine uzlaştırma istenir. Bu, kopya video riskini azaltır fakat bazı hatalarda müdahale gerektirir.

## Kalite yolu

Kick VOD adaptörü çözünürlük, FPS ve bit hızına göre en yüksek uygun kaynak biçimini seçer. İndirme aşamasında yeniden kodlama yoktur. Tamamlanmış indirmenin yeniden kullanımında kaynak/format, dosya boyutu, zaman damgası ve SHA-256 doğrulanır. Hazırlama H.264 için akış kopyasını tercih eder; yeniden kodlama gerektiren dosya varsayılan olarak engellenir. Açık uyumluluk seçeneği CRF 18 ile kodlar ve raporda bu yol ayrılır. Çözünürlük/nominal FPS beklenmedik şekilde değişirse iş durur. Sentetik 59,94 FPS regresyonunda bütün çözümlenen karelerin özetleri önce/sonra karşılaştırılır; üretimde her uzun dosya için bu pahalı karşılaştırma yapılmaz. Kick'in önceden sıkıştırdığı kaynak, yayıncının yerel orijinal kaydı değildir; akış kopyası kaybolmuş ayrıntıyı geri getirmez ve YouTube'un sonraki kodlamasını denetlemez.

## Kurulumda kalan doğrulama

Gerçek OAuth ve doğru kanal, küçük private video, YouTube işlenme durumu, gerçek RP sesinde aday kalitesi ve disk/aktarım hızına göre uzun süreli uçtan uca deneme hâlâ gerekir. OBS yolu seçilirse gerçek OBS WebSocket oturumu ayrıca doğrulanmalıdır. Herkese açık Jantoo listesi ve VOD metadatası alındı; tam gerçek VOD'un indirme–hazırlama–YouTube aktarımı henüz tamamlanmadı. Windows medya işleme, panel ve hata kurtarma kontrollerinin güncel kapsamı `QA.md` dosyasındadır.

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
