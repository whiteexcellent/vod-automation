# VOD Automation Studio — 0.6.0 geliştirme sürümü

Kick kanal bağlantısından erişilebilen herkese açık FiveM RP VOD'larını bulup sıraya alan, tamamlanan kaydı en yüksek uygun kaynak biçiminde indiren ve seçilen başlık/kapakla YouTube'a **Gizli (`private`)** yükleyen hibrit sistem. Bu kurulumun kaynağı `https://kick.com/jantoo`, hedefi `https://www.youtube.com/@imjanto`dur. Moderatörün bilgisayarında OBS kaydı bulunması gerekmez; yayıncı tarafındaki OBS ajanı ek kaynak olarak kullanılabilir. Shorts hazırlama ve yükleme ayrıca açılabilen işlevlerdir.

**Durum:** 0.6.0, V1–V6 akışına ayrı küçük deneme profili, yerel kurulum kontrolleri, depolama envanteri ve kontrollü çıktı temizleme, isteğe bağlı Windows oturum açılışı desteği ekler. Güncel doğrulama sonuçları ve sınırları [docs/QA.md](docs/QA.md) içindedir; önceki hata denetimi [docs/AUDIT-0.5.1.md](docs/AUDIT-0.5.1.md) olarak korunur. Çevrimdışı kontroller gerçek Kick uyumluluğunu, Google hesap bağlantısını veya uzun VOD'un YouTube'a uçtan uca aktarımını doğrulamaz.

**6 Aralık 2026 çalışma kararı:** Kısıtlı internet ve disk nedeniyle gerçek kanal taraması, VOD indirme, yükleme ve model indirme denemeleri ertelendi. Ana servis durdurulmuş, `paused=true` ve `dry_run=true` durumundadır; 19 `waiting_space` işi korunur. Bu turda gerçek medya temizlenmez ve Windows başlangıç kaydı kurulmaz. Pazartesi veya başka bir tarihte otomatik devam kuralı yoktur. Küçük örnek özelliği uygulanmıştır; ilk gerçek kullanım kullanıcı hazır olduğunda [deneme rehberine](docs/SAMPLES.md) göre yapılır. Üretimin `preserve` kalite politikası korunur.

## Yeni Bilgisayarda Kurulum ve Diğer IDE / AI Asistanı Yönergesi

