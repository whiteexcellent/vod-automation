"""Preparation and publishing stages, persisted independently of remote status checks."""

import copy
import errno
import json
import logging
import math
import random
import re
import time
from datetime import datetime
from pathlib import Path
from urllib.parse import urlsplit

import requests

from . import publishing
from .ai import candidates, chapters, shorts, transcribe
from .errors import Blocked, Paused, Retry, SourceNotReady, WaitingForSpace
from .media import artifact_path, prepare, source_file, storage_wait, thumbnail, verify_prepared_outputs
from .runtime import is_paused, require_active
from .youtube import YouTube

log = logging.getLogger(__name__)


def result_of(job):
    result = job.get("result")
    return json.loads(result) if isinstance(result, str) else (result or {})


def _publication(job, cfg, db, folder, result, paths):
    """Freeze the selected metadata and exact cover before any remote upload."""
    review = job.get("review") or {}
    saved = result.get("publication")
    changed_cover = changed_title = False
    if saved is not None:
        if (not isinstance(saved, dict) or type(saved.get("version")) is not int or saved["version"] != 1
                or saved.get("privacy") != "private" or not isinstance(saved.get("title"), str)
                or not isinstance(saved.get("description"), str) or not isinstance(saved.get("cover"), dict)):
            raise Blocked("Yayınlama kaydı geçersiz; başlık, kapak ve gizlilik kaydını uzlaştırın")
        plan = copy.deepcopy(saved)
        proposed_title = review.get("title", plan["title"])
        proposed_description = review.get("description", plan["description"])
        changed_title = proposed_title != plan["title"]
        if "thumbnail_asset" in review:
            requested_asset = review["thumbnail_asset"]
            requested_mode = "generated" if requested_asset is None else "custom"
            changed_cover = (requested_asset != plan.get("thumbnail_asset")
                             or requested_mode != plan.get("thumbnail_mode"))
        if changed_title or proposed_description != plan["description"] or changed_cover:
            if db.metadata_locked(job["id"]):
                raise Blocked("Başlamış yüklemenin başlığı/açıklaması/kapağı değişti; kayıt uzlaştırılmalı")
            plan.update(title=proposed_title, description=proposed_description)
            if "thumbnail_asset" in review:
                plan.update(thumbnail_asset=requested_asset, thumbnail_mode=requested_mode)
    else:
        prior_plan = result.get("publication_plan")
        if prior_plan is not None:
            if (not isinstance(prior_plan, dict) or type(prior_plan.get("version")) is not int
                    or prior_plan["version"] != 1 or not isinstance(prior_plan.get("title"), str)):
                raise Blocked("Kaydedilmiş yayınlama planı geçersiz")
            plan = copy.deepcopy(prior_plan)
        else:
            source = result.get("source_metadata") or {}
            plan = publishing.resolve(cfg, db, job, source.get("title") or job["title"], source.get("timestamp"))
        plan["title"] = review.get("title", plan["title"])
        plan["description"] = review.get("description", result.get("description", ""))
        if "thumbnail_asset" in review:
            asset = review["thumbnail_asset"]
            plan.update(thumbnail_asset=asset, thumbnail_mode="generated" if asset is None else "custom")
        changed_cover = True
    if (plan.get("privacy") != "private" or not isinstance(plan.get("title"), str)
            or not 1 <= len(plan["title"]) <= 100 or any(x in plan["title"] for x in ("<", ">"))
            or not isinstance(plan.get("description"), str) or len(plan["description"].encode("utf-8")) > 4900):
        raise Blocked("Gizli yayın için geçerli başlık ve açıklama gerekli")
    if changed_cover or (changed_title and plan.get("thumbnail_mode") == "generated"):
        require_active(cfg, db)
        if plan.get("thumbnail_mode") == "custom":
            cover_name = publishing.materialize_cover(cfg, plan, folder)
        elif plan.get("thumbnail_mode") == "generated":
            cover_name = "thumbnail.jpg"
            # A reviewed title may change before the first upload. Regenerate
            # only the generated cover; immutable custom assets are untouched.
            if changed_title or not artifact_path(folder, cover_name).is_file() or (
                    saved is not None and saved.get("thumbnail_mode") == "custom"):
                thumbnail(paths[0], artifact_path(folder, cover_name), plan["title"])
        else:
            raise Blocked("Kapak seçimi geçersiz")
        plan["cover"] = publishing.cover_record(folder, cover_name)
    publishing.verify_cover(folder, plan["cover"])
    plan["reviewed_at"] = review.get("at")
    # Audience/category choices become immutable together with the upload
    # metadata. A previously prepared draft may still need its first audience
    # choice; that is resolved before the uploader can be constructed.
    if "upload_options" not in plan:
        audience = cfg.get("youtube_made_for_kids")
        notify = cfg.get("youtube_notify_subscribers", False)
        if type(audience) is not bool or type(notify) is not bool:
            raise Blocked("YouTube kitle ayarını açıkça seçin; yükleme henüz başlatılmadı")
        plan["upload_options"] = {"made_for_kids": audience,
                                  "category_id": str(cfg.get("youtube_category_id", "20")),
                                  "notify_subscribers": notify}
    options = plan["upload_options"]
    if (not isinstance(options, dict) or type(options.get("made_for_kids")) is not bool
            or type(options.get("notify_subscribers")) is not bool
            or not isinstance(options.get("category_id"), str)):
        raise Blocked("Yükleme kitle/kategori kaydı geçersiz")
    result["publication"] = plan
    result["thumbnail"] = plan["cover"]["file"]
    result["description"] = plan["description"]
    with db.conn() as connection:
        connection.execute("UPDATE jobs SET title=?,updated=? WHERE id=?", (plan["title"], time.time(), job["id"]))
    db.progress(job["id"], "publication", result, "Başlık, kapak ve gizli görünürlük yükleme için kaydedildi")
    return plan


