"""Offline samples: finite in-memory HTTP fixtures and local synthetic FFmpeg."""

import contextlib
import copy
import http.client
import io
import json
import os
import shutil
import socket
import subprocess
import tempfile
import threading
import time
import unittest
from pathlib import Path
from unittest.mock import patch

from vod import runtime, samples
from vod.db import DB
from vod.errors import Blocked, Paused, WaitingForSpace


VIDEO_ID = "11111111-2222-3333-4444-555555555555"
SOURCE = f"https://kick.com/jantoo/videos/{VIDEO_ID}"
BASE = "https://fixture.cloudfront.net/archive/"
MASTER = BASE + "master.m3u8?token=DO-NOT-PERSIST"
VARIANT = BASE + "low.m3u8"
PLAYBACK = f"https://web.kick.com/api/v1/stream/{VIDEO_ID}/playback"
LISTING = "https://web.kick.com/api/v1/channels/123/videos"
MASTER_BODY = ("#EXTM3U\n#EXT-X-VERSION:3\n"
               '#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080,CODECS="avc1.640028,mp4a.40.2"\n'
               "high.m3u8\n"
               '#EXT-X-STREAM-INF:BANDWIDTH=700000,RESOLUTION=640x360,CODECS="avc1.4d401e,mp4a.40.2"\n'
               "low.m3u8\n").encode()


def playlist(count=12, length=6, ending=True):
    return ("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n"
            "#EXT-X-PLAYLIST-TYPE:VOD\n"
            + "".join(f"#EXTINF:{length:.6f},\ns{i:03d}.ts\n" for i in range(count))
            + ("#EXT-X-ENDLIST\n" if ending else "")).encode()


def provider_routes():
    return {
        PLAYBACK: json.dumps({"video_session": {"creator_id": "123"},
                              "playback_url": {"vod": MASTER}}).encode(),
        LISTING: json.dumps({"data": [{"id": VIDEO_ID, "status": "public", "is_live": False,
                                      "duration": 72, "channel": {"slug": "jantoo"}}]}).encode(),
        MASTER: MASTER_BODY,
        VARIANT: playlist(),
    }


class Response:
    def __init__(self, data=b"", status=200, headers=None, fail_after=None, read_callback=None):
        self.status, self.data = status, io.BytesIO(data)
        self.headers = list(headers) if headers is not None else [("Content-Length", str(len(data)))]
        self.fail_after, self.read_callback, self.total = fail_after, read_callback, 0

    def getheaders(self):
        return self.headers

    def getheader(self, name):
        values = [value for key, value in self.headers if key.lower() == name.lower()]
        return values[0] if values else None

    def read(self, size):
        if self.fail_after is not None and self.total >= self.fail_after:
            raise http.client.IncompleteRead(b"xyz")
        data = self.data.read(min(size, 4096))
        self.total += len(data)
        if self.read_callback:
            self.read_callback()
        return data

    def close(self):
        pass


class Transport:
    def __init__(self, routes):
        self.routes, self.calls, self.read_total = routes, [], 0

    @contextlib.contextmanager
    def __call__(self, url, method, body, ctx, addresses):
        self.calls.append((url, method, body))
        if url not in self.routes:
            raise AssertionError("Unexpected fixture request")
        raw = self.routes[url]
        response = raw() if callable(raw) else raw if isinstance(raw, Response) else Response(raw)
        try:
            yield response
        finally:
            self.read_total += response.total


