"""Offline tests for DPAPI, Fernet, and env: secret storage and integrations."""

from __future__ import annotations

import contextlib
import io
import json
import os
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from cryptography.fernet import Fernet

from vod import app, config, maintenance, secrets as vod_secrets, youtube
from vod.db import DB
from vod.errors import Blocked


class SecretStorageTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-secrets-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name).resolve()
        self.fernet_key = Fernet.generate_key().decode("ascii")
        self.other_fernet_key = Fernet.generate_key().decode("ascii")

    @unittest.skipUnless(sys.platform == "win32", "DPAPI requires Windows")
    def test_windows_dpapi_roundtrip_and_tamper_rejection(self):
        plain = "synthetic-kick-secret-value-123"
        with patch.dict(os.environ, {"VOD_SECRETS_KEY": ""}):
            protected = vod_secrets.protect_value(plain, scheme="auto")
            self.assertTrue(protected.startswith("dpapi:"))
            self.assertEqual(vod_secrets.describe_value(protected), "dpapi")
            self.assertNotIn(plain, protected)
            self.assertEqual(vod_secrets.unprotect_value(protected), plain)

            # Corrupt a byte inside the base64 ciphertext.
            raw = bytearray(protected.encode("ascii"))
            raw[-4] = ord("A") if raw[-4] != ord("A") else ord("B")
            tampered = raw.decode("ascii")
            with self.assertRaises(Blocked) as ctx:
                vod_secrets.unprotect_value(tampered)
            self.assertNotIn(plain, str(ctx.exception))

    def test_fernet_roundtrip_and_tamper_or_wrong_key_rejection(self):
        plain = "synthetic-obs-password-!@#"
        with patch.dict(os.environ, {"VOD_SECRETS_KEY": self.fernet_key}):
            protected = vod_secrets.protect_value(plain, scheme="fernet")
            self.assertTrue(protected.startswith("fernet:"))
            self.assertEqual(vod_secrets.describe_value(protected), "fernet")
            self.assertNotIn(plain, protected)
            self.assertEqual(vod_secrets.unprotect_value(protected), plain)

            tampered = protected[:-2] + ("AA" if not protected.endswith("AA") else "BB")
            with self.assertRaises(Blocked) as ctx:
                vod_secrets.unprotect_value(tampered)
            self.assertNotIn(plain, str(ctx.exception))

        with patch.dict(os.environ, {"VOD_SECRETS_KEY": self.other_fernet_key}):
            with self.assertRaises(Blocked):
                vod_secrets.unprotect_value(protected)

        with patch.dict(os.environ, {"VOD_SECRETS_KEY": ""}):
            with self.assertRaises(Blocked):
                vod_secrets.unprotect_value(protected)

    def test_env_reference_and_fail_closed_auto_scheme(self):
        self.assertEqual(vod_secrets.describe_value("env:TEST_VOD_SECRET"), "env")
        self.assertEqual(vod_secrets.describe_value(""), "empty")
        self.assertEqual(vod_secrets.describe_value("plain"), "plaintext")
        with patch.dict(os.environ, {"TEST_VOD_SECRET": "resolved-from-env"}):
            self.assertEqual(vod_secrets.unprotect_value("env:TEST_VOD_SECRET"), "resolved-from-env")
        with patch.dict(os.environ, {}, clear=False):
            os.environ.pop("MISSING_VOD_SECRET", None)
            with self.assertRaises(Blocked):
                vod_secrets.unprotect_value("env:MISSING_VOD_SECRET")
        with self.assertRaises(ValueError):
            vod_secrets.unprotect_value("env:BAD-NAME!")

        with patch.object(vod_secrets, "dpapi_available", return_value=False), \
                patch.dict(os.environ, {"VOD_SECRETS_KEY": ""}):
            with self.assertRaises(Blocked):
                vod_secrets.protect_value("secret", scheme="auto")
            with self.assertRaises(Blocked):
                vod_secrets.write_secret_json(self.root / "fail.json", {"a": 1}, scheme="auto")
            self.assertFalse((self.root / "fail.json").exists())

    def test_envelope_file_roundtrip_and_hardlink_symlink_rejection(self):
        target = self.root / "secret.json"
        payload = {"client_secret": "synthetic-value", "refresh_token": "synthetic-refresh"}
        with patch.dict(os.environ, {"VOD_SECRETS_KEY": self.fernet_key}):
            scheme = vod_secrets.write_secret_json(target, payload, scheme="fernet")
            self.assertEqual(scheme, "fernet")
            self.assertEqual(vod_secrets.describe_file(target), "fernet")
            self.assertNotIn("synthetic-value", target.read_text(encoding="utf-8"))
            self.assertEqual(vod_secrets.read_secret_json(target), payload)

            # Malformed envelope must fail closed.
            bad_env = json.loads(target.read_text(encoding="utf-8"))
            bad_env["extra"] = 1
            target.write_text(json.dumps(bad_env), encoding="utf-8")
            self.assertEqual(vod_secrets.describe_file(target), "invalid")
            with self.assertRaises(Blocked):
                vod_secrets.read_secret_json(target)

            # Rewrite cleanly, then reject hardlink.
            vod_secrets.write_secret_json(target, payload, scheme="fernet")
            hardlink = self.root / "secret-hardlink.json"
            os.link(target, hardlink)
            try:
                self.assertEqual(vod_secrets.describe_file(target), "invalid")
                with self.assertRaises(Blocked):
                    vod_secrets.read_secret_json(target)
                with self.assertRaises(Blocked):
                    vod_secrets.write_secret_json(target, payload, scheme="fernet")
            finally:
                hardlink.unlink()

        fake_reparse = SimpleNamespace(st_mode=0o100600, st_nlink=1, st_file_attributes=0x400)
        with patch.object(Path, "lstat", return_value=fake_reparse):
            self.assertEqual(vod_secrets.describe_file(target), "invalid")
            with self.assertRaises(Blocked):
                vod_secrets.read_secret_json(target)

    def test_config_load_unprotects_dpapi_fernet_and_env_secret_keys(self):
        cfg_file = self.root / "config.json"
        with patch.dict(os.environ, {"VOD_SECRETS_KEY": self.fernet_key, "TEST_KICK_SEC": "kick-from-env"}):
            raw_cfg = {
                "data_dir": str(self.root / "data"),
                "kick_client_secret": "env:TEST_KICK_SEC",
                "admin_token": vod_secrets.protect_value("admin-token-0123456789abcdef", scheme="fernet"),
                "obs_password": "plain-obs-password",
            }
            if sys.platform == "win32":
                raw_cfg["agent_token"] = vod_secrets.protect_value("agent-token-0123456789abcdef", scheme="dpapi")
            cfg_file.write_text(json.dumps(raw_cfg), encoding="utf-8")
            loaded = config.load(cfg_file)
            self.assertEqual(loaded["kick_client_secret"], "kick-from-env")
            self.assertEqual(loaded["admin_token"], "admin-token-0123456789abcdef")
            self.assertEqual(loaded["obs_password"], "plain-obs-password")
            if sys.platform == "win32":
                self.assertEqual(loaded["agent_token"], "agent-token-0123456789abcdef")

    def test_youtube_and_youtube_setup_work_with_encrypted_client_and_token_files(self):
        client_file = self.root / "client_secret.json"
        token_file = self.root / "token.json"
        db = DB(self.root / "db")
        cfg = dict(
            config.DEFAULTS,
            data_dir=str(self.root / "db"),
            youtube_client_secrets=str(client_file),
            youtube_token=str(token_file),
            youtube_channel_id="UC_TARGET",
            youtube_channel_handle="@imjanto",
            youtube_made_for_kids=False,
        )
        client_payload = {"installed": {"client_id": "cid", "client_secret": "csec"}}
        token_payload = {
            "refresh_token": "synthetic-refresh",
            "client_id": "cid",
            "client_secret": "csec",
            "token_uri": "https://oauth2.googleapis.com/token",
            "scopes": list(youtube.SCOPES),
        }

        class FakeResp:
            def __init__(self, data):
                self.status_code = 200
                self._data = data

            def json(self):
                return self._data

        class FakeSession:
            def __init__(self, creds=None):
                self.closed = False

            def get(self, url, **kwargs):
                if kwargs.get("params", {}).get("forHandle"):
                    return FakeResp({"items": [{"id": "UC_TARGET"}]})
                return FakeResp({"items": [{"id": "UC_TARGET", "snippet": {"title": "Jantoo"}}]})

            def close(self):
                self.closed = True

        with patch.dict(os.environ, {"VOD_SECRETS_KEY": self.fernet_key}):
            vod_secrets.write_secret_json(client_file, client_payload, scheme="fernet")
            flow_creds = SimpleNamespace(
                refresh_token="synthetic-refresh",
                to_json=lambda: json.dumps(token_payload),
            )
            fake_flow = SimpleNamespace(run_local_server=lambda **kwargs: flow_creds)
            with patch("google_auth_oauthlib.flow.InstalledAppFlow.from_client_config", return_value=fake_flow) as from_cfg, \
                    patch("google.auth.transport.requests.AuthorizedSession", return_value=FakeSession()):
                channel = youtube.authorize(cfg, db=db)
            self.assertEqual(channel["id"], "UC_TARGET")
            from_cfg.assert_called_once()
            self.assertEqual(from_cfg.call_args[0][0], client_payload)
            # Token saved by authorize with encrypted client_secret must remain encrypted on disk.
            self.assertEqual(vod_secrets.describe_file(token_file), "fernet")
            self.assertNotIn("synthetic-refresh", token_file.read_text(encoding="utf-8"))

            setup = app.youtube_setup(cfg, db)
            self.assertTrue(setup["configured"])
            self.assertTrue(setup["ready"])
            self.assertNotIn("synthetic-refresh", json.dumps(setup))

            # YouTube.__init__ and _persist_credentials keep encrypted token encrypted.
            with patch("google.auth.transport.requests.AuthorizedSession", return_value=FakeSession()):
                yt = youtube.YouTube(cfg, db)
                updated_payload = dict(token_payload, refresh_token="refreshed-synthetic-token")
                yt.credentials = SimpleNamespace(to_json=lambda: json.dumps(updated_payload))
                yt._persist_credentials()
            self.assertEqual(vod_secrets.describe_file(token_file), "fernet")
            self.assertEqual(vod_secrets.read_secret_json(token_file)["refresh_token"], "refreshed-synthetic-token")

    def test_secrets_cli_status_set_encrypt_config_and_encrypt_file_never_leak_values(self):
        cfg_file = self.root / "config.json"
        client_file = self.root / "client_secret.json"
        token_file = self.root / "token.json"
        cfg_file.write_text(
            json.dumps({
                "kick_client_secret": "plain-kick-secret",
                "admin_token": "",
                "youtube_client_secrets": str(client_file),
                "youtube_token": str(token_file),
            }),
            encoding="utf-8",
        )
        client_file.write_text(json.dumps({"installed": {"client_secret": "oauth-plain"}}), encoding="utf-8")

        def run_cli(argv, stdin_text=""):
            out = io.StringIO()
            fake_in = io.StringIO(stdin_text)
            fake_in.isatty = lambda: False
            with patch.object(sys, "argv", ["vod.app", "--config", str(cfg_file), *argv]), \
                    patch.object(sys, "stdin", fake_in), \
                    contextlib.redirect_stdout(out):
                app.main()
            return out.getvalue(), json.loads(out.getvalue())

        with patch.dict(os.environ, {"VOD_SECRETS_KEY": self.fernet_key}):
            raw_status, status = run_cli(["secrets", "status"])
            self.assertTrue(status["ok"])
            self.assertEqual(status["config_secrets"]["kick_client_secret"]["scheme"], "plaintext")
            self.assertEqual(status["files"]["youtube_client_secrets"], "plaintext")
            self.assertNotIn("plain-kick-secret", raw_status)

            raw_set, set_res = run_cli(["secrets", "set", "admin_token", "--scheme", "fernet"], "stdin-admin-secret\n")
            self.assertEqual(set_res["scheme"], "fernet")
            self.assertNotIn("stdin-admin-secret", raw_set)

            raw_enc, enc_res = run_cli(["secrets", "encrypt-config", "--scheme", "fernet"])
            self.assertEqual(enc_res["updated"], ["kick_client_secret"])
            self.assertNotIn("plain-kick-secret", raw_enc)

            raw_file, file_res = run_cli(["secrets", "encrypt-file", str(client_file), "--scheme", "fernet"])
            self.assertEqual((file_res["scheme"], file_res["changed"]), ("fernet", True))
            self.assertNotIn("oauth-plain", raw_file)

            _, file_res_again = run_cli(["secrets", "encrypt-file", str(client_file), "--scheme", "fernet"])
            self.assertFalse(file_res_again["changed"])

            loaded = config.load(cfg_file)
            self.assertEqual(loaded["kick_client_secret"], "plain-kick-secret")
            self.assertEqual(loaded["admin_token"], "stdin-admin-secret")

    def test_maintenance_readiness_accepts_encrypted_oauth_client(self):
        client_file = self.root / "client_secret.json"
        payload = {
            "installed": {
                "client_id": "123456.apps.googleusercontent.com",
                "client_secret": "GOCSPX-synthetic-secret",
                "auth_uri": "https://accounts.google.com/o/oauth2/auth",
                "token_uri": "https://oauth2.googleapis.com/token",
            }
        }
        data_dir = self.root / "data"
        data_dir.mkdir(parents=True, exist_ok=True)
        cfg = dict(config.DEFAULTS)
        cfg.update({
            "data_dir": str(data_dir),
            "channel_slug": "jantoo",
            "youtube_client_secrets": str(client_file),
            "youtube_token": str(self.root / "token.json"),
        })
        db = DB(data_dir / "queue.sqlite")
        with patch.dict(os.environ, {"VOD_SECRETS_KEY": self.fernet_key}):
            vod_secrets.write_secret_json(client_file, payload, scheme="fernet")
            report = maintenance.readiness(cfg, db)
            checks = {row["id"]: row for row in report["checks"]}
            self.assertTrue(checks["oauth_client"]["ok"])


if __name__ == "__main__":
    unittest.main()
