"""Local management API and narrowly authenticated agent/webhook endpoints."""

import argparse
import hashlib
import hmac
import importlib.util
import json
import logging
import math
import mimetypes
import re
import secrets
import shutil
import threading
import time
from http.cookies import SimpleCookie
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import unquote, urlsplit

from . import __version__, publishing, runtime
from .channel import ChannelService, effective_config
from .config import DEFAULTS, ROOT, ensure_admin_token, load
from .db import DB
from .errors import Blocked, Paused, Retry
from .kick import Kick
from .locking import WorkerLock
from .transfers import Transfers
from .worker import monitor_processing, once
from .youtube import SCOPES, authorize

log = logging.getLogger(__name__)
JOB_ID = re.compile(r"^[a-f0-9]{24}$")


def youtube_setup(cfg, db):
    """Local setup facts and the last recorded verification; no API request."""
    token = Path(cfg["youtube_token"])
    present, valid, scopes = token.is_file(), False, False
    if present:
        try:
            with token.open("rb") as handle:
                raw = handle.read(64 * 1024 + 1)
            if len(raw) <= 64 * 1024:
                saved = json.loads(raw.decode("utf-8-sig"))
                valid = (isinstance(saved, dict) and all(isinstance(saved.get(k), str) and saved[k]
                         for k in ("refresh_token", "client_id", "client_secret"))
                         and saved.get("token_uri") == "https://oauth2.googleapis.com/token")
                listed = saved.get("scopes") if isinstance(saved, dict) else None
                scopes = isinstance(listed, list) and all(isinstance(x, str) for x in listed) and set(SCOPES) <= set(listed)
        except (OSError, ValueError, TypeError, UnicodeError):
            pass
    checks = {"token_file": present, "token_format": bool(valid), "scopes": bool(scopes),
              "target_channel": bool(cfg.get("youtube_channel_id")),
              "audience_selected": type(cfg.get("youtube_made_for_kids")) is bool,
              "client_file": Path(cfg["youtube_client_secrets"]).is_file()}
    configured = all(checks[k] for k in ("token_file", "token_format", "scopes", "target_channel", "audience_selected"))
    previous = db.setting("youtube_connection")
    stamp = previous.get("verified_at") if isinstance(previous, dict) else None
    matched = (isinstance(previous, dict) and previous.get("channel_id") == cfg.get("youtube_channel_id")
               and str(previous.get("channel_handle", "")).lstrip("@").lower() == str(cfg.get("youtube_channel_handle", "")).lstrip("@").lower()
               and type(stamp) in (int, float) and 0 < stamp <= 4102444800 and math.isfinite(stamp))
    detail = ("Son kanal doğrulaması kayıtlı; yüklemeden önce yeniden kontrol edilir." if configured and matched else
              "Yerel ayarlar hazır; API üzerinden kanal doğrulaması bekliyor." if configured else
              "Google hesabı, hedef kanal veya kitle ayarında eksik var. Kurulum kılavuzunu tamamlayın.")
    return {"ready": bool(configured and matched), "configured": configured,
            "last_verified_at": stamp if matched else None, "checks": checks, "detail": detail}


def review_thumbnail(cfg, job):
    value = (job.get("review") or {}).get("thumbnail_asset")
    if value is None:
        return None
    try:
        return publishing.asset_info(cfg, value)
    except (Blocked, ValueError, OSError):
        return None


