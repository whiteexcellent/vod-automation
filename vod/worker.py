"""Preparation and publishing stages, persisted independently of remote status checks."""

import json
import logging
import random
import time
from datetime import datetime
from pathlib import Path

import requests

from .ai import candidates, chapters, shorts, transcribe
from .errors import Blocked, Retry
from .media import prepare, source_file, thumbnail
from .youtube import YouTube

log = logging.getLogger(__name__)


def result_of(job):
    result = job.get("result")
    return json.loads(result) if isinstance(result, str) else (result or {})


def publish(job, cfg, db, folder, result):
    if cfg["dry_run"]:
        raise Blocked("Yükleme test modunda kapalı; önce dry_run ayarını değiştirin")
    if not result.get("media"):
        raise Blocked("Hazırlanmış VOD dosyası yok")
    fresh = db.get(job["id"])
    review = fresh.get("review") or {}
    title = review.get("title") or fresh["title"]
    description = review.get("description", result.get("description", ""))
    result.setdefault("videos", [])
    result.setdefault("warnings", [])
    files = [(name, cfg["privacy"], False) for name in result["media"]]
    if cfg["upload_shorts"]:
        selected = (review.get("approved_shorts", []) if cfg.get("shorts_require_review", True)
                    else result.get("shorts", []))
        files += [(name, cfg.get("shorts_privacy", "private"), True) for name in selected]
    with db.conn() as c:
        c.execute("UPDATE jobs SET mode='upload' WHERE id=?", (job["id"],))
    yt = YouTube(cfg, db)
    try:
        vod_index = 0
        for name, privacy, is_short in files:
            p = folder / name
            if p.parent.resolve() != folder.resolve() or not p.is_file():
                raise Blocked("Hazırlanmış video dosyası eksik")
            if is_short:
                video_title = title[:86] + " #Shorts"
            else:
                vod_index += 1
                suffix = f" | Bölüm {vod_index}/{len(result['media'])}" if len(result["media"]) > 1 else ""
                video_title = title[:100 - len(suffix)] + suffix
            db.progress(job["id"], "uploading", result, "YouTube yüklemesi: " + name)
            vid = yt.upload(job["id"] + ":" + name, p, video_title, description, privacy)
            if not any(x["id"] == vid for x in result["videos"]):
                result["videos"].append({"id": vid, "file": name, "status": "uploaded", "privacy": privacy})
            db.progress(job["id"], "uploaded", result, "Video baytları YouTube tarafından kabul edildi")
            if not is_short and result.get("thumbnail"):
                try:
                    yt.thumbnail(vid, folder / result["thumbnail"])
                except (Blocked, Retry, requests.RequestException):
                    warning = f"{name}: kapak yüklenemedi; video yüklemesi tamamlandı."
                    if warning not in result["warnings"]:
                        result["warnings"].append(warning)
    finally:
        yt.close()
    return "uploaded", result


