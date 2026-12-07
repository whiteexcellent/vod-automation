"""Validated settings. Relative paths keep their original project-root meaning."""

import json
import math
import os
import secrets
from pathlib import Path
from urllib.parse import urlsplit

ROOT = Path(__file__).resolve().parents[1]

DEFAULTS = {
    "execution_profile": "production", "production_data_dir": "",
    "channel_slug": "", "kick_channel_url": "", "broadcaster_id": 0,
    "dry_run": True, "automation_paused": False, "privacy": "private", "data_dir": "data",
    "recordings_dir": "", "kick_client_id": "", "kick_client_secret": "",
    "youtube_client_secrets": "client_secret.json", "youtube_token": "token.json",
    "youtube_channel_id": "", "youtube_channel_handle": "", "youtube_made_for_kids": None,
    "admin_token": "", "agent_token": "", "server_url": "",
    "vod_allowed_hosts": [], "max_download_bytes": 256_000_000_000,
    "kick_vod_socket_timeout": 20, "kick_vod_retries": 2, "kick_vod_timeout_seconds": 43200,
    "kick_vod_watch_enabled": False, "kick_vod_watch_seconds": 300,
    "kick_vod_import_existing": True, "kick_vod_scan_limit": 200,
    "storage_poll_seconds": 60,
    "video_reencode_policy": "preserve", "video_crf": 18,
    "ai_enabled": False, "ai_allow_model_download": False,
    "ai_chunk_seconds": 900, "whisper_model": "small", "whisper_device": "cpu",
    "shorts_enabled": False, "upload_shorts": False, "shorts_require_review": True,
    "shorts_privacy": "private", "max_shorts": 3,
    "shorts_duration": 45, "shorts_width": 1080, "shorts_height": 1920,
    "ffmpeg_threads": 2, "audio_stream_index": 0, "part_seconds": 42600,
    "part_bytes": 240_000_000_000, "media_timeout_seconds": 86400,
    "ai_threads": 2, "ai_max_seconds": 86400, "whisper_language": "tr",
    "whisper_cache_dir": None, "recording_settle_seconds": 120,
    "match_window_seconds": 900, "minimum_free_gb": 5,
    "max_attempts": 6, "poll_seconds": 60, "processing_poll_seconds": 120,
    "bind": "127.0.0.1", "port": 8787, "public_origin": "",
    "obs_enabled": False, "obs_host": "127.0.0.1", "obs_port": 4455,
    "obs_password": "", "agent_chunk_bytes": 8 * 1024 * 1024,
    "max_transfer_bytes": 256_000_000_000, "max_pending_transfers": 8,
    "recording_allow_unmatched": False,
}
SECRET_KEYS = ("kick_client_secret", "admin_token", "agent_token", "obs_password")


def validate_profile(cfg):
    if cfg.get("execution_profile", "production") not in ("production", "sample"):
        raise ValueError("execution_profile must be production or sample")
    if cfg.get("execution_profile") == "sample":
        production = cfg.get("production_data_dir")
        if not isinstance(production, str) or not production:
            raise ValueError("Sample profile requires the separate production_data_dir")
        own, other = Path(cfg["data_dir"]).resolve(), Path(production).resolve()
        if own == other or own.is_relative_to(other) or other.is_relative_to(own):
            raise ValueError("Sample and production data directories must be separate")
        if cfg.get("dry_run") is not True or any(cfg.get(k) is not False for k in
                ("kick_vod_watch_enabled", "ai_enabled", "shorts_enabled", "upload_shorts", "obs_enabled")):
            raise ValueError("Sample profile cannot enable production workers, AI, OBS or uploads")
    return cfg


