"""Maintenance integration: loopback HTTP, temp SQLite and fake service actions.

No fixture contacts Kick/YouTube, opens OAuth, removes real outputs, writes the
Windows registry or imports another module's unittest.TestCase subclasses.
"""

import contextlib
import copy
import hashlib
import http.client
import io
import json
import sys
import tempfile
import threading
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

from vod import app, maintenance, profiles, runtime, samples, startup, storage
from vod.config import DEFAULTS
from vod.db import DB
from vod.locking import WorkerLock


SOURCE = "https://kick.com/jantoo/videos/11111111-2222-3333-4444-555555555555"
SAMPLE_ID = "a" * 32


class MaintenanceAPITests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-maintenance-api-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name).resolve()
        self.prod = dict(DEFAULTS, data_dir=str(self.root / "production"),
                         channel_slug="jantoo", kick_channel_url="https://kick.com/jantoo",
                         bind="127.0.0.1", port=0, minimum_free_gb=0,
                         admin_token="admin-fixture-" + "a" * 32, agent_token="agent-fixture-" + "b" * 32,
                         automation_paused=True, dry_run=True, privacy="private",
                         youtube_client_secrets=str(self.root / "client_secret.json"),
                         youtube_token=str(self.root / "token.json"),
                         _config_path=str(self.root / "config.json"))
        self.sample = dict(self.prod, execution_profile="sample", data_dir=str(self.root / "small-samples"),
                           production_data_dir=self.prod["data_dir"],
                           youtube_client_secrets=str(self.root / "unused-client.json"),
                           youtube_token=str(self.root / "unused-token.json"),
                           _config_path=str(self.root / "config.sample.json"))
        self.request_payload = {"source": SOURCE, "start_seconds": 0, "duration_seconds": 30,
                                "max_height": 360, "max_download_bytes": 24 * 1024 * 1024,
                                "timeout_seconds": 180}

    def make_server(self, cfg=None, *, db=None, worker_lock=None):
        cfg = self.prod if cfg is None else cfg
        db = DB(cfg["data_dir"]) if db is None else db
        service = maintenance.SampleService(cfg, db)
        kick = Mock()
        # Keep the real service and real HTTP routing; capture it for shutdown
        # assertions without adding test-only attributes to production objects.
        with patch.object(app, "SampleService", return_value=service):
            server = app.create_server(cfg, db, kick=kick, worker_lock=worker_lock)
        thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True)
        thread.start()
        fixture = SimpleNamespace(cfg=cfg, db=db, server=server, thread=thread,
                                  service=service, kick=kick, closed=False)
        self.addCleanup(self.close_server, fixture)
        return fixture

    def close_server(self, fixture):
        if fixture.closed:
            return
        fixture.closed = True
        fixture.server.shutdown()
        fixture.server.server_close()
        fixture.thread.join(3)
        self.assertFalse(fixture.thread.is_alive(), "Loopback server must stop cleanly")

    def request(self, fixture, method, target, payload=None, *, token="admin", headers=None, raw=None):
        sent = dict(headers or {})
        if token:
            sent["Authorization"] = "Bearer " + fixture.cfg[token + "_token"]
        body = raw
        if payload is not None:
            body = json.dumps(payload).encode()
            sent["Content-Type"] = "application/json"
        client = http.client.HTTPConnection("127.0.0.1", fixture.server.server_port, timeout=3)
        try:
            client.request(method, target, body=body, headers=sent)
            response = client.getresponse()
            data = response.read()
            content_type = response.getheader("Content-Type", "")
            value = json.loads(data) if data and content_type.startswith("application/json") else data
            return response.status, value, dict(response.getheaders())
        finally:
            client.close()

    @staticmethod
    def snapshot(db, tables=("jobs", "uploads", "sources", "transfers", "streams", "events", "settings")):
        with db.conn() as connection:
            return {table: [tuple(row) for row in connection.execute("SELECT * FROM " + table + " ORDER BY rowid")]
                    for table in tables}

    def config_file(self, cfg, path=None):
        path = Path(path or cfg["_config_path"])
        saved = {key: value for key, value in cfg.items() if not key.startswith("_")}
        saved["port"] = 8788 if saved["execution_profile"] == "sample" else 8787
        path.write_text(json.dumps(saved), encoding="utf-8")
        return path

    @staticmethod
    def cli(config, *arguments):
        output, error = io.StringIO(), io.StringIO()
        with patch.object(sys, "argv", ["vod.app", "--config", str(config), *arguments]), \
                contextlib.redirect_stdout(output), contextlib.redirect_stderr(error):
            try:
                app.main()
                code = 0
            except SystemExit as exc:
                code = exc.code
        return code, output.getvalue(), error.getvalue()

    def test_new_endpoints_require_admin_and_cross_origin_posts_stop_before_actions(self):
        server = self.make_server()
        routes = [("GET", "/api/readiness", None), ("GET", "/api/startup", None),
                  ("GET", "/api/storage", None), ("GET", "/api/storage/settings", None),
                  ("GET", "/api/samples", None), ("GET", "/api/samples/" + SAMPLE_ID, None),
                  ("POST", "/api/samples", self.request_payload),
                  ("POST", f"/api/samples/{SAMPLE_ID}/run", {}),
                  ("POST", "/api/storage/settings", {"enabled": True, "expected_revision": 0}),
                  ("POST", "/api/storage/plan", {}),
                  ("POST", "/api/storage/cleanup", {"plan_token": "a" * 43, "confirm": True}),
                  ("POST", "/api/startup", {"action": "install"})]
        with patch.object(app, "readiness") as ready, patch.object(startup, "status") as boot_status, \
                patch.object(startup, "install") as install, patch.object(storage, "inventory") as inventory, \
                patch.object(storage, "save_settings") as settings, patch.object(storage, "plan") as plan, \
                patch.object(storage, "cleanup") as cleanup, patch.object(samples, "create_plan") as sample_plan, \
                patch.object(server.service, "start") as sample_run:
            for method, target, payload in routes:
                for token in (None, "agent"):
                    with self.subTest(method=method, target=target, token=token):
                        self.assertEqual(self.request(server, method, target, payload, token=token)[0], 401)
                if method == "POST":
                    with self.subTest(origin=target):
                        self.assertEqual(self.request(server, method, target, payload,
                                                      headers={"Origin": "https://unrelated.invalid"})[0], 403)
            for action in (ready, boot_status, install, inventory, settings, plan, cleanup, sample_plan, sample_run):
                action.assert_not_called()
        # Read-only GET still needs a bearer credential, and offers no CORS
        # permission for another website to read the authenticated response.
        code, _, headers = self.request(server, "GET", "/api/readiness", headers={"Origin": "https://unrelated.invalid"})
        self.assertEqual(code, 200)
        self.assertNotIn("Access-Control-Allow-Origin", headers)

    def test_readiness_and_startup_gets_are_local_read_only_and_never_return_secrets(self):
        client_secret, refresh_secret = "CLIENT-SECRET-MUST-NOT-APPEAR", "REFRESH-SECRET-MUST-NOT-APPEAR"
        Path(self.prod["youtube_client_secrets"]).write_text(json.dumps({"installed": {
            "client_id": "fake-client", "client_secret": client_secret,
            "auth_uri": "https://accounts.google.com/o/oauth2/auth", "token_uri": "https://oauth2.googleapis.com/token"}}))
        Path(self.prod["youtube_token"]).write_text(json.dumps({"client_id": "fake-client", "client_secret": client_secret,
            "refresh_token": refresh_secret, "token_uri": "https://oauth2.googleapis.com/token", "scopes": list(app.SCOPES)}))
        self.config_file(self.prod)
        server = self.make_server()
        before = self.snapshot(server.db)
        with patch("requests.sessions.Session.request", side_effect=AssertionError("No HTTP in readiness")) as network, \
                patch.object(samples, "_open_response", side_effect=AssertionError("No sample HTTP")) as sample_http, \
                patch.object(app, "authorize") as oauth, patch.object(startup, "_is_windows", return_value=False), \
                patch.object(startup, "_registry", side_effect=AssertionError("No real registry")) as registry, \
                patch.object(startup, "install") as install, patch.object(startup, "remove") as remove:
            code, ready, _ = self.request(server, "GET", "/api/readiness")
            self.assertEqual(code, 200)
            self.assertEqual(ready["profile"], "production")
            self.assertFalse(ready["live_test_performed"])
            self.assertTrue(ready["runtime"]["paused"])
            self.assertEqual(ready["privacy"], "private")
            self.assertTrue(next(row for row in ready["checks"] if row["id"] == "oauth_client")["ok"])
            self.assertFalse(next(row for row in ready["checks"] if row["id"] == "last_verification")["ok"])
            code, boot, _ = self.request(server, "GET", "/api/startup")
            self.assertEqual(code, 200)
            self.assertFalse(boot["starts_immediately"])
            self.assertFalse(boot["changes_pause"])
            self.assertEqual(boot["config_path"], str(Path(self.prod["_config_path"]).resolve()))
            for call in (network, sample_http, oauth, registry, install, remove):
                call.assert_not_called()
        encoded = json.dumps([ready, boot])
        for secret in (client_secret, refresh_secret, self.prod["admin_token"], self.prod["agent_token"]):
            self.assertNotIn(secret, encoded)
        self.assertEqual(self.snapshot(server.db), before)

    def test_production_profile_refuses_sample_planning_and_execution(self):
        server = self.make_server()
        with patch.object(samples, "create_plan") as plan, patch.object(samples, "run") as run:
            self.assertEqual(self.request(server, "POST", "/api/samples", self.request_payload)[0], 409)
            self.assertEqual(self.request(server, "POST", f"/api/samples/{SAMPLE_ID}/run", {})[0], 409)
            plan.assert_not_called()
            run.assert_not_called()
        self.assertTrue(runtime.is_paused(server.cfg, server.db))
        self.assertEqual(server.db.list(), [])

    def test_separate_sample_resume_preserves_nineteen_production_jobs_and_pause(self):
        production = self.make_server()
        for index in range(19):
            production.db.enqueue(str(self.root / f"source-{index}.mkv"), "file", f"Production fixture {index}")
        runtime.save(production.cfg, production.db, {"paused": True})
        original = self.snapshot(production.db)
        server = self.make_server(self.sample)
        self.assertEqual(server.db.setting("execution.profile")["role"], "sample")
        with patch.object(samples, "run") as run, patch.object(samples, "_open_response") as remote:
            code, plan, _ = self.request(server, "POST", "/api/samples", self.request_payload)
            self.assertEqual(code, 201)
            self.assertEqual(plan["status"], "planned")
            self.assertEqual(plan["http_body_bytes"], 0)
            self.assertEqual(self.request(server, "GET", "/api/samples/" + plan["id"])[1], plan)
            code, paused, _ = self.request(server, "POST", f"/api/samples/{plan['id']}/run", {})
            self.assertEqual(code, 409)
            self.assertEqual(paused["code"], "automation_paused")
            run.assert_not_called()
            remote.assert_not_called()
        code, resumed, _ = self.request(server, "POST", "/api/runtime", {"paused": False, "expected_revision": 0})
        self.assertEqual(code, 200)
        self.assertFalse(resumed["paused"])
        self.assertFalse(runtime.is_paused(server.cfg, server.db))
        self.assertTrue(runtime.is_paused(production.cfg, production.db))
        self.assertEqual(len(production.db.list()), 19)
        self.assertEqual(self.snapshot(production.db), original)
        self.assertEqual(server.db.list(), [])
        code, _, headers = self.request(server, "GET", "/", token=None)
        self.assertEqual(code, 302)
        self.assertEqual(headers["Location"], "/maintenance")

    def test_sample_profile_blocks_every_production_mutation_even_after_its_resume(self):
        server = self.make_server(self.sample)
        self.assertEqual(self.request(server, "POST", "/api/runtime", {"paused": False, "expected_revision": 0})[0], 200)
        routes = ["/api/kick-vod", "/api/vod", "/api/channel", "/api/channel/scan", "/api/transfers",
                  "/api/jobs/" + "a" * 24 + "/retry", "/api/jobs/" + "a" * 24 + "/enqueue-upload",
                  "/api/jobs/" + "a" * 24 + "/review", "/api/publishing", "/api/publishing/cover",
                  "/api/storage/settings", "/api/storage/plan", "/api/storage/cleanup", "/webhook/kick"]
        before = self.snapshot(server.db)
        with patch.object(app, "once") as work, patch.object(app, "monitor_processing") as processing, \
                patch.object(storage, "cleanup") as cleanup, patch.object(storage, "plan") as plan:
            for target in routes:
                with self.subTest(target=target):
                    self.assertEqual(self.request(server, "POST", target, {})[0], 409)
            self.assertEqual(self.request(server, "PUT", "/api/transfers/" + "a" * 64,
                                          raw=b"fixture", token="agent", headers={"Upload-Offset": "0"})[0], 409)
            for action in (work, processing, cleanup, plan):
                action.assert_not_called()
        server.kick.verify.assert_not_called()
        server.kick.accept.assert_not_called()
        self.assertEqual(self.snapshot(server.db), before)

    def test_sample_runs_are_planned_only_exclude_duplicates_and_join_on_shutdown(self):
        server = self.make_server(self.sample)
        self.request(server, "POST", "/api/runtime", {"paused": False, "expected_revision": 0})
        first = self.request(server, "POST", "/api/samples", self.request_payload)[1]
        second = self.request(server, "POST", "/api/samples", dict(self.request_payload, start_seconds=60))[1]
        entered, release = threading.Event(), threading.Event()
        invocations = []

        def fake_run(cfg, sample_id, *, db, stop_event):
            invocations.append((cfg, sample_id, db, stop_event))
            with samples._RunLock(samples._root(cfg)):
                folder = samples._folder(cfg, sample_id)
                value = samples._manifest(cfg, folder)
                value.update(status="running", stage="download", message=samples.MESSAGES["running"])
                samples.atomic_json(folder / "manifest.json", value)
                entered.set()
                deadline = time.monotonic() + 3
                while not stop_event.is_set() and not release.wait(0.01):
                    if time.monotonic() >= deadline:
                        raise AssertionError("Fake run was not released or stopped")
                status, code = ("paused", "paused") if stop_event.is_set() else ("failed", "internal")
                value.update(status=status, stage=status, error_code=code, message=samples.MESSAGES[code], updated_at=time.time())
                samples.atomic_json(folder / "manifest.json", value)
                return value

        with patch.object(samples, "run", side_effect=fake_run) as run:
            code, accepted, _ = self.request(server, "POST", f"/api/samples/{first['id']}/run", {})
            self.assertEqual(code, 202)
            self.assertTrue(accepted["accepted"])
            self.assertTrue(entered.wait(1))
            self.assertFalse(server.service.thread.daemon)
            self.assertEqual(self.request(server, "POST", f"/api/samples/{first['id']}/run", {})[0], 409)
            self.assertEqual(self.request(server, "POST", f"/api/samples/{second['id']}/run", {})[0], 409)
            self.assertEqual(self.request(server, "POST", f"/api/samples/{second['id']}/run", {"start_seconds": 5})[0], 400)
            status = self.request(server, "GET", "/api/samples")[1]
            self.assertTrue(status["busy"])
            self.assertEqual(status["active_id"], first["id"])
            self.assertEqual(run.call_count, 1)
            release.set()
            server.service.thread.join(2)
            self.assertFalse(server.service.thread.is_alive())
            self.assertEqual(samples.get_sample(server.cfg, first["id"])["status"], "failed")
            self.assertEqual(self.request(server, "POST", f"/api/samples/{first['id']}/run", {})[0], 409)
            release.clear()
            entered.clear()
            self.assertEqual(self.request(server, "POST", f"/api/samples/{second['id']}/run", {})[0], 202)
            self.assertTrue(entered.wait(1))
            self.close_server(server)
            self.assertTrue(server.service.stop.is_set())
            self.assertFalse(server.service.thread.is_alive())
            self.assertEqual(samples.get_sample(server.cfg, second["id"])["status"], "paused")
            self.assertEqual(run.call_count, 2)
        self.assertIs(invocations[0][2], server.db)
        self.assertIs(invocations[0][3], server.service.stop)
        self.assertFalse(runtime.is_paused(server.cfg, server.db), "Stopping a sample must not mutate global pause")
        self.assertEqual(server.db.list(), [])

    def test_background_sample_error_is_redacted_and_never_automatically_restarted(self):
        server = self.make_server(self.sample)
        self.request(server, "POST", "/api/runtime", {"paused": False, "expected_revision": 0})
        plan = self.request(server, "POST", "/api/samples", self.request_payload)[1]
        with patch.object(samples, "run", side_effect=RuntimeError("https://cdn.invalid/private?token=DO-NOT-RETURN")) as run:
            self.assertEqual(self.request(server, "POST", f"/api/samples/{plan['id']}/run", {})[0], 202)
            server.service.thread.join(2)
            first = self.request(server, "GET", "/api/samples")[1]
            second = self.request(server, "GET", "/api/samples")[1]
            self.assertFalse(first["busy"])
            self.assertIsNone(first["active_id"])
            self.assertIsInstance(first["error"], str)
            self.assertNotIn("DO-NOT-RETURN", json.dumps([first, second]))
            self.assertNotIn("cdn.invalid", json.dumps([first, second]))
            run.assert_called_once()

    def test_sample_shutdown_waits_for_a_concurrent_start_and_joins_its_worker(self):
        server = self.make_server(self.sample)
        self.request(server, "POST", "/api/runtime", {"paused": False, "expected_revision": 0})
        plan = samples.create_plan(server.cfg, self.request_payload)
        service = server.service
        assigned, allow_start, closing, closed, worker_exited = (threading.Event() for _ in range(5))
        start_errors, close_errors, accepted = [], [], []
        RealThread = threading.Thread

        class GatedStartThread(RealThread):
            def start(self):
                assigned.set()
                if not allow_start.wait(2):
                    raise AssertionError("Test did not release the controlled worker start")
                return super().start()

        def fake_run(cfg, sample_id, *, db, stop_event):
            if not stop_event.wait(2):
                raise AssertionError("Sample shutdown did not signal its worker")
            worker_exited.set()

        def begin():
            try:
                accepted.append(service.start(plan["id"]))
            except Exception as exc:
                start_errors.append(exc)

        def finish():
            closing.set()
            try:
                service.close()
            except Exception as exc:
                close_errors.append(exc)
            finally:
                closed.set()

        starter = RealThread(target=begin, name="test-sample-starter")
        closer = RealThread(target=finish, name="test-sample-closer")
        with patch.object(samples, "run", side_effect=fake_run), patch.object(maintenance.threading, "Thread", GatedStartThread):
            starter.start()
            try:
                self.assertTrue(assigned.wait(1))
                closer.start()
                self.assertTrue(closing.wait(1))
                self.assertFalse(closed.wait(0.05), "close must not return while an accepted start is still being established")
            finally:
                allow_start.set()
                starter.join(3)
                if closer.ident is not None:
                    closer.join(3)
                service.stop.set()
                if service.thread is not None and service.thread.ident is not None:
                    service.thread.join(3)
        self.assertEqual(start_errors, [])
        self.assertEqual(close_errors, [])
        self.assertTrue(accepted[0]["accepted"])
        self.assertTrue(closed.is_set())
        self.assertTrue(worker_exited.is_set())
        self.assertFalse(starter.is_alive())
        self.assertFalse(closer.is_alive())
        self.assertFalse(service.thread.is_alive())
        self.assertFalse(runtime.is_paused(server.cfg, server.db))

    def test_sample_preview_requires_admin_or_media_session_and_supports_ranges(self):
        server = self.make_server(self.sample)
        plan = samples.create_plan(server.cfg, self.request_payload)
        folder = samples._folder(server.cfg, plan["id"])
        content = b"0123456789abcdefghijklmnopqrstuv"
        (folder / "sample.mp4").write_bytes(content)
        plan.update(status="ready", stage="ready", message=samples.MESSAGES["ready"], output={
            "file": "sample.mp4", "size": len(content), "sha256": hashlib.sha256(content).hexdigest(),
            "duration": 30, "width": 640, "height": 360, "audio": True})
        samples.atomic_json(folder / "manifest.json", plan)
        url = f"/media/samples/{plan['id']}/sample.mp4"
        for token in (None, "agent"):
            self.assertEqual(self.request(server, "GET", url, token=token)[0], 401)
        code, _, session_headers = self.request(server, "POST", "/api/session", {})
        self.assertEqual(code, 200)
        cookie = session_headers["Set-Cookie"].split(";", 1)[0]
        code, data, headers = self.request(server, "GET", url, token=None,
                                          headers={"Cookie": cookie, "Range": "bytes=3-7"})
        self.assertEqual((code, data), (206, b"34567"))
        self.assertEqual(headers["Content-Range"], f"bytes 3-7/{len(content)}")
        self.assertEqual(self.request(server, "GET", "/api/samples", token=None, headers={"Cookie": cookie})[0], 401)
        self.assertEqual(self.request(server, "GET", url.replace("sample.mp4", "manifest.json"))[0], 404)
        self.assertEqual(self.request(server, "GET", "/media/samples/%2e%2e/sample.mp4")[0], 404)
        (folder / "sample.mp4").write_bytes(b"X" + content[1:])
        self.assertEqual(self.request(server, "GET", url)[0], 404)

    def test_startup_post_accepts_only_install_remove_for_this_config(self):
        server = self.make_server()
        before = self.snapshot(server.db)
        with patch.object(startup, "install", return_value={"state": "installed", "starts_immediately": False}) as install, \
                patch.object(startup, "remove", return_value={"state": "not_installed"}) as remove, \
                patch.object(startup, "_registry", side_effect=AssertionError("No native registry")) as registry:
            for payload in ({}, {"action": "status"}, {"action": "run"}, {"action": []}, {"action": True},
                            {"action": "install", "config_path": "/tmp/arbitrary.json"},
                            {"action": "install", "command": "arbitrary.exe"},
                            {"action": "remove", "project_root": "/tmp/arbitrary"}):
                with self.subTest(payload=payload):
                    self.assertEqual(self.request(server, "POST", "/api/startup", payload)[0], 400)
            install.assert_not_called()
            remove.assert_not_called()
            self.assertEqual(self.request(server, "POST", "/api/startup", {"action": "install"})[0], 200)
            self.assertEqual(self.request(server, "POST", "/api/startup", {"action": "remove"})[0], 200)
            install.assert_called_once_with(server.cfg["_config_path"])
            remove.assert_called_once_with(server.cfg["_config_path"])
            registry.assert_not_called()
        self.assertEqual(self.snapshot(server.db), before)

    def test_storage_settings_require_current_revision_and_preserve_policy_on_conflict(self):
        server = self.make_server()
        code, initial, _ = self.request(server, "GET", "/api/storage/settings")
        self.assertEqual(code, 200)
        self.assertFalse(initial["enabled"])
        code, saved, _ = self.request(server, "POST", "/api/storage/settings", {
            "enabled": True, "min_age_days": 45, "keep_latest": 4, "expected_revision": initial["revision"]})
        self.assertEqual(code, 200)
        self.assertEqual(saved["revision"], initial["revision"] + 1)
        for payload in ({"enabled": False, "expected_revision": initial["revision"]},
                        {"enabled": False}, {"delete_sources": True, "expected_revision": saved["revision"]},
                        {"keep_latest": True, "expected_revision": saved["revision"]}):
            with self.subTest(payload=payload):
                self.assertEqual(self.request(server, "POST", "/api/storage/settings", payload)[0], 400)
                self.assertEqual(self.request(server, "GET", "/api/storage/settings")[1], saved)
        self.assertTrue(runtime.is_paused(server.cfg, server.db))
        self.assertEqual(server.db.list(), [])

    def completed_output(self, server):
        original = self.root / "original-fixture.mkv"
        original.write_bytes(b"source must remain")
        jid = server.db.enqueue(str(original), "file", "Completed local fixture")
        folder = Path(server.cfg["data_dir"]) / "jobs" / jid
        folder.mkdir(parents=True)
        content, cover = b"uploaded fixture bytes", b"keep cover bytes"
        output = folder / "vod-01.mp4"
        output.write_bytes(content)
        (folder / "thumbnail.jpg").write_bytes(cover)
        digest, cover_digest = hashlib.sha256(content).hexdigest(), hashlib.sha256(cover).hexdigest()
        (folder / "prepared.json").write_text(json.dumps({"parts": [{"file": output.name, "size": len(content), "sha256": digest}],
                                                        "source": {"path": str(original)}}))
        result = {"media": [output.name], "shorts": [], "thumbnail": "thumbnail.jpg",
                  "publication": {"version": 1, "privacy": "private", "cover": {"sha256": cover_digest}},
                  "videos": [{"id": "video000001", "file": output.name, "status": "processed", "privacy": "private",
                              "expected_privacy": "private", "thumbnail": {"required": True, "state": "applied", "sha256": cover_digest}}]}
        server.db.save_upload(jid + ":" + output.name, "https://fixture.invalid/private-upload-session", "video000001", len(content), digest, "uploaded")
        server.db.finish(jid, "completed", result=result)
        with server.db.conn() as connection:
            connection.execute("UPDATE jobs SET updated=? WHERE id=?", (time.time() - 45 * 86400, jid))
        return jid, output, original

    def test_storage_plan_is_preview_only_and_cleanup_requires_explicit_token_confirmation(self):
        with WorkerLock(self.prod["data_dir"]) as held_lock:
            server = self.make_server(worker_lock=held_lock)
            jid, output, original = self.completed_output(server)
            self.assertEqual(self.request(server, "POST", "/api/storage/settings", {
                "min_age_days": 1, "keep_latest": 0, "expected_revision": 0})[0], 200)
            before = self.snapshot(server.db, tables=("jobs", "uploads", "sources"))
            with patch.object(storage, "cleanup", side_effect=AssertionError("Planning must not delete")) as cleanup:
                code, proposed, _ = self.request(server, "POST", "/api/storage/plan", {"job_ids": [jid]})
                self.assertEqual(code, 200)
                cleanup.assert_not_called()
            self.assertEqual(proposed["file_count"], 1)
            self.assertEqual(proposed["candidates"][0]["files"][0]["name"], "vod-01.mp4")
            self.assertIsInstance(proposed["token"], str)
            self.assertTrue(proposed["sources_preserved"])
            self.assertEqual(output.read_bytes(), b"uploaded fixture bytes")
            self.assertEqual(original.read_bytes(), b"source must remain")
            self.assertEqual(self.snapshot(server.db, tables=("jobs", "uploads", "sources")), before)
            with patch.object(storage, "cleanup") as cleanup:
                for payload in ({}, {"confirm": True}, {"plan_token": proposed["token"]},
                                {"plan_token": proposed["token"], "confirm": False},
                                {"plan_token": proposed["token"], "confirm": 1},
                                {"plan_token": proposed["token"], "confirm": True, "delete_sources": True}):
                    with self.subTest(payload=payload):
                        self.assertEqual(self.request(server, "POST", "/api/storage/cleanup", payload)[0], 400)
                cleanup.assert_not_called()
            for token in ("", "../escape", "a" * 43):
                self.assertEqual(self.request(server, "POST", "/api/storage/cleanup", {"plan_token": token, "confirm": True})[0], 400)
            result = {"deleted_files": 1, "deleted_bytes": output.stat().st_size, "failed": [], "sources_preserved": True}
            with patch.object(storage, "cleanup", return_value=result) as cleanup:
                self.assertEqual(self.request(server, "POST", "/api/storage/cleanup", {"plan_token": proposed["token"], "confirm": True})[:2], (200, result))
                cleanup.assert_called_once_with(server.cfg, server.db, proposed["token"], worker_lock=held_lock)
                self.assertIsNotNone(held_lock.file)
            # The backend action was mocked: no actual cleanup is part of API QA.
            self.assertEqual(output.read_bytes(), b"uploaded fixture bytes")
            self.assertEqual(original.read_bytes(), b"source must remain")

    def test_sample_serve_starts_no_discovery_processing_platform_or_retention_threads(self):
        db = DB(self.sample["data_dir"])
        profiles.ensure_database_profile(self.sample, db)
        fake_server = SimpleNamespace(server_port=0, serve_forever=Mock(side_effect=KeyboardInterrupt), server_close=Mock())
        with patch.object(app, "create_server", return_value=fake_server), patch.object(app.threading, "Thread") as thread, \
                patch.object(app, "once") as work, patch.object(app, "monitor_processing") as processing, \
                patch.object(app, "_poll_platforms") as platforms, patch.object(app.ChannelService, "run_if_due") as archive, \
                patch.object(storage, "auto_cleanup") as retention, patch.object(db, "recover") as recover, \
                patch.object(db, "resume_space") as resume, contextlib.redirect_stdout(io.StringIO()):
            app.serve(self.sample, db, Mock())
            for action in (thread, work, processing, platforms, archive, retention, recover, resume):
                action.assert_not_called()
        fake_server.server_close.assert_called_once()
        self.assertEqual(db.list(), [])
        self.assertIsNone(db.setting("worker_health"))

    def test_cli_init_sample_and_preflight_are_local_preserve_source_config_and_clear_credentials(self):
        config = self.config_file(self.prod)
        original = config.read_bytes()
        with patch.object(app, "authorize") as oauth, patch.object(app, "Kick") as kick, \
                patch.object(samples, "_open_response") as remote, patch("requests.sessions.Session.request") as network:
            code, text, error = self.cli(config, "init-sample")
            self.assertEqual((code, error), (0, ""))
            created = json.loads(text)
            self.assertTrue(created["created"])
            destination = Path(created["config_path"])
            selected = json.loads(destination.read_text())
            self.assertEqual(selected["execution_profile"], "sample")
            self.assertTrue(selected["automation_paused"])
            self.assertTrue(selected["dry_run"])
            self.assertNotEqual(selected["data_dir"], self.prod["data_dir"])
            self.assertEqual(selected["production_data_dir"], self.prod["data_dir"])
            self.assertEqual(selected["admin_token"], "")
            self.assertEqual(selected["agent_token"], "")
            self.assertFalse(Path(selected["data_dir"]).exists(), "Config creation must not start or initialize a server")
            code, text, error = self.cli(destination, "preflight")
            self.assertEqual((code, error), (0, ""))
            ready = json.loads(text)
            self.assertEqual(ready["profile"], "sample")
            self.assertFalse(ready["live_test_performed"])
            self.assertTrue(ready["runtime"]["paused"])
            self.assertEqual({row["id"] for row in ready["checks"]}, {"ffmpeg", "channel"})
            self.assertEqual(config.read_bytes(), original)
            self.assertEqual(self.cli(config, "init-sample")[0], 2, "Existing config must never be overwritten")
            for action in (oauth, kick, remote, network):
                action.assert_not_called()

    def test_sample_cli_rejects_production_commands_before_constructing_platform_clients(self):
        config = self.config_file(self.sample)
        commands = [("authorize",), ("subscribe",), ("scan-vods",), ("once",),
                    ("enqueue", str(self.root / "recording.mkv")), ("enqueue-vod", SOURCE),
                    ("retry", "a" * 24, "--upload"), ("agent", "--once"),
                    ("agent-enqueue", str(self.root / "recording.mkv")), ("storage", "plan")]
        with patch.object(app, "Kick") as kick, patch.object(app, "authorize") as oauth, \
                patch.object(app, "once") as work, patch.object(storage, "plan") as cleanup_plan:
            for command in commands:
                with self.subTest(command=command):
                    code, output, error = self.cli(config, *command)
                    self.assertEqual(code, 2)
                    self.assertIn("deneme profilinde", error)
                    self.assertEqual(output, "")
            for action in (kick, oauth, work, cleanup_plan):
                action.assert_not_called()
        db = DB(self.sample["data_dir"])
        self.assertEqual(db.list(), [])
        self.assertTrue(runtime.is_paused(self.sample, db))


if __name__ == "__main__":
    unittest.main()
