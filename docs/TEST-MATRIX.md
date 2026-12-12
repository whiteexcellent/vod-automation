# Test matrisi

2026-12-10/11 P1 scale adayı: [ayrıntılı komut, ölçüm, paket ve engel kaydı](VALIDATION-2026-12-10-P1-SCALE.md). 663 Go pass (280 üst düzey), 90 web, 23 browser, 12 paket/SBOM testi. Ayrı V3 620 s kaynak/30 s aralık ölçümü PASS. Windows paket/Core restart ve Linux çapraz paket PASS; native Linux, kurulum, race ve gerçek sağlayıcı kabulü açık.

2026-12-10 P1 multitrack adayı: [ayrıntılı test, ölçüm, paket hash ve komut kaydı](VALIDATION-2026-12-10-P1-MULTITRACK.md). 532 Go pass (215 üst düzey), 80 web, 21 browser, 6 paket testi. Yeni 120 s overlap ölçümü ayrı PASS. Windows ve Linux çapraz paket doğrulandı; native Linux/kurulum/race/gerçek sağlayıcı kapıları açık. Önceki kanıtlar ayrı kalır.

2026-12-10 P0/P1 ikinci aday: [ayrıntılı doğrulama ve komutlar](VALIDATION-2026-12-10-P0-P1.md). Önceki kanıtlar değiştirilmedi. Yeni etkilenen 11 Go paketi (585 pass), 64 web, 17 browser, 6 paket aracı kontrolü ve 120 s proxy kaynak ölçümü ayrı kayıt dizinindedir.

## 10 Aralık 2026 — P0 kurtarma ve sağlayıcı güvenliği

Windows x64, `develop/v1`, HEAD `057479e` üzerine commit edilmemiş çalışma ağacı. Eski 0.3.2 paketleri değiştirilmedi. Önceki bağlantı kesintisi sonrası kök test/vet ve altı paketleme testinin çıkış kodu 0 olarak yeniden alındı; aşağıdaki yeni koşu bundan ayrıdır.

| Kontrol | Tekrar üretme / sonuç |
| --- | --- |
| Kök Go regresyonu | `.tools/go/bin/go.exe test -json -count=1 -p 1 -timeout 120s ./...`: 19 test paketi, 253 üst düzey başarılı test, alt testlerle 648 başarılı olay, 0 hata. 8 atlama: 7 isteğe bağlı FFmpeg/performans testi ve dosya symlink yetkisi. Üç pakette test dosyası yok. |
| Go statik kontrol ve derleme | `go vet -p 1 ./...`, `go build -p 1 ./...`, `go build -p 1 -o .cache/v1-p0-recovery-20261210/core.exe ./cmd/vod-core`: çıkış 0. |
| İndirme ve yeniden açma | `go test -count=1 -p 1 ./internal/download ./internal/jobs ./internal/core`: `checkpoint_test.go`, `download_recovery_p0_test.go`, `download_reconcile_test.go`, lease/bağımlılık/migration testleri kök koşusunda geçti. Gerçek alt süreç kesintisi, sahte HTTP Range/ETag/manifest değişimi, segment hash, aynı iş, disk rezervi enjeksiyonu, retry süresi ve stale sahip reddi. Donanımda gerçek dolu disk veya güç kaybı değil. |
| Kick ve yerel iş akışı | `go test -count=1 -p 1 ./internal/kick ./internal/core ./internal/jobs`: belgelenmiş abonelik mock işlemleri, kalıcı pending/restart, revision/kimlik denetimi, imzalı olaylar, yerel asset doğrulama, Private yükleme payload'ı. Gerçek sağlayıcı çağrısı yok. |
| YouTube/OAuth | `go test -count=1 -p 1 ./internal/oauth ./internal/youtube ./internal/core ./internal/jobs`: token rotation/reauth, yanlış kanal ve yanlış checkpoint, kayıp son yanıt, pozitif read-only metadata/playlist uzlaştırması ve CAS testleri kök koşusunda geçti. Gerçek hesap/yükleme yok. |
| Masaüstü | `desktop` içinde `go test -tags production -count=1 -p 1 -timeout 120s ./...` ve `go vet -tags production -p 1 ./...`: çıkış 0. Kurulu Windows EXE kabulü değildir. |
| Web / paketleme | Pinned Node 24.19 ile `npm.cmd run check`: 0 hata/uyarı; `npm.cmd test`: 50/50; `npm.cmd run build`: çıkış 0; paketleme testleri 6/6. OpenAPI 44 yol, 24 şema olarak parse edildi. |
| Gerçek yerel tarayıcı + Core | `STUDIO_SMOKE_WORK` ve `STUDIO_SMOKE_CORE` ayrı aday dizinine yöneltilerek `node web/tests/browser-smoke.mjs`: 16/16 kontrol, çıkış 0. Yeni senaryo kayıtlı archive profilini açıkça uygulayıp mevcut sentetik videoyu yeniden indirmeden doğruladı; yükleme işi yok. Gerçek FFmpeg 60 FPS export, chat overlay ve iki klipli kompozisyon; Canvas kapak, Eco, TR/EN, sıfır browser runtime exception. Sağlayıcı çağrısı yok. |
| Race | Windows amd64, `CGO_ENABLED=0`, `CC=gcc`; PATH ve bilinen GCC/Clang/MinGW/MSYS2/LLVM dizinlerinde uyumlu C derleyicisi bulunmadı. `-race` koşulamadı; eşzamanlılık testleri race detector yerine geçmez. |

