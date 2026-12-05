"""Bounded public-archive discovery, independent of the media/download worker.

The first successful scan is a baseline, not an archive import. Only subsequent
discoveries become jobs. Candidates are durable before enqueue; a crash after
enqueue is recovered through the queue's fingerprint deduplication.
"""

import json
import math
import re
import time
from contextlib import ExitStack

from . import kick_vod
from .locking import WorkerLock


SCAN_LIMIT = 10
HISTORY_LIMIT = 500
PENDING_LIMIT = 500
_ACTIVE_KEY = "kick_vod_watch:active_channel"
_SLUG = re.compile(r"[a-z0-9][a-z0-9_-]{0,99}")
_UUID = re.compile(r"[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}")
_MESSAGES = {
    "disabled": "Otomatik VOD takibi kapalı.",
    "waiting": "İlk başarılı arşiv kontrolü bekleniyor.",
    "scanning": "Arşiv kontrolü ve kuyruk kaydı sürüyor.",
    "baseline": "Başlangıç noktası kaydedildi; mevcut arşiv kuyruğa alınmadı.",
    "idle": "Yeni VOD bulunmadı.",
    "queued": "Yeni VOD kayıtları hazırlık kuyruğuna eklendi.",
    "deduplicated": "Bulunan VOD kayıtları zaten kuyrukta; yeni iş açılmadı.",
    "pending": "Keşfedilen VOD kayıtları korundu; kalan işler sonraki kontrolde kuyruğa alınacak.",
    "busy": "Bu veri klasörü için başka bir arşiv kontrolü sürüyor.",
    "invalid_channel": "VOD takibi için geçerli bir Kick kanal adı gerekli.",
    "lookup_failed": "Kick arşivi okunamadı; sonraki kontrolde yeniden denenecek.",
    "invalid_scan": "Arşiv yanıtı doğrulanamadı; görülen kayıtlar korundu.",
    "enqueue_failed": "VOD kuyruğa eklenemedi; keşfedilen kayıtlar korunup yeniden denenecek.",
    "state_failed": "İzleme durumu okunamadı veya kaydedilemedi; kontrol tamamlanmadı.",
    "pending_limit": "Bekleyen VOD sınırına ulaşıldı; mevcut kayıtlar korundu.",
}
_BLOCKED = frozenset(("invalid_channel", "lookup_failed", "invalid_scan",
                      "enqueue_failed", "state_failed", "pending_limit"))


def _channel(cfg):
    value = cfg.get("channel_slug", "")
    if not isinstance(value, str) or not _SLUG.fullmatch(value.strip().lower()):
        raise ValueError("Invalid channel")
    return value.strip().lower()


def _key(channel, suffix):
    return "kick_vod_watch:" + channel + ":" + suffix


def _timestamp(value):
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return False
    try:
        return math.isfinite(value) and value >= 0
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
    return {"id": video_id, "url": url, "title": title or "FiveM RP", "channel_slug": channel}


def _rows(values, channel):
    # Validate the whole finite result before changing state or enqueuing any job.
    if not isinstance(values, list) or len(values) > SCAN_LIMIT:
        raise ValueError("Incomplete or oversized archive scan")
    unique = {}
    for value in values:
        item = _item(value, channel)
        unique.setdefault(item["id"], item)
    return list(unique.values())


