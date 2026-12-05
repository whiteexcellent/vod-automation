# VOD Automation Studio — 0.2.0 geliştirme sürümü

Kick'teki herkese açık FiveM RP VOD'larını takip eden, en yüksek kaynak kalitesinde alan, YouTube ve Shorts için hazırlayan hibrit sistem. Moderatörün bilgisayarında OBS kaydı bulunması gerekmez; yayıncı tarafındaki OBS ajanı ek kaynak olarak kullanılabilir.

**Durum:** V1–V6 akışını kapsayan geliştirme sürümüdür. Güncel doğrulama sonuçları `docs/QA.md` dosyasındadır. Canlı Kick/YouTube hesabı ve gerçek OBS oturumu henüz bağlanmadı; otomasyon varsayılan olarak test modunda başlar.

## Bu sürümde neler var?

| Alan | Uygulanan işlev |
| --- | --- |
| V1 — kaynak ve yükleme | Herkese açık Kick VOD bağlantısı, yeni VOD takibi, isteğe bağlı resmî Kick olayları/OBS ajanı, YouTube resumable upload |
| V2 — süreklilik | SQLite kuyruk, gerçek işlem kilidi, yeniden başlatma kurtarması, tekrar deneme, SHA-256 ile ajan aktarımı, aynı yayını tekrar yüklemeyi önleyen kimlikler |
| V3 — panel | Türkçe ekran, kuyruk/durum, arama ve filtre, video ve Shorts önizlemesi, inceleme, yeniden deneme, yüklemeye gönderme |
| V4 — içerik hazırlama | Kaynak kalitesi/FPS koruması, kalite raporu, Kick başlığından metadata, Türkçe kapak, uzun VOD'u parçalara ayırma, bölüm zamanları |
| V5 — aday seçimi | Yerel Whisper ile Türkçe konuşma çözümü, kelime zamanları ve açıklanabilir aday puanlama |
| V6 — Shorts | Oyun karesini koruyan bulanık arka planlı dikey video, gömülü Türkçe altyazı, klip seçimi, isteğe bağlı otomatik yükleme |

V5, konuşma metnine dayalı bir ilk seçicidir. RP olay örgüsünü güvenilir şekilde anlayan görsel/anlamsal bir editör veya telif denetleyicisi değildir. Gerçek yayın örnekleriyle kalite ayarı gerekir. Tamamen otomatik Shorts seçimi açılabilir; buna rağmen seçicinin kalitesi içerik üzerinden değerlendirilmelidir.

## Mimari

Ana kaynak, `jantoo` kanalındaki herkese açık Kick VOD'larıdır. Panelden tek VOD bağlantısı eklenebilir. Yeni yayın takibi açıkken sunucu arşivi beş dakikada bir kontrol eder. İlk başarılı tarama mevcut arşivi başlangıç listesi olarak kaydeder; eski yayınların hepsini indirmez. Sonraki taramalarda yeni görülen VOD'lar kalıcı kuyruğa girer. Aynı video tekrar geldiğinde aynı iş bulunur.

Alım, güncel yt-dlp Kick adaptörüyle normal herkese açık HTTPS erişimi üzerinden yapılır. En yüksek çözünürlük/FPS seçilir; erişim gerektiren veya artık bulunmayan VOD açıklayıcı hatayla durur. İndirme ve hazırlanacak kopya için disk alanı önceden hesaplanır. Kısmi aktarım tekrar denemelerde korunur. Platform değişiklikleri adaptör güncellemesi gerektirebilir.

Yayıncı isterse **OBS ajanı** da kullanılabilir. Kayıt bittiğinde dosyayı kalıcı yerel kuyruğuna alır, sunucudaki bitmiş Kick yayınıyla eşleştirir ve parçalı aktarımı başlatır. Sunucu boyut/SHA-256 doğrulamasından sonra dosyayı işleme kuyruğuna ekler. Bu yol için yayıncı bilgisayarında kurulum gerekir; moderatör tarafındaki VOD akışının koşulu değildir.

İşleyici VOD, kapak, konuşma çözümü ve Shorts dosyalarını hazırlar. Test modu açıksa burada durur. Yükleme açıksa YouTube'a gönderir, ardından bağımsız durum kontrolü videonun işlenmesini takip eder. Uzun medya işlemi Kick sorgularını durdurmaz.

