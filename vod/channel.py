"""Persistent public-channel controls and nonblocking scan scheduling.

Only non-secret channel settings live here. A revisioned request prevents an
older scan from consuming a newer setting change made while the network is busy.
"""

import json
import math
import re
import secrets
import threading
import time
from urllib.parse import urlsplit

from . import runtime
from .errors import Paused
from .db import epoch

SETTINGS = "channel_control"
REQUEST = "channel_scan_request"
ACK = "channel_scan_ack"
SLUG = re.compile(r"[a-z0-9][a-z0-9_-]{0,99}")


def canonical_channel_url(value):
    if not isinstance(value, str) or len(value) > 300:
        raise ValueError("Kick kanal bağlantısı gerekli")
    value = value.strip()
    if any(c.isspace() or ord(c) < 32 for c in value) or "\\" in value or "%" in value:
        raise ValueError("Kick kanal bağlantısı geçersiz")
    try:
        parsed = urlsplit(value)
        parts = parsed.path.strip("/").lower().split("/")
        if (parsed.scheme != "https" or parsed.hostname not in ("kick.com", "www.kick.com")
                or parsed.port is not None or parsed.username or parsed.password or parsed.query or parsed.fragment
                or len(parts) not in (1, 2) or (len(parts) == 2 and parts[1] != "videos")
                or not SLUG.fullmatch(parts[0])):
            raise ValueError
    except ValueError:
        raise ValueError("https://kick.com/jantoo gibi bir kanal bağlantısı girin") from None
    return "https://kick.com/" + parts[0]


def _base_settings(cfg):
    value = cfg.get("kick_channel_url") or ("https://kick.com/" + cfg["channel_slug"] if cfg.get("channel_slug") else "")
    url = canonical_channel_url(value) if value else ""
    return {"url": url, "enabled": cfg.get("kick_vod_watch_enabled", False),
            "import_existing": cfg.get("kick_vod_import_existing", True), "revision": 0, "updated_at": None}


def _validated_settings(raw, cfg):
    if raw is None:
        return _base_settings(cfg)
    if not isinstance(raw, dict) or type(raw.get("revision")) is not int or raw["revision"] < 1:
        raise ValueError("Kanal ayar kaydı geçersiz")
    if type(raw.get("enabled")) is not bool or type(raw.get("import_existing")) is not bool:
        raise ValueError("Kanal ayar kaydı geçersiz")
    return {"url": canonical_channel_url(raw.get("url")), "enabled": raw["enabled"],
            "import_existing": raw["import_existing"], "revision": raw["revision"],
            "updated_at": raw.get("updated_at")}


def settings(cfg, db):
    return _validated_settings(db.setting(SETTINGS), cfg)


def _apply_settings(cfg, value):
    effective = dict(cfg)
    slug = value["url"].rsplit("/", 1)[-1] if value["url"] else ""
    effective.update(channel_slug=slug, kick_channel_url=value["url"],
                     kick_vod_watch_enabled=value["enabled"], kick_vod_import_existing=value["import_existing"])
    # An official broadcaster ID belongs to the original channel, not a newly
    # selected public archive. It must be bound explicitly before API polling.
    if slug != str(cfg.get("channel_slug", "")).lower():
        effective["broadcaster_id"] = 0
    return effective


def effective_config(cfg, db):
    return runtime.effective_config(_apply_settings(cfg, settings(cfg, db)), db)


