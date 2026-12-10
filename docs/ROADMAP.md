# V1 geliştirme panosu

`develop/v1` dalı `eaa0047` kaynak kaydından ilerler. Kod ve testler birlikte commit edilir. Planın bölüm numaraları kalıcı iş kimliklerinin temelidir. Ayrıntılı şartlar [V1 kapsamı](V1-SCOPE.md) içinde, sürüm kararı [32 kabul kriterinde](V1-ACCEPTANCE.md) izlenir.

`TODO` açık iş, `IN_PROGRESS` devam eden iş, `IMPLEMENTED` kodu bulunan iş, `VERIFIED` kapsamı kanıtlanan iş, `BLOCKED` dış bağımlılık bekleyen iş, `DEFERRED` V1 sonrasına ayrılan iştir. Bir bölümün mevcut alt özellikleri, bölümün tümünü doğrulamak için yeterli değildir.

## V1-3 · Mevcut geliştirmelerin korunması ve projenin düzenlenmesi

Yerel 0.3.1 kaynakları eaa0047 ile korundu. İlgili kaynaklar `repo, docs`. Bağımlı olduğu bölümler —.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-3.1 | Kaynak kod yönetimi | IN_PROGRESS |
| V1-3.2 | Merkezi görev takip sistemi | IN_PROGRESS |

## V1-4 · Görev motoru ve otomasyon altyapısının tamamlanması

Kuyrukta düşük, normal ve yüksek öncelik ile en erken başlangıç zamanı kalıcıdır. Bekleyen görevlerin planı arayüzden değiştirilebilir. Şema yükseltme ve eski yedekten dönüş deneyleri [test matrisinde](TEST-MATRIX.md) yer alır. Genel görev bağımlılıkları, kanal bazlı kuyruk ve görev bazlı zaman aşımı açık. İlgili kaynaklar `internal/jobs, internal/core`. Bağımlı olduğu bölümler 3, 15.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-4.1 | Görev türleri | TODO |
| V1-4.2 | Kalıcı görev yaşam döngüsü | IN_PROGRESS |
| V1-4.3 | Çifte işlem yapılmasının önlenmesi | IN_PROGRESS |

## V1-5 · Kick entegrasyonunun tamamlanması

Canlı kanal ve imzalı webhook adaptörleri mevcut. Resmî sözleşme KICK-API.md içinde. İlgili kaynaklar `internal/kick, internal/chat`. Bağımlı olduğu bölümler 4.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-5.1 | Güncel API durumunun doğrulanması | IN_PROGRESS |
| V1-5.2 | Çoklu Kick kanal yönetimi | TODO |
| V1-5.3 | Canlı yayın başlangıç ve bitiş sistemi | TODO |
| V1-5.4 | Webhook yönetimi | TODO |
| V1-5.5 | Otomatik VOD keşfi | BLOCKED |

## V1-6 · İndirme motorunun eksiksiz hale getirilmesi

Yetkili HTTPS ve sınırlı HLS desteği mevcut. İlgili kaynaklar `internal/download, internal/assets`. Bağımlı olduğu bölümler 4, 13.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-6.1 | Kalite seçimi | TODO |
| V1-6.2 | Doğrudan medya indirme | TODO |
| V1-6.3 | HLS indirme | TODO |
| V1-6.4 | İnternet yönetimi | TODO |
| V1-6.5 | Disk alanı yönetimi | TODO |

## V1-7 · Medya motoru ve görüntü kalitesi

Sentetik kısa medya doğrulaması var. İlgili kaynaklar `internal/media, internal/composition`. Bağımlı olduğu bölümler 6.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-7.1 | Akıllı medya işleme | TODO |
| V1-7.2 | Kalite koruma sistemi | TODO |
| V1-7.3 | Medya kalite raporu | TODO |
| V1-7.4 | Medya regresyon testleri | TODO |

## V1-8 · Gelişmiş video editörü

Ardışık klipler ve bindirmeler var. Çok katman ve keyframe kabulü açık. İlgili kaynaklar `web/src, internal/composition`. Bağımlı olduğu bölümler 7.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-8.1 | Çok katmanlı timeline sistemi | TODO |
| V1-8.2 | Geçiş efektleri | TODO |
| V1-8.3 | Animasyon ve keyframe | TODO |
| V1-8.4 | Ses editörü | TODO |
| V1-8.5 | Proxy sistemi | TODO |
| V1-8.6 | Proje kaydetme ve düzenleme geçmişi | TODO |

## V1-9 · Chat arşivi ve sohbet editörü

