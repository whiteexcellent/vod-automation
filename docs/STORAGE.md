# Depolama envanteri ve güvenli saklama

`vod.storage` veri klasörünün kullanımını gösterir, sonlu bir temizleme planı
oluşturur ve yalnızca doğrulanmış yükleme kopyalarını emekliye ayırır.
Otomatik temizleme ilk kurulumda kapalıdır. Bu geliştirme sırasında üretim
medyası üzerinde temizleme yapılmaz; testlerin bütün dosyaları ve veritabanları
geçici test klasörlerinde oluşturulur.

## Korunan veriler

OBS özgün kayıtları, `intake` dosyaları, `source.media`, `source.partial`,
`kick-source.*`, indirme durum dosyaları, kuyruk veritabanı, yetkilendirme ve
yapılandırma dosyaları silinmez. Kapaklar, altyazılar, konuşma dökümleri,
`prepared.json`, Shorts manifestleri ve kalite raporları korunur. İş,
yükleme, kaynak, idempotency ve denetim kayıtları kalıcıdır.

Yeni, hazırlanmış, çalışan, tekrar denenecek, engellenmiş, başarısız,
YouTube işlemesi devam eden veya disk bekleyen işler temizlenmez. Bir işte
yüklenmemiş veya incelenmemiş bir Short bulunması bütün işi korur. Çıktılardan
biri başka bir işin dosya kaynağıysa veya yapılandırılmış kayıt klasöründeyse
iş temizlenmez. Bilinmeyen dosyalar ve eski geçici klasörler korunur.

Silinebilecek tek dosyalar, ilgili işin kayıtlı manifestlerinde bulunan
`vod-01.mp4`, `vod-02.mp4`, … ve `short-01.mp4` … `short-10.mp4` kopyalarıdır.
Dosya adı eşleştirme işlemi bir klasörü topluca silmek için kullanılmaz;
her planda tek tek dosya adları ve kimlikleri saklanır. Kaynak silmeyi açan
bir ayar bulunmaz.

## Uygunluk için gereken kanıt

Her aday işin durumu `completed` olmalıdır. Bütün VOD parçalarının ve bütün
Shorts dosyalarının benzersiz uzak video kimlikleri bulunmalıdır. Her video
için saklanan son YouTube yanıtı `processed` ve `private`, hedef gizlilik
`private` olmalıdır. VOD kapağının uygulanmış olduğu kaydedilmelidir.
İşin dondurulmuş yayınlama kaydı, manifest dosya boyutu ve SHA-256 değeri,
`uploads` tablosundaki uzak kimlik/boyut/SHA-256 kaydı ve yerel dosya kimliği
birbiriyle uyuşmalıdır. Shorts için kayıtlı inceleme onayı gerekir.

Bu kanıt, son başarılı YouTube durum kontrolünün yerel kaydıdır. Envanter ve
temizleme sırasında dış ağa istek yapılmaz. YouTube'da daha sonra yapılan
silme veya gizlilik değişiklikleri, yeni bir uzlaştırma olmadan yerel kayıt
tarafından bilinemez. Eski veya eksik kanıtla temizlik yapılmaz.

Envanter büyük video içeriklerini okumaz. Temizlemeye geçmeden önce plandaki
her çıktı ve kullanılan manifest tam SHA-256 kontrolünden geçirilir.

## Saklama ayarları

| Alan | İlk değer | Sınır / davranış |
| --- | ---: | --- |
| `enabled` | `false` | Otomatik temizleme için açık tercih gerekir. |
| `min_age_days` | `30` | 1–3650 gün; tamamlanmış işin son güncellemesinden itibaren. |
| `keep_latest` | `3` | 0–10000; henüz emekliye ayrılmamış en yeni tamamlanmış işleri korur. |
| `max_delete_bytes` | `20000000000` | Bir plan için 1–1000000000000 mantıksal bayt. |

`settings(db)` düz bir nesne döndürür: dört ayarın yanında `revision` ve
`config_error` bulunur. Kaydetme isteği `expected_revision` içermelidir.
Eskimiş bir sekme otomatik temizlemeyi yeniden açamaz. Bozuk ayarlar otomatik
temizlemeyi kapatır; onarım önce `enabled: false` ile yapılır, etkinleştirme
ayrı bir sonraki seçimdir.

