# Bilinen sınırlamalar

| Alan | Kullanılabilen yol | Açık kabul işi |
| --- | --- | --- |
| Kick | Yetkili kanal sorgusu, ileriye dönük imzalı chat teslimatı, açıkça verilmiş medya ve JSONL içe aktarma | İzinli tamamlanmış VOD keşfi ve geçmiş chat kaynağı. [API kaydı](KICK-API.md) |
| YouTube | OAuth ve kalıcı oturumdan devam, varsayılan gizli yükleme | Yetkilendirilmiş gerçek kanalda gizlilik ve video kimliği doğrulaması |
| Medya | FFmpeg ile kısa CFR/VFR örnekleri ve temel kompozisyon | Uzun VOD, örtüşen katmanlar, hareket ve proxy senaryoları |
| Hibrit | TLS üzerinden görev ve sonuç bilgisi | İki makine arasında kesilip devam eden gerçek medya aktarımı |
| Kurtarma | Tam veya katalog yedeği, yeni dizine duraklatılmış geri yükleme | Şifreli ve zamanlanmış yedek, sürüm yükseltmesi sonrası kurtarma |
| Dağıtım | Yerel geliştirme paketleri | Temiz Windows yükseltmesi, native Linux servisi, lisans seçimi, imza ve yayın onayı |

Her satırın ayrıntılı uygulama sınırları [yetenek matrisinde](CAPABILITIES.md) yer alır.
