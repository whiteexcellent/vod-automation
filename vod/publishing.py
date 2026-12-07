"""Local publication preferences and immutable, verified custom cover assets.

No helper in this module starts network activity. Template dates use Turkey's
fixed UTC+03 offset: source timestamp first, then the job's creation timestamp.
Resolved titles are whitespace-normalized and truncated to 100 characters.
Custom images retain the exact chosen bytes; the 2 MiB limit is this app's
storage/transfer budget, not a statement about every YouTube upload limit.
"""

from __future__ import annotations

import hashlib
import io
import json
import math
import os
import re
import stat
import string
import tempfile
import threading
import time
import warnings
from datetime import datetime, timedelta, timezone
from pathlib import Path

from .errors import Blocked
from .media import artifact_path, check_space, clean_text

SETTINGS = "publishing_control"
MAX_COVER_BYTES = 2 * 1024 * 1024
MAX_COVER_SIDE = 8192
MAX_COVER_PIXELS = 16_000_000
MAX_TEMPLATE_LENGTH = 250
MAX_TEMPLATE_BYTES = 1024
TURKEY = timezone(timedelta(hours=3))
ASSET_ID = re.compile(r"([0-9a-f]{64})\.(jpg|png)")
FIELDS = frozenset(("source_title", "channel", "date"))
_WRITE_LOCK = threading.Lock()
EDITABLE = frozenset(("title_template", "thumbnail_mode", "thumbnail_asset"))
PROFILE_FIELDS = EDITABLE | {"version", "privacy", "revision", "updated_at"}
RECORD_FIELDS = frozenset(("file", "size", "sha256", "mime", "width", "height"))


def _template(value):
    if not isinstance(value, str) or not 1 <= len(value) <= MAX_TEMPLATE_LENGTH:
        raise ValueError("Başlık şablonu 1–250 karakter olmalı")
    try:
        encoded = value.encode("utf-8")
        parsed = list(string.Formatter().parse(value))
    except (ValueError, UnicodeError):
        raise ValueError("Başlık şablonunun parantezleri veya metni geçersiz") from None
    if len(encoded) > MAX_TEMPLATE_BYTES or any(ord(c) < 32 for c in value) or "<" in value or ">" in value:
        raise ValueError("Başlık şablonu tek satır olmalı; açı parantezi veya kontrol karakteri içeremez")
    for _, field, spec, conversion in parsed:
        if field is not None and (field not in FIELDS or spec or conversion is not None):
            raise ValueError("Başlıkta yalnızca {source_title}, {channel} ve {date} kullanılabilir")
    # Formatter treats {date:} exactly like {date}; the public contract rejects
    # every explicit format specification, including an empty one.
    index = 0
    while index < len(value):
        if value[index:index + 2] in ("{{", "}}"):
            index += 2
        elif value[index] == "{":
            end = value.find("}", index + 1)
            if end < 0 or value[index + 1:end] not in FIELDS:
                raise ValueError("Başlıkta yalnızca {source_title}, {channel} ve {date} kullanılabilir")
            index = end + 1
        else:
            index += 1
    if not value.strip():
        raise ValueError("Başlık şablonu boş olamaz")
    return parsed


def _finite_stamp(value):
    if type(value) not in (int, float):
        return False
    try:
        return math.isfinite(value) and 0 <= value <= 253402289999
    except OverflowError:
        return False


def _plain_title(value, *, source=False):
    if not isinstance(value, str):
        raise ValueError("Başlık metin olmalı")
    if source:
        value = clean_text(value, 1000).replace("<", "").replace(">", "")
    elif "<" in value or ">" in value or any(ord(c) < 32 for c in value):
        raise ValueError("Başlık açı parantezi veya kontrol karakteri içeremez")
    value = " ".join(value.split())[:100].rstrip()
    try:
        value.encode("utf-8")
    except UnicodeError:
        raise ValueError("Başlık metni geçersiz") from None
    if not value:
        raise ValueError("Başlık boş olamaz")
    return value


def _render(template, cfg, job, source_title, source_timestamp=None):
    parsed = _template(template)
    source = _plain_title(source_title or "FiveM RP", source=True)
    channel = clean_text(cfg.get("channel_slug") or "kanal", 100).replace("<", "").replace(">", "")
    values = {"source_title": source, "channel": channel}
    if any(field == "date" for _, field, _, _ in parsed):
        timestamp = source_timestamp if _finite_stamp(source_timestamp) else job.get("created")
        if not _finite_stamp(timestamp):
            raise Blocked("Başlıktaki tarih için kaynak veya iş oluşturma zamanı gerekli")
        try:
            values["date"] = datetime.fromtimestamp(timestamp, TURKEY).strftime("%Y-%m-%d")
        except (ValueError, OverflowError, OSError):
            raise Blocked("Başlık için kayıt tarihi okunamadı") from None
    return _plain_title("".join(literal + (values[field] if field is not None else "")
                                for literal, field, _, _ in parsed))


