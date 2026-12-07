# Sınırlı Kick VOD örnekleri — 0.6.0

Bu mod tek bir açık istekle tamamlanmış bir Kick VOD'undan **30–60 saniyelik yerel MP4 önizleme** üretir. Kaynak kanal `channel_slug` ile aynı olmalıdır. Varsayılan kalite tavanı **360p**, diğer seçenek **480p**'dir. Seçilen kaynak zaten bu tavanın altında olmalıdır; yalnızca yüksek çözünürlük varsa büyük kaynak indirilmez.

Örnekler deneme profilinin `data_dir/samples/<kimlik>/` dizininde tutulur. Üretim kuyruğuna iş eklenmez, üretimin `preserve` kalite ayarı değiştirilmez ve YouTube yüklemesi/OAuth başlatılmaz. Deneme profilinin kendi kalıcı duraklatması geçerlidir. Plan hazırlama ve yerel durum okuma duraklatılmışken yapılabilir; örnek çalıştırmak duraklatmayı kaldırmaz. Bu geliştirme turunda gerçek Kick örneği indirilmez; aşağıdaki çalıştırma adımları kullanıcı hazır olduğunda uygulanır.

## Ayrı deneme profilini açma

Windows'ta `START_SAMPLE_PANEL.bat` kullanın. Mevcut sanal ortam gerekir; bu başlatıcı paket kurmaz. `config.sample.json` yoksa ana yapılandırmadan ayrı bir deneme yapılandırması oluşturur, varsa olduğu gibi kullanır. Yeni profil `paused=true`, `dry_run=true` ile başlar; tam VOD kuyruğu, arşiv taraması, AI/Shorts, OBS ve YouTube işçileri açılmaz. Ana sunucuyu bu amaçla başlatmak veya devam ettirmek gerekmez.

| Alan | Varsayılan |
| --- | --- |
| Yapılandırma | Proje içindeki `config.sample.json` |
| Veri alanı | `data-samples`; özel üretim yolunda onun yanındaki `-samples` son ekli dizin |
| Panel | `http://127.0.0.1:8788/maintenance`; üretim portu 8788 ise 8789 |
| Giriş anahtarı | Deneme veri alanındaki `admin-token.txt` |
| Örnek çıktı | `data-samples/samples/<kimlik>/sample.mp4` |
| Boş alan rezervi | Yeni deneme profilinde `minimum_free_gb=0.25`; üretim ayarı değiştirilmez |

Kanal seçimi ilk oluşturmada ana yapılandırma dosyasından kopyalanır; panelde daha önce saklanmış üretim kanal değişikliğini ayrıca okumaz. Deneme profilinin doğru `channel_slug` değerini taşıdığını kontrol edin. Yapılandırma veya hedef deneme dizini zaten varsa `init-sample` üzerine yazmaz. Var olan üretim veri alanını deneme alanı olarak seçmeyin.

Profil yolları aynı veya iç içe olamaz. Ayrı DB, kanonik deneme/üretim yollarına bağlı bir rol kaydı taşır; yalnızca boş üretim tabloları ve boş ayarlar üzerinde ilk kez bağlanır. Üretim verisi bulunan DB, rol/yol uyuşmazlığı, DB veya SQLite yan dosyalarının symlink/reparse/hardlink alias'ları reddedilir. Devam ve örnek başlangıcında rol tekrar kontrol edilir. Bu, yanlışlıkla ana kuyruğu açmaya karşı korumadır; yerel dosya yazma yetkilerini sınırlayan bir işletim sistemi mekanizması değildir.

Panelde bağlantı, başlangıç, süre, çözünürlük tavanı ve bütçeyi kaydederek **önce plan oluşturun**. Plan duraklatılmışken hazırlanabilir. Gerçek denemeye hazır olduğunuzda **Yalnızca deneme internetini aç**, ardından **Bu küçük örneği indir** seçilir. Sayaçlar ve sonuç aynı sayfada görünür; hazır çıktı yerel önizlenebilir. İş bitince deneme profilini tekrar duraklatabilirsiniz. Ana panelin devam düğmesi gerçek üretim işlerini de serbest bırakabileceğinden örnek akışında kullanılmaz.

