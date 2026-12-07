"""Explicit, isolated and bounded low-bandwidth Kick VOD samples.

Only this module's HTTPS transport may read remote bytes. FFmpeg receives a
locally assembled MPEG-TS file, never a URL or an HLS manifest. The body budget
counts every response-body byte consumed by the application, including failed
responses and redirects, plus the small anonymous playback request body. HTTP
headers, framing, DNS, TLS/TCP overhead and bytes already buffered by the OS/TLS
stack are outside that counter; it is not an ISP-level traffic quota.

The deliberately narrow HLS subset is documented in docs/SAMPLES.md. No retry,
quality fallback, archive polling, production job or upload is performed here.
"""

from __future__ import annotations

import contextlib
import hashlib
import http.client
import ipaddress
import json
import math
import os
import re
import socket
import sqlite3
import ssl
import stat
import subprocess
import tempfile
import threading
import time
import uuid
from pathlib import Path
from datetime import datetime
from urllib.parse import quote, urljoin, urlsplit

from .errors import Blocked, Paused, WaitingForSpace
from .kick_vod import canonical_url
from .media import atomic_json, check_space, sha256
from .runtime import require_active
from .storage import _Dir, _win_api, _win_open

MIB = 1024 * 1024
DEFAULT_BODY_BYTES = 24 * MIB
MAX_BODY_BYTES = 64 * MIB
MAX_OUTPUT_BYTES = 16 * MIB
MAX_METADATA_BYTES = 2 * MIB
MAX_PLAYLIST_BYTES = 2 * MIB
MAX_SEGMENT_BYTES = 8 * MIB
MAX_SELECTED_SEGMENTS = 64
MAX_REQUESTS = 96
MAX_REDIRECTS = 2
MAX_HEADER_BYTES = 65536
ID = re.compile(r"^[0-9a-f]{32}$")
SHA = re.compile(r"^[0-9a-f]{64}$")
CHANNEL = re.compile(r"^[a-z0-9][a-z0-9_-]{0,99}$")
REQUEST_KEYS = frozenset(("source", "start_seconds", "duration_seconds", "max_height",
                          "max_download_bytes", "timeout_seconds"))
STATUSES = frozenset(("planned", "running", "ready", "failed", "paused", "interrupted"))
STAGES = frozenset(("planned", "metadata", "playlist", "download", "encode", "ready",
                    "failed", "paused", "interrupted"))
MESSAGES = {
    "planned": "Örnek planı kaydedildi; ağ isteği yapılmadı.",
    "running": "Sınırlı örnek hazırlanıyor.",
    "ready": "Örnek hazır. Yalnızca yerel önizleme; yükleme yapılmadı.",
    "paused": "Örnek duraklatma nedeniyle durdu. Yeni çalışma kendiliğinden başlamaz.",
    "interrupted": "Önceki örnek çalışması kesildi. Otomatik yeniden deneme yok.",
    "budget": "Örnek HTTP gövde bayt sınırına ulaştı; indirme durduruldu.",
    "timeout": "Örnek toplam zaman sınırına ulaştı; işlem durduruldu.",
    "storage": "Örnek için ayrılan disk alanı veya boş alan rezervi yetersiz.",
    "unsupported": "Kaynak desteklenen tamamlanmış, şifresiz MPEG-TS HLS biçiminde değil.",
    "quality": "Seçilen sınırın altında doğrulanabilir sesli video kalitesi bulunamadı.",
    "source": "Tamamlanmış herkese açık VOD kimliği ve kanalı doğrulanamadı.",
    "network": "Sınırlı anonim HTTPS isteği tamamlanamadı; otomatik yeniden deneme yok.",
    "access": "Kick anonim erişimi reddetti; erişim engeli aşılmadı.",
    "unsafe_url": "Kaynak güvenilir, herkese açık HTTPS adresi sınırını aşıyor.",
    "media": "Yerel örneğin süre, çözünürlük veya ses doğrulaması başarısız.",
    "invalid_state": "Kaydedilmiş örnek bilgisi geçersiz veya değiştirilmiş.",
    "internal": "Örnek tamamlanamadı; kısmi örnek dosyaları temizlendi.",
}


class SampleError(Blocked):
    def __init__(self, code):
        self.code = code if code in MESSAGES else "internal"
        super().__init__(MESSAGES[self.code])


def _number(value, low, high):
    return (type(value) in (int, float) and math.isfinite(value)
            and low <= value <= high)


def validate_request(cfg, payload):
    """Local validation only. This is safe while global automation is paused."""
    if not isinstance(payload, dict) or set(payload) - REQUEST_KEYS:
        raise ValueError("Örnek isteğinde yalnızca kaynak, zaman, kalite ve sınır alanları kullanılabilir")
    source = canonical_url(payload.get("source"))
    channel = str(cfg.get("channel_slug", "")).lower().strip()
    if not CHANNEL.fullmatch(channel) or source.split("/")[3] != channel:
        raise ValueError("Örnek yapılandırılmış Kick kanalına ait olmalı")
    result = {"source": source, "start_seconds": payload.get("start_seconds", 0),
              "duration_seconds": payload.get("duration_seconds", 30),
              "max_height": payload.get("max_height", 360),
              "max_download_bytes": payload.get("max_download_bytes", DEFAULT_BODY_BYTES),
              "timeout_seconds": payload.get("timeout_seconds", 180)}
    if not _number(result["start_seconds"], 0, 7 * 86400 - 60):
        raise ValueError("Örnek başlangıcı sonlu ve 0–604740 saniye arasında olmalı")
    for name, low, high in (("duration_seconds", 30, 60),
                            ("max_download_bytes", MIB, MAX_BODY_BYTES),
                            ("timeout_seconds", 30, 300)):
        if type(result[name]) is not int or not low <= result[name] <= high:
            raise ValueError(f"{name}: {low}–{high} aralığında tam sayı gerekli")
    if type(result["max_height"]) is not int or result["max_height"] not in (360, 480):
        raise ValueError("Örnek kalite tavanı 360 veya 480 olmalı")
    return result


def _digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, ensure_ascii=True,
                                    separators=(",", ":"), allow_nan=False).encode()).hexdigest()


def _linked(path):
    try:
        value = Path(path).lstat()
    except FileNotFoundError:
        return False
    return stat.S_ISLNK(value.st_mode) or bool(getattr(value, "st_file_attributes", 0) & 0x400)


def _ordinary(value):
    return (stat.S_ISREG(value.st_mode) and value.st_nlink == 1
            and not getattr(value, "st_file_attributes", 0) & 0x400)


def _name(name):
    if (not isinstance(name, str) or not name or name in (".", "..")
            or any(char in name for char in ("/", "\\", ":", "\x00"))):
        raise SampleError("invalid_state")
    return name


