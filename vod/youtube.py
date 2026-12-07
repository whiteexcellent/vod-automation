"""YouTube uploads with durable session tracking and an explicit channel binding.

The server's resumable-upload Range is authoritative. A lost final response is
resolved by querying the saved session; it never starts another video silently.
An expired session requires reconciliation because the final response may have
been lost before the local video ID was stored.
"""

from __future__ import annotations

import json
import hashlib
import math
import os
import re
import tempfile
import time
from datetime import datetime, timezone
from email.utils import parsedate_to_datetime
from pathlib import Path
from urllib.parse import urlsplit

from .errors import Blocked, Paused, Retry
from .media import sha256
from .runtime import require_active
from .secrets import describe_file, read_secret_json, read_secret_json_with_meta, write_secret_json

# OAuth dependencies are deliberately lazy: dry-run/media processing and tests
# do not need Google credentials or an installed Google SDK.
NETWORK_ERRORS = (OSError, TimeoutError)
AUTH_ERRORS = ()
try:
    from requests.exceptions import RequestException
    NETWORK_ERRORS += (RequestException,)
except ImportError:
    pass
try:
    from google.auth.exceptions import RefreshError, TransportError
    AUTH_ERRORS = (RefreshError,)
    NETWORK_ERRORS += (TransportError,)
except ImportError:
    pass

SCOPES = [
    "https://www.googleapis.com/auth/youtube.upload",
    "https://www.googleapis.com/auth/youtube.readonly",
]
API = "https://www.googleapis.com/youtube/v3"
UPLOAD = "https://www.googleapis.com/upload/youtube/v3"
CHUNK = 8 * 1024 * 1024
CHUNK_ALIGNMENT = 256 * 1024
MAX_FILE_SIZE = 256_000_000_000  # Conservative across the API and Help limits.
SESSION_HOSTS = {"www.googleapis.com", "youtube.googleapis.com", "upload.youtube.com"}
RETRY_REASONS = {"quotaExceeded", "dailyLimitExceeded", "rateLimitExceeded",
                 "userRateLimitExceeded", "uploadLimitExceeded", "backendError"}
DAILY_REASONS = {"quotaExceeded", "dailyLimitExceeded", "uploadLimitExceeded"}


class _BeforeRequestPause(Paused):
    """Only the local guard can prove the HTTP transport was not invoked."""


def _metadata_binding(body, notify_subscribers=False):
    payload = {"body": body, "notify_subscribers": notify_subscribers}
    raw = json.dumps(payload, sort_keys=True, separators=(",", ":"), ensure_ascii=False, allow_nan=False).encode("utf-8")
    return {"version": 1, "sha256": hashlib.sha256(raw).hexdigest()}


def _atomic_text(path, contents):
    """Replace a credential file atomically and restrict POSIX permissions."""
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, temporary = tempfile.mkstemp(prefix=path.name + ".", suffix=".tmp", dir=path.parent)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write(contents)
            handle.flush()
            os.fsync(handle.fileno())
        if os.name == "posix":
            os.chmod(temporary, 0o600)
        os.replace(temporary, path)
    finally:
        Path(temporary).unlink(missing_ok=True)


def _write_token_json(cfg, raw_json):
    token_path = Path(cfg["youtube_token"])
    token_state = describe_file(token_path)
    client_path = cfg.get("youtube_client_secrets", "")
    client_state = describe_file(client_path) if client_path else "missing"
    if (token_state in ("dpapi", "fernet") or client_state in ("dpapi", "fernet")
            or bool(os.environ.get("VOD_SECRETS_KEY", "").strip())
            or cfg.get("encrypt_secrets") is True):
        try:
            payload = json.loads(raw_json)
        except (ValueError, TypeError):
            raise Blocked("OAuth jetonu geçersiz JSON biçiminde; kaydedilemedi") from None
        scheme = token_state if token_state in ("dpapi", "fernet") else "auto"
        write_secret_json(token_path, payload, scheme=scheme)
        return
    _atomic_text(token_path, raw_json)


def _reason(response):
    """Expose an API reason, never a response body containing sensitive URLs."""
    try:
        reason = response.json()["error"]["errors"][0]["reason"]
    except (ValueError, KeyError, IndexError, TypeError):
        return "http_error"
    if isinstance(reason, str) and re.fullmatch(r"[A-Za-z0-9_.-]{1,100}", reason):
        return reason
    return "http_error"