def capabilities(cfg, db):
    from .vod_watch import status as watch_status
    cfg = effective_config(cfg, db)
    disk = shutil.disk_usage(cfg["data_dir"])
    warnings = []
    if disk.free < cfg["minimum_free_gb"] * 1e9:
        warnings.append("Boş disk alanı ayrılan güvenlik payının altında.")
    if cfg["dry_run"]:
        warnings.append("Hazırlık modu açık. İşlemler açıldığında dosyalar hazırlanabilir; YouTube yüklemesi kapalıdır.")
    if cfg["obs_enabled"] and not cfg["recordings_dir"]:
        warnings.append("OBS kayıt klasörü henüz yapılandırılmadı.")
    has = lambda name: importlib.util.find_spec(name) is not None
    yt = youtube_setup(cfg, db)
    counts = db.counts()
    queue = {state: counts.get(state, 0) for state in
             ("queued", "running", "retry", "waiting_space", "prepared", "uploaded", "processing", "completed", "blocked", "failed")}
    return {"version": __version__, "dry_run": cfg["dry_run"], "privacy": "private",
            "runtime": runtime.status(cfg, db),
            "channel_slug": cfg["channel_slug"], "youtube_channel_id": cfg["youtube_channel_id"],
            "youtube_channel_handle": cfg.get("youtube_channel_handle", ""),
            "capabilities": {
                "ffmpeg": {"ready": bool(shutil.which("ffmpeg")), "detail": "Video işleme"},
                "ffprobe": {"ready": bool(shutil.which("ffprobe")), "detail": "Medya doğrulama"},
                "kick_vod": {"ready": has("yt_dlp"), "detail": "Kick VOD bağlantısıyla kaynak alınır; OBS gerekmez. Kick erişimi ayrıca kontrol edilir."},
                "ai": {"ready": cfg["ai_enabled"] and has("faster_whisper"), "detail": "Yerel Whisper; model ayrıca gerekli"},
                "obs": {"ready": cfg["obs_enabled"] and has("obsws_python") and bool(cfg["recordings_dir"]), "detail": "İsteğe bağlı yayıncı tarafı ajanı; VOD bağlantısı akışı için gerekmez"},
                "youtube": yt,
                "kick": {"ready": bool(cfg["kick_client_id"] and cfg["kick_client_secret"] and cfg["broadcaster_id"] and cfg["channel_slug"]),
                         "detail": "Resmî API yapılandırması"}},
            "disk": {"free_gb": round(disk.free / 1e9, 2), "total_gb": round(disk.total / 1e9, 2)},
            "queue": queue, "warnings": warnings, "kick_health": db.setting("kick_health"),
            "upload_shorts": cfg["upload_shorts"], "shorts_require_review": cfg.get("shorts_require_review", True),
            "shorts_privacy": "private",
            "video_reencode_policy": cfg.get("video_reencode_policy", "preserve"),
            "kick_vod_watch_enabled": cfg.get("kick_vod_watch_enabled", False),
            "kick_vod_watch": watch_status(cfg, db),
            "workers": db.setting("worker_health") or {}}


def enqueue_kick_vod(cfg, db, value):
    from .kick_vod import canonical_url
    cfg = effective_config(cfg, db)
    url = canonical_url(value)
    slug, _, video_id = urlsplit(url).path.strip("/").split("/")
    if cfg["channel_slug"] and slug.casefold() != cfg["channel_slug"].casefold():
        raise ValueError("VOD bağlantısı yapılandırılan Kick kanalına ait olmalı")
    jid, created = db.enqueue(url, "kick_vod", slug + " · Kick VOD", fingerprint="kick-vod:" + video_id,
                             with_status=True)
    return {"id": jid, "created": created}


def artifacts(cfg, job):
    folder = Path(cfg["data_dir"]) / "jobs" / job["id"]
    result = job.get("result") or {}
    files = [(x, "vod") for x in result.get("media", [])]
    files += [(x, "short") for x in result.get("shorts", [])]
    if result.get("thumbnail"):
        files.append((result["thumbnail"], "thumbnail"))
    if (folder / "transcript.json").is_file():
        files.append(("transcript.json", "transcript"))
    if (folder / "quality.json").is_file():
        files.append(("quality.json", "quality"))
    output = []
    for name, kind in files:
        p = folder / name
        if p.is_file() and p.parent.resolve() == folder.resolve() and p.resolve().is_relative_to(folder.resolve()):
            output.append({"name": name, "kind": kind, "size": p.stat().st_size,
                           "url": "/media/" + job["id"] + "/" + name})
    return output