def publish(job, cfg, db, folder, result):
    cfg = copy.deepcopy(cfg)
    require_active(cfg, db)
    if cfg["dry_run"]:
        raise Blocked("Yükleme test modunda kapalı; önce dry_run ayarını değiştirin")
    if not result.get("media"):
        raise Blocked("Hazırlanmış VOD dosyası yok")
    fresh = db.get(job["id"])
    review = fresh.get("review") or {}
    result.setdefault("videos", [])
    result.setdefault("warnings", [])
    paths = verify_prepared_outputs(folder, result["media"])
    files = [(path.name, "private", False) for path in paths]
    if cfg["upload_shorts"]:
        selected = (review.get("approved_shorts", []) if cfg.get("shorts_require_review", True)
                    else result.get("shorts", []))
        if selected:
            from .ai import verify_short_outputs
            short_paths = verify_short_outputs(folder, selected)
            files += [(path.name, "private", True) for path in short_paths]
    publication = _publication(fresh, cfg, db, folder, result, paths)
    title, description = publication["title"], publication["description"]
    options = publication["upload_options"]
    cfg.update(youtube_made_for_kids=options["made_for_kids"], youtube_category_id=options["category_id"],
               youtube_notify_subscribers=options["notify_subscribers"])
    with db.conn() as c:
        c.execute("UPDATE jobs SET mode='upload' WHERE id=?", (job["id"],))
    require_active(cfg, db)
    yt = YouTube(cfg, db)
    try:
        vod_index = 0
        for name, privacy, is_short in files:
            require_active(cfg, db)
            p = artifact_path(folder, name)
            if not p.is_file():
                raise Blocked("Hazırlanmış video dosyası eksik")
            if privacy != "private":
                raise Blocked("Bu yayın akışı yalnızca gizli (private) görünürlüğü destekler")
            if is_short:
                video_title = " ".join(title[:86].split()) + " #Shorts"
            else:
                vod_index += 1
                suffix = f" | Bölüm {vod_index}/{len(result['media'])}" if len(result["media"]) > 1 else ""
                video_title = " ".join(title[:100 - len(suffix)].split()) + suffix
            already_recorded = any(x.get("file") == name and x.get("id") for x in result["videos"])
            if not already_recorded:
                db.progress(job["id"], "uploading", result, "YouTube yüklemesi: " + name)
            vid = yt.upload(job["id"] + ":" + name, p, video_title, description, privacy)
            entries = [x for x in result["videos"] if x.get("id") == vid or x.get("file") == name]
            if len(entries) > 1 or (entries and (entries[0].get("id") != vid or entries[0].get("file") != name)):
                raise Blocked("Video kimliği kayıtla çakışıyor; ikinci yükleme başlatılmadı")
            if entries:
                video = entries[0]
                if video.get("privacy") not in (None, "private"):
                    raise Blocked("Kaydedilmiş video gizli görünürlükte değil; Studio ile uzlaştırın")
            else:
                video = {"id": vid, "file": name, "status": "uploaded", "privacy": privacy}
                result["videos"].append(video)
            video.update(expected_privacy="private", title=video_title, is_short=is_short)
            if "thumbnail" not in video:
                video["thumbnail"] = {"required": not is_short,
                                      "state": "not_requested" if is_short else "pending",
                                      "sha256": None if is_short else publication["cover"]["sha256"]}
            if not entries:
                db.progress(job["id"], "uploaded", result, "Video baytları YouTube tarafından kabul edildi")
            if not is_short:
                marker = video["thumbnail"]
                if (not isinstance(marker, dict) or marker.get("required") is not True
                        or marker.get("sha256") != publication["cover"]["sha256"]):
                    raise Blocked("Kaydedilmiş kapak kimliği değişti; yükleme kaydını uzlaştırın")
                if marker.get("state") != "applied":
                    require_active(cfg, db)
                    cover = publishing.verify_cover(folder, publication["cover"])
                    db.progress(job["id"], "thumbnail_upload", result, "Seçilen kapak mevcut YouTube videosuna atanıyor")
                    receipt = yt.thumbnail(vid, cover)
                    marker["state"] = "applied"
                    if isinstance(receipt, dict) and receipt.get("mime"):
                        marker["mime"] = receipt["mime"]
                    db.progress(job["id"], "thumbnail_uploaded", result, "Seçilen kapak YouTube tarafından kabul edildi")
    finally:
        yt.close()
    return "uploaded", result