def _load(db, channel):
    active = db.setting(_ACTIVE_KEY)
    if active is not None and (not isinstance(active, str) or not _SLUG.fullmatch(active)):
        raise ValueError("Invalid active channel state")
    state = db.setting(_key(channel, "state")) if active == channel else None
    if active == channel:
        if (not isinstance(state, dict) or state.get("version") != 1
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
        state = dict(state, seen=list(seen), pending=pending)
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


def _result(cfg, channel, active=None, state=None, health=None):
    health = health or {}
    enabled = cfg.get("kick_vod_watch_enabled", False) is True
    initialized = active == channel and state is not None
    code = health.get("code", "waiting")
    if not isinstance(code, str) or code not in _MESSAGES:
        code = "state_failed"
    if not initialized and code in ("baseline", "idle", "queued", "deduplicated", "pending"):
        code = "waiting"
    if not enabled:
        code = "disabled"
    result = {"enabled": enabled, "channel": channel, "ok": code not in _BLOCKED,
              "initialized": initialized, "state": "blocked" if code in _BLOCKED else code,
              "message": _MESSAGES[code], "error_code": code if code in _BLOCKED else None,
              "pending_count": len(state["pending"]) if initialized else 0}
    for key in ("last_scan_at", "last_success_at"):
        result[key] = health.get(key) if _timestamp(health.get(key)) else None
    for key in ("last_queued_count", "last_existing_count", "last_blocked_count"):
        value = health.get(key, 0)
        result[key] = value if type(value) is int and 0 <= value <= PENDING_LIMIT else 0
    return result


def status(cfg, db):
    """Return safe health for the configured channel; never expose history or URLs."""
    try:
        channel = _channel(cfg)
    except ValueError:
        return _result(cfg, "", health={"code": "invalid_channel"})
    try:
        active, state, health = _load(db, channel)
    except Exception:
        return _result(cfg, channel, health={"code": "state_failed"})
    return _result(cfg, channel, active, state, health)


def _save(db, channel, health, state=None, activate=False):
    # The active-channel marker and baseline become durable in one transaction.
    values = [(_key(channel, "health"), health)]
    if state is not None:
        values.append((_key(channel, "state"), state))
    if activate:
        values.append((_ACTIVE_KEY, channel))
    with db.conn() as connection:
        connection.execute("BEGIN IMMEDIATE")
        connection.executemany("INSERT OR REPLACE INTO settings(key,value) VALUES (?,?)",
                               [(key, json.dumps(value, ensure_ascii=False, allow_nan=False))
                                for key, value in values])


def _failure(cfg, db, channel, active, state, previous, now, code):
    health = _health(code, now, previous, blocked=1)
    try:
        _save(db, channel, health)
    except Exception:
        health["code"] = "state_failed"
    return _result(cfg, channel, active, state, health)


def _scan(cfg, db, channel, now):
    try:
        active, state, previous = _load(db, channel)
    except Exception:
        return _failure(cfg, db, channel, None, None, None, now, "state_failed")
    try:
        values = kick_vod.recent(cfg, limit=SCAN_LIMIT)
    except Exception:
        # Raw extractor errors may contain signed URLs or credentials.
        return _failure(cfg, db, channel, active, state, previous, now, "lookup_failed")
    try:
        rows = _rows(values, channel)
    except Exception:
        return _failure(cfg, db, channel, active, state, previous, now, "invalid_scan")
    if active != channel:
        state = {"version": 1, "channel": channel, "initialized_at": now,
                 "seen": [row["id"] for row in rows], "pending": []}
        health = _health("baseline", now, success=True)
        try:
            _save(db, channel, health, state, activate=True)
        except Exception:
            return _failure(cfg, db, channel, active, None, previous, now, "state_failed")
        return _result(cfg, channel, channel, state, health)

    known = set(state["seen"]) | {row["id"] for row in state["pending"]}
    new = [row for row in reversed(rows) if row["id"] not in known]
    overflow = len(state["pending"]) + len(new) > PENDING_LIMIT
    if not overflow:
        state["pending"].extend(new)
    # At capacity, still drain existing candidates so recovery cannot deadlock.
    # Unaccepted discoveries remain unseen and the bounded-window gap is explicit.
    health = _health("pending_limit" if overflow else "scanning", now, previous)
    try:
        # Persist candidates before attempting enqueue so a crash cannot lose them.
        _save(db, channel, health, state)
    except Exception:
        return _failure(cfg, db, channel, active, state, previous, now, "state_failed")

    queued = existing = 0
    failed = False
    for row in state["pending"][:SCAN_LIMIT]:
        try:
            _, created = db.enqueue(row["url"], "kick_vod", row["title"],
                                    fingerprint="kick-vod:" + row["id"], with_status=True)
        except Exception:
            failed = True
            break
        queued += int(created)
        existing += int(not created)
        state["pending"].pop(0)
        state["seen"] = ([row["id"]] + [v for v in state["seen"] if v != row["id"]])[:HISTORY_LIMIT]

    code = ("enqueue_failed" if failed else "pending_limit" if overflow else "pending" if state["pending"] else
            "queued" if queued else "deduplicated" if existing else "idle")
    health = _health(code, now, previous, queued, existing,
                     len(state["pending"]) if failed else len(new) if overflow else 0,
                     success=not failed and not overflow)
    try:
        _save(db, channel, health, state)
    except Exception:
        # The earlier candidate checkpoint remains recoverable; queue dedupe will
        # reconcile any jobs committed before this final checkpoint was lost.
        health["code"] = "state_failed"
    return _result(cfg, channel, active, state, health)


def watch_once(cfg, db, now=None):
    """Scan at most ten public VOD entries and enqueue at most ten candidates.

    Scheduling belongs to the caller. Disabled configuration makes no network
    calls. The ten-entry window is finite: this is not a complete archive sync.
    Changing channels establishes a fresh baseline, including when switching back.
    """
    now = time.time() if now is None else now
    if not _timestamp(now):
        raise ValueError("now must be a finite Unix timestamp")
    if cfg.get("kick_vod_watch_enabled", False) is not True:
        return status(cfg, db)
    try:
        channel = _channel(cfg)
    except ValueError:
        return _result(cfg, "", health=_health("invalid_channel", now, blocked=1))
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
