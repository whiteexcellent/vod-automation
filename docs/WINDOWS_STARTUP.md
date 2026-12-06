# Windows oturum açılışında VOD Studio

Bu özellik, **mevcut Windows kullanıcısı oturum açtığında** VOD Studio sunucusunu görünür konsol penceresi olmadan başlatmak için hazırlanmıştır. Yönetici yetkisi, Windows parolası veya yeni paket kurulumu istemez. İşletim sistemi açılışında oturum açılmadan çalışan bir Windows servisi değildir.

**6 Aralık 2026 geliştirme çalışmasında başlangıç kaydı kurulmaz ve gerçek sunucu başlatılmaz.** `plan` ve `status` komutları salt okunur inceleme içindir. Aşağıdaki `install` komutu, kullanıcı başlangıcı gerçekten etkinleştirmek istediğinde ayrıca çalıştırılır. Pazartesi, belirli bir tarih veya otomatik devam kuralı oluşturulmaz.

## Kayıt hangi davranışı sağlar?

| İşlem | Sonuç |
| --- | --- |
| `startup plan` | Kullanılacak Python, proje, ayar dosyası, komut, günlük yeri ve eksik önkoşulları gösterir. Dosya veya kayıt oluşturmaz. |
| `startup status` | Yalnızca bu proje/ayar kimliğinin `HKCU Run` değerini okur. Sunucu, ağ isteği veya veritabanı başlatmaz. |
| `startup install` | Gelecek oturum açılışları için mevcut kullanıcıya ait tek bir Run değeri kaydeder. Yönetim kilidi klasörü/dosyası oluşturabilir. Sunucuyu o anda çalıştırmaz. |
| `startup remove` | Beklenen komutla birebir eşleşen değeri kaldırır. Başka başlangıç kayıtlarını, günlükleri, ayarları veya işleri silmez; çalışan sunucuyu durdurmaz. |
| Daha sonraki Windows oturum açılışı | Kayıt Windows tarafından etkin bırakılmışsa gizli başlatıcı sunucuyu çalıştırır; sunucu kendi kayıtlı çalışma ayarlarını kullanır. |

`automation_paused`, veritabanındaki duraklatma kaydı ve `dry_run` değeri korunur. Duraklatılmış kurulumda oturum açılışında panel kullanılabilir hale gelir; internet işlerinin açılması ayrı ve açık bir devam işlemidir. Yalnızca `dry_run=true` olması kaynak indirme ve kanal sorgularını durdurmaz; o ayar yüklemeyi sınırlar. İnternet işlemlerini ertelemek için genel duraklatmayı koruyun.

Kullanıcı daha önce işlemleri açtıysa, sonraki oturum açılışında sunucu bu açık durumu kullanır; mevcut kuyruk ve alan bekleyen işler de uygulamanın normal kurallarına göre devam edebilir. Başlangıç kaydı kendi başına yeni bir duraklatma veya devam tercihi yazmaz.

## Önce planı ve mevcut durumu inceleyin

Proje klasöründe, mevcut sanal ortamla:

```powershell
.\.venv\Scripts\python.exe -m vod.app --config .\config.json startup plan
.\.venv\Scripts\python.exe -m vod.app --config .\config.json startup status
```

`--config` genel uygulama seçeneğidir; `startup` alt komutundan önce gelir. Seçenek verilmezse projedeki `config.json` kullanılır. Açıkça verilen göreli dosya yolu komutu çalıştırdığınız klasöre göre çözülür; kayda mutlak yol yazılır. Örnek profili veya farklı bir ayar dosyası ayrı kimlik alır. Normal kurulum için yanlışlıkla örnek yapılandırmasını seçmeyin.

Planın `ready=true` olması için aşağıdakiler mevcut olmalıdır:

- Aynı projenin `.venv\Scripts\python.exe` ve `.venv\Scripts\pythonw.exe` dosyaları.
- `tools\startup_runner.py` ve `vod\app.py`.
- Seçilen yerel ayar dosyası.
- Windows Run sınırına sığan tam komut: en çok 260 UTF-16 kod birimi.

Plan bir programı çalıştırarak Python'u doğrulamaz; mevcut dosyaları ve komut yapısını denetler. Ayar içeriğinin uygulama doğrulaması, kayıtlı başlatıcı çalışırken ve alt süreç başlatılmadan önce yapılır. Eksik dosyaları kurulum komutu indirmez veya onarmaz.

