"""Local publication preferences, cover intake and signed-event routing."""

import http.client
import io
import json
import tempfile
import threading
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

from PIL import Image

from vod import app, publishing, runtime
from vod.channel import ACK, REQUEST, ChannelService
from vod.config import DEFAULTS
from vod.db import DB
from vod.youtube import SCOPES


class PublishingAPITests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-publishing-api-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.cfg = dict(DEFAULTS, data_dir=str(self.root / "data"), channel_slug="jantoo",
                        kick_channel_url="https://kick.com/jantoo", kick_vod_watch_enabled=True,
                        automation_paused=True, minimum_free_gb=0, bind="127.0.0.1", port=0,
                        admin_token="a" * 32, agent_token="b" * 32,
                        youtube_client_secrets=str(self.root / "client.json"),
                        youtube_token=str(self.root / "token.json"))
        self.db = DB(self.cfg["data_dir"])
        self.channels = ChannelService(self.cfg, self.db)
        self.kick = Mock()
        self.kick.verify.return_value = "verified-message"
        self.server = app.create_server(self.cfg, self.db, kick=self.kick, channels=self.channels)
        self.thread = threading.Thread(target=self.server.serve_forever,
                                       kwargs={"poll_interval": 0.01}, daemon=True)
        self.thread.start()
        self.addCleanup(self.close_server)

    def close_server(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(3)

    @staticmethod
    def image_bytes(fmt="PNG"):
        output = io.BytesIO()
        Image.new("RGB", (320, 180), "#315588").save(output, format=fmt)
        return output.getvalue()

    def request(self, method, path, payload=None, *, raw=None, token="admin", headers=None):
        sent = dict(headers or {})
        if token:
            sent["Authorization"] = "Bearer " + self.cfg[token + "_token"]
        body = raw
        if payload is not None:
            body = json.dumps(payload).encode()
            sent["Content-Type"] = "application/json"
        client = http.client.HTTPConnection("127.0.0.1", self.server.server_port, timeout=3)
        try:
            client.request(method, path, body=body, headers=sent)
            response = client.getresponse()
            result = response.read()
            if response.headers.get_content_type() == "application/json":
                result = json.loads(result)
            return response.status, result, dict(response.getheaders())
        finally:
            client.close()

    def upload_cover(self, *, fmt="PNG"):
        code, info, _ = self.request("POST", "/api/publishing/cover", raw=self.image_bytes(fmt),
                                     headers={"Content-Type": "image/" + ("jpeg" if fmt == "JPEG" else "png")})
        self.assertEqual(code, 201)
        return info

    def test_only_admin_can_read_change_or_upload_publication_preferences(self):
        for token in (None, "agent"):
            for method, path, payload in (("GET", "/api/publishing", None),
                    ("POST", "/api/publishing", {"title_template": "RP"}),
                    ("POST", "/api/publishing/cover", {})):
                with self.subTest(token=token, path=path):
                    self.assertEqual(self.request(method, path, payload, token=token)[0], 401)
        self.assertEqual(self.request("POST", "/api/publishing", {"title_template": "RP"},
                                      headers={"Origin": "https://untrusted.invalid"})[0], 403)

    def test_paused_profile_save_is_persistent_and_does_not_run_network_work(self):
        with patch("vod.app.once") as worker, patch("vod.vod_watch.watch_once") as scan:
            before = self.request("GET", "/api/publishing")[1]
            cover = self.upload_cover()
            self.assertEqual(self.request("GET", "/api/publishing")[1], before)
            code, saved, _ = self.request("POST", "/api/publishing", {
                "title_template": "Jantoo | {source_title} | {date}", "thumbnail_mode": "custom",
                "thumbnail_asset": cover["asset_id"], "expected_revision": 0})
            self.assertEqual(code, 200)
            self.assertEqual(saved["privacy"], "private")
            self.assertEqual(saved["thumbnail"]["sha256"], cover["sha256"])
            self.assertEqual(publishing.status(self.cfg, DB(self.cfg["data_dir"]))["revision"], 1)
            self.assertTrue(runtime.is_paused(self.cfg, self.db))
            self.assertEqual(self.db.list(), [])
            worker.assert_not_called()
            scan.assert_not_called()

    def test_stale_revision_or_visibility_edit_cannot_change_saved_profile(self):
        self.request("POST", "/api/publishing", {"title_template": "Kaydedilmiş başlık", "expected_revision": 0})
        before = self.request("GET", "/api/publishing")[1]
        for body in ({"title_template": "Eski istek", "expected_revision": 0}, {"privacy": "public"},
                     {"privacy": "unlisted"}, {"title_template": "{source_title.__class__}"}):
            self.assertEqual(self.request("POST", "/api/publishing", body)[0], 400)
            self.assertEqual(self.request("GET", "/api/publishing")[1], before)

    def test_cover_preview_needs_admin_or_media_session_and_preserves_png_bytes(self):
        cover = self.upload_cover()
        self.assertEqual(self.request("GET", cover["url"], token=None)[0], 401)
        self.assertEqual(self.request("GET", cover["url"], token="agent")[0], 401)
        code, data, headers = self.request("GET", cover["url"])
        self.assertEqual((code, data, headers["Content-Type"]), (200, self.image_bytes(), "image/png"))
        _, _, session = self.request("POST", "/api/session", {})
        cookie = session["Set-Cookie"].split(";", 1)[0]
        self.assertEqual(self.request("GET", cover["url"], token=None, headers={"Cookie": cookie})[0], 200)
        code, data, headers = self.request("HEAD", cover["url"], token=None, headers={"Cookie": cookie})
        self.assertEqual((code, data, int(headers["Content-Length"])), (200, b"", cover["size"]))
        self.assertEqual(self.request("GET", "/media/covers/%2e%2e%2fconfig.json")[0], 404)

    def test_bad_and_oversized_cover_do_not_replace_saved_cover(self):
        cover = self.upload_cover(fmt="JPEG")
        self.request("POST", "/api/publishing", {"thumbnail_mode": "custom", "thumbnail_asset": cover["asset_id"]})
        before = self.request("GET", "/api/publishing")[1]
        for raw, mime in ((b"invalid image", "image/png"), (b"<svg/>", "image/svg+xml")):
            code, _, _ = self.request("POST", "/api/publishing/cover", raw=raw, headers={"Content-Type": mime})
            self.assertIn(code, (400, 409))
            self.assertEqual(self.request("GET", "/api/publishing")[1], before)
        code, _, _ = self.request("POST", "/api/publishing/cover", raw=b"not-read", headers={
            "Content-Type": "image/jpeg", "Content-Length": str(publishing.MAX_COVER_BYTES + 1)})
        self.assertEqual(code, 400)
        self.assertEqual(self.request("GET", "/api/publishing")[1], before)

    def test_queued_job_accepts_chosen_title_and_cover_while_paused(self):
        jid = self.db.enqueue("fixture", "file", "Kick başlığı")
        cover = self.upload_cover()
        code, saved, _ = self.request("POST", "/api/jobs/" + jid + "/review", {
            "title": "Yayıncının seçtiği başlık", "description": "Açıklama", "approved_shorts": [],
            "thumbnail_asset": cover["asset_id"]})
        self.assertEqual(code, 200)
        self.assertFalse(saved["metadata_locked"])
        self.assertEqual(saved["review_thumbnail"]["asset_id"], cover["asset_id"])
        detail = self.request("GET", "/api/jobs/" + jid)[1]
        self.assertEqual(detail["job"]["review"]["title"], "Yayıncının seçtiği başlık")
        self.assertFalse(detail["metadata_locked"])
        self.assertEqual(self.db.get(jid)["state"], "queued")
        self.assertEqual(self.request("POST", "/api/jobs/" + jid + "/review", {"description": "Yeni açıklama"})[0], 200)
        self.assertEqual(self.db.get(jid)["review"]["thumbnail_asset"], cover["asset_id"])

    def test_cover_only_review_keeps_profile_title_inheritance(self):
        jid = self.db.enqueue("cover-only-fixture", "file", "Kaynak başlığı")
        self.request("POST", "/api/publishing", {"title_template": "Jantoo | {source_title}"})
        cover = self.upload_cover()
        code, saved, _ = self.request("POST", "/api/jobs/" + jid + "/review", {
            "thumbnail_asset": cover["asset_id"]})
        self.assertEqual(code, 200)
        self.assertNotIn("title", saved["review"])
        self.assertNotIn("description", saved["review"])
        job = self.db.get(jid)
        plan = publishing.resolve(self.cfg, self.db, job, "Son kaynak başlığı")
        self.assertEqual(plan["title"], "Jantoo | Son kaynak başlığı")
        self.assertEqual(plan["thumbnail_asset"], cover["asset_id"])

    def test_uploaded_job_allows_shorts_only_review_but_locks_title_and_cover(self):
        jid = self.db.enqueue("fixture", "file", "Korunan başlık")
        self.db.finish(jid, "uploaded", result={"media": ["vod-01.mp4"], "shorts": ["short-01.mp4"],
                                               "description": "Korunan açıklama", "videos": [{"id": "abcDEF12_-3"}]})
        self.db.save_upload(jid + ":vod-01.mp4", None, "abcDEF12_-3", 10, "a" * 64, "uploaded")
        code, saved, _ = self.request("POST", "/api/jobs/" + jid + "/review", {"approved_shorts": ["short-01.mp4"]})
        self.assertEqual(code, 200)
        self.assertTrue(saved["metadata_locked"])
        self.assertNotIn("title", saved["review"])
        self.assertEqual(self.db.get(jid)["title"], "Korunan başlık")
        self.assertEqual(self.request("POST", "/api/jobs/" + jid + "/review", {"title": "Değişmemeli"})[0], 400)
        cover = self.upload_cover()
        self.assertEqual(self.request("POST", "/api/jobs/" + jid + "/review", {"thumbnail_asset": cover["asset_id"]})[0], 400)

    def test_invalid_cover_id_and_unknown_review_field_leave_job_unchanged(self):
        jid = self.db.enqueue("fixture", "file", "RP")
        before = self.db.get(jid)
        for payload in ({"thumbnail_asset": "../../config.json"}, {"privacy": "public"}):
            self.assertIn(self.request("POST", "/api/jobs/" + jid + "/review", payload)[0], (400, 409))
            self.assertEqual(self.db.get(jid), before)

    def end_payload(self, ended="2026-12-06T01:00:00+03:00"):
        return {"broadcaster": {"channel_slug": "jantoo"}, "is_live": False, "ended_at": ended}

    def test_verified_stream_end_leaves_durable_scan_request_without_inline_lookup(self):
        runtime.save(self.cfg, self.db, {"paused": False})
        with patch("vod.vod_watch.watch_once") as scan:
            self.assertEqual(self.request("POST", "/webhook/kick", self.end_payload(), token=None)[0], 200)
            pending = self.db.setting(REQUEST)
            self.assertEqual(pending["channel"], "jantoo")
            self.assertFalse(pending["force"])
            self.assertTrue(self.channels.wake.is_set())
            self.assertEqual(self.request("POST", "/webhook/kick", self.end_payload(), token=None)[0], 200)
            self.assertEqual(self.db.setting(REQUEST), pending)
            scan.assert_not_called()
        self.assertIsNone(self.db.setting(ACK))
        self.assertEqual(self.db.list(), [])

    def test_pause_and_invalid_signature_cannot_start_end_event_discovery(self):
        self.assertEqual(self.request("POST", "/webhook/kick", self.end_payload(), token=None)[0], 503)
        self.kick.verify.assert_not_called()
        self.assertIsNone(self.db.setting(REQUEST))
        runtime.save(self.cfg, self.db, {"paused": False})
        self.kick.verify.side_effect = ValueError("Invalid signature")
        self.assertEqual(self.request("POST", "/webhook/kick", self.end_payload(), token=None)[0], 400)
        self.assertIsNone(self.db.setting(REQUEST))

    def test_disabled_or_other_channel_end_is_not_a_manual_scan_override(self):
        self.assertFalse(self.channels.notify_stream_ended("other", "2026-12-06T00:00:00Z"))
        self.cfg["kick_vod_watch_enabled"] = False
        channels = ChannelService(self.cfg, self.db)
        self.assertFalse(channels.notify_stream_ended("jantoo", "2026-12-06T00:00:00Z"))
        self.assertIsNone(self.db.setting(REQUEST))
        for invalid in (None, True, "wrong", "2026-12-06T00:00:00"):
            with self.subTest(value=invalid), self.assertRaises(ValueError):
                channels.notify_stream_ended("jantoo", invalid)

    def test_token_file_presence_does_not_claim_an_api_verified_connection(self):
        token = Path(self.cfg["youtube_token"])
        token.write_text('{"token":"not-a-complete-credential"}')
        self.cfg.update(youtube_channel_id="UC_TARGET", youtube_made_for_kids=False, youtube_channel_handle="@imjanto")
        self.assertFalse(app.youtube_setup(self.cfg, self.db)["configured"])
        credential = {"refresh_token": "synthetic-refresh", "client_id": "synthetic-client", "client_secret": "synthetic-secret",
                      "token_uri": "https://oauth2.googleapis.com/token", "scopes": SCOPES}
        token.write_text(json.dumps(credential))
        with patch("requests.sessions.Session.request") as remote:
            setup = app.youtube_setup(self.cfg, self.db)
            self.assertTrue(setup["configured"])
            self.assertFalse(setup["ready"])
            self.assertFalse(setup["verified"])
            self.db.setting("youtube_connection", {"channel_id": "UC_TARGET", "channel_handle": "@imjanto", "verified_at": 1000})
            cached = app.youtube_setup(self.cfg, self.db)
            self.assertEqual(cached["last_verified_at"], 1000)
            self.assertTrue(cached["ready"])
            self.assertFalse(cached["verified"])
            self.cfg["youtube_channel_id"] = "UC_OTHER"
            self.assertFalse(app.youtube_setup(self.cfg, self.db)["ready"])
            remote.assert_not_called()
        self.assertNotIn("synthetic-secret", json.dumps(setup))


if __name__ == "__main__":
    unittest.main()
