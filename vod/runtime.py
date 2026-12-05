"""Persistent, fail-closed control for cooperative automation pauses."""

import copy
import json
import math
import time

from .errors import Paused

SETTINGS = "runtime_control"
PAUSED_MESSAGE = "İşlemler duraklatıldı. Kanal taraması, indirme ve yükleme için önce devam ettirin."
INVALID_MESSAGE = "Duraklatma ayarı okunamıyor; işlemler kapalı tutuluyor. Önce duraklatma ayarını onarın; devam etmek ayrı bir seçimdir."
_MISSING = object()


def _invalid_state():
    return {"paused": True, "revision": 0, "updated_at": None,
            "configuration_error": True, "message": INVALID_MESSAGE}


def _validated_state(value, cfg=None):
    try:
        if value is _MISSING:
            paused = (cfg or {}).get("automation_paused", False)
            if type(paused) is not bool:
                raise ValueError
            return {"paused": paused, "revision": 0, "updated_at": None,
                    "configuration_error": False, "message": PAUSED_MESSAGE if paused else "İşlemler açık."}
        if not isinstance(value, dict) or type(value.get("paused")) is not bool:
            raise ValueError
        revision, updated_at = value.get("revision"), value.get("updated_at")
        if type(revision) is not int or revision < 1:
            raise ValueError
        if (type(updated_at) not in (int, float) or not math.isfinite(updated_at) or updated_at < 0):
            raise ValueError
        return {"paused": value["paused"], "revision": revision, "updated_at": updated_at,
                "configuration_error": False,
                "message": PAUSED_MESSAGE if value["paused"] else "İşlemler açık."}
    except (ValueError, TypeError, KeyError, OverflowError):
        return _invalid_state()


def _state(connection, cfg=None):
    row = connection.execute("SELECT value FROM settings WHERE key=?", (SETTINGS,)).fetchone()
    if row is None:
        return _validated_state(_MISSING, cfg)
    try:
        value = json.loads(row[0])
    except (ValueError, TypeError):
        return _invalid_state()
    # An explicitly stored JSON null is malformed, not a missing setting.
    return _validated_state(value, cfg)


def paused_in_connection(connection, cfg=None):
    """Read the setting inside an existing write transaction before queue changes."""
    return _state(connection, cfg)["paused"]


def status(cfg, db):
    try:
        if callable(getattr(db, "conn", None)):
            with db.conn() as connection:
                return _state(connection, cfg)
        # Small injected transport stores implement the public setting protocol.
        # SQLite uses the raw row above to distinguish absent from JSON null.
        value = db.setting(SETTINGS)
        return _validated_state(_MISSING if value is None else value, cfg)
    except Exception:
        return _invalid_state()


def save(cfg, db, payload):
    if not isinstance(payload, dict) or set(payload) - {"paused", "expected_revision"}:
        raise ValueError("Yalnızca duraklatma durumu değiştirilebilir")
    if type(payload.get("paused")) is not bool:
        raise ValueError("Duraklatma seçimi doğru/yanlış olmalı")
    if "expected_revision" in payload and (type(payload["expected_revision"]) is not int
                                           or payload["expected_revision"] < 0):
        raise ValueError("Çalışma ayarı sürümü geçersiz")
    with db.conn() as connection:
        connection.execute("BEGIN IMMEDIATE")
        previous = _state(connection, cfg)
        if previous["configuration_error"] and not (payload["paused"] is True
                                                     and payload.get("expected_revision") == 0):
            raise ValueError("Geçersiz çalışma ayarı önce duraklatılmış olarak onarılmalı")
        if "expected_revision" in payload and payload["expected_revision"] != previous["revision"]:
            raise ValueError("Çalışma ayarları değişti; sayfayı yenileyip tekrar kaydedin")
        current = {"paused": payload["paused"], "revision": previous["revision"] + 1,
                   "updated_at": time.time()}
        connection.execute("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)",
                           (SETTINGS, json.dumps(current, ensure_ascii=False, allow_nan=False)))
    return _validated_state(current, cfg)


def effective_config(cfg, db):
    effective = copy.deepcopy(cfg)
    effective["automation_paused"] = status(cfg, db)["paused"]
    return effective


def is_paused(cfg, db):
    return status(cfg, db)["paused"]


def require_active(cfg, db=None):
    current = _validated_state(_MISSING, cfg) if db is None else status(cfg, db)
    if current["paused"]:
        raise Paused(current["message"])
