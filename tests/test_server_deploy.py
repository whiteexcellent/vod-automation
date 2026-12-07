"""Offline validation tests for Linux server deployment assets."""

import json
import unittest
from pathlib import Path

from vod import config as vod_config

ROOT = Path(__file__).resolve().parents[1]


class ServerDeployTests(unittest.TestCase):
    def test_server_example_config_loads_and_keeps_safe_defaults(self):
        cfg_path = ROOT / "config.server.example.json"
        self.assertTrue(cfg_path.is_file())
        raw = json.loads(cfg_path.read_text(encoding="utf-8"))
        self.assertEqual(raw["bind"], "0.0.0.0")
        self.assertEqual(raw["privacy"], "private")
        self.assertEqual(raw["shorts_privacy"], "private")
        self.assertTrue(raw["dry_run"])
        self.assertTrue(raw["automation_paused"])
        self.assertEqual(raw["video_reencode_policy"], "preserve")
        for key in ("kick_client_id", "kick_client_secret", "admin_token", "agent_token", "obs_password"):
            self.assertEqual(raw[key], "")
        loaded = vod_config.load(cfg_path)
        self.assertEqual(loaded["bind"], "0.0.0.0")
        self.assertEqual(loaded["privacy"], "private")
        self.assertTrue(loaded["dry_run"])
        self.assertTrue(loaded["automation_paused"])

    def test_dockerignore_excludes_secrets_data_venvs_and_media(self):
        lines = {
            line.strip()
            for line in (ROOT / ".dockerignore").read_text(encoding="utf-8").splitlines()
            if line.strip() and not line.strip().startswith("#")
        }
        expected = {
            ".git", ".venv", "data*", "node_modules", "*.sqlite", "*.sqlite-*",
            "config.json", "config.sample.json", "config.agent.json", "config.server.json",
            "client_secret*.json", "token*.json", "*.mp4", "*.mkv", "*.ts", "*.part", "*.log",
        }
        for item in expected:
            self.assertIn(item, lines)

    def test_dockerfile_is_non_root_with_ffmpeg_optional_ai_and_healthcheck(self):
        text = (ROOT / "Dockerfile").read_text(encoding="utf-8")
        self.assertIn("FROM python:3.12-slim", text)
        self.assertIn("ffmpeg", text)
        self.assertIn("ARG INSTALL_AI=0", text)
        self.assertIn("requirements-ai.txt", text)
        self.assertIn("USER vod", text)
        self.assertIn("HEALTHCHECK", text)
        self.assertIn("127.0.0.1:8787/health", text)
        self.assertIn('CMD ["python", "-u", "-m", "vod.app", "--config", "/app/config/config.json", "serve"]', text)

    def test_docker_compose_binds_loopback_and_enforces_no_new_privileges(self):
        text = (ROOT / "docker-compose.yml").read_text(encoding="utf-8")
        self.assertIn("127.0.0.1:8787:8787", text)
        self.assertNotIn('"8787:8787"', text)
        self.assertIn("./data:/app/data", text)
        self.assertIn("./config:/app/config:ro", text)
        self.assertIn("restart: unless-stopped", text)
        self.assertIn("no-new-privileges:true", text)

    def test_systemd_unit_is_hardened(self):
        text = (ROOT / "deploy" / "vod-automation.service").read_text(encoding="utf-8")
        for directive in (
            "User=vod",
            "NoNewPrivileges=true",
            "PrivateTmp=true",
            "ProtectSystem=strict",
            "ReadWritePaths=/opt/vod-automation/data",
            "vod.app --config /opt/vod-automation/config.json serve",
        ):
            self.assertIn(directive, text)

    def test_server_deploy_docs_cover_docker_systemd_tls_and_desktop(self):
        text = (ROOT / "docs" / "SERVER_DEPLOY.md").read_text(encoding="utf-8")
        for term in ("Docker", "systemd", "Caddy", "Nginx", "public_origin", "Windows Masaüstü"):
            self.assertIn(term, text)


if __name__ == "__main__":
    unittest.main()
