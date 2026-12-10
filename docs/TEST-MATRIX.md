# Test matrisi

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
