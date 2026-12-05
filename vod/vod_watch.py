"""Bounded automatic channel archive discovery with durable pending candidates.

The public provider listing is kept separate from queue execution. Existing
archives are imported by default; explicit new-only mode keeps a first baseline.
Lookup failures retain the last successful catalog and all known candidates.
"""

import json
import math
import re
import time
from contextlib import ExitStack

from . import kick_vod
from .errors import Paused
from .locking import WorkerLock
from .runtime import require_active


SCAN_LIMIT = 10  # Queue writes per pass, independent of archive discovery depth.
HISTORY_LIMIT = 500
PENDING_LIMIT = 500
_ACTIVE_KEY = "kick_vod_watch:active_channel"
_SLUG = re.compile(r"[a-z0-9][a-z0-9_-]{0,99}")
_UUID = re.compile(r"[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}")
_MESSAGES = {
    "disabled": "Otomatik VOD takibi kapalı.",
    "waiting": "İlk başarılı arşiv kontrolü bekleniyor.",
    "scanning": "Kanal arşivi kontrol ediliyor ve bulunan VOD'lar kaydediliyor.",
    "baseline": "Yalnızca yeni yayınlar seçildi; mevcut arşiv başlangıç listesine kaydedildi.",
    "idle": "Kanal arşivi kontrol edildi; kuyruğa eklenecek yeni VOD yok.",
    "queued": "Kanal arşivinden bulunan VOD'lar hazırlık kuyruğuna eklendi.",
    "deduplicated": "Bulunan VOD'lar zaten kayıtlı; ikinci bir iş açılmadı.",
    "pending": "Bulunan VOD'lar kaydedildi; kalanlar sonraki kontrolde kuyruğa alınacak.",
    "busy": "Bu veri klasörü için başka bir arşiv kontrolü sürüyor.",
    "invalid_channel": "VOD takibi için geçerli bir Kick kanal adı gerekli.",
    "invalid_settings": "VOD tarama sınırı veya mevcut arşiv seçimi geçersiz.",
    "lookup_failed": "Kick arşivi okunamadı; son liste ve keşfedilen VOD'lar korundu.",
    "invalid_scan": "Arşiv yanıtı doğrulanamadı; önceki liste ve kayıtlar korundu.",
    "enqueue_failed": "VOD kuyruğa eklenemedi; bulunan kayıtlar korunup yeniden denenecek.",
    "state_failed": "İzleme durumu okunamadı veya kaydedilemedi; kontrol tamamlanmadı.",
    "pending_limit": "Bekleyen VOD sınırına ulaşıldı; mevcut kayıtlar işlenirken yeni keşif sınırlandı.",
}
_BLOCKED = frozenset(("invalid_channel", "invalid_settings", "lookup_failed", "invalid_scan",
                      "enqueue_failed", "state_failed", "pending_limit"))


def _channel(cfg):
    value = cfg.get("channel_slug", "")
    if not isinstance(value, str) or not _SLUG.fullmatch(value.strip().lower()):
        raise ValueError("Invalid channel")
    return value.strip().lower()


def _options(cfg):
    limit = cfg.get("kick_vod_scan_limit", 200)
    existing = cfg.get("kick_vod_import_existing", True)
    if type(limit) is not int or not 1 <= limit <= kick_vod.MAX_ARCHIVE_ITEMS or type(existing) is not bool:
        raise ValueError("Invalid archive options")
    return limit, existing


def _key(channel, suffix):
    return "kick_vod_watch:" + channel + ":" + suffix


def _timestamp(value):
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return False
    try:
        return math.isfinite(value) and 0 <= value <= 4102444800
    except OverflowError:
        return False