def _asset_name(value):
    if not isinstance(value, str) or not ASSET_ID.fullmatch(value):
        raise ValueError("Kapak kimliği geçersiz")
    return value


def _validate_profile(value, *, initial=False):
    if not isinstance(value, dict) or set(value) != PROFILE_FIELDS:
        raise ValueError("Yayın ayarı kaydı geçersiz")
    if value["version"] != 1 or type(value["version"]) is not int or value["privacy"] != "private":
        raise ValueError("Bu yayın akışı yalnızca gizli görünürlüğü destekler")
    _template(value["title_template"])
    mode, asset = value["thumbnail_mode"], value["thumbnail_asset"]
    if mode not in ("generated", "custom") or (mode == "generated" and asset is not None):
        raise ValueError("Kapak seçimi geçersiz")
    if mode == "custom":
        _asset_name(asset)
    revision = value["revision"]
    if type(revision) is not int or not (0 if initial else 1) <= revision <= 2**63 - 1:
        raise ValueError("Yayın ayarı sürümü geçersiz")
    if initial and revision == 0 and value["updated_at"] is None:
        return dict(value)
    if not _finite_stamp(value["updated_at"]):
        raise ValueError("Yayın ayarı zamanı geçersiz")
    return dict(value)


def _default_profile():
    return {"version": 1, "title_template": "{source_title}", "thumbnail_mode": "generated",
            "thumbnail_asset": None, "privacy": "private", "revision": 0, "updated_at": None}


def _read_profile(connection):
    row = connection.execute("SELECT value FROM settings WHERE key=?", (SETTINGS,)).fetchone()
    if row is None:
        return _default_profile()
    try:
        if not isinstance(row[0], str) or len(row[0].encode("utf-8")) > 16384:
            raise ValueError
        return _validate_profile(json.loads(row[0]))
    except (ValueError, TypeError, UnicodeError, OverflowError, RecursionError):
        raise Blocked("Kaydedilmiş yayın ayarları okunamadı; mevcut ayarları inceleyin") from None


def _profile(cfg, db):
    with db.conn() as connection:
        return _read_profile(connection)


def status(cfg, db):
    current = _profile(cfg, db)
    current["thumbnail"] = (asset_info(cfg, current["thumbnail_asset"])
                            if current["thumbnail_mode"] == "custom" else None)
    current["title_example"] = _render(current["title_template"], cfg, {"created": time.time()}, "FiveM RP")
    return current


def save(cfg, db, payload):
    if not isinstance(payload, dict) or not payload or set(payload) - (EDITABLE | {"expected_revision"}):
        raise ValueError("Yalnızca başlık şablonu ve kapak tercihleri değiştirilebilir")
    if not set(payload).intersection(EDITABLE):
        raise ValueError("Kaydedilecek yayın ayarı gerekli")
    expected = payload.get("expected_revision")
    if "expected_revision" in payload and (type(expected) is not int or expected < 0):
        raise ValueError("Yayın ayarı sürümü geçersiz")
    with db.conn() as connection:
        connection.execute("BEGIN IMMEDIATE")
        previous = _read_profile(connection)
        if "expected_revision" in payload and expected != previous["revision"]:
            raise ValueError("Yayın ayarları değişti; sayfayı yenileyip tekrar kaydedin")
        current = dict(previous, **{key: payload[key] for key in EDITABLE if key in payload})
        current.update(revision=previous["revision"] + 1, updated_at=time.time())
        _validate_profile(current)
        if current["thumbnail_mode"] == "custom":
            asset_info(cfg, current["thumbnail_asset"])
        connection.execute("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)",
                           (SETTINGS, json.dumps(current, ensure_ascii=False, allow_nan=False)))
    # Return the saved revision rather than a later concurrent writer's value.
    current["thumbnail"] = (asset_info(cfg, current["thumbnail_asset"])
                            if current["thumbnail_mode"] == "custom" else None)
    current["title_example"] = _render(current["title_template"], cfg, {"created": time.time()}, "FiveM RP")
    return current


def _is_link_or_reparse(path):
    try:
        st = Path(path).lstat()
    except FileNotFoundError:
        return False
    return stat.S_ISLNK(st.st_mode) or bool(getattr(st, "st_file_attributes", 0) & 0x400)