İmzalı teslimat, JSONL ve temel bindirme var. İlgili kaynaklar `internal/chat, internal/chatrender`. Bağımlı olduğu bölümler 5, 7.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-9.1 | Chat toplama | TODO |
| V1-9.2 | Chat import/export | TODO |
| V1-9.3 | Chat senkronizasyon motoru | TODO |
| V1-9.4 | Chat görünüm editörü | TODO |
| V1-9.5 | Emote ve rozet sistemi | TODO |

## V1-10 · Kapak editörünün tamamlanması

Kapak ve şablon editörü mevcut. İlgili kaynaklar `web/src/CoverPanel.svelte`. Bağımlı olduğu bölümler 7.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-10.1 | Kapak kaynakları | TODO |
| V1-10.2 | Katman tabanlı tasarım | TODO |
| V1-10.3 | Kapak şablonları | TODO |
| V1-10.4 | Nihai kapak çıktısı | TODO |

## V1-11 · YouTube entegrasyonu ve kanal yönetimi

Oturum uzlaştırması test ediliyor. Gerçek kanal ve yükleme kabulü açık. İlgili kaynaklar `internal/youtube, internal/oauth`. Bağımlı olduğu bölümler 4.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-11.1 | Çoklu hesap sistemi | TODO |
| V1-11.2 | Kolay OAuth sihirbazı | TODO |
| V1-11.3 | Video yükleme sistemi | IN_PROGRESS |
| V1-11.4 | Gizlilik politikasının kesinleştirilmesi | TODO |
| V1-11.5 | Video ve playlist yönetimi | TODO |
| V1-11.6 | Gerçek testler | BLOCKED |

## V1-12 · Tam otomatik VOD iş akışları

Açıkça bildirilen kaynaktan başlayabilen iş akışı mevcut. İlgili kaynaklar `internal/core/workflows.go`. Bağımlı olduğu bölümler 4, 5, 6, 11.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-12.1 | Kanal bazlı otomasyon profili | TODO |
| V1-12.2 | Çalışma modları | TODO |
| V1-12.3 | Otomasyon güvenlik mekanizmaları | TODO |

## V1-13 · Depolama, medya kütüphanesi ve otomatik temizlik

Bütünlük kontrolü mevcut. Disk envanteri ve saklama politikaları açık. İlgili kaynaklar `internal/assets, internal/jobs`. Bağımlı olduğu bölümler 3.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-13.1 | Dosya sınıflandırması | TODO |
| V1-13.2 | Depolama yönetimi özellikleri | TODO |
| V1-13.3 | Temizlik sistemi | TODO |

## V1-14 · Düşük RAM, CPU ve GPU kullanımı

Profil ve kısa medya ölçümleri var. Uzun VOD testi açık. İlgili kaynaklar `internal/resource, internal/media`. Bağımlı olduğu bölümler 4, 7.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-14.1 | Core optimizasyonu | TODO |
| V1-14.2 | FFmpeg işlem yönetimi | TODO |
| V1-14.3 | Kaynak profilleri | TODO |
| V1-14.4 | GPU hızlandırma | TODO |
| V1-14.5 | Performans hedefleri | TODO |
| V1-14.6 | Uzun süreli benchmark | TODO |

## V1-15 · Veritabanı altyapısı ve veri bütünlüğü

Mevcut şemalar ve yedek uyumluluğu var. Büyük ölçek testleri açık. İlgili kaynaklar `internal/jobs, internal/chat, internal/backup`. Bağımlı olduğu bölümler 3.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-15.1 | Şema yönetimi | TODO |
| V1-15.2 | Performans ve bakım | TODO |
| V1-15.3 | Veri tipleri | TODO |
| V1-15.4 | Ölçek testleri | TODO |

## V1-16 · PC, sunucu ve hibrit çalışma modeli

İki süreçli koordinasyon testi var. Gerçek cihazlar arası medya aktarımı açık. İlgili kaynaklar `internal/remote, cmd/vod-core`. Bağımlı olduğu bölümler 4, 6, 13.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-16.1 | PC modu | TODO |
| V1-16.2 | Sunucu modu | TODO |
| V1-16.3 | Hibrit mod | TODO |
| V1-16.4 | Ajan özellikleri | TODO |
| V1-16.5 | Makineler arası medya transferi | TODO |
| V1-16.6 | Uzak görev yürütme | TODO |
| V1-16.7 | Gerçek ortam testleri | TODO |

## V1-17 · Güvenlik ve gizlilik

