"""Optional speech recognition and reviewable FiveM highlight drafts.

Whisper performs speech recognition. Highlight ranking is an explicit transcript
heuristic, not a promise to understand humour or copyright. Short outputs remain
drafts for review and this module never uploads or publishes anything.
"""

from __future__ import annotations

import bisect
import hashlib
import json
import math
import os
import re
import tempfile
from pathlib import Path

from .errors import Blocked
from .media import (INPUT_OPTIONS, artifact_path, atomic_json, check_space, clean_text,
                    identity, local_file, probe, run, sha256)


def _model(cfg):
    try:
        from faster_whisper import WhisperModel
    except ImportError:
        raise Blocked("Install requirements-ai.txt to enable Whisper transcription") from None
    device = cfg.get("whisper_device", "cpu")
    try:
        return WhisperModel(
            cfg.get("whisper_model", "small"), device=device,
            compute_type="int8" if device == "cpu" else "float16",
            cpu_threads=max(1, min(16, int(cfg.get("ai_threads", 2)))), num_workers=1,
            local_files_only=not cfg.get("ai_allow_model_download", False),
            download_root=cfg.get("whisper_cache_dir") or None,
        )
    except Exception as exc:
        raise Blocked("Whisper model is unavailable; install/download the configured model first "
                      f"({type(exc).__name__})") from None


def _normalize_chunk(segments, offset, lo, hi):
    rows = []
    for segment in segments:
        if not math.isfinite(float(segment.start)) or not math.isfinite(float(segment.end)):
            continue
        original_start, original_end = offset + segment.start, offset + segment.end
        words = []
        for word in getattr(segment, "words", None) or []:
            a, b = offset + word.start, offset + word.end
            # The overlap belongs to exactly one chunk by word midpoint.
            if math.isfinite(a) and math.isfinite(b) and lo <= (a + b) / 2 < hi:
                a, b = max(lo, a), min(hi, b)
                text = clean_text(word.word, 100)
                if b > a and text:
                    words.append({"start": round(a, 3), "end": round(b, 3), "word": text})
        if getattr(segment, "words", None):
            if not words:
                continue
            start, end = words[0]["start"], words[-1]["end"]
            text = " ".join(w["word"] for w in words)
        else:
            if not lo <= (original_start + original_end) / 2 < hi:
                continue
            start, end = max(lo, original_start), min(hi, original_end)
            text = clean_text(segment.text, 2000)
        if end > start and text and float(getattr(segment, "no_speech_prob", 0)) < 0.9:
            rows.append({"start": round(start, 3), "end": round(end, 3), "text": text, "words": words})
    return rows


