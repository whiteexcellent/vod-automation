# Kurtarma / recovery

10 Aralık 2026 güncellemesi: Normal başarılı indirme, SQLite sonuç commit'i ve kesin asset/receipt/hash kontrolünden sonra part ve makbuz temizliğine izin verir. Başlangıç taraması sınırlıdır (512 MiB/aday, 2 GiB toplam, 4 s/aday ve 30 s toplam); kalan büyük/çelişkili kanıtlar silinmez. Final medya ve çapraz süreç lock dosyası bu temizlikle kaldırılmaz. Sonucu belirsiz bir işi yeni idempotency key ile tekrar başlatmayın. Aynı URL ve aynı hedef kanal/içerik guard'ı yeni çift etkiyi engeller.

Proje taslakları aynı browser/WebView origin ve kalıcı veritabanı `data_id` içinde saklanır. Açılmış ve kaydedilmiş geçerli proje için yerel kurtarma seçeneği kullanın; base/revision değişmişse yalnızca yeni kopya oluşturulur. Kurtarılan taslak açık Save olmadan sunucuya yazılmaz. Browser depolaması taşınabilir yedek veya çapraz sekme transaction değildir. Sansürlü restore yeni data_id üretir, önceki operasyonel kimlik/yükleme izinlerini taşımaz; gerçek sağlayıcı etkileri ayrıca uzlaştırılmalıdır. [Güncel kanıt](VALIDATION-2026-12-10-P0-P1.md).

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

Şema 1, 2 veya 3 içeren bir veritabanını yeni Core ile ilk kez açtığınızda, Core önce veri dizininde `before-schema-<sürüm>-*/studio.sqlite` kopyasını oluşturup doğrular. Bu ham kopya o anda kaydedilmiş görev içeriklerini ve sağlayıcı oturum bilgilerini içerebilir. Veri diziniyle aynı erişim izinleriyle saklayın. SQLite işlemi başarısız olursa eski şema ve görevler korunur. Başarılı geçişte eski görevler normal öncelikle ve zaman kısıtı olmadan açılır.

Şema 2 ve 3 ile alınmış taşınabilir ZIP yedekleri yeni bir dizine geri yüklenebilir. Şema 4 yedekleri görevlerin önceliğini ve en erken başlangıç zamanını da korur. Geri yüklenen dizinde kuyruğun duraklatıldığını, projeleri ve medyayı kontrol edin. Tamamlanmamış görevler incelemeye alınır. Sonucu belirsiz YouTube işlemlerini hedef kanalda uzlaştırın. Hesapları yeniden bağlayıp otomasyonu bilinçli olarak devam ettirin.

**English.** Stop Core before backup. Use a new archive path and a new restore destination. A full backup includes registered media. A metadata-only backup records the expected external files in its manifest. Use `--media-from` on restore to validate and copy those files, or omit it to open the restored catalog with media offline. Both modes sanitize operational job data and require account reconnection. Store archives on trusted storage with appropriate access controls. [Format and data coverage](../internal/backup/README.md)

## Aynı indirme işini kurtarma (şema 5 çalışma ağacı)

Doğrulanmış kısmi aktarım ve yayımlama kanıtı, medya dizinindeki işe bağlı `.vod-<id>.part`, `.vod-<id>.checkpoint.json`, `.vod-<id>.lock` girdilerinde korunur. Bunları elle düzenlemeyin, başka işin dosyasıyla değiştirmeyin veya doğrulanmamış dosyayı kayıtlı medya olarak sunmayın. Uygulama kapandıktan sonra kuyrukta incelemeye ayrılan iş için **Doğrula / güvenle sürdür** seçeneğini kullanın. Core yerel SHA-256, kaynak/iş/kalite bağını ve tamamlanan baytları doğrular. Tamamlanmış dosya varsa sağlayıcıya yeni istek yapmadan uzlaştırır; kısmi kanıt varsa aynı işi sıraya alır. Kanıt yoksa, kaynak değişmişse, iptal edilmişse veya güvenli sınır aşılmışsa işlem reddedilir. Boş olduğu kanıtlanan ilk disk beklemesi ayrı bir durumdur.

Doğrudan çapraz süreç devamı, bilinen uzunluk ve güçlü HTTP doğrulayıcısı ister. HLS önceki manifesti ve tamamlanmış segmentleri doğrular; güçlü doğrulayıcısı olmayan segmenti tekrar okuyup hash karşılaştırabilir. Bu ağ maliyeti bilinçli bir bütünlük tercihidir. Yalnızca kalıcı olarak işaretlenmiş önek güvenilir; en son yazılan fakat commit edilmemiş kuyruk güvenilir değildir. Disk rezervi yazmadan önce kontrol edilir; gerçek ENOSPC ve güç kesintisi kabulü ayrıca yapılmalıdır. Üç otomatik deneme ve toplam sekiz claim üst sınırı vardır; sağlayıcının kaydedilmiş Retry-After süresi elle sürdürmeyle de atlanmaz.

Taşınabilir yedekler operasyonel checkpoint, korunan OAuth bilgileri ve sağlayıcı yazma yetkisini taşımaz. Restore edilmiş görevleri otomatik tekrar başlatmayın. Medya envanteri kurtarma girdilerinin mantıksal boyutunu ayrı gösterir; sabit bağlantılı part ile nihai dosya fiziksel blok paylaşabilir. Toplamı boş disk kazanımı sanmayın. Temizlik güvenli kayıt ve sonuç kanıtından sonra yapılır; kilit dosyasının varlığı tek başına devam kanıtı değildir.