> [!IMPORTANT]
> **Diğer IDE / Yapay Zeka Asistanı İçin Zorunlu Kurulum Notu:**
> Bu projeyi başka bir bilgisayarda veya başka bir IDE / yapay zeka asistanıyla (Cursor, Windsurf, VS Code, Claude Code, Codex, Antigravity vb.) açtığında **hiçbir ayarı kendin tahmin etme ve kullanıcıya sormadan değişiklik yapma.**
>
> **1. İlk yapacağın (yalnızca salt-okunur kontrol):**
> - `.venv\Scripts\python.exe -m vod.app --config config.json preflight`
> - `.venv\Scripts\python.exe -m vod.app --config config.json secrets status`
> - `ffmpeg -version` ve `Test-Path desktop\VOD-Automation-Studio.exe`
>
> **2. Bulduğun eksikleri kullanıcıya basit Türkçe ile listele ve aşağıdaki soruları tek tek sor:**
> 1. Kaynak Kick kanal bağlantısı ne olsun? (`https://kick.com/<kanal>`)
> 2. Hedef YouTube kanalı (`@kullanici_adi`) hangisi ve Google Cloud Console'dan indirilen masaüstü OAuth dosyası (`client_secret.json`) elinde hazır mı?
> 3. Yüklenen videolar çocuklara özel mi? (`youtube_made_for_kids`: genelde `false`)
> 4. Şimdilik test modu (`dry_run: true`, YouTube'a yükleme yapmaz) mu açılsın, yoksa doğrudan gerçek **Gizli (`private`)** yükleme (`dry_run: false`) mi?
> 5. Otomatik Shorts kesimi ve konuşma analizi (`ai_enabled`, `shorts_enabled`, `ai_allow_model_download`) açık mı kapalı mı olsun?
> 6. Masaüstü Tauri uygulaması (`scripts\Build-Desktop.ps1` ile `desktop\VOD-Automation-Studio.exe`) derlenip Masaüstü/Başlat Menüsü kısayolları kurulsun mu?
>
> **3. Güvenlik kuralları (asla bozma):**
> - Gizli anahtar veya token uydurma; `config.json`, `client_secret.json`, `token.json`, `data/` ve `.exe` dosyalarını **asla Git'e ekleme**.
> - Kullanıcının açık onayı olmadan `dry_run: false` yapma veya `resume` komutunu çalıştırıp indirme/yükleme başlatma.
> - `preflight` çalıştırıp gerçek hesap/deneme adımlarını doğrulamadan sistemi "canlı kullanıma hazır" ilan etme.

### Git'te Olmayan / Yeni Bilgisayarda Tamamlanması Gereken Eksikler

GitHub deposunda yalnızca kod ve örnek yapılandırma bulunur. Yeni bir bilgisayara kurarken şu öğeler eksik olur:

| Eksik Öğe | Ne İşe Yarar? | Nasıl Tamamlanır? |
| --- | --- | --- |
| **Python 3.12+ ve `.venv`** | Uygulamanın çalışacağı Python ortamı | `SETUP.bat` çalıştırılır (yoksa `python -m venv .venv` + `pip install -r requirements-obs.txt`). |
| **`ffmpeg` ve `ffprobe`** | Video hazırlama, kapak ve Shorts kesimi | Windows PATH'e kurulur (`ffmpeg -version` yanıt vermeli). |
| **`config.json`** | Kanal, kalite, Shorts ve yükleme ayarları | `vod.app init` ile oluşturulur; Git'e girmez. |
| **`client_secret.json`** | Google OAuth masaüstü istemci kimliği | Google Cloud Console → *Desktop app* JSON indirilip proje köküne konur (isteğe bağlı `secrets encrypt-file` ile şifrelenir). |
| **`token.json` ve `youtube_channel_id`** | YouTube hesabına gizli yükleme izni | Kanal sahibi tarayıcıdan 1 kez `authorize` adımıyla onaylar (otomatikleştirilemez). |
| **`data\admin-token.txt`** | Web/uygulama yönetim paneli giriş anahtarı | İlk çalıştırmada otomatik oluşur; panele 1 kez girildiğinde tarayıcıda (`localStorage`) kalıcı hatırlanır. |
| **`desktop\VOD-Automation-Studio.exe`** | Sistem tepsili yerel Tauri 2 Windows uygulaması | Rust/Cargo kuruluysa `scripts\Build-Desktop.ps1` ile derlenir (yoksa `START_PANEL.bat` / `START_DESKTOP_APP.bat` yedektir). |
| **Whisper modeli (`small`)** | Shorts açıkken Türkçe konuşma çözümleme | İlk çalışmada `ai_allow_model_download: true` iken indirilir (yaklaşık birkaç yüz MB). |

### Adım Adım Basit Kurulum (Sıfırdan)

1. **Ortamı kur:** Proje klasöründe `SETUP.bat` dosyasını çalıştır (`ffmpeg` kurulu değilse önce PATH'e ekle).
2. **Ayar dosyasını oluştur:** `.venv\Scripts\python.exe -m vod.app init` çalıştır; kullanıcı cevaplarına göre `config.json` içinde `kick_channel_url`, `youtube_channel_handle`, `youtube_made_for_kids` ve `dry_run` ayarlarını düzenle.
3. **Google OAuth bağla:** Google Cloud'dan indirdiğin `client_secret.json` dosyasını proje köküne koy (istersen `secrets encrypt-file client_secret.json --scheme dpapi` ile şifrele), ardından kanal sahibinin tarayıcısından tek seferlik yetki al:
   ```bat
   .venv\Scripts\python.exe -m vod.app --config config.json authorize
   ```
4. **Yerel kontrolleri doğrula:** Aşağıdaki komutta `ffmpeg`, `channel`, `extractor`, `oauth_client`, `oauth_token`, `youtube_target` ve `audience` alanlarının `ok: true` olduğunu gör:
   ```bat
   .venv\Scripts\python.exe -m vod.app --config config.json preflight
   ```
5. **Masaüstü uygulamasını derle (isteğe bağlı):** Rust/Cargo kuruluysa `powershell -ExecutionPolicy Bypass -File scripts\Build-Desktop.ps1` çalıştırıp `desktop\VOD-Automation-Studio.exe` üret, ardından `.venv\Scripts\python.exe tools\install_desktop_shortcut.py` ile Masaüstü/Başlat kısayollarını kur.
6. **Panele giriş yap:** Masaüstü kısayolunu veya `START_PANEL.bat` dosyasını aç. İlk girişte `data\admin-token.txt` içindeki yönetim anahtarını gir; uygulama bu anahtarı cihazda otomatik hatırlar.
7. **Hazır olduğunda başlat:** Tüm ayarlar doğrulandıktan sonra panelden **Devam ettir** (`resume`) düğmesine bas.

## GitHub ve otomatik kontroller

Kaynak deposu: [whiteexcellent/vod-automation](https://github.com/whiteexcellent/vod-automation). Depo özeldir; görüntülemek için yetkili GitHub hesabıyla oturum açılmalıdır. Git yalnızca kaynak kodu, örnek yapılandırmaları ve dokümantasyonu taşır. Gerçek ayarlar, OAuth dosyaları, yerel veritabanı ve medya dosyaları bu yedeğin dışındadır.

GitHub Actions, `main` değişikliklerinde, `main` hedefli pull request'lerde ve elle başlatıldığında Windows ile Linux üzerinde `python -X utf8 tools/verify.py --offline` çalıştırır. Bağımlılıklar GitHub'ın geçici test makinesine kurulur; testler gerçek Kick/YouTube aktarımı, OAuth, tarayıcı veya model indirmesi başlatmaz. Node panel mantık testleri de çalışır. Sonuçlar [Actions ekranında](https://github.com/whiteexcellent/vod-automation/actions) ve yedi gün tutulan `offline-qa-*` raporlarında görülür. FFmpeg bulunmayan test ortamında ilgili sentetik medya testleri atlanabilir; atlama sayıları raporda yer alır. Bu kontroller gerçek yayın aktarımı ve uzun süreli kullanım testlerinin yerine geçmez.

## Bu sürümde neler var?

| Alan | Uygulanan işlev |
| --- | --- |
| V1 — kaynak ve yükleme | Kick kanal bağlantısından mevcut arşiv ve yeni VOD keşfi, kaynak tamamlanmasını bekleme, tek VOD ekleme, isteğe bağlı resmî Kick olayları/OBS ajanı, YouTube resumable upload ve açık `private` görünürlüğü |
| V2 — süreklilik | Kalıcı genel duraklatma, SQLite kuyruk, keşif listesi, işlem kilidi, yeniden başlatma kurtarması, işlemler açıkken disk beklemeden devam, sunucu bekleme sürelerine uyum, SHA-256 doğrulaması ve yinelenme kontrolü |
| V3 — panel | Duraklat/devam ettir, kanal bağlantısı ve takip ayarları, başlık şablonu ve özel kapak tercihleri, bulunan VOD kataloğu, Türkçe kuyruk/durum ekranı, arama ve filtre, video/Shorts önizlemesi, iş bazında inceleme, yeniden deneme, yüklemeye gönderme |
| V4 — içerik hazırlama | Kaynak kalitesi/FPS koruması, kalite raporu, başlık şablonundan metadata, Türkçe üretilen kapak veya seçilen JPEG/PNG, uzun VOD'u parçalara ayırma, bölüm zamanları |
| V5 — aday seçimi | Yerel Whisper ile Türkçe konuşma çözümü, kelime zamanları ve açıklanabilir aday puanlama |
| V6 — Shorts | Oyun karesini koruyan bulanık arka planlı dikey video, gömülü Türkçe altyazı, klip seçimi, isteğe bağlı otomatik yükleme |
| Küçük deneme | Ayrı, başlangıçta duraklatılmış profil; 30–60 saniye, 360p/480p tavanı, 1–64 MiB HTTP gövde bütçesi ve süre sınırı |
| Bakım | Yerel kurulum kontrolü, disk envanteri, önceden incelenen temizleme planı ve varsayılan kapalı saklama politikası |
| Windows oturum açılışı | Mevcut kullanıcı için açık tercihle kurulan gizli başlatıcı; kalıcı duraklatmayı korur |

V5, konuşma metnine dayalı bir ilk seçicidir. RP olay örgüsünü güvenilir şekilde anlayan görsel/anlamsal bir editör veya telif denetleyicisi değildir. Gerçek yayın örnekleriyle kalite ayarı gerekir. Tamamen otomatik Shorts seçimi açılabilir; buna rağmen seçicinin kalitesi içerik üzerinden değerlendirilmelidir.

## Mimari

Ana giriş, panelde kaydedilen Kick kanal bağlantısıdır; bu kurulumun hedefi `https://kick.com/jantoo`dur. İşlemler ve takip açıkken sunucu varsayılan olarak beş dakikada bir arşivi kontrol eder. `kick_vod_import_existing=true` varsayılanıyla ilk başarılı taramada erişilebilen mevcut VOD'lar da keşif listesine alınır. Liste veritabanına kaydedilir ve her taramada en çok 10 aday iş kuyruğuna aktarılır; kalan adaylar yeniden başlatmada korunur. Sonraki taramalar yeni görülen VOD'ları ekler. Aynı video kimliği ikinci bir iş veya yükleme açmaz.

Yayının bitmesi, Kick VOD'unun aynı anda indirilmeye hazır olduğu anlamına gelmez. Kaynak hâlâ canlı veya tamamlanmamış görünüyorsa iş `waiting_source` aşamasında bekler ve sonra yeniden değerlendirilir. İsteğe bağlı doğrulanmış yayın bitiş webhook'u arşiv taraması ister; VOD dosyası yerine geçmez ve doğrudan bir indirme bağlantısı sağlamaz. Aktarım, erişilebilir tamamlanmış kaynak bulunduğunda başlar.

Alım, güncel yt-dlp Kick adaptörüyle normal herkese açık HTTPS erişimi üzerinden yapılır. En yüksek uygun çözünürlük/FPS seçilir; erişim gerektiren veya artık bulunmayan VOD açıklayıcı hatayla durur. İndirme ve hazırlanacak kopya için disk alanı önceden hesaplanır. Alan yetmediğinde iş `waiting_space` durumunda bekler; yeterli alan bulunduğunda yeniden sıraya alınır. Disk bekleme ağ hatası deneme hakkını tüketmez. Kısmi aktarım ve hazırlanmış çıktılar devam denemesinde doğrulanarak kullanılır. Platform değişiklikleri adaptör güncellemesi gerektirebilir.

Yayıncı isterse **OBS ajanı** da kullanılabilir. Kayıt bittiğinde dosyayı kalıcı yerel kuyruğuna alır, sunucudaki bitmiş Kick yayınıyla eşleştirir ve parçalı aktarımı başlatır. Sunucu boyut/SHA-256 doğrulamasından sonra dosyayı işleme kuyruğuna ekler. Bu yol için yayıncı bilgisayarında kurulum gerekir; moderatör tarafındaki VOD akışının koşulu değildir.

İşleyici VOD, kapak ve etkinleştirilmişse konuşma çözümü/Shorts dosyalarını hazırlar. `dry_run=true` ise YouTube yüklemesi yapılmaz. Genel duraklatma kaldırılmış, hesap doğrulanmış ve yükleme açılmışsa video YouTube'a açıkça `private` olarak gönderilir; ardından bağımsız durum kontrolü işlenmesini takip eder. Shorts yüklemesi açılırsa aynı gizlilik kuralı uygulanır. Otomatik herkese açık yayın veya zamanlı görünürlük değişimi yapılmaz. Uzun medya işlemi Kick sorgularını durdurmaz.

Panelin kanal alanı `https://kick.com/KANAL` biçimindeki ana kanal bağlantısını kabul eder. İsteğe bağlı tek VOD alanı ise `https://kick.com/KANAL/videos/VIDEO-KIMLIGI` biçimindeki tamamlanmış kaydı alır. Bu alanlar ayrı amaç taşır; rastgele m3u8 bağlantısı kabul edilmez. Kaynak kanal ayrıca metadata üzerinden doğrulanır. Yedek olarak yetkili doğrudan dosya bağlantısı ve yerel kayıt alımı da korunur.

## Windows'ta kurulum

Gerekenler: Python 3.12+, PATH üzerinde `ffmpeg` ve `ffprobe`, uzun kayıtlar için yeterli disk. Kayıt, işlenmiş VOD ve Shorts aynı anda tutulacağı için kaynak dosya boyutunun birkaç katı boş yer ayırın. Sistem orijinal kaydı otomatik silmez. Aşağıdaki kurulum ve deneme adımları kullanıcı hazır olduğunda uygulanır; mevcut geliştirme çalışması gerçek aktarımı veya yeni paket/model indirmesini başlatmaz.

1. Projeyi `C:\Users\zulak\Downloads\vod-automation` klasöründe kullanın. Güncellemede mevcut `data`, yapılandırma, OAuth dosyaları ve `.git` korunmalıdır.
2. `SETUP.bat` sanal ortamı ve temel/OBS bağımlılıklarını kurar. Yapılandırma yoksa oluşturur; mevcut ayar dosyasının üzerine yazmaz.
3. `START_PANEL.bat` paneli başlatır: `http://127.0.0.1:8787`.
4. `desktop\VOD-Automation-Studio.exe` (Tauri 2 yerel Windows uygulaması, derlenmişse `scripts\Build-Desktop.ps1`), `START_DESKTOP_APP.bat` veya Masaüstü / Başlat Menüsü kısayolu (`VOD Automation Studio.lnk` — kurulum için `.venv\Scripts\python.exe tools\install_desktop_shortcut.py`) yerel masaüstü uygulamasını başlatır (`.exe` yoksa otomatik olarak `.venv\Scripts\pythonw.exe -m vod.desktop_app --config config.json` yedeğini kullanır). Ana canlı profil (`config.json` / `8787`) varsayılandır; pencere kapatıldığında uygulama sistem tepsisinde (System Tray) çalışmaya devam eder.
5. İlk başlatmada `data\admin-token.txt` oluşturulur. İçindeki anahtarla panele 1 kez giriş yapıldığında anahtar bu cihazda (`localStorage`) hatırlanır (oturumu kapatana kadar). Bu anahtarı veya OAuth dosyalarını sohbete/Git'e göndermeyin.

Komut satırı karşılığı:

```bat
python -m venv .venv
.venv\Scripts\python.exe -m pip install -r requirements-obs.txt
.venv\Scripts\python.exe -m vod.app init
.venv\Scripts\python.exe -m vod.app doctor
.venv\Scripts\python.exe -m vod.app serve
```

Hazır bir yerel dosyayla ileride yapılabilecek hesap bağlantısız deneme; moderatörün normal Kick akışı için gerekli değildir:

```bat
.venv\Scripts\python.exe -m vod.app enqueue "D:\OBS\tamamlanmis-kayit.mkv" --title "FiveM RP"
.venv\Scripts\python.exe -m vod.app once
```

`once`, aynı veri klasöründe çalışan `serve` varken ikinci bir işleyici açamaz. Sunucu zaten çalışıyorsa yalnızca `enqueue` yeterlidir. Genel duraklatma açıkken iş kuyruğa alınabilir, fakat işlenmez. Mevcut gerçek kuyruğu deneme amacıyla devam ettirmeyin.

## Ayrı küçük deneme ve yerel kurulum kontrolü

`START_SAMPLE_PANEL.bat`, yoksa `config.sample.json` oluşturur ve ayrı deneme panelini açar. Mevcut dosyanın üzerine yazmaz. Varsayılan adres `http://127.0.0.1:8788/maintenance`, veri alanı `data-samples`, giriş anahtarı `data-samples\admin-token.txt` olur. Ana panel zaten 8788 kullanıyorsa deneme portu 8789 seçilir. Özel üretim veri yolu kullanılıyorsa deneme dizini onun yanındaki `-samples` son ekli dizindir.

| Profil | Başlangıç ve iş kapsamı |
| --- | --- |
| `config.json` — üretim | Tam VOD kuyruğu ve `preserve` kalite yolu; mevcut 19 iş duraklatılmış kalır |
| `config.sample.json` — küçük deneme | Ayrı veritabanı ve duraklatma kaydı; `paused=true`, `dry_run=true`; arşiv, tam VOD, AI, OBS ve YouTube işçileri açılmaz |

Deneme panelinde önce bağlantıyı ve sınırları kaydedip planı inceleyin. İleride gerçek örnek için **Yalnızca deneme internetini aç**, ardından **Bu küçük örneği indir** seçilir. Ana panelin devam düğmesini kullanmak gerçek kuyruğu da serbest bırakabilir. Bir deneme planı bir kez çalışır; hata veya duraklatma sonrasında otomatik yeniden deneme yoktur.

Örnek modu yalnızca tamamlanmış, şifresiz, H.264/AAC ses ve görüntüyü birlikte taşıyan MPEG-TS HLS kaynağının desteklenen alt kümesini alır. Sağlayıcıda uygun düşük çözünürlük bulunmazsa durur; yüksek kaliteli tam VOD'u indirip küçültmez. Varsayılan 24 MiB sınır, tüketilen HTTP yanıt gövdelerini ve ayrılan küçük POST gövdesini kapsar. Başlıklar, DNS/TCP/TLS yükü ve işletim sistemi tamponları hariçtir; internet sağlayıcısının trafik kotası değildir. Ayrıntılar, desteklenmeyen kaynaklar ve CLI akışı: [docs/SAMPLES.md](docs/SAMPLES.md).

`--config` bütün komutlarda alt komuttan **önce** gelir. Aşağıdaki yerel kontroller OAuth veya platform isteği başlatmaz; ilk kullanımda seçilen profilin yerel veritabanını oluşturabilir:

```bat
.venv\Scripts\python.exe -m vod.app --config config.json preflight
.venv\Scripts\python.exe -m vod.app --config config.json init-sample
.venv\Scripts\python.exe -m vod.app --config config.sample.json preflight
```

`init-sample` yalnızca ilk oluşturma içindir; dosya zaten varsa tekrar çalıştırmak yerine mevcut deneme profilini kullanın. `/maintenance` sayfasındaki kurulum listesi kurulu araçları ve yerel hesap ayarlarını gösterir. “Yerel hazır” sonucu Google oturumunun, hedef kanal erişiminin veya Kick bağlantısının canlı doğrulaması değildir.

## Disk envanteri ve kontrollü temizleme

Ana panelin `/maintenance` sayfasında disk kullanımı, alan bekleyen işler ve saklama politikası görülür. Otomatik temizleme başlangıçta kapalıdır; açıldığında da genel duraklatma veya `dry_run` açıkken çalışmaz. Manuel kullanımda önce plan incelenir, sonra o plana açık onay verilir. Manuel onay duraklatılmışken de dosya silebilir; envanter veya plan görüntülemek silme yapmaz.

Yalnızca tamamlanmış işlerin manifest, boyut ve SHA-256 kayıtlarıyla doğrulanmış türetilmiş VOD/Shorts kopyaları aday olabilir. Bütün ilgili videolar için son kaydedilmiş YouTube durumu `processed` ve `private` olmalıdır; bu kontrol yeni YouTube sorgusu yapmaz ve uzak tarafta sonradan yapılan değişiklikleri bilemez. Kaynak kayıtlar, indirilen kaynaklar, kısmi indirmeler, veritabanı, yetkilendirme dosyaları, kapaklar ve manifestler korunur. Alan bekleyen mevcut işler temizleme adayı değildir.

```bat
.venv\Scripts\python.exe -m vod.app --config config.json storage inventory
.venv\Scripts\python.exe -m vod.app --config config.json storage settings
.venv\Scripts\python.exe -m vod.app --config config.json storage plan
```

İleride incelenmiş bir planı uygulamak için `storage apply --token PLAN_TOKEN --confirm` gerekir. Sunucu kapalıyken CLI kendi işleyici kilidini alır; sunucu çalışıyorsa paneli kullanın. Saklama ayarları, kalan dosyalar ve kesinti sınırları: [docs/STORAGE.md](docs/STORAGE.md). Bu geliştirme turunda gerçek dosyalara temizleme uygulanmaz.

## Windows oturum açılışında başlatma

Bu özellik mevcut kullanıcının Windows oturumu açıldığında panel sürecini gizli başlatır. **Windows hizmeti veya kullanıcı girişinden önce çalışan bir açılış görevi değildir.** Yönetici yetkisi ya da kayıtlı parola gerekmez. Önce yerel başlatma planı ve durum görülebilir:

```bat
.venv\Scripts\python.exe -m vod.app --config config.json startup plan
.venv\Scripts\python.exe -m vod.app --config config.json startup status
```

Kullanıcı ileride etkinleştirmek isterse `startup install`, kaldırmak isterse `startup remove` kullanır; panelde de ayrı onay vardır. Kurulum yalnızca bu proje ve yapılandırmaya ait HKCU Run kaydını ekler; uygulamayı hemen çalıştırmaz, duraklatmayı kaldırmaz veya kuyruğu değiştirmez. Mevcut `.venv` ve mutlak proje/yapılandırma yolları kullanılır; çakışan kayıtların üzerine yazılmaz. Günlükler ve sınırlı yeniden başlatma davranışı: [docs/WINDOWS_STARTUP.md](docs/WINDOWS_STARTUP.md). Bu turda başlangıç kaydı kurulmaz.

## OBS olmadan moderatör akışı

Bu akış kullanıcı gerçek çalışmaya hazır olduğunda etkinleştirilir. Şimdilik `automation_paused=true` ve `dry_run=true` korunur; kanal/başlık/kapak tercihleri yerel panelde hazırlanabilir.

1. `START_PANEL.bat` ile sunucuyu çalıştırın ve panel anahtarıyla giriş yapın.
2. Kanal alanına `https://kick.com/jantoo` yazın. Otomatik takibi açın; mevcut yayınları da almak için varsayılan mevcut arşiv seçimini açık bırakıp kaydedin. VOD bağlantılarını tek tek bulmak gerekmez.
3. Kanal ayarları kaydedildiğinde açık takip için tarama istenir. Panelde bulunan VOD'ları, son kontrolü ve bağlı işlerin durumunu izleyin. Yeniden tarama düğmesi ayrıca bir kontrol isteği bırakır; HTTP isteği boyunca Kick yanıtı beklenmez.
4. Yalnızca bundan sonraki VOD'ları istiyorsanız mevcut arşiv seçimini kapatın. Yeni bir kanalın ilk başarılı taraması bu modda başlangıç listesini kaydeder. Seçenek daha sonra açılırsa önceki başlangıç listesinde atlanan ve hâlâ erişilebilen kayıtlar da bir kez içeri alınır. Önceden oluşmuş işler iptal edilmez veya tekrar oluşturulmaz.
5. Genel duraklatma kapalı ve `dry_run=true` iken indirme ve hazırlama yapılır; YouTube'a gönderilmez. Hesap bağlantısı, başlık/kapak ve içerik sahibinin izleyici kitlesi seçimi [YouTube kurulum rehberine](docs/YOUTUBE_SETUP.md) göre tamamlandıktan sonra yükleme modu ayrıca açılır. Belirli bir kayıt için tek VOD alanı kullanılabilir.

Paneldeki kanal bağlantısı, takip açma/kapama ve mevcut arşiv seçimi `data/queue.sqlite` içindeki ayarlarda saklanır; yeniden başlatmada korunur. İlk değerler `config.json` içinden gelir. Panelden kayıt yapıldıktan sonra bu üç seçimde veritabanındaki değerler geçerlidir; sonradan yalnızca dosyadaki karşılığını değiştirmek panel seçimini değiştirmez. Tarama aralığı ve liste sınırı `config.json` ayarlarıdır; bunları değiştirdikten sonra sunucuyu yeniden başlatın.

| Ayar | Varsayılan / kapsam |
| --- | --- |
| `kick_channel_url` | İlk kanal bağlantısı; panelden değiştirilebilir |
| `kick_vod_watch_enabled` | Genel varsayılan kapalı; panelde açılır |
| `kick_vod_import_existing` | `true`; erişilebilen mevcut kayıtları da keşfe alır |
| `kick_vod_watch_seconds` | `300`; otomatik kontrol aralığı |
| `kick_vod_scan_limit` | `200`; bir katalogda 1–500 uygun VOD |

**Arşivin kapsamı:** Kullanılan sağlayıcı listesi tek isteğin döndürdüğü erişilebilir VOD'lardır. Katalogda `coverage=provider_listing` ve `history_complete=false` gösterilir. `truncated=true`, kendi liste veya ham satır sınırımıza ulaşıldığını bildirir; `false` olması yayıncının bütün geçmişinin bulunduğu anlamına gelmez. Süresi dolmuş, silinmiş, özel veya sağlayıcının döndürmediği eski kayıtlar geri getirilemez. Üst sınır en çok 500 uygun katalog kaydıdır; 10 sınırı ise her taramada iş kuyruğuna aktarılan aday sayısıdır.

Komut satırı karşılıkları:

```bat
.venv\Scripts\python.exe -m vod.app scan-vods
.venv\Scripts\python.exe -m vod.app enqueue-vod "https://kick.com/jantoo/videos/VIDEO-KIMLIGI"
```

`scan-vods`, kaydedilmiş kanal ayarlarıyla bir tarama yapıp en çok 10 adayı kuyruğa aktarır; varsayılan mevcut arşiv seçimi ilk taramada da geçerlidir. Bu tek seferlik komut otomatik takip kapalıyken de açık bir tarama isteğidir. VOD indirme veya işleme işini çalışan sunucu ya da `once` yürütür. Sunucu kapalıyken arka planda periyodik tarama yapılmaz. İsteğe bağlı Windows oturum açılışı kaydı sunucuyu başlatabilir; genel duraklatmayı kaldırmaz. Liste dışındaki erişilebilir bir VOD, bağlantısı biliniyorsa tek VOD alanından ayrıca eklenebilir.

Kick geliştirici uygulaması bilgileri bu herkese açık VOD akışı için gerekli değildir. Resmî webhook ve OBS eşleştirmesi kullanılırsa aşağıdaki ek ayarlar gerekir.

## Başlık, kapak ve gizli yükleme tercihleri

Paneldeki **YouTube yükleme tercihleri** alanında varsayılan başlık şablonu ve kapak seçilir. `{source_title}` Kick başlığını, `{channel}` kanal adını, `{date}` kaynak tarihi varsa onu, yoksa işin oluşturulma tarihini Türkiye saatine göre kullanır. Örneğin `Jantoo | {source_title} | {date}` girilebilir. Şablon en çok 250 karakterdir; son YouTube başlığı boşluklar düzenlendikten sonra 100 karaktere kısaltılır. Desteklenmeyen şablon alanları, kontrol karakterleri ve `<` / `>` kabul edilmez.

Kapak için üretilen görsel veya kullanıcının seçtiği tek kareli JPEG/PNG kullanılabilir. **Bu uygulamanın sınırı 2 MiB'dır**; dosya gerçekten JPEG/PNG olmalı, bir kenarı 8192 pikseli ve toplamı 16 milyon pikseli aşmamalıdır. Bu sınırlar uygulamaya aittir; güncel YouTube API sınırıyla aynı olduğu varsayılmaz. Geçerli özel görselin baytları korunur, sessizce küçültülmez. Dosyayı seçmek yerel varlığı hazırlar; varsayılan olarak kullanılabilmesi için **Tercihleri kaydet** adımı tamamlanır.

İlk yüklemeden önce bir işin inceleme alanında başlığı ve kapağı ayrıca değiştirilebilir. Kaydedilmemiş inceleme değişikliği varken yeniden deneme veya yüklemeye gönderme kapalıdır; önce inceleme kaydedilir. Yükleme başladığında o işin tercihleri sabitlenir; yeniden deneme başka bir başlık/kapakla yeni video oluşturmaz. Özel kapak aktarımı başarısız olursa mevcut YouTube video kimliği korunarak kapak aşaması tekrar denenir. Panel, daha önce YouTube'a gönderilmiş başlık/açıklamayı uzaktan düzenleyen bir editör değildir.

VOD ve etkinleştirilmiş Shorts yüklemeleri API'ye açıkça `privacyStatus=private` gönderir. Panelde görünen **Gizli (private)** hedefi otomatik herkese açık yayına çevrilmez. YouTube hesabı, kanal doğrulaması, özel kapak/uzun video uygunluğu ve gelecekteki etkinleştirme sırası: [docs/YOUTUBE_SETUP.md](docs/YOUTUBE_SETUP.md).

## İnternet ve işlem duraklatma

Paneldeki **İşlemleri duraklat** düğmesi genel durumu veritabanına kaydeder. Uygulamanın yeniden başlaması bu seçimi kaldırmaz. **İnternet işlemlerini aç** düğmesi açıkça kullanılana kadar yeni kanal sorguları, indirmeler, YouTube kontrolleri/yüklemeleri, OAuth yetkilendirmesi ve ajan aktarımları bekler. Yerel kuyruk/katalog görüntüleme, başlık/kapak tercihleri, iş incelemesi ve kanal ayarlarını kaydetme kullanılabilir.

Duraklatma iş birliğine dayalıdır: başlamış bir HTTP çağrısı veya FFmpeg aşaması ilk uygun kontrol noktasına kadar sürebilir. Mevcut parça ve doğrulanmış çıktılar korunur. Duraklatma hata denemesi sayılmaz; bekleyen tarama isteği kaybolmaz. Ayar bozuksa işlemler güvenli biçimde kapalı tutulur. Panelde **Duraklatma ayarını onar** seçimi geçerli bir duraklatılmış kayıt oluşturur; internet işlemlerini açmak daha sonraki ayrı devam eylemidir. Zamanla otomatik devam yoktur.

| Seçim | Etkisi |
| --- | --- |
| `automation_paused=true` | Yeni otomatik iş/ağ aşamalarını durdurur; kalıcı runtime kaydı varsa o önceliklidir |
| `dry_run=true` | YouTube yüklemesini kapatır; genel duraklatma kapalıysa indirme ve hazırlama yapılabilir |
| `kick_vod_watch_enabled=false` | Periyodik keşfi kapatır; genel duraklatma kapalıysa mevcut kuyruk işlenebilir |

Yerel komutlar `python -m vod.app pause` ve `python -m vod.app resume` şeklindedir. API karşılıkları `GET /api/runtime` ve `POST /api/runtime` olur; yazma gövdesi `{paused, expected_revision?}` kullanır. Duraklatılmış açık tarama isteği 409, webhook ve aktarım yazmaları `automation_paused` koduyla 503 ve `Retry-After: 300` döndürür. Ajan bu durumu hata bütçesinden düşmeden bekler.

## Görüntü kalitesini koruma

Varsayılan `video_reencode_policy=preserve` ayarı H.264 uyumlu kaynağı yeniden kodlamadan MP4'e taşır. Çözünürlüğü küçültmez, 60 FPS'i 30'a düşürmez, sabit bir düşük bit hızı dayatmaz. `quality.json` ve panel; kaynak/çıktı çözünürlüğünü, FPS'i, biliniyorsa video bit hızını ve kullanılan yolu gösterir. Her bölümün çözünürlüğü ile nominal FPS'i doğrulanır.

Kaynak görüntünün uyumluluk için yeniden kodlanması gerekiyorsa varsayılan akış durur. İnceleyerek `video_reencode_policy=compatible` seçilirse H.264 CRF 18/medium kullanılır; görüntünün yeniden kodlandığı raporda belirtilir. HDR kaynağa sessiz SDR dönüşümü uygulanmaz. Altyazılı dikey Shorts görsel değişiklik içerdiği için ayrı olarak yeniden kodlanır; uzun VOD'un kalite politikasıyla karıştırılmamalıdır.

Bu yol, Kick'in sunduğu sıkıştırılmış görüntüye yerel hazırlıkta gereksiz bir kayıplı kodlama eklememeyi hedefler. Yayıncının OBS'deki orijinal kaydını geri oluşturmaz. YouTube yüklenen dosyadan kendi görüntü sürümlerini oluşturur. API'nin genel işleme durumunun tamamlanması, oynatıcıda belirli bir çözünürlük/codec'in hazır olduğuna dair garanti değildir. Kaynakta kaybolmuş ayrıntı daha yüksek bit hızı veya yapay büyütmeyle geri gelmez. Ayrıntılı yaklaşım ve ölçülen örnek: [docs/QUALITY.md](docs/QUALITY.md).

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

Abonelik varsa ikinci kez açılmaz. İmza, ham gövde/mesaj kimliği/zaman üzerinden doğrulanır; yayıncı kimliği ve olay sürümü kontrol edilir. İmza anahtarı resmî uçtan alınır ve gerektiğinde yenilenir. Doğrulanmış bitiş olayı VOD keşfi için tarama isteği bırakır; arşivin hazır olması ayrıca beklenir. Başarılı iki çevrimdışı sorgu yedek bitiş algılaması sağlar; API hatası yayın bitişi sayılmaz. HTTP sorgularından çıkarılan bitiş zamanı yaklaşık bir gözlemdir. Webhook kurulmasa da kanalın periyodik arşiv takibi kullanılabilir.

Uzak kurulumda ters proxy yalnızca gereken uçları yayınlamalı; agent token ve panel token farklıdır. Panelin yerel adresinden gelen istekler de kimlik doğrulaması ister. HTTPS üzerinden panel kullanılacaksa `public_origin` tam origin olarak ayarlanmalı. Büyük aktarım gövdeleri için proxy sınırını en az 16 MiB + başlık payı ve zaman aşımını aktarım hızına göre ayarlayın. Bu depo ters proxy/TLS sertifikası dağıtımını otomatik yapmaz. Sunucu tarafında Docker/`systemd` kurulumu ve masaüstü uygulamasından uzak HTTPS bağlantısı için [docs/SERVER_DEPLOY.md](docs/SERVER_DEPLOY.md) rehberini kullanabilirsiniz.

## YouTube bağlantısı

Tam kurulum ve resmî kaynaklar [docs/YOUTUBE_SETUP.md](docs/YOUTUBE_SETUP.md) içindedir. Google Cloud'da YouTube Data API v3 ve masaüstü OAuth istemcisi gerekir. Kanal sahibi, doğru YouTube kanalıyla Google onayını verir; Kick moderatörlüğü veya yalnızca Studio kanal izni API yetkisi sağlamaz. API anahtarı tek başına yükleme için yeterli değildir. Şifre, `client_secret.json` veya `token.json` sohbete ya da Git'e eklenmez.

**Bu bağlantı şu anda yapılmaz.** Genel duraklatma `authorize` komutunu da engeller. Kullanıcı hazır olduğunda ana `serve` süreci durdurulmuş ve `dry_run=true` korunmuş olmalıdır. Ardından yalnızca yetkilendirme için aşağıdaki sıra uygulanır; son `pause`, yetkilendirme başarısız olsa bile çalıştırılır:

```bat
.venv\Scripts\python.exe -m vod.app --config config.json resume
.venv\Scripts\python.exe -m vod.app --config config.json authorize
.venv\Scripts\python.exe -m vod.app --config config.json pause
```

Çalışan sunucu varken bu sırayı kullanmayın: `resume`, bekleyen gerçek işleri de serbest bırakabilir. Tarayıcıda yayıncının doğru YouTube kanalı seçilir; komut doğrulanmış kanal kimliğini döndürür. Operatör bu kimliği `youtube_channel_id` alanına yazar; komutun yapılandırmayı kendiliğinden doldurduğu varsayılmaz. Hedef `youtube_channel_handle=@imjanto` ile yapılandırılmış kanal kimliği birlikte doğrulanır; yanlış hesap seçimi mevcut token'ı değiştirmez. `youtube_made_for_kids`, içerik sahibi tarafından `true` veya `false` seçilmelidir; `null` iken yükleme engellenir.

İlk gerçek deneme ayrıca kararlaştırılan küçük bir örnekle yapılmalıdır. Sonraki sürekli çalışmada `dry_run=false` ayarlanır, sunucu yeniden başlatılır ve genel duraklatma açıkça kaldırılır. Önceden hazırlanmış işler ve alan bekleyen kuyruk da devam edebilir. VOD/Shorts için `private` görünürlüğü korunur; bu akış otomatik herkese açık paylaşım içermez. OAuth uygulamasının Testing durumunda kalması ve kanalın uzun video/özel kapak özelliklerine erişimiyle ilgili koşullar kurulum rehberinde açıklanır.

Sistem OAuth kanalını doğrular; upload kimliğini kanalına bağlar; yükleme oturumu ve son video kimliğini SQLite'ta saklar. Son yanıt kaybolursa aynı oturum sorgulanır. Süresi dolmuş/belirsiz oturum için otomatik yeni video açılmaz. Kapak yüklemesi başarısız olduğunda da video kimliği korunur; kapak yeniden denenirken VOD tekrar yüklenmez. Studio'da önceki yüklemenin sonucu incelenmelidir. Eski sürümden kalan ve kanal bağı olmayan upload satırları da bu incelemeyi gerektirir.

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
| `shorts_privacy` | Bu akışta `private`; API isteğinde gizlilik açıkça belirtilir |

Tam otomatik klip yükleme için `upload_shorts=true` ve `shorts_require_review=false` ayarlanır. İncelemeli akışta uzun VOD yüklenmiş olsa bile panelde ek Shorts seçilebilir; mevcut VOD ikinci kez yüklenmez. Yayınlanmış başlık/açıklamanın güncellenmesi bu panelin kapsamı dışındadır.

## API ve işletim

Uçlar ve ayrıntılı akış: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

- Orijinal videolar ve tamamlanan alımlar korunur; türetilmiş çıktılar yalnızca yukarıdaki açık temizleme/saklama koşullarıyla kaldırılır. Medya işi alan bekliyorsa panelde `waiting_space`, gereken/boş alan ve sonraki kontrol görünür. Sunucu disk alanını varsayılan olarak 60 saniyede bir kontrol eder; işi kendi yeniden kontrol zamanı geldiğinde ve gereken alan varsa sıraya alır. Bu bekleme ağ deneme sayısını tüketmez.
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

`tools/verify.py --offline` Python ve panel mantık kontrollerini birlikte çalıştırıp `docs/QA_REPORT.json` üretir. Dış DNS/socket erişimleri engellenir; Python alt süreçleri aynı korumayı devralır. FFmpeg/ffprobe yalnızca yerel girişlerle kullanılabilir. Beklenmeyen bir dış erişim denemesi, uygulama hatayı yakalasa bile kontrolü başarısız yapar. Bu, test süreci korumasıdır; işletim sistemi güvenlik duvarı değildir.

Kurulu bağımlılıklarla küçük çevrimdışı kontrol:

```bat
.venv\Scripts\python.exe tools\verify.py --offline
```

Playwright ve Chrome/Chromium zaten kuruluysa `--browser` eklenir. Tarayıcı testi ayrı yerel test API'si ve yapay kayıtlar kullanır; dış istekleri kapatır. Windows'ta kurulu Google Chrome, diğer sistemlerde mevcut Playwright Chromium kullanılır. Sürümün gerçek sonuçları ve platform atlamaları güncel QA raporunda, önceki sürümlerin sonuçları tarihli raporlarda tutulur. Bu kontrol komutları paket veya tarayıcı indirmez.

Test raporu ve doğrulanmamış noktalar: [docs/QA.md](docs/QA.md).
