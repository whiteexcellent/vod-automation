"""OBS completion listener and durable resumable uploader for the publisher PC."""

import hashlib
import json
import logging
import math
import sqlite3
import time
from contextlib import contextmanager
from pathlib import Path
from urllib.parse import urlsplit

import requests

from .errors import Blocked, Paused, Retry
from .locking import WorkerLock
from .runtime import require_active
from .transfers import SHA, digest

log = logging.getLogger(__name__)
EXTENSIONS = {".mp4", ".mkv", ".mov", ".flv", ".ts"}


class Spool:
    def __init__(self, root):
        self.root = Path(root)
        self.root.mkdir(parents=True, exist_ok=True)
        self.path = self.root / "agent.sqlite"
        with self.conn() as c:
            c.execute("""CREATE TABLE IF NOT EXISTS recordings(id TEXT PRIMARY KEY,path TEXT,
                size INTEGER,mtime_ns INTEGER,finished REAL,title TEXT,stream_id TEXT,
                state TEXT DEFAULT 'queued',error TEXT,attempts INTEGER DEFAULT 0,
                next_at REAL DEFAULT 0,transfer_id TEXT,job_id TEXT)""")

    @contextmanager
    def conn(self):
        c = sqlite3.connect(self.path, timeout=30)
        c.row_factory = sqlite3.Row
        try:
            yield c
            c.commit()
        except BaseException:
            c.rollback()
            raise
        finally:
            c.close()

    def enqueue(self, path, title="FiveM RP", stream_id=None):
        p = Path(path).resolve(strict=True)
        if not p.is_file() or p.suffix.lower() not in EXTENSIONS:
            raise ValueError("Not a supported recording")
        s = p.stat()
        if not s.st_size:
            raise ValueError("Empty recording")
        rid = hashlib.sha256(f"{p}|{s.st_size}|{s.st_mtime_ns}".encode()).hexdigest()
        with self.conn() as c:
            c.execute("""INSERT OR IGNORE INTO recordings(id,path,size,mtime_ns,finished,title,stream_id)
                VALUES(?,?,?,?,?,?,?)""", (rid, str(p), s.st_size, s.st_mtime_ns, s.st_mtime, title[:100], stream_id))
        return rid

    def list(self, ready=False):
        with self.conn() as c:
            query = "SELECT * FROM recordings"
            args = ()
            if ready:
                query += " WHERE state IN ('queued','retry') AND next_at<=?"
                args = (time.time(),)
            return [dict(r) for r in c.execute(query + " ORDER BY finished", args)]

    def update(self, rid, **fields):
        allowed = {"state", "error", "attempts", "next_at", "transfer_id", "job_id", "stream_id"}
        if not fields or not fields.keys() <= allowed:
            raise ValueError("Unexpected spool field")
        with self.conn() as c:
            c.execute("UPDATE recordings SET " + ",".join(k + "=?" for k in fields) + " WHERE id=?",
                      (*fields.values(), rid))

    def retry(self, rid):
        """Resume an unchanged blocked/retry recording; never resend a sent row."""
        with self.conn() as c:
            c.execute("BEGIN IMMEDIATE")
            row = c.execute("SELECT * FROM recordings WHERE id=?", (rid,)).fetchone()
            if not row:
                raise KeyError(rid)
            if row["state"] not in ("blocked", "retry"):
                raise ValueError("Yalnızca bekleyen veya engellenmiş ajan kaydı tekrar denenebilir")
            try:
                current = Path(row["path"]).stat()
            except OSError:
                raise Blocked("Kaynak kayıt bulunamadı; dosya konumunu kontrol edin") from None
            if (current.st_size, current.st_mtime_ns) != (row["size"], row["mtime_ns"]):
                raise Blocked("Kaynak değişti; tamamlanmış dosyayı yeni kayıt olarak kuyruğa alın")
            c.execute("UPDATE recordings SET state='queued',error=NULL,attempts=0,next_at=0 WHERE id=?", (rid,))
        return rid