def create_server(cfg, db, kick=None, channels=None):
    ensure_admin_token(cfg)
    channels = channels or ChannelService(cfg, db)
    kick = kick or Kick(cfg, db)
    transfers = Transfers(cfg, db)
    signing_key = secrets.token_bytes(32)

    class Handler(BaseHTTPRequestHandler):
        server_version = "VODStudio"

        def setup(self):
            super().setup()
            self.connection.settimeout(30)

        def headers_out(self, status, size, kind="application/json; charset=utf-8", extra=None):
            self.send_response(status)
            self.send_header("Content-Type", kind)
            self.send_header("Content-Length", str(size))
            self.send_header("X-Content-Type-Options", "nosniff")
            self.send_header("Referrer-Policy", "same-origin")
            self.send_header("Cache-Control", "no-store")
            self.send_header("X-Frame-Options", "DENY")
            self.send_header("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; img-src 'self' data:; media-src 'self'; frame-ancestors 'none'; base-uri 'none'")
            for key, value in (extra or {}).items():
                self.send_header(key, value)
            self.end_headers()

        def reply(self, status, payload, kind="application/json; charset=utf-8", extra=None):
            data = (payload.encode("utf-8") if isinstance(payload, str)
                    else json.dumps(payload, ensure_ascii=False).encode("utf-8"))
            self.headers_out(status, len(data), kind, extra)
            if self.command != "HEAD":
                self.wfile.write(data)

        def bearer(self, which="admin_token"):
            token = cfg.get(which, "")
            provided = self.headers.get("Authorization", "")
            return len(token) >= 24 and hmac.compare_digest(provided.encode(), ("Bearer " + token).encode())

        def session(self):
            try:
                jar = SimpleCookie(self.headers.get("Cookie", ""))
                value = jar["vod_session"].value
                stamp, nonce, sig = value.split(".")
                payload = stamp + "." + nonce
                expected = hmac.new(signing_key, payload.encode(), hashlib.sha256).hexdigest()
                return time.time() < int(stamp) and hmac.compare_digest(expected, sig)
            except (KeyError, ValueError):
                return False

        def require(self, agent=False):
            valid = self.bearer() or (agent and self.bearer("agent_token"))
            if not valid:
                self.reply(401, {"error": "Yetkilendirme anahtarı gerekli"})
            return valid

        def body(self, limit=65536):
            if self.headers.get("Transfer-Encoding"):
                raise ValueError("Chunked request body not supported")
            size = int(self.headers.get("Content-Length", "-1"))
            if not 0 <= size <= limit:
                raise ValueError("Invalid Content-Length")
            content = self.rfile.read(size)
            if len(content) != size:
                raise ValueError("Incomplete body")
            return content

        def json_body(self):
            if self.headers.get_content_type() != "application/json":
                raise ValueError("application/json required")
            value = json.loads(self.body())
            if not isinstance(value, dict):
                raise ValueError("JSON object required")
            return value

        def origin_ok(self):
            origin = self.headers.get("Origin")
            expected = cfg.get("public_origin") or "http://" + self.headers.get("Host", "")
            return not origin or origin == expected

        def do_HEAD(self):
            self.do_GET()

        def do_GET(self):
            try:
                path = urlsplit(self.path).path
                if path == "/health":
                    return self.reply(200, {"ok": True})
                if path == "/":
                    return self.reply(200, Path(__file__).with_name("panel.html").read_text(encoding="utf-8"), "text/html; charset=utf-8")
                if path.startswith("/media/"):
                    if not self.session() and not self.bearer():
                        return self.reply(401, {"error": "Önizleme için giriş yapın"})
                    return self.media(path)
                if not self.require(agent=path == "/api/streams" or path.startswith("/api/transfers/")):
                    return
                if path == "/api/status":
                    return self.reply(200, capabilities(cfg, db))
                if path == "/api/runtime":
                    return self.reply(200, runtime.status(cfg, db))
                if path == "/api/publishing":
                    return self.reply(200, publishing.status(channels.config(), db))
                if path == "/api/channel":
                    return self.reply(200, channels.status())
                if path == "/api/channel/vods":
                    listing = channels.catalog()
                    if not listing.get("ok"):
                        return self.reply(503, {"error": "Kaydedilmiş VOD listesi okunamadı; yeniden denenecek"})
                    return self.reply(200, listing)
                if path == "/api/jobs":
                    return self.reply(200, db.list())
                if path == "/api/streams":
                    return self.reply(200, db.streams())
                if path.startswith("/api/transfers/"):
                    return self.reply(200, transfers.status(path.rsplit("/", 1)[1]))
                if path.startswith("/api/jobs/"):
                    jid = path.rsplit("/", 1)[1]
                    job = db.get(jid, public=True) if JOB_ID.fullmatch(jid) else None
                    if job:
                        return self.reply(200, {"job": job, "logs": db.logs(jid), "artifacts": artifacts(cfg, job),
                                               "metadata_locked": db.metadata_locked(jid),
                                               "review_thumbnail": review_thumbnail(cfg, job)})
                self.reply(404, {"error": "Bulunamadı"})
            except (ValueError, KeyError):
                self.reply(404, {"error": "Bulunamadı"})
            except (BrokenPipeError, ConnectionResetError, TimeoutError):
                pass
            except Exception as exc:
                log.error("HTTP okuma: %s", type(exc).__name__)
                self.reply(503, {"error": "Yerel durum okunamadı; kısa süre sonra tekrar deneyin"})

        def media(self, path):
            parts = [unquote(p) for p in path.split("/")]
            if len(parts) == 4 and parts[2] == "covers":
                try:
                    p = publishing.cover_path(cfg, parts[3])
                    cover = publishing.asset_info(cfg, parts[3])
                except (Blocked, ValueError, OSError):
                    return self.reply(404, {})
                self.headers_out(200, cover["size"], cover["mime"])
                if self.command != "HEAD":
                    self.wfile.write(p.read_bytes())
                return
            if len(parts) != 4 or not JOB_ID.fullmatch(parts[2]):
                return self.reply(404, {})
            job = db.get(parts[2], public=True)
            allowed = {a["name"] for a in artifacts(cfg, job)} if job else set()
            name = parts[3]
            if name not in allowed or "/" in name or "\\" in name:
                return self.reply(404, {})
            p = Path(cfg["data_dir"]) / "jobs" / parts[2] / name
            size = p.stat().st_size
            begin, end, status = 0, size - 1, 200
            extra = {"Accept-Ranges": "bytes"}
            value = self.headers.get("Range")
            if value:
                match = re.fullmatch(r"bytes=(\d*)-(\d*)", value)
                if not match or not any(match.groups()):
                    return self.reply(416, {}, extra={"Content-Range": f"bytes */{size}"})
                a, b = match.groups()
                if a:
                    begin = int(a)
                    end = min(int(b) if b else end, end)
                else:
                    begin = max(0, size - int(b))
                if begin > end or begin >= size:
                    return self.reply(416, {}, extra={"Content-Range": f"bytes */{size}"})
                status = 206
                extra["Content-Range"] = f"bytes {begin}-{end}/{size}"
            length = max(0, end - begin + 1)
            self.headers_out(status, length, mimetypes.guess_type(name)[0] or "application/octet-stream", extra)
            if self.command != "HEAD":
                with p.open("rb") as f:
                    f.seek(begin)
                    remaining = length
                    while remaining:
                        block = f.read(min(1024 * 1024, remaining))
                        if not block:
                            break
                        self.wfile.write(block)
                        remaining -= len(block)

        def do_PUT(self):
            try:
                path = urlsplit(self.path).path
                if not self.require(agent=True):
                    return
                if not self.origin_ok():
                    return self.reply(403, {"error": "Geçersiz kaynak"})
                if not path.startswith("/api/transfers/"):
                    return self.reply(404, {})
                if runtime.is_paused(cfg, db):
                    return self.reply(503, {"error": "İşlemler duraklatıldı", "code": "automation_paused"},
                                      extra={"Retry-After": "300"})
                tid = path.rsplit("/", 1)[1]
                offset = int(self.headers.get("Upload-Offset", "-1"))
                block = self.body(16 * 1024 * 1024)
                self.reply(200, transfers.append(tid, offset, block))
            except KeyError:
                self.reply(404, {})
            except ValueError as exc:
                self.reply(409, {"error": str(exc)[:200]})
            except Blocked as exc:
                self.reply(507, {"error": str(exc)[:200]})
            except (BrokenPipeError, ConnectionResetError, TimeoutError):
                pass

        def do_POST(self):
            path = ""
            try:
                path = urlsplit(self.path).path
                if path == "/webhook/kick":
                    if runtime.is_paused(cfg, db):
                        return self.reply(503, {"error": "İşlemler duraklatıldı", "code": "automation_paused"},
                                          extra={"Retry-After": "300"})
                    raw = self.body()
                    mid = kick.verify(self.headers, raw)
                    payload = json.loads(raw)
                    kick.accept(mid, payload)
                    if payload.get("is_live") is False:
                        channels.notify_stream_ended(payload["broadcaster"]["channel_slug"], payload["ended_at"])
                    return self.reply(200, {"ok": True})
                if not self.require(agent=path.startswith("/api/transfers") and not path.endswith("/reset")):
                    return
                if not self.origin_ok():
                    return self.reply(403, {"error": "Geçersiz kaynak"})
                if path.startswith("/api/transfers") and not path.endswith("/reset") and runtime.is_paused(cfg, db):
                    return self.reply(503, {"error": "İşlemler duraklatıldı", "code": "automation_paused"},
                                      extra={"Retry-After": "300"})
                if path == "/api/publishing/cover":
                    if self.headers.get_content_type() not in ("image/jpeg", "image/png", "application/octet-stream"):
                        raise ValueError("Kapak için JPEG veya PNG dosyası seçin")
                    cover = publishing.store_cover(cfg, self.body(publishing.MAX_COVER_BYTES))
                    return self.reply(201, cover)
                payload = self.json_body()
                if path == "/api/publishing":
                    return self.reply(200, publishing.save(channels.config(), db, payload))
                if path == "/api/runtime":
                    saved = runtime.save(cfg, db, payload)
                    channels.wake.set()
                    return self.reply(200, saved)
                if path == "/api/channel":
                    return self.reply(202, channels.save(payload))
                if path == "/api/channel/scan":
                    return self.reply(202, channels.request_scan())
                if path == "/api/session":
                    value = f"{int(time.time()) + 8 * 3600}.{secrets.token_hex(16)}"
                    value += "." + hmac.new(signing_key, value.encode(), hashlib.sha256).hexdigest()
                    secure = "; Secure" if cfg.get("public_origin", "").startswith("https://") else ""
                    return self.reply(200, {"ok": True}, extra={"Set-Cookie": "vod_session=" + value + "; Path=/media/; HttpOnly; SameSite=Strict; Max-Age=28800" + secure})
                if path == "/api/session/logout":
                    return self.reply(200, {"ok": True}, extra={"Set-Cookie": "vod_session=; Path=/media/; HttpOnly; SameSite=Strict; Max-Age=0"})
                if path == "/api/transfers":
                    return self.reply(201, transfers.create(payload))
                if path == "/api/kick-vod":
                    return self.reply(202, enqueue_kick_vod(cfg, db, payload["url"]))
                if path.startswith("/api/transfers/") and path.endswith("/reset"):
                    return self.reply(200, transfers.reset(path.split("/")[3]))
                if path.startswith("/api/transfers/") and path.endswith("/complete"):
                    return self.reply(200, transfers.complete(path.split("/")[3]))
                if path == "/api/vod":
                    sid, url = payload["stream_id"], payload["url"]
                    stream = db.stream(sid)
                    u = urlsplit(url)
                    if (not stream or stream["ended"] is None or u.scheme != "https"
                            or u.hostname not in cfg["vod_allowed_hosts"] or u.username or u.password):
                        raise ValueError("Yetkili URL ve tamamlanmış yayın gerekli")
                    jid = db.enqueue(url, "vod", stream["title"], sid, "stream:" + sid)
                    return self.reply(202, {"id": jid})
                match = re.fullmatch(r"/api/jobs/([a-f0-9]{24})/(retry|review|enqueue-upload)", path)
                if match:
                    jid, action = match.groups()
                    if action == "review":
                        if set(payload) - {"title", "description", "approved_shorts", "thumbnail_asset"}:
                            raise ValueError("İnceleme için bilinmeyen alan")
                        fields = dict(payload)
                        if "thumbnail_asset" in payload:
                            asset = payload["thumbnail_asset"]
                            if asset is not None:
                                publishing.asset_info(cfg, asset)
                        data = db.review(jid, **fields)
                        return self.reply(200, {"ok": True, "review": data, "metadata_locked": db.metadata_locked(jid),
                                               "review_thumbnail": review_thumbnail(cfg, {"review": data})})
                    if action == "enqueue-upload" and cfg["dry_run"]:
                        raise ValueError("Test modu açık. config.json içinde dry_run=false ayarlayıp sunucuyu yeniden başlatın.")
                    db.retry(jid, upload=action == "enqueue-upload")
                    return self.reply(202, {"ok": True, "id": jid})
                self.reply(404, {"error": "Bulunamadı"})
            except KeyError:
                self.reply(400, {"error": "Eksik veya bilinmeyen alan"})
            except (ValueError, TypeError) as exc:
                self.reply(400, {"error": str(exc)[:250] if path != "/webhook/kick" else "Geçersiz webhook"})
            except Paused as exc:
                self.reply(409, {"error": str(exc)[:250], "code": "automation_paused"})
            except Blocked as exc:
                self.reply(409, {"error": str(exc)[:250]})
            except Retry:
                self.reply(503, {"error": "Geçici servis hatası; yeniden deneyin"})
            except (BrokenPipeError, ConnectionResetError, TimeoutError):
                pass

            except Exception as exc:
                log.error("HTTP yazma: %s", type(exc).__name__)
                self.reply(503, {"error": "İşlem kaydedilemedi; kısa süre sonra tekrar deneyin"})

        def log_message(self, fmt, *args):
            # Request URL and bodies may contain secrets; never log them.
            log.debug("HTTP %s", self.command)

    class Server(ThreadingHTTPServer):
        daemon_threads = True
        allow_reuse_address = True

    return Server((cfg["bind"], cfg["port"]), Handler)