def process(job, cfg, db):
    cfg = copy.deepcopy(cfg)
    require_active(cfg, db)
    if job["kind"] == "kick_vod":
        from .kick_vod import canonical_url
        accepted_url = canonical_url(job["source"])
        cfg["channel_slug"] = urlsplit(accepted_url).path.split("/")[1]
    data_root = Path(cfg["data_dir"]).resolve()
    folder = data_root / "jobs" / job["id"]
    if folder.is_symlink() or not folder.resolve().is_relative_to(data_root):
        raise Blocked("İş çıktı klasörü veri klasörünün dışına çıkamaz")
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
            require_active(cfg, db)
            now = time.monotonic()
            if now - last_progress >= 15:
                last_progress = now
                amount, total = update.get("downloaded_bytes", 0), update.get("total_bytes")
                text = f"Kick VOD indiriliyor: {amount / 1e9:.2f} GB"
                if total:
                    text += f" / {total / 1e9:.2f} GB"
                db.progress(job["id"], "downloading", message=text)
        require_active(cfg, db)
        src, source_metadata = download(cfg, job, folder, progress=download_progress)
        title = " ".join(str(source_metadata.get("title") or job["title"]).split())[:100]
        title = title.replace("<", "").replace(">", "") or job["title"]
        with db.conn() as c:
            c.execute("UPDATE jobs SET title=?,updated=? WHERE id=? AND review IS NULL", (title, time.time(), job["id"]))
        job = db.get(job["id"])
    else:
        require_active(cfg, db)
        src = source_file(job, cfg, folder, db=db)
        # claim() returns raw SQL fields; decode a queued review before resolving
        # the publication just as the refreshed Kick metadata path does above.
        job = db.get(job["id"])
    prior = result_of(job)
    plan = copy.deepcopy(prior.get("publication_plan"))
    if plan is None:
        plan = publishing.resolve(cfg, db, job, (source_metadata or {}).get("title") or job["title"],
                                  (source_metadata or {}).get("timestamp"))
    if (not isinstance(plan, dict) or type(plan.get("version")) is not int or plan["version"] != 1
            or plan.get("privacy") != "private" or not isinstance(plan.get("title"), str)):
        raise Blocked("Kaydedilmiş yayınlama planı geçersiz")
    if job.get("review"):
        plan["title"] = job["review"].get("title", plan["title"])
        if "thumbnail_asset" in job["review"]:
            asset = job["review"]["thumbnail_asset"]
            plan.update(thumbnail_asset=asset, thumbnail_mode="generated" if asset is None else "custom")
    prior["publication_plan"] = plan
    with db.conn() as connection:
        connection.execute("UPDATE jobs SET title=?,updated=? WHERE id=?", (plan["title"], time.time(), job["id"]))
    job = db.get(job["id"])
    require_active(cfg, db)
    db.progress(job["id"], "video", prior, message="VOD hazırlanıyor")
    paths, info = prepare(src, folder, cfg)
    # A matched stream must not silently publish just one OBS split segment.
    if job.get("stream_id"):
        stream = db.stream(job["stream_id"])
        expected = stream["ended"] - stream["started"] if stream and stream["ended"] else 0
        if expected > 600 and info["duration"] < expected * 0.85:
            raise Blocked("Kayıt yayın süresinin %85'inden kısa; bölünmüş/eksik OBS kaydını kontrol edin")
    require_active(cfg, db)
    db.progress(job["id"], "thumbnail", message="Kapak hazırlanıyor")
    selected_cover = publishing.materialize_cover(cfg, plan, folder)
    if selected_cover is None:
        thumb = folder / "thumbnail.jpg"
        thumbnail(src, thumb, plan["title"])
    else:
        thumb = artifact_path(folder, selected_cover)
    segments, warnings = [], []
    if cfg["ai_enabled"]:
        require_active(cfg, db)
        db.progress(job["id"], "transcript", message="Türkçe konuşma çözümleniyor")
        try:
            segments = transcribe(src, folder, cfg, db=db)
        except (Paused, WaitingForSpace):
            raise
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
        require_active(cfg, db)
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
    reviewed_description = (job.get("review") or {}).get("description", description)
    result["publication_plan"] = plan
    result["publication"] = dict(plan, description=reviewed_description,
                                 cover=publishing.cover_record(folder, thumb.name),
                                 reviewed_at=(job.get("review") or {}).get("at"))
    result["description"] = reviewed_description
    db.progress(job["id"], "prepared", result, "Önizleme dosyaları hazır")
    if cfg["dry_run"]:
        return "prepared", result
    return publish(job, cfg, db, folder, result)


