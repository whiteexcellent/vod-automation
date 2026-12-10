# Geliştirme devri

Son yerel aday **0.3.2-dev**. Paketlerin kaynak commit'i `f014f46`. [İmzalanmamış paketlerin doğrulama kaydı](VALIDATION-0.3.2.md)

Yerel geliştirme dalı `develop/v1`. Yeni Go/Svelte/Wails tabanının ilk commit'i `eaa0047`, önceki uygulamanın son commit'i `96d97ee`. Korunan 0.3.0 ve 0.3.1 paketleri yerel `dist/` altında. Yeni aday için ayrı bir sürüm kullanın.

İş seçmek için [yol haritasını](ROADMAP.md), ürün kabulü için [32 kriteri](V1-ACCEPTANCE.md), çalıştırılan testler için [matrisi](TEST-MATRIX.md) kullanın. Sonraki P0 işi kuyrukta kalıcı öncelik ve zamanlama ile güvenli şema yükseltmesidir. Şema değişikliği `internal/backup` içindeki eski/yeni sürüm doğrulayıcılarını ve geri yükleme testlerini de kapsamalıdır.

Ağ ve sağlayıcı denemelerinde sentetik medya ve izole veri dizini kullanın. Yerel müşteri dosyaları ile eski hesap bilgileri geliştirme kapsamının dışında tutulur. Kullanıcı onayı gerektiren gerçek sağlayıcı, kurulum ve yayın adımları [sürüm listesinde](RELEASE-CHECKLIST.md) izlenir.

**English.** Continue on the local development branch. Use the roadmap IDs to coordinate changes and record tests against the exact candidate commit. The original package reports apply to their own builds. Use a fresh data directory for a restore or smoke test. [Setup](SETUP.md)