## CLI ile planlama ve çalıştırma

Global `--config` seçeneği daima alt komuttan **önce** yazılır. İlk satır yalnızca bir kez oluşturma içindir; `START_SAMPLE_PANEL.bat` zaten oluşturduysa atlayın. Diğer komutlar yereldir ve plan oluşturmak Kick'e istek göndermez:

```bat
.venv\Scripts\python.exe -m vod.app --config config.json init-sample
.venv\Scripts\python.exe -m vod.app --config config.sample.json preflight
.venv\Scripts\python.exe -m vod.app --config config.sample.json sample plan --url "https://kick.com/jantoo/videos/11111111-2222-3333-4444-555555555555" --start 0 --seconds 30 --height 360 --mib 24 --timeout 180
.venv\Scripts\python.exe -m vod.app --config config.sample.json sample list
```

Bağlantıdaki UUID örnektir; kullanıcı hazır olduğunda kendi tamamlanmış VOD bağlantısı kullanılır. `preflight`, yalnızca yerel FFmpeg/ffprobe ve kanal seçimini kontrol eder. Google yetkilendirmesi, Kick erişimi veya canlı sağlayıcı uyumluluğu doğrulaması yapmaz.

Planın döndürdüğü 32 karakterlik `id` değerini aşağıdaki `PLAN_KIMLIGI` yerine yazın. **CLI çalıştırması için deneme panelini kapatın:** aynı veri alanında panel ile CLI medya çalıştırıcısı birlikte çalışamaz. Panel açıksa oradaki çalıştırma düğmesini kullanın. Gerçek internet kullanımı ancak şu ayrı akışta başlar:

```bat
.venv\Scripts\python.exe -m vod.app --config config.sample.json resume
.venv\Scripts\python.exe -m vod.app --config config.sample.json sample run --id PLAN_KIMLIGI
.venv\Scripts\python.exe -m vod.app --config config.sample.json pause
.venv\Scripts\python.exe -m vod.app --config config.sample.json sample show --id PLAN_KIMLIGI
```

`pause` adımını deneme başarısız olsa da uygulayın. `run`, hazır çıktı oluşmadığında açıklamalı durum ve çıkış kodu 2 verir. Çalıştırılmış plan tekrar indirilmez; yeni deneme için yeni plan gerekir. `sample run --url ...` de yeni planı tek komutta çalıştırabilir; önce `plan` ile sınırları görmek incelemeyi kolaylaştırır. Bu komutların hiçbiri ana profilin duraklatmasını kaldırmaz veya örneği YouTube'a göndermez.

## İstek ve uygulama sınırları

```json
{
  "source": "https://kick.com/jantoo/videos/11111111-2222-3333-4444-555555555555",
  "start_seconds": 0,
  "duration_seconds": 30,
  "max_height": 360,
  "max_download_bytes": 25165824,
  "timeout_seconds": 180
}
```

Bu kimlik örnektir; gerçek VOD seçimi değildir.

| Alan / kaynak | Sınır |
| --- | --- |
| Süre | 30–60 tam saniye |
| Başlangıç | Sonlu sayı, 0–604740 saniye; istenen pencere tamamlanmış VOD içinde olmalı |
| Kalite tavanı | 360 veya 480 piksel yükseklik; genişlik en çok tavan × 16/9, yukarı yuvarlanmış |
| Toplam HTTP gövde bütçesi | Varsayılan 24 MiB; istek başına 1–64 MiB |
| Toplam süre | Varsayılan 180 saniye; 30–300 saniye, monoton saat |
| HTTP istek girişimi | Çalışma başına en çok 96; yeniden deneme yok |
| Yönlendirme | Bir istek için en çok 2; yalnızca aynı güvenilir sunucu adı |
| Metadata yanıtı | Her biri en çok 2 MiB |
| HLS playlist | Her biri en çok 2 MiB; en çok 60000 satır |
| Tek segment | En çok 8 MiB, 0,25–20 saniye |
| Seçilen segment | En çok 64; yalnızca örnek zaman aralığıyla örtüşenler |
| Playlist segment sayısı | En çok 20000 |
| Son MP4 | En çok 16 MiB; doğrulanan süre istenen süreden en çok ±0,25 saniye farklı |