def transcribe(src, folder, cfg):
    """Transcribe bounded audio chunks and checkpoint them for resumable work.

    Full multi-hour PCM is never handed to faster-whisper. Each temporary WAV is
    mono 16 kHz, at most ai_chunk_seconds + four seconds. The model is loaded only
    when an uncached chunk actually needs recognition.
    """
    src, folder = local_file(src), Path(folder).resolve()
    folder.mkdir(parents=True, exist_ok=True)
    info = probe(src)
    if not info["audio"]:
        return []
    source = identity(src)
    duration = info["duration"]
    max_seconds = float(cfg.get("ai_max_seconds", 86_400))
    if duration > max_seconds:
        raise Blocked("Recording exceeds ai_max_seconds; split it or explicitly raise the limit")
    chunk_size = float(cfg.get("ai_chunk_seconds", 900))
    if not 30 <= chunk_size <= 1800:
        raise Blocked("ai_chunk_seconds must be between 30 and 1800")
    audio_index = int(cfg.get("audio_stream_index", 0))
    if audio_index < 0 or audio_index >= info["audio_streams"]:
        raise Blocked("Selected transcription audio track does not exist")
    stamp = {
        "version": 2, "source": source, "model": cfg.get("whisper_model", "small"),
        "language": cfg.get("whisper_language", "tr"), "chunk_seconds": chunk_size,
        "audio_stream_index": audio_index,
    }
    out, meta = folder / "transcript.json", folder / "transcript.meta.json"
    if out.exists() and meta.exists() and json.loads(meta.read_text(encoding="utf-8")) == stamp:
        rows = json.loads(out.read_text(encoding="utf-8"))
        if isinstance(rows, list):
            return rows
        raise Blocked("Invalid saved transcript")
    key = hashlib.sha256(json.dumps(stamp, sort_keys=True).encode()).hexdigest()[:16]
    cache = folder / f"transcript-chunks-{key}"
    cache.mkdir(exist_ok=True)
    model = None
    rows = []
    for index in range(math.ceil(duration / chunk_size)):
        lo, hi = index * chunk_size, min(duration, (index + 1) * chunk_size)
        chunk_json = cache / f"chunk-{index:04}.json"
        if chunk_json.exists():
            rows.extend(json.loads(chunk_json.read_text(encoding="utf-8")))
            continue
        offset, finish = max(0, lo - 2), min(duration, hi + 2)
        check_space(cache, math.ceil((finish - offset) * 32_000 + 1_000_000), cfg.get("minimum_free_gb", 5))
        if model is None:
            model = _model(cfg)
        wav = cache / f"audio-{index:04}.wav"
        try:
            run("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
                "-ss", offset, *INPUT_OPTIONS, "-i", src, "-t", finish - offset,
                "-map", f"0:a:{audio_index}", "-vn", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", wav)
            segments, _ = model.transcribe(
                str(wav), language=cfg.get("whisper_language", "tr") or None,
                vad_filter=True, word_timestamps=True, beam_size=5,
                condition_on_previous_text=False,
            )
            part = _normalize_chunk(segments, offset, lo, hi)
            atomic_json(chunk_json, part)
            rows.extend(part)
        finally:
            wav.unlink(missing_ok=True)
    if identity(src) != source:
        raise Blocked("Recording changed during transcription")
    rows.sort(key=lambda item: (item["start"], item["end"]))
    atomic_json(out, rows)
    atomic_json(meta, stamp)
    write_srt(folder / "transcript.srt", rows)
    return rows


def _fold(text):
    return clean_text(text, 4000).translate(str.maketrans("İIıŞşĞğÜüÖöÇç", "iiissgguuoocc")).lower()


# Word boundaries avoid false positives such as "plan" triggering "lan".
_CUES = {
    "polis": (2.0, re.compile(r"\b(?:polis\w*|kelepce\w*|tutuk\w*)\b")),
    "kovalamaca": (3.0, re.compile(r"\b(?:kovala\w*|kaciyor\w*|kacis\w*|kacin|kac|pesimiz\w*)\b")),
    "tehlike": (2.5, re.compile(r"\b(?:silah\w*|vurdu\w*|ates|yardim\w*|soygun\w*|rehin\w*)\b")),
    "tepki": (2.0, re.compile(r"\b(?:inanam\w*|imkansiz|yapma|hayir|nasil ya|ne oluyor|saka mi)\b")),
    "mizah_adayi": (2.0, re.compile(r"\b(?:kahkaha\w*|guldur\w*|komik|guluyorum|saka yaptim)\b")),
}


def candidates(segments, duration, count=3, length=45):
    """Rank separated draft windows using dialogue cues and nearby speech.

    Scores are heuristic rankings, not calibrated probabilities. Every returned
    row exposes its reason and requires human editorial review.
    """
    duration, length, count = float(duration), float(length), int(count)
    if not math.isfinite(duration) or duration <= 0 or not math.isfinite(length) or not 1 <= length <= 180:
        raise ValueError("Invalid highlight duration")
    if not 0 <= count <= 10:
        raise ValueError("Highlight count must be between 0 and 10")
    if count == 0 or duration < min(15, length):
        return []
    rows = sorted((s for s in segments if 0 <= s["start"] < s["end"] <= duration + 1), key=lambda s: s["start"])
    starts = [s["start"] for s in rows]
    features = []
    for row in rows:
        text = _fold(row["text"])
        hits = [(name, weight) for name, (weight, regex) in _CUES.items() if regex.search(text)]
        value = sum(weight for _, weight in hits)
        if value:
            value += min(1.5, row["text"].count("!") * 0.5)
        features.append((value, [name for name, _ in hits]))
    scored = []
    for index, (row, (cue_score, reasons)) in enumerate(zip(rows, features)):
        if cue_score < 2:
            continue
        start = max(0, min(row["start"] - min(8, length * 0.2), max(0, duration - length)))
        end = min(duration, start + length)
        first = max(0, bisect.bisect_left(starts, start) - 1)
        last = bisect.bisect_left(starts, end)
        nearby = [(s, f) for s, f in zip(rows[first:last], features[first:last]) if s["end"] > start]
        context_score = sum(f[0] for s, f in nearby)
        texts = [_fold(s["text"]) for s, _ in nearby]
        words = " ".join(texts).split()
        diversity = len(set(words)) / max(1, len(words))
        score = cue_score + min(8, context_score * 0.4) + min(2, len(words) / max(1, end - start))
        score *= 0.6 + 0.4 * diversity
        scored.append({
            "start": round(start, 3), "end": round(end, 3), "score": round(score, 3),
            "label": clean_text(row["text"], 120), "reasons": reasons,
            "selection_method": "transcript_heuristic_v2", "review_required": True,
        })
    selected = []
    for row in sorted(scored, key=lambda item: (-item["score"], item["start"])):
        if any(row["start"] < old["end"] and row["end"] > old["start"] for old in selected):
            continue
        selected.append(row)
        if len(selected) == count:
            break
    return sorted(selected, key=lambda item: item["start"])


def clock(seconds):
    seconds = int(seconds)
    if seconds >= 3600:
        return f"{seconds // 3600:02}:{seconds // 60 % 60:02}:{seconds % 60:02}"
    return f"{seconds // 60:02}:{seconds % 60:02}"


def chapters(segments, duration):
    if duration < 90 or not segments:
        return ""
    rows = sorted(segments, key=lambda item: item["start"])
    marks = [(0, "Yayın başlangıcı")]
    interval = max(60, duration / 10)
    target = interval
    for segment in rows:
        if segment["start"] >= target and segment["start"] < duration - 10:
            label = " ".join(clean_text(segment["text"], 140).split()[:8]).strip(".,!?")
            if label:
                marks.append((segment["start"], label))
                target = segment["start"] + interval
    # YouTube chapters require 00:00, at least three entries and ten-second gaps.
    if len(marks) < 3:
        return ""
    return "\n".join(clock(start) + " " + label for start, label in marks)


def ass_time(seconds):
    centiseconds = max(0, int(round(float(seconds) * 100)))
    return f"{centiseconds // 360000}:{centiseconds // 6000 % 60:02}:{centiseconds // 100 % 60:02}.{centiseconds % 100:02}"


def _srt_time(seconds):
    value = max(0, int(round(float(seconds) * 1000)))
    return f"{value // 3600000:02}:{value // 60000 % 60:02}:{value // 1000 % 60:02},{value % 1000:03}"


def write_srt(path, segments):
    rows = []
    for segment in segments:
        if segment["end"] > segment["start"]:
            rows.append(f"{len(rows) + 1}\n{_srt_time(segment['start'])} --> {_srt_time(segment['end'])}\n{clean_text(segment['text'], 2000)}\n")
    path = Path(path)
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text("\n".join(rows), encoding="utf-8-sig")
    tmp.replace(path)


def _ass_text(text):
    return clean_text(text, 180).replace("{", "(").replace("}", ")").replace("\\", "/")


def _subtitle_events(segments, start, end):
    events = []
    for segment in segments:
        if segment["end"] <= start or segment["start"] >= end:
            continue
        words = segment.get("words") or []
        if words:
            groups = [words[i:i + 4] for i in range(0, len(words), 4)]
        else:
            # Divide long imported lines to readable spans; no invented word timing.
            tokens = str(segment["text"]).split()
            groups = []
            for i in range(0, len(tokens), 6):
                a = segment["start"] + (segment["end"] - segment["start"]) * i / max(1, len(tokens))
                b = segment["start"] + (segment["end"] - segment["start"]) * min(i + 6, len(tokens)) / max(1, len(tokens))
                groups.append([{"start": a, "end": b, "word": " ".join(tokens[i:i + 6])}])
        for group in groups:
            a, b = max(start, group[0]["start"]), min(end, group[-1]["end"])
            text = _ass_text(" ".join(w["word"].strip() for w in group))
            if b > a and text:
                events.append(f"Dialogue: 0,{ass_time(a - start)},{ass_time(b - start)},Default,,0,0,0,,{text}")
    return events


def _ass_script(segments, clip, width, height):
    font_size = max(20, int(width * 0.057))
    margin = int(width * 0.075)
    vertical_margin = int(height * 0.19)
    header = [
        "[Script Info]", "ScriptType: v4.00+", f"PlayResX: {width}", f"PlayResY: {height}",
        "WrapStyle: 0", "ScaledBorderAndShadow: yes", "[V4+ Styles]",
        "Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding",
        f"Style: Default,Arial,{font_size},&H00FFFFFF,&H000000FF,&H00000000,&H80000000,-1,0,0,0,100,100,0,0,1,3,1,2,{margin},{margin},{vertical_margin},1",
        "[Events]", "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
    ]
    return "\n".join(header + _subtitle_events(segments, clip["start"], clip["end"])) + "\n"


def _short_folder(folder):
    folder = Path(folder)
    if folder.is_symlink():
        raise Blocked("Shorts directory must not be a symbolic link")
    return folder.resolve()


def _source_fingerprint(src):
    source = identity(src)
    checksum = sha256(src)
    if identity(src) != source:
        raise Blocked("Recording changed while computing its Shorts checksum")
    return dict(source, sha256=checksum)


def _checksum(value):
    return isinstance(value, str) and re.fullmatch(r"[0-9a-f]{64}", value) is not None


def _short_manifest(folder, name):
    if not isinstance(name, str) or re.fullmatch(r"short-(?:0[1-9]|10)\.mp4", name) is None:
        raise Blocked("Short output name is invalid")
    output = artifact_path(folder, name)
    subtitle = artifact_path(folder, output.stem + ".ass")
    manifest = artifact_path(folder, output.stem + ".json")
    try:
        if manifest.stat().st_size > 2 * 1024 * 1024:
            raise ValueError
        saved = json.loads(manifest.read_text(encoding="utf-8"))
        if not isinstance(saved, dict):
            raise ValueError
    except (OSError, ValueError, TypeError):
        raise Blocked("Short commit manifest is missing or invalid; preserve the files and inspect this job") from None
    signature = saved.get("signature")
    if not isinstance(signature, dict) or signature.get("version") != 3:
        raise Blocked("Legacy Short manifest lacks verified checksums; preserve the files and create a new reviewed job")
    source = signature.get("source")
    if (not isinstance(source, dict) or not isinstance(source.get("path"), str) or not source["path"]
            or type(source.get("size")) is not int or source["size"] <= 0
            or type(source.get("mtime_ns")) is not int or not _checksum(source.get("sha256"))):
        raise Blocked("Short source checksum is missing or invalid")
    try:
        start, end = float(signature["start"]), float(signature["end"])
        width, height = signature["width"], signature["height"]
        audio = signature["audio_stream_index"]
        if (not math.isfinite(start) or not math.isfinite(end) or not 0 <= start < end <= start + 180
                or type(width) is not int or type(height) is not int
                or not 180 <= width <= 2160 or not 320 <= height <= 3840
                or width % 2 or height % 2 or width * 16 != height * 9
                or type(audio) is not int or audio < 0):
            raise ValueError
    except (KeyError, ValueError, TypeError):
        raise Blocked("Short commit settings are invalid") from None
    rows = ((output, saved), (subtitle, saved.get("subtitle")))
    for path, row in rows:
        if (not isinstance(row, dict) or row.get("file") != path.name
                or type(row.get("size")) is not int or row["size"] <= 0
                or not _checksum(row.get("sha256"))):
            raise Blocked("Short output checksum is missing or invalid; preserve the saved output")
        if (not path.is_file() or path.stat().st_size != row["size"]
                or sha256(path) != row["sha256"]):
            raise Blocked("Short output checksum changed or output is missing; preserve the saved output")
        artifact_path(folder, path.name)
    if subtitle.stat().st_size > 2 * 1024 * 1024:
        raise Blocked("Short subtitle file is too large")
    try:
        script = subtitle.read_text(encoding="utf-8-sig")
    except (OSError, UnicodeError):
        raise Blocked("Short subtitle file is invalid") from None
    if (not _checksum(signature.get("subtitle_sha256"))
            or hashlib.sha256(script.encode("utf-8")).hexdigest() != signature["subtitle_sha256"]):
        raise Blocked("Short subtitle checksum does not match the render settings")
    return output, saved


def verify_short_outputs(folder, names):
    """Verify selected committed Short/ASS bytes before creating an upload client.

    The manifest binds outputs to the original recording's SHA-256 fingerprint.
    Verification does not reopen that recording, which may have been archived.
    """
    folder = _short_folder(folder)
    if (not isinstance(names, (list, tuple)) or len(names) > 10
            or any(not isinstance(name, str) for name in names) or len(names) != len(set(names))):
        raise Blocked("Selected Shorts list is invalid")
    return [_short_manifest(folder, name)[0] for name in names]


def _commit_short_file(source, target):
    # Both files live on the job's filesystem. A hard-link commit is atomic and
    # refuses an existing destination on Windows and POSIX, unlike replace().
    if source.is_symlink() or not source.is_file() or target.is_symlink():
        raise Blocked("Short commit paths must be ordinary files")
    try:
        os.link(source, target)
    except FileExistsError:
        raise Blocked("A Short output appeared during commit; it was not overwritten") from None
    source.unlink()


def shorts(src, folder, segments, clips, cfg=None):
    """Render portrait drafts with the entire gameplay frame and burned captions.

    The ASS filename is simple and relative to cwd, so Windows drive colons,
    spaces, apostrophes and Unicode directories never enter the filter parser.
    Final video, ASS and manifest files are never overwritten on retries.
    """
    cfg = cfg or {}
    if Path(src).is_symlink():
        raise Blocked("Shorts source must not be a symbolic link")
    src, folder = local_file(src), _short_folder(folder)
    folder.mkdir(parents=True, exist_ok=True)
    if not clips:
        return []
    if len(clips) > 10:
        raise Blocked("At most ten Shorts may be rendered per job")
    source_info = probe(src)
    width, height = int(cfg.get("shorts_width", 1080)), int(cfg.get("shorts_height", 1920))
    if not 180 <= width <= 2160 or not 320 <= height <= 3840 or width % 2 or height % 2 or width * 16 != height * 9:
        raise Blocked("Shorts dimensions must be even and have a 9:16 aspect ratio")
    audio_index = int(cfg.get("audio_stream_index", 0))
    if audio_index < 0 or (source_info["audio"] and audio_index >= source_info["audio_streams"]):
        raise Blocked("Selected Shorts audio track does not exist")
    threads = max(1, min(16, int(cfg.get("ffmpeg_threads", 2))))
    source = _source_fingerprint(src)
    result, pending = [], []
    with tempfile.TemporaryDirectory(prefix="short-work-", dir=folder) as scratch_dir:
        scratch = Path(scratch_dir)
        for index, clip in enumerate(clips, 1):
            start, end = float(clip["start"]), float(clip["end"])
            if not (math.isfinite(start) and math.isfinite(end) and 0 <= start < end <= source_info["duration"] + 0.05 and end - start <= 180):
                raise Blocked("Short clip times are outside the source or exceed three minutes")
            output = artifact_path(folder, f"short-{index:02}.mp4")
            subtitle = artifact_path(folder, f"short-{index:02}.ass")
            manifest = artifact_path(folder, f"short-{index:02}.json")
            script = _ass_script(segments, {"start": start, "end": end}, width, height)
            signature = {"version": 3, "source": source, "start": start, "end": end,
                         "width": width, "height": height, "audio_stream_index": audio_index,
                         "subtitle_sha256": hashlib.sha256(script.encode("utf-8")).hexdigest()}
            if manifest.exists():
                _, saved = _short_manifest(folder, output.name)
                if saved["signature"] != signature:
                    raise Blocked("Short source or settings changed; create a new job for a new edit")
                _validate_short(output, end - start, width, height)
                result.append(output)
                continue
            if output.exists() or subtitle.exists():
                raise Blocked("Uncommitted Short outputs exist; preserve them and inspect this job before retrying")
            check_space(folder, int((end - start) * 12_300_000 / 8), cfg.get("minimum_free_gb", 5))
            temporary = scratch / output.name
            draft_subtitle = scratch / subtitle.name
            draft_subtitle.write_text(script, encoding="utf-8-sig")
            # Relative filename is generated here; no user path enters FFmpeg's filter parser.
            filters = (
                f"[0:v:0]split=2[bg0][fg0];"
                f"[bg0]scale={width}:{height}:force_original_aspect_ratio=increase,crop={width}:{height},"
                f"boxblur=12:1,eq=brightness=-0.18[bg];"
                f"[fg0]scale={width}:{height}:force_original_aspect_ratio=decrease:force_divisible_by=2[fg];"
                f"[bg][fg]overlay=(W-w)/2:(H-h)/2,setsar=1,ass=filename={subtitle.name}[out]"
            )
            run("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y", "-ss", start,
                *INPUT_OPTIONS, "-i", src, "-t", end - start, "-filter_complex_threads", "1",
                "-filter_complex", filters, "-map", "[out]", "-map", f"0:a:{audio_index}?",
                "-map_metadata", "-1", "-map_chapters", "-1", "-c:v", "libx264", "-threads", threads,
                "-preset", "veryfast", "-crf", "22", "-pix_fmt", "yuv420p", "-maxrate", "12M", "-bufsize", "24M",
                "-c:a", "aac", "-b:a", "160k", "-movflags", "+faststart", temporary,
                cwd=scratch, timeout=float(cfg.get("media_timeout_seconds", 86_400)))
            _validate_short(artifact_path(scratch, temporary.name), end - start, width, height)
            saved = {"signature": signature, "file": output.name,
                     "size": temporary.stat().st_size, "sha256": sha256(temporary),
                     "subtitle": {"file": subtitle.name, "size": draft_subtitle.stat().st_size,
                                  "sha256": sha256(draft_subtitle)}}
            draft_manifest = scratch / manifest.name
            atomic_json(draft_manifest, saved)
            pending.append((temporary, draft_subtitle, draft_manifest, output, subtitle, manifest))
            result.append(output)
        if _source_fingerprint(src) != source:
            raise Blocked("Recording changed during Shorts rendering; no new finals were committed")
        for temporary, draft_subtitle, draft_manifest, output, subtitle, manifest in pending:
            for final in (output, subtitle, manifest):
                if artifact_path(folder, final.name).exists():
                    raise Blocked("A Short output appeared during rendering; it was not overwritten")
            _commit_short_file(temporary, output)
            _commit_short_file(draft_subtitle, subtitle)
            # Last commit marker: interruption before this step leaves preserved
            # orphan finals that the next attempt reports instead of overwriting.
            _commit_short_file(draft_manifest, manifest)
    return result


def _validate_short(path, duration, width, height):
    result = probe(path)
    if result["width"] != width or result["height"] != height or abs(result["duration"] - duration) > 0.6:
        raise Blocked("Short output dimensions/duration are invalid")