Kanıt dizini: `.cache/v1-p0-recovery-20261210/` (`root-test.jsonl`, `root-vet.txt`, `root-build.txt`, `core.exe`, `desktop-test.txt`, `desktop-vet.txt`, `web-check.txt`, `web-test.txt`, `web-build.txt`, `packaging-test.txt`, `browser-smoke.txt`, `race-environment.txt`). Başarılı mock sonuçları gerçek Kick/YouTube kabulünü kapatmaz. A01–A32 ayrı ayrı [kabul eşlemesinde](V1-ACCEPTANCE.md) açık tutulur. Normal başarılı indirme sidecar kanıtlarını güvenli temizleme, uzun VOD/disk kabulü ve sağlayıcı onayları sonraki kapılardır.

## Şema 5 / P0 yerel geliştirme turu (10 Aralık 2026)

Kaynak: `develop/v1`, HEAD `057479e` üzerindeki commit edilmemiş çalışma ağacı. Önceki 0.3.2 paketleri bu değişikliklerin kanıtı değildir.

| Kapsam | Yerel kanıt |
| --- | --- |
| Görev bağımlılıkları, migration ve tekil işlem | Jobs paket testi geçti; eşzamanlı 100 teslimat testi ilk SQLITE_BUSY sorununu yakaladı. Yazma kilidi önce alınarak düzeltildi. 5 tekrar, toplam 500 teslimat, her turda tek workflow ve tek indirme işi. |
| Retry ve deadline | Jobs P0 fixture'ları geçti; en çok 3 deneme, kalıcı provider-minimum gecikme, lease/cancel/effect kanıtı koruması. |
| Kanal kuyruğu | Jobs testleri geçti; 3 tekrar, toplam 15 odaklı başarı; ayrı kanal duraklatma, restart, kapsamlı sayfalama, çalışan lease'i koruma ve global tek runner. |
| Kick, medya ve yedek | Assets/backup/core/kick/chat paketleri ilk yerel koşuda geçti. Yeni kanal HTTP yolları ve şema 5 sansürlü restore odaklı testleri de geçti. |
| İndirme | Download paketi ve vet geçti; HLS exact-height ve tekrarlanan segment/redirect retleri, sınırlı retry ve doğrulayıcı ile transfer sürdürme fixture'ları. |
| Web | Svelte 0 hata/0 uyarı, 43/43 Node testi, Vite build başarılı. |
| YouTube / OAuth | Paket testleri ve vet geçti. Yanlış yetkili kanal için sıfır POST/PUT ve checkpoint; geçersiz, taşan veya fazla uzun Retry-After güvenli duruş; birden çok başlık ve sunucu saati fixture'ları. Yeni kanal preflight'ı ilk Core regresyonunda eski fixture ile uyuşmadı; fixture düzeltildikten sonra Core, backup, youtube ve oauth paketleri birlikte tekrar geçti. Race testi CGO=0 ve gcc yokluğu nedeniyle çalıştırılamadı. |

