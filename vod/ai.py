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
import stat
import tempfile
import wave
from pathlib import Path

from .errors import Blocked
from .media import (INPUT_OPTIONS, _is_link_or_reparse, artifact_path, atomic_json, check_space,
                    clean_text, identity, local_file, probe, run, sha256)
from .runtime import require_active


def _is_ordinary_file(path):
    try:
        st = Path(path).lstat()
    except FileNotFoundError:
        return False
    return (stat.S_ISREG(st.st_mode) and st.st_nlink == 1
            and not getattr(st, "st_file_attributes", 0) & 0x400)


def _model(cfg, *, db=None):
    require_active(cfg, db)
    try:
        from faster_whisper import WhisperModel
    except ImportError:
        raise Blocked("Install requirements-ai.txt to enable Whisper transcription") from None
    device = cfg.get("whisper_device", "cpu")
    require_active(cfg, db)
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
    offset, lo, hi = float(offset), float(lo), float(hi)
    rows = []
    for segment in segments:
        seg_start, seg_end = float(segment.start), float(segment.end)
        if not math.isfinite(seg_start) or not math.isfinite(seg_end):
            continue
        original_start, original_end = offset + seg_start, offset + seg_end
        words = []
        for word in getattr(segment, "words", None) or []:
            a, b = offset + float(word.start), offset + float(word.end)
            # The overlap belongs to exactly one chunk by word midpoint.
            if math.isfinite(a) and math.isfinite(b) and lo <= (a + b) / 2 < hi:
                ra, rb = round(float(max(lo, a)), 3), round(float(min(hi, b)), 3)
                text = clean_text(word.word, 100)
                if rb > ra and text:
                    words.append({"start": ra, "end": rb, "word": text})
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
        rs, re_ = round(float(start), 3), round(float(end), 3)
        if re_ > rs and text and float(getattr(segment, "no_speech_prob", 0)) < 0.9:
            rows.append({"start": rs, "end": re_, "text": text, "words": words})
    return rows


MAX_TRANSCRIPT_BYTES = 64 * 1024 * 1024
MAX_TRANSCRIPT_CHUNK_BYTES = 4 * 1024 * 1024
MAX_TRANSCRIPT_META_BYTES = 64 * 1024


def _transcript_source(src):
    source = identity(src)
    checksum = sha256(src)
    if identity(src) != source:
        raise Blocked("Recording changed while computing its transcript checksum")
    return dict(source, sha256=checksum)


def _transcript_rows_bytes(rows):
    return json.dumps(rows, ensure_ascii=False, sort_keys=True,
                      separators=(",", ":"), allow_nan=False).encode("utf-8")


def _transcript_json(path, limit):
    path = artifact_path(path.parent, path.name)
    try:
        if not path.is_file() or path.stat().st_size > limit:
            raise ValueError
        with path.open("rb") as handle:
            raw = handle.read(limit + 1)
        if len(raw) > limit:
            raise ValueError
        return json.loads(raw.decode("utf-8")), raw
    except (OSError, ValueError, TypeError, UnicodeError, RecursionError):
        raise Blocked("Saved transcript JSON is missing, too large or invalid; preserve it and inspect this job") from None


def _transcript_number(value):
    if type(value) not in (int, float):
        return False
    try:
        return math.isfinite(value)
    except OverflowError:
        return False


def _transcript_rows(rows, lo, hi):
    span = hi - lo
    if not isinstance(rows, list) or len(rows) > min(100_000, math.ceil(span * 8) + 32):
        raise Blocked("Saved transcript segment list is invalid or too large")
    previous, total_words = lo - 0.001, 0
    for row in rows:
        if not isinstance(row, dict) or set(row) != {"start", "end", "text", "words"}:
            raise Blocked("Saved transcript segment shape is invalid")
        start, end = row["start"], row["end"]
        if (not _transcript_number(start) or not _transcript_number(end)
                or not lo - 0.001 <= start < end <= hi + 0.001 or start < previous):
            raise Blocked("Saved transcript segment timing is invalid")
        previous = start
        text, words = row["text"], row["words"]
        if not isinstance(text, str) or not text or text != clean_text(text, 2000):
            raise Blocked("Saved transcript text is invalid")
        if not isinstance(words, list) or len(words) > 512:
            raise Blocked("Saved transcript words are invalid or too large")
        word_previous = start - 0.001
        for word in words:
            if not isinstance(word, dict) or set(word) != {"start", "end", "word"}:
                raise Blocked("Saved transcript word shape is invalid")
            a, b, label = word["start"], word["end"], word["word"]
            if (not _transcript_number(a) or not _transcript_number(b)
                    or not start - 0.001 <= a < b <= end + 0.001 or a < word_previous):
                raise Blocked("Saved transcript word timing is invalid")
            if not isinstance(label, str) or not label or label != clean_text(label, 100):
                raise Blocked("Saved transcript word text is invalid")
            word_previous = a
        if words and text != " ".join(word["word"] for word in words):
            raise Blocked("Saved transcript words do not match their text")
        total_words += len(words)
        if total_words > math.ceil(span * 16) + 64:
            raise Blocked("Saved transcript word list is too large")
    return rows


