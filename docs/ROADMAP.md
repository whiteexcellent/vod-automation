# V1 geliştirme panosu

**12 Aralık 2026** · [Güncel çalışma kaydı ve test kanıtları](V1-2026-12-12.md) · 93 işin sıralı dökümü için `node scripts/check-v1.mjs --all` çalıştırın. Önceki tarihli durum sayıları o günkü adaylara aittir.


11 Aralık 2026 devam oturumu: [güncel izole aday ve gerçek test kanıtı](VALIDATION-2026-12-11-CONTINUATION-3.md) · [önceki alt teslimatlar](VALIDATION-2026-12-11-CONTINUATION-2.md) · [uzlaştırma](VALIDATION-2026-12-11-CONTINUATION.md). Tek küçük native AMF ve direct/HLS 60 FPS A/V, yeni izole kapak tarayıcı 12/12 desteklenen kontrol, mock sağlayıcı zinciri, kaynak revizyonu ve güvenli bütçe geri yükleme alt kanıtları mevcut. Önceki kapak FAIL tarihsel olarak korunur; 5M, 2h/4h ve remote iki-process tek çalıştırımlı kanıtlar tekrarlanmadı. Yeni 648 dosyalık ara adayın geniş Go regresyonu exit1: 23 paket PASS, 2 FAIL (Core paket timeout ve üç medya vakası), 4 test dosyasız paket. Yeni API/media kontratı 15/15 PASS, 76 işlem. Sonraki hareketli kaynak kopyası değişen belge nedeniyle reddedildi; yeni uygulama paketleri henüz birleşik QA değildir. 93 görev: 79 IN_PROGRESS, 8 IMPLEMENTED (sınırlı alt kapsam), 6 BLOCKED; 32/32 kabul kapısı açık, VERIFIED yok, release HOLD. Durumlar yürütme defterindeki M/P/I/B sınıflarıyla eşlenir; tam ürün yüzdesi değildir.

10 Aralık 2026 P1 multitrack adayı: V2 overlap, keyframe (x/y/rotation/opacity/gain), fade, track/clip drag, render preview, proxy reuse/kota, chat zaman eşleme/filtre, kapak katmanları, HLS profili ve restore yerel alt kapsamları ilerledi. [Kanıt](VALIDATION-2026-12-10-P1-MULTITRACK.md) · [Model](MULTITRACK.md). Animated scale/split, çok saatlik timeline/proxy, gerçek GC ve grafik emote, native Linux/hibrit ve sağlayıcı kabulü açık. Alt testler üst ürün bölümünün tamamını VERIFIED yapmaz.

10 Aralık 2026 P0/P1 ikinci aday: [kanıt raporu](VALIDATION-2026-12-10-P0-P1.md) ve [A01–A32 güncel eşleme](V1-ACCEPTANCE.md). Yerel güvenilirlik alt işleri, signed lifecycle/transfer dedup/thumbnail kurtarma ve ilk bounded proxy/proje kurtarma uygulandı; gerçek sağlayıcı/ortam kabulü ile tam overlap/keyframe/geçiş kapsamı açık. Bu alt özelliklerin test başarısı üst bölümün tamamını VERIFIED yapmaz.

`develop/v1` dalı `eaa0047` kaynak kaydından ilerler. Kod ve testler birlikte commit edilir. Planın bölüm numaraları kalıcı iş kimliklerinin temelidir. Ayrıntılı şartlar [V1 kapsamı](V1-SCOPE.md) içinde, sürüm kararı [32 kabul kriterinde](V1-ACCEPTANCE.md) izlenir.

`TODO` açık iş, `IN_PROGRESS` devam eden iş, `IMPLEMENTED` kodu bulunan iş, `VERIFIED` kapsamı kanıtlanan iş, `BLOCKED` dış bağımlılık bekleyen iş, `DEFERRED` V1 sonrasına ayrılan iştir. Bir bölümün mevcut alt özellikleri, bölümün tümünü doğrulamak için yeterli değildir.