Manuel temizleme planı da ayar sürümüne bağlıdır. Saklama tercihi değişirse
veya bozulursa, eski plan hiçbir dosyayı kaldırmadan reddedilir ve yeni
inceleme planı gerekir. Sürüm, checksum kontrolünden sonra SQLite yazma
işlemi içinde tekrar doğrulanır.

```python
current = storage.settings(db)
saved = storage.save_settings(db, {
    "enabled": False,
    "min_age_days": 30,
    "keep_latest": 3,
    "max_delete_bytes": 20_000_000_000,
    "expected_revision": current["revision"],
})
```

## API sözleşmesi

- `inventory(cfg, db)`: salt okunur envanter. `disk`, `totals`, `categories`,
  `jobs`, `waiting_space`, `policy`, `limits`, `truncated` ve uyarılar döner.
- `plan(cfg, db, job_ids=None, policy=None)`: adaylar, dosyalar, atlama nedenleri,
  bayt toplamları ve tahmini sonraki boş alanı döndürür. Aday varsa, 15 dakika
  geçerli rastgele `token` döner. Aday yoksa `token` değeri `None` olur.
  İş ve medya değiştirilmez; yalnızca sınırlı plan önbelleği kaydedilir.
- `cleanup(cfg, db, token, worker_lock=None)`: kayıtlı planı yürütür. İstekten
  dosya yolu kabul etmez. Sonuçta emekliye ayrılan işler, silinen dosya/bayt
  sayısı, atlanan ve yarım kalan işler, ölçülen son disk durumu bulunur.
- `retirement(db, jid)`: kullanıcıya gösterilebilen emeklilik durumu. Mutlak
  kaynak yolu, erişim anahtarı veya upload session URL'si içermez.
- `auto_cleanup(cfg, db, worker_lock=None)`: saklama tercihi, duraklatma ve
  `dry_run` durumunu kontrol edip aynı plan/yürütme yolunu kullanır.

Otomatik bakım, genel otomasyon duraklatılmışken ve `dry_run` açıkken çalışmaz.
Ayar sürümü ve duraklatma durumu uzun checksum kontrolünden sonra ve ilk
dosya işleminden önce yeniden kontrol edilir. Açıkça seçilen manuel plan
yürütme, otomatik bakım tercihinden ayrı bir işlemdir.

## Kilitler, eşzamanlılık ve kesinti davranışı

1. Temizleme, veri klasörüne ait `WorkerLock` nesnesine sahip olmalıdır.
   CLI kendi kilidini alır. Sunucu, zaten tuttuğu gerçek ve açık `WorkerLock`
   nesnesini iletir; `True` gibi kilit yerine geçen değerler kabul edilmez.
   Aynı süreçte iki temizleme isteğini ayrıca süreç içi kilit engeller.
2. Plandaki işin bütün saklanan alanları ve yükleme kimlik/boyut/SHA kayıtları
   tekrar karşılaştırılır. Tamamlanma, yaş ve en yeni işleri koruma koşulları,
   kaynak referansları ve yeni Shorts dosyaları yeniden incelenir.
3. Her iş için `storage.retired:<jid>` anahtarında `retiring` niyeti,
   herhangi bir medya değişikliğinden önce ayrı bir SQLite işlemiyle kalıcı
   olarak kaydedilir. İkinci kısa `BEGIN IMMEDIATE` işlemi son durum ve kaynak
   referansı kontrolünü dosya mutasyonuyla birlikte tutar.
4. `DB.retry()` ve `DB.review()`, kendi `BEGIN IMMEDIATE` işlemleri içinde
   `assert_retry_allowed(connection, jid)` çağırmalıdır. `DB.enqueue()` de
   `kind == "file"` olduğunda aynı yazma işlemi içinde
   `assert_source_allowed(connection, db.root, source)` çağırmalıdır.
   Dosyanın kuyruk kilidini beklemeden önce var olması, emekliye ayrılmış
   yükleme kopyasını sonradan yeni kaynak olarak kabul etmeye yetmez. Korunmuş
   `source.media` veya `kick-source.*` özgün dosyaları yeni bir işte kaynak
   olarak kullanılabilir; kısıtlama kayıtlı emekli çıktılar ve karantinadır.
5. POSIX sistemlerinde bütün dizinler no-follow dosya tanıtıcılarıyla açılır.
   Her dosya rastgele adlı, izinleri `0700` olan özel bir karantina dizinine
   atomik olarak taşınır; dosya kimliği tekrar doğrulanır ve yalnızca o tek
   dosya silinir. Boş karantina dizini `rmdir` ile kaldırılır. Rekürsif klasör
   silme kullanılmaz.
