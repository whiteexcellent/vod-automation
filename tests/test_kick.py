import base64
import json
import tempfile
import time
import unittest
from datetime import datetime, timezone
from pathlib import Path
from unittest.mock import Mock

import requests

from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding, rsa

from vod.config import DEFAULTS, validate
from vod.db import DB
from vod.errors import Blocked, Retry
from vod.kick import Kick


class Reply:
    def __init__(self, payload, status=200):
        self.payload, self.status_code = payload, status

    def json(self):
        return self.payload


class KickTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.db = DB(self.tmp.name)
        self.cfg = dict(DEFAULTS, broadcaster_id=77, channel_slug="rp")
        self.http = Mock()
        self.kick = Kick(self.cfg, self.db, self.http)
        self.kick.token = "test-token"
        self.kick.expires = time.time() + 300
        self.start = datetime.fromtimestamp(time.time() - 3600, timezone.utc).isoformat()
        self.end = datetime.now(timezone.utc).isoformat()
        self.payload = {"broadcaster": {"user_id": 77, "channel_slug": "rp"},
                        "is_live": False, "started_at": self.start,
                        "ended_at": self.end, "title": "Türkçe RP"}

    def signed(self, body=None, stamp=None):
        key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
        self.kick.key = key.public_key()
        self.kick.key_at = self.kick.key_refresh_at = time.time()
        stamp = stamp or datetime.now(timezone.utc).isoformat()
        body = body or json.dumps(self.payload).encode()
        message = ("mid." + stamp + ".").encode() + body
        headers = {"Kick-Event-Type": "livestream.status.updated", "Kick-Event-Version": "1",
                   "Kick-Event-Message-Id": "mid", "Kick-Event-Message-Timestamp": stamp,
                   "Kick-Event-Signature": base64.b64encode(key.sign(message, padding.PKCS1v15(), hashes.SHA256())).decode()}
        return headers, body

    def test_signed_webhook_is_verified_and_replayed_event_deduplicated(self):
        headers, body = self.signed()
        mid = self.kick.verify(headers, body)
        a = self.kick.accept(mid, json.loads(body))
        b = self.kick.accept(mid, json.loads(body))
        self.assertEqual(a, b)
        self.assertEqual(len(self.db.streams()), 1)
        self.http.get.assert_not_called()

    def test_modified_or_stale_payload_rejected(self):
        headers, body = self.signed()
        with self.assertRaises(ValueError):
            self.kick.verify(headers, body + b" ")
        stamp = datetime.fromtimestamp(time.time() - 1000, timezone.utc).isoformat()
        headers, body = self.signed(stamp=stamp)
        with self.assertRaises(ValueError):
            self.kick.verify(headers, body)

    def test_wrong_broadcaster_and_event_version_rejected(self):
        bad = dict(self.payload, broadcaster={"user_id": 99, "channel_slug": "rp"})
        with self.assertRaises(ValueError):
            self.kick.accept("x", bad)
        headers, body = self.signed()
        headers["Kick-Event-Version"] = "2"
        with self.assertRaises(ValueError):
            self.kick.verify(headers, body)

    def test_key_rotation_refreshes_hosted_key(self):
        headers, body = self.signed()
        valid = self.kick.key
        self.kick.key = rsa.generate_private_key(public_exponent=65537, key_size=2048).public_key()
        self.kick.key_refresh_at = time.time() - 120
        pem = valid.public_bytes(serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo).decode()
        self.http.get.return_value = Reply({"data": {"public_key": pem}})
        self.assertEqual(self.kick.verify(headers, body), "mid")
        self.assertEqual(self.http.get.call_count, 1)

    def test_key_service_timeout_is_retryable(self):
        headers, body = self.signed()
        self.kick.key = None
        self.http.get.side_effect = requests.Timeout()
        with self.assertRaises(Retry):
            self.kick.verify(headers, body)

    def test_late_start_event_does_not_reopen_finished_stream(self):
        self.kick.accept("end", self.payload)
        self.kick.accept("start", dict(self.payload, is_live=True, ended_at=None))
        self.assertIsNotNone(self.db.streams()[0]["ended"])

    def test_api_failure_does_not_count_as_offline(self):
        self.kick.accept("start", dict(self.payload, is_live=True, ended_at=None))
        offline = {"data": [{"broadcaster_user_id": 77, "stream": {"is_live": False}}]}
        self.http.get.side_effect = [Reply(offline), Reply({}, 503), Reply(offline)]
        self.kick.poll()
        with self.assertRaises(Retry):
            self.kick.poll()
        self.kick.poll()
        self.assertIsNone(self.db.streams()[0]["ended"])

    def test_two_confirmed_offline_responses_close_active_stream(self):
        self.kick.accept("start", dict(self.payload, is_live=True, ended_at=None))
        self.http.get.return_value = Reply({"data": [{"broadcaster_user_id": 77, "stream": {"is_live": False}}]})
        self.kick.poll()
        self.kick.poll()
        self.assertIsNotNone(self.db.streams()[0]["ended"])

    def test_existing_subscription_not_created_twice(self):
        self.http.get.return_value = Reply({"data": [{"broadcaster_user_id": 77,
            "event": "livestream.status.updated", "version": 1, "id": "existing"}]})
        self.assertTrue(self.kick.subscribe()["already_subscribed"])
        self.http.post.assert_not_called()

    def test_config_rejects_truthy_string_for_live_upload_switch(self):
        with self.assertRaises(ValueError):
            validate(dict(DEFAULTS, dry_run="false"))
        with self.assertRaises(ValueError):
            validate(dict(DEFAULTS, server_url="http://example.com"))
        with self.assertRaises(ValueError):
            validate(dict(DEFAULTS, minimum_free_gb=float("nan")))


if __name__ == "__main__":
    unittest.main()