**Bayt bütçesinin kapsamı:** `downloaded_bytes`, uygulamanın tükettiği tüm HTTP yanıt gövdesi baytlarını sayar. Metadata, ana playlist, seçilen medya playlist'i, segmentler, hata yanıtları, yönlendirme yanıtları ve daha sonra yarıda kalan yanıtlarda okunmuş baytlar buna dahildir. `request_body_bytes`, anonim oynatma çözümleme POST isteğinin gönderilmek üzere ayrılmış küçük JSON gövdesini de sayar. `http_body_bytes` bu iki sayının toplamıdır ve `max_download_bytes` sınırını aşamaz. Gönderim daha sonra başarısız olsa da ayrılmış POST gövdesi bütçeye yazılır.

**Bu sayaç internet sağlayıcısının trafik sayacı değildir.** HTTP başlıkları, HTTP chunk çerçevesi, DNS, TCP/TLS protokol yükü ve uygulama durduğunda işletim sistemi/TLS katmanında zaten tamponlanmış baytlar bu sayaca dahil değildir. HTTP katmanında gövde için önden tamponlu okuma yapılmaz; her gövde okuması kalan bütçeyle sınırlıdır. Bilinen `Content-Length` kalan bütçeden büyükse gövde okunmadan durulur. Uzunluğu bilinmeyen yanıt tam sınırı doldurursa, sonunu öğrenmek için fazladan bayt okunmaz; çalışma sınır hatasıyla durur. Başlık/chunk satırı yükü ayrıca yanıt başına 64 KiB ile sınırlanır. Her yeni, kullanıcı tarafından istenmiş plan ayrı bütçeye sahiptir; günlük veya aylık toplam internet kotası tutulmaz.

Disk ön kontrolü HTTP bütçesi + 16 MiB çıktı + 8 MiB çalışma payı + `minimum_free_gb` boş alan rezervini gerektirir. İndirme ve medya işleme sırasında rezerv yeniden kontrol edilir. Örneğin varsayılan 24 MiB bütçede rezervin üzerinde 48 MiB başlangıç payı gerekir. Bütün VOD saklanmaz. Segment sınırları nedeniyle indirilen kısa kaynak aralığı örnekten biraz uzun olabilir; tam örnek yerel olarak kesilir, geçici kaynak silinir.

## Desteklenen kaynaklar ve başarısızlık davranışı

