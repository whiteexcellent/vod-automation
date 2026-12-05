"""Watcher tests use real SQLite and mocked, finite archive metadata only."""

import json
import tempfile
import unittest
import uuid
from pathlib import Path
from unittest.mock import patch

from vod import vod_watch
from vod.db import DB
from vod.errors import Blocked, Retry
from vod.locking import WorkerLock


def entry(number, channel="jantoo", **changes):
    video_id = str(uuid.UUID(int=number))
    value = {"id": video_id, "url": f"https://kick.com/{channel}/videos/{video_id}",
             "channel_slug": channel, "title": f"RP {number}"}
    value.update(changes)
    return value


class WatchTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.db = DB(Path(self.temp.name) / "data")
        self.cfg = {"channel_slug": "jantoo", "kick_vod_watch_enabled": True}

    def scan(self, rows, now=100, cfg=None, db=None):
        selected = cfg or self.cfg
        with patch("vod.vod_watch.kick_vod.recent", return_value=rows) as recent:
            result = vod_watch.watch_once(selected, db or self.db, now=now)
        recent.assert_called_once_with(selected, limit=10)
        return result

    def saved(self, channel="jantoo"):
        return self.db.setting(f"kick_vod_watch:{channel}:state")

    def seed(self, *, seen=None, pending=None):
        self.scan([], now=10)
        state = self.saved()
        state["seen"] = [entry(number)["id"] for number in seen or []]
        state["pending"] = [entry(number) for number in pending or []]
        self.db.setting("kick_vod_watch:jantoo:state", state)

    def test_first_success_is_only_baseline_and_restart_queues_only_new_uuid(self):
        first = self.scan([entry(2), entry(1)])
        self.assertEqual(first["state"], "baseline")
        self.assertTrue(first["initialized"])
        self.assertEqual(self.db.list(), [])
        restarted = DB(self.db.root)
        second = self.scan([entry(3), entry(2), entry(1)], now=400, db=restarted)
        self.assertEqual((second["state"], second["last_queued_count"]), ("queued", 1))
        job = restarted.get(restarted.list()[0]["id"])
        self.assertEqual(job["kind"], "kick_vod")
        self.assertEqual(job["fingerprint"], "kick-vod:" + entry(3)["id"])
        self.assertEqual(job["source"], entry(3)["url"])
        third = self.scan([entry(3, title="Edited title"), entry(2)], now=700)
        self.assertEqual((third["state"], third["last_queued_count"]), ("idle", 0))
        self.assertEqual(len(self.db.list()), 1)

    def test_empty_archive_is_a_valid_baseline(self):
        self.assertTrue(self.scan([])["initialized"])
        self.assertEqual(self.scan([entry(1)], now=400)["last_queued_count"], 1)

    def test_existing_manual_job_deduplicates_without_reopening_it(self):
        self.scan([entry(1)])
        item = entry(2)
        jid = self.db.enqueue(item["url"], "kick_vod", "Manual title",
                              fingerprint="kick-vod:" + item["id"])
        self.db.finish(jid, "completed")
        result = self.scan([item, entry(1)], now=400)
        self.assertEqual((result["last_queued_count"], result["last_existing_count"]), (0, 1))
        self.assertEqual(self.db.get(jid)["state"], "completed")
        self.assertEqual(self.db.get(jid)["title"], "Manual title")
        self.assertEqual(len(self.db.list()), 1)

    def test_channel_changes_and_switching_back_establish_fresh_baselines(self):
        self.scan([entry(1)])
        self.scan([entry(2), entry(1)], now=200)
        other = dict(self.cfg, channel_slug="another")
        self.assertFalse(vod_watch.status(other, self.db)["initialized"])
        self.assertEqual(self.scan([entry(8, "another")], now=300, cfg=other)["state"], "baseline")
        self.assertEqual(self.scan([entry(3), entry(2)], now=400)["state"], "baseline")
        self.assertEqual(len(self.db.list()), 1)
        self.assertEqual(self.saved("another")["seen"], [entry(8)["id"]])
        self.assertIn(entry(3)["id"], self.saved()["seen"])

    def test_failed_first_lookup_does_not_establish_baseline_or_leak_error(self):
        secret = "https://media.example/video?token=DO_NOT_STORE_THIS"
        with patch("vod.vod_watch.kick_vod.recent", side_effect=Blocked(secret)):
            failed = vod_watch.watch_once(self.cfg, self.db, now=100)
        self.assertEqual(failed["state"], "blocked")
        self.assertFalse(failed["initialized"])
        self.assertIsNone(self.saved())
        with self.db.conn() as connection:
            stored = " ".join(row["value"] for row in connection.execute("SELECT value FROM settings"))
        self.assertNotIn("DO_NOT_STORE_THIS", stored + json.dumps(failed))
        self.assertEqual(self.scan([entry(2), entry(1)], now=400)["state"], "baseline")
        self.assertEqual(self.db.list(), [])

    def test_failed_lookup_preserves_checkpoint_and_success_timestamp(self):
        self.scan([entry(1)])
        before = self.saved()
        with patch("vod.vod_watch.kick_vod.recent", side_effect=Retry("temporary")):
            failed = vod_watch.watch_once(self.cfg, self.db, now=400)
        self.assertEqual(self.saved(), before)
        self.assertEqual(failed["last_success_at"], 100)
        self.assertEqual(failed["last_scan_at"], 400)
        self.assertEqual(vod_watch.status(self.cfg, self.db)["state"], "blocked")
        self.assertEqual(self.scan([entry(2), entry(1)], now=700)["last_queued_count"], 1)

    def test_entire_scan_is_validated_before_any_candidate_is_saved(self):
        self.scan([entry(1)])
        before = self.saved()
        bad_rows = [
            [entry(2), {"id": "invalid"}],
            [entry(2), entry(3, channel_slug="someone_else")],
            [entry(2), entry(3, url=entry(4)["url"])],
            [entry(2), entry(3, url=entry(3)["url"] + "?token=SECRET")],
            [entry(2), entry(3, title=None)],
            [entry(number) for number in range(2, 13)],
            iter([entry(2)]),
        ]
        for rows in bad_rows:
            with self.subTest(rows=type(rows).__name__):
                result = self.scan(rows, now=400)
                self.assertEqual(result["error_code"], "invalid_scan")
                self.assertEqual(self.saved(), before)
                self.assertEqual(self.db.list(), [])

    def test_duplicate_entries_are_coalesced_and_titles_are_bounded(self):
        self.scan([])
        result = self.scan([entry(1, title="<RP> " + "x" * 200), entry(1)], now=400)
        self.assertEqual(result["last_queued_count"], 1)
        self.assertEqual(len(self.db.list()), 1)
        self.assertNotIn("<", self.db.list()[0]["title"])
        self.assertLessEqual(len(self.db.list()[0]["title"]), 100)

    def test_partial_enqueue_failure_keeps_pending_even_outside_next_archive_window(self):
        self.scan([entry(1)])
        real_enqueue = self.db.enqueue
        calls = []

        def fail_second(*args, **kwargs):
            calls.append(args[0])
            if len(calls) == 2:
                raise Retry("database temporarily unavailable")
            return real_enqueue(*args, **kwargs)

        with patch.object(self.db, "enqueue", side_effect=fail_second):
            failed = self.scan([entry(3), entry(2), entry(1)], now=400)
        self.assertEqual(failed["state"], "blocked")
        self.assertEqual(failed["last_queued_count"], 1)
        self.assertEqual(failed["pending_count"], 1)
        self.assertEqual(self.saved()["pending"][0]["id"], entry(3)["id"])
        self.assertNotIn(entry(3)["id"], self.saved()["seen"])
        recovered = self.scan([entry(1)], now=700)
        self.assertEqual((recovered["last_queued_count"], recovered["pending_count"]), (1, 0))
        self.assertEqual(len(self.db.list()), 2)

    def test_lost_enqueue_acknowledgement_reconciles_by_fingerprint(self):
        self.scan([entry(1)])
        real_enqueue = self.db.enqueue

        def lose_ack(*args, **kwargs):
            real_enqueue(*args, **kwargs)
            raise RuntimeError("lost commit acknowledgement")

        with patch.object(self.db, "enqueue", side_effect=lose_ack):
            self.assertEqual(self.scan([entry(2), entry(1)], now=400)["state"], "blocked")
        self.assertEqual(len(self.db.list()), 1)
        recovered = self.scan([], now=700)
        self.assertEqual((recovered["last_queued_count"], recovered["last_existing_count"]), (0, 1))
        self.assertEqual(recovered["pending_count"], 0)
        self.assertEqual(len(self.db.list()), 1)

    def test_lost_final_checkpoint_preserves_candidates_for_restart(self):
        self.scan([entry(1)])
        real_save = vod_watch._save
        saves = []

        def fail_final(*args, **kwargs):
            saves.append(1)
            if len(saves) == 2:
                raise OSError("disk failure")
            return real_save(*args, **kwargs)

        with patch("vod.vod_watch._save", side_effect=fail_final):
            failed = self.scan([entry(2), entry(1)], now=400)
        self.assertEqual(failed["error_code"], "state_failed")
        self.assertEqual(self.saved()["pending"][0]["id"], entry(2)["id"])
        restarted = DB(self.db.root)
        recovered = self.scan([], now=700, db=restarted)
        self.assertEqual(recovered["last_existing_count"], 1)
        self.assertEqual(len(restarted.list()), 1)

    def test_seen_history_is_bounded_and_pending_work_is_limited_per_call(self):
        self.seed(seen=range(1, 501), pending=range(501, 516))
        result = self.scan([], now=400)
        self.assertEqual((result["last_queued_count"], result["pending_count"]), (10, 5))
        self.assertEqual(len(self.saved()["seen"]), 500)
        self.assertIn(entry(510)["id"], self.saved()["seen"])
        self.assertEqual(self.scan([], now=700)["last_queued_count"], 5)
        self.assertEqual(len(self.db.list()), 15)

    def test_pending_capacity_blocks_new_discovery_but_still_drains_backlog(self):
        self.seed(pending=range(1, 501))
        result = self.scan([entry(501)], now=400)
        self.assertEqual(result["error_code"], "pending_limit")
        self.assertEqual(result["last_queued_count"], 10)
        self.assertEqual(result["pending_count"], 490)
        self.assertNotIn(entry(501)["id"], self.saved()["seen"])
        recovered = self.scan([entry(501)], now=700)
        self.assertTrue(recovered["ok"])
        self.assertIn(entry(501)["id"], [row["id"] for row in self.saved()["pending"]])

    def test_corrupt_active_checkpoint_fails_closed_without_network_or_reset(self):
        self.scan([entry(1)])
        bad = dict(self.saved(), seen=["not-a-uuid"])
        self.db.setting("kick_vod_watch:jantoo:state", bad)
        with patch("vod.vod_watch.kick_vod.recent") as recent:
            result = vod_watch.watch_once(self.cfg, self.db, now=400)
        recent.assert_not_called()
        self.assertEqual(result["error_code"], "state_failed")
        self.assertEqual(self.saved(), bad)
        self.assertEqual(self.db.list(), [])

    def test_status_projects_only_safe_fields_and_handles_malformed_health(self):
        self.scan([entry(1)])
        public = vod_watch.status(self.cfg, self.db)
        self.assertNotIn("seen", public)
        self.assertNotIn("pending", public)
        self.assertNotIn("https://", json.dumps(public))
        self.assertNotIn(entry(1)["id"], json.dumps(public))
        self.db.setting("kick_vod_watch:jantoo:health", {"code": [], "message": "SECRET",
                                                       "last_scan_at": "SECRET", "last_queued_count": True})
        public = vod_watch.status(self.cfg, self.db)
        self.assertEqual(public["state"], "blocked")
        self.assertNotIn("SECRET", json.dumps(public))

    def test_disabled_or_invalid_channel_never_calls_network(self):
        for cfg in (dict(self.cfg, kick_vod_watch_enabled=False),
                    dict(self.cfg, channel_slug="https://kick.com/jantoo?secret=x")):
            with self.subTest(cfg=cfg), patch("vod.vod_watch.kick_vod.recent") as recent:
                result = vod_watch.watch_once(cfg, self.db, now=100)
                recent.assert_not_called()
                self.assertFalse(result["initialized"])
        self.assertEqual(vod_watch.status({}, self.db)["state"], "disabled")

    def test_watcher_lock_excludes_overlapping_scan_but_not_media_lock(self):
        with WorkerLock(self.db.root, name="vod-watch.lock"):
            with patch("vod.vod_watch.kick_vod.recent") as recent:
                result = vod_watch.watch_once(self.cfg, self.db, now=100)
                recent.assert_not_called()
                self.assertEqual(result["state"], "busy")
        with WorkerLock(self.db.root):
            self.assertEqual(self.scan([entry(1)])["state"], "baseline")

    def test_invalid_timestamp_is_rejected_without_network(self):
        for now in (True, -1, float("nan"), float("inf"), 10 ** 1000, "100"):
            with self.subTest(now=type(now).__name__), patch("vod.vod_watch.kick_vod.recent") as recent:
                with self.assertRaises(ValueError):
                    vod_watch.watch_once(self.cfg, self.db, now=now)
                recent.assert_not_called()


if __name__ == "__main__":
    unittest.main()