def _covers_root(cfg, *, create=False):
    root = Path(cfg["data_dir"])
    if _is_link_or_reparse(root):
        raise Blocked("Kapak veri klasörü sembolik bağlantı olamaz")
    root = root.resolve()
    covers = root / "covers"
    if _is_link_or_reparse(covers) or covers.resolve().parent != root:
        raise Blocked("Kapak klasörü veri klasörünün dışına çıkamaz")
    if create:
        covers.mkdir(parents=True, exist_ok=True)
    if covers.exists() and (not covers.is_dir() or _is_link_or_reparse(covers)):
        raise Blocked("Kapak yolu bir klasör olmalı")
    return covers


def _inspect_image(raw):
    if not isinstance(raw, bytes) or not 0 < len(raw) <= MAX_COVER_BYTES:
        raise ValueError("Kapak dosyası boş olamaz ve uygulamanın 2 MiB sınırını aşamaz")
    try:
        from PIL import Image
    except ImportError:
        raise Blocked("Kapak doğrulaması için Pillow bağımlılığı gerekli") from None
    try:
        with warnings.catch_warnings():
            warnings.simplefilter("error", Image.DecompressionBombWarning)
            with Image.open(io.BytesIO(raw)) as image:
                kind, (width, height) = image.format, image.size
                if kind not in ("JPEG", "PNG"):
                    raise ValueError("Kapak gerçek JPEG veya PNG görüntüsü olmalı")
                if (not 0 < width <= MAX_COVER_SIDE or not 0 < height <= MAX_COVER_SIDE
                        or width * height > MAX_COVER_PIXELS or getattr(image, "n_frames", 1) != 1):
                    raise ValueError("Kapak tek kare olmalı; kenar 8192 pikseli ve toplam 16 milyon pikseli aşamaz")
                image.verify()
            with Image.open(io.BytesIO(raw)) as decoded:
                decoded.load()
                if decoded.format != kind or decoded.size != (width, height):
                    raise ValueError
    except (OSError, SyntaxError, ValueError, EOFError, Image.DecompressionBombError,
            Image.DecompressionBombWarning):
        raise ValueError("Kapak geçerli, tek kare JPEG/PNG olmalı; boyut veya görüntü sınırı aşıldı") from None
    return {"size": len(raw), "sha256": hashlib.sha256(raw).hexdigest(),
            "mime": "image/jpeg" if kind == "JPEG" else "image/png", "width": width, "height": height}


def _read_cover(path):
    try:
        linfo = path.lstat()
        if (not stat.S_ISREG(linfo.st_mode) or stat.S_ISLNK(linfo.st_mode)
                or linfo.st_nlink != 1 or getattr(linfo, "st_file_attributes", 0) & 0x400):
            raise ValueError
        flags = os.O_RDONLY | getattr(os, "O_BINARY", 0) | getattr(os, "O_NOFOLLOW", 0)
        with os.fdopen(os.open(path, flags), "rb") as handle:
            before = os.fstat(handle.fileno())
            if (not stat.S_ISREG(before.st_mode) or before.st_nlink != 1
                    or getattr(before, "st_file_attributes", 0) & 0x400
                    or not 0 < before.st_size <= MAX_COVER_BYTES):
                raise ValueError
            raw = handle.read(MAX_COVER_BYTES + 1)
            after = os.fstat(handle.fileno())
        if (before.st_size, before.st_mtime_ns) != (after.st_size, after.st_mtime_ns) or len(raw) != before.st_size:
            raise ValueError
        return raw, _inspect_image(raw)
    except (OSError, ValueError):
        raise Blocked("Kapak dosyası eksik, değiştirilmiş veya geçersiz; mevcut dosyayı inceleyin") from None


def cover_path(cfg, asset_id):
    name = _asset_name(asset_id)
    folder = _covers_root(cfg)
    path = artifact_path(folder, name)
    _, info = _read_cover(path)
    expected_ext = "jpg" if info["mime"] == "image/jpeg" else "png"
    if name != info["sha256"] + "." + expected_ext:
        raise Blocked("Kaydedilmiş kapak içeriği kimliğiyle eşleşmiyor; dosya korunuyor")
    return path


def asset_info(cfg, asset_id):
    path = cover_path(cfg, asset_id)
    _, info = _read_cover(path)
    if path.name.split(".", 1)[0] != info["sha256"]:
        raise Blocked("Kapak doğrulama sırasında değişti")
    return {"asset_id": path.name, **info, "url": "/media/covers/" + path.name}