Komut fazla uzunsa kayıt kesilmez ve yaklaşık bir yol yazılmaz: kurulum reddedilir. Projeyi/ayar dosyasını daha kısa bir yerel yola hazırlayıp yeni planı incelemek gerekir. UNC/ağ paylaşımı, aygıt yolu, denetim karakteri, çift tırnak ve `%` içeren yollar kabul edilmez. Boşluk, Türkçe karakter ve `&` gibi kabuk anlamı olan karakterler doğrudan bağımsız argüman olarak güvenle aktarılır; `cmd.exe` veya PowerShell ile komut birleştirilmez.

## Kullanıcı hazır olduğunda kaydı kurun

Plan doğru proje ve doğru ayar dosyasını gösteriyorsa:

```powershell
.\.venv\Scripts\python.exe -m vod.app --config .\config.json startup install
.\.venv\Scripts\python.exe -m vod.app --config .\config.json startup status
```

Bu komut sunucuyu hemen başlatmaz. `registered=true` ve `state=installed`, beklenen komutun mevcut kullanıcının kayıt defterinde bulunduğunu gösterir. Windows Başlangıç Uygulamaları/Task Manager ayarı veya kurum ilkesi ayrıca devre dışı bırakmış olabilir; bu nedenle `enabled` değeri `null` kalır. Kayıt varlığı, çalışan sunucu veya doğrulanmış oturum açılışı denemesi anlamına gelmez.

