"""Bounded disk inventory and explicit, fail-closed retirement of uploaded copies.

Original/downloaded sources and all durable metadata are outside the deletion
allowlist.  A plan is a short-lived server-side snapshot, not a list of paths
supplied by a client.  See docs/STORAGE.md for the worker/retry lock contract.
"""

from __future__ import annotations

import hashlib
import json
import math
import os
import re
import secrets
import shutil
import stat
import threading
import time
from contextlib import contextmanager
from pathlib import Path

from .locking import WorkerLock

POLICY_KEY = "storage.policy"
PLAN_PREFIX = "storage.plan:"
RETIRED_PREFIX = "storage.retired:"
DEFAULT_POLICY = {"enabled": False, "min_age_days": 30, "keep_latest": 3,
                  "max_delete_bytes": 20_000_000_000}
PLAN_TTL_SECONDS = 15 * 60
MAX_JOBS = 5000
MAX_ENTRIES = 20000
MAX_DEPTH = 8
MAX_PLAN_JOBS = 100
MAX_PLAN_FILES = 1000
MAX_METADATA_BYTES = 32 * 1024 * 1024
MAX_JSON_BYTES = 2 * 1024 * 1024
SCAN_SECONDS = 10
_CLEANUP_LOCK = threading.Lock()
_JOB_ID = re.compile(r"[a-f0-9]{24}\Z")
_SHA = re.compile(r"[a-f0-9]{64}\Z")
_VIDEO_ID = re.compile(r"[A-Za-z0-9_-]{6,64}\Z")
_SHORT = re.compile(r"short-(?:0[1-9]|10)\.mp4\Z")


class StorageError(ValueError):
    """A safety precondition failed; no broader cleanup is attempted."""


def _dump(value):
    return json.dumps(value, sort_keys=True, ensure_ascii=True, separators=(",", ":"), allow_nan=False)


def _digest(value):
    return hashlib.sha256(_dump(value).encode("ascii")).hexdigest()


def _policy(value):
    if not isinstance(value, dict) or set(value) - set(DEFAULT_POLICY):
        raise StorageError("Depolama saklama ayarı geçersiz veya bilinmeyen bir alan içeriyor")
    result = dict(DEFAULT_POLICY, **value)
    if type(result["enabled"]) is not bool:
        raise StorageError("Otomatik temizleme seçimi doğru/yanlış olmalı")
    for name, low, high in (("min_age_days", 1, 3650), ("keep_latest", 0, 10000),
                            ("max_delete_bytes", 1, 1_000_000_000_000)):
        if type(result[name]) is not int or not low <= result[name] <= high:
            raise StorageError(f"{name}, {low} ile {high} arasında bir tam sayı olmalı")
    return result


def _decode_settings(raw):
    revision = 0
    try:
        value = json.loads(raw) if raw is not None else {}
        if isinstance(value, dict) and "revision" in value:
            revision = value["revision"]
            if type(revision) is not int or revision < 0 or set(value) != {"revision", "policy"}:
                revision = 0
                raise StorageError("invalid_revision")
            value = value["policy"]
        return dict(_policy(value), revision=revision, config_error=None)
    except (ValueError, TypeError, OverflowError):
        return dict(DEFAULT_POLICY, revision=revision,
                    config_error="Saklama ayarı geçersiz; otomatik temizleme kapalı tutuluyor")


def settings(db):
    """Return a CAS revision and fail-closed status, even for corrupt settings."""
    with db.conn() as connection:
        row = connection.execute("SELECT value FROM settings WHERE key=?", (POLICY_KEY,)).fetchone()
    return _decode_settings(row["value"] if row else None)


def save_settings(db, value, *, expected_revision=None):
    """Merge an explicit policy update; reject unknown source-deletion switches."""
    if not isinstance(value, dict) or set(value) - set(DEFAULT_POLICY) - {"expected_revision"}:
        raise StorageError("Depolama saklama ayarı geçersiz veya bilinmeyen bir alan içeriyor")
    value = dict(value)
    supplied = value.pop("expected_revision", expected_revision)
    if expected_revision is not None and supplied != expected_revision:
        raise StorageError("Saklama ayarı sürümleri birbiriyle uyuşmuyor")
    if type(supplied) is not int or supplied < 0:
        raise StorageError("Güncel saklama ayarı sürümü gerekli; sayfayı yenileyin")
    with db.conn() as connection:
        connection.execute("BEGIN IMMEDIATE")
        row = connection.execute("SELECT value FROM settings WHERE key=?", (POLICY_KEY,)).fetchone()
        old = _decode_settings(row["value"] if row else None)
        if supplied != old["revision"]:
            raise StorageError("Saklama ayarları değişti; kaydetmeden önce sayfayı yenileyin")
        saved = _policy(dict({key: old[key] for key in DEFAULT_POLICY}, **value))
        if old["config_error"] and saved["enabled"]:
            raise StorageError("Geçersiz saklama ayarını önce otomatik temizleme kapalı olarak onarın")
        revision = old["revision"] + 1
        connection.execute("INSERT OR REPLACE INTO settings VALUES(?,?)",
                           (POLICY_KEY, _dump({"revision": revision, "policy": saved})))
    return dict(saved, revision=revision, config_error=None)


def assert_retry_allowed(connection, jid):
    """Call inside the same write transaction as retry/review, before mutation.

    Even an interrupted retirement is protected: its durable intent may have
    preceded a successful filesystem deletion whose final receipt was lost.
    """
    if connection.execute("SELECT 1 FROM settings WHERE key=?", (RETIRED_PREFIX + jid,)).fetchone():
        raise ValueError("Yerel yükleme kopyaları emekliye ayrıldı veya temizleme kaydı incelenmeli; bu iş yeniden yüklenemez")


def assert_source_allowed(connection, root, source):
    """Call inside enqueue's write transaction before inserting a file source.

    enqueue_file may have validated its file before waiting on the DB writer.
    This guard prevents that earlier observation from reviving a retired copy.
    It also rejects a manual source pointing into an interrupted quarantine.
    """
    if not isinstance(source, str):
        raise ValueError("Kayıt kaynağı geçerli bir dosya yolu olmalı")
    canonical_root = Path(os.path.normcase(os.path.realpath(os.path.abspath(root))))
    canonical_source = Path(os.path.normcase(os.path.realpath(os.path.abspath(source))))
    try:
        parts = canonical_source.relative_to(canonical_root).parts
    except ValueError:
        return
    if len(parts) < 3 or parts[0] != "jobs":
        return
    row = connection.execute("SELECT value FROM settings WHERE key=?", (RETIRED_PREFIX + parts[1],)).fetchone()
    if row is None:
        return
    try:
        marker = json.loads(row["value"])
        names = marker["files"]
        if (not isinstance(names, list) or not names or len(names) > MAX_PLAN_FILES
                or any(not isinstance(name, str) or not (_vod_name(name) or _SHORT.fullmatch(name)) for name in names)):
            raise ValueError
        protected = parts[2].startswith(".storage-quarantine-") or (len(parts) == 3 and parts[2] in names)
    except (ValueError, TypeError, KeyError):
        protected = True
    if protected:
        raise ValueError("Emekliye ayrılmış yükleme kopyası yeni kayıt kaynağı yapılamaz; korunmuş özgün kaydı kullanın")


