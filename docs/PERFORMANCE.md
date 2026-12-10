# Kaynak ölçümleri

Eco, Balanced ve Performance profilleri için kısa Windows deneyinin girdi türü, süreleri, süreç belleği ve SSIM değerleri [0.3.1 doğrulama kaydında](VALIDATION-0.3.1.md) bulunur. Yeni adayın ölçümleri için Windows'ta FFmpeg ve FFprobe ile `scripts/Media-Quality-Smoke.ps1` çalıştırılır. Deney sentetik medyayı kullanır ve çıktı boyutunu sınırlar.

V1 kabulü için boşta çalışma, düşük donanımda proxy, 60 FPS ve VFR kaynak, 2/6 saatlik iş ve uzun bekleme ayrıca ölçülür. Kayıt her deney için kaynak çözünürlüğü/süresi, profil, donanım, duvar saati, işlemci zamanı, tepe RAM, geçici disk alanı ve kaynak/çıktı doğrulamasını içermelidir. [V1 performans kapsamı](V1-SCOPE.md)
