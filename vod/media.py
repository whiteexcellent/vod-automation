"""Local media processing and explicitly authorized direct-file intake.

No shell is used. Network manifests are never passed to FFmpeg. Output files are
committed only after ffprobe validation; a source/config manifest makes retries
reuse the same prepared bytes.
"""

from __future__ import annotations

import errno
import hashlib
import ipaddress
import json
import math
import os
import shutil
import socket
import stat
import subprocess
import tempfile
import unicodedata
from pathlib import Path
from urllib.parse import urlsplit

from .errors import Blocked, Retry, WaitingForSpace
from .runtime import require_active

INPUT_OPTIONS = ("-protocol_whitelist", "file,pipe", "-format_whitelist", "mov,matroska,webm,avi,flv,mpegts")
MAX_VIDEO_BYTES = 256_000_000_000
MAX_VIDEO_SECONDS = 43_200


def _is_enospc(exc):
    return isinstance(exc, OSError) and (
        exc.errno == errno.ENOSPC or getattr(exc, "winerror", None) in (39, 112))


def run(*args, cwd=None, timeout=86_400):
    """Execute a media command without a shell, with bounded error logging."""
    argv = [str(arg) for arg in args]
    try:
        # A bad media input must not fill RAM with repeated decoder errors.
        with tempfile.TemporaryFile() as err:
            result = subprocess.run(
                argv, cwd=str(cwd) if cwd else None, stdout=subprocess.PIPE,
                stderr=err, timeout=timeout, check=False,
                creationflags=subprocess.CREATE_NO_WINDOW if os.name == "nt" else 0,
            )
            if result.returncode:
                err.seek(0, os.SEEK_END)
                end = err.tell()
                err.seek(max(0, end - 2000))
                detail = err.read().decode("utf-8", errors="replace").strip()
                if (Path(argv[0]).name.lower() in ("ffmpeg", "ffmpeg.exe")
                        and "no space left on device" in detail.lower()):
                    output = Path(argv[-1])
                    if not output.is_absolute():
                        output = Path(cwd or Path.cwd()) / output
                    raise storage_wait(output.parent)
                raise Blocked(f"Media command failed ({Path(argv[0]).name}): {detail}")
            return result.stdout.decode("utf-8", errors="replace")
    except FileNotFoundError:
        raise Blocked(f"Required program not found: {Path(argv[0]).name}") from None
    except subprocess.TimeoutExpired:
        raise Blocked(f"Media command timed out: {Path(argv[0]).name}") from None


def local_file(path):
    try:
        p = Path(path).resolve(strict=True)
        if not p.is_file() or p.stat().st_size == 0:
            raise Blocked("Source is not a nonempty local file")
        return p
    except (OSError, ValueError):
        raise Blocked("Source file is missing or inaccessible") from None


def _positive_number(value):
    try:
        if isinstance(value, str) and "/" in value:
            numerator, denominator = value.split("/", 1)
            number = float(numerator) / float(denominator)
        else:
            number = float(value)
        return number if math.isfinite(number) and number > 0 else None
    except (ValueError, TypeError, ZeroDivisionError):
        return None


