"""Durable single-worker queue with transactional transitions and source deduplication."""

import hashlib
import json
import sqlite3
import time
from contextlib import contextmanager
from datetime import datetime
from pathlib import Path

from .errors import Blocked, Retry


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

    def recover(self):
        """Only call while holding WorkerLock for this data directory."""
        with self.conn() as c:
            c.execute("UPDATE jobs SET state='retry',next_at=0 WHERE state='running'")

    def finish(self, jid, state, error=None, result=None, delay=0, expected_states=None):
        with self.conn() as c:
            sql = "UPDATE jobs SET state=?,error=?,result=COALESCE(?,result),next_at=?,updated=?,wait_info=NULL WHERE id=?"
            params = (state, error, _json(result) if result is not None else None, time.time() + delay, time.time(), jid)
            if expected_states:
                sql += " AND state IN (" + ",".join("?" for _ in expected_states) + ")"
                params += tuple(expected_states)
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
        d = dict(row)
        for key in ("result", "review", "wait_info"):
            d[key] = json.loads(d[key]) if d[key] else None
        if public:
            for key in ("source", "fingerprint", "source_signature"):
                d.pop(key, None)
        return d

    def list(self):
        with self.conn() as c:
            rows = c.execute("SELECT id FROM jobs ORDER BY created DESC LIMIT 200").fetchall()
        return [self.get(r["id"], public=True) for r in rows]

    def counts(self):
        with self.conn() as c:
            return {r["state"]: r["n"] for r in c.execute("SELECT state,COUNT(*) AS n FROM jobs GROUP BY state")}

    def due_processing(self, limit=100):
        with self.conn() as c:
            rows = c.execute("""SELECT id FROM jobs WHERE state IN ('uploaded','processing')
                AND next_at<=? ORDER BY next_at,created LIMIT ?""", (time.time(), limit)).fetchall()
        return [self.get(r["id"], public=True) for r in rows]

    def logs(self, jid):
        with self.conn() as c:
            rows = c.execute("SELECT at,stage,message FROM job_logs WHERE job_id=? ORDER BY id DESC LIMIT 100", (jid,)).fetchall()
            return [dict(r) for r in reversed(rows)]

    def retry(self, jid, upload=False):
        with self.conn() as c:
            c.execute("BEGIN IMMEDIATE")
            row = c.execute("SELECT * FROM jobs WHERE id=?", (jid,)).fetchone()
            if not row:
                raise KeyError(jid)
            allowed = ("prepared", "uploaded", "processing", "completed") if upload else ("blocked", "failed", "prepared", "waiting_space")
            if row["state"] not in allowed:
                raise ValueError("İş bu durumda tekrar başlatılamaz")
            mode = "upload" if upload else row["mode"]
            c.execute("UPDATE jobs SET state='queued',stage='queued',mode=?,attempts=0,next_at=0,error=NULL,wait_info=NULL,updated=? WHERE id=?",
                      (mode, time.time(), jid))

    def review(self, jid, title, description, approved_shorts):
        if (not isinstance(title, str) or not isinstance(description, str)
                or not isinstance(approved_shorts, list)
                or any(not isinstance(name, str) for name in approved_shorts)):
            raise ValueError("Başlık ve açıklama metin, Shorts seçimi dosya adları listesi olmalı")
        with self.conn() as c:
            c.execute("BEGIN IMMEDIATE")
            row = c.execute("SELECT state,result,review,title FROM jobs WHERE id=?", (jid,)).fetchone()
            if not row:
                raise KeyError(jid)
            if row["state"] not in ("prepared", "uploaded", "processing", "completed"):
                raise ValueError("İş şu anda düzenlenemez")
            result = json.loads(row["result"] or "{}")
            if row["state"] != "prepared":
                old = json.loads(row["review"] or "{}")
                if title != old.get("title", row["title"]) or description != old.get("description", result.get("description", "")):
                    raise ValueError("Yüklenmiş VOD başlığı/açıklaması burada değiştirilemez; yalnızca Shorts seçimi kaydedilebilir")
            if not set(approved_shorts) <= set(result.get("shorts", [])):
                raise ValueError("Bilinmeyen Shorts dosyası")
            title = " ".join(title.split()).strip()
            if not 1 <= len(title) <= 100 or "<" in title or ">" in title:
                raise ValueError("Başlık 1–100 karakter olmalı")
            if len(description.encode("utf-8")) > 4900:
                raise ValueError("Açıklama çok uzun")
            review = {"title": title, "description": description,
                      "approved_shorts": sorted(set(approved_shorts)), "at": time.time()}
            c.execute("UPDATE jobs SET review=?,title=?,updated=? WHERE id=?", (_json(review), title, time.time(), jid))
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