def validate(cfg):
    validate_profile(cfg)
    if not isinstance(cfg.get("channel_slug"), str):
        raise ValueError("channel_slug must be text")
    if cfg.get("kick_channel_url"):
        from .channel import canonical_channel_url
        url = canonical_channel_url(cfg["kick_channel_url"])
        slug = url.rsplit("/", 1)[-1]
        if cfg["channel_slug"] and cfg["channel_slug"].lower() != slug:
            raise ValueError("kick_channel_url and channel_slug must identify the same channel")
        cfg["kick_channel_url"], cfg["channel_slug"] = url, slug
    if cfg.get("video_reencode_policy") not in ("preserve", "compatible"):
        raise ValueError("video_reencode_policy must be preserve or compatible")
    if type(cfg.get("video_crf")) is not int or not 0 <= cfg["video_crf"] <= 23:
        raise ValueError("video_crf must be an integer between 0 and 23")
    if cfg["privacy"] not in ("private", "unlisted", "public") or cfg["shorts_privacy"] not in ("private", "unlisted", "public"):
        raise ValueError("privacy must be private, unlisted or public")
    for name in ("dry_run", "automation_paused", "ai_enabled", "shorts_enabled", "upload_shorts", "shorts_require_review", "obs_enabled", "ai_allow_model_download", "recording_allow_unmatched", "kick_vod_watch_enabled", "kick_vod_import_existing"):
        if type(cfg[name]) is not bool:
            raise ValueError(f"{name} must be a JSON boolean")
    if cfg["youtube_made_for_kids"] is not None and type(cfg["youtube_made_for_kids"]) is not bool:
        raise ValueError("youtube_made_for_kids must be a boolean or null")
    for name, low, high in (("port", 1, 65535), ("obs_port", 1, 65535),
                            ("kick_vod_watch_seconds", 60, 86400),
                            ("kick_vod_scan_limit", 1, 500), ("storage_poll_seconds", 10, 3600),
                            ("kick_vod_socket_timeout", 5, 60), ("kick_vod_retries", 0, 3),
                            ("kick_vod_timeout_seconds", 60, 86400),
                            ("max_attempts", 1, 20), ("max_shorts", 0, 10),
                            ("shorts_duration", 15, 60), ("recording_settle_seconds", 2, 86400),
                            ("poll_seconds", 10, 3600), ("processing_poll_seconds", 10, 3600),
                            ("agent_chunk_bytes", 262144, 16 * 1024 * 1024),
                            ("max_pending_transfers", 1, 64)):
        value = cfg[name]
        if type(value) is not int or not low <= value <= high:
            raise ValueError(f"{name} must be an integer between {low} and {high}")
    if (isinstance(cfg["minimum_free_gb"], bool) or not isinstance(cfg["minimum_free_gb"], (int, float))
            or not math.isfinite(cfg["minimum_free_gb"]) or cfg["minimum_free_gb"] < 0):
        raise ValueError("minimum_free_gb must not be negative")
    if not isinstance(cfg["vod_allowed_hosts"], list) or any(
        not isinstance(h, str) or "/" in h or ":" in h or h != h.lower() for h in cfg["vod_allowed_hosts"]
    ):
        raise ValueError("vod_allowed_hosts must contain exact lowercase hostnames")
    if cfg["server_url"]:
        u = urlsplit(cfg["server_url"])
        loopback = u.hostname in ("127.0.0.1", "localhost", "::1")
        if not u.hostname or u.username or u.password or u.query or u.fragment or (
            u.scheme != "https" and not (u.scheme == "http" and loopback)
        ):
            raise ValueError("server_url requires HTTPS, except loopback development")
    return cfg


def load(path=None):
    cfg = dict(DEFAULTS)
    p = Path(path or ROOT / "config.json")
    if p.exists():
        cfg.update(json.loads(p.read_text(encoding="utf-8-sig")))
    for key in SECRET_KEYS:
        cfg[key] = os.environ.get("VOD_" + key.upper(), cfg[key])
    from .secrets import unprotect_value
    for key in SECRET_KEYS:
        if isinstance(cfg[key], str) and cfg[key]:
            cfg[key] = unprotect_value(cfg[key])
    for key in ("data_dir", "production_data_dir", "youtube_client_secrets", "youtube_token", "recordings_dir"):
        if cfg[key]:
            cfg[key] = str((ROOT / cfg[key]).resolve())
    cfg["_config_path"] = str(p.resolve())
    return validate(cfg)


def ensure_admin_token(cfg):
    """Generate a local credential once; never return it through the status API."""
    if cfg.get("admin_token"):
        if len(cfg["admin_token"]) < 24:
            raise ValueError("admin_token must be at least 24 characters")
        return cfg["admin_token"]
    root = Path(cfg["data_dir"])
    root.mkdir(parents=True, exist_ok=True)
    path = root / "admin-token.txt"
    try:
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    except FileExistsError:
        token = path.read_text(encoding="ascii").strip()
    else:
        token = secrets.token_urlsafe(32)
        with os.fdopen(fd, "w", encoding="ascii") as f:
            f.write(token + "\n")
    if len(token) < 24:
        raise ValueError("Stored admin token is invalid")
    cfg["admin_token"] = token
    return token