Panelin kabul ettiği biçim `https://kick.com/KANAL/videos/VIDEO-KIMLIGI` şeklindedir. Canlı yayın sayfası, kanal ana sayfası veya rastgele m3u8 bağlantısı tek VOD girişine kabul edilmez. Kaynak kanal ayrıca metadata üzerinden doğrulanır. Yedek olarak yetkili doğrudan dosya bağlantısı ve yerel kayıt alımı da korunur.

## Windows'ta kurulum

Gerekenler: Python 3.12+, PATH üzerinde `ffmpeg` ve `ffprobe`, uzun kayıtlar için yeterli disk. Kayıt, işlenmiş VOD ve Shorts aynı anda tutulacağı için kaynak dosya boyutunun birkaç katı boş yer ayırın. Sistem orijinal kaydı otomatik silmez.

1. Projeyi `C:\Users\zulak\Downloads\vod-automation` klasöründe kullanın. Güncellemede mevcut `data`, yapılandırma, OAuth dosyaları ve `.git` korunmalıdır.
2. `SETUP.bat` sanal ortamı ve temel/OBS bağımlılıklarını kurar. Yapılandırma yoksa oluşturur; mevcut ayar dosyasının üzerine yazmaz.
3. `START_PANEL.bat` paneli başlatır: `http://127.0.0.1:8787`.
4. İlk başlatmada `data\admin-token.txt` oluşturulur. İçindeki anahtarla panele giriş yapılır. Bu anahtarı veya OAuth dosyalarını sohbete/Git'e göndermeyin.

Komut satırı karşılığı:

```bat
python -m venv .venv
.venv\Scripts\python.exe -m pip install -r requirements-obs.txt
.venv\Scripts\python.exe -m vod.app init
.venv\Scripts\python.exe -m vod.app doctor
.venv\Scripts\python.exe -m vod.app serve
```

Tek dosyayla hesap bağlantısız deneme:

```bat
.venv\Scripts\python.exe -m vod.app enqueue "D:\OBS\tamamlanmis-kayit.mkv" --title "FiveM RP"
.venv\Scripts\python.exe -m vod.app once
```

`once`, aynı veri klasöründe çalışan `serve` varken ikinci bir işleyici açamaz. Sunucu zaten çalışıyorsa yalnızca `enqueue` yeterlidir.

## OBS olmadan moderatör akışı

1. `START_PANEL.bat` ile sunucuyu çalıştırın ve panel anahtarıyla giriş yapın.
2. `config.json` içinde `channel_slug=jantoo` ve `kick_vod_watch_enabled=true` bu bilgisayar için ayarlandı. Sunucu açıkken arşiv varsayılan olarak 300 saniyede bir taranır. İlk başarılı taramadan sonra görünen yeni yayınlar otomatik sıraya alınır.
3. Eski bir yayını almak için Kick'te ilgili kaydı açıp VOD bağlantısını paneldeki alana yapıştırın.
4. `dry_run=true` iken indirme ve hazırlama yapılır; YouTube'a gönderilmez. Hesap bağlandıktan sonra yükleme modu ayrıca açılır.

Komut satırı karşılıkları:

```bat
.venv\Scripts\python.exe -m vod.app scan-vods
.venv\Scripts\python.exe -m vod.app enqueue-vod "https://kick.com/jantoo/videos/VIDEO-KIMLIGI"
```

`scan-vods` yalnızca sınırlı arşiv taraması yapar; ilk tarama eski videoları kuyruğa almaz. Yeni VOD indirme veya işleme işini çalışan sunucu yürütür. Sunucu kapalıyken arka planda tarama yapılmaz; Windows başlangıç servisi bu sürümde kurulmaz. Tarama son 10 uygun VOD ile sınırlıdır; uzun süre kapalı kalan sistemin daha eski eksikleri panelden eklenebilir.

Kick geliştirici uygulaması bilgileri bu herkese açık VOD akışı için gerekli değildir. Resmî webhook ve OBS eşleştirmesi kullanılırsa aşağıdaki ek ayarlar gerekir.

## Görüntü kalitesini koruma