def _processing_loop(channels, db, stop, heartbeat):
    """The caller holds WorkerLock until this single processing loop stops."""
    recover_needed = False
    while not stop.is_set():
        try:
            if recover_needed:
                # A failed terminal DB write may have left the claim running.
                # Do not strand it or start a second worker after an exception.
                db.recover()
                recover_needed = False
            current = channels.config()
            worked = once(current, db)
            heartbeat("processing", True, "Duraklatıldı" if runtime.is_paused(current, db) else "")
            if not worked:
                stop.wait(2)
        except Exception as exc:
            recover_needed = True
            log.error("İş kuyruğu geçici olarak çalıştırılamadı: %s", type(exc).__name__)
            heartbeat("processing", False, "İş kuyruğu yeniden denenecek")
            stop.wait(5)


def _poll_platforms(current, kick, db, heartbeat):
    """A Kick outage must not prevent completed YouTube uploads being checked."""
    if runtime.is_paused(current, db):
        heartbeat("platforms", True, "Duraklatıldı")
        return
    if current["kick_client_id"] and current["kick_client_secret"] and current["broadcaster_id"]:
        try:
            kick.poll()
            heartbeat("kick_api")
        except Paused:
            heartbeat("kick_api", True, "Duraklatıldı")
        except Exception as exc:
            log.warning("Kick API durum kontrolü: %s", type(exc).__name__)
            heartbeat("kick_api", False, "Kick API bağlantısı yeniden kontrol edilecek")
    try:
        monitor_processing(current, db)
        heartbeat("youtube_processing")
    except Paused:
        heartbeat("youtube_processing", True, "Duraklatıldı")
    except Exception as exc:
        log.warning("YouTube durum kontrolü: %s", type(exc).__name__)
        heartbeat("youtube_processing", False, "YouTube işleme durumu yeniden kontrol edilecek")