## V1-3 · Mevcut geliştirmelerin korunması ve projenin düzenlenmesi

Yerel 0.3.1 kaynakları eaa0047 ile korundu. İlgili kaynaklar `repo, docs`. Bağımlı olduğu bölümler —.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-3.1 | Kaynak kod yönetimi | IMPLEMENTED |
| V1-3.2 | Merkezi görev takip sistemi | VERIFIED |

## V1-4 · Görev motoru ve otomasyon altyapısının tamamlanması

Kuyrukta düşük, normal ve yüksek öncelik ile en erken başlangıç zamanı kalıcıdır. Şema 5 ile değişmez ön koşullar, kanal kapsamı ve kalıcı duraklatma, dış etki üretmediği kanıtlanan hatalarda sınırlı retry ve görev türüne göre işbirlikçi zaman aşımı vardır. Tek global aktif görev korunur. Görev başına kullanıcı zaman aşımı ayarı, zorla kesilemeyen özel yürütücüler ve uzun süreli uçtan uca kabul açık. [Test matrisi](TEST-MATRIX.md). İlgili kaynaklar `internal/jobs, internal/core`. Bağımlı olduğu bölümler 3, 15.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-4.1 | Görev türleri | IN_PROGRESS |
| V1-4.2 | Kalıcı görev yaşam döngüsü | IN_PROGRESS |
| V1-4.3 | Çifte işlem yapılmasının önlenmesi | IN_PROGRESS |

## V1-5 · Kick entegrasyonunun tamamlanması

Canlı kanal ve imzalı webhook adaptörleri mevcut. İlk doğrulama sonrası tam broadcaster ID ile takip, arşiv kimliğini koruyan isim değişikliği, kanal takip/sohbet anahtarları ve eksik durum yanıtında mevcut yayını koruma yerel fixture ile doğrulandı. Açık onaylı managed abonelik yaşam döngüsü, kalıcı pending ve salt okunur uzlaştırma geliştirildi; gerçek sağlayıcı kabulü açık. Resmî sözleşme KICK-API.md içinde. İlgili kaynaklar `internal/kick, internal/chat`. Bağımlı olduğu bölümler 4.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-5.1 | Güncel API durumunun doğrulanması | IN_PROGRESS |
| V1-5.2 | Çoklu Kick kanal yönetimi | IN_PROGRESS |
| V1-5.3 | Canlı yayın başlangıç ve bitiş sistemi | IMPLEMENTED |
| V1-5.4 | Webhook yönetimi | IN_PROGRESS |
| V1-5.5 | Otomatik VOD keşfi | BLOCKED |

## V1-6 · İndirme motorunun eksiksiz hale getirilmesi

Yetkili HTTPS ve sınırlı HLS desteği mevcut. HLS ilan edilen kaliteyi seçme, eksik seçimi reddetme, yinelenen segment ve güvenli geçici hata retry kontrolleri eklendi. Kalıcı direct/HLS checkpoint, kaynak ve segment kanıtı, süreç kesintisinde aynı işin güvenli devamı, yayın makbuzu ve yazma başına disk rezervi kontrolü geliştirildi. Gerçek uzun VOD/disk dolumu ve güç kesintisi kabulü açık. Medya envanteri salt okunur. İlgili kaynaklar `internal/download, internal/assets`. Bağımlı olduğu bölümler 4, 13.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-6.1 | Kalite seçimi | IN_PROGRESS |
| V1-6.2 | Doğrudan medya indirme | IMPLEMENTED |
| V1-6.3 | HLS indirme | IN_PROGRESS |
| V1-6.4 | İnternet yönetimi | IN_PROGRESS |
| V1-6.5 | Disk alanı yönetimi | IN_PROGRESS |

## V1-7 · Medya motoru ve görüntü kalitesi