Varsayılan `video_reencode_policy=preserve` ayarı H.264 uyumlu kaynağı yeniden kodlamadan MP4'e taşır. Çözünürlüğü küçültmez, 60 FPS'i 30'a düşürmez, sabit bir düşük bit hızı dayatmaz. `quality.json` ve panel; kaynak/çıktı çözünürlüğünü, FPS'i, biliniyorsa video bit hızını ve kullanılan yolu gösterir. Her bölümün çözünürlüğü ile nominal FPS'i doğrulanır.

Kaynak görüntünün uyumluluk için yeniden kodlanması gerekiyorsa varsayılan akış durur. İnceleyerek `video_reencode_policy=compatible` seçilirse H.264 CRF 18/medium kullanılır; görüntünün yeniden kodlandığı raporda belirtilir. HDR kaynağa sessiz SDR dönüşümü uygulanmaz. Altyazılı dikey Shorts görsel değişiklik içerdiği için ayrı olarak yeniden kodlanır; uzun VOD'un kalite politikasıyla karıştırılmamalıdır.

YouTube yüklenen dosyadan kendi görüntü sürümlerini oluşturur. API'nin genel işleme durumunun tamamlanması, oynatıcıda belirli bir çözünürlük/codec'in hazır olduğuna dair garanti değildir. Kaynakta kaybolmuş ayrıntı daha yüksek bit hızı veya yapay büyütmeyle geri gelmez. Ayrıntılı yaklaşım ve ölçülen örnek: [docs/QUALITY.md](docs/QUALITY.md).

## İsteğe bağlı OBS / resmî API kurulumu

Sunucu ve ajan aynı bilgisayarda da çalışabilir; ayrı bilgisayarlarda da. Her birinin kendi veri klasörü bulunmalı.

Bu bilgisayarda oluşturulan yerel ayarlar Kick `jantoo` ve YouTube `@imjanto` hedefleri içindir. `config.json` ile `config.agent.json` aynı aktarım anahtarını kullanır. Kanal kimlikleri ve hesap bağlantıları henüz doğrulanmadığı için gerçek yükleme kapalıdır. YouTube handle'ı OAuth sırasında resmî API'den çözümlenir; farklı bir kanal seçilirse mevcut token değiştirilmez.

**Sunucu yapılandırması:** `config.json`

- `channel_slug`, `broadcaster_id`: gerçek Kick kanalı.
- `kick_client_id`, `kick_client_secret`: Kick geliştirici uygulaması.
- `agent_token`: en az 24 karakterli, güçlü ve ajandakiyle aynı anahtar.
- `data_dir`: geniş veri diski; varsayılan `data`.
- `dry_run`: başlangıçta `true`.
- `vod_allowed_hosts`: yalnızca yetkili doğrudan dosyanın tam HTTPS alan adları.

**Ajan yapılandırması:** `config.agent.example.json` dosyasından `config.agent.json` oluşturun.

- `server_url`: aynı bilgisayarda `http://127.0.0.1:8787`; uzakta HTTPS adresi.
- `agent_token`: sunucuyla aynı anahtar.
- `recordings_dir`: OBS kayıt klasörü.
- `obs_enabled`: `true`.
- `obs_host`, `obs_port`, `obs_password`: OBS WebSocket ayarları.
- `channel_slug`: aynı Kick kanalı.
- `data_dir`: örneğin `data-agent`; sunucudan ayrı olmalı.

OBS'de yayınla birlikte kayıt almayı ve WebSocket sunucusunu açın. Ajan mevcut kaydı/yayını başlatmaz veya durdurmaz; tamamlanma olayını dinler. Kaçırılmış bir olayı telafi etmek için OBS'nin kayıt yapmadığını doğrular ve dosyanın iki ölçüm arasında değişmediğini kontrol eder. OBS bağlantısı yoksa yalnızca dosya yaşına bakarak kayıt göndermez.

Bu sürümde otomatik bölünmüş OBS dosyaları birleştirilmez. OBS otomatik dosya bölmesini kapatın veya tam kaydı önceden birleştirin. Aynı yayına iki farklı dosya geldiğinde ikinci dosya sessizce başarılı sayılmaz. Eşleşmiş bir dosya yayın süresinin %85'inden kısaysa incelemeye ayrılır; bu kontrol tamlık garantisi değildir.