Windows'un Run uygulamalarını tam olarak ne zaman çalıştıracağı garanti edilmez; oturum açılışından sonra gecikme olabilir. Bilgisayar kapalıyken, uyurken veya kullanıcı henüz oturum açmamışken bu başlatıcı çalışmaz. Otomatik Windows oturumu açma ayarı yapmaz. Bu kapsam, Microsoft'un [Run ve RunOnce kayıtları](https://learn.microsoft.com/en-us/windows/win32/setupapi/run-and-runonce-registry-keys) belgesindeki kullanıcı oturum açılışı mekanizmasına dayanır.

## Kesin sahiplik ve yeniden kurulum

Kayıt yeri:

```text
HKEY_CURRENT_USER\Software\Microsoft\Windows\CurrentVersion\Run
```

Değer adı `VOD Automation Studio <kimlik>` biçimindedir. Kimlik, kanonik proje ve ayar dosyası yollarından üretilir. Değer türü `REG_SZ`, değeri ise plandaki tam komuttur. Yönetim, bu tek değeri [Python winreg API'siyle](https://docs.python.org/3.12/library/winreg.html) işler; başka uygulama değerlerini listelemez.

Aynı komut zaten kayıtlıysa ikinci kurulum yazma yapmadan `changed=false` döndürür. Aynı kimlikte farklı komut veya farklı kayıt türü bulunursa kurulum ve kaldırma durur. Çakışan komut çıktıya taşınmaz ve zorla üzerine yazma/silme seçeneği yoktur. Eksik bir Python veya ayar dosyası eski kaydın kaldırılmasına engel olmaz; aynı eski yollarla sahiplik denetlenir.

Uygulamanın eşzamanlı yönetim işlemleri dosya kilidiyle sıraya alınır. Kayıt değişiklikten hemen önce ve sonra tekrar okunur. Dışarıdan eşzamanlı değişiklik algılanırsa otomatik düzeltme/tekrar yazma yapılmaz. Windows'un normal değer API'si üçüncü taraf kayıt düzenleyicileriyle atomik bir karşılaştır-değiştir işlemi sunmadığından, kayıt kurarken/kaldırırken aynı değeri başka bir araçla eşzamanlı düzenlemeyin.

Projeyi taşımadan, yeniden adlandırmadan veya sanal ortamı kaldırmadan önce eski proje üzerinden `startup remove` çalıştırın. Yeni yolda `plan` incelemesi ve `install` gerekir. Yeni proje kimliği eski klasörün kayıtlarını arayıp silmez.

Kaldırma:

```powershell
.\.venv\Scripts\python.exe -m vod.app --config .\config.json startup remove
.\.venv\Scripts\python.exe -m vod.app --config .\config.json startup status
```

Kaldırma mevcut sunucuyu öldürmez. Çalışan başlatıcının daha sonraki çökme denemesinde kayıt tekrar okunur; kayıt yoksa yeni alt süreç başlatılmaz. Hemen işlem durdurmak gerekiyorsa uygulamanın genel duraklatmasını kullanın; bir daha oturum açılışında başlamaması için ayrıca kaydı kaldırın.

## Gizli başlatıcı, günlükler ve çökme sınırı

Windows Run kaydı, projedeki `pythonw.exe` ile mutlak `tools\startup_runner.py` yolunu çağırır. Başlatıcı çalışma dizinini açıkça proje köküne ayarlar ve mevcut `.venv\Scripts\python.exe` ile şu argümanları doğrudan verir:

```text
python.exe -u -m vod.app --config <mutlak-ayar-yolu> serve
```

Alt süreç `shell=False` ve Windows `CREATE_NO_WINDOW` bayrağıyla açılır. Konsolun gizlenmesi [Microsoft süreç oluşturma bayrakları](https://learn.microsoft.com/en-us/windows/win32/procthread/process-creation-flags) ve [Python subprocess](https://docs.python.org/3.12/library/subprocess.html) API'si kullanılarak sağlanır. Sanal ortam aktivasyon betiği, parola, uzak komut, yeni servis veya görev zamanlayıcı kullanılmaz.

Günlük ve kilit konumu planda `log_dir` olarak gösterilir:

```text
data\startup\<kimlik>\startup.log
data\startup\<kimlik>\startup.log.1
data\startup\<kimlik>\startup.log.2
data\startup\<kimlik>\startup.log.3
```

Günlükler 1 MiB eşiğinde döner, üç eski kopya tutulur. Çıktı en çok 8 KiB parçalar halinde okunur; çok uzun tek satır sınırsız belleğe alınmaz. UTF-8 kodlamasının parça sınırında bölünmesi doğru işlenir. Eşik ve son parça nedeniyle toplam boyut yaklaşık 4 MiB ile sınırlıdır. Günlük/kilit dosyası veya klasöründe sembolik bağlantı, junction/reparse point ya da dosyada birden çok sabit bağlantı görülürse başlatıcı bu yoldan yazmayı reddeder.

Bir kimlik için aynı anda tek gözetmen çalışır. Uygulamanın mevcut veri klasörü kilidi de ikinci işleyiciyi engeller. Sunucu 0, 2, 130, 143 veya Windows Ctrl+C çıkış koduyla biterse yeniden başlatılmaz. Sinyalle sonlanan negatif çıkışlar da durdurulur. Diğer beklenmeyen çıkışlar en fazla üç kez, sırasıyla **10, 30 ve 60 saniye** beklenerek yeniden denenir; bir başlatıcı çalışması toplam en fazla dört sunucu denemesi yapar. Sürekli yeniden başlatma döngüsü yoktur.

Başlatma hatası, bozuk/okunamayan ayar dosyası veya eksik/değişmiş kayıt yeni denemeyi durdurur. Kayıt kurma/kaldırma çalışmakta olan gözetmeni yeniden başlatmaz. Sınır dolduğunda hata günlükten incelenir; sonraki Windows oturum açılışı yeni, sınırlı bir başlatıcı çalışması oluşturabilir. Windows oturum kapatma, güç kaybı ve zorla süreç sonlandırmanın kesintisiz aktarım garantisi yoktur; kuyruk uygulamanın normal yeniden başlatma kurtarmasını kullanır.

## Çevrimdışı doğrulama kapsamı

```powershell
.\.venv\Scripts\python.exe tools\offline_check.py --pattern test_startup.py
```

Testler geçici klasörler, bellek içi sahte kayıt defteri ve sahte süreçler kullanır. Gerçek `winreg` yüklenmez; gerçek başlangıç kaydı kurulmaz/kaldırılmaz, sunucu çalıştırılmaz, gerçek ayar dosyası ve kuyruk açılmaz. Komut sahipliği, çakışma ve eşzamanlı değişiklik algılama, komut uzunluğu/alıntılama, salt okunur durum, günlük döndürme, bağlantı reddi ve sınırlı yeniden deneme davranışı kapsanır.

Bu sonuçlar gerçek Windows oturum açılışının uçtan uca doğrulaması değildir. Böyle bir deneme, kullanıcı başlangıcı gerçekten etkinleştirmeye hazır olduğunda ve mevcut duraklatılmış durum gözden geçirildikten sonra yapılır.
