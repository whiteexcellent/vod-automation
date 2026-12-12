# Windows setup lifecycle: failure handling / Windows kurulum yaşam döngüsü

This slice addresses a local V1-19.1/19.4 gap in the existing offline,
per-user installer. It preserves the existing install and data paths,
English/Turkish choice, optional unchecked launch, Start menu shortcuts,
and separate read-only tray diagnostics. No account, media-tool download,
automatic dependency installation, or automation setting is added.

## Türkçe

- Kurulum, tepsiyi kapatmadan önce ve kurulum kilidini aldıktan sonra,
  uygulama dosyalarının tahmini açılmış boyutunu kullanıcının erişebildiği
  disk alanıyla karşılaştırır. Ölçülemeyen veya yetersiz alan kurulumu
  durdurur. Bu, medya alanı, yazma izni, çalışma uyumu veya güvenlik rezervi
  garantisi değildir.
- Kurulum veya güncellemede zorunlu dosya yazımı, kısayol ya da Windows
  kaldırma kaydı işlemi hata verirse işlem durur. Başarı bildirilmez ve
  kurulum ayrıntıları hangi işlemin tamamlanmadığını gösterir. Yeni sürüm
  numarası diğer zorunlu yazımlardan sonra kaydedilir. Daha önce yapılan
  değişiklikler kalabilir; bu, atomik geri alma değildir.
- Kaldırıcı önce uygulamanın kendi kontrollü kapanma ve isteğe bağlı
  başlangıç kaydını kaldırma yolunu kullanır. Bilinen dosyaları siler ve
  artık bulunmadıklarını kontrol eder. Erişim hatası ile eksik dosya aynı
  değildir. Bilinen uygulama dosyalarının kaldırılması başarısızsa Windows
  kaldırma kaydı ve kaldırıcı dosyası korunur. Sonraki kayıt/kısayol
  temizliğinde hata oluşursa kaldırıcı dosyasını sabit kurulum dizininden
  yeniden çalıştırın. Eski hash'li web varlıkları, bilinmeyen dosyalar ve
  kullanıcı verileri korunur.
- Hata oluştuğunda Studio'yu başlatmayın. Ayrıntıları inceleyin, çalışan
  süreçleri güvenle kapatın, yeterli alan sağlayın ve güvenilir aynı
  kurulum paketini tekrar çalıştırın. Bir sürümün karışık dosyaları
  kalmışsa çalıştırmadan önce kurulumu tamamlayın. Kurulum veritabanını
  geri yüklemez; veri yedeği ayrı tutulmalıdır.

## English

- Setup compares the estimated uncompressed application payload with
  caller-available disk space both before requesting tray shutdown and
  after acquiring the setup guard. Unknown or insufficient space stops
  the attempt. This is a lower-bound preflight, not a guarantee of media
  capacity, write access, runtime compatibility or a storage reserve.
- Required payload, shortcut and uninstall-registration errors abort the
  section with a nonzero error level and localized diagnostics. The new
  version is written only after earlier required writes succeed. Earlier
  writes may remain; this is not an atomic rollback implementation.
- Uninstall uses the existing owned-tray shutdown and opt-in startup
  removal protocol, checks deletion of exact known files, and treats an
  absent file differently from an inaccessible or remaining file. Payload
  removal failures retain the Windows removal registration and uninstaller.
  If later metadata cleanup fails, retry the uninstaller from the fixed
  application directory. Old hashed static assets, unknown files, and
  user data remain untouched. Empty-directory cleanup is best effort.
- On failure keep Studio closed, review setup details, free space or
  resolve locks, and retry the trusted setup package. An interrupted
  upgrade may leave mixed application files; complete setup before
  starting Studio. Database recovery is separate from software setup.

## Offline evidence and limits

Run from the repository root:

```powershell
& .tools/node/node-v24.19.0-win-x64/node.exe --test packaging/windows/installer-localization.test.mjs packaging/windows/installer-lifecycle.test.mjs
```

The tests inspect the NSIS source contract: failure fences, scoped paths,
disk-check ordering, the registration commit order, the known-file
removal allowlist, retry behavior, and both language tables. They do not
execute NSIS, inject native API errors, modify the registry, or prove the
behavior of Windows APIs. An inert scratch-only NSIS compilation verifies
syntax and compiler compatibility, not installation or removal.

Still HOLD for A21/A22/A29: clean standard-user installation, Unicode and
space-containing paths, real disk/permission/locked-file fault injection,
failed-upgrade recovery, native WebView2/FFmpeg behavior, and actual
uninstall/reboot/autostart acceptance. Atomic rollback, customizable
installation/media paths, desktop shortcut choice, verified dependency
installation, full OS compatibility gating and a persistent installer log
remain separate work. An existing shortcut or registration from a partial
older installation may require manual review. Do not claim those items
are completed by these offline checks.