Bir tamamlanmış kaydı açıkça elle ajan kuyruğuna eklemek için:

```bat
.venv\Scripts\python.exe -m vod.app --config config.agent.json agent-enqueue "D:\OBS\kayit.mkv" --title "FiveM RP"
.venv\Scripts\python.exe -m vod.app --config config.agent.json agent
```

`agent-jobs` kuyruğu listeler, `agent-retry KAYIT_KIMLIGI` engellenmiş/değişmemiş dosyanın tekrarını başlatır. Kaynak dosya değiştiyse yeniden eklenmelidir. Kick eşleştirmesi istenmeyen açıkça elle yürütülen denemelerde hem ajan hem sunucuda `recording_allow_unmatched=true` kullanılabilir; otomatik kullanımda kapalı tutun.

### Kick webhook

Kick geliştirici uygulamasına herkese açık HTTPS `/webhook/kick` adresini girin. Sonra:

```bat
.venv\Scripts\python.exe -m vod.app subscribe
```

Abonelik varsa ikinci kez açılmaz. İmza, ham gövde/mesaj kimliği/zaman üzerinden doğrulanır; yayınevi kimliği ve olay sürümü kontrol edilir. İmza anahtarı resmî uçtan alınır ve gerektiğinde yenilenir. Başarılı iki çevrimdışı sorgu yedek bitiş algılaması sağlar; API hatası yayın bitişi sayılmaz. HTTP sorgularından çıkarılan bitiş zamanı yaklaşık bir gözlemdir.

Uzak kurulumda ters proxy yalnızca gereken uçları yayınlamalı; agent token ve panel token farklıdır. Panelin yerel adresinden gelen istekler de kimlik doğrulaması ister. HTTPS üzerinden panel kullanılacaksa `public_origin` tam origin olarak ayarlanmalı. Büyük aktarım gövdeleri için proxy sınırını en az 16 MiB + başlık payı ve zaman aşımını aktarım hızına göre ayarlayın. Bu depo ters proxy/TLS sertifikası dağıtımını otomatik yapmaz.

## YouTube bağlantısı

Google Cloud'da YouTube Data API v3 açık, masaüstü OAuth istemcisi hazır olmalı. İstemci dosyası `client_secret.json` olarak tutulabilir.

```bat
.venv\Scripts\python.exe -m vod.app authorize
```

Tarayıcıda yayıncının doğru YouTube kanalı seçilir; komut seçilen kanal kimliğini döndürür. `youtube_channel_handle` ayarlıysa bu handle'ın resmî API'de çözümlenen kimliğiyle seçilen kanal karşılaştırılır; bu kurulumda hedef `@imjanto`dur. `youtube_channel_id` komutun doğruladığı kimliğe ayarlanır. `youtube_made_for_kids` içerik sahibi tarafından `true` veya `false` seçilmelidir; `null` iken yükleme engellenir.

İlk canlı denemede `privacy=private` ile küçük bir video kullanın. Yüklemeyi açmak için `dry_run=false` ayarlanıp sunucu yeniden başlatılır. Önceden hazırlanmış kayıt panelden yükleme kuyruğuna alınabilir. Yeni kayıtlar doğrudan akışa girer. `privacy=public` ya da `unlisted` seçimi yapılandırmadan yapılabilir.

Sistem OAuth kanalını doğrular; upload kimliğini kanalına bağlar; yükleme oturumu ve son video kimliğini SQLite'ta saklar. Son yanıt kaybolursa aynı oturum sorgulanır. Süresi dolmuş/belirsiz oturum için otomatik yeni video açılmaz. Studio'da önceki yüklemenin sonucu incelenmelidir. Eski sürümden kalan ve kanal bağı olmayan upload satırları da bu incelemeyi gerektirir.

`uploaded`: baytlar kabul edildi. `processing`: YouTube hâlâ işliyor. `completed`: API işleme başarı durumunu bildirdi. Bu durum telif uygunluğu, reklam uygunluğu veya herkese açık yayında olma garantisi vermez; görünürlük ayrıca gösterilir.

## Konuşma analizi ve Shorts

