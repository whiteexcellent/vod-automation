# Güvenlik modeli

| Sınır | Uygulanan kontrol | İnceleme kaynağı |
| --- | --- | --- |
| Yerel yönetim | Dış katman AdminGate; açık auth-required başlangıcı, OS-doğrulanmış verifier-store/DataID bağlaması, oturum/CSRF/Host/Origin; yalnız açık PC legacy seçeneği kimlik doğrulamasızdır | `internal/adminauth`, `internal/core/admin_auth.go`, `internal/core/admin_startup.go`, `cmd/vod-core/main.go` |
| Sağlayıcı işlemleri | Kanal kimliği kontrolü, korumalı OAuth verileri ve yükleme oturumu | `internal/oauth`, `internal/youtube` |
| Kick teslimatı | İmza, zaman damgası ve teslimat kimliği doğrulaması | `internal/kick`, `internal/core/kickchat.go` |
| Uzak ajan | TLS, cihaz kapsamı, süreli görev sahipliği | `internal/remote` |
| Yerel arşiv | İzinli dosya adları, bağlantı kontrolleri, boyut ve SHA-256 doğrulaması, yeni hedefe yayınlama | `internal/backup` |
| Dağıtım | Paket içerik listesi, hash ve çevrimdışı imzalı manifest doğrulaması | `packaging`, `internal/update` |

Arşivler kullanıcıya ait chat, proje metni ve medya içerebilir. Dışarı gönderilecek hata raporlarında kimlik bilgileri, oturum adresleri ve yerel dosya yolları ayıklanmalıdır. Bağımsız incelemenin kapsamı ve bulguların kapanış kaydı A30 kabulü için gereklidir.
