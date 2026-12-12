# Windows offline setup / Windows çevrimdışı kurulum

V1-19.1 — bilingual NSIS setup for the current per-user package. This is
the installer, not the first-run account/automation wizard.

## Türkçe

1. Güvendiğiniz Windows x64 paketinin yayımlanan SHA-256 değerini kontrol
   edin. Geliştirme paketleri imzasız olabilir; hash tek başına yayıncının
   kimliğini kanıtlamaz. Etkin görevleri tamamlayın veya güvenle durdurun;
   tepsi uygulaması, ayrı çalıştırılmış Core, Studio ve bakım aracını kapatın.
   Gerekirse verilerinizi ayrı bir konuma yedekleyin.
2. Kurulum dosyasını standart Windows kullanıcısıyla açın. Dil seçicisinde
   Türkçe veya English seçilebilir; iptal kurulumdan çıkar. Kurulum yönetici
   yetkisi istemez, bağımlılık indirmez ve sistem genelinde kurulum sunmaz.
3. Kurulum özeti gerçek uygulama yolunu ve varsayılan veri yolunu salt
   okunur olarak gösterir. Uygulama konumu sabittir:
   '%LOCALAPPDATA%\Programs\VOD Automation Studio'. Varsayılan veri konumu
   '%LOCALAPPDATA%\VODAutomationStudio\data' olup ayrı tutulur. Kendi medya
   ve veri klasörlerinizi 'web/dist' altında saklamayın. Kurulum yolu,
   medya depolama kapasitesi veya özel veri dizini burada değiştirilmez;
   yeterli boş alanı önceden kontrol edin.
4. Studio, Tray, Core, bakım aracı, web dosyaları ve Başlat menüsü
   kısayolları aynı pakettedir. Kurulum masaüstü kısayolu eklemez, Windows
   oturumunda otomatik başlatmayı etkinleştirmez ve FFmpeg, FFprobe veya
   WebView2 kurmaz. Devam etmek istemiyorsanız iptal edin.
5. Kurulum bittiğinde **VOD Automation Studio'yu şimdi aç** kutusu başlangıçta
   işaretli değildir. İsterseniz işaretleyin; aksi halde daha sonra Başlat
   menüsünden Studio'yu açın. Kurulum ve kaldırmada ayrıntılar görülebilir
   ve NSIS ayrıntı listesinden panoya kopyalanabilir; ayrı bir kalıcı
   kurulum log dosyası üretilmez.
6. Tepsi menüsündeki **Local setup diagnostics** ile FFmpeg, FFprobe ve
   WebView2 durumunu inceleyin. Eksik medya araçlarını güvenilir bir kaynaktan
   elle temin edin. WebView2 yoksa tarayıcı seçeneğini kullanabilirsiniz.
   [İlk açılış ve medya araçları](desktop-setup.md) ayrıntıları açıklar.
   Araçların sürüm kontrolü kaynağın gerçekliğini veya codec desteğini
   tek başına doğrulamaz. Bu kurulum hesap bağlamaz veya otomasyonu
   etkinleştirmez.

Güncelleme sırasında çalışan ya da kilitli uygulama dosyaları, bağlantılı
dosyalar veya denetlenemeyen yollar güvenli biçimde reddedilir. Eski web
dizininde beklenmeyen içerik varsa kendi dosyalarınızı koruyup dışarı
taşıdıktan sonra yeniden deneyin. Kurulum otomatik olarak başka süreçleri
sonlandırmaz; kurulu Tray'in kendi kontrollü çıkış komutunu kullanır.

Kaldırıcı da dil seçimi gösterir. Kaldırma uygulama dosyalarını, kısayolları
ve mevcut isteğe bağlı oturum başlangıç kaydını kaldırır; veri, SQLite,
OAuth bilgileri ve yerel medya korunur. Eski hash'li web dosyaları ve
bilinmeyen dosyalar kalabilir. Bu kalanları içeriklerini incelemeden
silmeyin. Kısayol dosyasının sabit adı olan 'Uninstall.lnk' önceki
sürümlerle uyumluluk için iki dilde de aynıdır.

## English

1. Verify the published SHA-256 of the Windows x64 package from a trusted
   source. Development builds may be unsigned; a checksum alone cannot
   establish the publisher's identity. Finish or safely stop active jobs,
   then exit the tray and any independently launched Core, Studio or
   maintenance process. Back up your data separately if needed.