```bat
.venv\Scripts\python.exe -m pip install -r requirements-ai.txt
```

`ai_enabled=true` ve `shorts_enabled=true` gerekir. `whisper_model` yerel model yolu ya da `small` gibi model adı olabilir. `ai_allow_model_download=false` varsayılanı otomatik büyük model indirmeyi önler. Model hazır değilse VOD taslağı uyarıyla hazırlanır; gerçek konuşma çözümü yapılmış gibi gösterilmez. Modeli indirmeyi seçtiğinizde `ai_allow_model_download=true` kullanılabilir.

Whisper varsayılan olarak CPU/int8 ile çalışır; GPU için uygun CUDA kurulumunun ayrıca doğrulanması gerekir. Uzun ses 15 dakikalık, kısa örtüşmeli parçalarda çözümlenir; ara sonuçlar saklanır. `audio_stream_index` sıfırdan başlayan ses parçasını (audio track) seçer; stereo kaydın sağ/sol kanalını seçmez. Müzik ve oyun sesi OBS'de aynı parçaya kaydedilmişse bu ayar onları sonradan ayıramaz.

Shorts seçenekleri:

| Ayar | İşlev |
| --- | --- |
| `max_shorts` | Yayın başına 0–10 aday |
| `shorts_duration` | 15–60 saniye |
| `shorts_width`, `shorts_height` | Varsayılan 1080×1920 |
| `upload_shorts` | Üretilen klipleri YouTube'a da yükle; başlangıçta kapalı |
| `shorts_require_review` | Açıkken panelde seçilmiş klipler yüklenir |
| `shorts_privacy` | Shorts görünürlüğü; varsayılan private |

Tam otomatik klip yükleme için `upload_shorts=true` ve `shorts_require_review=false` ayarlanır. İncelemeli akışta uzun VOD yüklenmiş olsa bile panelde ek Shorts seçilebilir; mevcut VOD ikinci kez yüklenmez. Yayınlanmış başlık/açıklamanın güncellenmesi bu panelin kapsamı dışındadır.

## API ve işletim

Uçlar ve ayrıntılı akış: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

- Orijinal videolar, tamamlanan alımlar ve çıktılar otomatik silinmez. Disk dolduğunda iş engellenir; hata panelde görünür.
- Düşük disk payını yalnızca küçük testlerde azaltın. Gerçek yayınlar için ayrı disk önerilir.
- Ajan/sunucu normal kapanıp açılabilir. OS işlem kilidi iki işleyicinin aynı dosya üzerinde çalışmasını önler.
- Sunucu kapanırken mevcut medya/yükleme işi bitene kadar bekleyebilir. Zorla kapanırsa sonraki başlatmada kuyruk kurtarılır; belirsiz dış işlem yeniden başlatılmaz.
- E-posta/Discord bildirimi ve takvimle yayınlama bu sürümde yoktur; panel ve yerel günlük vardır.
- Abonelik gerektiren/özel VOD erişimi, rastgele HLS URL alımı, telif algılama, görsel olay/karakter takibi ve çok yayıncılı SaaS bu teslimde yoktur.

## Testler

```bat
.venv\Scripts\python.exe -m unittest discover -s tests -v
node tests/test_panel.mjs --logic-only
```

`tools/verify.py` Python ve panel mantık kontrollerini birlikte çalıştırıp `docs/QA_REPORT.json` üretir. `--browser` seçeneği, gerçek tarayıcı kontrolünü de aynı rapora ekler:

```bat
npm ci
.venv\Scripts\python.exe tools\verify.py --browser
```

Windows'ta tarayıcı testi kurulu Google Chrome'u geçici bir test profiliyle kullanır; kişisel oturuma dokunmaz. Diğer sistemlerde Playwright Chromium kurulumu gerekir. Bu bilgisayarda gerçek Chrome ile masaüstü/mobil görünüm, giriş, inceleme, yeniden deneme ve önizleme kontrolleri çalıştırıldı. Test verileri yapaydır; gerçek API davranışı ayrıca yerel HTTP ve bağımlılık enjeksiyonlu testlerle doğrulanır.

Test raporu ve doğrulanmamış noktalar: [docs/QA.md](docs/QA.md).