class AgentClient:
    def __init__(self, cfg, http=None, *, db=None):
        self.cfg, self.db = cfg, db
        self.base = cfg["server_url"].rstrip("/")
        u = urlsplit(self.base)
        if (not u.hostname or u.username or u.password or u.query or u.fragment
                or (u.scheme != "https" and not (u.scheme == "http" and u.hostname in ("localhost", "127.0.0.1", "::1")))):
            raise Blocked("Ajan için HTTPS server_url gerekli")
        if not isinstance(cfg["agent_token"], str) or len(cfg["agent_token"]) < 24:
            raise Blocked("Ajan anahtarı en az 24 karakter olmalı")
        chunk = cfg["agent_chunk_bytes"]
        if type(chunk) is not int or not 0 < chunk <= 16 * 1024 * 1024:
            raise Blocked("Geçersiz ajan parça boyutu")
        self.http = http or requests.Session()

    @staticmethod
    def _retry_delay(response, default=30):
        try:
            value = response.headers.get("Retry-After", str(default))
            if isinstance(value, bool):
                raise ValueError
            return min(86400, max(1, int(value)))
        except (TypeError, ValueError, AttributeError, OverflowError):
            return default

    def request(self, method, path, **kwargs):
        require_active(self.cfg, self.db)
        headers = {"Authorization": "Bearer " + self.cfg["agent_token"], **kwargs.pop("headers", {})}
        try:
            r = self.http.request(method, self.base + path, headers=headers,
                                  timeout=(10, 180), allow_redirects=False, **kwargs)
        except requests.RequestException:
            raise Retry("Aktarım bağlantısı kesildi") from None
        if r.status_code == 503:
            try:
                payload = r.json()
            except (ValueError, TypeError):
                payload = None
            if isinstance(payload, dict) and payload.get("code") == "automation_paused":
                raise Paused("Aktarım sunucusu duraklatıldı; kayıt ve aktarım bilgileri korunuyor",
                             retry_after=self._retry_delay(r, 300))
        if r.status_code in (408, 409, 429, 500, 502, 503, 504, 507):
            raise Retry(f"Aktarım sunucusu HTTP {r.status_code}", retry_after=self._retry_delay(r))
        if not 200 <= r.status_code < 300:
            raise Blocked(f"Aktarım sunucusu HTTP {r.status_code}; anahtar ve ayarları kontrol edin")
        try:
            return r.json()
        except (ValueError, TypeError):
            raise Retry("Aktarım sunucusunun JSON yanıtı eksik; durum yeniden sorgulanacak", retry_after=30) from None

    def match_stream(self, recording):
        streams = self.request("GET", "/api/streams")
        try:
            if not isinstance(streams, list) or len(streams) > 2000:
                raise ValueError
            candidates = []
            for stream in streams:
                if not isinstance(stream, dict) or not isinstance(stream["id"], str):
                    raise ValueError
                ended = stream["ended"]
                if ended is not None and (type(ended) not in (int, float) or not math.isfinite(ended)):
                    raise ValueError
                if (stream["channel"] == self.cfg["channel_slug"] and ended is not None
                        and abs(ended - recording["finished"]) <= self.cfg["match_window_seconds"]):
                    candidates.append(stream)
        except (KeyError, TypeError, ValueError):
            raise Retry("Sunucunun yayın listesi eksik; eşleştirme tekrar denenecek", retry_after=60) from None
        if len(candidates) == 1:
            return candidates[0]["id"]
        if self.cfg["recording_allow_unmatched"] and not candidates:
            return None
        raise Retry("Kayıt için tek bir tamamlanmış Kick yayını bekleniyor", retry_after=60)

    @staticmethod
    def _transfer(info, size, tid=None):
        if not isinstance(info, dict):
            raise Retry("Sunucunun aktarım durumu eksik", retry_after=30)
        identity, offset = info.get("id"), info.get("offset")
        if (not isinstance(identity, str) or not SHA.fullmatch(identity) or (tid and identity != tid)
                or type(info.get("size")) is not int or info["size"] != size
                or type(offset) is not int or not 0 <= offset <= size
                or info.get("state") not in ("receiving", "complete", "corrupt")):
            raise Blocked("Sunucu geçersiz aktarım kimliği/boyutu/konumu döndürdü")
        if info["state"] == "corrupt":
            raise Blocked("Sunucudaki aktarım bozuk; yönetici sıfırlamasından sonra tekrar deneyin")
        if info["state"] == "complete" and (offset != size or not isinstance(info.get("job_id"), str) or not info["job_id"]):
            raise Retry("Tamamlanan aktarımın iş kimliği eksik; durum yeniden sorgulanacak", retry_after=30)
        return info

    @staticmethod
    def _completion(info, tid):
        if (not isinstance(info, dict) or info.get("id") != tid or info.get("state") != "complete"
                or not isinstance(info.get("job_id"), str) or not info["job_id"]):
            raise Retry("Aktarım tamamlanma yanıtı eksik; sunucu durumu yeniden sorgulanacak", retry_after=30)
        return info

    def send(self, recording, spool):
        p = Path(recording["path"])
        before = p.stat()
        if before.st_size != recording["size"] or before.st_mtime_ns != recording["mtime_ns"]:
            raise Blocked("Kayıt kuyruktan sonra değişti; tamamlanmış dosyayı yeniden ekleyin")
        sid = recording["stream_id"] or self.match_stream(recording)
        sha = digest(p)
        after = p.stat()
        if (after.st_size, after.st_mtime_ns) != (before.st_size, before.st_mtime_ns):
            raise Blocked("Kayıt hâlâ değişiyor")
        info = self._transfer(self.request("POST", "/api/transfers", json={"size": before.st_size, "sha256": sha,
            "name": p.name, "stream_id": sid, "title": recording["title"]}), before.st_size)
        tid = info["id"]
        spool.update(recording["id"], transfer_id=tid, stream_id=sid)
        with p.open("rb") as f:
            while info["state"] != "complete" and info["offset"] < before.st_size:
                offset = info["offset"]
                if not 0 <= offset < before.st_size:
                    raise Blocked("Sunucu geçersiz aktarım konumu döndürdü")
                current = p.stat()
                if (current.st_size, current.st_mtime_ns) != (before.st_size, before.st_mtime_ns):
                    raise Blocked("Aktarım sırasında kaynak değişti")
                f.seek(offset)
                data = f.read(min(self.cfg["agent_chunk_bytes"], before.st_size - offset))
                if not data:
                    raise Blocked("Kaynak dosya beklenenden kısa")
                info = self._transfer(self.request("PUT", "/api/transfers/" + tid, data=data,
                    headers={"Content-Type": "application/octet-stream", "Upload-Offset": str(offset)}), before.st_size, tid)
                if info["offset"] < offset or info["offset"] > offset + len(data):
                    raise Blocked("Sunucu tutarsız aktarım onayı döndürdü")
                if info["offset"] == offset:
                    raise Retry("Aktarım ilerlemedi; sunucu konumu yeniden sorgulanacak", retry_after=30)
        after = p.stat()
        if (after.st_size, after.st_mtime_ns) != (before.st_size, before.st_mtime_ns):
            raise Blocked("Aktarım sırasında kaynak değişti")
        completed = self._completion(self.request("POST", "/api/transfers/" + tid + "/complete", json={}), tid)
        spool.update(recording["id"], state="sent", job_id=completed["job_id"], error=None)
        return completed["job_id"]