def retirement(db, jid):
    value = db.setting(RETIRED_PREFIX + jid)
    if value is None:
        return None
    if not isinstance(value, dict):
        return {"status": "incomplete", "review_required": True}
    return {key: value[key] for key in ("status", "at", "finished_at", "files", "deleted_files",
                                       "deleted_bytes", "review_required", "error") if key in value}


def _regular(st):
    return (stat.S_ISREG(st.st_mode) and st.st_nlink == 1
            and not getattr(st, "st_file_attributes", 0) & 0x400)


def _directory(st):
    return stat.S_ISDIR(st.st_mode) and not getattr(st, "st_file_attributes", 0) & 0x400


def _fingerprint(st):
    # Windows path stat may expose creation time as ctime while fstat exposes
    # FILE_BASIC_INFO.ChangeTime. Compare creation time through both interfaces;
    # retained handles that deny writes protect bytes after their SHA check.
    # POSIX keeps its mutation-sensitive ctime unchanged.
    identity_time = (getattr(st, "st_birthtime_ns", st.st_ctime_ns)
                     if os.name == "nt" else st.st_ctime_ns)
    return {"device": st.st_dev, "inode": st.st_ino, "size": st.st_size,
            "mtime_ns": st.st_mtime_ns, "ctime_ns": identity_time,
            "mode": st.st_mode, "links": st.st_nlink}


def _same_file(st, expected, *, renamed=False):
    actual = _fingerprint(st)
    return _regular(st) and all(actual[key] == value for key, value in expected.items()
                                if not (renamed and key == "ctime_ns"))


def _directory_id(st):
    return {"device": st.st_dev, "inode": st.st_ino}


def _allocated(st):
    # On systems without st_blocks this is a logical-size estimate, explicitly
    # labelled as such in the public API. Never promise measured free space.
    return max(0, int(st.st_blocks) * 512) if hasattr(st, "st_blocks") else st.st_size


def _basename(value):
    if (not isinstance(value, str) or not value or value in (".", "..")
            or any(char in value for char in ("/", "\\", ":", "\x00"))):
        raise StorageError("Unsafe storage artifact name")
    return value


def _vod_name(value):
    if not isinstance(value, str) or not re.fullmatch(r"vod-[0-9]{2,5}\.mp4", value):
        return False
    number = int(value[4:-4])
    return 1 <= number <= 10000 and value == f"vod-{number:02}.mp4"


def _win_api():
    import ctypes
    from ctypes import wintypes
    kernel = ctypes.WinDLL("kernel32", use_last_error=True)
    kernel.CreateFileW.argtypes = (wintypes.LPCWSTR, wintypes.DWORD, wintypes.DWORD,
                                  wintypes.LPVOID, wintypes.DWORD, wintypes.DWORD, wintypes.HANDLE)
    kernel.CreateFileW.restype = wintypes.HANDLE
    kernel.CloseHandle.argtypes = (wintypes.HANDLE,)
    kernel.CloseHandle.restype = wintypes.BOOL
    kernel.GetFileInformationByHandle.argtypes = (wintypes.HANDLE, wintypes.LPVOID)
    kernel.GetFileInformationByHandle.restype = wintypes.BOOL
    kernel.SetFileInformationByHandle.argtypes = (wintypes.HANDLE, ctypes.c_int, wintypes.LPVOID, wintypes.DWORD)
    kernel.SetFileInformationByHandle.restype = wintypes.BOOL
    return kernel


def _win_open(path, *, directory=False, delete=False):
    """Pin the named object and refuse every reparse point, including junctions."""
    import ctypes
    from ctypes import wintypes
    kernel = _win_api()
    # Pinned directories cannot be renamed. A deletion file handle also denies
    # concurrent writers/deleters; SetFileInformationByHandle acts on that handle.
    # Attribute-only directory opens are exempt from Windows sharing checks.
    # FILE_LIST_DIRECTORY | FILE_READ_ATTRIBUTES participates in those checks,
    # so omitting FILE_SHARE_DELETE actually prevents ancestor rename.
    access = 0x81 if directory else 0x80000000 | (0x10000 if delete else 0)
    share = 3 if directory else 1
    flags = 0x00200000 | (0x02000000 if directory else 0)
    handle = kernel.CreateFileW(str(path), access, share, None, 3, flags, None)
    if handle == ctypes.c_void_p(-1).value:
        raise OSError(ctypes.get_last_error(), "Storage object could not be pinned")
    class Info(ctypes.Structure):
        _fields_ = [("attributes", wintypes.DWORD), ("creation", wintypes.FILETIME),
                    ("access", wintypes.FILETIME), ("write", wintypes.FILETIME),
                    ("volume", wintypes.DWORD), ("size_high", wintypes.DWORD),
                    ("size_low", wintypes.DWORD), ("links", wintypes.DWORD),
                    ("index_high", wintypes.DWORD), ("index_low", wintypes.DWORD)]
    info = Info()
    if (not kernel.GetFileInformationByHandle(handle, ctypes.byref(info))
            or info.attributes & 0x400 or bool(info.attributes & 0x10) != directory
            or (not directory and info.links != 1)):
        kernel.CloseHandle(handle)
        raise StorageError("Storage links, reparse points and nonordinary files are protected")
    return handle


