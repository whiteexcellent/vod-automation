"""Queue, lock and OBS-agent transfer tests using real SQLite and local files."""

import hashlib
import json
import os
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import requests

from vod.agent import AgentClient, OBSMonitor, Spool, deliver_once
from vod.config import DEFAULTS
from vod.db import DB
from vod.errors import Blocked, Retry
from vod.locking import WorkerLock
from vod.transfers import Transfers, digest


class Response:
    def __init__(self, data, status=200, malformed=False):
        self.data, self.status_code, self.malformed = data, status, malformed
        self.headers = {}

    def json(self):
        if self.malformed:
            raise ValueError("unparseable response")
        return self.data


class LocalServerTransport:
    """Exercise the real transfer store while simulating lost HTTP responses."""
    def __init__(self, transfers, db, lose=None):
        self.transfers, self.db, self.lose = transfers, db, lose
        self.calls = []

    def request(self, method, url, **kwargs):
        self.calls.append((method, url, kwargs))
        path = url.split("/api", 1)[1]
        if method == "GET" and path == "/streams":
            return Response(self.db.streams())
        if method == "POST" and path == "/transfers":
            return Response(self.transfers.create(kwargs["json"]), 201)
        if method == "PUT" and path.startswith("/transfers/"):
            result = self.transfers.append(path.rsplit("/", 1)[1], int(kwargs["headers"]["Upload-Offset"]), kwargs["data"])
            if self.lose == "put":
                self.lose = None
                raise requests.ConnectionError("server saved bytes; response was lost")
            return Response(result)
        if method == "POST" and path.endswith("/complete"):
            result = self.transfers.complete(path.split("/")[-2])
            if self.lose == "complete":
                self.lose = None
                raise requests.ConnectionError("server saved job; response was lost")
            return Response(result)
        raise AssertionError("Unexpected local protocol call")


class ScriptedTransport:
    def __init__(self, responses):
        self.responses = list(responses)
        self.calls = []

    def request(self, method, url, **kwargs):
        self.calls.append((method, url, kwargs))
        if not self.responses:
            raise AssertionError("Unexpected extra request; possible retry loop")
        return self.responses.pop(0)