def _item(value, channel):
    if not isinstance(value, dict):
        raise ValueError("Invalid archive entry")
    video_id = value.get("id")
    if not isinstance(video_id, str) or not _UUID.fullmatch(video_id.lower()):
        raise ValueError("Invalid video ID")
    video_id = video_id.lower()
    if _channel({"channel_slug": value.get("channel_slug")}) != channel:
        raise ValueError("Archive channel mismatch")
    url = kick_vod.canonical_url(value.get("url"))
    if url != "https://kick.com/" + channel + "/videos/" + video_id:
        raise ValueError("Archive URL mismatch")
    title = value.get("title")
    if not isinstance(title, str):
        raise ValueError("Invalid title")
    title = " ".join(title.split()).replace("<", "").replace(">", "")[:100]
    duration, timestamp, date = value.get("duration"), value.get("timestamp"), value.get("upload_date")
    if duration is not None and (not _timestamp(duration) or not 0 < duration <= 7 * 86400):
        raise ValueError("Invalid duration")
    if timestamp is not None and not _timestamp(timestamp):
        raise ValueError("Invalid video timestamp")
    if date is not None and (not isinstance(date, str) or not re.fullmatch(r"\d{8}", date)):
        raise ValueError("Invalid upload date")
    return {"id": video_id, "url": url, "title": title or "FiveM RP", "channel_slug": channel,
            "duration": duration, "timestamp": timestamp, "upload_date": date}


def _rows(values, channel, limit):
    if not isinstance(values, list) or len(values) > limit:
        raise ValueError("Incomplete or oversized archive scan")
    unique = {}
    for value in values:
        item = _item(value, channel)
        unique.setdefault(item["id"], item)
    return list(unique.values())


def _listing(value, channel, limit, now):
    """Project a complete validated provider response into safe persisted fields."""
    if not isinstance(value, dict) or value.get("channel") != channel:
        raise ValueError("Archive channel mismatch")
    if value.get("url") != "https://kick.com/" + channel or value.get("limit") != limit:
        raise ValueError("Archive bounds mismatch")
    if (value.get("coverage") != "provider_listing" or value.get("history_complete") is not False
            or type(value.get("truncated")) is not bool or type(value.get("provider_exhausted")) is not bool):
        raise ValueError("Unverifiable archive coverage")
    items = _rows(value.get("items"), channel, limit)
    counts = {name: value.get(name) for name in ("scanned_count", "excluded_count", "available_count")}
    if any(type(v) is not int or not 0 <= v <= kick_vod.MAX_ARCHIVE_ROWS for v in counts.values()):
        raise ValueError("Invalid archive counts")
    if (counts["available_count"] < len(items) or counts["scanned_count"] <
            counts["excluded_count"] + counts["available_count"]):
        raise ValueError("Inconsistent archive counts")
    if not value["truncated"] and not value["provider_exhausted"]:
        raise ValueError("Incomplete listing was not marked")
    if counts["available_count"] > limit and not value["truncated"]:
        raise ValueError("Limited listing was not marked")
    return {"version": 1, "channel": channel, "url": value["url"], "items": items, "scanned_at": now,
            "truncated": value["truncated"], "limit": limit, "coverage": "provider_listing",
            "history_complete": False, "provider_exhausted": value["provider_exhausted"], **counts}


def _load_catalog(db, channel):
    value = db.setting(_key(channel, "catalog"))
    if value is None:
        return None
    if not isinstance(value, dict) or value.get("version") != 1 or not _timestamp(value.get("scanned_at")):
        raise ValueError("Invalid saved catalog")
    limit = value.get("limit")
    if type(limit) is not int or not 1 <= limit <= kick_vod.MAX_ARCHIVE_ITEMS:
        raise ValueError("Invalid saved catalog limit")
    return _listing(value, channel, limit, value["scanned_at"])


