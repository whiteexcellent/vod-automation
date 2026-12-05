"""Offline policy tests use isolated guard instances; no external traffic is sent."""
import json
import shutil
import socket
import sys
import tempfile
import threading
import unittest
from pathlib import Path
from types import SimpleNamespace

from tools.offline_check import BOOTSTRAP_ENV, LOG_ENV, OfflineGuard, OfflineViolation, _literal_loopback, read_violations


class OfflineGuardTests(unittest.TestCase):
    def test_only_literal_loopback_is_an_allowed_network_address(self):
        for address in ("127.0.0.1", "127.2.3.4", "::1", "::ffff:127.0.0.1"):
            with self.subTest(address=address):
                self.assertIsNotNone(_literal_loopback(address))
        for address in ("0.0.0.0", "::", "192.168.1.2", "198.51.100.2", "localhost",
                        "127.0.0.1.evil.invalid", "::ffff:198.51.100.2", "::1%eth0", None):
            with self.subTest(address=address):
                self.assertIsNone(_literal_loopback(address))

    def test_external_socket_and_dns_events_are_denied_and_recorded_without_urls(self):
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary) / "denials.jsonl"
            guard = OfflineGuard(path)
            sock = SimpleNamespace(family=socket.AF_INET)
            operations = [
                ("socket.connect", (sock, ("198.51.100.1", 443))),
                ("socket.sendto", (sock, ("198.51.100.1", 9))),
                ("socket.bind", (sock, ("0.0.0.0", 0))),
                ("socket.getaddrinfo", ("secret-token.example.invalid", 443, 0, 0, 0)),
            ]
            for event, args in operations:
                with self.subTest(event=event), self.assertRaises(OfflineViolation):
                    guard.audit(event, args)
            recorded = read_violations(path)
            self.assertEqual(len(recorded), 4)
            self.assertNotIn("secret-token", path.read_text())
            self.assertTrue(all(row["reason"] for row in recorded))

    def test_catching_a_denial_cannot_remove_it_from_the_report(self):
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary) / "denials.jsonl"
            guard = OfflineGuard(path)
            try:
                guard.audit("socket.getaddrinfo", ("offline.invalid", 443))
            except PermissionError:
                pass
            self.assertEqual(len(read_violations(path)), 1)

    def test_loopback_http_style_socket_work_still_functions(self):
        errors = []
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as server:
            server.bind(("127.0.0.1", 0))
            server.listen(1)
            server.settimeout(3)
            def echo():
                try:
                    connection, _ = server.accept()
                    with connection:
                        connection.settimeout(3)
                        connection.sendall(connection.recv(64))
                except Exception as exc:
                    errors.append(exc)
            thread = threading.Thread(target=echo)
            thread.start()
            try:
                with socket.create_connection(("localhost", server.getsockname()[1]), timeout=3) as client:
                    client.sendall(b"offline loopback")
                    self.assertEqual(client.recv(64), b"offline loopback")
            finally:
                thread.join(4)
        self.assertFalse(thread.is_alive())
        self.assertEqual(errors, [])

    def test_python_children_cannot_disable_the_inherited_bootstrap(self):
        guard = OfflineGuard()
        for flag in ("-I", "-E", "-S", "-IS", "-sE"):
            with self.subTest(flag=flag), self.assertRaisesRegex(OfflineViolation, "bootstrap"):
                guard.audit("subprocess.Popen", (sys.executable, [sys.executable, flag, "-c", "pass"], None, None))

    def test_direct_posix_spawn_requires_the_same_protected_child_environment(self):
        guard = OfflineGuard(log_path="offline-log.jsonl", bootstrap="offline-bootstrap")
        environment = {LOG_ENV: "offline-log.jsonl", BOOTSTRAP_ENV: "offline-bootstrap",
                       "PYTHONPATH": "offline-bootstrap"}
        guard.audit("os.posix_spawn", (sys.executable, [sys.executable, "-c", "pass"], environment))
        self.assertEqual(guard.violations, [])
        # Rejected probes use memory-only instances, so the real runner's log
        # contains only unexpected operations during test execution.
        with self.assertRaisesRegex(OfflineViolation, "unguarded Python"):
            OfflineGuard(bootstrap="offline-bootstrap").audit(
                "os.posix_spawn", (sys.executable, [sys.executable, "-c", "pass"], {}))
        with self.assertRaisesRegex(OfflineViolation, "bootstrap"):
            OfflineGuard().audit("os.posix_spawn", (sys.executable, [sys.executable, "-I", "-c", "pass"], environment))
        with self.assertRaisesRegex(OfflineViolation, "unapproved subprocess"):
            OfflineGuard().audit("os.posix_spawn", ("curl", ["curl", "--version"], environment))

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg not installed")
    def test_local_synthetic_and_guarded_media_inputs_are_allowed(self):
        guard = OfflineGuard()
        commands = [
            ["ffmpeg", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=60000/1001", "-t", "1", "fixture.mp4"],
            ["ffmpeg", "-protocol_whitelist", "file,pipe", "-i", "fixture.mp4", "-f", "framemd5", "-"],
            ["ffprobe", "-protocol_whitelist", "file,pipe", "-of", "json", "fixture.mp4"],
        ]
        for command in commands:
            with self.subTest(command=command[0]):
                guard.audit("subprocess.Popen", (None, command, None, None))
        self.assertEqual(guard.violations, [])

    @unittest.skipUnless(shutil.which("ffmpeg"), "FFmpeg not installed")
    def test_media_network_inputs_outputs_and_unguarded_inputs_are_rejected(self):
        commands = [
            ["ffmpeg", "-i", "https://offline.invalid/video.mp4", "fixture.mp4"],
            ["ffmpeg", "-protocol_whitelist", "file,pipe,http", "-i", "fixture.mp4", "out.mp4"],
            ["ffmpeg", "-i", "fixture.mp4", "out.mp4"],
            ["ffmpeg", "-f", "lavfi", "-i", "testsrc2=size=16x16", "rtmp://offline.invalid/live"],
            ["ffmpeg", "-f", "lavfi", "-i", "movie=https://offline.invalid/media", "out.mp4"],
            ["ffmpeg", "-protocol_whitelist", "file,pipe", "-i", r"\\remote\share\file.mp4", "out.mp4"],
        ]
        for command in commands:
            with self.subTest(command=command), self.assertRaises(OfflineViolation):
                OfflineGuard().audit("subprocess.Popen", (None, command, None, None))

    def test_unknown_process_launch_and_corrupt_report_are_not_accepted(self):
        guard = OfflineGuard()
        with self.assertRaises(OfflineViolation):
            guard.audit("os.system", ("ignored command",))
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary) / "invalid.jsonl"
            path.write_text(json.dumps({"unexpected": "shape"}) + "\n")
            with self.assertRaises(ValueError):
                read_violations(path)


if __name__ == "__main__":
    unittest.main()
