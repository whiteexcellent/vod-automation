# Sürüm adayı kontrolü

1. Adayın commit kimliğini, dalını, temiz kaynak durumunu ve sürümünü kaydet. Önceki paket dizinlerini koru.
2. Go ve masaüstü testleri ile vet, web kontrolü, birim testleri, üretim derlemesi, FFmpeg, tarayıcı ve hibrit testlerini çalıştır. Komut ve sonuçları TEST-MATRIX.md ile ilişkilendir.
3. Paketleri temiz araç zincirinde üret. Windows ve Linux arşivlerini açıp manifest, izinler ve SHA-256 doğrulaması yap.
4. Temiz Windows kurulum/yükseltme/kaldırma ve native Linux servis testlerini çalıştır. İki makine, kesinti, uzun VOD ve yedekten geri dönüş senaryolarını kaydet.
5. Gerçek sağlayıcı denemelerinde yetkili test hesabını, beklenen kanalı, görünürlüğü ve tekrar güvenliğini doğrula.
6. Kaynak ve dağıtım lisanslarını, bağımlılık bildirimlerini, SBOM'u, gizli bilgi taramasını ve bağımsız güvenlik incelemesini kapat.
7. 32 kabul kaydı kapanınca imzalı paket ve güncelleme manifestini aynı commit'e bağla. GitHub yayını için sahibinin onayını kaydet.

Mevcut dağıtım kararı **HOLD**. [Kabul panosu](V1-ACCEPTANCE.md)