2. Open setup as a standard Windows user and choose English or Turkish.
   Cancel exits setup. The installer requests user-level execution, offers
   no system-wide installation, and does not download dependencies.
3. Review the read-only application path and separate default data path.
   The fixed application location is
   '%LOCALAPPDATA%\Programs\VOD Automation Studio'; the default data
   location is '%LOCALAPPDATA%\VODAutomationStudio\data'. Keep custom data
   and media outside 'web/dist'. Setup does not let you change these paths
   or measure your media storage capacity. Check available space beforehand.
4. The package includes Studio, Tray, Core, maintenance, web files and
   Start menu shortcuts. Setup adds no desktop shortcut or login startup
   entry and installs no FFmpeg, FFprobe or WebView2. Cancel if you need
   to free space or prepare a backup.
5. On the finish page **Start VOD Automation Studio now** is initially
   unchecked. Select it only if you want to start Studio now; otherwise
   open it later from the Start menu. Setup/uninstall details are shown
   and can be copied from the NSIS details list; no separate persistent
   installer log file is generated.
6. Open **Local setup diagnostics** from the tray to inspect FFmpeg,
   FFprobe and WebView2. Obtain missing media tools manually from trusted
   sources. Use the browser option if WebView2 is missing. See
   [first run and media setup](desktop-setup.md). Version checks alone
   cannot establish authenticity or codec support. Setup does not connect
   accounts or enable automation.

Upgrade refuses running/locked or linked application files and paths that
cannot be inspected safely. Unexpected content in the old web tree must
be preserved and moved out before retrying. Setup does not force-kill
arbitrary processes; it uses the installed tray's own shutdown command.

Uninstall offers the language selector again. It removes installed
application files, shortcuts and the optional existing login entry while
retaining data, SQLite files, OAuth credentials and local media. Old hashed
web assets and unknown files may remain. Inspect them before removing
anything manually. The fixed 'Uninstall.lnk' filename remains unchanged
in both languages for upgrade/removal compatibility.

## Offline developer checks / Çevrimdışı geliştirici kontrolleri

The script is Unicode NSIS with an explicit UTF-8 BOM; the existing build
invocation does not need a new input-charset option. The English and
Turkish MUI languages, project-specific LangStrings and the non-persisted
language selector cover both setup and removal. Silent mode does not show
the language dialog or the review/finish pages; it follows NSIS language
selection and existing setup guards.

Run the dedicated source checks with the existing pinned Node 24.19.0
from the repository root:

    & .tools/node/node-v24.19.0-win-x64/node.exe --test packaging/windows/installer-localization.test.mjs

The tests check both language tables, localized guard dialogs, UTF-8,
read-only paths, unchecked launch, and retained setup/uninstall fences.
They do not start an installer or modify system configuration. The
existing packaging contract is documented in [packaging/README.md](../packaging/README.md).

An offline synthetic NSIS compile, if separately coordinated, can check
compiler compatibility without running the output. It must use existing
NSIS 3.13 and a unique isolated directory, with inert placeholder files;
the result is not a distribution or an installable release candidate.

Local evidence (2026-12-11, develop/v1, HEAD
057479eff7e7ea28b4b296a8aaceec6dc5a7a5e5, dirty shared tree):
the focused Node test command passed 6/6, zero skipped. A separately
approved single NSIS 3.13 compile using /V3, /DBUNDLE, /DOUTPUT and
/DAPP_VERSION=0.3.2 succeeded (exit 0, UTF8 source, no compiler warnings
reported, four install pages and two removal pages, two language tables
in each). The inert 96,786-byte synthetic output had SHA-256
aa091f9dbd87df694f00320a6d14ac0b084046dec5f87a09860e8468e43ac9da.
The compiled installer source SHA-256 was
02dcb43636f438ede8186dc76e8710ea17e57ca2126c04ae1983fdb45453a910.
Only the newly created scratch files and empty directories were removed
after hashing; the synthetic EXE was never executed.

Remaining acceptance (A21/A29): genuine standard-user clean install,
upgrade and uninstall, TR/EN visual layout and keyboard testing (including
long/Unicode paths), native WebView2 and media setup, disk/Windows-version
requirements, explicit data/media storage and dependency choices, and an
independent user's first-result walkthrough. A fixed install policy is
intentional for the existing guards; changing it would require reviewing
the path and uninstall model. No automatic dependency installation,
desktop shortcut option, separate persistent installer log, or real
installed lifecycle acceptance is implemented by this localization slice.
