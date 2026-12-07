"""Local readiness information and one explicitly requested sample at a time."""

import importlib.util
import json
import shutil
import threading
from pathlib import Path

from . import runtime
from .errors import Blocked
from .profiles import ensure_database_profile, require_sample, sample_only
from .secrets import read_secret_json


def readiness(cfg, db):
    # Import here to keep the HTTP/application composition free of import cycles.
    from .app import youtube_setup
    yt = youtube_setup(cfg, db)
    client_valid = False
    try:
        secret_path = Path(cfg["youtube_client_secrets"])
        client = read_secret_json(secret_path) if secret_path.is_file() and secret_path.stat().st_size <= 65536 else {}
        installed = client.get("installed", {}) if isinstance(client, dict) else {}
        client_valid = (isinstance(installed, dict)
                        and all(isinstance(installed.get(k), str) and installed[k] for k in ("client_id", "client_secret"))
                        and installed.get("auth_uri") == "https://accounts.google.com/o/oauth2/auth"
                        and installed.get("token_uri") == "https://oauth2.googleapis.com/token")
    except (Blocked, OSError, ValueError, TypeError, UnicodeError):
        pass
    checks = []

    def item(key, label, ok, detail):
        checks.append({"id": key, "label": label, "ok": bool(ok), "detail": detail})

    item("ffmpeg", "Video işleme", shutil.which("ffmpeg") and shutil.which("ffprobe"),
         "FFmpeg ve ffprobe yerelde kurulu olmalı; bu kontrol program indirmez.")
    item("channel", "Kick kanal seçimi", bool(cfg.get("channel_slug")),
         "Kaynak kanal yapılandırıldıysa eşleşme VOD bilgisi alınırken ayrıca doğrulanır.")
    if not sample_only(cfg):
        item("extractor", "Tam yayın indiricisi", importlib.util.find_spec("yt_dlp") is not None,
             "Kurulu adaptör kontrol edilir; Kick erişimi ve sürüm uyumluluğu bu yerel kontrolde sınanmaz.")
        item("oauth_client", "Google masaüstü OAuth dosyası", client_valid,
             "Masaüstü uygulaması için client_secret.json gerekir. Dosya içeriği panelde gösterilmez.")
        item("oauth_token", "Yayıncının Google hesap bağlantısı",
             yt["checks"]["token_file"] and yt["checks"]["token_format"] and yt["checks"]["scopes"],
             "Yetkilendirme, kanal sahibinin hesabıyla ayrı kurulum adımında yapılır.")
        item("youtube_target", "Doğru YouTube kanal kimliği", yt["checks"]["target_channel"],
             "@kullanıcı adı tek başına yeterli değildir; yetkilendirmede doğru kanalın kimliği kaydedilir.")
        item("audience", "İzleyici kitlesi seçimi", yt["checks"]["audience_selected"],
             "İçerik sahibi videoların çocuklara özel olup olmadığını belirlemelidir.")
        item("last_verification", "Kayıtlı kanal doğrulaması", yt["ready"], yt["detail"])
    return {"profile": cfg.get("execution_profile", "production"), "checks": checks,
            "local_ready": all(row["ok"] for row in checks), "runtime": runtime.status(cfg, db),
            "dry_run": cfg["dry_run"], "privacy": "private", "live_test_performed": False,
            "guide_url": "/guide/youtube", "sample_panel_launcher": "START_SAMPLE_PANEL.bat",
            "message": ("Ayrı küçük deneme alanı. Tam yayın keşfi, üretim kuyruğu, AI ve YouTube yüklemesi burada çalışmaz."
                        if sample_only(cfg) else
                        "Yerel kurulum kontrolüdür. Gerçek kanal erişimi, hesap oturumu ve aktarım kalitesi için ileride kontrollü deneme gerekir.")}


class SampleService:
    def __init__(self, cfg, db):
        self.cfg, self.db = cfg, db
        self.lock = threading.Lock()
        self.stop = threading.Event()
        self.thread = None
        self.active_id = None
        self.last_error = None

    def status(self):
        from . import samples
        with self.lock:
            active = bool(self.thread and self.thread.is_alive())
            return {"items": samples.list_samples(self.cfg), "active_id": self.active_id if active else None,
                    "busy": active, "error": self.last_error}

    def start(self, sample_id):
        from . import samples
        require_sample(self.cfg)
        ensure_database_profile(self.cfg, self.db)
        runtime.require_active(self.cfg, self.db)
        with self.lock:
            if self.stop.is_set() or self.thread and self.thread.is_alive():
                raise Blocked("Bir deneme zaten çalışıyor veya uygulama kapanıyor")
            state = samples.get_sample(self.cfg, sample_id)
            if state.get("status") != "planned":
                raise Blocked("Bu deneme yeniden başlatılamaz; yeni bir plan oluşturun")
            self.active_id, self.last_error = sample_id, None
            thread = threading.Thread(target=self._run, args=(sample_id,), name="vod-small-sample", daemon=False)
            thread.start()
            self.thread = thread
            return {"accepted": True, "id": sample_id, "message": "Küçük deneme başlatıldı; ana yayın kuyruğu bu profilde kapalıdır."}

    def _run(self, sample_id):
        from . import samples
        try:
            samples.run(self.cfg, sample_id, db=self.db, stop_event=self.stop)
        except Exception:
            # Never put provider URLs, signed tokens or raw transport errors in the UI.
            with self.lock:
                self.last_error = "Deneme başlatılamadı. Kayıt durumunu kontrol edip yeniden planlayın."

    def close(self):
        with self.lock:
            self.stop.set()
            thread = self.thread
        if thread:
            thread.join()
