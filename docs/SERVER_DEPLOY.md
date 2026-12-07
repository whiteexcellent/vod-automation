# Sunucu Dağıtım Rehberi

Bu rehber VOD Automation Studio sunucusunu Linux ortamında Docker Compose veya `systemd` ile güvenli biçimde çalıştırmak, önüne HTTPS reverse proxy koymak ve Windows Masaüstü Uygulamasından uzaktan bağlanmak için hazırlanmıştır.

## 1. Docker / Docker Compose ile Kurulum

1. Kalıcı veri ve salt-okunur yapılandırma dizinlerini oluşturun:

```bash
mkdir -p data config
cp config.server.example.json config/config.json
```

2. `config/config.json` içinde kanal (`channel_slug`, `kick_channel_url`), hedef YouTube bilgileri ve reverse proxy kullanacaksanız `public_origin` (örneğin `"https://vod.ornek.com"`) alanlarını doldurun. Gizli anahtarları (`admin_token`, `agent_token`) dosyada bırakmak yerine ortam değişkeni (`VOD_ADMIN_TOKEN`, `VOD_AGENT_TOKEN`) ile de verebilirsiniz; `admin_token` boş bırakılırsa sunucu ilk açılışta `data/admin-token.txt` dosyasına üretir.
3. Konteyneri başlatın (`docker-compose.yml` portu yalnızca `127.0.0.1:8787:8787` loopback adresine bağlar, root olmayan `vod` kullanıcısı ve `no-new-privileges:true` kullanır):

```bash
docker compose up -d --build
```

İsteğe bağlı yerel Whisper (`faster-whisper`) desteği eklemek için:

```bash
INSTALL_AI=1 docker compose up -d --build
```

Sağlık kontrolü için `http://127.0.0.1:8787/health` adresinden `{"ok": true}` yanıtını doğrulayın. `/app/config` salt-okunur (`:ro`) bağlandığı için `youtube_token` yolu `config.server.example.json` içinde `/app/data/token.json` olarak ayarlanmıştır.

## 2. Linux `systemd` ile Doğrudan Kurulum

Konteyner kullanmadan kurulum için `deploy/vod-automation.service` şablonunu kullanın:

1. Projeyi `/opt/vod-automation` altına alın, `.venv` oluşturup `pip install -r requirements.txt` çalıştırın; sistemde `ffmpeg` ve `ffprobe` kurulu olmalıdır.
2. Root olmayan `vod` kullanıcısı açın ve `config.json` içinde `bind: "127.0.0.1"`, `data_dir: "/opt/vod-automation/data"` ayarlayın.
3. Servisi etkinleştirin:

```bash
sudo useradd --system --home-dir /opt/vod-automation --shell /usr/sbin/nologin vod
sudo chown -R vod:vod /opt/vod-automation/data
sudo cp deploy/vod-automation.service /etc/systemd/system/vod-automation.service
sudo systemctl daemon-reload
sudo systemctl enable --now vod-automation
```

Birim dosyası `NoNewPrivileges=true`, `PrivateTmp=true`, `ProtectSystem=strict` ve yalnızca `/opt/vod-automation/data` için `ReadWritePaths` sınırlarını uygular.

## 3. HTTPS Reverse Proxy (Caddy veya Nginx)

Sunucu portu yalnızca `127.0.0.1:8787` üzerinde dinler; dış dünyaya doğrudan açmayın. Mutasyon isteklerinin reddedilmemesi için `config.json` içinde `public_origin` değerini tam origin olarak (`https://vod.ornek.com`) ayarlayın.

**Caddy örneği (`/etc/caddy/Caddyfile`):**

```caddy
vod.ornek.com {
    reverse_proxy 127.0.0.1:8787
}
```

**Nginx örneği:**

```nginx
server {
    listen 443 ssl http2;
    server_name vod.ornek.com;

    client_max_body_size 32m;

    location / {
        proxy_pass http://127.0.0.1:8787;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto https;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    }
}
```

## 4. Windows Masaüstü Uygulaması ile Uzak Bağlantı

1. Uzak sunucudaki `data/admin-token.txt` içindeki yönetim anahtarını güvenli biçimde alın (sohbete veya Git'e koymayın).
2. Windows Masaüstü Uygulamasında **Uzak (`remote`)** modunu seçin ve sunucu adresi olarak HTTPS adresinizi (`https://vod.ornek.com`) ile Bearer yönetim anahtarını girin.
3. Uygulama `/health` ve `/api/status` üzerinden bağlantıyı doğruladıktan sonra uzak web panelini (`/`) ve bakım ekranını (`/maintenance`) tarayıcıda açar. Genel duraklatmayı (`automation_paused=true`) ve `dry_run=true` korumasını yalnızca doğrulama tamamlandığında panel üzerinden kaldırın.