class SampleTestCase(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.cfg = {"channel_slug": "jantoo", "data_dir": str(self.root / "data"),
                    "minimum_free_gb": 0, "automation_paused": False,
                    "video_reencode_policy": "preserve", "video_crf": 18,
                    "max_download_bytes": 256_000_000_000}
        self.payload = {"source": SOURCE, "start_seconds": 13, "duration_seconds": 30}

    def context(self, **payload):
        state = samples.create_plan(self.cfg, dict(self.payload, **payload))
        folder = samples._folder(self.cfg, state["id"])
        state.update(status="running", message=samples.MESSAGES["running"])
        return samples._Context(self.cfg, state, folder)

    def execute(self, routes, **kwargs):
        transport = Transport(routes)
        with patch.object(samples, "_open_response", transport):
            result = samples.run(self.cfg, self.payload, **kwargs)
        return result, transport


class PlanningTests(SampleTestCase):
    def test_planning_and_local_status_while_paused_do_not_connect_or_mutate_config(self):
        self.cfg["automation_paused"] = True
        before = copy.deepcopy(self.cfg)
        with patch.object(samples, "_open_response", side_effect=AssertionError("offline plan")):
            checked = samples.validate_request(self.cfg, self.payload)
            plan = samples.create_plan(self.cfg, checked)
            self.assertEqual(samples.get_sample(self.cfg, plan["id"]), plan)
            self.assertEqual(samples.list_samples(self.cfg), [plan])
        self.assertEqual(self.cfg, before)
        self.assertFalse((self.root / "data" / "queue.sqlite").exists())
        self.assertEqual(plan["status"], "planned")
        self.assertEqual(plan["http_body_bytes"], 0)
        self.assertEqual(plan["request"]["max_download_bytes"], 24 * samples.MIB)
        if os.name != "nt":
            self.assertEqual((samples._folder(self.cfg, plan["id"]).stat().st_mode & 0o777), 0o700)

    def test_input_limits_types_wrong_channel_and_arbitrary_urls(self):
        invalid = [{"source": SOURCE.replace("/jantoo/", "/other/")}, {"source": BASE + "x.m3u8"},
                   {"source": SOURCE + "?token=x"}, {"start_seconds": float("inf")},
                   {"start_seconds": True}, {"start_seconds": -1}, {"duration_seconds": 29},
                   {"duration_seconds": 61}, {"duration_seconds": 30.0}, {"max_height": 720},
                   {"max_height": "360"}, {"max_download_bytes": True}, {"max_download_bytes": 0},
                   {"max_download_bytes": samples.MAX_BODY_BYTES + 1}, {"timeout_seconds": 301},
                   {"timeout_seconds": 0}, {"privacy": "public"}, {"upload": True}]
        for changes in invalid:
            with self.subTest(changes=changes), self.assertRaises(ValueError):
                samples.validate_request(self.cfg, dict(self.payload, **changes))

    def test_pause_before_run_and_persisted_pause_are_fail_closed(self):
        db = DB(self.cfg["data_dir"])
        runtime.save(self.cfg, db, {"paused": True})
        before = copy.deepcopy(self.cfg)
        with patch.object(samples, "_open_response") as remote:
            result = samples.run(self.cfg, self.payload)  # Auto-observes existing DB, read-only.
        remote.assert_not_called()
        self.assertEqual(result["status"], "paused")
        self.assertEqual(result["http_body_bytes"], 0)
        self.assertTrue(runtime.status(self.cfg, db)["paused"])
        self.assertEqual(self.cfg, before)
        with db.conn() as connection:
            for table in ("jobs", "uploads", "sources"):
                self.assertEqual(connection.execute(f"SELECT count(*) FROM {table}").fetchone()[0], 0)

    def test_stop_event_does_not_change_global_pause_and_cannot_retry_same_plan(self):
        db = DB(self.cfg["data_dir"])
        stopped = threading.Event()
        stopped.set()
        result = samples.run(self.cfg, self.payload, db=db, stop_event=stopped)
        self.assertEqual(result["status"], "paused")
        self.assertFalse(runtime.status(self.cfg, db)["paused"])
        with self.assertRaises(Blocked):
            samples.run(self.cfg, result["id"], db=db)

    def test_media_process_is_killed_when_sample_stop_event_arrives(self):
        ctx = self.context()
        stopped = threading.Event()
        ctx.stop_event = stopped
        class Process:
            returncode = None
            killed = False
            def poll(self):
                return self.returncode
            def kill(self):
                self.killed = True
                self.returncode = -9
            def wait(self, timeout=None):
                return self.returncode
        process = Process()
        def launch(*args, **kwargs):
            stopped.set()
            return process
        with patch.object(samples.subprocess, "Popen", launch), self.assertRaises(Paused):
            samples._command(ctx, ["ffmpeg", "fixture"])
        self.assertTrue(process.killed)
        self.assertFalse(self.cfg["automation_paused"])

    def test_competing_samples_are_rejected_and_stale_running_becomes_interrupted(self):
        plan = samples.create_plan(self.cfg, self.payload)
        folder = samples._folder(self.cfg, plan["id"])
        plan.update(status="running", stage="download", message=samples.MESSAGES["running"])
        samples.atomic_json(folder / "manifest.json", plan)
        (folder / "input.ts").write_bytes(b"partial")
        with samples._RunLock(samples._root(self.cfg)):
            self.assertEqual(samples.get_sample(self.cfg, plan["id"])["status"], "running")
            with self.assertRaises(Blocked):
                samples.run(self.cfg, self.payload)
        with patch.object(samples, "_open_response") as remote:
            recovered = samples.get_sample(self.cfg, plan["id"])
        remote.assert_not_called()
        self.assertEqual(recovered["status"], "interrupted")
        self.assertFalse((folder / "input.ts").exists())
        self.assertEqual(samples.get_sample(self.cfg, plan["id"]), recovered)

    def test_traversal_symlinks_and_corrupt_manifests_never_expose_foreign_bytes(self):
        plan = samples.create_plan(self.cfg, self.payload)
        folder = samples._folder(self.cfg, plan["id"])
        for sample_id in ("../outside", "/etc/passwd", plan["id"] + "/x", "A" * 32):
            with self.subTest(sample_id=sample_id), self.assertRaises(ValueError):
                samples.get_sample(self.cfg, sample_id)
        saved = folder / "manifest.json"
        original = saved.read_bytes()
        variants = [b"[]", b"not json", original + b"x", original.replace(b'"version": 1', b'"version": true'),
                    original.replace(b'"planned"', b'"https://signed.invalid/?token=secret"'),
                    original.replace(b'"source_signature": "', b'"source_signature": "0')]
        for data in variants:
            saved.write_bytes(data)
            with self.subTest(data=data[:40]), self.assertRaises(Blocked):
                samples.get_sample(self.cfg, plan["id"])
            rows = samples.list_samples(self.cfg)
            self.assertEqual(rows[0]["error_code"], "invalid_state")
            self.assertNotIn("secret", json.dumps(rows))
        saved.unlink()
        outside = self.root / "foreign.txt"
        outside.write_bytes(original)
        try:
            saved.symlink_to(outside)
        except OSError:
            self.skipTest("Symlinks unavailable")
        with self.assertRaises(Blocked):
            samples.get_sample(self.cfg, plan["id"])
        self.assertEqual(outside.read_bytes(), original)

    def test_symlinked_sample_root_is_rejected(self):
        data = Path(self.cfg["data_dir"])
        data.mkdir()
        outside = self.root / "outside"
        outside.mkdir()
        try:
            (data / "samples").symlink_to(outside, target_is_directory=True)
        except OSError:
            self.skipTest("Symlinks unavailable")
        with self.assertRaises(Blocked):
            samples.create_plan(self.cfg, self.payload)
        self.assertEqual(list(outside.iterdir()), [])


class FilesystemSafetyTests(SampleTestCase):
    def planned_folder(self):
        plan = samples.create_plan(self.cfg, self.payload)
        return plan, samples._folder(self.cfg, plan["id"])

    def foreign_files(self, folder):
        folder.mkdir(parents=True)
        expected = {name: ("FOREIGN " + name).encode() for name in
                    ("input.ts", "sample.part.mp4", "sample.mp4", "manifest.json")}
        for name, data in expected.items():
            (folder / name).write_bytes(data)
        return expected

    def assert_foreign_untouched(self, folder, expected):
        self.assertEqual({path.name: path.read_bytes() for path in folder.iterdir()}, expected)

    def directory_link(self, link, target):
        try:
            link.symlink_to(target, target_is_directory=True)
        except OSError:
            self.skipTest("Directory symlinks unavailable; native pinned-handle test covers Windows rename")

    def test_cleanup_and_manifest_write_reject_replaced_sample_symlink(self):
        plan, folder = self.planned_folder()
        moved = folder.with_name("preserved-original")
        folder.rename(moved)
        outside = self.root / "outside"
        expected = self.foreign_files(outside)
        self.directory_link(folder, outside)
        for action in (lambda: samples._cleanup(folder), lambda: samples._write(folder, plan)):
            with self.assertRaises(samples.SampleError) as error:
                action()
            self.assertEqual(error.exception.code, "invalid_state")
            self.assert_foreign_untouched(outside, expected)
        self.assertTrue((moved / "manifest.json").exists())

    def test_cleanup_and_write_reject_linked_ancestor_even_when_leaf_is_plain_directory(self):
        plan, folder = self.planned_folder()
        (folder / "input.ts").write_bytes(b"owned partial")
        data = Path(self.cfg["data_dir"])
        moved = self.root / "preserved-data"
        data.rename(moved)
        outside_root = self.root / "outside"
        outside = outside_root / "samples" / plan["id"]
        expected = self.foreign_files(outside)
        self.directory_link(data, outside_root)
        self.assertFalse(folder.is_symlink())
        with self.assertRaises(samples.SampleError):
            samples._cleanup(folder)
        with self.assertRaises(samples.SampleError):
            samples._write(folder, plan)
        self.assert_foreign_untouched(outside, expected)
        self.assertEqual((moved / "samples" / plan["id"] / "input.ts").read_bytes(), b"owned partial")

    def test_hardlinked_empty_run_lock_never_writes_into_foreign_file(self):
        root = samples._root(self.cfg, create=True)
        outside = self.root / "empty-foreign-file"
        outside.touch()
        try:
            os.link(outside, root / ".run.lock")
        except OSError:
            self.skipTest("Hardlinks unavailable")
        with self.assertRaises(Blocked):
            with samples._RunLock(root):
                self.fail("A linked lock must not be acquired")
        self.assertEqual(outside.read_bytes(), b"")
        self.assertEqual((root / ".run.lock").read_bytes(), b"")

    def test_existing_empty_run_lock_is_preserved_and_rejected(self):
        root = samples._root(self.cfg, create=True)
        lock = root / ".run.lock"
        lock.touch()
        with self.assertRaises(Blocked):
            with samples._RunLock(root):
                self.fail("An uninitialized existing lock needs inspection")
        self.assertEqual(lock.read_bytes(), b"")

    @unittest.skipIf(os.name == "nt", "Windows pinned directories prevent replacement; covered separately")
    def test_failed_run_cannot_clean_or_write_through_replacement_folder(self):
        plan, folder = self.planned_folder()
        outside = self.root / "outside"
        expected = self.foreign_files(outside)
        moved = folder.with_name("preserved-run")
        saved = []
        def replaced_then_failed(ctx):
            ctx.update("download", force=True)
            with os.fdopen(ctx.scope.create("input.ts"), "wb") as handle:
                handle.write(b"owned partial")
            saved.append((folder / "manifest.json").read_bytes())
            folder.rename(moved)
            self.directory_link(folder, outside)
            raise samples.SampleError("network")
        with patch.object(samples, "_extract", side_effect=replaced_then_failed), self.assertRaises(samples.SampleError) as error:
            samples.run(self.cfg, plan["id"])
        self.assertEqual(error.exception.code, "invalid_state")
        self.assert_foreign_untouched(outside, expected)
        self.assertEqual((moved / "input.ts").read_bytes(), b"owned partial")
        self.assertEqual((moved / "manifest.json").read_bytes(), saved[0])

    @unittest.skipIf(os.name == "nt", "Windows pinned directories prevent replacement; covered separately")
    def test_plain_directory_replacement_is_rejected_by_identity(self):
        plan, folder = self.planned_folder()
        moved = folder.with_name("preserved-run")
        expected = {}
        def replaced_then_failed(ctx):
            ctx.update("download", force=True)
            folder.rename(moved)
            expected.update(self.foreign_files(folder))
            raise samples.SampleError("media")
        with patch.object(samples, "_extract", side_effect=replaced_then_failed), self.assertRaises(samples.SampleError) as error:
            samples.run(self.cfg, plan["id"])
        self.assertEqual(error.exception.code, "invalid_state")
        self.assert_foreign_untouched(folder, expected)

    @unittest.skipIf(os.name == "nt", "Windows pinned directories prevent replacement; covered separately")
    def test_manifest_swap_just_before_commit_preserves_original_and_outside(self):
        plan, folder = self.planned_folder()
        original = (folder / "manifest.json").read_bytes()
        outside = self.root / "outside"
        expected = self.foreign_files(outside)
        moved = folder.with_name("preserved-run")
        replace = samples._SampleScope.replace
        def swap(scope, source, target):
            folder.rename(moved)
            self.directory_link(folder, outside)
            return replace(scope, source, target)
        with samples._SampleScope(folder) as scope, patch.object(samples._SampleScope, "replace", swap), self.assertRaises(samples.SampleError):
            samples._write(folder, dict(plan, message="new manifest"), scope=scope)
        self.assert_foreign_untouched(outside, expected)
        self.assertEqual((moved / "manifest.json").read_bytes(), original)

    @unittest.skipIf(os.name == "nt", "Windows pinned directories prevent replacement; covered separately")
    def test_cleanup_rechecks_scope_between_each_finite_file(self):
        _, folder = self.planned_folder()
        for name in ("input.ts", "sample.part.mp4", "sample.mp4"):
            (folder / name).write_bytes(b"owned partial")
        outside = self.root / "outside"
        expected = self.foreign_files(outside)
        moved = folder.with_name("preserved-run")
        unlink = samples._SampleScope.unlink
        def swap_after_first(scope, name, **kwargs):
            unlink(scope, name, **kwargs)
            if name == "input.ts":
                folder.rename(moved)
                self.directory_link(folder, outside)
        with samples._SampleScope(folder) as scope, patch.object(samples._SampleScope, "unlink", swap_after_first), self.assertRaises(samples.SampleError):
            samples._cleanup(folder, scope=scope)
        self.assert_foreign_untouched(outside, expected)
        self.assertFalse((moved / "input.ts").exists())
        self.assertEqual((moved / "sample.part.mp4").read_bytes(), b"owned partial")
        self.assertEqual((moved / "sample.mp4").read_bytes(), b"owned partial")

    @unittest.skipIf(os.name == "nt", "POSIX descriptor cwd; Windows pins prevent directory rename")
    def test_media_subprocess_cwd_stays_in_original_scope_after_path_swap(self):
        ctx = self.context()
        folder = ctx.folder
        moved = folder.with_name("preserved-run")
        outside = self.root / "outside"
        expected = self.foreign_files(outside)
        class Process:
            returncode = None
            def poll(self):
                return self.returncode
            def kill(self):
                self.returncode = -9
            def wait(self, timeout=None):
                return self.returncode
        def launched(*args, **kwargs):
            folder.rename(moved)
            self.directory_link(folder, outside)
            (Path(kwargs["cwd"]) / "child-owned.tmp").write_bytes(b"inside pinned directory")
            return Process()
        with patch.object(samples.subprocess, "Popen", side_effect=launched), self.assertRaises(samples.SampleError):
            samples._command(ctx, ["ffmpeg", "fixture"])
        self.assert_foreign_untouched(outside, expected)
        self.assertEqual((moved / "child-owned.tmp").read_bytes(), b"inside pinned directory")

    @unittest.skipUnless(os.name == "nt", "Windows directory-sharing regression")
    def test_windows_scope_prevents_folder_and_ancestor_rename(self):
        _, folder = self.planned_folder()
        with samples._SampleScope(folder):
            for path in (folder, folder.parent, Path(self.cfg["data_dir"])):
                with self.assertRaises(OSError):
                    path.rename(path.with_name(path.name + "-replacement"))
        self.assertTrue((folder / "manifest.json").exists())


class TransportTests(SampleTestCase):
    def test_cumulative_header_readline_never_consumes_over_64_kib(self):
        ctx = self.context()
        class TrackingStream(io.BytesIO):
            sizes = None
            def readline(self, size=-1):
                self.sizes.append(size)
                return super().readline(size)
        raw = TrackingStream(b"X: " + b"a" * 32760 + b"\r\nY: " + b"b" * 40000 + b"\r\nEXTRA")
        raw.sizes = []
        framed = samples._HeaderFile(raw, ctx)
        first = framed.readline(65537)
        framed.readline(65537)
        self.assertEqual(raw.tell(), samples.MAX_HEADER_BYTES)
        self.assertEqual(raw.sizes, [samples.MAX_HEADER_BYTES, samples.MAX_HEADER_BYTES - len(first)])
        with self.assertRaises(samples.SampleError) as error:
            framed.readline(65537)
        self.assertEqual(error.exception.code, "network")
        self.assertEqual(len(raw.sizes), 2)
        self.assertEqual(raw.tell(), samples.MAX_HEADER_BYTES)
        self.assertEqual(ctx.state["http_body_bytes"], 0)

    def test_chunk_framing_read_clamps_before_underlying_stream_read(self):
        ctx = self.context()
        class TrackingStream(io.BytesIO):
            sizes = None
            def read(self, size=-1):
                self.sizes.append(size)
                return super().read(size)
        raw = TrackingStream(b"\r\nMUST-NOT-READ")
        raw.sizes = []
        framed = samples._HeaderFile(raw, ctx)
        framed.body_read = False
        framed.lines_bytes = samples.MAX_HEADER_BYTES - 1
        with self.assertRaises(samples.SampleError) as error:
            framed.read(2)
        self.assertEqual(error.exception.code, "network")
        self.assertEqual(raw.sizes, [1])
        self.assertEqual(raw.tell(), 1)
        self.assertEqual(framed.lines_bytes, samples.MAX_HEADER_BYTES)
        with self.assertRaises(samples.SampleError):
            framed.read(2)
        self.assertEqual(raw.sizes, [1])
        self.assertEqual(ctx.state["http_body_bytes"], 0)

    def test_metadata_redirect_fragments_and_outbound_json_share_one_budget(self):
        ctx = self.context()
        redirect = Response(b"redirect body", 302, [("Content-Length", "13"), ("Location", "final.ts")])
        transport = Transport({BASE + "first.ts": redirect, BASE + "final.ts": b"fragment",
                               PLAYBACK: b"metadata"})
        with patch.object(samples, "_open_response", transport):
            client = samples._HTTP(ctx)
            self.assertEqual(client.fetch(BASE + "first.ts", 100)[0], b"fragment")
            client.fetch(PLAYBACK, 100, api=True, body=b"{}")
        self.assertEqual(ctx.state["downloaded_bytes"], 13 + 8 + 8)
        self.assertEqual(ctx.state["request_body_bytes"], 2)
        self.assertEqual(ctx.state["http_body_bytes"], 31)
        self.assertEqual(ctx.state["requests_count"], 3)

    def test_unknown_length_is_cut_at_exact_remaining_budget_without_extra_read(self):
        ctx = self.context(max_download_bytes=samples.MIB)
        ctx.charge(samples.MIB - 9)
        response = Response(b"0123456789more", headers=[])
        with patch.object(samples, "_open_response", Transport({VARIANT: response})), self.assertRaises(samples.SampleError) as error:
            samples._HTTP(ctx).fetch(VARIANT, 100)
        self.assertEqual(error.exception.code, "budget")
        self.assertEqual(response.total, 9)
        self.assertEqual(ctx.state["http_body_bytes"], samples.MIB)

    def test_announced_oversize_rejected_before_reading_body(self):
        ctx = self.context()
        response = Response(b"x" * 30)
        with patch.object(samples, "_open_response", Transport({VARIANT: response})), self.assertRaises(samples.SampleError):
            samples._HTTP(ctx).fetch(VARIANT, 20)
        self.assertEqual(response.total, 0)
        self.assertEqual(ctx.state["http_body_bytes"], 0)

    def test_truncation_counts_received_bytes_and_never_retries(self):
        ctx = self.context()
        response = Response(b"abc", headers=[("Content-Length", "9")])
        transport = Transport({VARIANT: response})
        with patch.object(samples, "_open_response", transport), self.assertRaises(samples.SampleError) as error:
            samples._HTTP(ctx).fetch(VARIANT, 100)
        self.assertEqual(error.exception.code, "network")
        self.assertEqual(ctx.state["http_body_bytes"], 3)
        self.assertEqual(len(transport.calls), 1)

    def test_partial_incomplete_read_is_charged_without_retry(self):
        ctx = self.context()
        response = Response(b"a" * 4096, fail_after=4096, headers=[("Content-Length", "9000")])
        transport = Transport({VARIANT: response})
        with patch.object(samples, "_open_response", transport), self.assertRaises(samples.SampleError):
            samples._HTTP(ctx).fetch(VARIANT, 10000)
        self.assertEqual(ctx.state["http_body_bytes"], 4099)
        self.assertEqual(ctx.state["requests_count"], 1)

    def test_rejected_errors_and_redirects_still_consume_budget_and_are_bounded(self):
        ctx = self.context()
        transport = Transport({VARIANT: lambda: Response(b"123", 503)})
        with patch.object(samples, "_open_response", transport), self.assertRaises(samples.SampleError):
            samples._HTTP(ctx).fetch(VARIANT, 100)
        self.assertEqual(ctx.state["http_body_bytes"], 3)
        self.assertEqual(len(transport.calls), 1)
        loop = Transport({VARIANT: lambda: Response(b"x", 302, [("Content-Length", "1"), ("Location", "low.m3u8")])})
        with patch.object(samples, "_open_response", loop), self.assertRaises(samples.SampleError):
            samples._HTTP(ctx).fetch(VARIANT, 100)
        self.assertEqual(len(loop.calls), samples.MAX_REDIRECTS + 1)
        self.assertEqual(ctx.state["http_body_bytes"], 6)

    def test_pause_after_body_read_prevents_next_request_and_counts_already_read_data(self):
        ctx = self.context()
        response = Response(b"1234567", read_callback=lambda: self.cfg.update(automation_paused=True))
        transport = Transport({VARIANT: response})
        with patch.object(samples, "_open_response", transport), self.assertRaises(Paused):
            samples._HTTP(ctx).fetch(VARIANT, 100)
        self.assertEqual(ctx.state["http_body_bytes"], 7)
        self.assertEqual(len(transport.calls), 1)

    def test_deadline_and_request_count_prevent_connection(self):
        ctx = self.context()
        ctx.deadline = time.monotonic() - 1
        with patch.object(samples, "_open_response") as remote, self.assertRaises(samples.SampleError) as error:
            samples._HTTP(ctx).fetch(VARIANT, 100)
        self.assertEqual(error.exception.code, "timeout")
        remote.assert_not_called()
        ctx.deadline = time.monotonic() + 5
        ctx.state["requests_count"] = samples.MAX_REQUESTS
        with patch.object(samples, "_open_response") as remote, self.assertRaises(samples.SampleError):
            samples._HTTP(ctx).fetch(VARIANT, 100)
        remote.assert_not_called()

    def test_stalled_http_headers_are_interrupted_by_total_deadline(self):
        ctx = self.context()
        ctx.deadline = time.monotonic() + 0.15
        aborted = threading.Event()
        class Connection:
            def __init__(self, *args):
                pass
            def request(self, *args, **kwargs):
                pass
            def getresponse(self):
                aborted.wait(2)
                raise OSError("fixture stalled header")
            def abort(self):
                aborted.set()
            def close(self):
                pass
        started = time.monotonic()
        with patch.object(samples, "_Connection", Connection), self.assertRaises(samples.SampleError) as error:
            with samples._open_response(VARIANT, "GET", None, ctx,
                                        {"fixture.cloudfront.net": (socket.AF_INET, ("1.1.1.1", 443))}):
                self.fail("Stalled response must not yield")
        self.assertEqual(error.exception.code, "timeout")
        self.assertTrue(aborted.is_set())
        self.assertLess(time.monotonic() - started, 1.0)

    def test_trusted_hosts_credentials_private_dns_and_cross_origin_redirects(self):
        invalid = ["http://fixture.cloudfront.net/a", "https://127.0.0.1/a", "https://example.org/a",
                   "https://fixture.cloudfront.net.evil.test/a", "https://user:pass@fixture.cloudfront.net/a",
                   "https://fixture.cloudfront.net:8443/a", "https://fixture.cloudfront.net./a",
                   "https://fixture.cloudfront.net/a#secret", "file:///etc/passwd"]
        for url in invalid:
            with self.subTest(url=url), self.assertRaises(samples.SampleError):
                samples._trusted_url(url)
        ctx = self.context()
        rows = [(socket.AF_INET, socket.SOCK_STREAM, 6, "", ("127.0.0.1", 443))]
        with patch.object(samples.socket, "getaddrinfo", return_value=rows), self.assertRaises(samples.SampleError):
            samples._resolve("fixture.cloudfront.net", ctx)
        response = Response(b"", 302, [("Content-Length", "0"), ("Location", "https://other.cloudfront.net/a")])
        transport = Transport({VARIANT: response})
        with patch.object(samples, "_open_response", transport), self.assertRaises(samples.SampleError):
            samples._HTTP(ctx).fetch(VARIANT, 100)
        self.assertEqual(len(transport.calls), 1)

    def test_https_connection_pins_ip_and_publishes_tls_socket_before_handshake(self):
        ctx = self.context()
        connected, wrapped, handshakes = [], [], []
        class Raw:
            def settimeout(self, value):
                self.timeout = value
            def connect(self, address):
                connected.append(address)
            def close(self):
                pass
        raw = Raw()
        class Secure(Raw):
            def do_handshake(self):
                handshakes.append(connection.watched_socket is self)
        secure = Secure()
        class TLS:
            def wrap_socket(self, sock, **kwargs):
                wrapped.append((sock, kwargs))
                return secure
        with patch.object(samples.ssl, "create_default_context", return_value=TLS()), patch.object(samples.socket, "socket", return_value=raw):
            connection = samples._Connection("fixture.cloudfront.net", (socket.AF_INET, ("1.1.1.1", 443)), ctx)
            connection.connect()
        self.assertEqual(connected, [("1.1.1.1", 443)])
        self.assertEqual(wrapped, [(raw, {"server_hostname": "fixture.cloudfront.net", "do_handshake_on_connect": False})])
        self.assertEqual(handshakes, [True])

    def test_dns_fallback_across_validated_addresses_and_multicast_rejection(self):
        ctx = self.context()
        for bad_ip in ("224.0.0.1", "ff02::1", "::ffff:127.0.0.1"):
            family = socket.AF_INET6 if ":" in bad_ip else socket.AF_INET
            rows = [(socket.AF_INET, socket.SOCK_STREAM, 6, "", ("1.1.1.1", 443)),
                    (family, socket.SOCK_STREAM, 6, "", (bad_ip, 443))]
            with self.subTest(bad_ip=bad_ip), patch.object(samples.socket, "getaddrinfo", return_value=rows), self.assertRaises(samples.SampleError):
                samples._resolve("fixture.cloudfront.net", ctx)
        rows = [(socket.AF_INET6, socket.SOCK_STREAM, 6, "", ("2606:4700::1", 443, 0, 0)),
                (socket.AF_INET, socket.SOCK_STREAM, 6, "", ("1.1.1.1", 443))]
        attempts, requests = [], []
        class FallbackConn:
            def __init__(self, host, address, conn_ctx):
                self.address = address
            def connect(self):
                attempts.append(self.address)
                if self.address[0] == socket.AF_INET6:
                    raise OSError("IPv6 unreachable")
            def request(self, method, target, body=None, headers=None):
                requests.append((self.address, target))
            def getresponse(self):
                return Response(b"ok", 200)
            def abort(self):
                pass
            def close(self):
                pass
        addresses = {}
        with patch.object(samples.socket, "getaddrinfo", return_value=rows) as dns, patch.object(samples, "_Connection", FallbackConn):
            with samples._open_response(VARIANT, "GET", None, ctx, addresses) as resp:
                self.assertEqual(resp.status, 200)
            with samples._open_response(VARIANT, "GET", None, ctx, addresses) as resp2:
                self.assertEqual(resp2.status, 200)
        self.assertEqual(dns.call_count, 1)
        self.assertEqual(attempts, [(socket.AF_INET6, ("2606:4700::1", 443, 0, 0)),
                                    (socket.AF_INET, ("1.1.1.1", 443)),
                                    (socket.AF_INET, ("1.1.1.1", 443))])
        self.assertEqual(len(requests), 2)
        self.assertTrue(all(addr == (socket.AF_INET, ("1.1.1.1", 443)) for addr, _ in requests))

    def test_ambiguous_content_length_compression_and_transfer_encoding_rejected(self):
        for headers in ([('Content-Length', '2'), ('Content-Length', '3')],
                        [('Content-Length', '4'), ('Transfer-Encoding', 'chunked')],
                        [('Content-Encoding', 'gzip')], [('Content-Length', '-1')]):
            ctx = self.context()
            response = Response(b"body", headers=headers)
            with self.subTest(headers=headers), patch.object(samples, "_open_response", Transport({VARIANT: response})), self.assertRaises(samples.SampleError):
                samples._HTTP(ctx).fetch(VARIANT, 100)
            self.assertEqual(response.total, 0)

    def test_real_http_parser_counts_chunked_body_not_framing_and_short_reads(self):
        ctx = self.context()
        class SmallStream(io.BytesIO):
            def read(self, size=-1):
                return super().read(min(2, size))
        class FakeSocket:
            def makefile(self, mode, buffering=None):
                self.buffering = buffering
                return SmallStream(b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n4\r\ndefg\r\n0\r\n\r\n")
        sock = FakeSocket()
        response = samples._Response(sock, ctx)
        response.begin()
        self.assertEqual(response.read(100), b"abcdefg")
        response.close()
        self.assertEqual(ctx.state["http_body_bytes"], 7)
        self.assertEqual(sock.buffering, 0)

    def test_raw_partial_bytes_survive_later_socket_error_in_real_parser(self):
        ctx = self.context()
        class FailingStream(io.BytesIO):
            def read(self, size=-1):
                if self.tell() >= len(self.getvalue()):
                    raise OSError("socket closed")
                return super().read(min(size, 2))
        class FakeSocket:
            def makefile(self, mode, buffering=None):
                return FailingStream(b"HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nabc")
        response = samples._Response(FakeSocket(), ctx)
        response.begin()
        with self.assertRaises(OSError):
            response.read(9)
        response.close()
        self.assertEqual(ctx.state["http_body_bytes"], 3)


class ManifestTests(SampleTestCase):
    def test_completed_playlist_selects_only_overlapping_segments(self):
        request = samples.validate_request(self.cfg, self.payload)
        selected, offset, total = samples._media_playlist(playlist(), VARIANT, request)
        self.assertEqual([s["url"].rsplit("/", 1)[-1] for s in selected], [f"s{i:03d}.ts" for i in range(2, 8)])
        self.assertEqual(offset, 1)
        self.assertEqual(total, 72)
        exact = dict(request, start_seconds=12)
        selected, _, _ = samples._media_playlist(playlist(), VARIANT, exact)
        self.assertEqual(len(selected), 5)  # No extra segment at exact end boundary.

    def test_live_encrypted_discontinuous_fmp4_and_malformed_manifests_fail_closed(self):
        request = samples.validate_request(self.cfg, self.payload)
        base = playlist()
        invalid = [playlist(ending=False),
                   playlist(ending=False).replace(b"#EXT-X-PLAYLIST-TYPE:VOD", b"#EXT-X-PLAYLIST-TYPE:EVENT"),
                   base.replace(b"#EXTINF:6.000000", b"#EXTINF:0.050000", 1),
                   base.replace(b"#EXTINF", b'#EXT-X-DATERANGE:ID="x",START-DATE="2026-12-03T17:48:48Z",URI="https://example.org/ad"\n#EXTINF', 1),
                   base.replace(b"#EXTINF", b'#EXT-X-KEY:METHOD=AES-128,URI="key"\n#EXTINF', 1),
                   base.replace(b"#EXTINF", b"#EXT-X-DISCONTINUITY\n#EXTINF", 1),
                   base.replace(b"#EXTINF", b'#EXT-X-MAP:URI="init.mp4"\n#EXTINF', 1),
                   base.replace(b"#EXTINF", b"#EXT-X-BYTERANGE:1@0\n#EXTINF", 1),
                   base.replace(b"#EXTINF", b"#EXT-X-GAP\n#EXTINF", 1),
                   base.replace(b"#EXTINF:6.000000", b"#EXTINF:nan", 1),
                   base.replace(b"#EXTINF:6.000000,", b"#EXTINF:6.000000", 1),
                   base.replace(b"#EXTINF", b"#EXT-X-PROGRAM-DATE-TIME:invalid\n#EXTINF", 1),
                   base.replace(b"s000.ts", b"https://127.0.0.1/private"),
                   base.replace(b"s000.ts", b"https://example.org/s000.ts"),
                   base.replace(b"s000.ts", b"file:///etc/passwd"),
                   base.replace(b"s000.ts", b"s000.mp4"), b"#EXTM3U\n#EXT-X-ENDLIST\n", base + b"#EXTINF:6,\ns099.ts\n"]
        for data in invalid:
            with self.subTest(data=data[:70]), self.assertRaises(Blocked):
                samples._media_playlist(data, VARIANT, request)

    def test_high_resolution_only_or_separate_audio_is_never_downloaded(self):
        routes = provider_routes()
        routes[MASTER] = MASTER_BODY.replace(b"RESOLUTION=640x360", b"RESOLUTION=1280x720")
        result, transport = self.execute(routes)
        self.assertEqual(result["error_code"], "quality")
        self.assertNotIn(VARIANT, [row[0] for row in transport.calls])
        self.assertEqual(result["segments_downloaded"], 0)
        external = MASTER_BODY.replace(b"RESOLUTION=640x360,", b'RESOLUTION=640x360,AUDIO="external",')
        external += b'#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="external",URI="audio.m3u8"\n'
        with self.assertRaises(samples.SampleError):
            samples._master(external, MASTER, 360)

    def test_provider_identity_live_public_and_media_url_are_verified(self):
        for changes in ({"status": "private"}, {"is_live": True}, {"is_live": None},
                        {"channel": {"slug": "other"}}, {"id": "wrong"}, {"duration": 10}):
            routes = provider_routes()
            rows = json.loads(routes[LISTING])
            rows["data"][0].update(changes)
            routes[LISTING] = json.dumps(rows).encode()
            with self.subTest(changes=changes):
                result, transport = self.execute(routes)
                self.assertEqual(result["error_code"], "source")
                self.assertNotIn(MASTER, [row[0] for row in transport.calls])
        routes = provider_routes()
        routes[PLAYBACK] = json.dumps({"video_session": {"creator_id": "123"},
                                      "playback_url": {"vod": "https://localhost/secret.m3u8"}}).encode()
        result, _ = self.execute(routes)
        self.assertEqual(result["error_code"], "unsafe_url")

    def test_kick_cross_host_master_variant_segments_and_finalized_event_tags(self):
        kick_master_url = "https://web.kick.com/api/v1/stream/test/master.m3u8?sig=1"
        cf_variant_url = "https://d26yk4zpyhjeeq.cloudfront.net/ivs/v1/low.m3u8"
        master_data = (
            b"#EXTM3U\n#EXT-X-VERSION:1\n"
            b'#EXT-X-SESSION-DATA:DATA-ID="com.kick.info",VALUE="sample"\n'
            b'#EXT-X-MEDIA:AUTOSELECT=YES,TYPE=VIDEO,GROUP-ID="360p30",DEFAULT=YES,NAME="360p"\n'
            b'#EXT-X-STREAM-INF:CODECS="avc1.4D401F,mp4a.40.2",VIDEO="360p30",RESOLUTION=640x360,FRAME-RATE=30.0,BANDWIDTH=630000\n'
            + cf_variant_url.encode() + b"\n"
        )
        variant = samples._master(master_data, kick_master_url, 360)
        self.assertEqual(variant["url"], cf_variant_url)
        spaced_codecs = master_data.replace(b'CODECS="avc1.4D401F,mp4a.40.2"', b'CODECS="avc1.4D401F, mp4a.40.2"')
        self.assertEqual(samples._master(spaced_codecs, kick_master_url, 360)["url"], cf_variant_url)
        bad_session = master_data.replace(b'VALUE="sample"', b'VALUE="sample",URI="https://example.org/x.json"')
        with self.assertRaises(samples.SampleError):
            samples._master(bad_session, kick_master_url, 360)
        event_playlist = (
            b"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-PLAYLIST-TYPE:EVENT\n"
            b"#EXT-X-TARGETDURATION:15\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-DISCONTINUITY-SEQUENCE:0\n"
            b"#EXT-X-TWITCH-ELAPSED-SECS:0.000\n#EXT-X-TWITCH-TOTAL-SECS:72.068\n"
            b'#EXT-X-DATERANGE:ID="DR1",START-DATE="2026-12-03T17:48:48.588Z",PLANNED-DURATION=30.0\n'
            + "".join(f"#EXTINF:6.000000,\nhttps://stream.kick.com/seg/s{i:03d}.ts\n" for i in range(12)).encode()
            + b"#EXTINF:0.068,\nhttps://stream.kick.com/seg/s012.ts\n#EXT-X-ENDLIST\n"
        )
        request = samples.validate_request(self.cfg, self.payload)
        selected, offset, total = samples._media_playlist(event_playlist, cf_variant_url, request)
        self.assertEqual(offset, 1)
        self.assertAlmostEqual(total, 72.068, places=3)
        self.assertTrue(all(seg["url"].startswith("https://stream.kick.com/seg/") for seg in selected))

    def test_leading_ssai_preroll_discontinuity_skipped_and_midstream_rejected(self):
        cf_variant_url = "https://d26yk4zpyhjeeq.cloudfront.net/v1/manifest/hash/vod/1/playlist.m3u8"
        preroll = (
            "#EXT-X-DISCONTINUITY\n"
            "#EXT-X-TWITCH-ELAPSED-SECS:0.000\n#EXT-X-TWITCH-TOTAL-SECS:72.000\n"
            + "".join(f"#EXTINF:2.0,\n../../../../segment/ad/3/{i}\n" for i in range(15))
            + "#EXT-X-DISCONTINUITY\n"
        ).encode()
        vod_body = "".join(f"#EXTINF:6.000000,\nhttps://stream.kick.com/seg/s{i:03d}.ts\n" for i in range(12)).encode()
        full = (
            b"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-PLAYLIST-TYPE:EVENT\n"
            b"#EXT-X-TARGETDURATION:15\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-DISCONTINUITY-SEQUENCE:0\n"
            + preroll + vod_body + b"#EXT-X-ENDLIST\n"
        )
        request = samples.validate_request(self.cfg, self.payload)
        selected, offset, total = samples._media_playlist(full, cf_variant_url, request)
        self.assertEqual([s["url"].rsplit("/", 1)[-1] for s in selected], [f"s{i:03d}.ts" for i in range(2, 8)])
        self.assertEqual(offset, 1)
        self.assertEqual(total, 72)
        invalid_cases = [
            full.replace(b"https://stream.kick.com/seg/s001.ts\n", b"https://stream.kick.com/seg/s001.ts\n#EXT-X-DISCONTINUITY\n"),
            full.replace(b"#EXT-X-ENDLIST\n", b""),
            full.replace(preroll, b"#EXT-X-DISCONTINUITY\n#EXT-X-DISCONTINUITY\n"),
            full.replace(b"../../../../segment/ad/3/0", b"https://evil.example/ad/0"),
            playlist().replace(b"s001.ts\n", b"s001.ts\n#EXT-X-DISCONTINUITY\n"),
        ]
        for bad in invalid_cases:
            with self.subTest(bad=bad[:80]), self.assertRaises(samples.SampleError):
                samples._media_playlist(bad, cf_variant_url, request)

    def test_disk_preflight_stops_before_any_http_and_keeps_production_unchanged(self):
        before = copy.deepcopy(self.cfg)
        with patch.object(samples, "check_space", side_effect=WaitingForSpace(100, 1)), patch.object(samples, "_open_response") as remote:
            result = samples.run(self.cfg, self.payload)
        remote.assert_not_called()
        self.assertEqual(result["error_code"], "storage")
        self.assertEqual(self.cfg, before)
        self.assertEqual({path.name for path in samples._folder(self.cfg, result["id"]).iterdir()}, {"manifest.json"})


@unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "Local FFmpeg required; no package download")
class LocalMediaTests(SampleTestCase):
    @classmethod
    def setUpClass(cls):
        cls.fixture_temp = tempfile.TemporaryDirectory()
        cls.fixture = Path(cls.fixture_temp.name)
        command = ["ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=12",
                   "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100", "-t", "72", "-threads", "1",
                   "-c:v", "libx264", "-preset", "ultrafast", "-crf", "30", "-g", "72", "-keyint_min", "72",
                   "-sc_threshold", "0", "-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "48k",
                   "-f", "hls", "-hls_time", "6", "-hls_playlist_type", "vod", "-hls_segment_filename",
                   str(cls.fixture / "s%03d.ts"), str(cls.fixture / "low.m3u8")]
        subprocess.run(command, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=30)

    @classmethod
    def tearDownClass(cls):
        cls.fixture_temp.cleanup()

    def routes(self):
        routes = provider_routes()
        routes[VARIANT] = (self.fixture / "low.m3u8").read_bytes()
        routes.update({BASE + path.name: path.read_bytes() for path in self.fixture.glob("*.ts")})
        return routes

    def test_real_selected_segments_produce_exact_sample_and_never_touch_production(self):
        db = DB(self.cfg["data_dir"])
        with db.conn() as connection:
            connection.execute("INSERT INTO jobs(id,source,kind,title,created,updated) VALUES(?,?,?,?,?,?)",
                               ("production", "recording.mp4", "local", "Production", 1, 1))
        before = copy.deepcopy(self.cfg)
        result, transport = self.execute(self.routes(), db=db)
        self.assertEqual(result["status"], "ready", result)
        self.assertEqual(result["segments_downloaded"], 6)
        downloaded = [url.rsplit("/", 1)[-1] for url, _, _ in transport.calls if url.endswith(".ts")]
        self.assertEqual(downloaded, [f"s{i:03d}.ts" for i in range(2, 8)])
        self.assertLess(abs(result["output"]["duration"] - 30), 0.25)
        self.assertEqual((result["output"]["width"], result["output"]["height"]), (640, 360))
        self.assertTrue(result["output"]["audio"])
        self.assertLess(result["output"]["size"], samples.MAX_OUTPUT_BYTES)
        self.assertEqual(result["downloaded_bytes"], transport.read_total)
        self.assertEqual(result["http_body_bytes"], transport.read_total + result["request_body_bytes"])
        self.assertLess(result["http_body_bytes"], result["request"]["max_download_bytes"])
        folder = samples._folder(self.cfg, result["id"])
        self.assertEqual({p.name for p in folder.iterdir()}, {"manifest.json", "sample.mp4"})
        self.assertEqual(samples.sample_file(self.cfg, result["id"]), folder / "sample.mp4")
        saved = (folder / "manifest.json").read_text()
        self.assertNotIn("DO-NOT-PERSIST", saved)
        self.assertNotIn("cloudfront", saved)
        self.assertEqual(self.cfg, before)
        with db.conn() as connection:
            self.assertEqual(connection.execute("SELECT id,state,attempts FROM jobs").fetchall()[0][:],
                             ("production", "queued", 0))
            self.assertEqual(connection.execute("SELECT count(*) FROM uploads").fetchone()[0], 0)
        media = folder / "sample.mp4"
        data = bytearray(media.read_bytes())
        data[-1] ^= 1
        media.write_bytes(data)
        with self.assertRaises(Blocked):
            samples.sample_file(self.cfg, result["id"])

    def test_budget_failure_cleans_only_own_partial_and_keeps_count(self):
        other = samples.create_plan(self.cfg, self.payload)
        other_folder = samples._folder(self.cfg, other["id"])
        (other_folder / "keep.txt").write_bytes(b"KEEP")
        self.payload["max_download_bytes"] = samples.MIB
        result, transport = self.execute(self.routes())
        self.assertEqual(result["status"], "failed")
        self.assertEqual(result["error_code"], "budget")
        self.assertEqual(result["segments_downloaded"], 0)
        self.assertLessEqual(result["http_body_bytes"], samples.MIB)
        self.assertEqual((other_folder / "keep.txt").read_bytes(), b"KEEP")
        self.assertEqual({p.name for p in samples._folder(self.cfg, result["id"]).iterdir()}, {"manifest.json"})

    def test_false_bitrate_estimate_cannot_bypass_actual_budget_and_partial_cleanup(self):
        routes = self.routes()
        routes[MASTER] = routes[MASTER].replace(b"BANDWIDTH=700000", b"BANDWIDTH=1")
        self.payload["max_download_bytes"] = samples.MIB
        result, transport = self.execute(routes)
        self.assertEqual(result["status"], "failed")
        self.assertEqual(result["error_code"], "budget")
        self.assertGreater(result["segments_downloaded"], 0)
        self.assertLessEqual(result["http_body_bytes"], samples.MIB)
        self.assertEqual(result["downloaded_bytes"], transport.read_total)
        self.assertEqual({p.name for p in samples._folder(self.cfg, result["id"]).iterdir()}, {"manifest.json"})

    def test_pause_after_first_segment_prevents_remaining_download_and_encoding(self):
        db = DB(self.cfg["data_dir"])
        def progress(value):
            if value["segments_downloaded"] == 1:
                runtime.save(self.cfg, db, {"paused": True})
        with patch.object(samples, "_command") as media:
            result, transport = self.execute(self.routes(), progress=progress, db=db)
        self.assertEqual(result["status"], "paused")
        self.assertEqual(result["segments_downloaded"], 1)
        self.assertEqual(len([row for row in transport.calls if row[0].endswith(".ts")]), 1)
        self.assertTrue(runtime.status(self.cfg, db)["paused"])
        media.assert_not_called()
        self.assertEqual({p.name for p in samples._folder(self.cfg, result["id"]).iterdir()}, {"manifest.json"})

    def test_resolution_mismatch_is_rejected_before_encoding_and_output_not_exposed(self):
        routes = self.routes()
        routes[MASTER] = MASTER_BODY.replace(b"640x360", b"320x180")
        result, _ = self.execute(routes)
        self.assertEqual(result["status"], "failed")
        self.assertEqual(result["error_code"], "quality")
        self.assertIsNone(result["output"])

    def test_kick_real_host_hierarchy_produces_exact_sample(self):
        kick_master = "https://web.kick.com/api/v1/stream/master.m3u8?token=DO-NOT-PERSIST"
        cf_variant = "https://d26yk4zpyhjeeq.cloudfront.net/ivs/v1/360p.m3u8"
        routes = {
            PLAYBACK: json.dumps({"video_session": {"creator_id": "123"},
                                  "playback_url": {"vod": kick_master}}).encode(),
            LISTING: json.dumps({"data": [{"id": VIDEO_ID, "status": "public", "is_live": False,
                                           "duration": 72, "channel": {"slug": "jantoo"}}]}).encode(),
            kick_master: (
                b"#EXTM3U\n#EXT-X-VERSION:1\n"
                b'#EXT-X-SESSION-DATA:DATA-ID="com.kick.info",VALUE="ok"\n'
                b'#EXT-X-STREAM-INF:BANDWIDTH=630000,RESOLUTION=640x360,CODECS="avc1.4D401F,mp4a.40.2"\n'
                + cf_variant.encode() + b"\n"
            ),
            cf_variant: (
                b"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-PLAYLIST-TYPE:EVENT\n"
                b"#EXT-X-TARGETDURATION:15\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-DISCONTINUITY-SEQUENCE:0\n"
                + "".join(
                    f"#EXTINF:6.000000,\nhttps://stream.kick.com/ivs/{path.name}\n"
                    for path in sorted(self.fixture.glob("*.ts"))
                ).encode()
                + b"#EXT-X-ENDLIST\n"
            ),
        }
        routes.update({f"https://stream.kick.com/ivs/{p.name}": p.read_bytes() for p in self.fixture.glob("*.ts")})
        result, transport = self.execute(routes)
        self.assertEqual(result["status"], "ready", result)
        self.assertEqual(result["segments_downloaded"], 6)
        self.assertTrue(all(u.startswith("https://stream.kick.com/ivs/") for u, _, _ in transport.calls if u.endswith(".ts")))
        saved = (samples._folder(self.cfg, result["id"]) / "manifest.json").read_text()
        self.assertNotIn("DO-NOT-PERSIST", saved)
        self.assertNotIn("web.kick.com", saved)
        self.assertNotIn("stream.kick.com", saved)
        self.assertNotIn("cloudfront", saved)


if __name__ == "__main__":
    unittest.main()