def _load(db, channel):
    active = db.setting(_ACTIVE_KEY)
    if active is not None and (not isinstance(active, str) or not _SLUG.fullmatch(active)):
        raise ValueError("Invalid active channel state")
    # Preserve each channel when switching away and back, including pending work.
    state = db.setting(_key(channel, "state"))
    if state is not None:
        if (not isinstance(state, dict) or state.get("version") not in (1, 2)
                or state.get("channel") != channel or not _timestamp(state.get("initialized_at"))):
            raise ValueError("Invalid watcher state")
        seen, pending = state.get("seen"), state.get("pending")
        if (not isinstance(seen, list) or len(seen) > HISTORY_LIMIT
                or any(not isinstance(v, str) or not _UUID.fullmatch(v) for v in seen)
                or len(set(seen)) != len(seen)
                or not isinstance(pending, list) or len(pending) > PENDING_LIMIT):
            raise ValueError("Invalid watcher history")
        pending = [_item(item, channel) for item in pending]
        pending_ids = [item["id"] for item in pending]
        if len(set(pending_ids)) != len(pending_ids) or set(pending_ids).intersection(seen):
            raise ValueError("Invalid pending history")
        imported = state.get("imported_existing", False)
        if type(imported) is not bool:
            raise ValueError("Invalid import checkpoint")
        # v1 only had baseline/new-only semantics. Enabling import below clears
        # those seen markers once, while the durable jobs table still deduplicates.
        state = dict(state, version=2, seen=list(seen), pending=pending, imported_existing=imported)
    elif active == channel:
        raise ValueError("Active watcher checkpoint missing")
    health = db.setting(_key(channel, "health")) or {}
    if not isinstance(health, dict):
        raise ValueError("Invalid watcher health")
    return active, state, health


def _health(code, now, previous=None, queued=0, existing=0, blocked=0, success=False):
    previous = previous or {}
    last_success = previous.get("last_success_at")
    return {"code": code, "last_scan_at": now,
            "last_success_at": now if success else last_success if _timestamp(last_success) else None,
            "last_queued_count": queued, "last_existing_count": existing,
            "last_blocked_count": blocked}


def _result(cfg, channel, active=None, state=None, health=None, listing=None):
    health = health or {}
    enabled = cfg.get("kick_vod_watch_enabled", False) is True
    initialized = state is not None
    code = health.get("code", "waiting")
    if not isinstance(code, str) or code not in _MESSAGES:
        code = "state_failed"
    if not initialized and code in ("baseline", "idle", "queued", "deduplicated", "pending"):
        code = "waiting"
    try:
        limit, import_existing = _options(cfg)
    except ValueError:
        limit, import_existing, code = 200, False, "invalid_settings"
    if not enabled:
        code = "disabled"
    result = {"enabled": enabled, "channel": channel, "ok": code not in _BLOCKED,
              "initialized": initialized, "state": "blocked" if code in _BLOCKED else code,
              "message": _MESSAGES[code], "error_code": code if code in _BLOCKED else None,
              "pending_count": len(state["pending"]) if initialized else 0,
              "import_existing": import_existing, "scan_limit": limit,
              "catalog_count": len(listing["items"]) if listing else 0,
              "catalog_truncated": listing["truncated"] if listing else False,
              "catalog_scanned_at": listing["scanned_at"] if listing else None,
              "coverage": "provider_listing", "history_complete": False}
    for key in ("last_scan_at", "last_success_at"):
        result[key] = health.get(key) if _timestamp(health.get(key)) else None
    for key in ("last_queued_count", "last_existing_count", "last_blocked_count"):
        value = health.get(key, 0)
        result[key] = value if type(value) is int and 0 <= value <= PENDING_LIMIT else 0
    return result


def status(cfg, db):
    """Return safe health for the configured channel; no pending/history arrays."""
    try:
        channel = _channel(cfg)
    except ValueError:
        return _result(cfg, "", health={"code": "invalid_channel"})
    try:
        active, state, health = _load(db, channel)
        listing = _load_catalog(db, channel)
    except Exception:
        return _result(cfg, channel, health={"code": "state_failed"})
    return _result(cfg, channel, active, state, health, listing)


