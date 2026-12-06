"""A process lock must not write its initial byte through another file's alias."""

import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from vod.locking import WorkerLock


class LockFileIntegrityTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="vod-lock-proof-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name) / "data"
        self.root.mkdir()
        self.outside = Path(self.temp.name) / "outside.bin"
        self.outside.touch()

    def symlink(self, target, link):
        try:
            link.symlink_to(target, target_is_directory=target.is_dir())
        except (OSError, NotImplementedError):
            self.skipTest("This account cannot create symbolic links")

    def test_symlink_never_changes_empty_external_file(self):
        self.symlink(self.outside, self.root / "worker.lock")
        with self.assertRaises(RuntimeError):
            with WorkerLock(self.root):
                self.fail("unsafe lock acquired")
        self.assertEqual(self.outside.read_bytes(), b"")

    def test_hardlink_never_changes_empty_external_file(self):
        os.link(self.outside, self.root / "worker.lock")
        with self.assertRaises(RuntimeError):
            with WorkerLock(self.root):
                self.fail("unsafe lock acquired")
        self.assertEqual(self.outside.read_bytes(), b"")

    def test_linked_ancestor_is_rejected_before_creating_outside_directories(self):
        outside = Path(self.temp.name) / "outside-directory"
        outside.mkdir()
        alias = self.root / "alias"
        self.symlink(outside, alias)
        with self.assertRaises(RuntimeError):
            with WorkerLock(alias / "new-data"):
                self.fail("linked ancestor accepted")
        self.assertEqual(list(outside.iterdir()), [])

    def test_file_replaced_during_open_is_rejected_before_write(self):
        path = self.root / "worker.lock"
        path.touch()
        real_open = os.open

        def substitute(target, flags, mode=0o777, **kwargs):
            if Path(target) == path:
                path.unlink()
                os.link(self.outside, path)
            return real_open(target, flags, mode, **kwargs)

        with mock.patch("vod.locking.os.open", side_effect=substitute):
            with self.assertRaises(RuntimeError):
                with WorkerLock(self.root):
                    self.fail("substituted lock acquired")
        self.assertEqual(self.outside.read_bytes(), b"")

    def test_normal_lock_still_excludes_another_holder_and_releases(self):
        with WorkerLock(self.root):
            with self.assertRaises(RuntimeError):
                with WorkerLock(self.root):
                    self.fail("second worker acquired lock")
        with WorkerLock(self.root):
            pass
        self.assertEqual((self.root / "worker.lock").read_bytes(), b"0")

    def test_directory_cannot_be_used_as_a_lock_file(self):
        (self.root / "worker.lock").mkdir()
        with self.assertRaises(RuntimeError):
            with WorkerLock(self.root):
                self.fail("directory accepted as lock")
