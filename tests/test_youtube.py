"""Protocol simulations; these tests never contact Google or upload a video."""

import json
import importlib.util
import tempfile
import unittest
import io
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from PIL import Image

from vod import youtube
from vod.db import DB
from vod.errors import Blocked, Paused, Retry
from vod.media import sha256


VIDEO_ID = "abcDEF12_-3"
CHANNEL_ID = "UC_TEST_CHANNEL"
SESSION = "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=SECRET_SESSION"


class Response:
    def __init__(self, status, data=None, headers=None):
        self.status_code = status
        self.data = data if data is not None else {}
        self.headers = headers or {}

    def json(self):
        return self.data


class MemoryDB:
    def __init__(self):
        self.rows = {}
        self.settings = {}

    def upload(self, uid):
        return self.rows.get(uid)

    def save_upload(self, uid, uri, video_id, size, sha, state):
        self.rows[uid] = dict(id=uid, uri=uri, video_id=video_id, size=size, sha=sha, state=state)

    def setting(self, key, value=None):
        if value is not None:
            self.settings[key] = value
        return self.settings.get(key)


class Transport:
    """A scripted resumable server with a separate authenticated-channel reply."""
    def __init__(self, responses=(), channel=CHANNEL_ID, handle_channel=CHANNEL_ID, handle_response=None):
        self.responses = list(responses)
        self.channel_id = channel
        self.handle_channel_id = handle_channel
        self.handle_response = handle_response
        self.calls = []
        self.closed = False

    def request(self, method, url, **kwargs):
        self.calls.append((method, url, kwargs))
        if method == "get" and url.endswith("/channels"):
            if "forHandle" in kwargs.get("params", {}):
                if self.handle_response is not None:
                    return self.handle_response
                return Response(200, {"items": [{"id": self.handle_channel_id}]})
            return Response(200, {"items": [{"id": self.channel_id, "snippet": {"title": "RP channel"}}]})
        if not self.responses:
            raise AssertionError(f"Unexpected {method} call to {url.split('?')[0]}")
        next_response = self.responses.pop(0)
        if isinstance(next_response, Exception):
            raise next_response
        return next_response

    def get(self, url, **kwargs):
        return self.request("get", url, **kwargs)

    def post(self, url, **kwargs):
        return self.request("post", url, **kwargs)

    def put(self, url, **kwargs):
        return self.request("put", url, **kwargs)

    def close(self):
        self.closed = True


class YouTubeProtocolTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.source = self.root / "Türkçe sample.mp4"
        self.source.write_bytes(b"abcdefghijklmnopqrstuvwxyz" * 12000)
        self.cfg = {"youtube_channel_id": CHANNEL_ID, "youtube_made_for_kids": False,
                    "youtube_chunk_bytes": 256 * 1024, "youtube_token": str(self.root / "token.json")}
        self.db = MemoryDB()

    def existing_session(self, state="uploading", video_id=None):
        self.db.setting("youtube_upload_channel:job-1:vod", CHANNEL_ID)
        self.db.setting("youtube_upload_metadata:job-1:vod", youtube._metadata_binding({
            "snippet": {"title": "FiveM RP", "description": "Türkçe açıklama", "categoryId": "20"},
            "status": {"privacyStatus": "private", "selfDeclaredMadeForKids": False}}))
        self.db.save_upload("job-1:vod", SESSION, video_id, self.source.stat().st_size, sha256(self.source), state)

    def upload(self, http, **config):
        client = youtube.YouTube(dict(self.cfg, **config), self.db, http=http)
        video_id = client.upload("job-1:vod", self.source, "FiveM RP", "Türkçe açıklama", "private")
        return video_id, client

    def test_multi_chunk_upload_and_saved_video_are_idempotent(self):
        http = Transport([Response(200, headers={"Location": SESSION}), Response(308),
                          Response(308, headers={"Range": "bytes=0-262143"}),
                          Response(201, {"id": VIDEO_ID})])
        video_id, client = self.upload(http)
        self.assertEqual(video_id, VIDEO_ID)
        saved = self.db.upload("job-1:vod")
        self.assertEqual(saved["state"], "uploaded")
        self.assertEqual(saved["sha"], sha256(self.source))
        puts = [call for call in http.calls if call[0] == "put"]
        self.assertEqual(puts[1][2]["headers"]["Content-Range"], "bytes 0-262143/312000")
        self.assertEqual(puts[2][2]["data"], self.source.read_bytes()[262144:])
        self.assertTrue(all(not call[2]["allow_redirects"] for call in http.calls))
        before = len(http.calls)
        self.assertEqual(client.upload("job-1:vod", self.source, "FiveM RP", "Türkçe açıklama", "private"), VIDEO_ID)
        self.assertEqual(len(http.calls), before)
        fresh_http = Transport()
        self.assertEqual(self.upload(fresh_http)[0], VIDEO_ID)
        self.assertFalse(any(method in ("put", "post") for method, _, _ in fresh_http.calls))

    def test_restart_uses_server_partial_offset(self):
        self.existing_session()
        http = Transport([Response(308, headers={"Range": "bytes=0-12344"}),
                          Response(308, headers={"Range": "bytes=0-274488"}),
                          Response(201, {"id": VIDEO_ID})])
        self.assertEqual(self.upload(http)[0], VIDEO_ID)
        self.assertFalse(any(method == "post" for method, _, _ in http.calls))
        payload = [c for c in http.calls if c[0] == "put" and c[2]["data"]][0]
        self.assertEqual(payload[2]["data"], self.source.read_bytes()[12345:274489])

    def test_lost_final_response_queries_saved_session_without_reupload(self):
        self.source.write_bytes(b"a" * 100)
        first = Transport([Response(200, headers={"Location": SESSION}), Response(308),
                           TimeoutError("lost final response " + SESSION)])
        with self.assertRaises(Retry) as caught:
            self.upload(first)
        self.assertNotIn("SECRET_SESSION", str(caught.exception))
        self.assertEqual(self.db.upload("job-1:vod")["state"], "uploading")
        second = Transport([Response(201, {"id": VIDEO_ID})])
        self.assertEqual(self.upload(second)[0], VIDEO_ID)
        self.assertFalse(any(method == "post" for method, _, _ in second.calls))
        self.assertTrue(all(not kwargs.get("data") for method, _, kwargs in second.calls if method == "put"))

    def test_expired_session_blocks_automatic_new_upload(self):
        self.existing_session()
        first = Transport([Response(404)])
        with self.assertRaisesRegex(Blocked, "expired"):
            self.upload(first)
        self.assertEqual(self.db.upload("job-1:vod")["state"], "expired")
        second = Transport()
        with self.assertRaisesRegex(Blocked, "reconciliation"):
            self.upload(second)
        self.assertFalse(any(method in ("put", "post") for method, _, _ in second.calls))

    def test_changed_file_is_never_sent_under_old_upload_id(self):
        self.existing_session()
        self.source.write_bytes(b"changed")
        http = Transport()
        with self.assertRaisesRegex(Blocked, "source changed"):
            self.upload(http)
        self.assertFalse(any(method in ("put", "post") for method, _, _ in http.calls))

    def test_changed_target_channel_cannot_reuse_persisted_session(self):
        self.existing_session()
        http = Transport(channel="UC_OTHER_CHANNEL")
        with self.assertRaisesRegex(Blocked, "different YouTube channel"):
            self.upload(http, youtube_channel_id="UC_OTHER_CHANNEL")
        self.assertFalse(any(method in ("put", "post") for method, _, _ in http.calls))

    def test_legacy_unbound_upload_requires_reconciliation(self):
        self.db.save_upload("job-1:vod", SESSION, VIDEO_ID, self.source.stat().st_size, sha256(self.source), "uploaded")
        http = Transport()
        with self.assertRaisesRegex(Blocked, "no channel binding"):
            self.upload(http)
        self.assertFalse(any(method in ("put", "post") for method, _, _ in http.calls))

    def test_sqlite_restart_preserves_session_and_channel_binding(self):
        self.source.write_bytes(b"sqlite-video")
        self.db = DB(self.root / "state")
        first = Transport([Response(200, headers={"Location": SESSION}), Response(308), TimeoutError("disconnect")])
        with self.assertRaises(Retry):
            self.upload(first)
        self.db = DB(self.root / "state")
        self.assertEqual(self.db.setting("youtube_upload_channel:job-1:vod"), CHANNEL_ID)
        self.assertEqual(self.db.upload("job-1:vod")["uri"], SESSION)
        second = Transport([Response(201, {"id": VIDEO_ID})])
        self.assertEqual(self.upload(second)[0], VIDEO_ID)
        self.assertFalse(any(method == "post" for method, _, _ in second.calls))

    def test_channel_mismatch_and_unset_audience_prevent_upload(self):
        wrong = Transport(channel="UC_WRONG_CHANNEL")
        with self.assertRaisesRegex(Blocked, "does not match"):
            self.upload(wrong)
        self.assertFalse(self.db.rows)
        http = Transport()
        with self.assertRaisesRegex(Blocked, "made_for_kids"):
            self.upload(http, youtube_made_for_kids=None)
        self.assertFalse(any(method == "post" for method, _, _ in http.calls))

    def test_missing_target_channel_is_not_guessed(self):
        http = Transport()
        with self.assertRaisesRegex(Blocked, "youtube_channel_id"):
            self.upload(http, youtube_channel_id="")
        self.assertEqual(http.calls, [])

    def test_handle_is_resolved_separately_and_matches_explicit_channel(self):
        http = Transport()
        client = youtube.YouTube(dict(self.cfg, youtube_channel_handle="imjanto"), self.db, http=http)
        self.assertEqual(client.ensure_channel()["id"], CHANNEL_ID)
        client.ensure_channel()
        self.assertEqual(len(http.calls), 2)
        self.assertEqual(http.calls[0][2]["params"], {"part": "id,snippet", "mine": "true"})
        self.assertEqual(http.calls[1][2]["params"], {"part": "id", "forHandle": "@imjanto"})

    def test_wrong_or_missing_handle_channel_blocks_before_upload(self):
        wrong = Transport(handle_channel="UC_OTHER_CHANNEL")
        with self.assertRaisesRegex(Blocked, "youtube_channel_handle"):
            self.upload(wrong, youtube_channel_handle="@imjanto")
        self.assertFalse(any(method == "post" for method, _, _ in wrong.calls))
        missing = Transport(handle_response=Response(200, {"items": []}))
        with self.assertRaisesRegex(Blocked, "did not resolve"):
            self.upload(missing, youtube_channel_handle="@imjanto")
        self.assertFalse(self.db.rows)

    def test_empty_handle_has_no_extra_lookup_and_cached_handle_change_is_checked(self):
        http = Transport()
        client = youtube.YouTube(dict(self.cfg, youtube_channel_handle=""), self.db, http=http)
        client.ensure_channel()
        self.assertEqual(len(http.calls), 1)
        client.cfg["youtube_channel_handle"] = "@someone_else"
        http.handle_channel_id = "UC_OTHER_CHANNEL"
        with self.assertRaisesRegex(Blocked, "youtube_channel_handle"):
            client.ensure_channel()
        self.assertEqual(len(http.calls), 3)

    def _mock_authorize(self, http, **overrides):
        if importlib.util.find_spec("google_auth_oauthlib") is None:
            self.skipTest("Google OAuth SDK is not installed; no package download in offline QA")
        client_file = self.root / "client_secret.json"
        client_file.write_text("{}", encoding="utf-8")
        cfg = dict(self.cfg, youtube_client_secrets=str(client_file), youtube_channel_handle="@imjanto")
        cfg.update(overrides)
        credentials = SimpleNamespace(refresh_token="test-refresh", to_json=lambda: '{"token":"validated-new-token"}')
        flow = SimpleNamespace(run_local_server=lambda **kwargs: credentials)
        with patch("google_auth_oauthlib.flow.InstalledAppFlow.from_client_secrets_file", return_value=flow), \
             patch("google.auth.transport.requests.AuthorizedSession", return_value=http):
            return youtube.authorize(cfg)

    def test_authorize_checks_handle_before_replacing_existing_token(self):
        token = Path(self.cfg["youtube_token"])
        token.write_text("existing-token-do-not-overwrite", encoding="utf-8")
        http = Transport(channel="UC_WRONG_SELECTED_ACCOUNT", handle_channel=CHANNEL_ID)
        with self.assertRaisesRegex(Blocked, "youtube_channel_handle"):
            self._mock_authorize(http, youtube_channel_id="")
        self.assertEqual(token.read_text(encoding="utf-8"), "existing-token-do-not-overwrite")
        self.assertTrue(http.closed)
        self.assertTrue(all(method == "get" for method, _, _ in http.calls))

    def test_authorize_resolves_unknown_id_from_matching_handle(self):
        token = Path(self.cfg["youtube_token"])
        token.write_text("old-token", encoding="utf-8")
        http = Transport()
        channel = self._mock_authorize(http, youtube_channel_id="")
        self.assertEqual(channel["id"], CHANNEL_ID)
        self.assertEqual(json.loads(token.read_text(encoding="utf-8"))["token"], "validated-new-token")
        self.assertTrue(http.closed)
        self.assertEqual(len(http.calls), 2)

    def test_authorize_bad_explicit_id_or_handle_lookup_failure_preserves_token(self):
        token = Path(self.cfg["youtube_token"])
        token.write_text("keep-token", encoding="utf-8")
        wrong_id = Transport()
        with self.assertRaisesRegex(Blocked, "youtube_channel_id"):
            self._mock_authorize(wrong_id, youtube_channel_id="UC_WRONG_CONFIG")
        self.assertEqual(token.read_text(encoding="utf-8"), "keep-token")
        self.assertTrue(wrong_id.closed)
        quota = Transport(handle_response=Response(403, {"error": {"errors": [{"reason": "quotaExceeded"}]}}))
        with self.assertRaises(Retry):
            self._mock_authorize(quota)
        self.assertEqual(token.read_text(encoding="utf-8"), "keep-token")
        self.assertTrue(quota.closed)

    def test_handle_hint_never_replaces_required_upload_channel_id(self):
        http = Transport()
        with self.assertRaisesRegex(Blocked, "youtube_channel_id"):
            self.upload(http, youtube_channel_id="", youtube_channel_handle="@imjanto")
        self.assertEqual(http.calls, [])

    def test_untrusted_upload_url_never_receives_credentials(self):
        for address in ("https://attacker.example/upload/a", "http://www.googleapis.com/upload/a",
                        "https://user@www.googleapis.com/upload/a", "https://www.googleapis.com:9999/upload/a",
                        "https://www.googleapis.com/upload/a#fragment"):
            with self.subTest(address=address):
                self.db = MemoryDB()
                http = Transport([Response(200, headers={"Location": address})])
                with self.assertRaisesRegex(Blocked, "session address"):
                    self.upload(http)
                self.assertFalse(any(method == "put" for method, _, _ in http.calls))

    def test_quota_rejection_is_retryable_and_has_long_delay(self):
        denied = Response(403, {"error": {"errors": [{"reason": "quotaExceeded"}]}})
        http = Transport([denied])
        with self.assertRaises(Retry) as caught:
            self.upload(http)
        self.assertGreaterEqual(caught.exception.retry_after, 3600)
        self.assertEqual(self.db.upload("job-1:vod")["state"], "init_rejected")
        self.source.write_bytes(self.source.read_bytes())  # Content unchanged, mtime can change between attempts.
        later = Transport([Response(200, headers={"Location": SESSION}), Response(201, {"id": VIDEO_ID})])
        self.assertEqual(self.upload(later)[0], VIDEO_ID)

    def test_ambiguous_initialization_does_not_issue_second_post(self):
        first = Transport([TimeoutError("ambiguous init " + SESSION)])
        with self.assertRaises(Retry):
            self.upload(first)
        self.assertEqual(self.db.upload("job-1:vod")["state"], "initializing")
        second = Transport()
        with self.assertRaisesRegex(Blocked, "initialization outcome"):
            self.upload(second)
        self.assertFalse(any(method == "post" for method, _, _ in second.calls))

    def test_pause_before_initial_post_is_resumable_without_an_unknown_outcome(self):
        self.source.write_bytes(b"v" * 100)
        client_http = Transport()
        client = youtube.YouTube(self.cfg, self.db, http=client_http)
        original = self.db.save_upload

        def pause_after_marker(uid, uri, video_id, size, sha, state):
            original(uid, uri, video_id, size, sha, state)
            if state == "initializing":
                self.db.setting("runtime_control", {"paused": True, "revision": 1, "updated_at": 1000})

        with patch.object(self.db, "save_upload", side_effect=pause_after_marker):
            with self.assertRaises(Paused):
                client.upload("job-1:vod", self.source, "FiveM RP", "Türkçe açıklama", "private")
        self.assertEqual(self.db.upload("job-1:vod")["state"], "init_not_sent")
        self.assertFalse(any(method == "post" for method, _, _ in client_http.calls))
        self.db.setting("runtime_control", {"paused": False, "revision": 2, "updated_at": 1001})
        resumed = Transport([Response(200, headers={"Location": SESSION}), Response(308),
                             Response(201, {"id": VIDEO_ID})])
        self.assertEqual(self.upload(resumed)[0], VIDEO_ID)
        self.assertEqual(len([call for call in resumed.calls if call[0] == "post"]), 1)
        self.assertEqual(self.db.upload("job-1:vod")["state"], "uploaded")

    def test_pause_from_inside_transport_keeps_ambiguous_initialization_marker(self):
        first = Transport([Paused("Transport stopped after an unknown amount of work")])
        with self.assertRaises(Paused):
            self.upload(first)
        self.assertEqual(self.db.upload("job-1:vod")["state"], "initializing")
        self.assertEqual(len([call for call in first.calls if call[0] == "post"]), 1)
        second = Transport()
        with self.assertRaisesRegex(Blocked, "initialization outcome"):
            self.upload(second)
        self.assertFalse(any(method == "post" for method, _, _ in second.calls))

    def test_metadata_changes_cannot_reuse_a_saved_session_or_completed_video(self):
        for state, video_id in (("uploading", None), ("uploaded", VIDEO_ID)):
            for field, value in (("title", "Changed"), ("description", "Changed"), ("privacy", "public"),
                                 ("youtube_made_for_kids", True), ("youtube_category_id", "24")):
                with self.subTest(state=state, field=field):
                    self.db = MemoryDB()
                    self.existing_session(state, video_id)
                    cfg = dict(self.cfg)
                    args = {"title": "FiveM RP", "description": "Türkçe açıklama", "privacy": "private"}
                    if field in args:
                        args[field] = value
                    else:
                        cfg[field] = value
                    http = Transport()
                    client = youtube.YouTube(cfg, self.db, http=http)
                    with self.assertRaisesRegex(Blocked, "changed"):
                        client.upload("job-1:vod", self.source, **args)
                    self.assertFalse(any(method in ("post", "put") for method, _, _ in http.calls))

    def test_legacy_channel_bound_upload_without_metadata_requires_reconciliation(self):
        self.existing_session()
        del self.db.settings["youtube_upload_metadata:job-1:vod"]
        http = Transport()
        with self.assertRaisesRegex(Blocked, "no metadata binding"):
            self.upload(http)
        self.assertFalse(any(method in ("post", "put") for method, _, _ in http.calls))

    def test_corrupt_boolean_metadata_version_is_not_accepted(self):
        self.existing_session()
        self.db.settings["youtube_upload_metadata:job-1:vod"]["version"] = True
        http = Transport()
        with self.assertRaisesRegex(Blocked, "metadata binding is invalid"):
            self.upload(http)
        self.assertFalse(any(method in ("post", "put") for method, _, _ in http.calls))

    def test_thumbnail_uses_detected_mime_and_requires_confirmation(self):
        for kind, extension, mime in (("PNG", ".png", "image/png"), ("JPEG", ".jpg", "image/jpeg")):
            with self.subTest(kind=kind):
                path = self.root / ("selected" + extension)
                Image.new("RGB", (32, 18), "navy").save(path, format=kind)
                http = Transport([Response(200, {"items": [{"default": {"url": "https://i.ytimg.com/fixture.jpg"}}]})])
                client = youtube.YouTube(self.cfg, self.db, http=http)
                receipt = client.thumbnail(VIDEO_ID, path)
                call = [c for c in http.calls if c[0] == "post"][0]
                self.assertEqual(call[2]["headers"]["Content-Type"], mime)
                self.assertEqual(call[2]["data"], path.read_bytes())
                self.assertEqual(receipt, {"state": "applied", "sha256": sha256(path), "mime": mime})
                incomplete = Transport([Response(200, {})])
                client = youtube.YouTube(self.cfg, self.db, http=incomplete)
                with self.assertRaisesRegex(Retry, "cover response incomplete"):
                    client.thumbnail(VIDEO_ID, path)

    def test_invalid_cover_is_rejected_before_thumbnail_request(self):
        path = self.root / "broken.jpg"
        path.write_bytes(b"not an image")
        http = Transport()
        client = youtube.YouTube(self.cfg, self.db, http=http)
        with self.assertRaises(Blocked):
            client.thumbnail(VIDEO_ID, path)
        self.assertFalse(any(method == "post" for method, _, _ in http.calls))

    def test_channel_verification_timestamp_is_saved_only_after_handle_matches(self):
        http = Transport()
        client = youtube.YouTube(dict(self.cfg, youtube_channel_handle="@imjanto"), self.db, http=http)
        with patch("vod.youtube.time.time", return_value=1234):
            client.channel()
        self.assertEqual(self.db.setting("youtube_connection"), {
            "channel_id": CHANNEL_ID, "channel_title": "RP channel", "channel_handle": "@imjanto", "verified_at": 1234})
        wrong = Transport(handle_channel="UC_WRONG")
        client = youtube.YouTube(dict(self.cfg, youtube_channel_handle="@imjanto"), self.db, http=wrong)
        with self.assertRaises(Blocked):
            client.channel()
        self.assertEqual(self.db.setting("youtube_connection")["verified_at"], 1234)

    def test_no_progress_and_all_bytes_pending_do_not_loop(self):
        self.existing_session()
        http = Transport([Response(308), Response(308)])
        with self.assertRaisesRegex(Retry, "no new bytes"):
            self.upload(http)
        self.assertEqual(len([c for c in http.calls if c[0] == "put"]), 2)
        all_received = Transport([Response(308, headers={"Range": f"bytes=0-{self.source.stat().st_size - 1}"})])
        with self.assertRaisesRegex(Retry, "waiting for YouTube completion"):
            self.upload(all_received)
        self.assertEqual(len([c for c in all_received.calls if c[0] == "put"]), 1)

    def test_inconsistent_acknowledgement_is_blocked(self):
        self.existing_session()
        http = Transport([Response(308), Response(308, headers={"Range": "bytes=0-999999999"})])
        with self.assertRaisesRegex(Blocked, "inconsistent"):
            self.upload(http)

    def test_retry_after_on_308_is_honored(self):
        self.existing_session()
        http = Transport([Response(308, headers={"Retry-After": "120"})])
        with self.assertRaises(Retry) as caught:
            self.upload(http)
        self.assertEqual(caught.exception.retry_after, 120)
        self.assertEqual(len([c for c in http.calls if c[0] == "put"]), 1)

    def test_metadata_has_explicit_privacy_audience_and_utf8_byte_bound(self):
        self.source.write_bytes(b"test")
        http = Transport([Response(200, headers={"Location": SESSION}), Response(201, {"id": VIDEO_ID})])
        client = youtube.YouTube(self.cfg, self.db, http=http)
        client.upload("job-1:vod", self.source, "<" + "ş" * 120 + ">", "ş" * 5000, "unlisted")
        request = next(c[2] for c in http.calls if c[0] == "post")
        self.assertEqual(request["json"]["status"], {"privacyStatus": "unlisted", "selfDeclaredMadeForKids": False})
        self.assertEqual(len(request["json"]["snippet"]["title"]), 100)
        self.assertLessEqual(len(request["json"]["snippet"]["description"].encode("utf-8")), 4900)

    def test_invalid_chunk_alignment_is_rejected(self):
        with self.assertRaisesRegex(Blocked, "multiple of 256"):
            self.upload(Transport(), youtube_chunk_bytes=1000)

    def test_processing_status_does_not_claim_publication(self):
        payload = {"items": [{"id": VIDEO_ID, "snippet": {"channelId": CHANNEL_ID},
                               "status": {"uploadStatus": "processed", "privacyStatus": "private"},
                               "processingDetails": {"processingStatus": "succeeded"}}]}
        http = Transport([Response(200, payload)])
        client = youtube.YouTube(self.cfg, self.db, http=http)
        result = client.processing(VIDEO_ID)
        self.assertEqual(result["state"], "processed")
        self.assertEqual(result["privacy"], "private")
        self.assertNotIn("published", result)

    def test_processing_rejection_and_progress(self):
        rejected = {"items": [{"id": VIDEO_ID, "status": {"uploadStatus": "rejected", "rejectionReason": "length"}}]}
        progressing = {"items": [{"id": VIDEO_ID, "status": {"uploadStatus": "uploaded"}, "processingDetails": {
            "processingStatus": "processing", "processingProgress": {"partsTotal": "10", "partsProcessed": "3"}}}]}
        client = youtube.YouTube(self.cfg, self.db, http=Transport([Response(200, rejected), Response(200, progressing)]))
        self.assertEqual(client.processing(VIDEO_ID)["state"], "rejected")
        result = client.processing(VIDEO_ID)
        self.assertEqual(result["state"], "processing")
        self.assertEqual(result["progress_percent"], 30)

    def test_credentials_refresh_is_saved_atomically(self):
        class Credentials:
            value = '{"token": "refreshed"}'
            def to_json(self):
                return self.value
        client = youtube.YouTube(self.cfg, self.db, http=Transport())
        client.credentials = Credentials()
        client._saved_credentials = '{"token": "old"}'
        client.channel()
        target = Path(self.cfg["youtube_token"])
        self.assertEqual(json.loads(target.read_text())["token"], "refreshed")
        self.assertEqual(list(self.root.glob("token.json.*.tmp")), [])

    def test_revoked_refresh_token_is_blocked_not_retried_forever(self):
        class Revoked(Exception):
            retryable = False
        class BrokenAuth(Transport):
            def get(self, *args, **kwargs):
                raise Revoked("invalid_grant with secret")
        client = youtube.YouTube(self.cfg, self.db, http=BrokenAuth())
        with patch.object(youtube, "AUTH_ERRORS", (Revoked,)):
            with self.assertRaisesRegex(Blocked, "revoked") as caught:
                client.channel()
        self.assertNotIn("secret", str(caught.exception))

    def test_http_error_classification(self):
        for status in (408, 429, 500, 502, 503, 504):
            with self.subTest(status=status):
                with self.assertRaises(Retry):
                    youtube.check(Response(status))
        for status in (400, 401, 403, 404):
            with self.subTest(status=status):
                with self.assertRaises(Blocked):
                    youtube.check(Response(status))
        with self.assertRaises(Retry) as caught:
            youtube.check(Response(429, headers={"Retry-After": "72"}))
        self.assertEqual(caught.exception.retry_after, 72)

    def test_range_parser_handles_empty_and_malformed_values(self):
        self.assertEqual(youtube.offset(Response(308)), 0)
        self.assertEqual(youtube.offset(Response(308, headers={"Range": "bytes=0-123"})), 124)
        for value in ("bytes=1-50", "bytes=0--1", "bytes=0-10,20-30", "0-100", ""):
            with self.subTest(value=value):
                with self.assertRaises(Blocked):
                    youtube.offset(Response(308, headers={"Range": value}))


if __name__ == "__main__":
    unittest.main()