class _Dir:
    """No-follow directory traversal, anchored before reading or mutating files."""
    def __init__(self, root, parts=()):
        self.root = Path(root)
        self.parts = tuple(_basename(part) for part in parts)
        self.path = self.root.joinpath(*self.parts)
        self.handles = []

    def __enter__(self):
        try:
            paths = self.path.parts
            if not self.path.is_absolute():
                raise StorageError("Storage root must be absolute")
            if os.name == "nt":
                current = Path(paths[0])
                for part in (None, *paths[1:]):
                    if part is not None:
                        current /= part
                    self.handles.append(_win_open(current, directory=True))
                self.fd = None
                self.stat = self.path.lstat()
            else:
                if not hasattr(os, "O_NOFOLLOW") or os.open not in os.supports_dir_fd:
                    raise StorageError("Safe storage file operations are unavailable on this system")
                flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
                fd = os.open(paths[0], flags)
                self.handles.append(fd)
                for part in paths[1:]:
                    fd = os.open(part, flags, dir_fd=fd)
                    self.handles.append(fd)
                self.fd, self.stat = fd, os.fstat(fd)
            if not _directory(self.stat):
                raise StorageError("Storage directory is not an ordinary directory")
            root_stat = self.root.lstat()
            if self.stat.st_dev != root_stat.st_dev:
                raise StorageError("Nested storage mount is protected")
            return self
        except BaseException:
            self.__exit__()
            raise

    def __exit__(self, *args):
        for handle in reversed(self.handles):
            if os.name == "nt":
                _win_api().CloseHandle(handle)
            else:
                os.close(handle)
        self.handles.clear()

    def lstat(self, name):
        name = _basename(name)
        return ((self.path / name).lstat() if os.name == "nt"
                else os.stat(name, dir_fd=self.fd, follow_symlinks=False))

    def open_file(self, name, *, delete=False):
        name = _basename(name)
        if os.name == "nt":
            import msvcrt
            handle = _win_open(self.path / name, delete=delete)
            try:
                return msvcrt.open_osfhandle(handle, os.O_RDONLY | os.O_BINARY)
            except BaseException:
                _win_api().CloseHandle(handle)
                raise
        return os.open(name, os.O_RDONLY | os.O_NOFOLLOW, dir_fd=self.fd)

    def entries(self):
        return os.scandir(self.path if os.name == "nt" else self.fd)

    def assert_current(self):
        """Refuse a path whose directory chain changed after it was pinned."""
        current = Path(self.path.parts[0])
        for index, part in enumerate((None, *self.path.parts[1:])):
            if part is not None:
                current /= part
            actual = current.lstat()
            if not _directory(actual):
                raise StorageError("planned_directory_changed")
            if os.name != "nt" and _directory_id(actual) != _directory_id(os.fstat(self.handles[index])):
                raise StorageError("planned_directory_changed")
        if _directory_id(self.path.lstat()) != _directory_id(self.stat):
            raise StorageError("planned_directory_changed")


class _Budget:
    def __init__(self, max_entries=MAX_ENTRIES):
        self.entries = 0
        self.max_entries = max_entries
        self.metadata = 0
        self.deadline = time.monotonic() + SCAN_SECONDS
        self.truncated = False
        self.errors = []

    def check(self):
        if time.monotonic() >= self.deadline:
            self.truncated = True
            raise StorageError("inventory_time_limit")


def _read_json(directory, name, budget):
    budget.check()
    fd = directory.open_file(name)
    with os.fdopen(fd, "rb") as handle:
        before = os.fstat(handle.fileno())
        if not _regular(before) or before.st_size > MAX_JSON_BYTES:
            raise StorageError("invalid_manifest")
        budget.metadata += before.st_size
        if budget.metadata > MAX_METADATA_BYTES:
            budget.truncated = True
            raise StorageError("metadata_limit")
        raw = handle.read(before.st_size + 1)
        if len(raw) != before.st_size or _fingerprint(os.fstat(handle.fileno())) != _fingerprint(before):
            raise StorageError("manifest_changed")
    value = json.loads(raw)
    if not isinstance(value, dict):
        raise StorageError("invalid_manifest")
    return value, {"name": name, "fingerprint": _fingerprint(before), "sha256": hashlib.sha256(raw).hexdigest()}


def _root(cfg, db):
    root = Path(os.path.abspath(cfg["data_dir"]))
    if os.path.normcase(str(root)) != os.path.normcase(os.path.abspath(db.root)):
        raise StorageError("Yapılandırma ve kuyruk veri klasörleri farklı; temizleme durduruldu")
    with _Dir(root) as directory:
        return root, _directory_id(directory.stat)


def _snapshot(db, connection=None):
    if connection is None:
        with db.conn() as current:
            return _snapshot(db, current)
    metadata_bytes, oversized = 0, False
    def affordable(table, fields, limit, where="", params=()):
        nonlocal metadata_bytes, oversized
        # Table/column names are internal constants. Measure text before loading
        # it into Python; a corrupt oversized JSON row cannot exhaust inventory.
        terms = "+".join("COALESCE(length(CAST(" + field + " AS BLOB)),0)" for field in fields)
        query = "SELECT COALESCE(SUM(n),0) FROM (SELECT " + terms + " AS n FROM " + table + where + " LIMIT ?)"
        amount = connection.execute(query, (*params, limit)).fetchone()[0]
        if amount > MAX_METADATA_BYTES - metadata_bytes:
            oversized = True
            return False
        metadata_bytes += amount
        return True
    if affordable("jobs", ("source", "title", "stream_id", "error", "result", "fingerprint", "review",
                            "source_signature", "wait_info"), MAX_JOBS + 1):
        jobs = [dict(row) for row in connection.execute("SELECT * FROM jobs LIMIT ?", (MAX_JOBS + 1,))]
    else:
        jobs = [dict(row) for row in connection.execute("SELECT id,state,updated,kind FROM jobs LIMIT ?", (MAX_JOBS + 1,))]
    uploads = ([dict(row) for row in connection.execute("SELECT id,video_id,size,sha,state FROM uploads LIMIT ?", (MAX_ENTRIES + 1,))]
               if affordable("uploads", ("id", "video_id", "sha", "state"), MAX_ENTRIES + 1) else [])
    sources = ([dict(row) for row in connection.execute("SELECT source,kind FROM sources LIMIT ?", (MAX_ENTRIES + 1,))]
               if affordable("sources", ("source", "kind"), MAX_ENTRIES + 1) else [])
    retired = ({row["key"][len(RETIRED_PREFIX):]: row["value"] for row in connection.execute(
        "SELECT key,value FROM settings WHERE key LIKE ? LIMIT ?", (RETIRED_PREFIX + "%", MAX_JOBS + 1))}
        if affordable("settings", ("key", "value"), MAX_JOBS + 1, " WHERE key LIKE ?", (RETIRED_PREFIX + "%",)) else {})
    truncated = (oversized or len(jobs) > MAX_JOBS or len(uploads) > MAX_ENTRIES
                 or len(sources) > MAX_ENTRIES or len(retired) > MAX_JOBS)
    return {"jobs": jobs[:MAX_JOBS], "uploads": uploads[:MAX_ENTRIES], "sources": sources[:MAX_ENTRIES],
            "retired": retired, "truncated": truncated, "metadata_bytes": metadata_bytes}