class OBSMonitor:
    """Never starts/stops a broadcast. Observe recording completion only."""

    def __init__(self, cfg, spool):
        self.cfg, self.spool = cfg, spool
        self.req = self.events = None
        self.observed = {}

    def _within_recordings(self, path):
        root = Path(self.cfg["recordings_dir"]).resolve()
        p = Path(path).resolve(strict=True)
        if not self.cfg["recordings_dir"] or not p.is_relative_to(root):
            raise ValueError("OBS output is outside recordings_dir")
        return p

    def on_record_state_changed(self, event):
        if event.output_state == "OBS_WEBSOCKET_OUTPUT_STOPPED" and event.output_path:
            try:
                self.spool.enqueue(self._within_recordings(event.output_path))
            except (OSError, ValueError):
                log.warning("OBS kaydı kuyruğa alınamadı; recordings_dir ayarını kontrol edin")

    def connect(self):
        import obsws_python as obs
        args = {"host": self.cfg["obs_host"], "port": self.cfg["obs_port"],
                "password": self.cfg["obs_password"], "timeout": 5}
        self.req = obs.ReqClient(**args)
        try:
            self.events = obs.EventClient(**args)
            self.events.callback.register(self.on_record_state_changed)
        except Exception:
            self.close()
            raise

    def scan(self):
        if not self.cfg["obs_enabled"]:
            return
        if self.req is None:
            self.connect()
        try:
            active = self.req.get_record_status().output_active
        except Exception:
            self.close()
            self.observed.clear()
            raise
        if active:
            self.observed.clear()
            return
        # Reconciliation after missed events/restart: OBS explicitly idle plus
        # unchanged size+mtime for a full settle window, not file age alone.
        root = Path(self.cfg["recordings_dir"])
        if not self.cfg["recordings_dir"] or not root.is_dir():
            raise ValueError("recordings_dir is unavailable")
        now = time.monotonic()
        seen = set()
        for p in root.iterdir():
            if not p.is_file() or p.suffix.lower() not in EXTENSIONS:
                continue
            p = self._within_recordings(p)
            seen.add(p)
            s = p.stat()
            signature = (s.st_size, s.st_mtime_ns)
            old = self.observed.get(p)
            if not old or old[0] != signature:
                self.observed[p] = (signature, now)
            elif s.st_size > 0 and now - old[1] >= self.cfg["recording_settle_seconds"]:
                self.spool.enqueue(p)
        self.observed = {p: v for p, v in self.observed.items() if p in seen}

    def close(self):
        for client in (self.events, self.req):
            if client is not None:
                try:
                    client.disconnect()
                except Exception:
                    pass
        self.req = self.events = None


