"""Durable single-worker queue with transactional transitions and source deduplication."""

import hashlib
import json
import math
import re
import sqlite3
import stat
import time
from contextlib import contextmanager
from datetime import datetime
from pathlib import Path

from .errors import Blocked, Retry
from .runtime import paused_in_connection

_UNSET = object()


def epoch(value):
    stamp = datetime.fromisoformat(value.replace("Z", "+00:00"))
    if stamp.tzinfo is None:
        raise ValueError("Timestamp must include a timezone")
    return stamp.timestamp()


def _json(value):
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"))


class DB:
    def __init__(self, root):
        self.root = Path(root)
        self.root.mkdir(parents=True, exist_ok=True)
        self.path = self.root / "queue.sqlite"
        self._check_database_files()
        with self.conn() as c:
            c.executescript("""
                PRAGMA journal_mode=WAL;
                CREATE TABLE IF NOT EXISTS streams(id TEXT PRIMARY KEY, channel TEXT,
                    title TEXT, started REAL, ended REAL);
                CREATE TABLE IF NOT EXISTS events(id TEXT PRIMARY KEY, received REAL);
                CREATE TABLE IF NOT EXISTS jobs(id TEXT PRIMARY KEY, source TEXT NOT NULL,
                    kind TEXT NOT NULL, title TEXT NOT NULL, stream_id TEXT UNIQUE,
                    state TEXT NOT NULL DEFAULT 'queued', attempts INTEGER DEFAULT 0,
                    next_at REAL DEFAULT 0, error TEXT, created REAL NOT NULL,
                    updated REAL NOT NULL, result TEXT, fingerprint TEXT UNIQUE);
                CREATE TABLE IF NOT EXISTS uploads(id TEXT PRIMARY KEY, uri TEXT,
                    video_id TEXT, size INTEGER, sha TEXT, state TEXT);
                CREATE TABLE IF NOT EXISTS job_logs(id INTEGER PRIMARY KEY AUTOINCREMENT,
                    job_id TEXT, at REAL, stage TEXT, message TEXT);
                CREATE TABLE IF NOT EXISTS sources(fingerprint TEXT PRIMARY KEY,
                    job_id TEXT, source TEXT, kind TEXT, created REAL);
                CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY, value TEXT);
                CREATE TABLE IF NOT EXISTS transfers(id TEXT PRIMARY KEY, name TEXT,
                    size INTEGER, sha TEXT, stream_id TEXT, title TEXT, offset INTEGER DEFAULT 0,
                    state TEXT DEFAULT 'receiving', job_id TEXT, created REAL, updated REAL);
            """)
            columns = {row[1] for row in c.execute("PRAGMA table_info(jobs)")}
            for name, spec in (("mode", "TEXT DEFAULT 'prepare'"),
                               ("stage", "TEXT DEFAULT 'queued'"),
                               ("review", "TEXT"), ("source_signature", "TEXT"), ("wait_info", "TEXT")):
                if name not in columns:
                    c.execute(f"ALTER TABLE jobs ADD COLUMN {name} {spec}")
            c.execute("CREATE INDEX IF NOT EXISTS ready_jobs ON jobs(state,next_at,created)")
            c.execute("CREATE INDEX IF NOT EXISTS job_log_order ON job_logs(job_id,id)")

    @contextmanager
    def conn(self):
        self._check_database_files()
        c = sqlite3.connect(self.path, timeout=30)
        c.row_factory = sqlite3.Row
        c.execute("PRAGMA busy_timeout=30000")
        try:
            yield c
            c.commit()
        except BaseException:
            c.rollback()
            raise
        finally:
            c.close()

    def _check_database_files(self):
        """Never let a profile reach another database through a file alias."""
        root = self.root.lstat()
        if (not stat.S_ISDIR(root.st_mode) or stat.S_ISLNK(root.st_mode)
                or getattr(root, "st_file_attributes", 0) & 0x400):
            raise Blocked("Veri klasörü normal bir klasör olmalı; dosya bağlantısı kullanılamaz")
        for suffix in ("", "-wal", "-shm", "-journal"):
            path = self.root / ("queue.sqlite" + suffix)
            try:
                info = path.lstat()
            except FileNotFoundError:
                continue
            if (not stat.S_ISREG(info.st_mode) or stat.S_ISLNK(info.st_mode)
                    or info.st_nlink != 1 or getattr(info, "st_file_attributes", 0) & 0x400):
                raise Blocked("Veritabanı ve yan dosyaları bağlantı olamaz; ayrı gerçek dosyalar gerekli")

    def event(self, event_id, payload):
        b = payload["broadcaster"]
        start = epoch(payload["started_at"])
        end = epoch(payload["ended_at"]) if payload.get("ended_at") else None
        if end is not None and end < start:
            raise ValueError("Stream end precedes start")
        sid = str(b["user_id"]) + ":" + str(int(start))
        title = (payload.get("title") or "").strip()[:100]
        with self.conn() as c:
            c.execute("BEGIN IMMEDIATE")
            if not c.execute("INSERT OR IGNORE INTO events VALUES (?,?)", (event_id, time.time())).rowcount:
                return sid
            c.execute("""INSERT INTO streams VALUES (?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET
                ended=COALESCE(excluded.ended,streams.ended),
                title=CASE WHEN excluded.title!='' THEN excluded.title ELSE streams.title END""",
                (sid, b["channel_slug"], title, start, end))
        return sid

    def match(self, channel, finished, window):
        with self.conn() as c:
            rows = c.execute("SELECT * FROM streams WHERE channel=? AND ended BETWEEN ? AND ?",
                             (channel, finished - window, finished + window)).fetchall()
            return dict(rows[0]) if len(rows) == 1 else None

    def stream(self, sid):
        with self.conn() as c:
            row = c.execute("SELECT * FROM streams WHERE id=?", (sid,)).fetchone()
            return dict(row) if row else None

    def streams(self):
        with self.conn() as c:
            return [dict(r) for r in c.execute("SELECT * FROM streams ORDER BY started DESC LIMIT 200")]

    def enqueue(self, source, kind, title, stream_id=None, fingerprint=None, *, with_status=False):
        if kind not in ("file", "vod", "kick_vod"):
            raise ValueError("Unsupported source kind")
        fp = fingerprint or source
        jid = hashlib.sha256(fp.encode()).hexdigest()[:24]
        now = time.time()
        title = " ".join(title.split()).replace("<", "").replace(">", "")[:100] or "FiveM RP"
        with self.conn() as c:
            c.execute("BEGIN IMMEDIATE")
            if kind == "file":
                from .storage import assert_source_allowed
                assert_source_allowed(c, self.root, source)
            existing = c.execute("""SELECT j.* FROM jobs j WHERE j.fingerprint=? OR j.stream_id=?
                OR j.id IN (SELECT job_id FROM sources WHERE fingerprint=?)""", (fp, stream_id, fp)).fetchone()
            if existing:
                jid = existing["id"]
                if kind == "file" and existing["kind"] in ("vod", "kick_vod") and existing["state"] == "running":
                    raise Retry("VOD işi çalışıyor; yerel kayıt tamamlanma bildirimi yeniden denenecek", retry_after=60)
                known_source = c.execute("SELECT 1 FROM sources WHERE fingerprint=? AND job_id=?", (fp, jid)).fetchone()
                if (existing["kind"] == "file" and kind == "file"
                        and existing["fingerprint"] != fp and not known_source):
                    raise Blocked("Aynı yayına farklı bir kayıt zaten bağlı; bölünmüş/alternatif kayıtları birleştirin veya ayrı iş açın")
                c.execute("INSERT OR IGNORE INTO sources VALUES(?,?,?,?,?)", (fp, jid, source, kind, now))
                # A validated local recording can replace a failed remote-source job only
                # before it has produced files or created a YouTube upload session.
                can_replace = (kind == "file" and existing["kind"] in ("vod", "kick_vod")
                               and existing["state"] in ("queued", "retry", "blocked", "failed")
                               and not existing["result"]
                               and not c.execute("SELECT 1 FROM uploads WHERE id LIKE ? LIMIT 1", (jid + ":%",)).fetchone())
                if can_replace:
                    c.execute("UPDATE jobs SET source=?,kind='file',state='queued',stage='queued',source_signature=NULL,attempts=0,error=NULL,next_at=0,updated=? WHERE id=?",
                              (source, now, jid))
                return (jid, False) if with_status else jid
            c.execute("""INSERT INTO jobs(id,source,kind,title,stream_id,created,updated,fingerprint)
                VALUES(?,?,?,?,?,?,?,?)""", (jid, source, kind, title, stream_id, now, now, fp))
            c.execute("INSERT OR IGNORE INTO sources VALUES(?,?,?,?,?)", (fp, jid, source, kind, now))
            c.execute("INSERT INTO job_logs(job_id,at,stage,message) VALUES(?,?,?,?)",
                      (jid, now, "queued", "Kaynak kuyruğa alındı"))
        return (jid, True) if with_status else jid

    def enqueue_file(self, path, title, stream_id=None, fingerprint=None):
        p = Path(path).resolve(strict=True)
        if not p.is_file():
            raise ValueError("Source is not a file")
        s = p.stat()
        fp = fingerprint or f"{p}|{s.st_size}|{s.st_mtime_ns}"
        return self.enqueue(str(p), "file", title, stream_id, fp)

    def claim(self):
        with self.conn() as c:
            c.execute("BEGIN IMMEDIATE")
            if paused_in_connection(c):
                return None
            row = c.execute("""SELECT * FROM jobs WHERE state IN ('queued','retry')
                AND next_at<=? ORDER BY created LIMIT 1""", (time.time(),)).fetchone()
            if not row:
                return None
            c.execute("UPDATE jobs SET state='running',attempts=attempts+1,updated=? WHERE id=?",
                      (time.time(), row["id"]))
            d = dict(row)
            d["attempts"] += 1
            d["state"] = "running"
            return d

    def defer_paused(self, jid):
        """Release a claimed job at a pause checkpoint without spending a retry."""
        with self.conn() as c:
            c.execute("BEGIN IMMEDIATE")
            now = time.time()
            changed = c.execute("""UPDATE jobs SET state='queued',stage='queued',error=NULL,next_at=0,
                attempts=MAX(0,attempts-1),updated=? WHERE id=? AND state='running'""", (now, jid)).rowcount
            if not changed:
                return False
            c.execute("INSERT INTO job_logs(job_id,at,stage,message) VALUES(?,?,?,?)",
                      (jid, now, "paused", "İşlem duraklatıldı; iş ve hazırlanmış sonuçlar korundu"))
        return True

    def recover(self):
        """Only call while holding WorkerLock for this data directory."""
        with self.conn() as c:
            c.execute("UPDATE jobs SET state='retry',next_at=0 WHERE state='running'")

    def finish(self, jid, state, error=None, result=None, delay=0, expected_states=None, expected_snapshot=None):
        """Commit a terminal/poll result only while its optional snapshot is current.

        Polling runs independently of uploads. State alone is insufficient:
        a requeued job can return to 'uploaded' with additional videos before
        an older status response arrives. Compare the exact stored JSON too,
        without assuming that existing/direct-SQL writers use our formatting.
        """
        with self.conn() as c:
            sql = "UPDATE jobs SET state=?,error=?,result=COALESCE(?,result),next_at=?,updated=?,wait_info=NULL WHERE id=?"
            params = (state, error, _json(result) if result is not None else None, time.time() + delay, time.time(), jid)
            if expected_states:
                sql += " AND state IN (" + ",".join("?" for _ in expected_states) + ")"
                params += tuple(expected_states)
            if expected_snapshot is not None:
                if not isinstance(expected_snapshot, dict) or set(expected_snapshot) != {"state", "result", "review"}:
                    raise ValueError("Invalid processing snapshot")
                sql += " AND state IS ? AND result IS ? AND review IS ?"
                params += tuple(expected_snapshot[key] for key in ("state", "result", "review"))
            if not c.execute(sql, params).rowcount:
                return False
            c.execute("INSERT INTO job_logs(job_id,at,stage,message) VALUES(?,?,?,?)",
                      (jid, time.time(), state, (error or state)[:500]))
        return True

    def wait_for_space(self, jid, required_bytes, free_bytes, *, reserve_bytes=0, retry_after=300):
        """Storage waits preserve the current phase and never spend a network retry."""
        for value in (required_bytes, free_bytes, reserve_bytes):
            if type(value) is not int or value < 0:
                raise ValueError("Storage quantities must be nonnegative integer bytes")
        if type(retry_after) is not int or not 1 <= retry_after <= 86400:
            raise ValueError("Storage retry interval is invalid")
        now = time.time()
        with self.conn() as c:
            c.execute("BEGIN IMMEDIATE")
            row = c.execute("SELECT state,wait_info FROM jobs WHERE id=?", (jid,)).fetchone()
            if not row:
                raise KeyError(jid)
            if row["state"] != "running":
                return False
            old = json.loads(row["wait_info"] or "{}")
            info = {"required_bytes": required_bytes, "free_bytes": free_bytes, "reserve_bytes": reserve_bytes,
                    "retry_after": retry_after, "waiting_since": old.get("waiting_since", now)}
            message = (f"Disk alanı bekleniyor: {required_bytes / 1e9:.2f} GB gerekli, "
                       f"{free_bytes / 1e9:.2f} GB boş. Yeterli alan olduğunda otomatik devam edecek.")
            c.execute("""UPDATE jobs SET state='waiting_space',stage='waiting_space',error=?,wait_info=?,
                attempts=MAX(0,attempts-1),next_at=?,updated=? WHERE id=?""",
                (message, _json(info), now + retry_after, now, jid))
            c.execute("INSERT INTO job_logs(job_id,at,stage,message) VALUES(?,?,?,?)",
                      (jid, now, "waiting_space", message))
        return True

    def resume_space(self, free_bytes, now=None):
        """Requeue only due storage waits whose recorded free-space need is met."""
        if type(free_bytes) is not int or free_bytes < 0:
            raise ValueError("Free space must be nonnegative integer bytes")
        now = time.time() if now is None else now
        resumed = []
        with self.conn() as c:
            c.execute("BEGIN IMMEDIATE")
            if paused_in_connection(c):
                return resumed
            rows = c.execute("SELECT id,wait_info FROM jobs WHERE state='waiting_space' AND next_at<=?", (now,)).fetchall()
            for row in rows:
                try:
                    info = json.loads(row["wait_info"] or "{}")
                    required, delay = info["required_bytes"], info.get("retry_after", 300)
                    if type(required) is not int or required < 0 or type(delay) is not int or not 1 <= delay <= 86400:
                        raise ValueError
                except (ValueError, TypeError, KeyError):
                    c.execute("UPDATE jobs SET state='blocked',error=?,updated=? WHERE id=?",
                              ("Disk bekleme kaydı geçersiz; işi inceleyip yeniden deneyin", now, row["id"]))
                    continue
                if free_bytes >= required:
                    c.execute("UPDATE jobs SET state='queued',stage='queued',error=NULL,next_at=0,updated=? WHERE id=?",
                              (now, row["id"]))
                    c.execute("INSERT INTO job_logs(job_id,at,stage,message) VALUES(?,?,?,?)",
                              (row["id"], now, "queued", "Yeterli disk alanı bulundu; iş otomatik sıraya alındı"))
                    resumed.append(row["id"])
                else:
                    info["free_bytes"] = free_bytes
                    message = (f"Disk alanı bekleniyor: {required / 1e9:.2f} GB gerekli, "
                               f"{free_bytes / 1e9:.2f} GB boş. Otomatik kontrol sürecek.")
                    c.execute("UPDATE jobs SET wait_info=?,error=?,next_at=?,updated=? WHERE id=?",
                              (_json(info), message, now + delay, now, row["id"]))
        return resumed

    def progress(self, jid, stage, result=None, message=None):
        with self.conn() as c:
            c.execute("UPDATE jobs SET stage=?,result=COALESCE(?,result),updated=? WHERE id=?",
                      (stage, _json(result) if result is not None else None, time.time(), jid))
            c.execute("INSERT INTO job_logs(job_id,at,stage,message) VALUES(?,?,?,?)",
                      (jid, time.time(), stage, (message or stage)[:500]))

    def get(self, jid, public=False):
        with self.conn() as c:
            row = c.execute("SELECT * FROM jobs WHERE id=?", (jid,)).fetchone()
        if not row:
            return None
        return self._decoded_job(row, public=public)

    def _decoded_job(self, row, public=False):
        d = dict(row)
        for key in ("result", "review", "wait_info"):
            d[key] = json.loads(d[key]) if d[key] else None
        if public:
            for key in ("source", "fingerprint", "source_signature"):
                d.pop(key, None)
            d["metadata_locked"] = self.metadata_locked(d["id"])
            from .storage import retirement
            d["local_retirement"] = retirement(self, d["id"])
        return d

    @staticmethod
    def _metadata_locked(connection, jid, row):
        result = json.loads(row["result"] or "{}")
        return (row["state"] in ("uploaded", "processing", "completed")
                or bool(result.get("videos"))
                or connection.execute("SELECT 1 FROM uploads WHERE substr(id,1,?)=? LIMIT 1",
                                      (len(jid) + 1, jid + ":")).fetchone() is not None)

    def metadata_locked(self, jid):
        """Remote initialization freezes metadata, including ambiguous outcomes."""
        with self.conn() as connection:
            row = connection.execute("SELECT state,result FROM jobs WHERE id=?", (jid,)).fetchone()
            if row is None:
                raise KeyError(jid)
            return self._metadata_locked(connection, jid, row)

    def defer_source(self, jid, message, retry_after=300):
        """Archive finalization is waiting, not a failed transfer attempt."""
        if not (type(retry_after) is int and retry_after > 0
                or type(retry_after) is float and math.isfinite(retry_after) and retry_after > 0):
            retry_after = 300
        delay = min(86400, max(10, retry_after))
        with self.conn() as connection:
            connection.execute("BEGIN IMMEDIATE")
            now = time.time()
            connection.execute("""UPDATE jobs SET state='retry',stage='waiting_source',error=?,
                attempts=MAX(0,attempts-1),next_at=?,updated=? WHERE id=? AND state='running'""",
                               (str(message)[:500], now + delay, now, jid))

    def list(self):
        with self.conn() as c:
            rows = c.execute("SELECT id FROM jobs ORDER BY created DESC LIMIT 200").fetchall()
        return [self.get(r["id"], public=True) for r in rows]

    def counts(self):
        with self.conn() as c:
            return {r["state"]: r["n"] for r in c.execute("SELECT state,COUNT(*) AS n FROM jobs GROUP BY state")}

    def due_processing(self, limit=100):
        with self.conn() as c:
            rows = c.execute("""SELECT * FROM jobs WHERE state IN ('uploaded','processing')
                AND next_at<=? ORDER BY next_at,created LIMIT ?""", (time.time(), limit)).fetchall()
        jobs = []
        for row in rows:
            job = self._decoded_job(row, public=True)
            # Internal only: get()/list() and their public API payloads never
            # expose this token. Snapshot and decoded result share one SQL read.
            job["_processing_snapshot"] = {key: row[key] for key in ("state", "result", "review")}
            jobs.append(job)
        return jobs

    def logs(self, jid):
        with self.conn() as c:
            rows = c.execute("SELECT at,stage,message FROM job_logs WHERE job_id=? ORDER BY id DESC LIMIT 100", (jid,)).fetchall()
            return [dict(r) for r in reversed(rows)]

    def retry(self, jid, upload=False):
        with self.conn() as c:
            c.execute("BEGIN IMMEDIATE")
            from .storage import assert_retry_allowed
            assert_retry_allowed(c, jid)
            row = c.execute("SELECT * FROM jobs WHERE id=?", (jid,)).fetchone()
            if not row:
                raise KeyError(jid)
            allowed = ("prepared", "uploaded", "processing", "completed") if upload else ("blocked", "failed", "prepared", "waiting_space")
            if row["state"] not in allowed:
                raise ValueError("İş bu durumda tekrar başlatılamaz")
            mode = "upload" if upload else row["mode"]
            c.execute("UPDATE jobs SET state='queued',stage='queued',mode=?,attempts=0,next_at=0,error=NULL,wait_info=NULL,updated=? WHERE id=?",
                      (mode, time.time(), jid))

    def review(self, jid, title=_UNSET, description=_UNSET, approved_shorts=_UNSET, thumbnail_asset=_UNSET):
        """Merge only supplied fields while holding the write transaction.

        Missing title/description overrides stay absent on a first partial
        review: a cover or Shorts choice must not pin a stale source title or
        replace the resolved publication profile's title and description.
        """
        if (title is not _UNSET and not isinstance(title, str)
                or description is not _UNSET and not isinstance(description, str)
                or approved_shorts is not _UNSET and (not isinstance(approved_shorts, list)
                    or any(not isinstance(name, str) for name in approved_shorts))):
            raise ValueError("Başlık ve açıklama metin, Shorts seçimi dosya adları listesi olmalı")
        if thumbnail_asset is not _UNSET and thumbnail_asset is not None and (
                not isinstance(thumbnail_asset, str) or not re.fullmatch(r"[a-f0-9]{64}\.(?:jpg|png)", thumbnail_asset)):
            raise ValueError("Kapak için kayıtlı bir görsel kimliği gerekli")
        if title is not _UNSET:
            title = " ".join(title.split()).strip()
            if not 1 <= len(title) <= 100 or "<" in title or ">" in title or any(ord(char) < 32 for char in title):
                raise ValueError("Başlık 1–100 karakter olmalı; açı parantezi veya kontrol karakteri içeremez")
            try:
                title.encode("utf-8")
            except UnicodeError:
                raise ValueError("Başlık metni geçersiz") from None
        if description is not _UNSET and len(description.encode("utf-8")) > 4900:
            raise ValueError("Açıklama çok uzun")
        with self.conn() as c:
            c.execute("BEGIN IMMEDIATE")
            row = c.execute("SELECT state,result,review,title FROM jobs WHERE id=?", (jid,)).fetchone()
            if not row:
                raise KeyError(jid)
            from .storage import assert_retry_allowed
            assert_retry_allowed(c, jid)
            if row["state"] not in ("queued", "retry", "waiting_space", "blocked", "failed", "prepared", "uploaded", "processing", "completed"):
                raise ValueError("İş şu anda düzenlenemez")
            result = json.loads(row["result"] or "{}")
            old = json.loads(row["review"] or "{}")
            if not isinstance(old, dict):
                raise ValueError("Mevcut inceleme kaydı geçersiz; kaydı kontrol edin")
            snapshot = result.get("publication") or {}
            if self._metadata_locked(c, jid, row):
                previous_title = old.get("title", snapshot.get("title", row["title"]))
                previous_description = old.get("description", snapshot.get("description", result.get("description", "")))
                changed_cover = thumbnail_asset is not _UNSET and thumbnail_asset != old.get("thumbnail_asset", _UNSET)
                if (title is not _UNSET and title != previous_title
                        or description is not _UNSET and description != previous_description or changed_cover):
                    raise ValueError("Yükleme başlamış işin başlığı/açıklaması/kapağı burada değiştirilemez; yalnızca Shorts seçimi kaydedilebilir")
            selected = old.get("approved_shorts", []) if approved_shorts is _UNSET else approved_shorts
            if (not isinstance(selected, list) or any(not isinstance(name, str) for name in selected)
                    or not set(selected) <= set(result.get("shorts", []))):
                raise ValueError("Bilinmeyen Shorts dosyası")
            review = dict(old, approved_shorts=sorted(set(selected)), at=time.time())
            if title is not _UNSET:
                review["title"] = title
            if description is not _UNSET:
                review["description"] = description
            if thumbnail_asset is not _UNSET:
                review["thumbnail_asset"] = thumbnail_asset
            c.execute("UPDATE jobs SET review=?,title=?,updated=? WHERE id=?",
                      (_json(review), row["title"] if title is _UNSET else title, time.time(), jid))
        return review

    def upload(self, uid):
        with self.conn() as c:
            r = c.execute("SELECT * FROM uploads WHERE id=?", (uid,)).fetchone()
            return dict(r) if r else None

    def save_upload(self, uid, uri, vid, size, sha, state):
        with self.conn() as c:
            c.execute("INSERT OR REPLACE INTO uploads VALUES(?,?,?,?,?,?)", (uid, uri, vid, size, sha, state))

    def setting(self, key, value=None):
        with self.conn() as c:
            if value is not None:
                c.execute("INSERT OR REPLACE INTO settings VALUES(?,?)", (key, _json(value)))
                return value
            r = c.execute("SELECT value FROM settings WHERE key=?", (key,)).fetchone()
            return json.loads(r["value"]) if r else None