def _references(cfg, snapshot, budget):
    references = set()
    # Resolve recorded aliases, but never scan their directories or read media.
    for row in snapshot["jobs"] + snapshot["sources"]:
        budget.check()
        if row.get("kind") == "file":
            source = row.get("source")
            if not isinstance(source, str) or not source:
                raise StorageError("invalid_source_reference")
            references.add(os.path.normcase(os.path.realpath(os.path.abspath(source))))
    for name in ("youtube_token", "youtube_client_secrets"):
        if cfg.get(name):
            references.add(os.path.normcase(os.path.realpath(os.path.abspath(cfg[name]))))
    recordings = (os.path.normcase(os.path.realpath(os.path.abspath(cfg["recordings_dir"])))
                  if cfg.get("recordings_dir") else None)
    return references, recordings


def _source_protected(path, references, recordings):
    # References use canonical paths. Windows may spell the pinned directory
    # through an 8.3 alias (RUNNER~1), so normalize the candidate the same way.
    # This is only a protection comparison; deletion still uses the original
    # no-follow directory pins and verified file handles.
    absolute = os.path.normcase(os.path.realpath(os.path.abspath(path)))
    return absolute in references or (recordings is not None and Path(absolute).is_relative_to(recordings))


def _category(parts):
    name = parts[-1]
    if parts[0] == "intake":
        return "original_recordings"
    if parts[0] in ("covers", "publication"):
        return "covers"
    if len(parts) >= 3 and parts[0] == "jobs":
        if name.startswith(("kick-source.", "source.")):
            return "downloaded_sources"
        if len(parts) > 3:
            return "work_files"
        if _vod_name(name):
            return "prepared_media"
        if _SHORT.fullmatch(name):
            return "shorts"
        if name.startswith("thumbnail") or name.startswith("cover"):
            return "covers"
        return "job_metadata"
    if name.startswith("queue.sqlite") or name.endswith((".json", ".lock", ".txt")):
        return "system_metadata"
    return "other_protected"


def _walk(root, budget):
    categories, jobs = {}, {}
    totals = {"bytes": 0, "allocated_bytes": 0, "files": 0, "entries": 0,
              "links_or_special": 0}
    def walk(parts, depth):
        if depth > MAX_DEPTH:
            budget.truncated = True
            return
        with _Dir(root, parts) as directory, directory.entries() as entries:
            for entry in entries:
                budget.check()
                if budget.entries >= budget.max_entries:
                    budget.truncated = True
                    return
                budget.entries += 1
                totals["entries"] += 1
                child = (*parts, entry.name)
                st = directory.lstat(entry.name)
                if not (_directory(st) or _regular(st)) or st.st_dev != directory.stat.st_dev:
                    totals["links_or_special"] += 1
                    # Linked/hardlinked files are never counted as reclaimable.
                    continue
                if _directory(st):
                    walk(child, depth + 1)
                    if budget.truncated:
                        return
                else:
                    category = categories.setdefault(_category(child), {"bytes": 0, "allocated_bytes": 0, "files": 0})
                    category["bytes"] += st.st_size
                    category["allocated_bytes"] += _allocated(st)
                    category["files"] += 1
                    totals["bytes"] += st.st_size
                    totals["allocated_bytes"] += _allocated(st)
                    totals["files"] += 1
                    if len(child) >= 3 and child[0] == "jobs":
                        job = jobs.setdefault(child[1], {"bytes": 0, "allocated_bytes": 0, "names": []})
                        job["bytes"] += st.st_size
                        job["allocated_bytes"] += _allocated(st)
                        if len(child) == 3:
                            job["names"].append(child[-1])
    try:
        walk((), 0)
    except (OSError, StorageError):
        budget.truncated = True
        budget.errors.append("Bazı depolama dosyaları güvenli biçimde incelenemedi")
    return totals, categories, jobs


def _job_snapshot(row, uploads):
    return _digest({"job": row, "uploads": sorted(uploads, key=lambda item: item["id"])})