Sentetik kısa medya doğrulaması var. İlgili kaynaklar `internal/media, internal/composition`. Bağımlı olduğu bölümler 6.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-7.1 | Akıllı medya işleme | IN_PROGRESS |
| V1-7.2 | Kalite koruma sistemi | IN_PROGRESS |
| V1-7.3 | Medya kalite raporu | IMPLEMENTED |
| V1-7.4 | Medya regresyon testleri | IN_PROGRESS |

## V1-8 · Gelişmiş video editörü

Ardışık klipler ve bindirmeler var. Çok katman ve keyframe kabulü açık. İlgili kaynaklar `web/src, internal/composition`. Bağımlı olduğu bölümler 7.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-8.1 | Çok katmanlı timeline sistemi | IN_PROGRESS |
| V1-8.2 | Geçiş efektleri | IN_PROGRESS |
| V1-8.3 | Animasyon ve keyframe | IN_PROGRESS |
| V1-8.4 | Ses editörü | IN_PROGRESS |
| V1-8.5 | Proxy sistemi | IN_PROGRESS |
| V1-8.6 | Proje kaydetme ve düzenleme geçmişi | IN_PROGRESS |

## V1-9 · Chat arşivi ve sohbet editörü

İmzalı teslimat, JSONL ve temel bindirme var. İlgili kaynaklar `internal/chat, internal/chatrender`. Bağımlı olduğu bölümler 5, 7.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-9.1 | Chat toplama | IN_PROGRESS |
| V1-9.2 | Chat import/export | IMPLEMENTED |
| V1-9.3 | Chat senkronizasyon motoru | IN_PROGRESS |
| V1-9.4 | Chat görünüm editörü | IN_PROGRESS |
| V1-9.5 | Emote ve rozet sistemi | IN_PROGRESS |

## V1-10 · Kapak editörünün tamamlanması

Kapak ve şablon editörü mevcut. İlgili kaynaklar `web/src/CoverPanel.svelte`. Bağımlı olduğu bölümler 7.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-10.1 | Kapak kaynakları | IN_PROGRESS |
| V1-10.2 | Katman tabanlı tasarım | IN_PROGRESS |
| V1-10.3 | Kapak şablonları | IN_PROGRESS |
| V1-10.4 | Nihai kapak çıktısı | IMPLEMENTED |

## V1-11 · YouTube entegrasyonu ve kanal yönetimi

Oturum uzlaştırması, tam kanal kimliği ve belirli erişim belirteciyle yetki kontrolü, izin iptalinin kalıcı kilidi, metadata/playlist pozitif salt okunur uzlaştırması geliştirildi. Varsayılan Private; manuel Unlisted tercih, Public ayrı onay gerektirir. Gerçek kanal ve yükleme kabulü açık. İlgili kaynaklar `internal/youtube, internal/oauth`. Bağımlı olduğu bölümler 4.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-11.1 | Çoklu hesap sistemi | IN_PROGRESS |
| V1-11.2 | Kolay OAuth sihirbazı | IN_PROGRESS |
| V1-11.3 | Video yükleme sistemi | IN_PROGRESS |
| V1-11.4 | Gizlilik politikasının kesinleştirilmesi | IMPLEMENTED |
| V1-11.5 | Video ve playlist yönetimi | IN_PROGRESS |
| V1-11.6 | Gerçek testler | BLOCKED |

## V1-12 · Tam otomatik VOD iş akışları

Açıkça bildirilen kaynaktan başlayabilen iş akışı mevcut. İlgili kaynaklar `internal/core/workflows.go`. Bağımlı olduğu bölümler 4, 5, 6, 11.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-12.1 | Kanal bazlı otomasyon profili | IN_PROGRESS |
| V1-12.2 | Çalışma modları | IN_PROGRESS |
| V1-12.3 | Otomasyon güvenlik mekanizmaları | IN_PROGRESS |

## V1-13 · Depolama, medya kütüphanesi ve otomatik temizlik