class ChannelService:
    def __init__(self, cfg, db):
        self.base_cfg, self.db = dict(cfg), db
        self.wake = threading.Event()
        self._mutex = threading.RLock()
        self._scan_lock = threading.Lock()
        self._running = False
        self._running_channel = None
        self._next_due = 0.0
        self._next_at = None
        self._runtime_error = None

    def config(self):
        return effective_config(self.base_cfg, self.db)

    @staticmethod
    def _read(connection, key):
        row = connection.execute("SELECT value FROM settings WHERE key=?", (key,)).fetchone()
        return json.loads(row[0]) if row else None

    @staticmethod
    def _write(connection, key, value):
        connection.execute("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)",
                           (key, json.dumps(value, ensure_ascii=False, allow_nan=False)))

    def _request(self, connection, current, *, force=False):
        request = {"id": secrets.token_hex(12), "revision": current["revision"],
                   "channel": current["url"].rsplit("/", 1)[-1], "force": force, "at": time.time()}
        self._write(connection, REQUEST, request)
        return request

    def save(self, payload):
        if not isinstance(payload, dict) or set(payload) - {"url", "enabled", "import_existing", "expected_revision"}:
            raise ValueError("Yalnızca kanal bağlantısı ve takip seçenekleri değiştirilebilir")
        url = canonical_channel_url(payload.get("url"))
        for field in ("enabled", "import_existing"):
            if type(payload.get(field)) is not bool:
                raise ValueError("Takip seçenekleri doğru/yanlış olmalı")
        with self._mutex, self.db.conn() as connection:
            connection.execute("BEGIN IMMEDIATE")
            old = _validated_settings(self._read(connection, SETTINGS), self.base_cfg)
            if "expected_revision" in payload and (type(payload["expected_revision"]) is not int
                                                    or payload["expected_revision"] != old["revision"]):
                raise ValueError("Kanal ayarları değişti; sayfayı yenileyip tekrar kaydedin")
            current = {"url": url, "enabled": payload["enabled"], "import_existing": payload["import_existing"],
                       "revision": old["revision"] + 1, "updated_at": time.time()}
            self._write(connection, SETTINGS, current)
            if current["enabled"]:
                self._request(connection, current)
            else:
                connection.execute("DELETE FROM settings WHERE key=?", (REQUEST,))
        self.wake.set()
        return self.status()

    def request_scan(self):
        with self._mutex, self.db.conn() as connection:
            connection.execute("BEGIN IMMEDIATE")
            if runtime.paused_in_connection(connection, self.base_cfg):
                raise Paused(runtime.PAUSED_MESSAGE)
            current = _validated_settings(self._read(connection, SETTINGS), self.base_cfg)
            if not current["url"]:
                raise ValueError("Önce Kick kanal bağlantısını kaydedin")
            self._request(connection, current, force=True)
        self.wake.set()
        return self.status()

    def _pending(self, current):
        request = self.db.setting(REQUEST)
        ack = self.db.setting(ACK)
        if not request:
            return None
        if (not isinstance(request, dict) or not isinstance(request.get("id"), str)
                or not re.fullmatch(r"[a-f0-9]{24}", request["id"])
                or type(request.get("revision")) is not int or type(request.get("force")) is not bool
                or not isinstance(request.get("channel"), str) or not SLUG.fullmatch(request["channel"])):
            raise ValueError("Tarama isteği geçersiz")
        if request["revision"] != current["revision"] or request["channel"] != current["url"].rsplit("/", 1)[-1]:
            return None
        return request if request["id"] != ack else None

    def notify_stream_ended(self, channel, ended_at):
        """Queue discovery after a verified end event; never do HTTP here.

        Public archive polling remains necessary because an end notification
        does not contain a ready VOD URL. Replay/older end times do not rescan.
        """
        if not isinstance(channel, str) or not SLUG.fullmatch(channel.lower()):
            raise ValueError("Yayın bitiş kanalı geçersiz")
        try:
            ended = epoch(ended_at)
        except (ValueError, TypeError, AttributeError, OverflowError):
            raise ValueError("Yayın bitiş zamanı geçersiz") from None
        if type(ended) not in (int, float) or not math.isfinite(ended) or ended <= 0:
            raise ValueError("Yayın bitiş zamanı geçersiz")
        with self._mutex, self.db.conn() as connection:
            connection.execute("BEGIN IMMEDIATE")
            current = _validated_settings(self._read(connection, SETTINGS), self.base_cfg)
            if not current["enabled"] or current["url"].rsplit("/", 1)[-1] != channel.lower():
                return False
            key = "channel_last_end:" + channel.lower()
            previous = self._read(connection, key)
            if (isinstance(previous, dict) and type(previous.get("ended_at")) in (int, float)
                    and 0 < previous["ended_at"] <= 4102444800
                    and math.isfinite(previous["ended_at"]) and previous["ended_at"] >= ended):
                return False
            self._write(connection, key, {"ended_at": ended})
            self._request(connection, current)
        self.wake.set()
        return True

    def status(self):
        from .vod_watch import status as watch_status
        current = settings(self.base_cfg, self.db)
        cfg = runtime.effective_config(_apply_settings(self.base_cfg, current), self.db)
        health = watch_status(cfg, self.db)
        request = self._pending(current)
        with self._mutex:
            running, channel, next_at, runtime_error = self._running, self._running_channel, self._next_at, self._runtime_error
        if runtime_error:
            health = dict(health, ok=False, message=runtime_error)
        return dict(current, channel=cfg["channel_slug"], scan_requested=bool(request),
                    automation_paused=cfg["automation_paused"],
                    scan_running=running and channel == cfg["channel_slug"], scan_running_channel=channel,
                    scan_interval_seconds=cfg.get("kick_vod_watch_seconds", 300),
                    next_scan_at=next_at if current["enabled"] and not cfg["automation_paused"] else None,
                    last_scan_at=health.get("last_scan_at"), health=health,
                    message=runtime_error or health.get("message", ""),
                    import_scope="Kick'in herkese açık arşiv listesinde erişilebilen VOD'lar")

    def catalog(self):
        from .vod_watch import catalog
        return catalog(self.config(), self.db)

    def run_if_due(self):
        """Called only by the background scan worker; HTTP requests never wait."""
        if not self._scan_lock.acquire(blocking=False):
            return None
        request = None
        started = False
        try:
            with self._mutex:
                current = settings(self.base_cfg, self.db)
                cfg = runtime.effective_config(_apply_settings(self.base_cfg, current), self.db)
                request = self._pending(current)
            if cfg["automation_paused"]:
                return None
            if not current["enabled"] and not (request and request["force"]):
                return None
            if not request and time.monotonic() < self._next_due:
                return None
            with self._mutex:
                self._running, self._running_channel, self._runtime_error = True, cfg["channel_slug"], None
            from .vod_watch import watch_once
            try:
                started = True
                result = watch_once(dict(cfg, kick_vod_watch_enabled=True), self.db)
            except Paused:
                started = False
                return None
            except Exception:
                with self._mutex:
                    self._runtime_error = "Arşiv taraması tamamlanamadı; otomatik kontrol yeniden deneyecek."
                raise
            finally:
                # A save/scan request arriving during this network operation is
                # left pending; only the exact request we started can be acked.
                try:
                    if started and request:
                        with self.db.conn() as connection:
                            connection.execute("BEGIN IMMEDIATE")
                            latest = self._read(connection, REQUEST)
                            if isinstance(latest, dict) and latest.get("id") == request["id"]:
                                self._write(connection, ACK, request["id"])
                finally:
                    interval = cfg.get("kick_vod_watch_seconds", 300)
                    with self._mutex:
                        self._running, self._running_channel = False, None
                        if started:
                            self._next_due, self._next_at = time.monotonic() + interval, time.time() + interval
                        else:
                            self._next_due, self._next_at = 0.0, None
            return result
        finally:
            self._scan_lock.release()