def _eligible(root, row, uploads, retired, references, recordings, names, budget):
    jid = row["id"]
    if not _JOB_ID.fullmatch(jid):
        raise StorageError("invalid_job_id")
    if row["state"] != "completed":
        raise StorageError("job_not_completed")
    if jid in retired:
        raise StorageError("already_retired_or_incomplete")
    if (type(row.get("updated")) not in (int, float) or not math.isfinite(row["updated"])
            or row["updated"] < 0):
        raise StorageError("invalid_completion_time")
    if any(len(row.get(key) or "") > MAX_JSON_BYTES for key in ("result", "review")):
        raise StorageError("job_metadata_limit")
    result, review = json.loads(row.get("result") or "{}"), json.loads(row.get("review") or "{}")
    if not isinstance(result, dict) or not isinstance(review, dict):
        raise StorageError("invalid_job_metadata")
    media, shorts = result.get("media"), result.get("shorts", [])
    if (not isinstance(media, list) or not media or len(media) > MAX_PLAN_FILES
            or any(not _vod_name(name) for name in media)
            or not isinstance(shorts, list) or len(shorts) > 10
            or any(not isinstance(name, str) or not _SHORT.fullmatch(name) for name in shorts)):
        raise StorageError("invalid_output_list")
    output_names = media + shorts
    if len(set(output_names)) != len(output_names):
        raise StorageError("duplicate_output")
    approved = review.get("approved_shorts", [])
    if (not isinstance(approved, list) or any(not isinstance(name, str) for name in approved)
            or not set(shorts) <= set(approved)):
        raise StorageError("unreviewed_shorts")
    if any((_vod_name(name) or _SHORT.fullmatch(name)) and name not in output_names for name in names):
        raise StorageError("untracked_media_or_shorts")
    publication = result.get("publication")
    if (not isinstance(publication, dict) or type(publication.get("version")) is not int
            or publication["version"] != 1 or publication.get("privacy") != "private"
            or not isinstance(publication.get("cover"), dict)
            or not isinstance(publication["cover"].get("sha256"), str)
            or not _SHA.fullmatch(publication["cover"]["sha256"])):
        raise StorageError("private_publication_unverified")
    videos = result.get("videos")
    if not isinstance(videos, list) or len(videos) != len(output_names):
        raise StorageError("unuploaded_media_or_shorts")
    by_name, ids = {}, set()
    for video in videos:
        if (not isinstance(video, dict) or video.get("file") not in output_names
                or video.get("file") in by_name or not isinstance(video.get("id"), str)
                or not _VIDEO_ID.fullmatch(video["id"]) or video["id"] in ids
                or video.get("status") != "processed" or video.get("privacy") != "private"
                or video.get("expected_privacy") != "private"):
            raise StorageError("private_processing_unverified")
        if video["file"] in media:
            cover = video.get("thumbnail")
            if (not isinstance(cover, dict) or cover.get("required") is not True
                    or cover.get("state") != "applied"
                    or cover.get("sha256") != publication["cover"]["sha256"]):
                raise StorageError("remote_cover_unverified")
        by_name[video["file"]] = video
        ids.add(video["id"])
    upload_by_name = {item["id"][len(jid) + 1:]: item for item in uploads}
    if set(upload_by_name) != set(output_names):
        raise StorageError("upload_history_incomplete_or_ambiguous")
    files, metadata = [], []
    with _Dir(root, ("jobs", jid)) as directory:
        manifest, fingerprint = _read_json(directory, "prepared.json", budget)
        metadata.append(fingerprint)
        parts = manifest.get("parts")
        if (not isinstance(parts, list) or len(parts) != len(media)
                or any(not isinstance(part, dict) for part in parts)
                or [part.get("file") for part in parts] != media):
            raise StorageError("prepared_manifest_incomplete")
        rows = list(parts)
        for name in shorts:
            saved, fingerprint = _read_json(directory, name[:-4] + ".json", budget)
            metadata.append(fingerprint)
            if not isinstance(saved.get("signature"), dict) or saved["signature"].get("version") != 3:
                raise StorageError("short_manifest_unverified")
            rows.append(saved)
        for name, part in zip(output_names, rows):
            if (part.get("file") != name or type(part.get("size")) is not int or part["size"] <= 0
                    or not isinstance(part.get("sha256"), str) or not _SHA.fullmatch(part["sha256"])):
                raise StorageError("output_manifest_unverified")
            if _source_protected(directory.path / name, references, recordings):
                raise StorageError("output_is_a_recording_source")
            st = directory.lstat(name)
            if not _regular(st) or st.st_dev != directory.stat.st_dev or st.st_size != part["size"]:
                raise StorageError("output_changed_or_linked")
            upload = upload_by_name[name]
            if (upload.get("state") != "uploaded" or upload.get("video_id") != by_name[name]["id"]
                    or upload.get("size") != part["size"] or upload.get("sha") != part["sha256"]):
                raise StorageError("upload_bytes_unverified")
            files.append({"name": name, "size_bytes": st.st_size, "allocated_bytes": _allocated(st),
                          "fingerprint": _fingerprint(st), "sha256": part["sha256"]})
        directory_identity = _directory_id(directory.stat)
    return {"job_id": jid, "updated": row["updated"], "snapshot": _job_snapshot(row, uploads),
            "directory": directory_identity, "files": files, "metadata": metadata,
            "bytes": sum(item["size_bytes"] for item in files),
            "estimated_reclaimable_bytes": sum(item["allocated_bytes"] for item in files)}


def _disk(root, cfg):
    usage = shutil.disk_usage(root)
    reserve = cfg.get("minimum_free_gb", 5)
    if isinstance(reserve, bool) or not isinstance(reserve, (int, float)) or not math.isfinite(reserve) or reserve < 0:
        raise StorageError("Korunacak boş disk alanı ayarı geçersiz")
    reserve = math.ceil(reserve * 1_000_000_000)
    return {"total_bytes": usage.total, "used_bytes": usage.used, "free_bytes": usage.free,
            "reserve_bytes": reserve, "headroom_bytes": max(0, usage.free - reserve)}


def _waits(snapshot, free):
    jobs = []
    for row in snapshot["jobs"]:
        if row["state"] != "waiting_space":
            continue
        try:
            value = json.loads(row.get("wait_info") or "{}")
            needed = value["required_bytes"]
            if type(needed) is not int or needed < 0:
                raise ValueError
            jobs.append({"job_id": row["id"], "required_bytes": needed,
                         "shortage_bytes": max(0, needed - free)})
        except (TypeError, ValueError, KeyError):
            jobs.append({"job_id": row["id"], "required_bytes": None, "shortage_bytes": None})
    return {"count": len(jobs), "jobs": jobs,
            "largest_required_bytes": max((job["required_bytes"] or 0 for job in jobs), default=0)}


def _inspect(cfg, db, *, max_entries=MAX_ENTRIES):
    if type(max_entries) is not int or not 1 <= max_entries <= MAX_ENTRIES:
        raise StorageError("Depolama inceleme sınırı geçersiz")
    root, root_id = _root(cfg, db)
    snapshot, budget = _snapshot(db), _Budget(max_entries)
    budget.metadata = snapshot["metadata_bytes"]
    totals, categories, usage_by_job = _walk(root, budget)
    candidates, jobs, skipped = [], [], []
    try:
        references, recordings = _references(cfg, snapshot, budget)
    except (StorageError, OSError, ValueError):
        budget.truncated = True
        references, recordings = set(), None
    uploads = {}
    for item in snapshot["uploads"]:
        uploads.setdefault(item["id"].split(":", 1)[0], []).append(item)
    for row in snapshot["jobs"]:
        jid = row["id"]
        usage = usage_by_job.get(jid, {"bytes": 0, "allocated_bytes": 0, "names": []})
        reason, candidate = None, None
        try:
            budget.check()
            candidate = _eligible(root, row, uploads.get(jid, []), snapshot["retired"], references,
                                  recordings, usage["names"], budget)
            candidates.append(candidate)
        except (StorageError, OSError, ValueError, TypeError, KeyError, OverflowError) as exc:
            reason = str(exc) if isinstance(exc, StorageError) else "missing_or_invalid_artifacts"
            skipped.append({"job_id": jid, "reason": reason})
        jobs.append({"job_id": jid, "state": row["state"], "bytes": usage["bytes"],
                     "allocated_bytes": usage["allocated_bytes"], "eligible": candidate is not None,
                     "reclaimable_bytes": candidate["bytes"] if candidate else 0, "protected_reason": reason,
                     "retirement": retirement(db, jid) if jid in snapshot["retired"] else None})
    truncated = budget.truncated or snapshot["truncated"]
    if truncated:
        candidates = []
        for job in jobs:
            job.update(eligible=False, reclaimable_bytes=0, protected_reason="inventory_incomplete")
    disk = _disk(root, cfg)
    public = {"version": 1, "at": time.time(), "policy": settings(db), "disk": disk,
              "totals": dict(totals, reclaimable_bytes=sum(job["bytes"] for job in candidates),
                             protected_bytes=max(0, totals["bytes"] - sum(job["bytes"] for job in candidates))),
              "categories": categories, "jobs": jobs, "waiting_space": _waits(snapshot, disk["free_bytes"]),
              "truncated": truncated, "warnings": budget.errors,
              "limits": {"max_entries": max_entries, "max_jobs": MAX_JOBS, "max_depth": MAX_DEPTH,
                         "max_metadata_bytes": MAX_METADATA_BYTES, "max_seconds": SCAN_SECONDS},
              "sources_preserved": True, "external_recordings_scanned": False,
              "reclaim_estimate_basis": "allocated_blocks_where_available_else_logical_size"}
    return root, root_id, snapshot, public, candidates, skipped


