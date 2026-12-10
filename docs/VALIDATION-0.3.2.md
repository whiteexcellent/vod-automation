# 0.3.2 yerel geliştirme adayı

10 Aralık 2026. Kaynak `f014f4639a9ed55cae2376c02cc2faeb303816ae` (`develop/v1`). Her iki paket manifestinde bu commit ile `dirty: false` kaydedildi. Windows ara yüzü sıfırdan derlendi, Linux paketi aynı derlenmiş web dosyalarını kullandı.

| Çıktı | Bayt | SHA-256 |
| --- | ---: | --- |
| `vod-automation-studio-0.3.2-windows-amd64.zip` | 17838767 | `218063cbfa83f2da136af87eb305966d7c4959f49f66f7a0e9e97f9b569d9892` |
| `vod-automation-studio-0.3.2-windows-amd64-setup.exe` | 12159609 | `233f7e2a0ec3dd9d6f26bed62b8b0bd50bcd121babe3b32f408fd9a01444cde2` |
| `vod-automation-studio-0.3.2-linux-amd64.tar.gz` | 9734146 | `5bb1cefcd36bd743bdf13a175f6d3a7a88560d5f30d20910928c58bae6396cd6` |

Dosyalar `dist/` altında. Dış hash'ler, açılmış her iki arşivde içerik listesi, dosya hash'leri ve kaynak commit'i doğrulandı. Linux arşivindeki Core ve bakım aracının yürütülebilir izinleri de kontrol edildi. 0.3.0 ve 0.3.1 arşivleri önceki sürümlerine ait.

Windows'ta paketten çıkan Core boş veri dizininde sunucu modunda çalıştırıldı. Web arayüzü açıldı, otomasyon duraklatıldı, Core kapatılıp yeniden açıldığında duraklatma korundu. Ayrı bir taşınabilir paket testinde tray, tek Core, Wails/WebView2 penceresi ve düzgün kapanış geçti. WebView2 kapanırken `Chrome_WidgetWin_0` için 1412 iletisi yazdı. Test sahip olunan süreçlerin sonlandığını doğruladı.

NSIS dosyası üretildi. Kurulum, yükseltme, otomatik başlatma ve kaldırma kabulü temiz Windows ortamı bekliyor. Linux paketi Windows üzerinde çapraz derlendi. CI'ye eklenen native Linux paket denemesi uzakta henüz çalıştırılmadı. Bağımsız denetim, proje lisansı, iki bağımlılık bildirimi ve imzalı yayın açık. [V1 kabul kayıtları](V1-ACCEPTANCE.md)

Offline build komutları ve kayıt dosyaları:

```powershell
./scripts/Build-Windows.ps1 -GoExe ./.tools/go/bin/go.exe -NodeDir ./.tools/node/node-v24.19.0-win-x64 -NsisExe ./.tools/nsis/nsis-3.13/makensis.exe -Version 0.3.2
./scripts/Build-LinuxCross.ps1 -GoExe ./.tools/go/bin/go.exe -NodeDir ./.tools/node/node-v24.19.0-win-x64 -Version 0.3.2
./scripts/Test-WindowsBundle.ps1 -Bundle dist/vod-automation-studio-0.3.2-windows-amd64 -NativeStudio
```

Go modülleri ve npm bağımlılıkları yerel önbellekten okundu. `.cache/v1-check-7004a2cda405457a98cc32f049f26b71/` içinde `package-windows.txt`, `package-linux.txt` ve `native-studio.txt` kayıtları bulunur. [Test matrisi](TEST-MATRIX.md)