Kabul sınırı: gerçek Kick/YouTube hesapları, uzun VOD, süreçler arası kısmi indirme, tam disk dolumu, kurulu Windows ve yayın işlemleri bu turda doğrulanmış değildir. A01–A32 toplu kabulü açık kalır.

10 Aralık 2026, Windows x64. Bu kayıt yerel geliştirme içindir. İlk regresyon eaa0047 tabanına uygulanan kuyruk, Kick, YouTube ve katalog yedeği değişiklikleriyle çalıştırıldı.

| Kapsam | Çalıştırma | Gözlem |
| --- | --- | --- |
| Go kök modülü | `go test -json -count=1 -p 2 ./...` ve `go vet -p 2 ./...` | FFmpeg chat/composition etkin. 172 üst düzey test, alt testlerle birlikte 456 başarılı sonuç. İki isteğe bağlı performans testi ve Windows sembolik bağlantı alt testi bu koşuda atlandı. |
| SQLite görev sahipliği | `TestLeaseExpiryWhileWaitingForDatabase` | Veritabanı beklemesi sırasında süresi dolan sahip işin sonucunu yazamıyor. |
| YouTube | `TestAmbiguousFinalResponseResumesExistingSession` | Eksik son yanıt sonrası kalıcı oturumu sorgulama. Gerçek hesap kabulü A17–A20'da açık. |
| Kurtarma | `go test -count=1 ./internal/backup ./cmd/vod-maintenance` ve ilgili vet | Tam ve katalog yedekleri, çevrimdışı kaynak, harici medyadan restore ve aynı boyutta değişmiş dosyada atomik ret geçti. |
| Masaüstü | `go test -tags production -count=1 ./...`, `go vet -tags production ./...` (desktop) | Geçti. |
| Web ve paket araçları | Svelte check, Node testleri, Vite build | 0 hata, 0 uyarı, 41 web ve 6 paket aracı testi başarılı. |
| Tarayıcı | `node web/tests/browser-smoke.mjs` | Gerçek Core, üretilmiş medya ve üretim web dosyalarıyla 14 kontrol geçti. |
| Hibrit | `go run ./scripts/Remote-Hybrid-Smoke.go` | Yerel, ayrı koordinatör ve ajan süreçleriyle geçti. |
| Kalite | `scripts/Media-Quality-Smoke.ps1` | CFR, VFR, ses ve kesme deneyi geçti. Kaynak SHA-256 korundu. 84 video ve 95 ses paketinin remux hash'leri aynı. |

İlk Go koşusunun JSONL kanıtı `.cache/v1-check-7004a2cda405457a98cc32f049f26b71/go-test.jsonl` altında. Önceki paketler için tarihsel kanıt [0.3.1 kaydında](VALIDATION-0.3.1.md). Gerçek sağlayıcılar, iki makine, kurulu Windows, Linux servisi, güncelleme ve uzun süreli denemeler [kabul panosunda](V1-ACCEPTANCE.md) açık.

0.3.2 paket ve süreç testlerinin hash ve commit kayıtları [aday raporunda](VALIDATION-0.3.2.md) bulunur.

Son aday commit'i `f014f46` üzerinde kök Go paketi, iki FFmpeg ve iki performans seçeneği etkinleştirilerek `-count=1 -p 1` ile tekrar çalıştırıldı. 174 üst düzey test, alt testlerle 458 başarılı sonuç ve sıfır hata kaydedildi. Windows bu kullanıcıya dosya sembolik bağlantısı oluşturma yetkisi vermediği için `TestUnsafeInputPaths/file-symlink` atlandı. Kök ve desktop vet, desktop production testleri, 14 tarayıcı kontrolü ve 6 paket aracı testi geçti. Paket derlemesinde 41 web testi tekrar geçti. Kanıt dosyaları aynı kayıt dizinindeki `final-go-test.jsonl` ve `final-browser.txt`.