def _write_immutable(path, raw):
    with _WRITE_LOCK:
        if _is_link_or_reparse(path):
            raise Blocked("Kapak çıktı yolu sembolik bağlantı olamaz")
        if path.exists():
            existing, _ = _read_cover(path)
            if existing != raw:
                raise Blocked("Kapak çıktısı zaten var ve içerik farklı; üzerine yazılmadı")
            return
        fd, temporary = tempfile.mkstemp(prefix="cover-write-", suffix=".tmp", dir=path.parent)
        temporary = Path(temporary)
        try:
            with os.fdopen(fd, "wb") as handle:
                handle.write(raw)
                handle.flush()
                os.fsync(handle.fileno())
            try:
                os.link(temporary, path)
            except FileExistsError:
                existing, _ = _read_cover(path)
                if existing != raw:
                    raise Blocked("Kapak çıktısı eşzamanlı değişti; üzerine yazılmadı") from None
        finally:
            temporary.unlink(missing_ok=True)


def store_cover(cfg, raw_bytes):
    info = _inspect_image(raw_bytes)
    suffix = "jpg" if info["mime"] == "image/jpeg" else "png"
    name = info["sha256"] + "." + suffix
    folder = _covers_root(cfg, create=True)
    target = artifact_path(folder, name)
    if not target.exists():
        check_space(folder, len(raw_bytes), cfg.get("minimum_free_gb", 5))
    _write_immutable(target, raw_bytes)
    return asset_info(cfg, name)


def resolve(cfg, db, job, source_title, source_timestamp=None):
    current = _profile(cfg, db)
    review = job.get("review") or {}
    if not isinstance(review, dict):
        raise Blocked("İşin yayın inceleme kaydı geçersiz")
    try:
        title = (_plain_title(review["title"]) if "title" in review else
                 _render(current["title_template"], cfg, job, source_title, source_timestamp))
        mode, asset = current["thumbnail_mode"], current["thumbnail_asset"]
        if "thumbnail_asset" in review:
            asset = review["thumbnail_asset"]
            mode = "generated" if asset is None else "custom"
        if mode == "custom":
            asset_info(cfg, asset)
    except ValueError as exc:
        raise Blocked(str(exc)) from None
    return {"version": 1, "profile_revision": current["revision"], "title": title,
            "privacy": "private", "thumbnail_mode": mode, "thumbnail_asset": asset}


def materialize_cover(cfg, plan, folder):
    if (not isinstance(plan, dict) or type(plan.get("version")) is not int
            or plan["version"] != 1 or plan.get("privacy") != "private"):
        raise Blocked("İşin yayın planı geçersiz")
    mode, asset = plan.get("thumbnail_mode"), plan.get("thumbnail_asset")
    if mode == "generated" and asset is None:
        return None
    if mode != "custom":
        raise Blocked("İşin kapak seçimi geçersiz")
    try:
        source = cover_path(cfg, asset)
    except ValueError:
        raise Blocked("İşin seçilmiş kapak kimliği geçersiz") from None
    raw, info = _read_cover(source)
    if source.name.split(".", 1)[0] != info["sha256"]:
        raise Blocked("Kapak kopyalanmadan önce değişti")
    folder = Path(folder)
    if _is_link_or_reparse(folder):
        raise Blocked("İşin kapak klasörü sembolik bağlantı olamaz")
    folder.mkdir(parents=True, exist_ok=True)
    target = artifact_path(folder, "custom-cover-" + source.name)
    if not target.exists():
        check_space(folder, len(raw), cfg.get("minimum_free_gb", 5))
    _write_immutable(target, raw)
    cover_record(folder, target.name)
    return target.name


def cover_record(folder, name):
    if _is_link_or_reparse(folder):
        raise Blocked("İşin kapak klasörü sembolik bağlantı olamaz")
    path = artifact_path(folder, name)
    _, info = _read_cover(path)
    extension = path.suffix.lower()
    if ((info["mime"] == "image/jpeg" and extension not in (".jpg", ".jpeg"))
            or (info["mime"] == "image/png" and extension != ".png")):
        raise Blocked("Kapak dosyası uzantısı görüntü türüyle eşleşmiyor")
    return {"file": path.name, **info}


def verify_cover(folder, record):
    if (not isinstance(record, dict) or set(record) != RECORD_FIELDS
            or type(record.get("size")) is not int or not 0 < record["size"] <= MAX_COVER_BYTES
            or type(record.get("width")) is not int or type(record.get("height")) is not int
            or not isinstance(record.get("sha256"), str) or not re.fullmatch(r"[0-9a-f]{64}", record["sha256"])):
        raise Blocked("Kapak bütünlük kaydı geçersiz")
    actual = cover_record(folder, record["file"])
    if actual != record:
        raise Blocked("İşin seçilmiş kapak dosyası değişti; yükleme durduruldu")
    return artifact_path(folder, record["file"])