def catalog(cfg, db):
    """Saved safe discovery data and current job links; does not contact Kick."""
    try:
        channel = _channel(cfg)
        limit, _ = _options(cfg)
    except ValueError:
        return {"ok": False, "error_code": "invalid_channel", "channel": "", "url": "",
                "items": [], "scanned_at": None, "has_snapshot": False, "coverage": "provider_listing",
                "history_complete": False, "truncated": False, "limit": 0, "provider_exhausted": False,
                "scanned_count": 0, "excluded_count": 0, "available_count": 0}
    empty = {"channel": channel, "url": "https://kick.com/" + channel, "items": [], "scanned_at": None,
             "truncated": False, "limit": limit, "coverage": "provider_listing", "history_complete": False,
             "provider_exhausted": False, "scanned_count": 0, "excluded_count": 0, "available_count": 0}
    try:
        value = _load_catalog(db, channel)
        if value is None:
            return dict(empty, ok=True, has_snapshot=False, error_code=None)
        value = {key: val for key, val in value.items() if key != "version"}
        fingerprints = ["kick-vod:" + item["id"] for item in value["items"]]
        jobs = {}
        if fingerprints:
            marks = ",".join("?" for _ in fingerprints)
            with db.conn() as connection:
                rows = connection.execute(
                    f"SELECT fingerprint,id,state,stage,error,next_at FROM jobs WHERE fingerprint IN ({marks})",
                    fingerprints).fetchall()
            jobs = {row["fingerprint"]: dict(row) for row in rows}
        items = []
        for item in value["items"]:
            row = jobs.get("kick-vod:" + item["id"]) or {}
            items.append(dict(item, job_id=row.get("id"), job_state=row.get("state"), job_stage=row.get("stage"),
                              job_error=row.get("error"), job_next_at=row.get("next_at")))
        return dict(value, items=items, ok=True, has_snapshot=True, error_code=None)
    except Exception:
        return dict(empty, ok=False, has_snapshot=False, error_code="state_failed")


def _save(db, channel, health, state=None, activate=False, listing=None):
    values = [(_key(channel, "health"), health)]
    if state is not None:
        values.append((_key(channel, "state"), state))
    if listing is not None:
        values.append((_key(channel, "catalog"), listing))
    if activate:
        values.append((_ACTIVE_KEY, channel))
    with db.conn() as connection:
        connection.execute("BEGIN IMMEDIATE")
        connection.executemany("INSERT OR REPLACE INTO settings(key,value) VALUES (?,?)",
                               [(key, json.dumps(value, ensure_ascii=False, allow_nan=False))
                                for key, value in values])


def _failure(cfg, db, channel, active, state, previous, now, code, listing=None):
    health = _health(code, now, previous, blocked=1)
    try:
        _save(db, channel, health)
    except Exception:
        health["code"] = "state_failed"
    return _result(cfg, channel, active, state, health, listing)


def _drain(cfg, db, state):
    queued = existing = 0
    for row in state["pending"][:SCAN_LIMIT]:
        require_active(cfg, db)
        try:
            _, created = db.enqueue(row["url"], "kick_vod", row["title"],
                                    fingerprint="kick-vod:" + row["id"], with_status=True)
        except Paused:
            raise
        except Exception:
            return queued, existing, True
        queued += int(created)
        existing += int(not created)
        state["pending"].pop(0)
        state["seen"] = ([row["id"]] + [v for v in state["seen"] if v != row["id"]])[:HISTORY_LIMIT]
    return queued, existing, False