## Kalıcı kuyruk planlaması ve şema 4

10 Aralık 2026, Windows x64, `develop/v1` üzerinde 0.3.2 paketinden sonraki kaynaklar. Denemeler ayrı veri dizinlerinde çalıştırıldı.

| Deney | Sonuç |
| --- | --- |
| Görev seçimi ve yeniden başlatma | Gelecekteki yüksek öncelikli görev bekledi. Hazır görevler öncelik sırasıyla alındı. Yeniden açılan kuyruk zaman ve önceliği korudu. Eski planla ve iş başladıktan sonra yapılan düzenleme reddedildi. |
| Şema yükseltmesi | Şema 1, 2 ve 3 için işlemden önce alınan kopya, WAL içindeki kaydı ve eski sürüm numarasını korudu. İndeks oluşturma adımında tetiklenen hata iki yeni sütunu da geri aldı. Sorun giderilince aynı görev yükseltildi. |
| Eski ZIP ve medya | Şema 2 ve 3 ZIP testleri geçti. Ayrıca paketlenmiş 0.3.2 Core ve bakım aracıyla oluşturulan gerçek ZIP, yeni araçla doğrulanıp geri yüklendi. Medya SHA-256 değeri eşleşti, kuyruk duraklatıldı ve eski görev incelemeye alındı. Ayrı yerinde yükseltmede aynı iş kimliği ve milisaniyeli tarih süreç yeniden başlatıldıktan sonra korundu. |
| Arayüz | 43 web testi, 15 tarayıcı kontrolü ve 6 paket aracı testi geçti. Svelte kontrolünde 0 hata ve 0 uyarı çıktı. Tarayıcıda ileri tarihli dışa aktarım oluşturuldu, aynı işin planı değiştirildi ve gerçek FFmpeg çıktısı 60 FPS olarak doğrulandı. |
| Go | Dört isteğe bağlı FFmpeg/performans seçeneği açıkken 180 üst düzey test dahil 469 sonuç başarılı. Windows dosya sembolik bağlantısı yetkisi nedeniyle bir alt test atlandı. |

Görev alma ölçümünde `go test ./internal/jobs -run '^$' -bench '^BenchmarkScheduledDispatch$' -benchtime=25x -count=1` kullanıldı. Her ölçümde ileri tarihli yüksek öncelikli birikim arasından bir hazır görev alındı. Milisaniye değerleri 25 işlemin ortalamasıdır.

| Kuyruktaki ileri tarihli görev | Önce (ms) | Sonra (ms) |
| ---: | ---: | ---: |
| 1.000 | 1,79 | 1,69 |
| 10.000 | 3,83 | 1,70 |
| 100.000 | 55,27 | 2,67 |

SQLite sorgu planında `jobs_dispatch` hem öncelik hem zaman aralığı üzerinden aranır. `TestDispatchIndexBoundsIncludeEligibilityTime` bu iki koşulu ve ek sıralama gerekmemesini kontrol eder. Yerel kayıtlar `.cache/p0-schedule-3f6955f4ad6e4c7a9df8ec63ef7f8f0b/` altındaki `go-test.jsonl`, `browser.txt` ve `legacy.txt` dosyalarındadır.
# 2026-12-11 P1 full aday kaydı

Tam V3 render, gerçek crash/resume, final proof, frozen chat, bitişik proxy ve opt-in TLS aktarım için [güncel komutlar ve ölçümler](VALIDATION-2026-12-11-P1-FULL.md). Birleşik etkilenen Go kapsamı 513 pass (244 üst düzey, 4 skip), 103 web, 24 ana browser PASS, ayrı proxy browser ve 12 paket testi. Önceki aşağıdaki kayıtlar tarihsel kanıttır; canlı sağlayıcı, native/kurulum ve 2/4/8/12 saat kabulü açık.
