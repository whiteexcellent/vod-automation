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