def inventory(cfg, db, *, max_entries=MAX_ENTRIES):
    """Read-only, bounded inventory; incomplete scans never offer deletions."""
    return _inspect(cfg, db, max_entries=max_entries)[3]


def _public_candidate(candidate):
    return {"job_id": candidate["job_id"], "bytes": candidate["bytes"],
            "estimated_reclaimable_bytes": candidate["estimated_reclaimable_bytes"],
            "files": [{key: item[key] for key in ("name", "size_bytes", "allocated_bytes")}
                      for item in candidate["files"]]}


def plan(cfg, db, *, job_ids=None, policy=None):
    """Save a reviewable finite plan. This writes no job state or media files."""
    configured = settings(db)
    if configured["config_error"]:
        raise StorageError("Saklama ayarı geçersiz; plan oluşturmadan önce otomatik temizleme kapalı olarak onarın")
    policy = _policy({key: configured[key] for key in DEFAULT_POLICY}) if policy is None else _policy(policy)
    if job_ids is not None and (not isinstance(job_ids, list) or len(job_ids) > MAX_PLAN_JOBS
                               or any(not isinstance(jid, str) or not _JOB_ID.fullmatch(jid) for jid in job_ids)
                               or len(job_ids) != len(set(job_ids))):
        raise StorageError("Temizleme için seçilen iş kimlikleri geçersiz")
    root, root_id, snapshot, report, possible, skipped = _inspect(cfg, db)
    if report["truncated"]:
        raise StorageError("Depolama incelemesi tamamlanamadı; temizleme planı oluşturulmadı")
    now = time.time()
    completed = sorted((row for row in snapshot["jobs"] if row["state"] == "completed"
                        and row["id"] not in snapshot["retired"]),
                       key=lambda row: (row["updated"], row["id"]), reverse=True)
    keep = {row["id"] for row in completed[:policy["keep_latest"]]}
    selected, count, size = [], 0, 0
    requested = set(job_ids) if job_ids is not None else None
    known = {row["id"] for row in snapshot["jobs"]}
    if requested is not None and requested - known:
        raise StorageError("Seçilen iş bulunamadı; sayfayı yenileyin")
    for candidate in sorted(possible, key=lambda item: (item["updated"], item["job_id"])):
        jid, reason = candidate["job_id"], None
        if requested is not None and jid not in requested:
            continue
        if jid in keep:
            reason = "keep_latest"
        elif candidate["updated"] > now - policy["min_age_days"] * 86400:
            reason = "retention_age"
        elif size + candidate["bytes"] > policy["max_delete_bytes"]:
            reason = "deletion_byte_limit"
        elif len(selected) >= MAX_PLAN_JOBS or count + len(candidate["files"]) > MAX_PLAN_FILES:
            reason = "plan_file_or_job_limit"
        if reason:
            skipped.append({"job_id": jid, "reason": reason})
        else:
            selected.append(candidate)
            size += candidate["bytes"]
            count += len(candidate["files"])
    if requested is not None:
        skipped = [item for item in skipped if item["job_id"] in requested]
    estimate = sum(item["estimated_reclaimable_bytes"] for item in selected)
    disk = report["disk"]
    free_after = min(disk["total_bytes"], disk["free_bytes"] + estimate)
    response = {"token": None, "created_at": now, "expires_at": now + PLAN_TTL_SECONDS,
                "policy": policy, "policy_revision": configured["revision"],
                "candidates": [_public_candidate(item) for item in selected],
                "skipped": skipped, "total_bytes": size, "estimated_reclaimable_bytes": estimate,
                "file_count": count, "free_bytes": disk["free_bytes"],
                "free_after_bytes_estimate": free_after,
                "headroom_after_bytes_estimate": max(0, free_after - disk["reserve_bytes"]),
                "waiting_space_after_estimate": _waits(snapshot, free_after), "sources_preserved": True}
    if not selected:
        return response
    token = secrets.token_urlsafe(32)
    saved = {"version": 1, "status": "pending", "created_at": now, "expires_at": response["expires_at"],
             "root": str(root), "root_id": root_id, "policy": policy,
             "policy_revision": configured["revision"], "candidates": selected}
    with db.conn() as connection:
        connection.execute("BEGIN IMMEDIATE")
        old = list(connection.execute("SELECT key,value FROM settings WHERE key LIKE ? LIMIT 50", (PLAN_PREFIX + "%",)))
        # Bound plan storage. The permanent per-job retirement receipts are not
        # part of this cache and are never pruned.
        valid = []
        for item in old:
            try:
                value = json.loads(item["value"])
                if value["expires_at"] <= now:
                    raise ValueError
                valid.append((value["created_at"], item["key"]))
            except (ValueError, KeyError, TypeError):
                connection.execute("DELETE FROM settings WHERE key=?", (item["key"],))
        for _, key in sorted(valid)[:-3]:
            connection.execute("DELETE FROM settings WHERE key=?", (key,))
        connection.execute("INSERT INTO settings VALUES(?,?)", (PLAN_PREFIX + hashlib.sha256(token.encode()).hexdigest(), _dump(saved)))
    response["token"] = token
    return response


def _plan_key(token):
    if not isinstance(token, str) or not re.fullmatch(r"[A-Za-z0-9_-]{43}", token):
        raise StorageError("Geçerli bir kayıtlı temizleme planı gerekli; yeni plan oluşturun")
    return PLAN_PREFIX + hashlib.sha256(token.encode("ascii")).hexdigest()