def _scan(cfg, db, channel, now):
    limit, import_existing = _options(cfg)
    try:
        active, state, previous = _load(db, channel)
        old_listing = _load_catalog(db, channel)
    except Exception:
        return _failure(cfg, db, channel, None, None, None, now, "state_failed")
    durable_state = dict(state, seen=list(state["seen"]), pending=list(state["pending"])) if state else None
    try:
        require_active(cfg, db)
        value = kick_vod.archive(cfg, limit=limit)
        require_active(cfg, db)
    except Paused:
        raise
    except Exception:
        require_active(cfg, db)
        # Previously discovered work can continue even if the catalog is offline.
        # Its candidate checkpoint was committed before the earlier enqueue pass.
        if state and state["pending"]:
            queued, existing, failed = _drain(cfg, db, state)
            require_active(cfg, db)
            health = _health("enqueue_failed" if failed else "lookup_failed", now, previous,
                             queued, existing, blocked=1)
            try:
                _save(db, channel, health, state)
            except Exception:
                health["code"] = "state_failed"
                state = durable_state
            return _result(cfg, channel, active, state, health, old_listing)
        return _failure(cfg, db, channel, active, state, previous, now, "lookup_failed", old_listing)
    try:
        listing = _listing(value, channel, limit, now)
        rows = listing["items"]
    except Exception:
        return _failure(cfg, db, channel, active, state, previous, now, "invalid_scan", old_listing)
    if state is None:
        state = {"version": 2, "channel": channel, "initialized_at": now,
                 "seen": [], "pending": [], "imported_existing": False}
        if not import_existing:
            state["seen"] = [row["id"] for row in rows]
            health = _health("baseline", now, success=True)
            try:
                _save(db, channel, health, state, activate=True, listing=listing)
            except Exception:
                return _failure(cfg, db, channel, active, None, previous, now, "state_failed", old_listing)
            return _result(cfg, channel, channel, state, health, listing)

    if import_existing and not state["imported_existing"]:
        # Old baseline rows were never queue jobs. Clear only discovery markers;
        # database fingerprints still prevent reuploading already existing jobs.
        state["seen"] = []
        state["imported_existing"] = True
    known = set(state["seen"]) | {row["id"] for row in state["pending"]}
    new = [row for row in reversed(rows) if row["id"] not in known]
    overflow = len(state["pending"]) + len(new) > PENDING_LIMIT
    if not overflow:
        state["pending"].extend(new)
    health = _health("pending_limit" if overflow else "scanning", now, previous)
    try:
        _save(db, channel, health, state, activate=True, listing=listing)
    except Exception:
        return _failure(cfg, db, channel, active, durable_state, previous, now, "state_failed", old_listing)

    durable_state = dict(state, seen=list(state["seen"]), pending=list(state["pending"]))
    queued, existing, failed = _drain(cfg, db, state)
    require_active(cfg, db)
    code = ("enqueue_failed" if failed else "pending_limit" if overflow else "pending" if state["pending"] else
            "queued" if queued else "deduplicated" if existing else "idle")
    health = _health(code, now, previous, queued, existing,
                     len(state["pending"]) if failed else len(new) if overflow else 0,
                     success=not failed and not overflow)
    try:
        _save(db, channel, health, state)
    except Exception:
        health["code"] = "state_failed"
        health["last_success_at"] = previous.get("last_success_at")
        state = durable_state
    return _result(cfg, channel, channel, state, health, listing)


def watch_once(cfg, db, now=None):
    """Discover up to the configured provider-list limit; enqueue at most ten.

    Scheduling belongs to the caller. Existing public archives are included by
    default; explicit new-only mode takes one baseline. Per-channel checkpoints
    survive channel switches. Listing coverage never claims full history.
    """
    now = time.time() if now is None else now
    if not _timestamp(now):
        raise ValueError("now must be a finite Unix timestamp")
    if cfg.get("kick_vod_watch_enabled", False) is not True:
        return status(cfg, db)
    require_active(cfg, db)
    try:
        channel = _channel(cfg)
    except ValueError:
        return _result(cfg, "", health=_health("invalid_channel", now, blocked=1))
    try:
        _options(cfg)
    except ValueError:
        return _result(cfg, channel, health=_health("invalid_settings", now, blocked=1))
    with ExitStack() as stack:
        try:
            stack.enter_context(WorkerLock(db.root, name="vod-watch.lock"))
        except RuntimeError:
            result = status(cfg, db)
            result.update(state="busy", ok=True, error_code=None, message=_MESSAGES["busy"])
            return result
        except OSError:
            result = status(cfg, db)
            result.update(state="blocked", ok=False, error_code="state_failed", message=_MESSAGES["state_failed"])
            return result
        return _scan(cfg, db, channel, now)