def serve(cfg, db, kick):
    with WorkerLock(cfg["data_dir"]):
        db.recover()
        ensure_admin_token(cfg)
        channels = ChannelService(cfg, db)
        server = create_server(cfg, db, kick, channels=channels)
        stop = threading.Event()
        health, health_times = {}, {}
        health_lock = threading.Lock()

        def heartbeat(name, ok=True, message=""):
            with health_lock:
                previous = health.get(name, {})
                now = time.time()
                if (previous.get("ok") == ok and previous.get("message") == message
                        and now - health_times.get(name, 0) < 30):
                    return
                health[name] = {"ok": ok, "at": now, "message": message}
                health_times[name] = now
                try:
                    db.setting("worker_health", dict(health))
                except Exception as exc:
                    log.warning("İşleyici durum kaydı: %s", type(exc).__name__)

        def archive_worker():
            heartbeat("archive")
            while not stop.is_set():
                try:
                    result = channels.run_if_due()
                    if result is not None:
                        heartbeat("archive", result.get("ok", False),
                                  result.get("message", "") if not result.get("ok") else "")
                except Exception as exc:
                    log.warning("Kick VOD taraması: %s", type(exc).__name__)
                    heartbeat("archive", False, "Arşiv kontrolü yeniden denenecek")
                    stop.wait(5)
                channels.wake.wait(1)
                channels.wake.clear()

        def source_worker():
            next_storage = next_platform = 0.0
            while not stop.is_set():
                now = time.monotonic()
                if now >= next_storage:
                    try:
                        if runtime.is_paused(cfg, db):
                            heartbeat("storage", True, "Duraklatıldı")
                        else:
                            db.resume_space(shutil.disk_usage(cfg["data_dir"]).free)
                            heartbeat("storage")
                    except Exception as exc:
                        log.warning("Disk kontrolü: %s", type(exc).__name__)
                        heartbeat("storage", False, "Disk bekleyen işler yeniden kontrol edilecek")
                    finally:
                        next_storage = time.monotonic() + cfg.get("storage_poll_seconds", 60)
                if now >= next_platform:
                    try:
                        current = channels.config()
                        _poll_platforms(current, kick, db, heartbeat)
                        heartbeat("platforms", True, "Duraklatıldı" if runtime.is_paused(current, db) else "")
                    except Exception as exc:
                        log.warning("Platform durum kontrolü: %s", type(exc).__name__)
                        heartbeat("platforms", False, "Platform bağlantısı yeniden kontrol edilecek")
                    finally:
                        next_platform = time.monotonic() + cfg["poll_seconds"]
                stop.wait(min(1, cfg["poll_seconds"], cfg.get("storage_poll_seconds", 60)))

        workers = [threading.Thread(target=_processing_loop, args=(channels, db, stop, heartbeat), name="vod-processing"),
                   threading.Thread(target=archive_worker, name="vod-archive"),
                   threading.Thread(target=source_worker, name="vod-platforms")]
        for worker in workers:
            worker.start()
        print(f"VOD Studio: http://{cfg['bind']}:{server.server_port}")
        print(f"Panel anahtarı: {Path(cfg['data_dir']) / 'admin-token.txt'} (config/env anahtarı varsa onu kullanın)")
        try:
            server.serve_forever(poll_interval=0.5)
        except KeyboardInterrupt:
            pass
        finally:
            stop.set()
            channels.wake.set()
            server.server_close()
            # Hold process lock until work ceases; a second server must not
            # recover a job while its old worker is still writing/uploading.
            for worker in workers:
                worker.join()