Yerel korumalar mevcut. Bağımsız inceleme açık. İlgili kaynaklar `internal/securestore, internal/core`. Bağımlı olduğu bölümler 3.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-17.1 | Kimlik bilgilerinin korunması | TODO |
| V1-17.2 | API güvenliği | TODO |
| V1-17.3 | Dosya ve ağ güvenliği | TODO |
| V1-17.4 | Gizlilik kontrolleri | TODO |
| V1-17.5 | Bağımsız güvenlik denetimi | BLOCKED |

## V1-18 · Yedekleme ve felaket kurtarma

Tam ve katalog yedeği mevcut. Otomatik zamanlama ve şifreleme açık. İlgili kaynaklar `internal/backup, cmd/vod-maintenance`. Bağımlı olduğu bölümler 13, 15.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-18.1 | Yedekleme sistemi | IN_PROGRESS |
| V1-18.2 | Restore sistemi | IN_PROGRESS |
| V1-18.3 | Felaket senaryoları | TODO |

## V1-19 · Windows EXE, tray ve kolay kurulum

Taşınabilir paket mevcut. Temiz kurulum ve yükseltme açık. İlgili kaynaklar `packaging, cmd/vod-tray, desktop`. Bağımlı olduğu bölümler 3.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-19.1 | Kurulum sihirbazı | TODO |
| V1-19.2 | İlk açılış sihirbazı | TODO |
| V1-19.3 | Windows tray | TODO |
| V1-19.4 | Kurulum yaşam döngüsü testleri | TODO |

## V1-20 · Linux sunucu kurulumu

Paket ve systemd tanımı mevcut. Yerel Linux servis kabulü açık. İlgili kaynaklar `deploy, scripts/build-linux.sh`. Bağımlı olduğu bölümler 3.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-20 | Linux sunucu kurulumu | TODO |

## V1-21 · Güncelleme, rollback ve sürüm yönetimi

İmza doğrulayıcı mevcut. Kurulum ve rollback açık. İlgili kaynaklar `internal/update, packaging`. Bağımlı olduğu bölümler 18, 19, 20.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-21.1 | Güncelleme sistemi | TODO |
| V1-21.2 | İmzalama | TODO |

## V1-22 · Arayüz altyapısı ve başka IDE'ye tasarım devri

Svelte arayüzü ve Wails kabuğu mevcut. TAM TR/EN kabulü açık. İlgili kaynaklar `web/src, desktop, docs/openapi.json`. Bağımlı olduğu bölümler 4.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-22.1 | Tamamlanması gereken ekranlar | TODO |
| V1-22.2 | Ortak frontend altyapısı | TODO |
| V1-22.3 | Tasarım devri paketi | TODO |

## V1-23 · Loglama, izleme ve hata teşhisi

Sağlık API’si mevcut. Destek raporu ve uzun süreli telemetri açık. İlgili kaynaklar `internal/core, cmd/vod-core`. Bağımlı olduğu bölümler 4.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-23.1 | Yapılandırılmış loglar | TODO |
| V1-23.2 | Sistem sağlık paneli | TODO |
| V1-23.3 | Destek raporu | TODO |

## V1-24 · GitHub ve CI/CD altyapısı

CI tanımlı. İmzalı sürüm hattı ve lisans kararı açık. İlgili kaynaklar `.github/workflows, packaging`. Bağımlı olduğu bölümler 3, 17.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-24.1 | Otomatik kontroller | TODO |
| V1-24.2 | Release pipeline | TODO |

## V1-25 · Dokümantasyon ve kullanım kolaylığı

İki dilli temel kurulum var. Senaryo ve geliştirici rehberleri açık. İlgili kaynaklar `README.md, docs, deploy`. Bağımlı olduğu bölümler 3.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-25.1 | Normal kullanıcı rehberleri | TODO |
| V1-25.2 | Sunucu rehberleri | TODO |
| V1-25.3 | Geliştirici rehberleri | TODO |

## V1-26 · Eksiksiz test ve kalite güvence sistemi

Güncel yerel testler TEST-MATRIX.md içinde. Gerçek ortam kabulü açık. İlgili kaynaklar `internal, web/tests, scripts, docs`. Bağımlı olduğu bölümler 4–25.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-26.1 | Test matrisi | IN_PROGRESS |
| V1-26.2 | Uçtan uca kullanıcı senaryoları | TODO |
| V1-26.3 | Hata enjeksiyonları | IN_PROGRESS |
| V1-26.4 | Testlerin gerçeklik şartı | TODO |

AI/Shorts ve diğer sağlayıcılar DEFERRED. Sürüm dalı ancak kabul kanıtları ve yayın onayı bulunduğunda kesilir. Geçmiş paketler kendi sürüm kayıtlarıyla korunur.
