# V1-23 koordinatör bağlantısı

## Başlatma ve loglar

Güvenilir yerel ve kullanıcıya özel bir dizinde yalnız tanılama için ayrılmış SQLite dosyasını açın. Uygulama DB'si, tarayıcı girdisi veya uzaktaki bir yolu kullanmayın. `diagnostics.OpenHistory(ctx, db)` tek bağlantı ve DELETE rollback journal kullanır. Yalnız kapalı Operation, Code ve NewCorrelation ile üretilmiş işlem kimliğini `history.Record(ctx, op, code, correlation)` ile kaydedin. Aynı görev boyunca aynı opak korelasyonu taşıyın. Yazma hatasını çağıran işler ve kullanıcı işlemini sürdürür. Disk doluyken aynı hata için tekrar log yazmayın. Kapanışta DB'yi kapatın. Son 1024 olay ve son 24 saat sınırı vardır; zaman aşımı okuma sırasında filtrelenir ve sonraki başarılı yazmada fiziksel satırlar budanır. Ana DB 512 KiB ile sınırlı, geçici rollback journal ek yer kullanır. Bu ayrı dosya OS-level erişim kontrolü gerektirir.

## Sağlık

Startup bir HealthStore yaratır. Windows'ta tek WindowsCoreSampler örneğini düşük frekanslı mevcut istatistik üreticisinde tekrar kullanın. Sample(store) ve SampleWindowsDisk(store, trustedDataPath, reserveBytes) çağırın. CPU, tüm mantıksal işlemcilerin kapasitesine göre yüzde, RAM çalışma kümesi baytlarıdır. İlk CPU ölçümü için iki örnek gerekir. Disk kapasitesi, kullanıcıya uygun boş alan ve rezerv bayt cinsindedir.

Mevcut işlem sonuçlarını `store.Observe(metric, value, observedAt, verified)` ile yayımlayın. SQLiteIntegrity son doğrulanmış bütünlük kontrolünden, QueuePending kuyruktan, AgentsConnected uzak ajan kayıtlarından, OAuthConnected doğrulanmış yerel YouTube oturum gözleminden, FFmpegReady ve FFprobeReady son araç kontrolünden, BackupHealthy ve UpdateHealthy ilgili sonuçlardan gelir. Başarı durumu için 1 ve doğrulanmış olumsuz durum için 0 kullanın. Eksik ölçümde yazmayın, doğrulanamamış gözlem için verified=false kullanın. Kurulu OAuth ayarını bağlı hesap kabul etmeyin. Sağlık sorgusunda araç/probe başlatmayın.

Koordinatörün yönetim router'ında önerilen salt okunur `GET /api/v1/diagnostics/health` aynı doğrulanmış oturum/kurulum sınırında no-store JSON ile `store.Snapshot(time.Now(), 5*time.Minute)` döndürür. App.svelte içindeki `<HealthObservations {lang} samples={observations}/>` bileşenine verin. Oturum değiştiğinde eski örnekleri atın. Başlangıçta boş nesne her satırı bilinmiyor gösterir.

## Destek raporu

Tek bir doğrulanmış AdminGate örneği için sunucu başlangıcında güvenilen broker'dan SupportReportIdentity{InstanceID,DataID} alın. Her çağrıda etkin kimliği güvenilir server durumundan ölçen current(ctx) sağlayın. İstemciden gelen kimlikleri kullanmayın. Yeni handler'ı aşağıdaki sözleşmeyle oluşturun ve yalnız aynı gate'in WrapManagement sınırının arkasına yerleştirin.

```go
cfg := core.SupportReportConfig{
    Origin: origin,
    Authorize: core.BoundSupportReportAuthorizer(gate, expected, current),
    History: history,
    Health: healthStore,
}
managementMux.Handle(core.SupportReportPath, core.NewSupportReportHandler(cfg))
```

Bu snapshot'ta support-report endpoint'i http.go içinde kayıtlı değildir. Bağlantıdan önce sırasıyla kimlik doğrulama, CSRF, yanlış Core/data, lease yenileme veya iptal, deadline ve response-chunk kontrollerini doğrulayın. Yetkili istemci transport(selection, signal, format) aynı origin üzerinde yalnız POST yapar, sinyali fetch'e geçirir, redirect:error ve Content-Type:application/json gönderir. format=json için Accept:application/json zorunludur. CSRF ve oturum aktarımı mevcut yönetim istemcisi üzerinden sağlanır. ZIP eski istemciler için varsayılandır. Paneli yalnız yerel doğrulanmış oturumla etkinleştirin; operatorScope oturum, Core veya veri dizini değiştiğinde değişmelidir. Aynı HealthStore ve History nesneleri panel ve rapora kaynak olur. JSON seçili iki bölümden oluşabilir; önizlemedeki Blob ikinci ağ isteği olmadan yerel olarak kaydedilir. Ağ yüklemesi yoktur.

Bağlantı kabulü: oturum değişirken eski yanıt indirilmemeli; farklı veri dizini 403 vermeli; veri olmayan sağlık ölçümleri unknown kalmalı; seçilmeyen operasyonlar JSON'a girmemeli; disk hatası ana işi durdurmamalı. Gerçek runtime, tarayıcı indirme ve temiz kullanıcı kabulü koordinatörde açıktır.