def deliver_once(cfg, spool, client, *, db=None):
    try:
        require_active(cfg, db)
    except Paused:
        return False
    rows = spool.list(ready=True)
    if not rows:
        return False
    r = rows[0]
    # A stop event may reach us before filesystem metadata settles.
    if time.time() - r["finished"] < 2:
        return False
    try:
        client.send(r, spool)
    except Paused as exc:
        delay = getattr(exc, "retry_after", None)
        if type(delay) is int and delay > 0:
            spool.update(r["id"], next_at=time.time() + min(delay, 86400), error=str(exc))
        return False
    except Retry as exc:
        attempts = r["attempts"] + 1
        spool.update(r["id"], state="retry" if attempts < cfg["max_attempts"] else "blocked",
                     error=str(exc), attempts=attempts,
                     next_at=time.time() + max(exc.retry_after or 0, min(3600, 30 * 2 ** min(attempts, 8))))
    except (Blocked, OSError) as exc:
        spool.update(r["id"], state="blocked", error=str(exc) if isinstance(exc, Blocked) else type(exc).__name__)
    return True


def run_agent(cfg, stop, once=False, *, db=None):
    spool = Spool(cfg["data_dir"])
    client = AgentClient(cfg, db=db)
    monitor = OBSMonitor(cfg, spool)
    with WorkerLock(cfg["data_dir"], "agent.lock"):
        try:
            while not stop.is_set():
                try:
                    require_active(cfg, db)
                except Paused:
                    monitor.close()
                    if once:
                        return
                    stop.wait(5)
                    continue
                try:
                    monitor.scan()
                except Exception as exc:
                    log.warning("OBS bağlantısı: %s", type(exc).__name__)
                deliver_once(cfg, spool, client, db=db)
                if once:
                    return
                stop.wait(5)
        finally:
            monitor.close()
            client.http.close()
