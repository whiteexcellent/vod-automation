"""Tiny local transcript fixtures: no Whisper model or media/network download."""

import hashlib
import json
import os
import tempfile
import unittest
import wave
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

from vod import ai, media, runtime
from vod.db import DB
from vod.errors import Blocked, Paused


class TranscriptIntegrityTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="transcript-integrity-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.source = self.root / "source.mkv"
        self.source.write_bytes(b"tiny-original-source")
        self.folder = self.root / "transcript-job"
        self.db = DB(self.root / "state")
        self.cfg = {"minimum_free_gb": 0, "ai_chunk_seconds": 30,
                    "whisper_model": "fake-local-model", "automation_paused": False}
        self.info = {"duration": 65, "audio": True, "audio_streams": 1}
        self.loads, self.recognitions = [], []
        self.on_recognition = None
        self.model = SimpleNamespace(transcribe=self.recognize)

    def recognize(self, path, **kwargs):
        self.recognitions.append(path)
        if self.on_recognition:
            self.on_recognition()
        return iter([SimpleNamespace(start=5, end=6, text="Polis geliyor",
                                     words=[], no_speech_prob=0)]), None

    def load_model(self, cfg, *, db=None):
        self.loads.append((cfg, db))
        self.assertIs(db, self.db)
        return self.model

    def fake_ffmpeg(self, *args, **kwargs):
        Path(args[-1]).write_bytes(b"tiny-fake-audio")
        return ""

    def execute(self):
        with patch.object(ai, "probe", return_value=self.info), \
                patch.object(ai, "run", side_effect=self.fake_ffmpeg), \
                patch.object(ai, "_model", side_effect=self.load_model):
            return ai.transcribe(self.source, self.folder, self.cfg, db=self.db)

    def metadata(self):
        return json.loads((self.folder / "transcript.meta.json").read_text(encoding="utf-8"))

    def chunks(self):
        return sorted(self.folder.glob("transcript-chunks-v3-*/chunk-*.json"))

    def rewrite_same_size_and_time(self, path):
        before = path.stat()
        value = bytearray(path.read_bytes())
        value[-1] ^= 1
        path.write_bytes(value)
        os.utime(path, ns=(before.st_atime_ns, before.st_mtime_ns))

    def pause(self, value):
        runtime.save(self.cfg, self.db, {"paused": value})

    def checkpoint_one_chunk(self):
        commit = ai._commit_transcript_file

        def stop_after_commit(source, target):
            commit(source, target)
            if target.name == "chunk-0000.json":
                self.pause(True)

        with patch.object(ai, "_commit_transcript_file", side_effect=stop_after_commit):
            with self.assertRaises(Paused):
                self.execute()
        self.assertEqual(len(self.chunks()), 1)
        self.assertFalse((self.folder / "transcript.json").exists())
        self.assertFalse(list(self.folder.rglob("*.wav")))

    def test_source_and_final_outputs_are_bound_and_cache_reuses_without_model(self):
        with patch.object(ai, "_transcript_source", wraps=ai._transcript_source) as fingerprint:
            rows = self.execute()
            self.assertEqual(fingerprint.call_count, 2, "Source is hashed at the boundaries, not per chunk")
        self.assertEqual([row["start"] for row in rows], [5, 33, 63])
        saved = self.metadata()
        self.assertEqual(saved["signature"]["source"]["sha256"], media.sha256(self.source))
        self.assertEqual(saved["sha256"], media.sha256(self.folder / "transcript.json"))
        self.assertEqual(saved["subtitle"]["sha256"], media.sha256(self.folder / "transcript.srt"))
        self.assertEqual(len(self.chunks()), 3)
        self.assertEqual(len(self.recognitions), 3)
        self.assertEqual(self.execute(), rows)
        self.assertEqual(len(self.loads), 1)
        self.assertEqual(len(self.recognitions), 3)
        self.assertFalse(list(self.folder.rglob("*.wav")))

    def test_same_size_same_timestamp_source_change_does_not_reuse_transcript(self):
        self.execute()
        out = self.folder / "transcript.json"
        original, identity = out.read_bytes(), media.identity(self.source)
        self.rewrite_same_size_and_time(self.source)
        self.assertEqual(media.identity(self.source), identity)
        with self.assertRaisesRegex(Blocked, "source or settings changed"):
            self.execute()
        self.assertEqual(out.read_bytes(), original)
        self.assertEqual(len(self.loads), 1)

    def test_valid_json_content_change_and_subtitle_corruption_are_detected(self):
        self.execute()
        out = self.folder / "transcript.json"
        original = out.read_bytes()
        out.write_bytes(original.replace(b"Polis", b"Polix"))
        with self.assertRaisesRegex(Blocked, "Transcript checksum changed"):
            self.execute()
        out.write_bytes(original)
        self.rewrite_same_size_and_time(self.folder / "transcript.srt")
        with self.assertRaisesRegex(Blocked, "subtitle checksum"):
            self.execute()
        self.assertEqual(len(self.loads), 1)

    def test_paused_checkpoint_resumes_only_uncached_chunks(self):
        self.checkpoint_one_chunk()
        self.pause(False)
        self.assertEqual(len(self.execute()), 3)
        self.assertEqual(len(self.recognitions), 3)
        self.assertEqual(len(self.loads), 2)

    def test_changed_chunk_text_is_rejected_before_model_loading(self):
        self.checkpoint_one_chunk()
        chunk = self.chunks()[0]
        corrupted = chunk.read_bytes().replace(b"Polis", b"Polix")
        chunk.write_bytes(corrupted)
        self.pause(False)
        with self.assertRaisesRegex(Blocked, "chunk checksum changed"):
            self.execute()
        self.assertEqual(chunk.read_bytes(), corrupted)
        self.assertEqual(len(self.loads), 1)

    def test_invalid_chunk_rows_and_envelope_bounds_are_rejected(self):
        self.checkpoint_one_chunk()
        self.pause(False)
        chunk = self.chunks()[0]
        valid = json.loads(chunk.read_text(encoding="utf-8"))
        changes = [
            {"start": float("nan")}, {"start": -1}, {"end": 31}, {"start": True}, {"end": 10 ** 400},
            {"text": []}, {"words": "invalid"},
            {"words": [{"start": 4, "end": 6, "word": "Polis geliyor"}]},
            {"words": [{"start": 5, "end": 6, "word": "Different text"}]},
        ]
        for change in changes:
            with self.subTest(row=change):
                value = json.loads(json.dumps(valid))
                value["rows"][0].update(change)
                # Recomputed hashes must not make structurally invalid data usable.
                value["rows_sha256"] = hashlib.sha256(json.dumps(
                    value["rows"], ensure_ascii=False, sort_keys=True,
                    separators=(",", ":")).encode()).hexdigest()
                chunk.write_text(json.dumps(value), encoding="utf-8")
                with self.assertRaises(Blocked):
                    self.execute()
        unordered = json.loads(json.dumps(valid))
        unordered["rows"].append(dict(unordered["rows"][0], start=3, end=4))
        unordered["rows_sha256"] = hashlib.sha256(ai._transcript_rows_bytes(unordered["rows"])).hexdigest()
        chunk.write_text(json.dumps(unordered), encoding="utf-8")
        with self.assertRaisesRegex(Blocked, "segment timing"):
            self.execute()
        for field, value in (("start", False), ("start", "0"), ("start", float("nan")),
                             ("end", float("inf")), ("index", False)):
            with self.subTest(field=field, value=value):
                changed = dict(valid, **{field: value})
                chunk.write_text(json.dumps(changed), encoding="utf-8")
                with self.assertRaisesRegex(Blocked, "chunk settings or bounds"):
                    self.execute()
        self.assertEqual(len(self.loads), 1)

    def test_oversized_saved_json_is_rejected_before_loading_whisper(self):
        self.execute()
        with patch.object(ai, "MAX_TRANSCRIPT_BYTES", 16):
            with self.assertRaisesRegex(Blocked, "too large"):
                self.execute()
        self.assertEqual(len(self.loads), 1)

    def test_legacy_manifest_and_weak_chunk_cache_are_preserved(self):
        self.folder.mkdir()
        out, meta = self.folder / "transcript.json", self.folder / "transcript.meta.json"
        out.write_text("[]", encoding="utf-8")
        meta.write_text('{"version":2}', encoding="utf-8")
        with self.assertRaisesRegex(Blocked, "Legacy transcript manifest"):
            self.execute()
        self.assertEqual(out.read_text(encoding="utf-8"), "[]")
        self.assertEqual(meta.read_text(encoding="utf-8"), '{"version":2}')
        out.unlink()
        meta.unlink()
        cache = self.folder / "transcript-chunks-aaaaaaaaaaaaaaaa"
        cache.mkdir()
        saved = cache / "chunk-0000.json"
        saved.write_text("[]", encoding="utf-8")
        with self.assertRaisesRegex(Blocked, "Legacy transcript chunks"):
            self.execute()
        self.assertEqual(saved.read_text(encoding="utf-8"), "[]")
        self.assertEqual(self.loads, [])

    def test_orphan_final_is_not_overwritten(self):
        self.folder.mkdir()
        out = self.folder / "transcript.json"
        out.write_bytes(b"preserve incomplete final")
        with self.assertRaisesRegex(Blocked, "Uncommitted transcript outputs"):
            self.execute()
        self.assertEqual(out.read_bytes(), b"preserve incomplete final")
        self.assertEqual(self.loads, [])

    def test_source_change_during_recognition_invalidates_checkpoint_cache(self):
        original, before = self.source.read_bytes(), self.source.stat()

        def mutate_once():
            self.rewrite_same_size_and_time(self.source)
            self.on_recognition = None

        self.on_recognition = mutate_once
        with self.assertRaisesRegex(Blocked, "Recording changed during transcription"):
            self.execute()
        self.assertFalse((self.folder / "transcript.json").exists())
        self.assertEqual(len(list(self.folder.glob("transcript-chunks-v3-*/invalid.json"))), 1)
        self.source.write_bytes(original)
        os.utime(self.source, ns=(before.st_atime_ns, before.st_mtime_ns))
        with self.assertRaisesRegex(Blocked, "earlier source change invalidated"):
            self.execute()
        self.folder = self.root / "unstable-final-fingerprint"
        fingerprint = ai._transcript_source(self.source)
        with patch.object(ai, "_transcript_source", side_effect=[fingerprint, Blocked("Changed while hashing")]):
            with self.assertRaisesRegex(Blocked, "could not be verified"):
                self.execute()
        with self.assertRaisesRegex(Blocked, "earlier source change invalidated"):
            self.execute()

    def test_fresh_database_pause_prevents_probe_and_model(self):
        self.pause(True)
        with patch.object(ai, "probe") as probe, patch.object(ai, "_model") as load:
            with self.assertRaises(Paused):
                ai.transcribe(self.source, self.folder, self.cfg, db=self.db)
        probe.assert_not_called()
        load.assert_not_called()

    def test_pause_after_model_load_prevents_audio_command(self):
        def loaded(cfg, *, db=None):
            self.pause(True)
            return self.model

        with patch.object(ai, "probe", return_value=self.info), \
                patch.object(ai, "_model", side_effect=loaded), patch.object(ai, "run") as run:
            with self.assertRaises(Paused):
                ai.transcribe(self.source, self.folder, self.cfg, db=self.db)
        run.assert_not_called()
        self.assertEqual(self.chunks(), [])

    def test_pause_inside_lazy_segment_iterator_is_not_swallowed(self):
        def segments():
            yield SimpleNamespace(start=5, end=6, text="Polis geliyor", words=[], no_speech_prob=0)
            self.pause(True)
            yield SimpleNamespace(start=7, end=8, text="Dur", words=[], no_speech_prob=0)

        self.model = SimpleNamespace(transcribe=lambda *args, **kwargs: (segments(), None))
        with self.assertRaises(Paused):
            self.execute()
        self.assertEqual(self.chunks(), [])
        self.assertFalse(list(self.folder.rglob("*.wav")))

    def test_model_entry_reads_current_pause_before_importing_constructor(self):
        self.pause(True)
        constructor = Mock()
        with patch.dict("sys.modules", {"faster_whisper": SimpleNamespace(WhisperModel=constructor)}):
            with self.assertRaises(Paused):
                ai._model(self.cfg, db=self.db)
        constructor.assert_not_called()

    def test_nonfinite_duration_and_configuration_are_rejected(self):
        for key, value in (("ai_chunk_seconds", float("inf")), ("ai_chunk_seconds", float("nan")),
                           ("ai_max_seconds", float("inf")), ("audio_stream_index", True)):
            with self.subTest(key=key, value=value), patch.dict(self.cfg, {key: value}):
                with self.assertRaises(Blocked):
                    self.execute()
        self.info["duration"] = float("nan")
        with self.assertRaises(Blocked):
            self.execute()
        self.assertEqual(self.loads, [])

    def test_hardlink_source_and_subtitle_are_rejected(self):
        alias = self.root / "source-hardlink.mkv"
        os.link(self.source, alias)
        try:
            with self.assertRaises(Blocked):
                self.execute()
        finally:
            alias.unlink()
        self.execute()
        sub = self.folder / "transcript.srt"
        sub_alias = self.root / "sub-hardlink.srt"
        os.link(sub, sub_alias)
        try:
            with self.assertRaises(Blocked):
                self.execute()
        finally:
            sub_alias.unlink()

    def test_non_builtin_float_timestamps_and_submillisecond_words_normalize_safely(self):
        class ScalarFloat:
            def __init__(self, value):
                self._value = float(value)

            def __float__(self):
                return self._value

        words = [
            SimpleNamespace(start=ScalarFloat(5.0001), end=ScalarFloat(5.0004), word="kisa"),
            SimpleNamespace(start=ScalarFloat(5.05), end=ScalarFloat(5.85), word="Polis"),
        ]
        self.info["duration"] = 30
        self.model = SimpleNamespace(
            transcribe=lambda *args, **kwargs: (
                iter([SimpleNamespace(start=ScalarFloat(5.0), end=ScalarFloat(5.9),
                                      text="kisa Polis", words=words, no_speech_prob=0)]),
                None,
            )
        )
        rows = self.execute()
        self.assertEqual(len(rows), 1)
        self.assertIs(type(rows[0]["start"]), float)
        self.assertIs(type(rows[0]["end"]), float)
        self.assertEqual(rows[0]["text"], "Polis")
        self.assertIs(type(rows[0]["words"][0]["start"]), float)

    def test_pyav_metadata_errors_fallback_decodes_pcm16_wav_and_reraises_other_typeerrors(self):
        seen_inputs = []

        def write_wav(*args, **kwargs):
            with wave.open(str(args[-1]), "wb") as handle:
                handle.setnchannels(1)
                handle.setsampwidth(2)
                handle.setframerate(16000)
                handle.writeframes(b"\x00\x10" * 160)
            return ""

        def fake_transcribe(audio_input, **kwargs):
            seen_inputs.append(type(audio_input).__name__)
            if isinstance(audio_input, str):
                raise TypeError("open() got an unexpected keyword argument 'metadata_errors'")
            return iter([SimpleNamespace(start=5, end=6, text="Polis", words=[], no_speech_prob=0)]), None

        self.info["duration"] = 30
        self.model = SimpleNamespace(transcribe=fake_transcribe)
        with patch.object(ai, "probe", return_value=self.info), \
                patch.object(ai, "run", side_effect=write_wav), \
                patch.object(ai, "_model", side_effect=self.load_model):
            try:
                import numpy  # noqa: F401
                rows = ai.transcribe(self.source, self.folder, self.cfg, db=self.db)
                self.assertEqual(rows[0]["text"], "Polis")
                self.assertEqual(seen_inputs, ["str", "ndarray"])
            except ImportError:
                with patch.object(ai, "_pcm16_wav_samples", return_value=[0.0] * 160) as decoder:
                    rows = ai.transcribe(self.source, self.folder, self.cfg, db=self.db)
                    self.assertEqual(rows[0]["text"], "Polis")
                    decoder.assert_called_once()

        broken = SimpleNamespace(transcribe=lambda *args, **kwargs: (_ for _ in ()).throw(TypeError("unrelated")))
        with self.assertRaisesRegex(TypeError, "unrelated"):
            ai._transcribe_wav(broken, self.root / "missing.wav", "tr")


if __name__ == "__main__":
    unittest.main()
