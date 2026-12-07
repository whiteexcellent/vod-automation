"""Loopback-only API and worker integration tests; no platform accounts used."""

import hashlib
import http.client
import json
import shutil
import tempfile
import threading
import time
import unittest
from pathlib import Path
from unittest.mock import patch

from PIL import Image

from vod import app, publishing, worker
from vod.config import DEFAULTS
from vod.db import DB
from vod.errors import Blocked, Retry
from vod.media import run


def settings(root):
    cfg = dict(DEFAULTS)
    cfg.update(data_dir=str(Path(root) / "data"), port=0, bind="127.0.0.1",
               admin_token="admin-" + "a" * 32, agent_token="agent-" + "b" * 32,
               youtube_client_secrets=str(Path(root) / "missing-client.json"),
               youtube_token=str(Path(root) / "missing-token.json"), minimum_free_gb=0)
    return cfg


class APILoopbackTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-api-")
        self.cfg = settings(self.temp.name)
        self.cfg["youtube_made_for_kids"] = False
        self.db = DB(self.cfg["data_dir"])
        self.server = app.create_server(self.cfg, self.db)
        self.thread = threading.Thread(target=self.server.serve_forever, kwargs={"poll_interval": 0.02}, daemon=True)
        self.thread.start()

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=3)
        self.temp.cleanup()

    def request(self, method, path, payload=None, token="admin", headers=None, raw=None):
        request_headers = dict(headers or {})
        if token:
            request_headers["Authorization"] = "Bearer " + self.cfg[token + "_token"]
        body = raw
        if payload is not None:
            body = json.dumps(payload).encode()
            request_headers["Content-Type"] = "application/json"
        client = http.client.HTTPConnection("127.0.0.1", self.server.server_port, timeout=3)
        try:
            client.request(method, path, body=body, headers=request_headers)
            response = client.getresponse()
            return response.status, dict(response.getheaders()), response.read()
        finally:
            client.close()

    def job(self, with_short=False):
        jid = self.db.enqueue("https://secret.invalid/file?token=do-not-display", "vod", "FiveM Deneme")
        folder = Path(self.cfg["data_dir"]) / "jobs" / jid
        folder.mkdir(parents=True, exist_ok=True)
        (folder / "vod-01.mp4").write_bytes(b"0123456789abcdefghij")
        (folder / "thumbnail.jpg").write_bytes(b"jpeg-placeholder")
        shorts = ["short-01.mp4"] if with_short else []
        if with_short:
            (folder / shorts[0]).write_bytes(b"short-video-placeholder")
        result = {"media": ["vod-01.mp4"], "shorts": shorts, "thumbnail": "thumbnail.jpg",
                  "description": "Test açıklaması", "videos": [], "warnings": []}
        self.db.finish(jid, "prepared", result=result)
        return jid, folder, result

    def test_admin_agent_and_anonymous_permissions_are_separate(self):
        for token in (None, "agent"):
            self.assertEqual(self.request("GET", "/api/status", token=token)[0], 401)
            self.assertEqual(self.request("GET", "/api/jobs", token=token)[0], 401)
            self.assertEqual(self.request("POST", "/api/session", {}, token=token)[0], 401)
        self.assertEqual(self.request("GET", "/api/streams", token="agent")[0], 200)
        self.assertEqual(self.request("GET", "/api/status")[0], 200)
        self.assertEqual(self.request("GET", "/health", token=None)[0], 200)
        status = json.loads(self.request("GET", "/api/status")[2])
        self.assertNotIn(self.cfg["admin_token"], json.dumps(status))
        self.assertNotIn(self.cfg["agent_token"], json.dumps(status))

    def test_public_kick_vod_intake_needs_neither_obs_nor_kick_api_credentials(self):
        self.cfg["channel_slug"] = "jantoo"
        value = {"url": "https://kick.com/jantoo/videos/01a1bc5a-50f0-7c46-bf5a-c23a3b1cacc1"}
        code, _, raw = self.request("POST", "/api/kick-vod", value)
        self.assertEqual(code, 202)
        first = json.loads(raw)
        self.assertTrue(first["created"])
        self.assertEqual(self.db.get(first["id"])["kind"], "kick_vod")
        self.assertEqual(self.db.get(first["id"])["state"], "queued")
        second = json.loads(self.request("POST", "/api/kick-vod", value)[2])
        self.assertEqual((second["id"], second["created"]), (first["id"], False))
        self.assertEqual(len(self.db.list()), 1)

    def test_public_vod_intake_rejects_other_channels_and_nonadmin(self):
        self.cfg["channel_slug"] = "jantoo"
        value = {"url": "https://kick.com/someone-else/videos/01a1bc5a-50f0-7c46-bf5a-c23a3b1cacc1"}
        self.assertEqual(self.request("POST", "/api/kick-vod", value)[0], 400)
        value["url"] = value["url"].replace("someone-else", "jantoo")
        self.assertEqual(self.request("POST", "/api/kick-vod", value, token="agent")[0], 401)
        self.assertEqual(self.request("POST", "/api/kick-vod", value, token=None)[0], 401)
        self.assertEqual(len(self.db.list()), 0)

    def test_disabled_optional_obs_is_not_reported_as_missing_setup(self):
        self.cfg["obs_enabled"] = False
        status = json.loads(self.request("GET", "/api/status")[2])
        self.assertFalse(any("OBS" in text for text in status["warnings"]))

    def test_cookie_preview_ranges_head_and_tampering(self):
        jid, _, _ = self.job()
        path = f"/media/{jid}/vod-01.mp4"
        self.assertEqual(self.request("GET", path, token=None)[0], 401)
        self.assertEqual(self.request("GET", path, token="agent")[0], 401)
        code, headers, _ = self.request("POST", "/api/session", {})
        self.assertEqual(code, 200)
        cookie = headers["Set-Cookie"].split(";", 1)[0]
        self.assertIn("HttpOnly", headers["Set-Cookie"])
        self.assertIn("SameSite=Strict", headers["Set-Cookie"])
        code, response_headers, body = self.request("GET", path, token=None,
            headers={"Cookie": cookie, "Range": "bytes=3-7"})
        self.assertEqual((code, body), (206, b"34567"))
        self.assertEqual(response_headers["Content-Range"], "bytes 3-7/20")
        code, response_headers, body = self.request("HEAD", path, token=None,
            headers={"Cookie": cookie, "Range": "bytes=-4"})
        self.assertEqual((code, body, response_headers["Content-Length"]), (206, b"", "4"))
        self.assertEqual(self.request("GET", "/api/jobs", token=None, headers={"Cookie": cookie})[0], 401)
        corrupted = cookie[:-1] + ("a" if cookie[-1] != "a" else "b")
        self.assertEqual(self.request("GET", path, token=None, headers={"Cookie": corrupted})[0], 401)
        code, headers, _ = self.request("GET", path, headers={"Range": "bytes=50-80"})
        self.assertEqual(code, 416)
        self.assertEqual(headers["Content-Range"], "bytes */20")

    def test_traversal_unlisted_files_and_symlinks_are_not_previewed(self):
        jid, folder, result = self.job()
        secret = folder.parent / "private.txt"
        secret.write_text("sensitive")
        (folder / "token.json").write_text("also-sensitive")
        result["media"] += ["../private.txt"]
        self.db.finish(jid, "prepared", result=result)
        for name in ("%2e%2e%2fprivate.txt", "..%5cprivate.txt", "token.json", "../../private.txt"):
            self.assertEqual(self.request("GET", f"/media/{jid}/{name}")[0], 404)
        try:
            (folder / "leak.mp4").symlink_to(secret)
        except (OSError, NotImplementedError):
            return
        result["media"].append("leak.mp4")
        self.db.finish(jid, "prepared", result=result)
        self.assertEqual(self.request("GET", f"/media/{jid}/leak.mp4")[0], 404)

    def test_job_public_view_never_contains_source_url(self):
        jid, _, _ = self.job()
        code, _, body = self.request("GET", f"/api/jobs/{jid}")
        self.assertEqual(code, 200)
        self.assertNotIn(b"do-not-display", body)
        job = json.loads(body)["job"]
        self.assertNotIn("source", job)
        self.assertNotIn("fingerprint", job)

    def test_cross_origin_mutation_is_rejected(self):
        self.assertEqual(self.request("POST", "/api/session", {},
                                     headers={"Origin": "https://unrelated.invalid"})[0], 403)

    def test_dry_run_blocks_upload_enqueue_without_changing_job(self):
        jid, _, _ = self.job()
        self.assertEqual(self.request("POST", f"/api/jobs/{jid}/enqueue-upload", {})[0], 400)
        self.assertEqual(self.db.get(jid)["state"], "prepared")

    def test_review_rejects_unknown_short_and_malformed_types(self):
        jid, _, _ = self.job(with_short=True)
        valid = {"title": "Düzenlenen başlık", "description": "Açıklama", "approved_shorts": ["short-01.mp4"]}
        self.assertEqual(self.request("POST", f"/api/jobs/{jid}/review", valid)[0], 200)
        for change in ({"title": 123}, {"description": []}, {"approved_shorts": "short-01.mp4"},
                       {"approved_shorts": [123]}, {"approved_shorts": ["../../secret"]}):
            with self.subTest(change=change):
                self.assertEqual(self.request("POST", f"/api/jobs/{jid}/review", dict(valid, **change))[0], 400)

    def test_uploaded_job_can_approve_shorts_but_not_rewrite_sent_metadata(self):
        jid, _, result = self.job(with_short=True)
        self.db.finish(jid, "uploaded", result=result)
        title = self.db.get(jid)["title"]
        valid = {"title": title, "description": result["description"], "approved_shorts": ["short-01.mp4"]}
        self.assertEqual(self.request("POST", f"/api/jobs/{jid}/review", valid)[0], 200)
        self.assertEqual(self.db.get(jid)["review"]["approved_shorts"], ["short-01.mp4"])
        self.assertEqual(self.request("POST", f"/api/jobs/{jid}/review", dict(valid, title="Yeni başlık"))[0], 400)
        self.cfg["dry_run"] = False
        self.assertEqual(self.request("POST", f"/api/jobs/{jid}/enqueue-upload", {})[0], 202)
        queued = self.db.get(jid)
        self.assertEqual((queued["state"], queued["mode"]), ("queued", "upload"))

    def test_agent_can_resume_transfer_but_cannot_get_panel_privileges(self):
        self.cfg["recording_allow_unmatched"] = True
        content = b"recording-binary-content"
        spec = {"size": len(content), "sha256": hashlib.sha256(content).hexdigest(),
                "name": "recording.mkv", "title": "FiveM"}
        code, _, body = self.request("POST", "/api/transfers", spec, token="agent")
        self.assertEqual(code, 201)
        transfer = json.loads(body)["id"]
        path = f"/api/transfers/{transfer}"
        self.assertEqual(self.request("PUT", path, token="agent", headers={"Upload-Offset": "0"}, raw=content[:7])[0], 200)
        # A lost response must not append the same seven bytes twice.
        self.assertEqual(self.request("PUT", path, token="agent", headers={"Upload-Offset": "0"}, raw=content[:7])[0], 409)
        current = json.loads(self.request("GET", path, token="agent")[2])
        self.assertEqual(current["offset"], 7)
        self.assertEqual(self.request("PUT", path, token="agent", headers={"Upload-Offset": "7"}, raw=content[7:])[0], 200)
        code, _, body = self.request("POST", path + "/complete", {}, token="agent")
        self.assertEqual(code, 200)
        jid = json.loads(body)["job_id"]
        self.assertTrue(self.db.get(jid))
        self.assertEqual(self.request("POST", f"/api/jobs/{jid}/review", {}, token="agent")[0], 401)


class WorkerTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-worker-")
        self.cfg = settings(self.temp.name)
        self.cfg["youtube_made_for_kids"] = False
        self.db = DB(self.cfg["data_dir"])

    def tearDown(self):
        self.temp.cleanup()

    def prepared_job(self):
        jid = self.db.enqueue("source", "file", "FiveM Test")
        folder = Path(self.cfg["data_dir"]) / "jobs" / jid
        folder.mkdir(parents=True)
        Image.new("RGB", (32, 18), "navy").save(folder / "thumbnail.jpg")
        for name in ("vod-01.mp4", "short-01.mp4", "short-02.mp4"):
            (folder / name).write_bytes(name.encode())
        def output_record(path):
            return {"file": path.name, "size": path.stat().st_size,
                    "sha256": hashlib.sha256(path.read_bytes()).hexdigest()}
        (folder / "prepared.json").write_text(json.dumps({"parts": [output_record(folder / "vod-01.mp4")]}), encoding="utf-8")
        from vod.ai import _ass_script
        script = _ass_script([], {"start": 0, "end": 1}, 180, 320)
        for name in ("short-01", "short-02"):
            subtitle = folder / (name + ".ass")
            subtitle.write_text(script, encoding="utf-8-sig")
            manifest = dict(output_record(folder / (name + ".mp4")), subtitle=output_record(subtitle),
                            signature={"version": 3, "source": {"path": "source", "size": 1, "mtime_ns": 1,
                                "sha256": hashlib.sha256(b"s").hexdigest()},
                                "start": 0, "end": 1, "width": 180, "height": 320, "audio_stream_index": 0,
                                "subtitle_sha256": hashlib.sha256(script.encode()).hexdigest()})
            (folder / (name + ".json")).write_text(json.dumps(manifest), encoding="utf-8")
        result = {"media": ["vod-01.mp4"], "shorts": ["short-01.mp4", "short-02.mp4"],
                  "thumbnail": "thumbnail.jpg", "description": "Test açıklaması", "videos": [], "warnings": []}
        result["publication"] = dict(publishing.resolve(self.cfg, self.db, self.db.get(jid), "FiveM Test"),
                                     description=result["description"], cover=publishing.cover_record(folder, "thumbnail.jpg"))
        self.db.finish(jid, "prepared", result=result)
        return jid, folder, result

    def test_short_review_gate_excludes_unapproved_files(self):
        jid, folder, result = self.prepared_job()
        self.cfg.update(dry_run=False, upload_shorts=True, privacy="public", shorts_privacy="unlisted")
        self.db.review(jid, "FiveM Test", "Test açıklaması", ["short-02.mp4"])
        uploaded = []
        class YouTube:
            def __init__(self, cfg, db): pass
            def upload(self, uid, path, title, description, privacy):
                uploaded.append((path.name, privacy))
                return "video-" + path.stem
            def thumbnail(self, video_id, path): pass
            def close(self): pass
        with patch.object(worker, "YouTube", YouTube):
            state, output = worker.publish(self.db.get(jid), self.cfg, self.db, folder, result)
        self.assertEqual(state, "uploaded")
        self.assertEqual(uploaded, [("vod-01.mp4", "private"), ("short-02.mp4", "private")])
        self.assertEqual(len(output["videos"]), 2)

    def test_retry_after_is_persisted_and_job_is_not_immediately_reclaimed(self):
        jid = self.db.enqueue("source", "file", "FiveM Test")
        err = Retry("temporarily unavailable", retry_after=600)
        started = time.time()
        with patch.object(worker, "process", side_effect=err):
            self.assertTrue(worker.once(self.cfg, self.db))
        job = self.db.get(jid)
        self.assertEqual(job["state"], "retry")
        self.assertGreaterEqual(job["next_at"], started + 600)
        self.assertFalse(worker.once(self.cfg, self.db))

    def test_dry_run_prevents_the_upload_client_from_opening(self):
        jid, folder, result = self.prepared_job()
        with patch.object(worker, "YouTube", side_effect=AssertionError("must not connect")):
            with self.assertRaises(Blocked):
                worker.publish(self.db.get(jid), self.cfg, self.db, folder, result)

    def test_processing_poll_cannot_overwrite_a_concurrently_requeued_job(self):
        jid, _, result = self.prepared_job()
        result["videos"] = [{"id": "vod-id", "file": "vod-01.mp4"}]
        result["videos"][0].update(expected_privacy="private", thumbnail={
            "required": True, "state": "applied", "sha256": result["publication"]["cover"]["sha256"]})
        self.db.finish(jid, "uploaded", result=result)
        self.cfg["dry_run"] = False
        db = self.db
        class YouTube:
            def __init__(self, cfg, db): pass
            def processing(self, video_id):
                # Simulate the user's approval/requeue arriving while the poll
                # network request is in flight.
                db.retry(jid, upload=True)
                return {"state": "processed", "privacy": "private"}
            def close(self): pass
        with patch.object(worker, "YouTube", YouTube):
            worker.monitor_processing(self.cfg, self.db)
        self.assertEqual(self.db.get(jid)["state"], "queued")

    def test_processing_poll_includes_old_jobs_beyond_dashboard_history_limit(self):
        jid, _, result = self.prepared_job()
        result["videos"] = [{"id": "old-video", "file": "vod-01.mp4"}]
        result["videos"][0].update(expected_privacy="private", thumbnail={
            "required": True, "state": "applied", "sha256": result["publication"]["cover"]["sha256"]})
        self.db.finish(jid, "uploaded", result=result)
        for number in range(205):
            newer = self.db.enqueue(f"newer-{number}", "file", "Newer recording")
            self.db.finish(newer, "completed")
        seen = []
        self.cfg["dry_run"] = False
        class YouTube:
            def __init__(self, cfg, db): pass
            def processing(self, video_id):
                seen.append(video_id)
                return {"state": "processed", "privacy": "private"}
            def close(self): pass
        with patch.object(worker, "YouTube", YouTube):
            worker.monitor_processing(self.cfg, self.db)
        self.assertEqual(seen, ["old-video"])
        self.assertEqual(self.db.get(jid)["state"], "completed")

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg not installed")
    def test_real_video_pipeline_degrades_ai_failure_to_a_reviewable_draft(self):
        source = Path(self.temp.name) / "input.mkv"
        run("ffmpeg", "-nostdin", "-loglevel", "error", "-y", "-f", "lavfi", "-i",
            "testsrc2=size=320x180:rate=12", "-t", "2", "-c:v", "libx264", "-threads", "1", source)
        jid = self.db.enqueue_file(source, "Şehirde kovalamaca")
        self.cfg.update(ai_enabled=True, shorts_enabled=True)
        with patch.object(worker, "transcribe", side_effect=Blocked("Test model unavailable")), \
                patch.object(worker, "YouTube", side_effect=AssertionError("dry run must stay offline")):
            self.assertTrue(worker.once(self.cfg, self.db))
        job = self.db.get(jid)
        self.assertEqual(job["state"], "prepared")
        self.assertEqual(job["result"]["media"], ["vod-01.mp4"])
        self.assertEqual(job["result"]["shorts"], [])
        self.assertGreaterEqual(len(job["result"]["warnings"]), 2)
        files = app.artifacts(self.cfg, job)
        self.assertEqual({f["kind"] for f in files}, {"vod", "thumbnail", "quality"})

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg not installed")
    def test_public_vod_download_result_enters_real_copy_pipeline_without_obs(self):
        source = Path(self.temp.name) / "download-fixture.mkv"
        run("ffmpeg", "-nostdin", "-loglevel", "error", "-y", "-f", "lavfi", "-i",
            "testsrc2=size=320x180:rate=30", "-t", "1", "-c:v", "libx264", "-threads", "1", source)
        self.cfg["channel_slug"] = "jantoo"
        url = "https://kick.com/jantoo/videos/01a1bc5a-50f0-7c46-bf5a-c23a3b1cacc1"
        jid = app.enqueue_kick_vod(self.cfg, self.db, url)["id"]
        meta = {"url": url, "title": "Jantoo gerçek başlık", "channel_slug": "jantoo"}
        with patch("vod.kick_vod.download", return_value=(source, meta)) as downloader, \
                patch.object(worker, "YouTube", side_effect=AssertionError("test mode must not upload")):
            worker.once(self.cfg, self.db)
        self.assertEqual(downloader.call_count, 1)
        job = self.db.get(jid)
        self.assertEqual(job["state"], "prepared", job.get("error"))
        self.assertEqual(job["title"], meta["title"])
        self.assertEqual(job["result"]["quality"]["mode"], "copy")
        self.assertIn(url, job["result"]["description"])

    def test_slow_media_worker_does_not_block_kick_polling(self):
        entered, polled, release, stop = (threading.Event() for _ in range(4))
        failures = []
        self.cfg.update(kick_client_id="client", kick_client_secret="secret", broadcaster_id=1, poll_seconds=0.02)
        class Kick:
            def poll(self): polled.set()
        class Server:
            server_port = 0
            def serve_forever(self, **kwargs): stop.wait(3)
            def server_close(self): pass
        def slow_worker(cfg, db):
            entered.set()
            release.wait(3)
            return False
        def launch():
            try:
                app.serve(self.cfg, self.db, Kick())
            except Exception as exc:
                failures.append(exc)
        with patch.object(app, "create_server", return_value=Server()), \
                patch.object(app, "once", side_effect=slow_worker), patch.object(app, "monitor_processing"):
            server_thread = threading.Thread(target=launch, daemon=True)
            server_thread.start()
            try:
                self.assertTrue(entered.wait(1))
                self.assertTrue(polled.wait(1), "Kick status should update during a long encode")
            finally:
                stop.set()
                release.set()
                server_thread.join(timeout=4)
        self.assertFalse(server_thread.is_alive())
        self.assertEqual(failures, [])

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg not installed")
    def test_isolated_kick_vod_downloader_worker_media_flow_and_recovery(self):
        from vod import kick_vod
        fixture = Path(self.temp.name) / "kick-fixture-60fps.mp4"
        run("ffmpeg", "-nostdin", "-loglevel", "error", "-y", "-f", "lavfi", "-i",
            "testsrc2=size=320x180:rate=60", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=16000",
            "-t", "2", "-c:v", "libx264", "-threads", "1", "-pix_fmt", "yuv420p", "-c:a", "aac", fixture)
        fixture_bytes = fixture.read_bytes()
        self.cfg["channel_slug"] = "jantoo"
        vid = "01a1bc5a-50f0-7c46-bf5a-c23a3b1cacc1"
        url = f"https://kick.com/jantoo/videos/{vid}"
        jid = app.enqueue_kick_vod(self.cfg, self.db, url)["id"]

        raw_meta = {
            "id": vid, "title": "Jantoo 60fps Akış Testi", "uploader_id": "jantoo", "channel": "jantoo",
            "availability": "public", "is_live": False, "duration": 2.0, "timestamp": 1796500000,
            "formats": [
                {"format_id": "90p30", "url": "https://media.example.org/90.m3u8",
                 "height": 90, "width": 160, "fps": 30, "tbr": 800, "ext": "mp4",
                 "vcodec": "avc1.64001E", "acodec": "mp4a.40.2", "protocol": "m3u8_native"},
                {"format_id": "180p60", "url": "https://media.example.org/180.m3u8",
                 "height": 180, "width": 320, "fps": 60, "tbr": 2000, "ext": "mp4",
                 "vcodec": "avc1.64002A", "acodec": "mp4a.40.2", "protocol": "m3u8_native"},
            ],
        }
        calls = {"download": 0}

        def make_client(mode):
            def factory(options, deadline, listing=False):
                class Client:
                    def __enter__(self): return self
                    def __exit__(self, *args): pass
                    def extract_info(self, target_url, download=False, process=False):
                        return json.loads(json.dumps(raw_meta))
                    def process_ie_result(self, raw, download):
                        calls["download"] += 1
                        chosen = next(options["format"]({"formats": raw["formats"]}))
                        target = Path(options["outtmpl"].replace("%(ext)s", chosen["ext"]))
                        part = target.with_name(target.name + ".part")
                        if mode == "partial_fail":
                            part.write_bytes(fixture_bytes[:1024])
                            raise TimeoutError("simulated transfer drop")
                        if part.exists():
                            part.unlink()
                        target.write_bytes(fixture_bytes)
                        return raw
                return Client()
            return factory

        # 1) Partial download failure -> retry state keeping .part
        with patch.object(kick_vod, "_client", make_client("partial_fail")), \
                patch("vod.db.time.time", return_value=1000):
            worker.once(self.cfg, self.db)
        retried = self.db.get(jid)
        self.assertEqual(retried["state"], "retry")
        job_dir = Path(self.cfg["data_dir"]) / "jobs" / jid
        self.assertTrue((job_dir / "kick-source.mp4.part").is_file())

        # 2) Recovery completes download, then prepare fails transiently -> next run reuses cache
        with self.db.conn() as c:
            c.execute("UPDATE jobs SET next_at=0 WHERE id=?", (jid,))
        with patch.object(kick_vod, "_client", make_client("ok")), \
                patch.object(worker, "prepare", side_effect=Retry("transient prepare failure", retry_after=1)):
            worker.once(self.cfg, self.db)
        self.assertEqual(calls["download"], 2)
        self.assertTrue((job_dir / "kick-source.mp4").is_file())
        self.assertTrue(json.loads((job_dir / "kick-source-state.json").read_text(encoding="utf-8"))["complete"])

        # 3) Final recovery reuses verified kick-source.mp4 (0 extra downloads) and remuxes via stream-copy
        with self.db.conn() as c:
            c.execute("UPDATE jobs SET next_at=0 WHERE id=?", (jid,))
        with patch.object(kick_vod, "_client", side_effect=AssertionError("cached kick source must not re-download")), \
                patch.object(worker, "YouTube", side_effect=AssertionError("dry_run must stay offline")):
            worker.once(self.cfg, self.db)
        final = self.db.get(jid)
        self.assertEqual(final["state"], "prepared", final.get("error"))
        self.assertEqual(final["result"]["quality"]["mode"], "copy")
        self.assertTrue(final["result"]["quality"]["video_stream_unchanged"])
        self.assertEqual((final["result"]["quality"]["output"]["width"], final["result"]["quality"]["output"]["height"]), (320, 180))
        self.assertAlmostEqual(final["result"]["quality"]["output"]["fps"], 60.0, delta=0.1)
        self.assertTrue((job_dir / "vod-01.mp4").is_file())
        self.assertTrue((job_dir / "prepared.json").is_file())
        self.assertTrue((job_dir / "quality.json").is_file())
        self.assertTrue((job_dir / "thumbnail.jpg").is_file())

        # 4) Preserve policy blocks non-H.264 source instead of silently re-encoding
        lossless = Path(self.temp.name) / "lossless.mkv"
        run("ffmpeg", "-nostdin", "-loglevel", "error", "-y", "-f", "lavfi", "-i",
            "testsrc2=size=160x90:rate=12", "-t", "1", "-c:v", "ffv1", "-threads", "1", lossless)
        jid_lossless = self.db.enqueue_file(lossless, "Non-H264 preserve test")
        worker.once(self.cfg, self.db)
        blocked_lossless = self.db.get(jid_lossless)
        self.assertEqual(blocked_lossless["state"], "blocked")
        self.assertIn("Kalite koruma", blocked_lossless["error"])


if __name__ == "__main__":
    unittest.main()