@contextmanager
def _worker_guard(root, worker_lock):
    lock_path = root / "worker.lock"
    try:
        existing = lock_path.lstat()
        if not _regular(existing):
            raise StorageError("İşleyici kilit dosyası güvenli değil; temizleme durduruldu")
    except FileNotFoundError:
        pass
    if worker_lock is None:
        with WorkerLock(root) as acquired:
            with _worker_guard(root, acquired):
                yield
        return
    if (not isinstance(worker_lock, WorkerLock) or worker_lock.file is None or worker_lock.file.closed
            or Path(os.path.abspath(worker_lock.path)) != lock_path):
        raise StorageError("Temizleme için bu veri klasörünün etkin işleyici kilidi gerekli")
    actual, opened = lock_path.lstat(), os.fstat(worker_lock.file.fileno())
    if not _regular(actual) or (actual.st_dev, actual.st_ino) != (opened.st_dev, opened.st_ino):
        raise StorageError("İşleyici kilidi değişti; temizleme durduruldu")
    yield


def _hash_open_file(fd, item):
    before = os.fstat(fd)
    if not _same_file(before, item["fingerprint"]):
        raise StorageError("planned_file_changed")
    digest = hashlib.sha256()
    remaining = before.st_size
    while remaining:
        chunk = os.read(fd, min(1024 * 1024, remaining))
        if not chunk:
            raise StorageError("planned_file_changed")
        digest.update(chunk)
        remaining -= len(chunk)
    if (os.read(fd, 1) or not _same_file(os.fstat(fd), item["fingerprint"])
            or digest.hexdigest() != item["sha256"]):
        raise StorageError("planned_file_checksum_changed")


class _VerifiedFiles:
    """Verified Windows handles deny writes/deletes until their own disposition.

    Windows ctime is not a dependable mutation clock. Keeping the actual
    verified handles open closes the hash-to-delete gap without hashing large
    videos inside a SQLite write transaction. Directory pins stay live too.
    """
    def __init__(self, directory):
        self.directory = directory
        self.files = {}

    def take(self, name):
        return self.files.pop(name)

    def close(self):
        for fd in self.files.values():
            os.close(fd)
        self.files.clear()
        self.directory.__exit__()


def _verify_files(root, candidate):
    verified = _VerifiedFiles(_Dir(root, ("jobs", candidate["job_id"])).__enter__())
    directory = verified.directory
    try:
        if _directory_id(directory.stat) != candidate["directory"]:
            raise StorageError("planned_directory_changed")
        for items, deleting in ((candidate["metadata"], False), (candidate["files"], True)):
            for item in items:
                fd = directory.open_file(item["name"], delete=deleting)
                verified.files[item["name"]] = fd
                _hash_open_file(fd, item)
        directory.assert_current()
        return verified
    except BaseException:
        verified.close()
        raise


def _settings_current(connection, revision):
    row = connection.execute("SELECT value FROM settings WHERE key=?", (POLICY_KEY,)).fetchone()
    configured = _decode_settings(row["value"] if row else None)
    if configured["config_error"] or configured["revision"] != revision:
        raise StorageError("Saklama ayarları değişti veya bozuk; yeni temizleme planı oluşturun")
    return configured


def _automatic_allowed(cfg, connection, revision):
    from .runtime import paused_in_connection
    configured = _settings_current(connection, revision)
    if (not configured["enabled"] or cfg.get("dry_run", True)
            or paused_in_connection(connection, cfg)):
        raise StorageError("automatic_retention_changed_or_paused")


def _recheck(cfg, db, connection, root, candidate, *, intent=False, policy=None):
    snapshot = _snapshot(db, connection)
    if snapshot["truncated"]:
        raise StorageError("queue_inventory_incomplete")
    row = next((row for row in snapshot["jobs"] if row["id"] == candidate["job_id"]), None)
    uploads = [item for item in snapshot["uploads"] if item["id"].startswith(candidate["job_id"] + ":")]
    if row is None or row["state"] != "completed" or _job_snapshot(row, uploads) != candidate["snapshot"]:
        raise StorageError("job_or_upload_changed_since_plan")
    if (candidate["job_id"] in snapshot["retired"]) != intent:
        raise StorageError("retirement_state_changed")
    if policy is not None:
        completed = sorted((row for row in snapshot["jobs"] if row["state"] == "completed"
                            and (row["id"] not in snapshot["retired"] or row["id"] == candidate["job_id"])),
                           key=lambda row: (row["updated"], row["id"]), reverse=True)
        if (candidate["job_id"] in {row["id"] for row in completed[:policy["keep_latest"]]}
                or row["updated"] > time.time() - policy["min_age_days"] * 86400):
            raise StorageError("retention_policy_now_protects_job")
    references, recordings = _references(cfg, snapshot, _Budget())
    with _Dir(root, ("jobs", candidate["job_id"])) as directory:
        if _directory_id(directory.stat) != candidate["directory"]:
            raise StorageError("planned_directory_changed")
        for item in candidate["metadata"] + candidate["files"]:
            if not _same_file(directory.lstat(item["name"]), item["fingerprint"]):
                raise StorageError("planned_file_changed")
        names = {item["name"] for item in candidate["files"]}
        with directory.entries() as entries:
            for index, entry in enumerate(entries):
                if index >= MAX_ENTRIES:
                    raise StorageError("job_directory_limit")
                if (_vod_name(entry.name) or _SHORT.fullmatch(entry.name)) and entry.name not in names:
                    raise StorageError("new_media_or_shorts_since_plan")
        if any(_source_protected(directory.path / name, references, recordings) for name in names):
            raise StorageError("output_became_a_recording_source")


def _remove_file(directory, item, *, verified_fd=None):
    """Delete one exact verified object, with no path supplied by a client."""
    name, expected = item["name"], item["fingerprint"]
    fd = verified_fd if verified_fd is not None else directory.open_file(name, delete=True)
    try:
        directory.assert_current()
        if not _same_file(os.fstat(fd), expected) or not _same_file(directory.lstat(name), expected):
            raise StorageError("planned_file_changed")
        if os.name == "nt":
            import ctypes
            import msvcrt
            disposition = ctypes.c_ubyte(1)
            if not _win_api().SetFileInformationByHandle(msvcrt.get_osfhandle(fd), 4,
                                                        ctypes.byref(disposition), ctypes.sizeof(disposition)):
                raise OSError(ctypes.get_last_error(), "Atomic storage deletion failed")
            # Close below executes deletion on this exact handle. Open handles
            # deny write/delete sharing; pinned parents cannot become junctions.
            return
        quarantine = ".storage-quarantine-" + secrets.token_hex(16)
        os.mkdir(quarantine, 0o700, dir_fd=directory.fd)
        qfd = os.open(quarantine, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=directory.fd)
        try:
            os.rename(name, name, src_dir_fd=directory.fd, dst_dir_fd=qfd)
            moved = os.stat(name, dir_fd=qfd, follow_symlinks=False)
            if not _same_file(moved, expected, renamed=True) or not _same_file(os.fstat(fd), expected, renamed=True):
                # Never remove or overwrite a replacement object. Preserve the
                # private quarantine for explicit operator reconciliation.
                raise StorageError("quarantine_identity_changed_review_required")
            directory.assert_current()
            os.unlink(name, dir_fd=qfd)
            os.fsync(qfd)
        finally:
            os.close(qfd)
        os.rmdir(quarantine, dir_fd=directory.fd)  # Empty only; never recursive.
        os.fsync(directory.fd)
    finally:
        if verified_fd is None:
            os.close(fd)