Bütünlük kontrolü mevcut. Disk envanteri ve saklama politikaları açık. İlgili kaynaklar `internal/assets, internal/jobs`. Bağımlı olduğu bölümler 3.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-13.1 | Dosya sınıflandırması | IN_PROGRESS |
| V1-13.2 | Depolama yönetimi özellikleri | IN_PROGRESS |
| V1-13.3 | Temizlik sistemi | IN_PROGRESS |

## V1-14 · Düşük RAM, CPU ve GPU kullanımı

Profil ve kısa medya ölçümleri var. Uzun VOD testi açık. İlgili kaynaklar `internal/resource, internal/media`. Bağımlı olduğu bölümler 4, 7.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-14.1 | Core optimizasyonu | IN_PROGRESS |
| V1-14.2 | FFmpeg işlem yönetimi | IN_PROGRESS |
| V1-14.3 | Kaynak profilleri | IN_PROGRESS |
| V1-14.4 | GPU hızlandırma | IN_PROGRESS |
| V1-14.5 | Performans hedefleri | IN_PROGRESS |
| V1-14.6 | Uzun süreli benchmark | IN_PROGRESS |

## V1-15 · Veritabanı altyapısı ve veri bütünlüğü

Mevcut şemalar ve yedek uyumluluğu var. Büyük ölçek testleri açık. İlgili kaynaklar `internal/jobs, internal/chat, internal/backup`. Bağımlı olduğu bölümler 3.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-15.1 | Şema yönetimi | IN_PROGRESS |
| V1-15.2 | Performans ve bakım | IN_PROGRESS |
| V1-15.3 | Veri tipleri | IN_PROGRESS |
| V1-15.4 | Ölçek testleri | IN_PROGRESS |

## V1-16 · PC, sunucu ve hibrit çalışma modeli

İki süreçli koordinasyon testi var. Gerçek cihazlar arası medya aktarımı açık. İlgili kaynaklar `internal/remote, cmd/vod-core`. Bağımlı olduğu bölümler 4, 6, 13.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-16.1 | PC modu | IN_PROGRESS |
| V1-16.2 | Sunucu modu | IN_PROGRESS |
| V1-16.3 | Hibrit mod | IN_PROGRESS |
| V1-16.4 | Ajan özellikleri | IN_PROGRESS |
| V1-16.5 | Makineler arası medya transferi | IN_PROGRESS |
| V1-16.6 | Uzak görev yürütme | IN_PROGRESS |
| V1-16.7 | Gerçek ortam testleri | BLOCKED |

## V1-17 · Güvenlik ve gizlilik

Yerel korumalar mevcut. Bağımsız inceleme açık. İlgili kaynaklar `internal/securestore, internal/core`. Bağımlı olduğu bölümler 3.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-17.1 | Kimlik bilgilerinin korunması | IN_PROGRESS |
| V1-17.2 | API güvenliği | IN_PROGRESS |
| V1-17.3 | Dosya ve ağ güvenliği | IN_PROGRESS |
| V1-17.4 | Gizlilik kontrolleri | IN_PROGRESS |
| V1-17.5 | Bağımsız güvenlik denetimi | BLOCKED |

## V1-18 · Yedekleme ve felaket kurtarma

Tam ve katalog yedeği mevcut. Otomatik zamanlama ve şifreleme açık. İlgili kaynaklar `internal/backup, cmd/vod-maintenance`. Bağımlı olduğu bölümler 13, 15.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-18.1 | Yedekleme sistemi | IN_PROGRESS |
| V1-18.2 | Restore sistemi | IN_PROGRESS |
| V1-18.3 | Felaket senaryoları | IN_PROGRESS |

## V1-19 · Windows EXE, tray ve kolay kurulum