class IntakeBase(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.cfg = dict(DEFAULTS, data_dir=str(self.root / "server"), minimum_free_gb=0,
                        channel_slug="roleplay", recording_allow_unmatched=True,
                        server_url="http://127.0.0.1:8787", agent_token="x" * 32,
                        agent_chunk_bytes=7, max_transfer_bytes=1024 * 1024,
                        recordings_dir=str(self.root / "recordings"))
        Path(self.cfg["recordings_dir"]).mkdir()
        self.db = DB(self.cfg["data_dir"])
        self.transfers = Transfers(self.cfg, self.db)

    def recording(self, content=b"example video bytes for transfer", name="Türkçe kayıt.mkv"):
        path = Path(self.cfg["recordings_dir"]) / name
        path.write_bytes(content)
        os.utime(path, (time.time() - 10, time.time() - 10))
        return path

    def spec(self, data=b"example video bytes", **overrides):
        return {"name": "recording.mkv", "size": len(data),
                "sha256": hashlib.sha256(data).hexdigest(), "title": "RP", **overrides}

    def stream(self, start="2026-12-05T12:00:00Z", end="2026-12-05T14:00:00Z"):
        return self.db.event(start + str(end), {"broadcaster": {"user_id": 1, "channel_slug": "roleplay"},
                            "started_at": start, "ended_at": end, "title": "RP"})


class QueueAndLockTests(IntakeBase):
    def test_local_fallback_waits_for_running_remote_source_then_takes_over(self):
        sid = self.stream()
        jid = self.db.enqueue("https://example.invalid/vod", "vod", "RP", sid)
        self.db.claim()
        data = b"complete local recording"
        transfer = self.transfers.create(self.spec(data, stream_id=sid))
        self.transfers.append(transfer["id"], 0, data)
        with self.assertRaises(Retry):
            self.transfers.complete(transfer["id"])
        self.assertEqual(self.transfers.status(transfer["id"])["state"], "receiving")
        self.assertEqual(self.db.get(jid)["kind"], "vod")
        self.db.finish(jid, "blocked", "Remote source unavailable")
        completed = self.transfers.complete(transfer["id"])
        self.assertEqual(completed["job_id"], jid)
        self.assertEqual(self.db.get(jid)["kind"], "file")
        self.assertEqual(self.db.get(jid)["state"], "queued")

    def test_concurrent_claims_are_unique_and_durable(self):
        expected = {self.db.enqueue(f"source-{i}", "file", "RP") for i in range(30)}
        barrier = threading.Barrier(4)
        def take_jobs():
            barrier.wait()
            taken = []
            while (job := self.db.claim()) is not None:
                taken.append((job["id"], job["attempts"]))
            return taken
        with ThreadPoolExecutor(max_workers=4) as executor:
            results = list(executor.map(lambda _: take_jobs(), range(4)))
        flat = [item for group in results for item in group]
        self.assertEqual(len(flat), len(expected))
        self.assertEqual({jid for jid, _ in flat}, expected)
        self.assertTrue(all(attempts == 1 for _, attempts in flat))
        self.assertIsNone(DB(self.cfg["data_dir"]).claim())

    def test_same_file_deduplicates_but_different_stream_file_is_explicit(self):
        sid = self.stream()
        first = self.recording(b"first", "first.mkv")
        second = self.recording(b"second", "second.mkv")
        jid = self.db.enqueue_file(first, "RP", sid)
        self.assertEqual(self.db.enqueue_file(first, "RP", sid), jid)
        with self.assertRaises(Blocked):
            self.db.enqueue_file(second, "RP", sid)
        self.assertEqual(self.db.get(jid)["source"], str(first.resolve()))
        self.assertEqual(len(self.db.list()), 1)

    def test_recovery_and_retry_do_not_reclaim_finished_jobs(self):
        first = self.db.enqueue("one", "file", "RP")
        second = self.db.enqueue("two", "file", "RP")
        self.assertEqual(self.db.claim()["id"], first)
        with self.assertRaises(ValueError):
            self.db.retry(first)
        with WorkerLock(self.cfg["data_dir"]):
            self.db.recover()
        job = self.db.claim()
        self.assertEqual((job["id"], job["attempts"]), (first, 2))
        self.db.finish(first, "completed")
        self.assertEqual(self.db.claim()["id"], second)
        self.db.finish(second, "prepared", result={"shorts": ["short-01.mp4"]})
        self.db.retry(second, upload=True)
        self.assertEqual(self.db.claim()["mode"], "upload")
        self.db.finish(second, "completed")
        with self.assertRaises(ValueError):
            self.db.retry(first)
        self.assertIsNone(self.db.claim())

    def test_late_start_event_does_not_reopen_finished_stream(self):
        sid = self.stream()
        finished = self.db.stream(sid)["ended"]
        payload = {"broadcaster": {"user_id": 1, "channel_slug": "roleplay"},
                   "started_at": "2026-12-05T12:00:00Z", "ended_at": None, "title": ""}
        self.db.event("late-start", payload)
        self.assertEqual(self.db.stream(sid)["ended"], finished)
        self.assertEqual(self.db.stream(sid)["title"], "RP")
        self.assertEqual(self.db.match("roleplay", finished, 60)["id"], sid)
        self.stream("2026-12-05T13:00:00Z", "2026-12-05T14:00:20Z")
        self.assertIsNone(self.db.match("roleplay", finished, 60))

    def test_review_rejects_unknown_short_and_utf8_description_overflow(self):
        jid = self.db.enqueue("source", "file", "RP")
        self.db.finish(jid, "prepared", result={"shorts": ["short-01.mp4"]})
        with self.assertRaises(ValueError):
            self.db.review(jid, "RP", "", ["other.mp4"])
        with self.assertRaises(ValueError):
            self.db.review(jid, "RP", "ş" * 2451, [])
        review = self.db.review(jid, " RP ", "ş" * 2450, ["short-01.mp4"])
        self.assertEqual(review["title"], "RP")

    def test_lock_excludes_other_process_and_releases_after_exit(self):
        code = ("from vod.locking import WorkerLock; import sys; "
                "lock=WorkerLock(sys.argv[1]); lock.__enter__(); lock.__exit__()")
        with WorkerLock(self.cfg["data_dir"]):
            blocked = subprocess.run([sys.executable, "-c", code, self.cfg["data_dir"]],
                                     capture_output=True, timeout=10)
            self.assertNotEqual(blocked.returncode, 0)
        acquired = subprocess.run([sys.executable, "-c", code, self.cfg["data_dir"]],
                                  capture_output=True, timeout=10)
        self.assertEqual(acquired.returncode, 0, acquired.stderr.decode(errors="replace"))
        crash = ("from vod.locking import WorkerLock; import os,sys; "
                 "lock=WorkerLock(sys.argv[1]); lock.__enter__(); os._exit(0)")
        subprocess.run([sys.executable, "-c", crash, self.cfg["data_dir"]], check=True, timeout=10)
        with WorkerLock(self.cfg["data_dir"]):
            pass


class TransferTests(IntakeBase):
    def test_partial_bytes_are_reconciled_after_db_checkpoint_loss(self):
        data = b"abcdefghijklmnopqrstuvwxyz"
        info = self.transfers.create(self.spec(data))
        tid = info["id"]
        self.transfers.append(tid, 0, data[:10])
        with self.db.conn() as c:
            c.execute("UPDATE transfers SET offset=0 WHERE id=?", (tid,))
        restarted = Transfers(self.cfg, DB(self.cfg["data_dir"]))
        self.assertEqual(restarted.status(tid)["offset"], 10)
        with self.assertRaises(ValueError):
            restarted.append(tid, 0, data[10:])
        restarted.append(tid, 10, data[10:])
        done = restarted.complete(tid)
        self.assertEqual(restarted.complete(tid), done)
        self.assertEqual(len(self.db.list()), 1)
        self.assertEqual(Path(self.db.get(done["job_id"])["source"]).read_bytes(), data)

    def test_crash_between_final_rename_and_job_commit_is_recoverable(self):
        data = b"rename recovery"
        tid = self.transfers.create(self.spec(data))["id"]
        self.transfers.append(tid, 0, data)
        part, final = self.transfers._paths(self.transfers._row(tid))
        part.replace(final)
        self.assertEqual(self.transfers.status(tid)["offset"], len(data))
        existing = self.db.enqueue_file(final, "RP", fingerprint="sha256:" + digest(final))
        done = self.transfers.complete(tid)
        self.assertEqual(done["job_id"], existing)
        self.assertEqual(len(self.db.list()), 1)

    def test_corrupt_file_is_not_queued_and_explicit_reset_can_recover(self):
        good = b"good recording"
        tid = self.transfers.create(self.spec(good))["id"]
        self.transfers.append(tid, 0, b"x" * len(good))
        with self.assertRaisesRegex(Blocked, "SHA256"):
            self.transfers.complete(tid)
        self.assertEqual(self.transfers.status(tid)["state"], "corrupt")
        self.assertEqual(self.db.list(), [])
        self.assertEqual(self.transfers.create(self.spec(good))["state"], "corrupt")
        reset = self.transfers.reset(tid)
        self.assertEqual((reset["state"], reset["offset"]), ("receiving", 0))
        self.transfers.append(tid, 0, good)
        done = self.transfers.complete(tid)
        with self.assertRaises(Blocked):
            self.transfers.reset(tid)
        self.assertEqual(Path(self.db.get(done["job_id"])["source"]).read_bytes(), good)

    def test_reset_never_touches_renamed_final_or_outside_file(self):
        data = b"complete bytes"
        tid = self.transfers.create(self.spec(data))["id"]
        self.transfers.append(tid, 0, data)
        part, final = self.transfers._paths(self.transfers._row(tid))
        part.replace(final)
        with self.assertRaises(Blocked):
            self.transfers.reset(tid)
        self.assertEqual(final.read_bytes(), data)
        second = self.transfers.create(self.spec(b"different"))["id"]
        outside = self.root / "outside.txt"
        outside.write_bytes(b"do not change")
        part, _ = self.transfers._paths(self.transfers._row(second))
        try:
            part.symlink_to(outside)
        except (OSError, NotImplementedError):
            self.skipTest("Symlink creation unavailable")
        with self.assertRaises(Blocked):
            self.transfers.reset(second)
        with self.assertRaises(Blocked):
            self.transfers.append(second, 0, b"data")
        self.assertEqual(outside.read_bytes(), b"do not change")

    def test_invalid_names_sizes_and_unknown_stream_are_rejected(self):
        for name in ("../video.mkv", "folder/video.mp4", "folder\\video.mkv", "C:video.mkv", "video.txt", "x\x00.mkv"):
            with self.subTest(name=name), self.assertRaises(ValueError):
                self.transfers.create(self.spec(name=name))
        for size in (0, -1, True, 1.5, 1024 * 1024 + 1):
            with self.subTest(size=size), self.assertRaises(ValueError):
                self.transfers.create(self.spec(size=size))
        for sha in (None, 3, "bad", "A" * 64):
            with self.subTest(sha=sha), self.assertRaises(ValueError):
                self.transfers.create(self.spec(sha256=sha))
        with self.assertRaises(ValueError):
            self.transfers.create(self.spec(stream_id="missing"))
        with self.assertRaises(KeyError):
            self.transfers.status("../escape")
        self.assertEqual(self.db.list(), [])

    def test_reservations_limit_pending_transfers_and_disk_headroom(self):
        self.cfg["max_pending_transfers"] = 1
        first = self.transfers.create(self.spec(b"one"))
        self.assertEqual(self.transfers.create(self.spec(b"one"))["id"], first["id"])
        with self.assertRaises(Blocked):
            self.transfers.create(self.spec(b"two"))
        self.cfg["max_pending_transfers"] = 2
        with patch("vod.transfers.shutil.disk_usage", return_value=SimpleNamespace(free=4)):
            with self.assertRaises(Blocked):
                self.transfers.create(self.spec(b"two"))

    def test_two_distinct_recordings_for_one_stream_do_not_report_false_success(self):
        sid = self.stream()
        first = self.transfers.create(self.spec(b"first recording", stream_id=sid))["id"]
        second = self.transfers.create(self.spec(b"second recording", stream_id=sid))["id"]
        self.transfers.append(first, 0, b"first recording")
        self.transfers.append(second, 0, b"second recording")
        original = self.transfers.complete(first)
        with self.assertRaises(Blocked):
            self.transfers.complete(second)
        self.assertEqual(len(self.db.list()), 1)
        self.assertEqual(Path(self.db.get(original["job_id"])["source"]).read_bytes(), b"first recording")
        self.assertNotEqual(self.transfers.status(second)["state"], "complete")


class AgentTests(IntakeBase):
    def spool_recording(self, content=b"example long bytes for remote recording"):
        path = self.recording(content)
        spool = Spool(self.root / "agent")
        rid = spool.enqueue(path)
        return path, spool, rid

    def test_agent_resumes_after_lost_chunk_acknowledgement_without_duplicate_job(self):
        path, spool, rid = self.spool_recording()
        http = LocalServerTransport(self.transfers, self.db, lose="put")
        client = AgentClient(self.cfg, http=http)
        with self.assertRaises(Retry):
            client.send(spool.list()[0], spool)
        rid_row = spool.list()[0]
        self.assertEqual(self.transfers.status(rid_row["transfer_id"])["offset"], 7)
        job_id = client.send(rid_row, spool)
        self.assertEqual(spool.list()[0]["state"], "sent")
        self.assertEqual(Path(self.db.get(job_id)["source"]).read_bytes(), path.read_bytes())
        puts = [c for c in http.calls if c[0] == "PUT"]
        self.assertEqual(puts[1][2]["headers"]["Upload-Offset"], "7")
        self.assertEqual(len(self.db.list()), 1)
        self.assertTrue(all(not kwargs["allow_redirects"] for _, _, kwargs in http.calls))

    def test_lost_complete_response_is_reconciled_without_reupload(self):
        _, spool, _ = self.spool_recording()
        http = LocalServerTransport(self.transfers, self.db, lose="complete")
        client = AgentClient(self.cfg, http=http)
        with self.assertRaises(Retry):
            client.send(spool.list()[0], spool)
        self.assertEqual(len(self.db.list()), 1)
        before_puts = len([c for c in http.calls if c[0] == "PUT"])
        job_id = client.send(spool.list()[0], spool)
        self.assertEqual(job_id, self.db.list()[0]["id"])
        self.assertEqual(len([c for c in http.calls if c[0] == "PUT"]), before_puts)
        self.assertEqual(spool.list()[0]["state"], "sent")

    def test_changed_source_stops_before_transmitting(self):
        path, spool, _ = self.spool_recording()
        path.write_bytes(b"recording still being written")
        http = LocalServerTransport(self.transfers, self.db)
        with self.assertRaises(Blocked):
            AgentClient(self.cfg, http=http).send(spool.list()[0], spool)
        self.assertEqual(http.calls, [])

    def test_nonadvancing_acknowledgement_exits_with_retry(self):
        path, spool, _ = self.spool_recording()
        spool.update(spool.list()[0]["id"], stream_id="explicit-stream")
        info = {"id": "a" * 64, "size": path.stat().st_size, "offset": 0,
                "state": "receiving", "job_id": None}
        http = ScriptedTransport([Response(info), Response(info)])
        with self.assertRaisesRegex(Retry, "ilerlemedi"):
            AgentClient(self.cfg, http=http).send(spool.list()[0], spool)
        self.assertEqual(len(http.calls), 2)
        self.assertNotEqual(spool.list()[0]["state"], "sent")

    def test_bad_schema_or_id_does_not_build_unsafe_transfer_route(self):
        path, spool, rid = self.spool_recording()
        spool.update(rid, stream_id="explicit-stream")
        for info in ({"id": "../escape", "size": path.stat().st_size, "offset": 0, "state": "receiving"},
                     {"id": "a" * 64, "size": 1, "offset": 0, "state": "receiving"},
                     {"id": "a" * 64, "size": path.stat().st_size, "offset": -1, "state": "receiving"}):
            with self.subTest(info=info):
                http = ScriptedTransport([Response(info)])
                with self.assertRaises(Blocked):
                    AgentClient(self.cfg, http=http).send(spool.list()[0], spool)
                self.assertEqual(len(http.calls), 1)

    def test_malformed_json_becomes_durable_retry_not_agent_crash(self):
        _, spool, _ = self.spool_recording()
        http = ScriptedTransport([Response(None, malformed=True)])
        self.assertTrue(deliver_once(self.cfg, spool, AgentClient(self.cfg, http=http)))
        row = spool.list()[0]
        self.assertEqual(row["state"], "retry")
        self.assertEqual(row["attempts"], 1)
        self.assertGreater(row["next_at"], time.time())

    def test_spool_retry_preserves_progress_and_rejects_changed_or_sent_source(self):
        path, spool, rid = self.spool_recording()
        spool.update(rid, state="blocked", transfer_id="a" * 64, attempts=6, error="temporary")
        spool.retry(rid)
        row = spool.list()[0]
        self.assertEqual((row["state"], row["attempts"], row["transfer_id"]), ("queued", 0, "a" * 64))
        spool.update(rid, state="sent")
        with self.assertRaises(ValueError):
            spool.retry(rid)
        spool.update(rid, state="blocked")
        path.write_bytes(b"changed")
        with self.assertRaises(Blocked):
            spool.retry(rid)

    def test_agent_rejects_unsafe_base_urls_and_empty_chunks(self):
        for base in ("http://remote.example", "https://user:pass@example.com", "https://example.com/?secret=x", "https:"):
            with self.subTest(base=base), self.assertRaises(Blocked):
                AgentClient(dict(self.cfg, server_url=base))
        with self.assertRaises(Blocked):
            AgentClient(dict(self.cfg, agent_chunk_bytes=0))

    def test_obs_requires_idle_and_two_stable_samples(self):
        path, spool, _ = self.spool_recording()
        with spool.conn() as c:
            c.execute("DELETE FROM recordings")
        monitor = OBSMonitor(dict(self.cfg, obs_enabled=True, recording_settle_seconds=2), spool)
        active = [True]
        monitor.req = SimpleNamespace(get_record_status=lambda: SimpleNamespace(output_active=active[0]))
        monitor.scan()
        self.assertEqual(spool.list(), [])
        active[0] = False
        with patch("vod.agent.time.monotonic", side_effect=[100, 101, 103]):
            monitor.scan()
            monitor.scan()
            self.assertEqual(spool.list(), [])
            monitor.scan()
        self.assertEqual(len(spool.list()), 1)
        self.assertEqual(spool.list()[0]["path"], str(path.resolve()))

    def test_obs_callback_rejects_path_outside_configured_root(self):
        spool = Spool(self.root / "agent")
        monitor = OBSMonitor(self.cfg, spool)
        outside = self.root / "outside.mkv"
        outside.write_bytes(b"not a configured recording")
        monitor.on_record_state_changed(SimpleNamespace(output_state="OBS_WEBSOCKET_OUTPUT_STOPPED", output_path=str(outside)))
        self.assertEqual(spool.list(), [])


if __name__ == "__main__":
    unittest.main()
