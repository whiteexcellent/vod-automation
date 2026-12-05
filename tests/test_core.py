import tempfile
import unittest
from pathlib import Path
from vod.db import DB
from vod.ai import candidates,chapters
from vod.youtube import offset

class Core(unittest.TestCase):
    def test_dedupe_recovery(self):
        with tempfile.TemporaryDirectory() as t:
            db=DB(t); a=db.enqueue("a","file","Test","stream")
            self.assertEqual(a,db.enqueue("b","vod","Test","stream"))
            self.assertEqual(db.claim()["attempts"],1)
            self.assertIsNone(db.claim())
            db.recover();self.assertEqual(db.claim()["attempts"],2)
            db.finish(a,"prepared",result={"ok":True})
            self.assertIsNone(db.claim())
    def test_events(self):
        with tempfile.TemporaryDirectory() as t:
            db=DB(t); p={"broadcaster":{"user_id":1,"channel_slug":"rp"},"started_at":"2026-12-05T12:00:00Z","ended_at":"2026-12-05T14:00:00Z","title":"RP"}
            sid=db.event("a",p);self.assertEqual(sid,db.event("a",p))
            self.assertEqual(len(db.streams()),1)
            self.assertEqual(db.match("rp",db.streams()[0]["ended"],10)["id"],sid)
    def test_highlights(self):
        s=[{"start":20,"end":24,"text":"polis kaç!"},{"start":22,"end":25,"text":"polis dur!"},{"start":100,"end":104,"text":"yardım abi!"}]
        c=candidates(s,150,3,30)
        self.assertEqual(len(c),2)
        self.assertLessEqual(c[0]["end"],c[1]["start"])
    def test_offset(self):
        class R:headers={"Range":"bytes=0-123"}
        self.assertEqual(offset(R()),124)