def _retry_after(response, default=30):
    raw = response.headers.get("Retry-After")
    if raw is None:
        return default
    try:
        seconds = float(raw)
    except (TypeError, ValueError):
        try:
            stamp = parsedate_to_datetime(raw)
            if stamp.tzinfo is None:
                stamp = stamp.replace(tzinfo=timezone.utc)
            seconds = stamp.timestamp() - time.time()
        except (TypeError, ValueError, OverflowError):
            return default
    if not math.isfinite(seconds):
        return default
    return max(1, min(86400, math.ceil(seconds)))


def check(response):
    """Classify errors without hiding authentication failures in a retry loop."""
    code = response.status_code
    reason = _reason(response) if code >= 400 else None
    if code == 401:
        raise Blocked("YouTube authorization expired or was revoked; reconnect the account")
    if code in (408, 429, 500, 502, 503, 504) or (code == 403 and reason in RETRY_REASONS):
        default = 3600 if reason in DAILY_REASONS else 30
        raise Retry("YouTube " + (reason or f"HTTP {code}"), retry_after=_retry_after(response, default))
    if code >= 400:
        raise Blocked(f"YouTube HTTP {code}: {reason}")
    return response


def offset(response):
    """Parse the inclusive server Range; a missing Range means zero bytes."""
    value = response.headers.get("Range")
    if value is None:
        return 0
    match = re.fullmatch(r"bytes=0-(\d+)", str(value).strip())
    if not match:
        raise Blocked("Unexpected YouTube upload Range")
    return int(match.group(1)) + 1


def _session_uri(uri):
    try:
        url = urlsplit(uri)
        valid = (url.scheme == "https" and url.hostname in SESSION_HOSTS and
                 url.port in (None, 443) and not url.username and not url.password and
                 not url.fragment and url.path.startswith("/upload/") and len(uri) <= 8192)
    except (TypeError, ValueError, AttributeError):
        valid = False
    if not valid:
        raise Blocked("Unexpected YouTube upload session address")
    return uri


def _video_id(value):
    if not isinstance(value, str) or not re.fullmatch(r"[A-Za-z0-9_-]{6,64}", value):
        raise Blocked("YouTube did not return a valid video ID; resume the saved session")
    return value


def _single_channel(response, expected="", *, absent_message="OAuth must select exactly one YouTube channel"):
    check(response)
    try:
        items = response.json()["items"]
        if len(items) != 1:
            raise ValueError
        channel = items[0]
        channel_id = channel["id"]
        title = channel.get("snippet", {}).get("title", "")
        if not isinstance(channel_id, str) or not channel_id:
            raise ValueError
    except (ValueError, KeyError, TypeError):
        raise Blocked(absent_message) from None
    if expected and channel_id != expected:
        raise Blocked("Connected YouTube channel does not match youtube_channel_id")
    return {"id": channel_id, "title": title}


def _configured_handle(cfg):
    value = cfg.get("youtube_channel_handle", "")
    if value is None or value == "":
        return ""
    if not isinstance(value, str):
        raise Blocked("youtube_channel_handle must be a YouTube handle")
    value = value.strip()
    if not value:
        return ""
    value = value[1:] if value.startswith("@") else value
    if not value or len(value) > 100 or re.search(r"[\s/@\\?#:]", value):
        raise Blocked("youtube_channel_handle must contain a handle, not a URL")
    return "@" + value


def _verify_handle(response, channel, expected_id=""):
    resolved = _single_channel(response, absent_message="youtube_channel_handle did not resolve to exactly one channel")
    if expected_id and resolved["id"] != expected_id:
        raise Blocked("youtube_channel_handle does not match youtube_channel_id")
    if resolved["id"] != channel["id"]:
        raise Blocked("Connected YouTube channel does not match youtube_channel_handle")