def probe(path):
    p = local_file(path)
    try:
        data = json.loads(run("ffprobe", "-v", "error", *INPUT_OPTIONS,
                              "-show_entries", "format=duration,bit_rate:stream=codec_type,width,height,codec_name,pix_fmt,avg_frame_rate,r_frame_rate,bit_rate,color_space,color_transfer,color_primaries:stream_disposition=attached_pic",
                              "-of", "json", p, timeout=120))
        videos = [s for s in data.get("streams", []) if s.get("codec_type") == "video"
                  and not s.get("disposition", {}).get("attached_pic")]
        audio = [s for s in data.get("streams", []) if s.get("codec_type") == "audio"]
        duration = float(data.get("format", {}).get("duration", 0))
        if not videos or not math.isfinite(duration) or duration <= 0:
            raise ValueError("invalid duration/video")
        v = videos[0]
        width, height = int(v["width"]), int(v["height"])
        if width <= 0 or height <= 0:
            raise ValueError("invalid frame size")
        return {
            "duration": duration, "width": width, "height": height,
            "codec": v.get("codec_name", "unknown"), "pixel_format": v.get("pix_fmt", "unknown"),
            "fps": _positive_number(v.get("avg_frame_rate")) or _positive_number(v.get("r_frame_rate")),
            "nominal_fps": _positive_number(v.get("r_frame_rate")),
            "bitrate": _positive_number(v.get("bit_rate")),
            "container_bitrate": _positive_number(data.get("format", {}).get("bit_rate")),
            "color_space": v.get("color_space"), "color_transfer": v.get("color_transfer"),
            "color_primaries": v.get("color_primaries"),
            "audio": bool(audio), "audio_codecs": [a.get("codec_name", "unknown") for a in audio],
            "audio_streams": len(audio), "size": p.stat().st_size,
        }
    except (ValueError, KeyError, TypeError) as exc:
        raise Blocked("No valid video/duration in source") from exc