def _commit_transcript_file(source, target):
    if not _is_ordinary_file(source):
        raise Blocked("Transcript commit paths must be ordinary files")
    target = artifact_path(target.parent, target.name)
    try:
        os.link(source, target)
    except FileExistsError:
        raise Blocked("A transcript output appeared during commit; it was not overwritten") from None
    source.unlink()


def _commit_transcript_json(target, value, limit):
    with tempfile.TemporaryDirectory(prefix="transcript-write-", dir=target.parent) as temporary:
        draft = Path(temporary) / target.name
        atomic_json(draft, value)
        if draft.stat().st_size > limit:
            raise Blocked("Transcript checkpoint is too large")
        _commit_transcript_file(draft, target)


def _transcript_segments(segments, cfg, db):
    iterator = iter(segments)
    while True:
        require_active(cfg, db)
        try:
            segment = next(iterator)
        except StopIteration:
            return
        require_active(cfg, db)
        yield segment


def _read_transcript_output(folder, stamp, duration):
    meta, _ = _transcript_json(artifact_path(folder, "transcript.meta.json"), MAX_TRANSCRIPT_META_BYTES)
    if not isinstance(meta, dict) or meta.get("version") != 3:
        raise Blocked("Legacy transcript manifest lacks checksums; preserve the files and create a new reviewed job")
    if meta.get("signature") != stamp:
        raise Blocked("Transcript source or settings changed; preserve the files and create a new reviewed job")
    out = artifact_path(folder, "transcript.json")
    rows, raw = _transcript_json(out, MAX_TRANSCRIPT_BYTES)
    if (meta.get("file") != out.name or type(meta.get("size")) is not int
            or meta["size"] != len(raw) or not _checksum(meta.get("sha256"))
            or hashlib.sha256(raw).hexdigest() != meta["sha256"]):
        raise Blocked("Transcript checksum changed; preserve the saved output")
    _transcript_rows(rows, 0, duration)
    subtitle = artifact_path(folder, "transcript.srt")
    saved = meta.get("subtitle")
    if (not isinstance(saved, dict) or saved.get("file") != subtitle.name
            or type(saved.get("size")) is not int or not 0 <= saved["size"] <= MAX_TRANSCRIPT_BYTES
            or not _checksum(saved.get("sha256")) or not _is_ordinary_file(subtitle)
            or subtitle.stat().st_size != saved["size"] or sha256(subtitle) != saved["sha256"]):
        raise Blocked("Transcript subtitle checksum changed or output is missing; preserve the saved output")
    return rows


def _write_transcript_output(folder, stamp, rows):
    out = artifact_path(folder, "transcript.json")
    subtitle = artifact_path(folder, "transcript.srt")
    meta = artifact_path(folder, "transcript.meta.json")
    with tempfile.TemporaryDirectory(prefix="transcript-final-", dir=folder) as temporary:
        scratch = Path(temporary)
        draft_out, draft_subtitle, draft_meta = (scratch / item.name for item in (out, subtitle, meta))
        atomic_json(draft_out, rows)
        write_srt(draft_subtitle, rows)
        if max(draft_out.stat().st_size, draft_subtitle.stat().st_size) > MAX_TRANSCRIPT_BYTES:
            raise Blocked("Transcript output is too large")
        atomic_json(draft_meta, {
            "version": 3, "signature": stamp, "file": out.name,
            "size": draft_out.stat().st_size, "sha256": sha256(draft_out),
            "subtitle": {"file": subtitle.name, "size": draft_subtitle.stat().st_size,
                         "sha256": sha256(draft_subtitle)},
        })
        if draft_meta.stat().st_size > MAX_TRANSCRIPT_META_BYTES:
            raise Blocked("Transcript metadata is too large")
        if any(artifact_path(folder, item.name).exists() for item in (out, subtitle, meta)):
            raise Blocked("Uncommitted transcript outputs exist; preserve them and inspect this job")
        _commit_transcript_file(draft_out, out)
        _commit_transcript_file(draft_subtitle, subtitle)
        # The metadata is the last commit marker. Interrupted finals are retained.
        _commit_transcript_file(draft_meta, meta)