class _SampleScope:
    """Pin every ancestor and confine mutations to the original sample directory.

    The storage primitive supplies POSIX no-follow dirfds and Windows handles
    that deny directory rename/reparse substitution. No cleanup/error write is
    allowed after the visible directory chain changes.
    """
    def __init__(self, folder, expected=None):
        self.folder = Path(folder).absolute()
        self.expected, self.directory = expected, None

    def __enter__(self):
        try:
            self.directory = _Dir(self.folder).__enter__()
            self.directory.assert_current()
            current, identity = Path(self.folder.parts[0]), []
            for part in (None, *self.folder.parts[1:]):
                if part is not None:
                    current /= part
                value = current.lstat()
                identity.append((value.st_dev, value.st_ino))
            self.identity = tuple(identity)
            if self.expected is not None and self.identity != self.expected:
                raise ValueError
            self.check()
            return self
        except (OSError, ValueError):
            self.__exit__()
            raise SampleError("invalid_state") from None

    def __exit__(self, *args):
        if self.directory is not None:
            self.directory.__exit__()
            self.directory = None

    def check(self):
        try:
            if self.directory is None:
                raise ValueError
            self.directory.assert_current()
        except (OSError, ValueError):
            raise SampleError("invalid_state") from None

    def lstat(self, name):
        self.check()
        return self.directory.lstat(_name(name))

    def open_read(self, name):
        self.check()
        try:
            fd = self.directory.open_file(_name(name))
            if not _ordinary(os.fstat(fd)):
                os.close(fd)
                raise SampleError("invalid_state")
            return fd
        except (OSError, ValueError):
            raise SampleError("invalid_state") from None

    def create(self, name, flags=os.O_WRONLY):
        self.check()
        name = _name(name)
        flags |= os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0)
        if os.name == "nt":
            return os.open(self.folder / name, flags, 0o600)
        return os.open(name, flags, 0o600, dir_fd=self.directory.fd)

    def mkdir(self, name):
        self.check()
        name = _name(name)
        if os.name == "nt":
            os.mkdir(self.folder / name, mode=0o700)
        else:
            os.mkdir(name, mode=0o700, dir_fd=self.directory.fd)
        value = self.directory.lstat(name)
        if not stat.S_ISDIR(value.st_mode) or getattr(value, "st_file_attributes", 0) & 0x400:
            raise SampleError("invalid_state")
        return self.identity + ((value.st_dev, value.st_ino),)

    def unlink(self, name, *, missing_ok=True):
        self.check()
        name = _name(name)
        try:
            before = self.directory.lstat(name)
        except FileNotFoundError:
            if missing_ok:
                return
            raise
        if not _ordinary(before):
            raise SampleError("invalid_state")
        if os.name == "nt":
            import ctypes
            handle = _win_open(self.folder / name, delete=True)
            try:
                self.check()
                disposition = ctypes.c_ubyte(1)
                if not _win_api().SetFileInformationByHandle(handle, 4, ctypes.byref(disposition), ctypes.sizeof(disposition)):
                    raise OSError(ctypes.get_last_error(), "Sample file could not be removed")
            finally:
                _win_api().CloseHandle(handle)
        else:
            # A final-component symlink cannot redirect unlinkat. Directory
            # descriptors prevent any ancestor substitution from escaping scope.
            os.unlink(name, dir_fd=self.directory.fd)

    def replace(self, source, target):
        self.check()
        source, target = _name(source), _name(target)
        if not _ordinary(self.directory.lstat(source)):
            raise SampleError("invalid_state")
        try:
            existing = self.directory.lstat(target)
        except FileNotFoundError:
            pass
        else:
            if not _ordinary(existing):
                raise SampleError("invalid_state")
        if os.name == "nt":
            os.replace(self.folder / source, self.folder / target)
        else:
            os.replace(source, target, src_dir_fd=self.directory.fd, dst_dir_fd=self.directory.fd)

    def process_directory(self):
        self.check()
        if os.name == "nt":
            return str(self.folder), {}
        for root in ("/proc/self/fd", "/dev/fd"):
            value = f"{root}/{self.directory.fd}"
            if os.path.isdir(value):
                return value, {"pass_fds": (self.directory.fd,)}
        raise SampleError("invalid_state")


@contextlib.contextmanager
def _scope(folder, current=None, expected=None):
    if current is not None:
        if current.folder != Path(folder).absolute() or (expected is not None and expected != current.identity):
            raise SampleError("invalid_state")
        current.check()
        yield current
        current.check()
    else:
        with _SampleScope(folder, expected) as opened:
            yield opened
            opened.check()


def _mkdir_path(path):
    path = Path(path).absolute()
    if path.parent != path and not path.parent.exists():
        _mkdir_path(path.parent)
    if path.parent != path:
        with _SampleScope(path.parent) as parent:
            try:
                parent.mkdir(path.name)
            except FileExistsError:
                pass
    with _SampleScope(path):
        pass


def _write(folder, value, *, scope=None, expected=None):
    """Atomic manifest write through a pinned directory, including error paths."""
    with _scope(folder, scope, expected) as current:
        temporary = "manifest." + uuid.uuid4().hex + ".tmp"
        try:
            with os.fdopen(current.create(temporary), "w", encoding="utf-8") as handle:
                json.dump(value, handle, ensure_ascii=False, allow_nan=False)
                handle.flush()
                os.fsync(handle.fileno())
            current.replace(temporary, "manifest.json")
        finally:
            # A changed scope is preserved for inspection. Never follow a new
            # folder/ancestor to clean up this temporary or write another error.
            current.unlink(temporary)


def _root(cfg, create=False):
    try:
        data = Path(cfg["data_dir"]).absolute()
        for item in (*reversed(data.parents), data):
            if _linked(item) or (item.exists() and not item.is_dir()):
                raise ValueError
        root = data / "samples"
        if _linked(root) or (root.exists() and not root.is_dir()):
            raise ValueError
        if create:
            _mkdir_path(data)
            _mkdir_path(root)
        return root
    except (KeyError, TypeError, ValueError, OSError):
        raise SampleError("invalid_state") from None


def _file(folder, name, *, exists=False):
    folder, name = Path(folder), _name(name)
    path = folder / name
    if (any(_linked(item) for item in (*folder.parents, folder)) or _linked(path) or path.parent != folder
            or (path.exists() and not stat.S_ISREG(path.lstat().st_mode))
            or (exists and not path.exists())):
        raise SampleError("invalid_state")
    return path


def _folder(cfg, sample_id):
    if not isinstance(sample_id, str) or not ID.fullmatch(sample_id):
        raise ValueError("Örnek kimliği geçersiz")
    folder = _root(cfg) / sample_id
    if _linked(folder) or not folder.is_dir():
        raise SampleError("invalid_state")
    return folder