def cleanup(cfg, db, plan_token, *, worker_lock=None, automatic=False):
    """Execute only the saved plan, preserving jobs/uploads/manifests forever.

    Passing worker_lock is for the server that already owns WorkerLock. Callers
    must pass that actual live object, never a boolean. Retry/review must call
    assert_retry_allowed() inside their BEGIN IMMEDIATE transaction.
    """
    key = _plan_key(plan_token)
    root, root_id = _root(cfg, db)
    if not _CLEANUP_LOCK.acquire(blocking=False):
        raise StorageError("Başka bir depolama temizliği çalışıyor; tamamlanmasını bekleyin")
    try:
        with _worker_guard(root, worker_lock):
            saved = db.setting(key)
            if not isinstance(saved, dict) or saved.get("root") != str(root) or saved.get("root_id") != root_id:
                raise StorageError("Temizleme planı bulunamadı veya veri klasörü değişti; yeni plan oluşturun")
            if saved.get("status") == "done":
                return saved["receipt"]
            if saved.get("status") != "pending" or saved.get("expires_at", 0) <= time.time():
                raise StorageError("Temizleme planı eskidi veya daha önce başlatıldı; yeni plan oluşturun")
            with db.conn() as connection:
                _settings_current(connection, saved["policy_revision"])
            saved["status"] = "executing"
            db.setting(key, saved)
            receipt = {"retired_jobs": [], "deleted_files": 0, "deleted_bytes": 0,
                       "estimated_reclaimed_bytes": 0, "skipped": [], "failed": [], "sources_preserved": True}
            for candidate in saved["candidates"]:
                jid = candidate["job_id"]
                verified = None
                try:
                    # Expensive hashes are outside the SQLite write transaction.
                    # The following transaction rechecks inode, size, both
                    # timestamps, source references and exact job/upload state.
                    verified = _verify_files(root, candidate)
                    marker = {"status": "retiring", "at": time.time(), "files": [item["name"] for item in candidate["files"]],
                              "deleted_files": [], "deleted_bytes": 0, "review_required": True}
                    with db.conn() as connection:
                        connection.execute("BEGIN IMMEDIATE")
                        _settings_current(connection, saved["policy_revision"])
                        if automatic:
                            _automatic_allowed(cfg, connection, saved["policy_revision"])
                        _recheck(cfg, db, connection, root, candidate, policy=saved["policy"])
                        connection.execute("INSERT INTO settings VALUES(?,?)", (RETIRED_PREFIX + jid, _dump(marker)))
                    # Intent is durable before the first filesystem mutation.
                    with db.conn() as connection:
                        connection.execute("BEGIN IMMEDIATE")
                        try:
                            _settings_current(connection, saved["policy_revision"])
                            if automatic:
                                _automatic_allowed(cfg, connection, saved["policy_revision"])
                            _recheck(cfg, db, connection, root, candidate, intent=True, policy=saved["policy"])
                            for item in candidate["files"]:
                                fd = verified.take(item["name"])
                                try:
                                    _remove_file(verified.directory, item, verified_fd=fd)
                                finally:
                                    os.close(fd)
                                marker["deleted_files"].append(item["name"])
                                marker["deleted_bytes"] += item["size_bytes"]
                                receipt["deleted_files"] += 1
                                receipt["deleted_bytes"] += item["size_bytes"]
                                receipt["estimated_reclaimed_bytes"] += item["allocated_bytes"]
                            marker.update(status="retired", finished_at=time.time(), review_required=False)
                            receipt["retired_jobs"].append(jid)
                        except (OSError, StorageError) as exc:
                            marker.update(status="incomplete", finished_at=time.time(), review_required=True,
                                          error=str(exc) if isinstance(exc, StorageError) else "filesystem_operation_failed")
                            receipt["failed"].append({"job_id": jid, "reason": marker["error"]})
                        connection.execute("UPDATE settings SET value=? WHERE key=?", (_dump(marker), RETIRED_PREFIX + jid))
                        connection.execute("INSERT INTO job_logs(job_id,at,stage,message) VALUES(?,?,?,?)",
                                           (jid, time.time(), "storage_retired" if marker["status"] == "retired" else "storage_review",
                                            "Yüklenmiş yerel video kopyaları temizlendi; kaynaklar ve yükleme geçmişi korundu"
                                            if marker["status"] == "retired" else "Depolama temizliği tamamlanamadı; dosyalar ve emeklilik kaydı incelenmeli"))
                except (OSError, StorageError, ValueError, TypeError, KeyError) as exc:
                    receipt["skipped"].append({"job_id": jid, "reason": str(exc) if isinstance(exc, StorageError) else "preflight_failed"})
                finally:
                    if verified is not None:
                        verified.close()
            receipt["disk_after"] = _disk(root, cfg)
            saved.update(status="done", receipt=receipt)
            db.setting(key, saved)
            db.setting("storage.last_cleanup", dict(receipt, at=time.time()))
            return receipt
    finally:
        _CLEANUP_LOCK.release()


def auto_cleanup(cfg, db, *, worker_lock=None):
    """Opt-in maintenance. Pause and upload dry-run both prevent automatic deletion."""
    from .runtime import is_paused
    policy = settings(db)
    if policy["config_error"]:
        return {"skipped": True, "reason": "invalid_retention_settings"}
    if not policy["enabled"]:
        return {"skipped": True, "reason": "retention_disabled"}
    if is_paused(cfg, db):
        return {"skipped": True, "reason": "automation_paused"}
    if cfg.get("dry_run", True):
        return {"skipped": True, "reason": "dry_run"}
    proposed = plan(cfg, db, policy={key: policy[key] for key in DEFAULT_POLICY})
    if not proposed["token"]:
        return {"skipped": True, "reason": "no_eligible_files", "plan": proposed}
    # A pause that arrives during inventory still wins before cleanup starts.
    if is_paused(cfg, db) or not settings(db)["enabled"]:
        return {"skipped": True, "reason": "automation_paused_or_retention_disabled"}
    return cleanup(cfg, db, proposed["token"], worker_lock=worker_lock, automatic=True)