def authorize(cfg, *, db=None):
    """Interactive desktop OAuth; return the selected channel for setup UI/CLI.

    This function is only called by the explicit authorize command. It never
    changes config or performs uploads. Existing tokens survive a wrong-account
    selection because the channel is verified before replacing the token.
    """
    require_active(cfg, db)
    handle = _configured_handle(cfg)
    try:
        from google.auth.transport.requests import AuthorizedSession
        from google_auth_oauthlib.flow import InstalledAppFlow
    except ImportError:
        raise Blocked("Install requirements.txt before connecting YouTube") from None
    if not Path(cfg["youtube_client_secrets"]).is_file():
        raise Blocked("Google desktop OAuth client file is missing")
    try:
        client_data, client_scheme = read_secret_json_with_meta(cfg["youtube_client_secrets"])
        if client_scheme == "plaintext":
            flow = InstalledAppFlow.from_client_secrets_file(
                cfg["youtube_client_secrets"], SCOPES, autogenerate_code_verifier=True)
        else:
            flow = InstalledAppFlow.from_client_config(
                client_data, SCOPES, autogenerate_code_verifier=True)
        require_active(cfg, db)
        credentials = flow.run_local_server(
            host="127.0.0.1", port=0, access_type="offline", prompt="consent", timeout_seconds=300,
        )
        if not credentials.refresh_token:
            raise Blocked("Google did not issue an offline refresh token; reconnect with consent")
        session = AuthorizedSession(credentials)
        try:
            require_active(cfg, db)
            response = session.get(API + "/channels", params={"part": "id,snippet", "mine": "true"},
                                   timeout=30, allow_redirects=False)
            channel = _single_channel(response, cfg.get("youtube_channel_id", ""))
            if handle:
                require_active(cfg, db)
                resolved = session.get(API + "/channels", params={"part": "id", "forHandle": handle},
                                       timeout=30, allow_redirects=False)
                _verify_handle(resolved, channel, cfg.get("youtube_channel_id", ""))
        finally:
            session.close()
        try:
            _write_token_json(cfg, credentials.to_json())
        except OSError:
            raise Blocked("Cannot save YouTube OAuth token; check token directory permissions") from None
        if db is not None:
            db.setting("youtube_connection", {"channel_id": channel["id"], "channel_title": channel["title"],
                                               "channel_handle": handle, "verified_at": time.time()})
        return channel
    except (Blocked, Retry):
        raise
    except AUTH_ERRORS as exc:
        raise Blocked("Google authorization failed; reconnect the intended channel") from None
    except NETWORK_ERRORS:
        raise Retry("Could not reach Google during authorization", retry_after=30) from None
    except (ValueError, KeyError, TypeError):
        raise Blocked("Invalid Google desktop OAuth client configuration") from None