def once(cfg, db):
    cfg = copy.deepcopy(cfg)
    if is_paused(cfg, db):
        return False
    job = db.claim()
    if not job:
        return False
    try:
        state, result = process(job, cfg, db)
        db.finish(job["id"], state, result=result,
                  delay=cfg["processing_poll_seconds"] if state == "uploaded" else 0)
    except Paused:
        db.defer_paused(job["id"])
    except SourceNotReady as exc:
        db.defer_source(job["id"], str(exc), exc.retry_after)
    except WaitingForSpace as exc:
        # FFmpeg can report an actual write failure after its preflight passed.
        # Its small new-headroom threshold must still retain configured reserve.
        reserve = max(exc.reserve_bytes, math.ceil(float(cfg.get("minimum_free_gb", 5)) * 1_000_000_000))
        required = (max(exc.required_bytes, reserve + 1024 * 1024)
                    if reserve > exc.reserve_bytes else exc.required_bytes)
        db.wait_for_space(job["id"], required, exc.free_bytes,
                          reserve_bytes=reserve, retry_after=exc.retry_after)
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
        if isinstance(exc, OSError) and (exc.errno == errno.ENOSPC or getattr(exc, "winerror", None) in (39, 112)):
            wait = storage_wait(cfg["data_dir"], cfg.get("minimum_free_gb", 5))
            db.wait_for_space(job["id"], wait.required_bytes, wait.free_bytes,
                              reserve_bytes=wait.reserve_bytes, retry_after=wait.retry_after)
            return True
        # URLs/tokens and raw external payloads never enter UI/log messages.
        log.error("İş %s: %s", job["id"], type(exc).__name__)
        db.finish(job["id"], "blocked", type(exc).__name__ + "; yerel ayar/bağımlılık kontrolü gerekli")
    return True