Taşınabilir paket mevcut. Temiz kurulum ve yükseltme açık. İlgili kaynaklar `packaging, cmd/vod-tray, desktop`. Bağımlı olduğu bölümler 3.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-19.1 | Kurulum sihirbazı | IN_PROGRESS |
| V1-19.2 | İlk açılış sihirbazı | IN_PROGRESS |
| V1-19.3 | Windows tray | IN_PROGRESS |
| V1-19.4 | Kurulum yaşam döngüsü testleri | BLOCKED |

## V1-20 · Linux sunucu kurulumu

Paket ve systemd tanımı mevcut. Yerel Linux servis kabulü açık. İlgili kaynaklar `deploy, scripts/build-linux.sh`. Bağımlı olduğu bölümler 3.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-20 | Linux sunucu kurulumu | IN_PROGRESS |

## V1-21 · Güncelleme, rollback ve sürüm yönetimi

İmza doğrulayıcı mevcut. Kurulum ve rollback açık. İlgili kaynaklar `internal/update, packaging`. Bağımlı olduğu bölümler 18, 19, 20.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-21.1 | Güncelleme sistemi | IN_PROGRESS |
| V1-21.2 | İmzalama | BLOCKED |

## V1-22 · Arayüz altyapısı ve başka IDE'ye tasarım devri

Svelte arayüzü ve Wails kabuğu mevcut. TAM TR/EN kabulü açık. İlgili kaynaklar `web/src, desktop, docs/openapi.json`. Bağımlı olduğu bölümler 4.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-22.1 | Tamamlanması gereken ekranlar | IN_PROGRESS |
| V1-22.2 | Ortak frontend altyapısı | IN_PROGRESS |
| V1-22.3 | Tasarım devri paketi | IN_PROGRESS |

## V1-23 · Loglama, izleme ve hata teşhisi

Sağlık API’si mevcut. Destek raporu ve uzun süreli telemetri açık. İlgili kaynaklar `internal/core, cmd/vod-core`. Bağımlı olduğu bölümler 4.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-23.1 | Yapılandırılmış loglar | IN_PROGRESS |
| V1-23.2 | Sistem sağlık paneli | IN_PROGRESS |
| V1-23.3 | Destek raporu | IN_PROGRESS |

## V1-24 · GitHub ve CI/CD altyapısı

CI tanımlı. İmzalı sürüm hattı ve lisans kararı açık. İlgili kaynaklar `.github/workflows, packaging`. Bağımlı olduğu bölümler 3, 17.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-24.1 | Otomatik kontroller | IN_PROGRESS |
| V1-24.2 | Release pipeline | IN_PROGRESS |

## V1-25 · Dokümantasyon ve kullanım kolaylığı

İki dilli temel kurulum var. Senaryo ve geliştirici rehberleri açık. İlgili kaynaklar `README.md, docs, deploy`. Bağımlı olduğu bölümler 3.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-25.1 | Normal kullanıcı rehberleri | IN_PROGRESS |
| V1-25.2 | Sunucu rehberleri | IN_PROGRESS |
| V1-25.3 | Geliştirici rehberleri | IN_PROGRESS |

## V1-26 · Eksiksiz test ve kalite güvence sistemi

Güncel yerel testler TEST-MATRIX.md içinde. Gerçek ortam kabulü açık. İlgili kaynaklar `internal, web/tests, scripts, docs`. Bağımlı olduğu bölümler 4–25.

| İş | Kapsam | Durum |
| --- | --- | --- |
| V1-26.1 | Test matrisi | IN_PROGRESS |
| V1-26.2 | Uçtan uca kullanıcı senaryoları | IN_PROGRESS |
| V1-26.3 | Hata enjeksiyonları | IN_PROGRESS |
| V1-26.4 | Testlerin gerçeklik şartı | IMPLEMENTED |

AI/Shorts ve diğer sağlayıcılar DEFERRED. Sürüm dalı ancak kabul kanıtları ve yayın onayı bulunduğunda kesilir. Geçmiş paketler kendi sürüm kayıtlarıyla korunur.
