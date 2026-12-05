"""Official Kick channel status and signed webhooks; no private VOD endpoint."""

import base64
import threading
import time
from datetime import datetime, timezone

import requests
from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding

from .db import epoch
from .errors import Blocked, Retry
from .runtime import require_active

API = "https://api.kick.com/public/v1"


class Kick:
    def __init__(self, cfg, db, http=None):
        self.cfg, self.db = cfg, db
        self.http = http or requests.Session()
        self.key = None
        self.key_at = 0
        self.key_refresh_at = 0
        self.key_lock = threading.Lock()
        self.token = None
        self.expires = 0

    @staticmethod
    def check(response):
        if response.status_code in (408, 429) or response.status_code >= 500:
            raise Retry(f"Kick geçici HTTP {response.status_code}")
        if response.status_code >= 400:
            raise Blocked(f"Kick HTTP {response.status_code}; uygulama izinlerini kontrol edin")
        return response

    def _refresh_key(self):
        require_active(self.cfg, self.db)
        try:
            response = self.check(self.http.get(API + "/public-key", timeout=10))
        except requests.RequestException:
            raise Retry("Kick imza anahtarı geçici olarak alınamıyor") from None
        self.key = serialization.load_pem_public_key(response.json()["data"]["public_key"].encode())
        self.key_at = self.key_refresh_at = time.time()

    def verify(self, headers, body):
        h = {k.lower(): v for k, v in headers.items()}
        if h.get("kick-event-type") != "livestream.status.updated" or h.get("kick-event-version") != "1":
            raise ValueError("Unsupported event/version")
        mid, stamp = h["kick-event-message-id"], h["kick-event-message-timestamp"]
        if not 1 <= len(mid) <= 128 or abs(time.time() - epoch(stamp)) > 600:
            raise ValueError("Invalid/stale webhook")
        signature = base64.b64decode(h["kick-event-signature"], validate=True)
        message = (mid + "." + stamp + ".").encode() + body
        with self.key_lock:
            if self.key is None or time.time() - self.key_at > 3600:
                self._refresh_key()
            try:
                self.key.verify(signature, message, padding.PKCS1v15(), hashes.SHA256())
            except InvalidSignature:
                # Throttle forced key refreshes from invalid unsolicited requests.
                if time.time() - self.key_refresh_at < 60:
                    raise ValueError("Invalid signature") from None
                self._refresh_key()
                try:
                    self.key.verify(signature, message, padding.PKCS1v15(), hashes.SHA256())
                except InvalidSignature:
                    raise ValueError("Invalid signature") from None
        return mid

    def accept(self, mid, payload):
        b = payload["broadcaster"]
        if not self.cfg["broadcaster_id"] or int(b["user_id"]) != int(self.cfg["broadcaster_id"]):
            raise ValueError("Unexpected broadcaster")
        if b["channel_slug"].lower() != self.cfg["channel_slug"].lower():
            raise ValueError("Unexpected channel")
        if type(payload.get("is_live")) is not bool:
            raise ValueError("Missing live state")
        if not payload["is_live"] and not payload.get("ended_at"):
            raise ValueError("Missing end timestamp")
        if payload["is_live"] and payload.get("ended_at"):
            raise ValueError("Conflicting live state")
        return self.db.event(mid, payload)

    def auth(self):
        require_active(self.cfg, self.db)
        if time.time() >= self.expires:
            r = self.check(self.http.post("https://id.kick.com/oauth/token", data={
                "grant_type": "client_credentials", "client_id": self.cfg["kick_client_id"],
                "client_secret": self.cfg["kick_client_secret"]}, timeout=15))
            j = r.json()
            self.token = j["access_token"]
            self.expires = time.time() + max(1, int(j["expires_in"]) - 60)
        return {"Authorization": "Bearer " + self.token}

    def _get(self, path, **kwargs):
        require_active(self.cfg, self.db)
        headers = self.auth()
        require_active(self.cfg, self.db)
        r = self.http.get(API + path, headers=headers, timeout=20, **kwargs)
        if r.status_code == 401:
            self.expires = 0
            headers = self.auth()
            require_active(self.cfg, self.db)
            r = self.http.get(API + path, headers=headers, timeout=20, **kwargs)
        return self.check(r)

    def subscribe(self):
        bid = int(self.cfg["broadcaster_id"])
        existing = self._get("/events/subscriptions").json().get("data", [])
        for e in existing:
            if (e.get("broadcaster_user_id") == bid and e.get("event") == "livestream.status.updated"
                    and e.get("version") == 1):
                return {"already_subscribed": True, "id": e["id"]}
        headers = self.auth()
        require_active(self.cfg, self.db)
        r = self.http.post(API + "/events/subscriptions", headers=headers, json={
            "broadcaster_user_id": bid,
            "events": [{"name": "livestream.status.updated", "version": 1}], "method": "webhook"}, timeout=20)
        return self.check(r).json()

    def poll(self):
        require_active(self.cfg, self.db)
        try:
            rows = self._get("/channels", params={"slug": self.cfg["channel_slug"]}).json()["data"]
            if len(rows) != 1 or int(rows[0]["broadcaster_user_id"]) != int(self.cfg["broadcaster_id"]):
                raise Blocked("Kick kanal kimliği yapılandırmayla eşleşmiyor")
            row = rows[0]
            stream = row["stream"]
            if type(stream.get("is_live")) is not bool:
                raise ValueError("Unexpected status response")
        except Exception:
            self.db.setting("kick_offline", {"count": 0})
            raise
        b = {"user_id": row["broadcaster_user_id"], "channel_slug": self.cfg["channel_slug"]}
        now = time.time()
        if stream["is_live"]:
            self.db.setting("kick_offline", {"count": 0})
            start = stream["start_time"]
            # Poll events get distinct IDs so a changed title is not discarded.
            self.accept(f"poll:{b['user_id']}:{int(now)}", {"broadcaster": b, "is_live": True,
                "started_at": start, "ended_at": None, "title": row.get("stream_title")})
        else:
            state = self.db.setting("kick_offline") or {"count": 0}
            if state.get("last", now) < now - self.cfg["poll_seconds"] * 3:
                state = {"count": 0}
            state = {"count": state["count"] + 1, "first": state.get("first", now), "last": now}
            self.db.setting("kick_offline", state)
            if state["count"] >= 2:
                for old in self.db.streams():
                    if old["channel"] == self.cfg["channel_slug"] and old["ended"] is None:
                        self.accept("poll-end:" + old["id"], {"broadcaster": b, "is_live": False,
                            "started_at": datetime.fromtimestamp(old["started"], timezone.utc).isoformat(),
                            "ended_at": datetime.fromtimestamp(state["first"], timezone.utc).isoformat(),
                            "title": old["title"]})
        self.db.setting("kick_health", {"ok": True, "at": now})