6. Windows'ta dizinler junction/reparse noktalarını takip etmeyen handle'larla
   sabitlenir. Videonun checksum'u, yazma ve silme paylaşımını reddeden
   delete-capable handle üzerinde okunur. Aynı handle doğrulamadan silmeye
   kadar açık kalır; `SetFileInformationByHandle(FileDispositionInfo)` ve
   handle'ın kapatılması tam olarak bu dosyayı siler. Büyük dosya checksum'u
   SQLite yazma kilidi altında tekrar hesaplanmaz.

Başarıda kalıcı durum `retired` olur. Dosya hatasında `incomplete` kalır;
hangi dosyaların kaldırıldığı kaydedilir. İşlem niyetten sonra kesilirse
`retiring` kalabilir. Bu durumların tamamı yeniden deneme/yükleme için
korumalıdır. Yerel kopyalar bir işin tamamı için tek bir atomik işlemle
silinmez; kesinti bir kısmi sonuç bırakabilir.

Karantinada kalan dosyalar otomatik olarak silinmez veya eski adlarının
üzerine taşınmaz. Operatör, uzak kimlikleri ve kalan dosyaları uzlaştırmalıdır.
Orijinal kayıt, indirme kaynağı ve kalıcı upload geçmişi bu inceleme için
korunur. Başarılı bir plan token'ının tekrar yürütülmesi önceki makbuzu döndürür.

## Sınırlar ve disk hesabı

Envanter en fazla 5000 iş, 20000 dizin girdisi, sekiz alt dizin seviyesi ve
32 MiB toplam veritabanı/manifest metni inceler. Tek manifest sınırı 2 MiB'dir.
İşlem 10 saniyelik işbirlikli süre sınırını kontrol eder; tek bir işletim
sistemi dosya çağrısının kendisini bu sınır kesemez. Her plan en fazla 100 iş
ve 1000 video dosyası içerir. Sınır aşımı veya güvenli okuma hatası durumunda
silme adayı üretilmez.

Bağlantılar, junction/reparse noktaları, özel dosyalar, birden fazla hardlink'i
olan dosyalar ve başka bir cihaza bağlı iç dizinler temizlenmez. Envanter
bağlantı hedeflerini dolaşmaz. Dış kayıt klasörleri taranmaz; kayıtlı kaynak
yollarının alias bilgisi yalnızca koruma amacıyla çözülür.

Mantıksal dosya boyutu ve, sistem desteklediğinde, ayrılmış blok boyutu ayrı
raporlanır. Temizleme sonrası boş alan bir tahmindir; sparse/compressed
dosyalar, açık okuma handle'ları ve eşzamanlı disk yazımları ölçülen sonucu
değiştirebilir. `waiting_space` işlerinin gerçek devam kararı her zaman yeniden
ölçülen boş alanla verilir.

## Doğrulama kapsamı

```text
/usr/bin/python3 tools/offline_check.py --pattern test_storage.py
```

Testler yalnızca yeni geçici veritabanları ve küçük sentetik dosyalar kullanır.
Gerçek OBS, Kick veya YouTube dosyaları kullanılmaz. Ağ koruması dış DNS ve
bağlantı girişimlerini engeller. Kapsam; durum/yaş/byte koşullarını, eksik özel
yükleme kanıtını, Shorts korumasını, alias/hardlink/symlink saldırılarını,
eskimiş planı, dosya değişimini, retry yarışını, kalıcı niyeti, kısmi hatayı,
kesintiyi, CAS ayarlarını ve duraklatma davranışını içerir. Windows paylaşım
semantiği için ayrıca yalnızca Windows'ta çalışan geçici dosya testi vardır;
Linux çalıştırması bu testi atlar.

Windows uygulamasında kullanılan sözleşmeler Microsoft'un
[CreateFileW](https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-createfilew),
[FILE_DISPOSITION_INFO](https://learn.microsoft.com/en-us/windows/win32/api/winbase/ns-winbase-file_disposition_info)
ve [SetFileInformationByHandle](https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-setfileinformationbyhandle)
belgeleriyle karşılaştırılmıştır. Bu belge incelemesi, Windows üzerinde gerçek
dosya sistemi testinin yerine geçmez.
