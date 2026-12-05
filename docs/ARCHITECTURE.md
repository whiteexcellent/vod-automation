# Teknik yapı

## Bileşenler

- `kick_vod.py`: yalnızca hedef kanalın herkese açık VOD bağlantıları, yt-dlp Kick adaptörü, normal HTTPS, en yüksek kaynak seçimi, kısmi aktarım ve disk kontrolü.
- `vod_watch.py`: ilk taramada başlangıç listesi; daha sonra yeni VOD'ları kalıcı kuyruğa ekleme, kaynak kimliğiyle yinelenme kontrolü.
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

`queued → running → prepared` test/hazırlık akışıdır. Gerçek aktarım açıkken `running → uploaded → processing → completed` devam eder. Geçici hata `retry` durumuna ve `next_at` zamanına gider. Sürekli hata `failed`, insan/config müdahalesi isteyen durum `blocked` olur. Asıl hatanın giderilmesinden sonra tekrar denenebilir.

YouTube durum kontrolü, eski bir yanıtın yeniden kuyruğa alınmış işi ezmemesi için yalnızca hâlâ `uploaded/processing` durumundaki satırı günceller. Paneldeki 200 kayıt sınırı, sunucunun eski yüklemeleri izlemesini sınırlamaz.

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
| `GET /api/jobs` | Admin Bearer | Son 200 iş |
| `GET /api/jobs/{id}` | Admin Bearer | İş, günlük ve çıktı listesi |
| `GET /api/streams` | Admin veya ajan Bearer | Yayın eşleştirme verisi |
| `POST /api/kick-vod` | Admin Bearer | `{url}` ile herkese açık Kick VOD'u kuyruğa al; `{id,created}` |
| `POST /api/jobs/{id}/review` | Admin Bearer | Başlık/açıklama/Shorts seçimi |
| `POST /api/jobs/{id}/retry` | Admin Bearer | Engellenmiş/başarısız/hazır işi yeniden dene |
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

Her veri klasöründe bir işleyici desteklenir. SQLite WAL, tek sunucu/tek yayıncı hedefi içindir. Ajan, sunucu alımı ve medya çıktıları ayrı alan tüketir. Veritabanı, token dosyaları ve medya aynı yedek politikasında değerlendirilmelidir; çıktıların otomatik temizlenmesi uygulanmadı.

Aktarım dosyası `fsync` edildikten sonra DB offset yazılır. Bu arada kesinti olursa sonraki sorgu gerçek dosya boyutunu temel alır. Son dosya adına taşıma ile iş kaydı arasındaki kesinti de yeniden `complete` çağrısıyla uzlaştırılır. Tamamlanan bir transferin reset edilmesine izin verilmez.

Upload yanıtlarıyla tam bir dağıtık işlem garantisi verilemez. Belirsiz final/oturum durumunda yeni YouTube videosu açmak yerine uzlaştırma istenir. Bu, kopya video riskini azaltır fakat bazı hatalarda müdahale gerektirir.

## Kalite yolu

Kick VOD adaptörü çözünürlük, FPS ve bit hızına göre en yüksek uygun kaynak biçimini seçer. İndirme aşamasında yeniden kodlama yoktur. Hazırlama H.264 için akış kopyasını tercih eder; yeniden kodlama gerektiren dosya varsayılan olarak engellenir. Açık uyumluluk seçeneği CRF 18 ile kodlar ve raporda bu yol ayrılır. Çözünürlük/nominal FPS beklenmedik şekilde değişirse iş durur. Sentetik 59,94 FPS regresyonunda bütün çözümlenen karelerin özetleri önce/sonra karşılaştırılır; üretimde her uzun dosya için bu pahalı karşılaştırma yapılmaz.

## Kurulumda kalan doğrulama

OBS WebSocket davranışı, gerçek OAuth ve doğru kanal, küçük private video, YouTube işlenme durumu, gerçek RP sesinde aday kalitesi ve disk/aktarım hızına göre uzun süreli deneme. Windows medya işleme ve Chrome masaüstü/mobil panel kontrolü tamamlandı; ayrıntılar `QA.md` dosyasındadır.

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
