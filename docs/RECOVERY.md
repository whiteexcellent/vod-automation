# Kurtarma / recovery

Core ve tray'i kapatın. Yedek ve geri yükleme hedeflerinin üst dizinleri mevcut olmalı. Tam yedek için uygulama veri dizinini ve yeni bir ZIP yolu verin.

```powershell
vod-maintenance backup --data-dir D:\Studio\data --archive E:\Backups\full.zip
vod-maintenance verify --archive E:\Backups\full.zip
vod-maintenance restore --archive E:\Backups\full.zip --data-dir D:\Restored\studio
```

Medya ayrı bir diskteyse katalog yedeği kanal, proje, chat ve medya kayıtlarını korur. Kaynak disk çevrimdışıyken de bu yedek alınabilir. Ayrı medya kopyasını oluşturmak ve saklamak operatörün sorumluluğudur.

```powershell
vod-maintenance backup --metadata-only --data-dir D:\Studio\data --archive E:\Backups\catalog.zip
vod-maintenance verify --archive E:\Backups\catalog.zip
vod-maintenance restore --archive E:\Backups\catalog.zip --data-dir D:\Restored\studio --media-from F:\StudioMedia
```

`--media-from` doğrudan kayıtlı dosyaların bulunduğu dizindir. Araç her dosyanın kayıtlı boyutunu ve SHA-256 değerini doğrular. Eksik veya değişmiş dosyada yeni hedef yayımlanmadan durur. Yalnızca katalog geri yüklenecekse seçeneği atlayın. JSON çıktısındaki `external_media` dizisi oynatma için gereken dosyaları listeler.

Geri yüklenen dizinde kuyruğun duraklatıldığını, projeleri ve medyayı kontrol edin. Sonucu belirsiz YouTube işlemlerini hedef kanalda uzlaştırın. Hesapları yeniden bağlayıp otomasyonu bilinçli olarak devam ettirin.

**English.** Stop Core before backup. Use a new archive path and a new restore destination. A full backup includes registered media. A metadata-only backup records the expected external files in its manifest. Use `--media-from` on restore to validate and copy those files, or omit it to open the restored catalog with media offline. Both modes sanitize operational job data and require account reconnection. Store archives on trusted storage with appropriate access controls. [Format and data coverage](../internal/backup/README.md)