def _pcm16_wav_samples(path):
    """Decode ffmpeg's 16 kHz mono PCM16 WAV when PyAV rejects faster-whisper's av.open kwargs."""
    import numpy as np
    with wave.open(str(path), "rb") as wav:
        if (wav.getcomptype() != "NONE" or wav.getnchannels() != 1
                or wav.getsampwidth() != 2 or wav.getframerate() != 16000):
            raise Blocked("Extracted transcription WAV format is invalid")
        frames = wav.readframes(wav.getnframes())
    return np.frombuffer(frames, dtype="<i2").astype(np.float32) / 32768.0


def _transcribe_wav(model, wav, language):
    kwargs = {
        "language": language,
        "vad_filter": True,
        "word_timestamps": True,
        "beam_size": 5,
        "condition_on_previous_text": False,
    }
    try:
        return model.transcribe(str(wav), **kwargs)
    except TypeError as exc:
        if "metadata_errors" not in str(exc):
            raise
        return model.transcribe(_pcm16_wav_samples(wav), **kwargs)


def transcribe(src, folder, cfg, *, db=None):
    """Recognize bounded audio chunks with pause checks and verified checkpoints.

    Legacy identity-only caches are preserved for review, never silently reused
    or overwritten. Source SHA-256 is checked once before and once after work;
    it is not recomputed for each chunk of a multi-hour recording.
    """
    require_active(cfg, db)
    if _is_link_or_reparse(src) or (Path(src).exists() and not _is_ordinary_file(src)) or _is_link_or_reparse(folder):
        raise Blocked("Transcript source and directory must not be symbolic links")
    src, folder = local_file(src), Path(folder).resolve()
    folder.mkdir(parents=True, exist_ok=True)
    require_active(cfg, db)
    info = probe(src)
    if not info["audio"]:
        return []
    duration, max_seconds = info["duration"], cfg.get("ai_max_seconds", 86_400)
    if (not _transcript_number(duration) or duration <= 0
            or not _transcript_number(max_seconds) or max_seconds <= 0):
        raise Blocked("Transcript duration and ai_max_seconds must be finite positive numbers")
    if duration > max_seconds:
        raise Blocked("Recording exceeds ai_max_seconds; split it or explicitly raise the limit")
    chunk_size = cfg.get("ai_chunk_seconds", 900)
    if not _transcript_number(chunk_size) or not 30 <= chunk_size <= 1800:
        raise Blocked("ai_chunk_seconds must be a finite number between 30 and 1800")
    chunk_size = float(chunk_size)
    audio_index = cfg.get("audio_stream_index", 0)
    if type(audio_index) is not int or not 0 <= audio_index < info["audio_streams"]:
        raise Blocked("Selected transcription audio track does not exist")
    require_active(cfg, db)
    source = _transcript_source(src)
    require_active(cfg, db)
    stamp = {
        "version": 3, "source": source, "duration": duration,
        "model": cfg.get("whisper_model", "small"),
        "language": cfg.get("whisper_language", "tr"), "chunk_seconds": chunk_size,
        "audio_stream_index": audio_index,
    }
    out, subtitle, meta = (artifact_path(folder, name) for name in
                           ("transcript.json", "transcript.srt", "transcript.meta.json"))
    if any(path.exists() for path in (out, subtitle, meta)):
        if not out.exists() or not meta.exists():
            raise Blocked("Uncommitted transcript outputs exist; preserve them and inspect this job")
        return _read_transcript_output(folder, stamp, duration)
    if any(re.fullmatch(r"transcript-chunks-[0-9a-f]{16}", path.name) for path in folder.iterdir()):
        raise Blocked("Legacy transcript chunks lack checksums; preserve them and create a new reviewed job")
    key = hashlib.sha256(json.dumps(stamp, sort_keys=True).encode()).hexdigest()[:16]
    cache = folder / f"transcript-chunks-v3-{key}"
    if _is_link_or_reparse(cache) or cache.resolve().parent != folder or (cache.exists() and not cache.is_dir()):
        raise Blocked("Transcript cache directory is unsafe")
    cache.mkdir(exist_ok=True)
    invalid = artifact_path(cache, "invalid.json")
    if invalid.exists():
        raise Blocked("An earlier source change invalidated this transcript cache; preserve it and create a new reviewed job")
    model, rows, total_bytes = None, [], 0
    for index in range(math.ceil(duration / chunk_size)):
        require_active(cfg, db)
        lo, hi = index * chunk_size, min(duration, (index + 1) * chunk_size)
        chunk_json = artifact_path(cache, f"chunk-{index:04}.json")
        if chunk_json.exists():
            saved, _ = _transcript_json(chunk_json, MAX_TRANSCRIPT_CHUNK_BYTES)
            if (not isinstance(saved, dict) or saved.get("version") != 3
                    or saved.get("signature") != stamp or type(saved.get("index")) is not int
                    or saved["index"] != index or not _transcript_number(saved.get("start"))
                    or not _transcript_number(saved.get("end"))
                    or saved["start"] != lo or saved["end"] != hi):
                raise Blocked("Saved transcript chunk settings or bounds are invalid")
            part = _transcript_rows(saved.get("rows"), lo, hi)
            if (not _checksum(saved.get("rows_sha256"))
                    or hashlib.sha256(_transcript_rows_bytes(part)).hexdigest() != saved["rows_sha256"]):
                raise Blocked("Transcript chunk checksum changed; preserve the saved chunk")
        else:
            offset, finish = max(0, lo - 2), min(duration, hi + 2)
            check_space(cache, math.ceil((finish - offset) * 32_000 + 1_000_000), cfg.get("minimum_free_gb", 5))
            if model is None:
                model = _model(cfg, db=db)
            require_active(cfg, db)
            with tempfile.TemporaryDirectory(prefix="transcript-audio-", dir=cache) as temporary:
                wav = Path(temporary) / "audio.wav"
                run("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
                    "-ss", offset, *INPUT_OPTIONS, "-i", src, "-t", finish - offset,
                    "-map", f"0:a:{audio_index}", "-vn", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", wav)
                require_active(cfg, db)
                segments, _ = _transcribe_wav(model, wav, cfg.get("whisper_language", "tr") or None)
                part = _normalize_chunk(_transcript_segments(segments, cfg, db), offset, lo, hi)
            part.sort(key=lambda item: (item["start"], item["end"]))
            _transcript_rows(part, lo, hi)
            _commit_transcript_json(chunk_json, {
                "version": 3, "signature": stamp, "index": index, "start": lo, "end": hi,
                "rows": part, "rows_sha256": hashlib.sha256(_transcript_rows_bytes(part)).hexdigest(),
            }, MAX_TRANSCRIPT_CHUNK_BYTES)
        total_bytes += len(_transcript_rows_bytes(part))
        if total_bytes > MAX_TRANSCRIPT_BYTES:
            raise Blocked("Transcript output is too large")
        rows.extend(part)
    require_active(cfg, db)
    try:
        finished_source = _transcript_source(src)
    except (Blocked, OSError):
        _commit_transcript_json(invalid, {"version": 3, "reason": "source_unverifiable"}, MAX_TRANSCRIPT_META_BYTES)
        raise Blocked("Recording could not be verified after transcription; preserved checkpoints were invalidated") from None
    if finished_source != source:
        _commit_transcript_json(invalid, {"version": 3, "reason": "source_changed"}, MAX_TRANSCRIPT_META_BYTES)
        raise Blocked("Recording changed during transcription; preserved checkpoints were invalidated")
    require_active(cfg, db)
    rows.sort(key=lambda item: (item["start"], item["end"]))
    _transcript_rows(rows, 0, duration)
    _write_transcript_output(folder, stamp, rows)
    return rows


def _fold(text):
    return clean_text(text, 4000).translate(str.maketrans("İIıŞşĞğÜüÖöÇç", "iiissgguuoocc")).lower()


# Word boundaries avoid false positives such as "plan" triggering "lan".
_CUES = {
    "polis": (2.0, re.compile(r"\b(?:polis\w*|kelepce\w*|tutuk\w*|gozalti\w*|siren\w*)\b")),
    "kovalamaca": (3.0, re.compile(r"\b(?:kovala\w*|kaciyor\w*|kacis\w*|kacma\w*|kacin|kac|pesimiz\w*|pesindey\w*|yakala\w*|gazla\w*|bas gaza)\b")),
    "tehlike": (2.5, re.compile(r"\b(?:silah\w*|vurdu\w*|ates|yardim\w*|soygun\w*|rehin\w*|bomba\w*|catis\w*|yarali\w*|saldir\w*|kurtar\w*)\b")),
    "tepki": (2.0, re.compile(r"\b(?:inanam\w*|imkansiz|yapma|hayir|nasil ya|ne oluyor|saka mi|ciddi misin\w*|olamaz\w*|eyvah|mahvol\w*|yuh|oha|helal)\b")),
    "mizah_adayi": (2.0, re.compile(r"\b(?:kahkaha\w*|guldur\w*|komik|guluyorum|saka yaptim|delirdim|kafayi yedi\w*|rezil\w*)\b")),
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
    if _is_link_or_reparse(folder):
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
        if (not _is_ordinary_file(path) or path.stat().st_size != row["size"]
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
    if not _is_ordinary_file(source) or _is_link_or_reparse(target) or (target.exists() and not _is_ordinary_file(target)):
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
    if _is_link_or_reparse(src) or (Path(src).exists() and not _is_ordinary_file(src)):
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