def main():
    p = argparse.ArgumentParser(description="VOD Automation Studio")
    p.add_argument("--config")
    sub = p.add_subparsers(dest="cmd", required=True)
    for name in ("serve", "authorize", "subscribe", "once", "jobs", "doctor", "init", "agent-jobs", "scan-vods", "pause", "resume"):
        sub.add_parser(name)
    e = sub.add_parser("enqueue")
    e.add_argument("path")
    e.add_argument("--title", default="FiveM RP")
    e.add_argument("--stream-id")
    kv = sub.add_parser("enqueue-vod")
    kv.add_argument("url")
    r = sub.add_parser("retry")
    r.add_argument("id")
    r.add_argument("--upload", action="store_true")
    agent = sub.add_parser("agent")
    agent.add_argument("--once", action="store_true")
    ae = sub.add_parser("agent-enqueue")
    ae.add_argument("path")
    ae.add_argument("--title", default="FiveM RP")
    ae.add_argument("--stream-id")
    ar = sub.add_parser("agent-retry")
    ar.add_argument("id")
    a = p.parse_args()
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
    if a.cmd == "init":
        path = Path(a.config or ROOT / "config.json")
        with path.open("x", encoding="utf-8") as f:
            json.dump(DEFAULTS, f, ensure_ascii=False, indent=2)
        print("Yapılandırma oluşturuldu: " + str(path))
        return
    cfg = load(a.config)
    db, kick = DB(cfg["data_dir"]), None
    if a.cmd in ("pause", "resume"):
        change = {"paused": a.cmd == "pause"}
        if a.cmd == "pause" and runtime.status(cfg, db)["configuration_error"]:
            change["expected_revision"] = 0
        try:
            saved = runtime.save(cfg, db, change)
        except ValueError as exc:
            p.exit(2, str(exc) + "\n")
        print(json.dumps(saved, ensure_ascii=True, indent=2))
        return
    # The server retains the original channel/broadcaster binding; its channel
    # service supplies fresh snapshots for each worker operation.
    if a.cmd != "serve":
        cfg = effective_config(cfg, db)
    if a.cmd in ("authorize", "subscribe", "scan-vods", "once", "agent"):
        try:
            runtime.require_active(cfg, db)
        except Paused as exc:
            p.exit(2, str(exc) + "\n")
    kick = Kick(cfg, db)
    if a.cmd == "serve":
        serve(cfg, db, kick)
    elif a.cmd == "authorize":
        print(json.dumps(authorize(cfg, db=db), ensure_ascii=True, indent=2))
    elif a.cmd == "subscribe":
        print(json.dumps(kick.subscribe(), ensure_ascii=True, indent=2))
    elif a.cmd == "scan-vods":
        channels = ChannelService(cfg, db)
        channels.request_scan()
        print(json.dumps(channels.run_if_due(), ensure_ascii=True, indent=2))
    elif a.cmd == "once":
        with WorkerLock(cfg["data_dir"]):
            db.recover()
            db.resume_space(shutil.disk_usage(cfg["data_dir"]).free)
            once(effective_config(cfg, db), db)
    elif a.cmd == "jobs":
        print(json.dumps(db.list(), ensure_ascii=True, indent=2))
    elif a.cmd == "doctor":
        print(json.dumps(capabilities(cfg, db), ensure_ascii=True, indent=2))
    elif a.cmd == "enqueue":
        print(db.enqueue_file(a.path, a.title, a.stream_id))
    elif a.cmd == "enqueue-vod":
        print(json.dumps(enqueue_kick_vod(cfg, db, a.url), ensure_ascii=True))
    elif a.cmd == "retry":
        if a.upload and cfg["dry_run"]:
            raise ValueError("dry_run açık; yükleme kapalı")
        db.retry(a.id, upload=a.upload)
    else:
        from .agent import Spool, run_agent
        if a.cmd == "agent":
            try:
                run_agent(cfg, threading.Event(), once=a.once, db=db)
            except KeyboardInterrupt:
                pass
        elif a.cmd == "agent-jobs":
            print(json.dumps(Spool(cfg["data_dir"]).list(), ensure_ascii=True, indent=2))
        elif a.cmd == "agent-enqueue":
            print(Spool(cfg["data_dir"]).enqueue(a.path, a.title, a.stream_id))
        elif a.cmd == "agent-retry":
            Spool(cfg["data_dir"]).retry(a.id)


if __name__ == "__main__":
    main()