def process(job, cfg, db):
    folder = Path(cfg["data_dir"]) / "jobs" / job["id"]
    folder.mkdir(parents=True, exist_ok=True)
    if job.get("mode") == "upload":
        return publish(job, cfg, db, folder, result_of(job))
    db.progress(job["id"], "source", message="Kaynak dosya doğrulanıyor")
    source_metadata = None
    if job["kind"] == "kick_vod":
        from .kick_vod import download
        db.progress(job["id"], "downloading", message="Kick VOD en yüksek kaynak kalitesinde alınıyor")
        last_progress = 0.0
        def download_progress(update):
            nonlocal last_progress
            now = time.monotonic()
            if now - last_progress >= 15:
                last_progress = now
                amount, total = update.get("downloaded_bytes", 0), update.get("total_bytes")
                text = f"Kick VOD indiriliyor: {amount / 1e9:.2f} GB"
                if total:
                    text += f" / {total / 1e9:.2f} GB"
                db.progress(job["id"], "downloading", message=text)
        src, source_metadata = download(cfg, job, folder, progress=download_progress)
        title = " ".join(str(source_metadata.get("title") or job["title"]).split())[:100]
        title = title.replace("<", "").replace(">", "") or job["title"]
        with db.conn() as c:
            c.execute("UPDATE jobs SET title=?,updated=? WHERE id=? AND review IS NULL", (title, time.time(), job["id"]))
        job = db.get(job["id"])
    else:
        src = source_file(job, cfg, folder)
    db.progress(job["id"], "video", message="VOD hazırlanıyor")
    paths, info = prepare(src, folder, cfg)
    # A matched stream must not silently publish just one OBS split segment.
    if job.get("stream_id"):
        stream = db.stream(job["stream_id"])
        expected = stream["ended"] - stream["started"] if stream and stream["ended"] else 0
        if expected > 600 and info["duration"] < expected * 0.85:
            raise Blocked("Kayıt yayın süresinin %85'inden kısa; bölünmüş/eksik OBS kaydını kontrol edin")
    thumb = folder / "thumbnail.jpg"
    db.progress(job["id"], "thumbnail", message="Kapak hazırlanıyor")
    thumbnail(src, thumb, job["title"])
    segments, warnings = [], []
    if cfg["ai_enabled"]:
        db.progress(job["id"], "transcript", message="Türkçe konuşma çözümleniyor")
        try:
            segments = transcribe(src, folder, cfg)
        except (Blocked, ImportError) as exc:
            warnings.append("Konuşma analizi tamamlanamadı: " + str(exc)[:200])
    description = "FiveM RP yayın arşivi"
    if cfg["channel_slug"]:
        description += f"\nYayıncı: {cfg['channel_slug']}\nhttps://kick.com/{cfg['channel_slug']}"
    if job.get("stream_id"):
        stream = db.stream(job["stream_id"])
        if stream:
            description += "\nYayın tarihi: " + datetime.fromtimestamp(stream["started"]).strftime("%Y-%m-%d")
    description += "\n\n#FiveM #Roleplay"
    if source_metadata:
        description += "\n\nKaynak yayın: " + source_metadata["url"]
    if len(paths) == 1:
        chapter_text = chapters(segments, info["duration"])
        if chapter_text:
            description += "\n\n" + chapter_text
    clips, short_paths = [], []
    if cfg["shorts_enabled"]:
        if not segments:
            warnings.append("Shorts için konuşma çözümü gerekli; bu işte klip üretilmedi.")
        else:
            clips = candidates(segments, info["duration"], cfg["max_shorts"], cfg["shorts_duration"])
            db.progress(job["id"], "shorts", message="Altyazılı dikey klipler oluşturuluyor")
            short_paths = shorts(src, folder, segments, clips, cfg)
            if not clips:
                warnings.append("Eşiği geçen bir konuşma anı bulunamadı; klip üretilmedi.")
    result = {"duration": info["duration"], "media": [p.name for p in paths],
              "thumbnail": thumb.name, "description": description, "clips": clips,
              "shorts": [p.name for p in short_paths], "videos": [], "warnings": warnings,
              "quality": info.get("quality"), "source_metadata": source_metadata,
              "highlight_method": "Türkçe konuşma, kelime ve konuşma yoğunluğu puanı"}
    db.progress(job["id"], "prepared", result, "Önizleme dosyaları hazır")
    if cfg["dry_run"]:
        return "prepared", result
    return publish(job, cfg, db, folder, result)


def once(cfg, db):
    job = db.claim()
    if not job:
        return False
    try:
        state, result = process(job, cfg, db)
        db.finish(job["id"], state, result=result,
                  delay=cfg["processing_poll_seconds"] if state == "uploaded" else 0)
    except Blocked as exc:
        db.finish(job["id"], "blocked", str(exc)[:500])
    except (Retry, requests.RequestException) as exc:
        message = str(exc)[:300] if isinstance(exc, Retry) else "Geçici ağ hatası"
        if job["attempts"] >= cfg["max_attempts"]:
            db.finish(job["id"], "failed", message)
        else:
            delay = max(getattr(exc, "retry_after", None) or 0,
                        min(3600, 30 * 2 ** (job["attempts"] - 1)) + random.uniform(0, 10))
            db.finish(job["id"], "retry", message, delay=delay)
    except Exception as exc:
        # URLs/tokens and raw external payloads never enter UI/log messages.
        log.error("İş %s: %s", job["id"], type(exc).__name__)
        db.finish(job["id"], "blocked", type(exc).__name__ + "; yerel ayar/bağımlılık kontrolü gerekli")
    return True


def monitor_processing(cfg, db):
    jobs = db.due_processing()
    if not jobs or cfg["dry_run"]:
        return
    yt = YouTube(cfg, db)
    try:
        for job in jobs:
            result = job["result"] or {}
            videos = result.get("videos", [])
            if not videos:
                continue
            try:
                states = []
                for video in videos:
                    status = yt.processing(video["id"])
                    video.update({"status": status["state"], "privacy": status.get("privacy"),
                                  "reason": status.get("reason")})
                    states.append(status["state"])
                state = "completed" if all(s == "processed" for s in states) else "processing"
                error = None
                if any(s in ("rejected", "missing") for s in states):
                    state, error = "blocked", "YouTube videoyu işleyemedi veya video bulunamadı; Studio'yu kontrol edin"
                db.finish(job["id"], state, error=error, result=result, delay=cfg["processing_poll_seconds"],
                          expected_states=("uploaded", "processing"))
            except (Retry, requests.RequestException):
                db.finish(job["id"], "processing", "YouTube işlem durumu yeniden kontrol edilecek",
                          result=result, delay=cfg["processing_poll_seconds"], expected_states=("uploaded", "processing"))
            except Blocked as exc:
                db.finish(job["id"], "blocked", str(exc), result=result, expected_states=("uploaded", "processing"))
    finally:
        yt.close()