def monitor_processing(cfg, db):
    cfg = copy.deepcopy(cfg)
    if is_paused(cfg, db):
        return
    jobs = db.due_processing()
    if not jobs or cfg["dry_run"]:
        return
    try:
        require_active(cfg, db)
        yt = YouTube(cfg, db)
    except Paused:
        return
    try:
        for job in jobs:
            result = job["result"] or {}
            videos = result.get("videos", [])
            if not videos:
                continue
            try:
                publication = result.get("publication")
                if (not isinstance(publication, dict) or type(publication.get("version")) is not int
                        or publication["version"] != 1 or publication.get("privacy") != "private"
                        or not isinstance(publication.get("cover"), dict)
                        or not isinstance(publication["cover"].get("sha256"), str)
                        or not re.fullmatch(r"[a-f0-9]{64}", publication["cover"]["sha256"])):
                    raise Blocked("Yüklemenin başlık/kapak/gizlilik kaydı eksik; Studio ile uzlaştırın")
                vod_files = result.get("media", [])
                video_files = ([video.get("file") for video in videos if isinstance(video, dict)]
                               if isinstance(videos, list) else [])
                if (not isinstance(videos, list) or not isinstance(vod_files, list) or not vod_files
                        or any(not isinstance(name, str) or not name for name in vod_files + video_files)
                        or len(video_files) != len(videos)
                        or len(set(video_files)) != len(video_files) or not set(vod_files) <= set(video_files)):
                    raise Blocked("VOD parçalarının yükleme kaydı eksik; yüklemeyi uzlaştırın")
                states = []
                for video in videos:
                    require_active(cfg, db)
                    status = yt.processing(video["id"])
                    video.update({"status": status["state"], "privacy": status.get("privacy"),
                                  "reason": status.get("reason")})
                    if "progress_percent" in status:
                        video["progress_percent"] = status["progress_percent"]
                    else:
                        video.pop("progress_percent", None)
                    if status.get("privacy") not in (None, "private"):
                        raise Blocked("YouTube videosu gizli görünürlükte değil; Studio'da gizliliği kontrol edin")
                    if status["state"] == "processed" and status.get("privacy") is None:
                        raise Retry("YouTube gizlilik yanıtı eksik; tamamlanma yeniden doğrulanacak", retry_after=60)
                    if video.get("expected_privacy") != "private":
                        raise Blocked("Videonun hedef gizlilik kaydı eksik; yüklemeyi uzlaştırın")
                    if video.get("file") in result.get("media", []):
                        cover = video.get("thumbnail") or {}
                        if (not isinstance(cover, dict) or cover.get("required") is not True or cover.get("state") != "applied"
                                or cover.get("sha256") != publication["cover"].get("sha256")):
                            raise Blocked("Seçilen kapak henüz doğrulanmadı; mevcut videonun kapak aşamasını tekrar deneyin")
                    states.append(status["state"])
                state = "completed" if all(s == "processed" for s in states) else "processing"
                error = None
                if any(s in ("rejected", "missing") for s in states):
                    state, error = "blocked", "YouTube videoyu işleyemedi veya video bulunamadı; Studio'yu kontrol edin"
                db.finish(job["id"], state, error=error, result=result, delay=cfg["processing_poll_seconds"],
                          expected_states=("uploaded", "processing"), expected_snapshot=job["_processing_snapshot"])
            except Paused:
                return
            except (Retry, requests.RequestException) as exc:
                remote_delay = getattr(exc, "retry_after", None)
                if (type(remote_delay) is int and remote_delay > 0
                        or type(remote_delay) is float and math.isfinite(remote_delay) and remote_delay > 0):
                    delay = max(cfg["processing_poll_seconds"], min(remote_delay, 86400))
                else:
                    delay = cfg["processing_poll_seconds"]
                db.finish(job["id"], "processing", "YouTube işlem durumu yeniden kontrol edilecek",
                          result=result, delay=delay, expected_states=("uploaded", "processing"),
                          expected_snapshot=job["_processing_snapshot"])
            except Blocked as exc:
                db.finish(job["id"], "blocked", str(exc), result=result, expected_states=("uploaded", "processing"),
                          expected_snapshot=job["_processing_snapshot"])
    finally:
        yt.close()