class YouTube:
    def __init__(self, cfg, db, *, http=None):
        require_active(cfg, db)
        self.cfg, self.db = cfg, db
        self.credentials = None
        self._saved_credentials = None
        self._channel = None
        self._channel_handle = None
        if http is not None:
            self.http = http  # Transport injection for tests; no external calls.
            return
        path = Path(cfg["youtube_token"])
        if not path.is_file():
            raise Blocked("YouTube OAuth token missing; run the authorize command")
        try:
            from google.auth.transport.requests import AuthorizedSession
            from google.oauth2.credentials import Credentials
        except ImportError:
            raise Blocked("Install requirements.txt before connecting YouTube") from None
        try:
            token_info = read_secret_json(path)
            self.credentials = Credentials.from_authorized_user_info(token_info, SCOPES)
            if not self.credentials.refresh_token or not self.credentials.has_scopes(SCOPES):
                raise ValueError
            self._saved_credentials = self.credentials.to_json()
            self.http = AuthorizedSession(self.credentials)
        except (ValueError, KeyError, OSError, TypeError):
            raise Blocked("YouTube OAuth token is invalid; reconnect the account") from None

    def close(self):
        if hasattr(self.http, "close"):
            self.http.close()

    def _persist_credentials(self):
        if self.credentials is None:
            return
        current = self.credentials.to_json()
        if current == self._saved_credentials:
            return
        try:
            _write_token_json(self.cfg, current)
        except OSError:
            raise Blocked("Cannot save refreshed YouTube credentials; check token directory permissions") from None
        self._saved_credentials = current

    def _request(self, method, url, **kwargs):
        try:
            require_active(self.cfg, self.db)
        except Paused as exc:
            raise _BeforeRequestPause(str(exc)) from None
        kwargs.setdefault("timeout", (15, 60))
        kwargs["allow_redirects"] = False  # Do not forward credentials to a redirect.
        try:
            return getattr(self.http, method.lower())(url, **kwargs)
        except AUTH_ERRORS as exc:
            if getattr(exc, "retryable", False):
                raise Retry("Google token refresh temporarily unavailable", retry_after=60) from None
            raise Blocked("YouTube refresh token expired or was revoked; reconnect the account") from None
        except NETWORK_ERRORS:
            # Requests exception strings can contain the secret resumable URL.
            raise Retry("YouTube connection interrupted; resume the saved session", retry_after=30) from None
        finally:
            self._persist_credentials()

    def channel(self):
        handle = _configured_handle(self.cfg)
        response = self._request("get", API + "/channels", params={"part": "id,snippet", "mine": "true"})
        channel = _single_channel(response, self.cfg.get("youtube_channel_id", ""))
        if handle:
            resolved = self._request("get", API + "/channels", params={"part": "id", "forHandle": handle})
            _verify_handle(resolved, channel, self.cfg.get("youtube_channel_id", ""))
        self._channel_handle = handle
        self.db.setting("youtube_connection", {"channel_id": channel["id"], "channel_title": channel["title"],
                                               "channel_handle": handle, "verified_at": time.time()})
        return channel

    def ensure_channel(self):
        expected = self.cfg.get("youtube_channel_id", "")
        if not isinstance(expected, str) or not expected:
            raise Blocked("Set youtube_channel_id to the channel returned by authorize before uploading")
        if self._channel is not None and self._channel["id"] != expected:
            raise Blocked("YouTube channel configuration changed; reconnect the uploader")
        if self._channel is None or self._channel_handle != _configured_handle(self.cfg):
            channel = self.channel()
            if channel["id"] != expected:
                raise Blocked("Connected YouTube channel does not match youtube_channel_id")
            self._channel = channel
        return self._channel

    def upload(self, uid, path, title, description, privacy):
        require_active(self.cfg, self.db)
        path = Path(path)
        self.ensure_channel()
        if privacy not in ("private", "unlisted", "public"):
            raise Blocked("Choose private, unlisted or public visibility")
        audience = self.cfg.get("youtube_made_for_kids")
        if type(audience) is not bool:
            raise Blocked("Set youtube_made_for_kids explicitly before uploading")
        if not isinstance(title, str) or not title.strip():
            raise Blocked("Video title cannot be empty")
        title = " ".join(title.replace("<", "").replace(">", "").split())[:100]
        if not title:
            raise Blocked("Video title cannot be empty")
        description = str(description).replace("<", "").replace(">", "")
        description = description.encode("utf-8")[:4900].decode("utf-8", errors="ignore")
        notify = self.cfg.get("youtube_notify_subscribers", False)
        if type(notify) is not bool:
            raise Blocked("youtube_notify_subscribers must be a JSON boolean")
        metadata = {"snippet": {"title": title, "description": description,
                                "categoryId": str(self.cfg.get("youtube_category_id", "20"))},
                    "status": {"privacyStatus": privacy, "selfDeclaredMadeForKids": audience}}
        metadata_binding = _metadata_binding(metadata, notify)
        chunk_size = int(self.cfg.get("youtube_chunk_bytes", CHUNK))
        if not CHUNK_ALIGNMENT <= chunk_size <= 64 * 1024 * 1024 or chunk_size % CHUNK_ALIGNMENT:
            raise Blocked("youtube_chunk_bytes must be a multiple of 256 KiB, between 256 KiB and 64 MiB")
        try:
            stat = path.stat()
            if not path.is_file() or not 0 < stat.st_size <= MAX_FILE_SIZE:
                raise Blocked("Empty video or file above the configured YouTube safety limit")
            marker = (stat.st_size, stat.st_mtime_ns)
            digest = sha256(path)
            if (path.stat().st_size, path.stat().st_mtime_ns) != marker:
                raise Blocked("Video changed during upload preparation")
        except OSError:
            raise Blocked("Upload video cannot be read") from None
        size = stat.st_size
        old = self.db.upload(uid)
        binding_key = "youtube_upload_channel:" + uid
        bound_channel = self.db.setting(binding_key)
        if bound_channel and bound_channel != self._channel["id"]:
            raise Blocked("Saved upload belongs to a different YouTube channel; do not reuse its session")
        if old and not bound_channel:
            # The prototype did not record the target channel. Guessing would
            # allow an old session/video to be reused after an account switch.
            raise Blocked("Legacy YouTube upload has no channel binding; reconcile it before resuming")
        if old and (old["size"] != size or old["sha"] != digest):
            raise Blocked("Upload source changed; do not reuse an existing upload ID")
        metadata_key = "youtube_upload_metadata:" + uid
        saved_metadata = self.db.setting(metadata_key)
        if old and saved_metadata is None:
            raise Blocked("Legacy YouTube upload has no metadata binding; reconcile title and visibility before resuming")
        if saved_metadata is not None and (not isinstance(saved_metadata, dict)
                or type(saved_metadata.get("version")) is not int or saved_metadata["version"] != 1
                or not isinstance(saved_metadata.get("sha256"), str)
                or not re.fullmatch(r"[a-f0-9]{64}", saved_metadata["sha256"])):
            raise Blocked("Saved upload metadata binding is invalid; reconcile the upload")
        if saved_metadata is not None and saved_metadata != metadata_binding:
            raise Blocked("Upload title, description, visibility or audience changed; reconcile the saved upload")
        if old and old.get("video_id"):
            return _video_id(old["video_id"])
        uri = old.get("uri") if old else None
        if old and old.get("state") in ("expired", "needs_reconciliation"):
            raise Blocked("Upload needs reconciliation with YouTube Studio before any new session")
        if old and not uri and old.get("state") not in ("init_rejected", "init_not_sent"):
            raise Blocked("Upload initialization outcome is unknown; reconcile before creating another session")
        if not uri:
            if not bound_channel:
                self.db.setting(binding_key, self._channel["id"])
            if saved_metadata is None:
                self.db.setting(metadata_key, metadata_binding)
            self.db.save_upload(uid, None, None, size, digest, "initializing")
            try:
                response = self._request(
                    "post", UPLOAD + "/videos",
                    params={"uploadType": "resumable", "part": "snippet,status",
                            "notifySubscribers": str(notify).lower()},
                    json=metadata,
                    headers={"X-Upload-Content-Type": "video/mp4", "X-Upload-Content-Length": str(size)},
                )
            except _BeforeRequestPause:
                # A local guard before transport proves no request was sent.
                # A timeout or any exception after transport keeps the ambiguous
                # marker so a retry cannot silently create a second video.
                self.db.save_upload(uid, None, None, size, digest, "init_not_sent")
                raise
            # An explicit rejection has no upload to resume. Other failures keep
            # the initialization marker; a retry cannot blindly create a video.
            if response.status_code in (400, 401, 403, 404, 413, 429):
                self.db.save_upload(uid, None, None, size, digest, "init_rejected")
            check(response)
            if response.status_code not in (200, 201):
                raise Blocked("Unexpected YouTube upload initialization response")
            uri = _session_uri(response.headers.get("Location"))
            self.db.save_upload(uid, uri, None, size, digest, "uploading")
        _session_uri(uri)
        response = self._request("put", uri, data=b"", headers={
            "Content-Length": "0", "Content-Range": f"bytes */{size}"})
        with path.open("rb") as handle:
            while True:
                if response.status_code in (200, 201):
                    try:
                        video_id = _video_id(response.json()["id"])
                    except (ValueError, KeyError, TypeError):
                        raise Retry("YouTube completion response incomplete; query the saved session", retry_after=30) from None
                    self.db.save_upload(uid, uri, video_id, size, digest, "uploaded")
                    return video_id
                if response.status_code in (404, 410):
                    self.db.save_upload(uid, uri, None, size, digest, "expired")
                    raise Blocked("YouTube upload session expired; inspect Studio before restarting to avoid duplicates")
                if response.status_code != 308:
                    check(response)
                    raise Blocked("Unexpected YouTube resumable upload response")
                position = offset(response)
                if not 0 <= position <= size:
                    raise Blocked("YouTube reported an upload offset outside the video")
                if position == size:
                    raise Retry("All bytes received; waiting for YouTube completion", retry_after=30)
                if response.headers.get("Retry-After"):
                    raise Retry("YouTube requested an upload delay", retry_after=_retry_after(response))
                current = path.stat()
                if (current.st_size, current.st_mtime_ns) != marker:
                    raise Blocked("Video changed while uploading")
                handle.seek(position)
                content = handle.read(min(chunk_size, size - position))
                if len(content) != min(chunk_size, size - position):
                    raise Blocked("Upload source became incomplete")
                response = self._request("put", uri, data=content, timeout=(15, 120), headers={
                    "Content-Type": "video/mp4", "Content-Length": str(len(content)),
                    "Content-Range": f"bytes {position}-{position + len(content) - 1}/{size}"})
                if response.status_code == 308:
                    next_position = offset(response)
                    if next_position < position or next_position > position + len(content):
                        raise Blocked("YouTube returned an inconsistent upload acknowledgement")
                    if next_position == position:
                        raise Retry("YouTube accepted no new bytes", retry_after=_retry_after(response))

    def thumbnail(self, video_id, path):
        require_active(self.cfg, self.db)
        self.ensure_channel()
        _video_id(video_id)
        path = Path(path)
        from .publishing import cover_record
        record = cover_record(path.parent, path.name)
        try:
            with path.open("rb") as handle:
                content = handle.read(record["size"] + 1)
        except OSError:
            raise Blocked("Selected cover cannot be read") from None
        if len(content) != record["size"] or hashlib.sha256(content).hexdigest() != record["sha256"]:
            raise Blocked("Selected cover changed before upload")
        response = self._request("post", UPLOAD + "/thumbnails/set",
                                 params={"videoId": video_id, "uploadType": "media"},
                                 data=content, headers={"Content-Type": record["mime"]})
        check(response)
        if response.status_code not in (200, 201):
            raise Blocked("Unexpected YouTube thumbnail response")
        try:
            items = response.json()["items"]
            if not isinstance(items, list) or not items or not any(
                    isinstance(item, dict) and any(isinstance(value, dict) and isinstance(value.get("url"), str)
                                                   and bool(value["url"]) for value in item.values())
                    for item in items):
                raise ValueError
        except (ValueError, KeyError, TypeError):
            # Setting the same cover on the same video is idempotent. An
            # incomplete response retries only this stage, never a new video.
            raise Retry("YouTube cover response incomplete; retry the saved video cover", retry_after=30) from None
        return {"state": "applied", "sha256": record["sha256"], "mime": record["mime"]}

    def status(self, video_id):
        self.ensure_channel()
        _video_id(video_id)
        response = check(self._request("get", API + "/videos", params={
            "part": "snippet,status,processingDetails", "id": video_id}))
        try:
            items = response.json()["items"]
            if not items:
                return {}
            item = next(row for row in items if row.get("id") == video_id)
        except (ValueError, KeyError, TypeError, StopIteration):
            raise Retry("YouTube processing response incomplete", retry_after=60) from None
        channel_id = item.get("snippet", {}).get("channelId")
        if channel_id and channel_id != self.cfg["youtube_channel_id"]:
            raise Blocked("Video does not belong to the configured YouTube channel")
        return item

    def processing(self, video_id):
        """Poll once. 'processed' describes encoding, never copyright/publication."""
        item = self.status(video_id)
        if not item:
            return {"id": video_id, "state": "missing", "privacy": None, "reason": "video_not_returned"}
        status = item.get("status", {})
        processing = item.get("processingDetails", {})
        uploaded = status.get("uploadStatus")
        phase = processing.get("processingStatus")
        if uploaded in ("failed", "rejected", "deleted") or phase in ("failed", "terminated"):
            state = "rejected"
        elif phase == "succeeded" or uploaded == "processed":
            state = "processed"
        else:
            state = "processing"
        reason = status.get("rejectionReason") or status.get("failureReason") or processing.get("processingFailureReason")
        result = {"id": video_id, "state": state, "privacy": status.get("privacyStatus"), "reason": reason}
        progress = processing.get("processingProgress", {})
        try:
            total, done = int(progress["partsTotal"]), int(progress["partsProcessed"])
            if total > 0:
                result["progress_percent"] = round(max(0, min(100, 100 * done / total)), 1)
        except (KeyError, TypeError, ValueError, OverflowError):
            pass
        return result