Çözümleme, güncel açık kaynak [yt-dlp KickVODIE/KickBaseIE uygulamasındaki](https://github.com/yt-dlp/yt-dlp/blob/master/yt_dlp/extractor/kick.py) anonim oynatma şemasını dar kapsamla izler: `web.kick.com` üzerinde VOD oynatma yanıtı (`POST /api/v1/stream/{id}/playback`) ve ilgili kanalın tek, boyutu sınırlı video listesi (`GET /api/v1/channels/{creator_id}/videos`). Doğrulanmış sağlayıcı sınırı: `v1/channels/{creator_id}/videos` yanıtı yalnızca `data` ve `message` döndürür; `cursor` veya `page` tabanlı sayfalama desteklemez (`?page=2`, `?cursor=1` aynı tek sayfa listeyi döndürür) ve `web.kick.com` üzerinde tekil VOD metadata uç noktası (`/api/v1/videos/{id}`, `/api/v1/video/{id}`) 404 döndürür. Bu nedenle örnek akışı yalnızca sağlayıcının tek listesinde dönen VOD'ların kimlik, kanal slug'ı, `public` erişim, `is_live: false` ve süresini doğrular; 1. sayfa dışındaki eski VOD'lar tahmin veya sayfalama zorlamasıyla çözümlenmez (`error_code=source`). Bu uygulama paket indirmez ve yt-dlp ağ istemcisini kullanmaz. Şema değişikliği, erişim engeli veya doğrulanamayan kayıt hata üretir; çerez, hesap, tarayıcı taklidi ya da engel aşma uygulanmaz. Bu dar şema ve `30s`/`360p` sınırlı örnek akışı gerçek bir Kick VOD üzerinde doğrulanmıştır.

Medya adresleri yalnızca sağlayıcının döndürdüğü HTTPS `stream.kick.com`, `vod.kick.com`, `web.kick.com`, tek düzey `*.cloudfront.net` veya `*.playback.live-video.net` sunucularından kabul edilir. Her DNS adresi herkese açık tekil adres olmalıdır; private/loopback/multicast/rezerve adres reddedilir. TLS sertifikası asıl sunucu adıyla doğrulanır ve soket yalnızca doğrulanmış IP'lere bağlanır (bağlantı öncesi hatada doğrulanmış adaylar arasında güvenli geçiş yapılır, ikinci DNS çözümlemesi yoktur). HTTP yönlendirmeleri aynı sunucu adı içinde kalır; playlist alt kaynakları yalnız yukarıdaki güvenilir HTTPS adreslerine gidebilir. API için yalnızca sabit `web.kick.com` endpoint'leri kullanılır. Proxy, yetkilendirme ve çerez kullanılmaz.

[RFC 8216 HLS](https://www.rfc-editor.org/rfc/rfc8216) biçiminin bilerek dar bir alt kümesi desteklenir: çözünürlük, bant genişliği ve H.264/AAC codec bilgileri olan ana playlist; içinde ses bulunan tek video varyantı; `.ts` MPEG-TS segmentleri; tamamlanmayı gösteren `#EXT-X-ENDLIST` (tamamlanmış `#EXT-X-PLAYLIST-TYPE:EVENT` ve `#EXT-X-ENDLIST` dahil). Kaynaklar en fazla 7 günlük VOD süresine kadar doğrulanır, ancak playlist boyutu ve segment sayısı sınırları daha önce dolabilir. En yüksek uygun düşük çözünürlük seçilir; aynı çözünürlükte daha düşük ilan edilen bant genişliği tercih edilir. Seçimden sonra başka kaliteye otomatik geçiş yoktur.

Şifreleme/anahtar etiketleri, DRM, fMP4/init-map, byte-range, ayrı ses playlist'i, orta-akış discontinuity, gap, canlı/bitmemiş playlist (`#EXT-X-ENDLIST` olmayan `EVENT` dahil), LL-HLS, playlist değişkenleri, iç içe medya playlist'leri, bilinmeyen HLS uzantıları ve bozuk metadata reddedilir. Yalnızca tamamlanmış, şifresiz bir listede ilk gerçek `.ts` VOD segmentlerinden önce gelen tek bir başlangıç SSAI pre-roll `#EXT-X-DISCONTINUITY` bloğu atlanır ve VOD zamanlaması gerçek içeriğin 0. saniyesinden başlatılır. Bu sınırların dışındaki bir kaynak için bütün VOD indirme veya FFmpeg'e ağ bağlantısı verme gibi bir geri dönüş yolu yoktur.

Seçilen her segmentin TS paket yapısı kontrol edilir. Sonra yalnızca yerel `input.ts` FFprobe ile ses, codec, boyut ve süre açısından doğrulanır. Yerel FFmpeg, tek iş parçacığıyla H.264/AAC MP4 üretir; görüntü 30 fps, CRF 28 ve sınırlı bitrate ile örneğe özel hazırlanır. Üretim CRF/kalite ayarları kullanılmaz veya değiştirilmez. FFmpeg/FFprobe yalnızca `file,pipe` protokollerine ve beklenen yerel biçimlere izin verir. Sonuç FFprobe ve SHA-256 ile doğrulanır.

## Yerel kayıt ve yeniden başlatma

Her planın rastgele 32 karakterlik kimliği, kaynak URL imzası ve ayar imzası vardır. `manifest.json` yalnızca güvenli istek, sayaçlar, sabit durum mesajı ve doğrulanmış çıktı özelliklerini tutar. İmzalı CDN bağlantıları, sağlayıcı yanıtları, çerezler veya token'lar yazılmaz. Plan ve dosya yollarında traversal, symlink ve junction kabul edilmez. Dizin POSIX sistemlerde `0700`, atomik manifest dosyası `0600` ile oluşturulur; Windows'ta ayrıca kullanıcı veri dizininin erişim izinleri geçerlidir.

Çalışma ve kesinti kurtarması boyunca dizin/üst dizin kimlikleri sabitlenir. Temizleme veya atomik manifest yazımı öncesinde değiştirilmiş dizin zinciri reddedilir; kalan dosyalar inceleme için korunur, başka bir konuma hata manifest'i yazılmaz. POSIX medya işlemi sabitlenmiş dizin üzerinden bilinen göreli dosyaları kullanır; Windows dizin handle'ları yeniden adlandırma/junction değişimini engeller. Çalışma kilidi bağlantı, hardlink ve normal dosya olmayan nesneleri kabul etmez.

Durumlar `planned`, `running`, `ready`, `failed`, `paused` ve `interrupted` olabilir. Bir plan yalnızca bir kez çalışır. Hata/duraklatma sonrasında yeniden deneme için yeni bir açık plan gerekir. Aynı veri dizininde eş zamanlı örnekler OS kilidiyle engellenir. Süreç kapanınca kilit serbest kalır; eski `running` kaydı ilk yerel durum okumasında `interrupted` olarak işaretlenir. Başlangıçta otomatik ağ işi veya indirme yeniden başlatılmaz. Başarısız çalışmanın yalnızca kendi geçici örnek dosyaları silinir.

## Python arayüzü

Aşağıdaki iç arayüzde `cfg` ayrı deneme yapılandırmasıdır. Kullanıcıya açık CLI/API, profil ve veri alanı rolünü girişte doğrular; üretim profili üzerinden örnek başlatmaz.

```python
plan = samples.create_plan(cfg, payload)  # Yerel; duraklatılmışken de kullanılabilir.
result = samples.run(cfg, plan["id"], progress=callback, db=db, stop_event=stop_event)
rows = samples.list_samples(cfg, limit=50)
state = samples.get_sample(cfg, plan["id"])
path = samples.sample_file(cfg, plan["id"])  # Yalnızca ready; boyut + SHA-256 kontrolü.
```

`run` senkrondur; HTTP katmanı arka plan thread'inde çağırabilir. `progress` güvenli durumun ayrılmış bir kopyasını alır. `stop_event` kapanışta yalnızca bu örneği durdurur; genel pause ayarını değiştirmez. `db` verilmezse mevcut `queue.sqlite` yalnızca pause durumunu okumak için salt okunur açılır; üretim DB'si oluşturulmaz/migrate edilmez. Terminal operasyon hataları manifest'e yazılıp döndürülür. Hatalı istek/kimlik, bozuk kayıt ve başka çalışan örnek daha başlamadan hata yükseltir.

## Çevrimdışı doğrulama

```text
/usr/bin/python3 tools/offline_check.py --pattern test_samples.py
```

Testler yalnızca bellekte HTTP fixture'ları, geçici SQLite veritabanları ve yerel FFmpeg test görüntüsü kullanır. Gerçek kaynak seçilmez; Kick'e metadata/medya isteği, OAuth, YouTube yüklemesi veya paket/model indirmesi yapılmaz. Başlıca kontroller toplam bayt sayımı, yarım yanıt ve sıfır yeniden deneme, yönlendirme/DNS sınırları, askıda başlık isteğinin toplam zaman aşımı, canlı/şifreli/bozuk playlist reddi, duraklatma, dosya yolu güvenliği, üretim kuyruğunun korunması ve gerçek segmentlerden tam süreli düşük çözünürlüklü MP4 üretimidir.