def sha256(path):
    digest = hashlib.sha256()
    with Path(path).open("rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def identity(path):
    p = local_file(path)
    st = p.stat()
    return {"path": str(p), "size": st.st_size, "mtime_ns": st.st_mtime_ns}


def atomic_json(path, value):
    path = Path(path)
    if path.is_symlink():
        raise Blocked("Metadata output must not be a symbolic link")
    # An old predictable .tmp filename may be a link. O_EXCL creates a fresh
    # file in the intended directory instead of following that path.
    fd, name = tempfile.mkstemp(prefix=path.name + ".", suffix=".tmp", dir=path.parent)
    tmp = Path(name)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            json.dump(value, handle, ensure_ascii=False, indent=2, allow_nan=False)
            handle.flush()
            os.fsync(handle.fileno())
        if path.is_symlink():
            raise Blocked("Metadata output must not be a symbolic link")
        tmp.replace(path)
    finally:
        tmp.unlink(missing_ok=True)


def _is_link_or_reparse(path):
    try:
        st = Path(path).lstat()
    except FileNotFoundError:
        return False
    return stat.S_ISLNK(st.st_mode) or bool(getattr(st, "st_file_attributes", 0) & 0x400)


def artifact_path(folder, name):
    """A generated artifact must be one ordinary child of its job directory."""
    raw_folder = Path(folder)
    if _is_link_or_reparse(raw_folder):
        raise Blocked("Generated artifact directory must not be a link")
    folder = raw_folder.resolve()
    if (not isinstance(name, str) or not name or name in (".", "..")
            or any(c in name for c in ("/", "\\", ":")) or any(ord(c) < 32 for c in name)):
        raise Blocked("Generated artifact name is invalid")
    path = folder / name
    if _is_link_or_reparse(path) or path.resolve().parent != folder:
        raise Blocked("Generated artifact must stay inside its job directory")
    if path.exists():
        st = path.lstat()
        if not stat.S_ISREG(st.st_mode) or st.st_nlink != 1:
            raise Blocked("Generated artifact is not an ordinary file")
    return path


def _read_manifest(path, max_bytes=2 * 1024 * 1024):
    path = artifact_path(Path(path).parent, Path(path).name)
    try:
        if path.stat().st_size > max_bytes:
            raise ValueError
        value = json.loads(path.read_text(encoding="utf-8"))
        if not isinstance(value, dict):
            raise ValueError
        return value
    except (OSError, ValueError, TypeError):
        raise Blocked("Saved media manifest is missing or invalid") from None


def check_space(folder, required, reserve):
    required, reserve = int(required), float(reserve)
    if required < 0 or not math.isfinite(reserve) or reserve < 0:
        raise Blocked("Invalid storage requirement")
    reserve_bytes = math.ceil(reserve * 1_000_000_000)
    free_bytes = shutil.disk_usage(folder).free
    if free_bytes < required + reserve_bytes:
        raise WaitingForSpace(required + reserve_bytes, free_bytes, reserve_bytes=reserve_bytes)


def storage_wait(folder, reserve=0):
    """Classify a proven disk-full write; the next stage rechecks its full estimate."""
    folder = Path(folder).resolve()
    while not folder.exists() and folder.parent != folder:
        folder = folder.parent
    free_bytes = shutil.disk_usage(folder).free
    reserve_bytes = math.ceil(float(reserve) * 1_000_000_000)
    # The failed write did not reveal its eventual output size. Require new
    # headroom, then let normal preflight calculate the complete stage budget.
    required_bytes = max(free_bytes, reserve_bytes) + 1024 * 1024
    return WaitingForSpace(required_bytes, free_bytes, reserve_bytes=reserve_bytes)


def _prepared_paths(folder, saved, names=None):
    parts = saved.get("parts")
    if not isinstance(parts, list) or not parts or len(parts) > 10000:
        raise Blocked("Prepared manifest contains no valid output list")
    if any(not isinstance(part, dict) for part in parts):
        raise Blocked("Prepared manifest part is invalid")
    if names is not None and (not isinstance(names, list) or names != [part.get("file") for part in parts]):
        raise Blocked("Prepared output list changed; inspect the saved output")
    paths, seen = [], set()
    for part in parts:
        path = artifact_path(folder, part.get("file"))
        if path.name in seen or not path.is_file():
            raise Blocked("Prepared media missing or modified")
        before = path.stat()
        if before.st_size != part.get("size") or before.st_size <= 0:
            raise Blocked("Prepared media missing or modified")
        seen.add(path.name)
        checksum = part.get("sha256")
        if not isinstance(checksum, str) or len(checksum) != 64 or sha256(path) != checksum:
            raise Blocked("Prepared media checksum is missing or changed; inspect the saved output")
        after = path.stat()
        if (before.st_size, before.st_mtime_ns) != (after.st_size, after.st_mtime_ns):
            raise Blocked("Prepared media changed during verification")
        paths.append(path)
    return paths


def verify_prepared_outputs(folder, names):
    """Verify committed upload bytes without requiring the original recording."""
    folder = Path(folder)
    if folder.is_symlink() or (hasattr(folder, "is_junction") and folder.is_junction()):
        raise Blocked("Media output directory must not be a link")
    manifest = artifact_path(folder, "prepared.json")
    return _prepared_paths(folder, _read_manifest(manifest), names)


def _is_public_ip(address):
    if (address.is_multicast or address.is_reserved or address.is_unspecified
            or address.is_loopback or address.is_private or address.is_link_local):
        return False
    mapped = getattr(address, "ipv4_mapped", None)
    if mapped is not None and not _is_public_ip(mapped):
        return False
    return address.is_global


def validate_vod_url(url, allowed_hosts):
    """Only operator-configured public HTTPS hosts, without redirects."""
    try:
        u = urlsplit(url)
        host = (u.hostname or "").lower().rstrip(".")
        allowed = {str(h).lower().rstrip(".") for h in allowed_hosts}
        if u.scheme != "https" or not host or host not in allowed or u.username or u.password or u.port not in (None, 443):
            raise ValueError("URL not allowed")
        if u.fragment:
            raise ValueError("URL fragment")
        addresses = {item[4][0] for item in socket.getaddrinfo(host, 443, type=socket.SOCK_STREAM)}
        if not addresses or any(not _is_public_ip(ipaddress.ip_address(ip)) for ip in addresses):
            raise ValueError("Nonpublic target")
        return url
    except (ValueError, TypeError, socket.gaierror):
        raise Blocked("VOD URL must use an explicitly allowlisted public HTTPS host") from None


def source_file(job, cfg, folder, *, db=None):
    if job["kind"] in ("file", "agent"):
        return local_file(job["source"])
    if job["kind"] != "vod":
        raise Blocked("Unsupported source kind")
    require_active(cfg, db)
    try:
        import requests
    except ImportError:
        raise Blocked("Install requirements.txt for direct VOD downloads") from None
    folder = Path(folder)
    folder.mkdir(parents=True, exist_ok=True)
    final, partial = artifact_path(folder, "source.media"), artifact_path(folder, "source.partial")
    marker = artifact_path(folder, "source.json")
    cap = int(cfg.get("max_download_bytes", 512_000_000_000))
    if cap <= 0:
        raise Blocked("Invalid download size limit")
    url_hash = hashlib.sha256(job["source"].encode()).hexdigest()
    if final.exists() and marker.exists():
        saved = _read_manifest(marker)
        if (saved.get("url_hash") == url_hash and saved.get("size") == final.stat().st_size
                and final.stat().st_size <= cap and saved.get("sha256") == sha256(final)):
            probe(final)
            return final
        raise Blocked("Downloaded source changed; create a new job")
    if final.exists() or marker.exists():
        raise Blocked("Uncommitted downloaded source exists; inspect it before retrying")
    url = validate_vod_url(job["source"], cfg.get("vod_allowed_hosts", []))
    require_active(cfg, db)
    # A failed direct-file download restarts; resumable upload is handled separately.
    with requests.get(url, stream=True, timeout=(20, 90), allow_redirects=False,
                      headers={"Accept-Encoding": "identity"}) as response:
        code = response.status_code
        if code in (401, 403, 404, 410):
            raise Blocked("Authorized VOD link unavailable; obtain a fresh direct-file URL")
        if code in (408, 425, 429) or 500 <= code <= 599:
            raise Retry(f"VOD temporary HTTP {code}")
        if code != 200:
            raise Blocked(f"VOD HTTP {code}; redirects and partial responses are not accepted")
        content_type = response.headers.get("Content-Type", "").lower()
        if any(value in content_type for value in ("mpegurl", "dash+xml", "text/html")):
            raise Blocked("Expected an authorized direct media file, not a playlist or web page")
        try:
            size = int(response.headers.get("Content-Length", "0"))
        except ValueError:
            raise Blocked("Invalid download length") from None
        if size < 0 or size > cap:
            raise Blocked("VOD exceeds configured download size limit")
        check_space(folder, size, cfg.get("minimum_free_gb", 5))
        written = 0
        with partial.open("wb") as handle:
            for chunk in response.iter_content(1024 * 1024):
                require_active(cfg, db)
                written += len(chunk)
                if written > cap:
                    raise Blocked("VOD exceeds configured download size limit")
                check_space(folder, len(chunk), cfg.get("minimum_free_gb", 5))
                handle.write(chunk)
            handle.flush()
            os.fsync(handle.fileno())
        if (size and written != size) or written == 0:
            raise Retry("Incomplete VOD download")
    require_active(cfg, db)
    probe(partial)
    partial.replace(final)
    atomic_json(marker, {"url_hash": url_hash, "size": final.stat().st_size, "sha256": sha256(final)})
    return final


def quality_report(source, outputs, *, encode_video=False, encode_audio=False):
    """Report the actual codec path and reject accidental resolution/FPS loss."""
    for item in outputs:
        if (item["width"], item["height"]) != (source["width"], source["height"]):
            raise Blocked("Prepared VOD resolution changed; quality check failed")
        a, b = source.get("nominal_fps"), item.get("nominal_fps")
        if a and b and abs(a - b) > max(0.1, a * 0.005):
            raise Blocked("Prepared VOD frame rate changed; quality check failed")
    def describe(item):
        return {"width": item["width"], "height": item["height"], "fps": item.get("fps"),
                "video_codec": item["codec"], "bitrate": item.get("bitrate"),
                "pixel_format": item.get("pixel_format"), "color_transfer": item.get("color_transfer")}
    return {"source": describe(source), "output": describe(outputs[0]), "parts": len(outputs),
            "mode": "encode" if encode_video else "copy", "audio_mode": "encode" if encode_audio else "copy",
            "video_stream_unchanged": not encode_video,
            "verification": "codec path, resolution and nominal FPS; no per-frame production comparison",
            "note": ("Uyumluluk için görüntü yeniden kodlandı; ek kayıp oluşabilir." if encode_video else
                     "Görüntü akışı yeniden kodlanmadan taşındı; kaynak çözünürlüğü ve FPS korundu.") +
                    " YouTube kendi görüntü sürümlerini işler; bu rapor YouTube kalite garantisi değildir."}


def prepare(src, folder, cfg):
    """Create validated MP4 parts; preserve codecs when H.264/AAC already fit.

    Segment muxing divides at existing keyframes without independently seeking
    each output, so a long recording does not repeat or omit GOPs at every cut.
    A pathological keyframe interval is rejected if a part exceeds the cap.
    """
    raw_folder = Path(folder)
    if raw_folder.is_symlink() or (hasattr(raw_folder, "is_junction") and raw_folder.is_junction()):
        raise Blocked("Media output directory must not be a link")
    src, folder = local_file(src), raw_folder.resolve()
    folder.mkdir(parents=True, exist_ok=True)
    info = probe(src)
    source = identity(src)
    max_seconds = min(42_600.0, float(cfg.get("part_seconds", 42_600)))
    max_bytes = min(240_000_000_000, int(cfg.get("part_bytes", 240_000_000_000)))
    audio_index = int(cfg.get("audio_stream_index", 0))
    if max_seconds < 1 or not math.isfinite(max_seconds) or max_bytes < 1 or audio_index < 0:
        raise Blocked("Invalid media split/audio settings")
    if info["audio"] and audio_index >= info["audio_streams"]:
        raise Blocked("Selected audio track is not present in recording")
    encode_video = info["codec"] != "h264" or info["pixel_format"] not in ("yuv420p", "yuvj420p")
    encode_audio = info["audio"] and info["audio_codecs"][audio_index] != "aac"
    policy, crf = cfg.get("video_reencode_policy", "preserve"), cfg.get("video_crf", 18)
    if policy not in ("preserve", "compatible") or type(crf) is not int or not 0 <= crf <= 23:
        raise Blocked("Invalid video quality settings")
    if encode_video and policy == "preserve":
        raise Blocked("Kalite koruma açık: bu kaynak yeniden kodlama gerektiriyor. Kaynağı inceleyin veya video_reencode_policy=compatible seçin.")
    if encode_video and info.get("color_transfer") in ("smpte2084", "arib-std-b67"):
        raise Blocked("HDR kaynak otomatik SDR'ye çevrilmez; renk koruyan ayrı işlem gerekli")
    settings = {"version": 3, "part_seconds": max_seconds, "part_bytes": max_bytes,
                "audio_stream_index": audio_index, "video_reencode_policy": policy, "video_crf": crf}
    manifest = artifact_path(folder, "prepared.json")
    if manifest.exists():
        saved = _read_manifest(manifest)
        if saved.get("source") != source or saved.get("settings") != settings:
            raise Blocked("Source or media settings changed after preparation; create a new job")
        paths = _prepared_paths(folder, saved)
        details = [_validate_part(p) for p in paths]
        quality = quality_report(info, details, encode_video=encode_video, encode_audio=encode_audio)
        atomic_json(folder / "quality.json", quality)
        return paths, dict(info, quality=quality)
    # A crash can occur after a part is moved but before the commit manifest is
    # written. Never overwrite those uncommitted bytes on an automatic retry.
    if any(folder.glob("vod-*.mp4")):
        raise Blocked("Uncommitted VOD outputs exist; inspect them before retrying")
    count = max(1, math.ceil(info["duration"] / max_seconds), math.ceil(source["size"] / max_bytes))
    span = info["duration"] / count
    required = source["size"] * 1.05 + (info["duration"] * 24_000 if encode_audio else 0)
    if encode_video:
        # CRF has no fixed output size. Reserve conservatively; do not throttle
        # every resolution to the old universal 12 Mbps cap.
        recommended = (68_000_000 if info["height"] > 1440 else 24_000_000 if info["height"] > 1080 else 12_000_000)
        required = max(source["size"] * 1.15, info["duration"] * recommended / 8)
    check_space(folder, int(required), cfg.get("minimum_free_gb", 5))
    threads = max(1, min(16, int(cfg.get("ffmpeg_threads", 2))))
    try:
        with tempfile.TemporaryDirectory(prefix="prepare-", dir=folder) as scratch:
            scratch = Path(scratch)
            args = ["ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
                    *INPUT_OPTIONS, "-i", src, "-map", "0:v:0", "-map", f"0:a:{audio_index}?",
                    "-map_metadata", "-1", "-map_chapters", "-1"]
            if encode_video:
                args += ["-c:v", "libx264", "-threads", threads, "-preset", "medium", "-crf", crf,
                         "-pix_fmt", "yuv420p", "-fps_mode", "passthrough"]
                if count > 1:
                    args += ["-force_key_frames", f"expr:gte(t,n_forced*{span:.6f})"]
            else:
                args += ["-c:v", "copy"]
            args += ["-c:a", "aac" if encode_audio else "copy"]
            if encode_audio:
                args += ["-b:a", "192k"]
            if count == 1:
                args += ["-movflags", "+faststart", scratch / "part-000.mp4"]
            else:
                args += ["-f", "segment", "-segment_time", f"{span:.6f}", "-reset_timestamps", "1",
                         "-segment_format", "mp4", "-segment_format_options", "movflags=+faststart",
                         scratch / "part-%03d.mp4"]
            run(*args, timeout=float(cfg.get("media_timeout_seconds", 86_400)))
            if identity(src) != source:
                raise Retry("Source changed while processing; wait for recording completion")
            generated = sorted(scratch.glob("part-*.mp4"))
            if not generated:
                raise Blocked("No prepared video was produced")
            details = [_validate_part(p) for p in generated]
            quality = quality_report(info, details, encode_video=encode_video, encode_audio=encode_audio)
            if abs(sum(p["duration"] for p in details) - info["duration"]) > 2 + len(details):
                raise Blocked("Prepared duration does not match the recording")
            result, rows = [], []
            for i, (p, detail) in enumerate(zip(generated, details), 1):
                final = artifact_path(folder, f"vod-{i:02}.mp4")
                if final.exists():
                    raise Blocked("A VOD output appeared during preparation; it was not overwritten")
                p.replace(final)
                result.append(final)
                rows.append({"file": final.name, "size": final.stat().st_size, "duration": detail["duration"],
                             "sha256": sha256(final)})
            atomic_json(folder / "quality.json", quality)
            atomic_json(manifest, {"source": source, "settings": settings, "parts": rows, "quality": quality})
            return result, dict(info, quality=quality)
    except Exception as exc:
        if isinstance(exc, WaitingForSpace) or _is_enospc(exc):
            reserve = cfg.get("minimum_free_gb", 5)
            reserve_bytes = math.ceil(float(reserve) * 1_000_000_000)
            free_after = shutil.disk_usage(folder).free
            needed = max(int(required) + reserve_bytes, max(free_after, reserve_bytes) + 1024 * 1024)
            raise WaitingForSpace(needed, free_after, reserve_bytes=reserve_bytes) from None
        raise


def _validate_part(path):
    result = probe(path)
    if result["duration"] > MAX_VIDEO_SECONDS or result["size"] > MAX_VIDEO_BYTES:
        raise Blocked("Prepared part exceeds YouTube limits; reduce part_seconds/part_bytes")
    return result


def clean_text(value, limit=250):
    text = " ".join(unicodedata.normalize("NFC", str(value)).split())
    text = "".join(c for c in text if not unicodedata.category(c).startswith("C"))
    return " ".join(text.split())[:limit]


def _font(size, bold=False):
    from PIL import ImageFont
    options = ["DejaVuSans-Bold.ttf" if bold else "DejaVuSans.ttf",
               "arialbd.ttf" if bold else "arial.ttf"]
    for candidate in options:
        try:
            return ImageFont.truetype(candidate, size)
        except OSError:
            pass
    return ImageFont.load_default(size=size)


def _fit_title(draw, title):
    words = clean_text(title, 140).split() or ["FiveM Roleplay"]
    for size in range(57, 30, -2):
        font, lines, line = _font(size, True), [], ""
        for word in words:
            trial = (line + " " + word).strip()
            if draw.textlength(trial, font=font) <= 1170 or not line:
                line = trial
            else:
                lines.append(line)
                line = word
        lines.append(line)
        if len(lines) <= 2 and all(draw.textlength(s, font=font) <= 1170 for s in lines):
            return font, lines
    line = " ".join(words)
    while line and draw.textlength(line + "…", font=font) > 1170:
        line = line[:-1]
    return font, [line.rstrip() + "…"]


def thumbnail(src, out, title):
    """Pick among three frames, then add a legible Turkish title."""
    from PIL import Image, ImageDraw, ImageStat
    src, raw_out = local_file(src), Path(out)
    parent = raw_out.parent
    if parent.is_symlink() or (hasattr(parent, "is_junction") and parent.is_junction()):
        raise Blocked("Thumbnail output directory must not be a link")
    out = artifact_path(parent, raw_out.name)
    out.parent.mkdir(parents=True, exist_ok=True)
    duration = probe(src)["duration"]
    selected = None
    best = -math.inf
    try:
        with tempfile.TemporaryDirectory(prefix="thumbnail-", dir=out.parent) as scratch:
            for i, fraction in enumerate((0.23, 0.47, 0.71)):
                frame = Path(scratch) / f"frame-{i}.jpg"
                run("ffmpeg", "-nostdin", "-loglevel", "error", "-y", "-ss", max(0, duration * fraction),
                    *INPUT_OPTIONS, "-i", src, "-frames:v", "1", "-vf",
                    "scale=1280:720:force_original_aspect_ratio=decrease,pad=1280:720:(ow-iw)/2:(oh-ih)/2,setsar=1", frame)
                with Image.open(frame) as image:
                    stats = ImageStat.Stat(image.convert("L"))
                    quality = stats.stddev[0] - abs(stats.mean[0] - 128) * 0.12
                    if quality > best:
                        best = quality
                        selected = image.convert("RGB").copy()
    except Exception as exc:
        if isinstance(exc, WaitingForSpace) or _is_enospc(exc):
            raise storage_wait(out.parent) from None
        raise
    if selected is None:
        raise Blocked("Could not extract a thumbnail frame")
    draw = ImageDraw.Draw(selected)
    draw.rectangle((0, 485, 1280, 720), fill=(12, 18, 27))
    draw.rectangle((0, 485, 13, 720), fill=(83, 252, 24))
    draw.text((43, 506), "FIVEM ROLEPLAY  /  YAYIN ARŞİVİ", font=_font(27, True), fill=(83, 252, 24))
    font, lines = _fit_title(draw, title)
    for i, line in enumerate(lines):
        draw.text((42, 553 + i * 66), line, font=font, fill="white", stroke_width=0)
    fd, temporary = tempfile.mkstemp(prefix=out.stem + ".", suffix=".tmp.jpg", dir=out.parent)
    tmp = Path(temporary)
    try:
        # Write only through the freshly created descriptor. A leftover named
        # thumbnail.tmp.jpg may be a link and is never opened or replaced.
        with os.fdopen(fd, "w+b") as handle:
            selected.save(handle, format="JPEG", quality=86, optimize=True)
            if handle.tell() >= 2_000_000:
                handle.seek(0)
                handle.truncate()
                selected.save(handle, format="JPEG", quality=70, optimize=True)
            handle.flush()
            os.fsync(handle.fileno())
        if artifact_path(out.parent, out.name) != out:
            raise Blocked("Thumbnail output directory changed during preparation")
        tmp.replace(out)
    finally:
        tmp.unlink(missing_ok=True)
