"""Resumable, content-verified OBS-agent uploads to the processing host."""

import hashlib
import os
import re
import shutil
import threading
import time
from pathlib import Path

from .errors import Blocked

SHA = re.compile(r"^[a-f0-9]{64}$")


def digest(path):
    h = hashlib.sha256()
    with path.open("rb") as f:
        for block in iter(lambda: f.read(1024 * 1024), b""):
            h.update(block)
    return h.hexdigest()


class Transfers:
    def __init__(self, cfg, db):
        self.cfg, self.db = cfg, db
        self.root = (Path(cfg["data_dir"]) / "intake").resolve()
        self.root.mkdir(parents=True, exist_ok=True)
        self.lock = threading.Lock()

    def _row(self, tid):
        if not isinstance(tid, str) or not SHA.fullmatch(tid):
            raise KeyError(tid)
        with self.db.conn() as c:
            row = c.execute("SELECT * FROM transfers WHERE id=?", (tid,)).fetchone()
        if not row:
            raise KeyError(tid)
        return dict(row)

    def _paths(self, row):
        part = self.root / (row["id"] + ".part")
        final = self.root / (row["id"] + Path(row["name"]).suffix.lower())
        if any(p.is_symlink() or p.resolve().parent != self.root for p in (part, final)):
            raise Blocked("Aktarım yolu veri klasörünün dışına yönlendirilemez")
        return part, final

    def _space(self, needed):
        if shutil.disk_usage(self.root).free < needed + self.cfg["minimum_free_gb"] * 1e9:
            raise Blocked("Aktarım sunucusunda yeterli boş disk yok")

    def create(self, spec):
        if not isinstance(spec, dict):
            raise ValueError("Transfer specification must be an object")
        size, sha = spec.get("size"), spec.get("sha256", "")
        name, sid = spec.get("name", "recording.mkv"), spec.get("stream_id")
        if (type(size) is not int or not 0 < size <= self.cfg["max_transfer_bytes"]
                or not isinstance(sha, str) or not SHA.fullmatch(sha)):
            raise ValueError("Invalid size or SHA256")
        if not isinstance(name, str) or len(name) > 240 or any(x in name for x in ("/", "\\", "\x00", ":")):
            raise ValueError("Invalid recording basename")
        if Path(name).suffix.lower() not in (".mp4", ".mkv", ".mov", ".flv", ".ts"):
            raise ValueError("Unsupported recording extension")
        if sid is not None:
            if not isinstance(sid, str):
                raise ValueError("Invalid stream ID")
            stream = self.db.stream(sid)
            if not stream or stream["ended"] is None:
                raise ValueError("Unknown finished stream")
            title = stream["title"] or "FiveM RP"
        else:
            if not self.cfg.get("recording_allow_unmatched"):
                raise ValueError("Recording must match a completed Kick stream")
            title = str(spec.get("title") or "FiveM RP")[:100]
        tid = hashlib.sha256((str(sid) + ":" + sha).encode()).hexdigest()
        with self.lock, self.db.conn() as c:
            c.execute("BEGIN IMMEDIATE")
            old = c.execute("SELECT * FROM transfers WHERE id=?", (tid,)).fetchone()
            if old:
                if old["size"] != size or old["sha"] != sha:
                    raise ValueError("Transfer identity changed")
            else:
                pending = c.execute("SELECT COUNT(*) AS n,COALESCE(SUM(size-offset),0) AS reserved FROM transfers WHERE state='receiving'").fetchone()
                if pending["n"] >= self.cfg["max_pending_transfers"]:
                    raise Blocked("Aktarım kuyruğu dolu")
                self._space(size + pending["reserved"])
                now = time.time()
                c.execute("""INSERT INTO transfers(id,name,size,sha,stream_id,title,created,updated)
                    VALUES(?,?,?,?,?,?,?,?)""", (tid, name, size, sha, sid, title, now, now))
        return self.status(tid)

    def status(self, tid):
        with self.lock:
            row = self._row(tid)
            part, final = self._paths(row)
            if row["state"] == "receiving":
                actual = part.stat().st_size if part.exists() else (final.stat().st_size if final.exists() else 0)
                if actual > row["size"]:
                    raise Blocked("Aktarım boyutu beklenen sınırı aşıyor")
                if actual != row["offset"]:
                    # File fsync happens before DB update; resume at durable file length.
                    with self.db.conn() as c:
                        c.execute("UPDATE transfers SET offset=? WHERE id=?", (actual, tid))
                    row["offset"] = actual
            return {k: row[k] for k in ("id", "size", "offset", "state", "job_id")}

    def append(self, tid, start, block):
        if (type(start) is not int or not isinstance(block, (bytes, bytearray, memoryview))
                or not block or len(block) > 16 * 1024 * 1024):
            raise ValueError("Invalid chunk size")
        with self.lock:
            row = self._row(tid)
            if row["state"] != "receiving":
                raise ValueError("Transfer already finished")
            part, final = self._paths(row)
            if final.exists():
                raise ValueError("Final file exists; complete the transfer to reconcile its state")
            actual = part.stat().st_size if part.exists() else 0
            if start != actual or actual + len(block) > row["size"]:
                raise ValueError("Offset mismatch; query transfer status")
            self._space(len(block))
            with part.open("ab") as f:
                f.write(block)
                f.flush()
                os.fsync(f.fileno())
            with self.db.conn() as c:
                c.execute("UPDATE transfers SET offset=?,updated=? WHERE id=?", (actual + len(block), time.time(), tid))
        return self.status(tid)

    def complete(self, tid):
        with self.lock:
            row = self._row(tid)
            if row["state"] == "complete":
                return {"id": tid, "job_id": row["job_id"], "state": "complete"}
            if row["state"] != "receiving":
                raise Blocked("Bozuk aktarım yönetici tarafından sıfırlanmalı")
            part, final = self._paths(row)
            path = part if part.exists() else final
            if not path.exists() or path.stat().st_size != row["size"]:
                raise ValueError("Recording transfer is incomplete")
            if digest(path) != row["sha"]:
                with self.db.conn() as c:
                    c.execute("UPDATE transfers SET state='corrupt' WHERE id=?", (tid,))
                raise Blocked("SHA256 doğrulaması başarısız; aktarımı yeniden oluşturun")
            if path == part:
                part.replace(final)
            jid = self.db.enqueue_file(final, row["title"], row["stream_id"], "sha256:" + row["sha"])
            with self.db.conn() as c:
                c.execute("UPDATE transfers SET state='complete',job_id=?,offset=size,updated=? WHERE id=?",
                          (jid, time.time(), tid))
            return {"id": tid, "job_id": jid, "state": "complete"}

    def reset(self, tid):
        """Explicit operator action: discard only an unfinished .part file.

        Never reset a completed transfer, nor a renamed final file that may
        already belong to a queued job after a crash. Such a file must be
        reconciled through complete(), keeping the original recording intact.
        """
        with self.lock:
            row = self._row(tid)
            if row["state"] not in ("receiving", "corrupt"):
                raise Blocked("Tamamlanmış aktarım sıfırlanamaz")
            part, final = self._paths(row)
            if final.exists():
                raise Blocked("Son dosya mevcut; aktarımı tamamlayarak durumunu uzlaştırın")
            actual = part.stat().st_size if part.exists() else 0
            with self.db.conn() as c:
                c.execute("BEGIN IMMEDIATE")
                pending = c.execute("""SELECT COUNT(*) AS n,COALESCE(SUM(size-offset),0) AS reserved
                    FROM transfers WHERE state='receiving' AND id!=?""", (tid,)).fetchone()
                if pending["n"] >= self.cfg["max_pending_transfers"]:
                    raise Blocked("Aktarım kuyruğu dolu")
                available_after_reset = shutil.disk_usage(self.root).free + actual
                needed = row["size"] + pending["reserved"] + self.cfg["minimum_free_gb"] * 1e9
                if available_after_reset < needed:
                    raise Blocked("Aktarımı yeniden başlatmak için yeterli boş disk yok")
                with part.open("wb") as handle:
                    handle.flush()
                    os.fsync(handle.fileno())
                c.execute("UPDATE transfers SET state='receiving',offset=0,job_id=NULL,updated=? WHERE id=?",
                          (time.time(), tid))
        return self.status(tid)