class _RunLock:
    """One OS-held sample lock per data directory; never a stale PID lock."""
    def __init__(self, root):
        self.path = _file(root, ".run.lock")
        self.fd = None
        self.scope = None

    def __enter__(self):
        try:
            self.scope = _SampleScope(self.path.parent).__enter__()
            created = False
            try:
                self.fd = self.scope.create(self.path.name, flags=os.O_RDWR)
                created = True
            except FileExistsError:
                # Opening an existing empty/hardlinked lock must not write a
                # byte into an unrelated file. The existing lock is read only.
                self.fd = self.scope.open_read(self.path.name)
            opened, named = os.fstat(self.fd), self.scope.lstat(self.path.name)
            if (not _ordinary(opened) or not _ordinary(named)
                    or (opened.st_dev, opened.st_ino) != (named.st_dev, named.st_ino)):
                raise SampleError("invalid_state")
            if opened.st_size == 0 and created:
                os.write(self.fd, b"0")
                os.close(self.fd)
                self.fd = None
                # Existing lock readers must have compatible Windows sharing;
                # the exclusive create handle is needed only for initialization.
                self.fd = self.scope.open_read(self.path.name)
            elif opened.st_size == 0:
                raise SampleError("invalid_state")
            os.lseek(self.fd, 0, os.SEEK_SET)
            if os.name == "nt":
                import msvcrt
                msvcrt.locking(self.fd, msvcrt.LK_NBLCK, 1)
            else:
                import fcntl
                fcntl.flock(self.fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except (OSError, BlockingIOError):
            if self.fd is not None:
                os.close(self.fd)
            self.fd = None
            if self.scope is not None:
                self.scope.__exit__()
                self.scope = None
            raise Blocked("Bu veri klasöründe başka bir örnek çalışıyor") from None
        except BaseException:
            if self.fd is not None:
                os.close(self.fd)
            self.fd = None
            if self.scope is not None:
                self.scope.__exit__()
                self.scope = None
            raise
        return self

    def __exit__(self, *args):
        try:
            if self.fd is not None:
                try:
                    if os.name == "nt":
                        import msvcrt
                        os.lseek(self.fd, 0, os.SEEK_SET)
                        msvcrt.locking(self.fd, msvcrt.LK_UNLCK, 1)
                    else:
                        import fcntl
                        fcntl.flock(self.fd, fcntl.LOCK_UN)
                finally:
                    os.close(self.fd)
                    self.fd = None
        finally:
            if self.scope is not None:
                self.scope.__exit__()
                self.scope = None


def create_plan(cfg, payload, *, _root_scope=None):
    request = validate_request(cfg, payload)
    root = _root(cfg, create=True)
    sample_id = uuid.uuid4().hex
    folder = root / sample_id
    with _scope(root, _root_scope) as parent:
        expected = parent.mkdir(sample_id)
    now = time.time()
    value = {"version": 1, "id": sample_id, "status": "planned", "stage": "planned",
             "request": request, "created_at": now, "updated_at": now,
             "downloaded_bytes": 0, "request_body_bytes": 0, "http_body_bytes": 0,
             "requests_count": 0, "segments_downloaded": 0,
             "source_signature": _digest(request["source"]),
             "settings_signature": _digest({k: v for k, v in request.items() if k != "source"}),
             "error_code": None, "message": MESSAGES["planned"], "output": None}
    _write(folder, value, expected=expected)
    return value


def _json(data, code):
    def pairs(rows):
        result = {}
        for key, value in rows:
            if key in result:
                raise ValueError
            result[key] = value
        return result
    try:
        return json.loads(data, object_pairs_hook=pairs,
                          parse_constant=lambda value: (_ for _ in ()).throw(ValueError()))
    except (ValueError, TypeError, UnicodeError, RecursionError):
        raise SampleError(code) from None


def _manifest(cfg, folder, *, scope=None):
    try:
        with _scope(folder, scope) as current:
            identity = current.identity
            with os.fdopen(current.open_read("manifest.json"), "rb") as handle:
                before = os.fstat(handle.fileno())
                if not 0 < before.st_size <= 16384:
                    raise ValueError
                raw = handle.read(before.st_size + 1)
                after = os.fstat(handle.fileno())
                if len(raw) != before.st_size or (before.st_size, before.st_mtime_ns) != (after.st_size, after.st_mtime_ns):
                    raise ValueError
            value = _json(raw, "invalid_state")
        fields = {"version", "id", "status", "stage", "request", "created_at", "updated_at",
                  "downloaded_bytes", "request_body_bytes", "http_body_bytes", "requests_count",
                  "segments_downloaded", "source_signature", "settings_signature", "error_code",
                  "message", "output"}
        if not isinstance(value, dict) or set(value) != fields:
            raise ValueError
        request = value["request"]
        # Old samples remain inspectable after selecting another channel. A new
        # run separately checks the current channel before any remote request.
        source = canonical_url(request.get("source"))
        checked = validate_request(dict(cfg, channel_slug=source.split("/")[3]), request)
        if (type(value["version"]) is not int or value["version"] != 1
                or value["id"] != folder.name or value["status"] not in STATUSES
                or value["stage"] not in STAGES or request != checked
                or value["source_signature"] != _digest(source)
                or value["settings_signature"] != _digest({k: v for k, v in checked.items() if k != "source"})
                or any(not _number(value[k], 0, 10**12) for k in ("created_at", "updated_at"))
                or value["updated_at"] < value["created_at"]):
            raise ValueError
        for key, cap in (("downloaded_bytes", request["max_download_bytes"]),
                         ("request_body_bytes", request["max_download_bytes"]),
                         ("http_body_bytes", request["max_download_bytes"]),
                         ("requests_count", MAX_REQUESTS), ("segments_downloaded", MAX_SELECTED_SEGMENTS)):
            if type(value[key]) is not int or not 0 <= value[key] <= cap:
                raise ValueError
        if value["http_body_bytes"] != value["downloaded_bytes"] + value["request_body_bytes"]:
            raise ValueError
        code = value["error_code"]
        expected = code or value["status"]
        if expected not in MESSAGES or value["message"] != MESSAGES[expected]:
            raise ValueError
        if value["status"] in ("planned", "running", "ready"):
            if code is not None:
                raise ValueError
        elif code is None:
            raise ValueError
        if value["status"] != "running" and value["stage"] != value["status"]:
            raise ValueError
        output = value["output"]
        if value["status"] == "ready":
            if (not isinstance(output, dict) or set(output) != {"file", "size", "sha256", "duration", "width", "height", "audio"}
                    or output["file"] != "sample.mp4" or type(output["size"]) is not int
                    or not 0 < output["size"] <= MAX_OUTPUT_BYTES
                    or not isinstance(output["sha256"], str) or not SHA.fullmatch(output["sha256"])
                    or not _number(output["duration"], 29.75, 60.25)
                    or abs(output["duration"] - request["duration_seconds"]) > 0.25
                    or type(output["width"]) is not int or type(output["height"]) is not int
                    or not 2 <= output["width"] <= math.ceil(request["max_height"] * 16 / 9)
                    or not 2 <= output["height"] <= request["max_height"] or output["audio"] is not True):
                raise ValueError
            with _scope(folder, scope, identity) as current:
                media = current.lstat("sample.mp4")
                if not _ordinary(media) or media.st_size != output["size"]:
                    raise ValueError
        elif output is not None:
            raise ValueError
        with _scope(folder, scope, identity):
            pass
        return value
    except (OSError, ValueError, TypeError, KeyError, AttributeError):
        raise SampleError("invalid_state") from None


def get_sample(cfg, sample_id):
    folder = _folder(cfg, sample_id)
    with _SampleScope(folder) as scope:
        value = _manifest(cfg, folder, scope=scope)
        if value["status"] == "running":
            try:
                with _RunLock(_root(cfg)):
                    # Re-read while holding the lock: another run may have finished.
                    value = _manifest(cfg, folder, scope=scope)
                    if value["status"] == "running":
                        _cleanup(folder, scope=scope)
                        value.update(status="interrupted", stage="interrupted", error_code="interrupted",
                                     message=MESSAGES["interrupted"], updated_at=time.time())
                        _write(folder, value, scope=scope)
            except Blocked as exc:
                if isinstance(exc, SampleError):
                    raise
    return value


def list_samples(cfg, limit=50):
    if type(limit) is not int or not 1 <= limit <= 100:
        raise ValueError("Örnek liste sınırı 1–100 olmalı")
    root = _root(cfg)
    if not root.exists():
        return []
    result = []
    # Bounded local inventory; no unbounded traversal or link following.
    with os.scandir(root) as entries:
        for index, entry in enumerate(entries):
            if index >= 2000:
                raise SampleError("invalid_state")
            if ID.fullmatch(entry.name) and entry.is_dir(follow_symlinks=False):
                try:
                    result.append(get_sample(cfg, entry.name))
                except SampleError:
                    # Never return unvalidated strings from a corrupt manifest.
                    result.append({"id": entry.name, "status": "failed", "stage": "failed",
                                   "error_code": "invalid_state", "message": MESSAGES["invalid_state"],
                                   "created_at": 0, "updated_at": 0, "output": None})
    return sorted(result, key=lambda value: (value["created_at"], value["id"]), reverse=True)[:limit]


def sample_file(cfg, sample_id):
    value = get_sample(cfg, sample_id)
    if value["status"] != "ready":
        raise SampleError("invalid_state")
    path = _file(_folder(cfg, sample_id), "sample.mp4", exists=True)
    before = path.stat()
    if sha256(path) != value["output"]["sha256"]:
        raise SampleError("invalid_state")
    after = path.stat()
    if (before.st_size, before.st_mtime_ns) != (after.st_size, after.st_mtime_ns):
        raise SampleError("invalid_state")
    return path


class _ReadOnlyRuntime:
    """Observe an existing pause DB without creating or migrating a queue."""
    def __init__(self, path):
        self.path = path

    @contextlib.contextmanager
    def conn(self):
        if _linked(self.path) or not self.path.is_file():
            raise SampleError("invalid_state")
        uri = "file:" + quote(str(self.path), safe="/:") + "?mode=ro"
        connection = sqlite3.connect(uri, uri=True, timeout=0.2)
        try:
            yield connection
        finally:
            connection.close()


class _Context:
    def __init__(self, cfg, state, folder, db=None, progress=None, stop_event=None, scope=None):
        self.cfg, self.state, self.folder, self.progress = cfg, state, folder, progress
        self.stop_event = stop_event
        self.scope = scope
        with _scope(folder, scope) as current:
            self.folder_identity = current.identity
        path = _root(cfg).parent / "queue.sqlite"
        self.db = db if db is not None else (_ReadOnlyRuntime(path) if path.exists() or _linked(path) else None)
        self.deadline = time.monotonic() + state["request"]["timeout_seconds"]
        self.last_notice = 0.0

    def check(self):
        with _scope(self.folder, self.scope, self.folder_identity):
            pass
        if self.stop_event is not None and self.stop_event.is_set():
            raise Paused("Deneme durduruldu")
        require_active(self.cfg, self.db)
        if time.monotonic() >= self.deadline:
            raise SampleError("timeout")

    @property
    def remaining(self):
        return self.state["request"]["max_download_bytes"] - self.state["http_body_bytes"]

    def charge(self, size, *, outgoing=False):
        if type(size) is not int or size < 0 or size > self.remaining:
            raise SampleError("budget")
        self.state["request_body_bytes" if outgoing else "downloaded_bytes"] += size
        self.state["http_body_bytes"] += size

    def update(self, stage=None, *, force=False):
        self.check()
        if stage:
            self.state["stage"] = stage
        now = time.monotonic()
        if force or stage or now - self.last_notice >= 0.5:
            self.last_notice = now
            self.state["updated_at"] = time.time()
            _write(self.folder, self.state, scope=self.scope, expected=self.folder_identity)
            if self.progress:
                # A callback receives a detached, safe status projection.
                self.progress(json.loads(json.dumps(self.state)))


def _trusted_url(value, origin=None, *, api=False):
    try:
        if (not isinstance(value, str) or not 1 <= len(value) <= 8192
                or any(ord(c) <= 32 or ord(c) >= 127 for c in value) or "\\" in value):
            raise ValueError
        parsed = urlsplit(value)
        host = parsed.hostname
        if (parsed.scheme != "https" or not host or parsed.username or parsed.password
                or parsed.port not in (None, 443) or parsed.fragment or host.endswith(".")):
            raise ValueError
        if api:
            allowed = host == "web.kick.com"
        else:
            allowed = (host in ("stream.kick.com", "vod.kick.com", "web.kick.com")
                       or re.fullmatch(r"[a-z0-9-]+\.cloudfront\.net", host)
                       or re.fullmatch(r"(?:[a-z0-9-]+\.)+playback\.live-video\.net", host))
        if not allowed or (origin is not None and host != urlsplit(origin).hostname):
            raise ValueError
        return value
    except (ValueError, TypeError):
        raise SampleError("unsafe_url") from None


def _is_public_ip(value):
    ip = ipaddress.ip_address(value)
    mapped = getattr(ip, "ipv4_mapped", None)
    if mapped is not None and not _is_public_ip(str(mapped)):
        return False
    return (ip.is_global and not ip.is_private and not ip.is_loopback
            and not ip.is_link_local and not ip.is_multicast
            and not ip.is_reserved and not ip.is_unspecified)


def _resolve(host, ctx):
    """Bound even libc DNS wait; connect to validated IPs, never re-resolve."""
    done, result = threading.Event(), []
    def resolve():
        try:
            result.append(socket.getaddrinfo(host, 443, type=socket.SOCK_STREAM))
        except Exception:
            result.append(None)
        finally:
            done.set()
    threading.Thread(target=resolve, daemon=True, name="sample-dns").start()
    until = min(ctx.deadline, time.monotonic() + 10)
    while not done.wait(0.05):
        ctx.check()
        if time.monotonic() >= until:
            raise SampleError("network")
    ctx.check()
    rows = result[0]
    try:
        if not rows or len(rows) > 32 or any(
                row[0] not in (socket.AF_INET, socket.AF_INET6)
                or not _is_public_ip(row[4][0]) for row in rows):
            raise ValueError
        return tuple(dict.fromkeys((row[0], row[4]) for row in rows))
    except (ValueError, TypeError, IndexError):
        raise SampleError("unsafe_url") from None


class _HeaderFile:
    """No HTTP-layer body read-ahead; bound header/chunk-framing line bytes."""
    def __init__(self, stream, ctx):
        self.stream, self.lines_bytes, self.ctx = stream, 0, ctx
        self.body_read = True

    def readline(self, limit=-1):
        self.ctx.check()
        remaining = MAX_HEADER_BYTES - self.lines_bytes
        if remaining <= 0:
            raise SampleError("network")
        count = min(remaining, limit) if limit >= 0 else remaining
        data = self.stream.readline(count)
        if not isinstance(data, bytes) or len(data) > count:
            raise SampleError("network")
        self.lines_bytes += len(data)
        return data

    def read(self, size=-1):
        # HTTPResponse is always called with a bounded body read size below.
        if size < 0:
            raise SampleError("network")
        if not self.body_read and self.lines_bytes >= MAX_HEADER_BYTES:
            raise SampleError("network")
        result = bytearray()
        while len(result) < size:
            self.ctx.check()
            count = min(16384, size - len(result))
            if self.body_read:
                count = min(count, self.ctx.remaining)
                if count <= 0:
                    raise SampleError("budget")
            else:
                count = min(count, MAX_HEADER_BYTES - self.lines_bytes)
                if count <= 0:
                    raise SampleError("network")
            part = self.stream.read(count)
            if not isinstance(part, bytes) or len(part) > count:
                raise SampleError("network")
            if not part:
                break
            if self.body_read:
                # Charge immediately, including bytes preceding a later socket
                # error. Waiting for HTTPResponse.read() to return loses those.
                self.ctx.charge(len(part))
            else:
                self.lines_bytes += len(part)
            result.extend(part)
        return bytes(result)

    def close(self):
        self.stream.close()

    def flush(self):
        self.stream.flush()

    @property
    def closed(self):
        return self.stream.closed


class _UnbufferedSocket:
    def __init__(self, sock, ctx):
        self.sock, self.ctx = sock, ctx

    def makefile(self, mode):
        return _HeaderFile(self.sock.makefile(mode, buffering=0), self.ctx)


class _Response(http.client.HTTPResponse):
    _counts_body = True

    def __init__(self, sock, ctx, *args, **kwargs):
        super().__init__(_UnbufferedSocket(sock, ctx), *args, **kwargs)

    def _get_chunk_left(self):
        # Chunk-size lines, trailers and CRLF framing are not HTTP body bytes.
        stream = self.fp
        stream.body_read = False
        try:
            return super()._get_chunk_left()
        finally:
            stream.body_read = True


class _Connection(http.client.HTTPSConnection):
    response_class = _Response

    def __init__(self, host, address, ctx):
        self.address, self.ctx, self.watched_socket = address, ctx, None
        super().__init__(host, timeout=min(10, max(0.05, ctx.deadline - time.monotonic())),
                         context=ssl.create_default_context())
        self.response_class = lambda sock, *args, **kwargs: _Response(sock, ctx, *args, **kwargs)

    def connect(self):
        self.ctx.check()
        family, address = self.address
        raw = socket.socket(family, socket.SOCK_STREAM)
        self.watched_socket = raw
        raw.settimeout(self.timeout)
        try:
            raw.connect(address)
            secure = self._context.wrap_socket(raw, server_hostname=self.host, do_handshake_on_connect=False)
            self.watched_socket = self.sock = secure
            secure.settimeout(min(10, max(0.05, self.ctx.deadline - time.monotonic())))
            secure.do_handshake()
        except BaseException:
            raw.close()
            raise

    def abort(self):
        current = self.watched_socket
        if current is not None:
            try:
                current.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            try:
                current.close()
            except OSError:
                pass


def _normalize_candidates(entry):
    if (isinstance(entry, tuple) and len(entry) == 2
            and isinstance(entry[0], int) and isinstance(entry[1], tuple)):
        return (entry,)
    return tuple(entry)


@contextlib.contextmanager
def _open_response(url, method, body, ctx, addresses):
    host = urlsplit(url).hostname
    if host not in addresses:
        addresses[host] = _resolve(host, ctx)
    candidates = _normalize_candidates(addresses[host])
    connection = None
    for index, candidate in enumerate(candidates):
        ctx.check()
        attempt = _Connection(host, candidate, ctx)
        connect_fn = getattr(attempt, "connect", None)
        if connect_fn is None:
            connection = attempt
            break
        stopped, interrupted = threading.Event(), []
        def watch_connect(conn=attempt, stop=stopped, err=interrupted):
            while not stop.wait(0.1):
                try:
                    ctx.check()
                except (Paused, SampleError) as exc:
                    err.append(exc)
                    conn.abort()
                    return
        watcher = threading.Thread(target=watch_connect, daemon=True, name="sample-http-deadline")
        watcher.start()
        try:
            connect_fn()
            connection = attempt
            addresses[host] = (candidate,)
            break
        except (OSError, http.client.HTTPException):
            stopped.set()
            attempt.abort()
            attempt.close()
            watcher.join(timeout=0.5)
            if interrupted:
                raise interrupted[0] from None
            ctx.check()
            if index + 1 == len(candidates):
                raise SampleError("network") from None
        except BaseException:
            stopped.set()
            attempt.abort()
            attempt.close()
            watcher.join(timeout=0.5)
            raise
        finally:
            stopped.set()
            watcher.join(timeout=0.5)
    if connection is None:
        raise SampleError("network")
    stopped, interrupted = threading.Event(), []
    def watch():
        while not stopped.wait(0.1):
            try:
                ctx.check()
            except (Paused, SampleError) as exc:
                interrupted.append(exc)
                connection.abort()
                return
    watcher = threading.Thread(target=watch, daemon=True, name="sample-http-deadline")
    watcher.start()
    response = None
    try:
        parsed = urlsplit(url)
        target = parsed.path or "/"
        if parsed.query:
            target += "?" + parsed.query
        headers = {"Accept-Encoding": "identity", "Connection": "close",
                   "User-Agent": "VOD-Automation-Sample/0.6 (anonymous bounded preview)"}
        if body:
            headers["Content-Type"] = "application/json"
        connection.request(method, target, body=body, headers=headers)
        response = connection.getresponse()
        yield response
    except (OSError, http.client.HTTPException):
        if interrupted:
            raise interrupted[0] from None
        ctx.check()
        raise SampleError("network") from None
    finally:
        stopped.set()
        connection.abort()
        if response is not None:
            response.close()
        connection.close()
        watcher.join(timeout=0.5)


class _HTTP:
    def __init__(self, ctx):
        self.ctx, self.addresses = ctx, {}

    def fetch(self, url, limit, *, api=False, body=None):
        ctx = self.ctx
        original = _trusted_url(url, api=api)
        method = "POST" if body is not None else "GET"
        for redirect in range(MAX_REDIRECTS + 1):
            ctx.check()
            _trusted_url(url, original, api=api)
            if ctx.remaining <= 0:
                raise SampleError("budget")
            if ctx.state["requests_count"] >= MAX_REQUESTS:
                raise SampleError("budget")
            if body:
                ctx.charge(len(body), outgoing=True)
            ctx.state["requests_count"] += 1
            with _open_response(url, method, body, ctx, self.addresses) as response:
                headers = response.getheaders()
                lengths = [v.strip() for k, v in headers if k.lower() == "content-length"]
                encodings = [v.strip().lower() for k, v in headers if k.lower() == "content-encoding"]
                transfer = [v.strip().lower() for k, v in headers if k.lower() == "transfer-encoding"]
                if (len(lengths) > 1 or (lengths and not re.fullmatch(r"[0-9]{1,12}", lengths[0]))
                        or encodings not in ([], ["identity"]) or transfer not in ([], ["chunked"])
                        or (lengths and transfer)):
                    raise SampleError("network")
                length = int(lengths[0]) if lengths else None
                cap = min(limit, 65536) if response.status != 200 else limit
                if length is not None and length > min(cap, ctx.remaining):
                    raise SampleError("budget")
                data = bytearray()
                while length is None or len(data) < length:
                    ctx.check()
                    size = min(16384, cap - len(data), ctx.remaining)
                    if size <= 0:
                        # Never read an extra byte to discover EOF beyond a cap.
                        raise SampleError("budget")
                    try:
                        chunk = response.read(size)
                    except http.client.IncompleteRead as exc:
                        partial = exc.partial
                        if not getattr(response, "_counts_body", False) and isinstance(partial, bytes) and len(partial) <= size:
                            ctx.charge(len(partial))
                        raise SampleError("network") from None
                    if not chunk:
                        if length is not None and len(data) != length:
                            raise SampleError("network")
                        break
                    if not isinstance(chunk, bytes) or len(chunk) > size:
                        raise SampleError("network")
                    if not getattr(response, "_counts_body", False):
                        ctx.charge(len(chunk))
                    data.extend(chunk)
                    ctx.update()
                ctx.check()
                if response.status in (301, 302, 303, 307, 308):
                    location = response.getheader("Location")
                    if (redirect == MAX_REDIRECTS or not isinstance(location, str)
                            or (body is not None and response.status not in (307, 308))):
                        raise SampleError("network")
                    url = _trusted_url(urljoin(url, location), original, api=api)
                    continue
                if response.status in (401, 403):
                    raise SampleError("access")
                if response.status != 200:
                    raise SampleError("network")
                return bytes(data), url
        raise SampleError("network")


def _provider(http, request):
    """Narrow current public playback schema; never guesses another endpoint.

    Reference: yt-dlp/yt_dlp/extractor/kick.py, KickVODIE and KickBaseIE
    (reviewed 2026-12-06). Authentication/impersonation is deliberately excluded.
    """
    video_id = request["source"].rsplit("/", 1)[-1]
    body = b'{"video_player":{"player":{}},"video_session":{},"user_session":{"non_personalised_ads":true}}'
    raw, _ = http.fetch(f"https://web.kick.com/api/v1/stream/{video_id}/playback",
                        MAX_METADATA_BYTES, api=True, body=body)
    playback = _json(raw, "source")
    try:
        creator = playback["video_session"]["creator_id"]
        media = playback["playback_url"]["vod"]
        if not isinstance(creator, str) or not re.fullmatch(r"[0-9]{1,20}", creator):
            raise ValueError
        _trusted_url(media)
        if not urlsplit(media).path.lower().endswith(".m3u8"):
            raise ValueError
        raw, _ = http.fetch(f"https://web.kick.com/api/v1/channels/{creator}/videos",
                            MAX_METADATA_BYTES, api=True)
        listing = _json(raw, "source")
        rows = listing["data"]
        if not isinstance(rows, list) or not 1 <= len(rows) <= 500:
            raise ValueError
        matches = [row for row in rows if isinstance(row, dict) and row.get("id") == video_id]
        if len(matches) != 1:
            raise ValueError
        metadata = matches[0]
        duration = metadata.get("duration")
        if (metadata.get("status") != "public" or metadata.get("is_live") is not False
                or metadata.get("channel", {}).get("slug") != request["source"].split("/")[3]
                or not _number(duration, 30, 7 * 86400)
                or request["start_seconds"] + request["duration_seconds"] > duration):
            raise ValueError
        return media, duration
    except (ValueError, KeyError, TypeError, AttributeError):
        raise SampleError("source") from None


def _lines(data):
    try:
        text = data.decode("utf-8")
        if (not text.startswith("#EXTM3U\n") and not text.startswith("#EXTM3U\r\n")) or any(
                ord(char) < 32 and char not in "\r\n\t" for char in text):
            raise ValueError
        lines = [line.strip() for line in text.splitlines() if line.strip()]
        if len(lines) > 60000 or any(len(line) > 8192 for line in lines):
            raise ValueError
        return lines
    except (UnicodeError, ValueError):
        raise SampleError("unsupported") from None


def _attrs(text):
    result, position = {}, 0
    pattern = re.compile(r'([A-Z0-9-]+)=("[^"\r\n]*"|[^,\s]+)(,|$)')
    while position < len(text):
        match = pattern.match(text, position)
        if match is None or match[1] in result:
            raise SampleError("unsupported")
        value = match[2]
        result[match[1]] = value[1:-1] if value.startswith('"') else value
        position = match.end()
    if not result or text.endswith(","):
        raise SampleError("unsupported")
    return result


def _uri(base, line):
    if not line or line.startswith("#") or "{$" in line:
        raise SampleError("unsupported")
    return _trusted_url(urljoin(base, line))


def _master(data, base, max_height):
    variants, audio_groups, pending = [], {}, None
    seen_tags = set()
    for index, line in enumerate(_lines(data)):
        if index == 0:
            continue
        if pending is not None:
            if line.startswith("#"):
                raise SampleError("unsupported")
            pending["url"] = _uri(base, line)
            variants.append(pending)
            pending = None
            if len(variants) > 100:
                raise SampleError("unsupported")
        elif line.startswith("#EXT-X-STREAM-INF:"):
            attrs = _attrs(line.split(":", 1)[1])
            resolution = re.fullmatch(r"([0-9]{1,5})x([0-9]{1,5})", attrs.get("RESOLUTION", ""))
            bandwidth = attrs.get("BANDWIDTH", "")
            if not resolution or not re.fullmatch(r"[0-9]{1,10}", bandwidth):
                raise SampleError("unsupported")
            pending = {"width": int(resolution[1]), "height": int(resolution[2]),
                       "bandwidth": int(bandwidth), "codecs": attrs.get("CODECS", ""),
                       "audio_group": attrs.get("AUDIO")}
        elif line.startswith("#EXT-X-MEDIA:"):
            attrs = _attrs(line.split(":", 1)[1])
            if attrs.get("TYPE") == "AUDIO":
                group = attrs.get("GROUP-ID")
                if not group or group in audio_groups:
                    raise SampleError("unsupported")
                audio_groups[group] = "URI" not in attrs
            elif attrs.get("TYPE") not in ("VIDEO", "CLOSED-CAPTIONS", "SUBTITLES"):
                raise SampleError("unsupported")
        elif line == "#EXT-X-INDEPENDENT-SEGMENTS" or re.fullmatch(r"#EXT-X-VERSION:[1-7]", line):
            tag = line.split(":", 1)[0]
            if tag in seen_tags:
                raise SampleError("unsupported")
            seen_tags.add(tag)
        elif line.startswith("#EXT-X-I-FRAME-STREAM-INF:"):
            _attrs(line.split(":", 1)[1])  # Never request a separate iframe track.
        elif line.startswith("#EXT-X-SESSION-DATA:"):
            attrs = _attrs(line.split(":", 1)[1])
            if not attrs.get("DATA-ID") or "URI" in attrs:
                raise SampleError("unsupported")
        elif line.startswith("#EXT") or not line.startswith("#"):
            raise SampleError("unsupported")
    if pending is not None or not variants:
        raise SampleError("unsupported")
    eligible = []
    for variant in variants:
        codecs = [c.strip() for c in variant["codecs"].split(",")]
        if (2 <= variant["height"] <= max_height
                and 2 <= variant["width"] <= math.ceil(max_height * 16 / 9)
                and 0 < variant["bandwidth"] <= 5_000_000
                and any(re.fullmatch(r"avc[13]\.[0-9a-fA-F]{6}", c) for c in codecs)
                and any(re.fullmatch(r"mp4a\.40\.[0-9]{1,2}", c) for c in codecs)
                and len(codecs) == 2
                and (variant["audio_group"] is None or audio_groups.get(variant["audio_group"]) is True)):
            eligible.append(variant)
    if not eligible:
        raise SampleError("quality")
    return min(eligible, key=lambda item: (-item["height"], item["bandwidth"], item["width"]))


def _media_playlist(data, base, request):
    segments, position, pending, target, ended = [], 0.0, None, None, False
    seen_tags = set()
    preroll_state, preroll_segments, preroll_duration, preroll_max = "none", 0, 0.0, 0.0
    for index, line in enumerate(_lines(data)):
        if index == 0:
            continue
        if ended:
            raise SampleError("unsupported")
        if line.startswith("#EXTINF:"):
            if pending is not None:
                raise SampleError("unsupported")
            match = re.fullmatch(r"#EXTINF:([0-9]{1,2}(?:\.[0-9]{1,6})?),[^\r\n]*", line)
            if not match:
                raise SampleError("unsupported")
            pending = float(match[1])
            if not 0 < pending <= 20:
                raise SampleError("unsupported")
        elif not line.startswith("#"):
            if pending is None:
                raise SampleError("unsupported")
            uri = _uri(base, line)
            if preroll_state == "open":
                if preroll_segments >= 64 or preroll_duration + pending > 180:
                    raise SampleError("unsupported")
                preroll_segments += 1
                preroll_duration += pending
                preroll_max = max(preroll_max, pending)
                pending = None
                continue
            if len(segments) >= 20000:
                raise SampleError("unsupported")
            if not urlsplit(uri).path.lower().endswith(".ts"):
                raise SampleError("unsupported")
            segments.append({"start": position, "duration": pending, "url": uri})
            position += pending
            pending = None
        elif line == "#EXT-X-DISCONTINUITY":
            if pending is not None:
                raise SampleError("unsupported")
            if preroll_state == "none" and not segments:
                preroll_state = "open"
            elif preroll_state == "open" and preroll_segments > 0:
                preroll_state = "closed"
            else:
                raise SampleError("unsupported")
        elif line == "#EXT-X-ENDLIST":
            ended = True
        elif line.startswith("#EXT-X-TARGETDURATION:"):
            if "target" in seen_tags or not re.fullmatch(r"[0-9]{1,2}", line.split(":", 1)[1]):
                raise SampleError("unsupported")
            seen_tags.add("target")
            target = int(line.split(":", 1)[1])
            if not 1 <= target <= 20:
                raise SampleError("unsupported")
        elif re.fullmatch(r"#EXT-X-(?:VERSION:[1-7]|MEDIA-SEQUENCE:[0-9]{1,12}|DISCONTINUITY-SEQUENCE:[0-9]{1,12}|PLAYLIST-TYPE:(?:VOD|EVENT)|ALLOW-CACHE:(?:YES|NO))", line):
            tag = line.split(":", 1)[0]
            if tag in seen_tags:
                raise SampleError("unsupported")
            seen_tags.add(tag)
        elif re.fullmatch(r"#EXT-X-TWITCH-(?:ELAPSED|TOTAL)-SECS:[0-9]{1,9}(?:\.[0-9]{1,6})?", line):
            tag = line.split(":", 1)[0]
            if tag in seen_tags:
                raise SampleError("unsupported")
            seen_tags.add(tag)
        elif line.startswith("#EXT-X-DATERANGE:"):
            attrs = _attrs(line.split(":", 1)[1])
            if not attrs.get("ID") or not attrs.get("START-DATE") or "URI" in attrs:
                raise SampleError("unsupported")
        elif line == "#EXT-X-INDEPENDENT-SEGMENTS":
            if line in seen_tags:
                raise SampleError("unsupported")
            seen_tags.add(line)
        elif line.startswith("#EXT-X-PROGRAM-DATE-TIME:") and len(line) <= 100:
            try:
                stamp = datetime.fromisoformat(line.split(":", 1)[1].replace("Z", "+00:00"))
                if stamp.tzinfo is None:
                    raise ValueError
            except ValueError:
                raise SampleError("unsupported") from None
        elif line.startswith("#EXT"):
            # Includes encryption, maps/fMP4, byte ranges, discontinuities,
            # gaps, LL-HLS, variables, nested playlists and unknown extensions.
            raise SampleError("unsupported")
    if (not ended or pending is not None or target is None or not segments
            or preroll_state == "open" or preroll_max > target + 0.5
            or any(segment["duration"] < 0.25 for segment in segments[:-1])
            or any(segment["duration"] > target + 0.5 for segment in segments)):
        raise SampleError("unsupported")
    start, end = request["start_seconds"], request["start_seconds"] + request["duration_seconds"]
    if end > position + 0.001:
        raise SampleError("source")
    selected = [segment for segment in segments if segment["start"] < end - 1e-7
                and segment["start"] + segment["duration"] > start + 1e-7]
    if not selected or len(selected) > MAX_SELECTED_SEGMENTS:
        raise SampleError("unsupported")
    return selected, start - selected[0]["start"], position


def _command(ctx, args, *, capture=False):
    ctx.check()
    try:
        with _scope(ctx.folder, ctx.scope, ctx.folder_identity) as scope:
            directory, process_options = scope.process_directory()
            argv = [arg.name if isinstance(arg, Path) and arg.parent == ctx.folder else str(arg) for arg in args]
            with tempfile.TemporaryFile(dir=directory) as out:
                process = subprocess.Popen(argv, cwd=directory, **process_options, stdin=subprocess.DEVNULL,
                                       stdout=out if capture else subprocess.DEVNULL,
                                       stderr=subprocess.DEVNULL,
                                       creationflags=subprocess.CREATE_NO_WINDOW if os.name == "nt" else 0)
                try:
                    while True:
                        ctx.check()
                        if capture and os.fstat(out.fileno()).st_size > 65536:
                            raise SampleError("media")
                        try:
                            partial = scope.lstat("sample.part.mp4")
                        except FileNotFoundError:
                            pass
                        else:
                            if not _ordinary(partial):
                                raise SampleError("invalid_state")
                            if partial.st_size > MAX_OUTPUT_BYTES:
                                raise SampleError("storage")
                        check_space(directory, MIB, ctx.cfg.get("minimum_free_gb", 5))
                        try:
                            process.wait(timeout=0.1)
                            break
                        except subprocess.TimeoutExpired:
                            pass
                    ctx.check()
                    if process.returncode:
                        raise SampleError("media")
                    if capture:
                        out.seek(0)
                        value = out.read(65537)
                        if len(value) > 65536:
                            raise SampleError("media")
                        return value
                finally:
                    if process.poll() is None:
                        process.kill()
                        process.wait(timeout=5)
    except FileNotFoundError:
        raise SampleError("media") from None


def _probe(ctx, path):
    data = _json(_command(ctx, ["ffprobe", "-v", "error", "-protocol_whitelist", "file,pipe",
                               "-format_whitelist", "mpegts,mov", "-show_entries",
                               "format=duration:stream=codec_type,width,height,codec_name:stream_disposition=attached_pic",
                               "-of", "json", path], capture=True), "media")
    try:
        videos = [v for v in data["streams"] if v.get("codec_type") == "video"
                  and not v.get("disposition", {}).get("attached_pic")]
        audio = [v for v in data["streams"] if v.get("codec_type") == "audio"]
        duration = float(data["format"]["duration"])
        if (len(videos) != 1 or len(audio) != 1 or videos[0].get("codec_name") != "h264"
                or audio[0].get("codec_name") != "aac" or not _number(duration, 0.01, 120)
                or type(videos[0].get("width")) is not int or type(videos[0].get("height")) is not int):
            raise ValueError
        return {"duration": duration, "width": videos[0]["width"], "height": videos[0]["height"], "audio": True}
    except (ValueError, KeyError, TypeError, AttributeError):
        raise SampleError("media") from None


def _extract(ctx):
    request = ctx.state["request"]
    reserve = ctx.cfg.get("minimum_free_gb", 5)
    if not _number(reserve, 0, 10**6):
        raise SampleError("storage")
    check_space(ctx.folder, request["max_download_bytes"] + MAX_OUTPUT_BYTES + 8 * MIB, reserve)
    http = _HTTP(ctx)
    ctx.update("metadata", force=True)
    master_url, duration = _provider(http, request)
    ctx.update("playlist")
    body, master_url = http.fetch(master_url, MAX_PLAYLIST_BYTES)
    variant = _master(body, master_url, request["max_height"])
    body, variant_url = http.fetch(variant["url"], MAX_PLAYLIST_BYTES)
    segments, offset, playlist_duration = _media_playlist(body, variant_url, request)
    if abs(playlist_duration - duration) > max(3, duration * 0.02):
        raise SampleError("source")
    span = sum(segment["duration"] for segment in segments)
    if math.ceil(variant["bandwidth"] * span / 8) > ctx.remaining:
        raise SampleError("budget")
    ctx.update("download")
    source = _file(ctx.folder, "input.ts")
    with _scope(ctx.folder, ctx.scope, ctx.folder_identity) as scope, os.fdopen(scope.create("input.ts"), "wb") as target:
        for segment in segments:
            ctx.check()
            check_space(ctx.folder, min(MAX_SEGMENT_BYTES, ctx.remaining) + MAX_OUTPUT_BYTES + MIB, reserve)
            data, _ = http.fetch(segment["url"], MAX_SEGMENT_BYTES)
            if (len(data) < 188 * 3 or len(data) % 188
                    or any(data[position] != 0x47 for position in range(0, len(data), 188))):
                raise SampleError("unsupported")
            target.write(data)
            ctx.state["segments_downloaded"] += 1
            ctx.update(force=True)
        target.flush()
        os.fsync(target.fileno())
    ctx.update("encode")
    actual = _probe(ctx, source)
    if (actual["width"] != variant["width"] or actual["height"] != variant["height"]
            or abs(actual["duration"] - span) > 1):
        raise SampleError("quality")
    partial = _file(ctx.folder, "sample.part.mp4")
    ceiling = 750 if request["max_height"] == 360 else 1100
    _command(ctx, ["ffmpeg", "-nostdin", "-v", "error", "-n", "-protocol_whitelist", "file,pipe",
                   "-format_whitelist", "mpegts", "-i", source, "-ss", f"{offset:.6f}",
                   "-t", request["duration_seconds"], "-map", "0:v:0", "-map", "0:a:0",
                   "-map_metadata", "-1", "-map_chapters", "-1", "-sn", "-dn", "-threads", "1",
                   "-vf", "scale=trunc(iw/2)*2:trunc(ih/2)*2,setsar=1,fps=30",
                   "-c:v", "libx264", "-preset", "veryfast", "-crf", "28", "-pix_fmt", "yuv420p",
                   "-maxrate", f"{ceiling}k", "-bufsize", f"{ceiling * 2}k", "-c:a", "aac",
                   "-b:a", "64k", "-ac", "2", "-movflags", "+faststart", "-fs", MAX_OUTPUT_BYTES, partial])
    output = _probe(ctx, partial)
    if (abs(output["duration"] - request["duration_seconds"]) > 0.25
            or output["width"] != actual["width"] // 2 * 2
            or output["height"] != actual["height"] // 2 * 2
            or not 0 < partial.stat().st_size <= MAX_OUTPUT_BYTES):
        raise SampleError("media")
    ctx.check()
    final = _file(ctx.folder, "sample.mp4")
    if final.exists():
        raise SampleError("invalid_state")
    with _scope(ctx.folder, ctx.scope, ctx.folder_identity) as scope:
        digest = hashlib.sha256()
        with os.fdopen(scope.open_read("sample.part.mp4"), "rb") as handle:
            before = os.fstat(handle.fileno())
            for block in iter(lambda: handle.read(MIB), b""):
                digest.update(block)
            after = os.fstat(handle.fileno())
            if (before.st_size, before.st_mtime_ns) != (after.st_size, after.st_mtime_ns):
                raise SampleError("invalid_state")
        output.update(file="sample.mp4", size=before.st_size, sha256=digest.hexdigest())
        scope.replace("sample.part.mp4", "sample.mp4")
    return output


def _cleanup(folder, *, ready=False, scope=None):
    with _scope(folder, scope) as current:
        for name in ("input.ts", "sample.part.mp4") + (() if ready else ("sample.mp4",)):
            current.unlink(name)


def run(cfg, request, progress=None, *, db=None, stop_event=None):
    """Run one explicit plan synchronously, returning its persisted terminal state.

    ``request`` is a plan ID or a validated payload. Plans can run only once.
    There is no startup execution, automatic retry/resume or upload side effect.
    Invalid IDs, malformed state and competing runs raise before execution;
    expected operational failures return ``failed``/``paused`` status.
    """
    root = _root(cfg, create=True)
    with _RunLock(root) as lock:
        state = create_plan(cfg, request, _root_scope=lock.scope) if isinstance(request, dict) else _manifest(cfg, _folder(cfg, request))
        folder = _folder(cfg, state["id"])
        with _SampleScope(folder) as scope:
            lock.scope.check()
            state = _manifest(cfg, folder, scope=scope)
            if state["status"] != "planned":
                raise Blocked("Bu örnek daha önce çalıştırıldı; yeni bir örnek planı oluşturun")
            with scope.directory.entries() as entries:
                if any(entry.name != "manifest.json" for entry in entries):
                    raise SampleError("invalid_state")
            ctx = _Context(cfg, state, folder, db, progress, stop_event, scope=scope)
            try:
                validate_request(cfg, state["request"])
                ctx.check()
                state.update(status="running", message=MESSAGES["running"])
                output = _extract(ctx)
                ctx.check()
                _cleanup(folder, ready=True, scope=scope)
                state.update(status="ready", stage="ready", message=MESSAGES["ready"], output=output)
            except Paused:
                _cleanup(folder, scope=scope)
                state.update(status="paused", stage="paused", error_code="paused", message=MESSAGES["paused"], output=None)
            except Exception as exc:
                _cleanup(folder, scope=scope)
                code = exc.code if isinstance(exc, SampleError) else "storage" if isinstance(exc, WaitingForSpace) else "internal"
                state.update(status="failed", stage="failed", error_code=code, message=MESSAGES[code], output=None)
            state["updated_at"] = time.time()
            _write(folder, state, scope=scope)
            if progress:
                try:
                    progress(json.loads(json.dumps(state)))
                except Exception:
                    pass  # A UI callback cannot change the committed result.
            return state
