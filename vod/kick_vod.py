"""Public Kick VOD intake through maintained yt-dlp extractors.

Only normal anonymous HTTPS is used: no browser cookies, impersonation,
challenge bypass, private login, custom API endpoints or media recoding.
The caller owns authorization to reuse/publish the recording.
"""

from __future__ import annotations

import functools
import errno
import hashlib
import http.client
import http.cookiejar
import ipaddress
import itertools
import json
import math
import re
import socket
import stat
import time
import urllib.request
from datetime import datetime, timezone
from pathlib import Path
from urllib.parse import urldefrag, urljoin, urlsplit

from .errors import Blocked, Paused, Retry, SourceNotReady, WaitingForSpace
from .media import atomic_json, check_space, clean_text, probe, sha256, storage_wait
from .runtime import require_active

UUID = r"[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}"
SLUG = re.compile(r"^[a-z0-9][a-z0-9_-]{0,99}$")
VOD_PATH = re.compile(rf"^/([a-z0-9][a-z0-9_-]{{0,99}})/videos/({UUID})/?$")
EXTENSIONS = frozenset(("mp4", "mkv", "webm", "ts", "mov", "flv"))
PROTOCOLS = frozenset(("https", "m3u8_native", "m3u8", "http_dash_segments"))
MAX_ARCHIVE_ITEMS = 500
MAX_ARCHIVE_ROWS = 2000


def canonical_url(value):
    if not isinstance(value, str) or len(value) > 500:
        raise ValueError("Tek bir HTTPS Kick VOD bağlantısı gerekli")
    value = value.strip()
    if any(c.isspace() or ord(c) < 32 for c in value) or "\\" in value or "%" in value:
        raise ValueError("Kick VOD bağlantısında geçersiz karakter")
    try:
        parsed = urlsplit(value)
        match = VOD_PATH.fullmatch(parsed.path.lower())
        if (parsed.scheme != "https" or parsed.hostname not in ("kick.com", "www.kick.com")
                or parsed.username or parsed.password or parsed.port is not None
                or parsed.query or parsed.fragment or not match):
            raise ValueError
    except ValueError:
        raise ValueError("https://kick.com/KANAL/videos/VIDEO-KIMLIGI biçiminde tamamlanmış VOD bağlantısı gerekli") from None
    return "https://kick.com/" + match[1] + "/videos/" + match[2]


def _channel(cfg):
    channel = str(cfg.get("channel_slug", "")).lower().strip()
    if not SLUG.fullmatch(channel):
        raise Blocked("Önce hedef Kick kanalını channel_slug ayarında tanımlayın")
    return channel


def _check_url(cfg, url):
    url = canonical_url(url)
    if urlsplit(url).path.split("/")[1] != _channel(cfg):
        raise Blocked("VOD bağlantısı yapılandırılmış Kick kanalına ait değil")
    return url


def _number(value, default=None, minimum=0, maximum=10**15):
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return default
    if not math.isfinite(value) or not minimum <= value <= maximum:
        return default
    return value


def _deadline(cfg, metadata=False):
    seconds = cfg.get("kick_vod_info_timeout_seconds", 90) if metadata else cfg.get("kick_vod_timeout_seconds", 43200)
    if _number(seconds, minimum=5, maximum=86400) is None:
        raise Blocked("Kick VOD zaman aşımı ayarı geçersiz")
    return time.monotonic() + seconds


def _check_deadline(deadline):
    if time.monotonic() >= deadline:
        raise Retry("Kick VOD işlemi zaman sınırına ulaştı; kısmi indirme korunuyor", retry_after=60)


def _is_public_ip(address):
    if (address.is_multicast or address.is_reserved or address.is_unspecified
            or address.is_loopback or address.is_private or address.is_link_local):
        return False
    mapped = getattr(address, "ipv4_mapped", None)
    if mapped is not None and not _is_public_ip(mapped):
        return False
    return address.is_global


def _is_link_or_reparse(path):
    try:
        st = Path(path).lstat()
    except FileNotFoundError:
        return False
    return stat.S_ISLNK(st.st_mode) or bool(getattr(st, "st_file_attributes", 0) & 0x400)


def _is_ordinary_file(path):
    try:
        st = Path(path).lstat()
    except FileNotFoundError:
        return False
    return (stat.S_ISREG(st.st_mode) and st.st_nlink == 1
            and not getattr(st, "st_file_attributes", 0) & 0x400)


def _resolve_public_ips(value, *, resolve=True):
    """Reject unsafe remote protocols/credentials and nonpublic/multicast addresses."""
    if not isinstance(value, str) or len(value) > 16384:
        raise Blocked("Kick geçersiz medya adresi döndürdü")
    try:
        u = urlsplit(value)
        host = u.hostname
        if (u.scheme != "https" or not host or u.username or u.password or u.port not in (None, 443)
                or host == "localhost" or host.endswith((".localhost", ".local", ".internal"))):
            raise ValueError
        try:
            address = ipaddress.ip_address(host)
        except ValueError:
            address = None
        if address is not None:
            if not _is_public_ip(address):
                raise ValueError
            return [str(address)]
        if resolve:
            addresses = list(dict.fromkeys(
                row[4][0] for row in socket.getaddrinfo(host, 443, type=socket.SOCK_STREAM)))
            if not addresses or any(not _is_public_ip(ipaddress.ip_address(ip)) for ip in addresses):
                raise ValueError
            return addresses
        return []
    except socket.gaierror:
        raise Retry("Kick bağlantısında DNS hatası", retry_after=60) from None
    except ValueError:
        raise Blocked("Kick medya adresi herkese açık HTTPS olmalı") from None


def _remote_url(value, *, resolve=False):
    """Reject unsafe remote protocols/credentials and nonpublic address literals."""
    _resolve_public_ips(value, resolve=resolve)
    return value


class _QuietLogger:
    # Raw extractor errors can contain signed URLs. They must not enter logs/UI.
    def debug(self, message): pass
    def info(self, message): pass
    def warning(self, message): pass
    def error(self, message): pass


class _NoCookies(http.cookiejar.DefaultCookiePolicy):
    def set_ok(self, cookie, request): return False
    def return_ok(self, cookie, request): return False
    def domain_return_ok(self, domain, request): return False
    def path_return_ok(self, path, request): return False


def _client(options, deadline, *, listing=False):
    """Construct a plain-HTTP-only client even if curl_cffi exists globally."""
    try:
        from yt_dlp import YoutubeDL
        from yt_dlp.extractor.kick import KickVODIE, KickVideosIE
        from yt_dlp.networking._urllib import (
            HTTPCookieProcessor, HTTPDefaultErrorHandler, HTTPErrorProcessor,
            HTTPHandler as YtHTTPHandler, RedirectHandler as YtRedirectHandler,
            UnknownHandler, UrllibRH,
        )
    except ImportError:
        raise Blocked("Kick VOD için güncel yt-dlp gerekli; SETUP.bat veya requirements.txt ile kurun") from None

    class PlainYoutubeDL(YoutubeDL):
        def _validate_and_pin(self, url_value):
            pinned = getattr(self, "_pinned_hosts", None)
            if pinned is None:
                pinned = {}
                self._pinned_hosts = pinned
            parsed_host = (urlsplit(url_value).hostname or "").lower()
            if parsed_host in pinned:
                _resolve_public_ips(url_value, resolve=False)
                return pinned[parsed_host]
            ips = _resolve_public_ips(url_value, resolve=True)
            pinned[parsed_host] = ips
            return ips

        @functools.cached_property
        def _request_director(self):
            director = self.build_request_director([UrllibRH])
            handler = director.handlers.get("Urllib")
            if type(handler) is UrllibRH:
                outer = self

                class SafeRedirectHandler(YtRedirectHandler):
                    def http_error_302(self_r, req, fp, code, msg, headers):
                        location = headers.get("location") or headers.get("uri")
                        if location is not None:
                            _check_deadline(deadline)
                            outer._validate_and_pin(urljoin(req.full_url, location))
                        return super().http_error_302(req, fp, code, msg, headers)

                    http_error_301 = http_error_303 = http_error_307 = http_error_308 = http_error_302

                    def redirect_request(self_r, req, fp, code, msg, headers, newurl):
                        _check_deadline(deadline)
                        outer._validate_and_pin(newurl)
                        redirected = super().redirect_request(req, fp, code, msg, headers, newurl)
                        for key in list(redirected.headers):
                            if key.lower() in ("authorization", "cookie"):
                                redirected.headers.pop(key, None)
                        for key in list(redirected.unredirected_hdrs):
                            if key.lower() in ("authorization", "cookie"):
                                redirected.unredirected_hdrs.pop(key, None)
                        return redirected

                class SafeHTTPHandler(YtHTTPHandler):
                    def http_open(self_h, req):
                        raise Blocked("Kick medya adresi herkese açık HTTPS olmalı")

                    def https_open(self_h, req):
                        _check_deadline(deadline)
                        url_value = req.get_full_url()
                        for key in list(req.headers) + list(req.unredirected_hdrs):
                            if key.lower() in ("authorization", "cookie"):
                                raise Blocked("Kick VOD yalnızca oturumsuz herkese açık erişimi destekliyor")
                        if req.headers.get("Ytdl-socks-proxy"):
                            raise Blocked("Kick medya adresi herkese açık HTTPS olmalı")
                        ips = outer._validate_and_pin(url_value)
                        conn_class = self_h._make_conn_class(http.client.HTTPSConnection, req)

                        def make_conn(host, **conn_kwargs):
                            hc = conn_class(host, **conn_kwargs)
                            if self_h._source_address is not None:
                                hc.source_address = (self_h._source_address, 0)

                            def pinned_create_connection(address, timeout=socket._GLOBAL_DEFAULT_TIMEOUT, source_address=None):
                                target_host, target_port = address
                                if target_port != 443:
                                    raise Blocked("Kick medya adresi herkese açık HTTPS olmalı")
                                target_ips = (getattr(outer, "_pinned_hosts", None) or {}).get((target_host or "").lower()) or ips
                                last_err = None
                                for ip in target_ips:
                                    if not _is_public_ip(ipaddress.ip_address(ip)):
                                        raise Blocked("Kick medya adresi herkese açık HTTPS olmalı")
                                    try:
                                        return socket.create_connection((ip, target_port), timeout=timeout, source_address=source_address)
                                    except OSError as exc:
                                        last_err = exc
                                if last_err is not None:
                                    raise last_err
                                raise Blocked("Kick medya adresi herkese açık HTTPS olmalı")

                            hc._create_connection = pinned_create_connection
                            return hc

                        return self_h.do_open(make_conn, req, context=self_h._context)

                def safe_create_instance(proxies, cookiejar, legacy_ssl_support=None):
                    opener = urllib.request.OpenerDirector()
                    for item in (
                        SafeHTTPHandler(
                            debuglevel=int(bool(handler.verbose)),
                            context=handler._make_sslcontext(legacy_ssl_support=legacy_ssl_support),
                            source_address=handler.source_address),
                        HTTPCookieProcessor(cookiejar),
                        UnknownHandler(),
                        HTTPDefaultErrorHandler(),
                        HTTPErrorProcessor(),
                        SafeRedirectHandler(),
                    ):
                        opener.add_handler(item)
                    opener.addheaders = []
                    return opener

                handler._create_instance = safe_create_instance
            return director

        def urlopen(self, request):
            _check_deadline(deadline)
            value = request if isinstance(request, str) else request.url
            self._validate_and_pin(value)
            extensions = getattr(request, "extensions", {}) or {}
            if extensions.get("impersonate"):
                raise Blocked("Kick isteği tarayıcı taklidi gerektiriyor; otomatik aşma uygulanmadı")
            headers = getattr(request, "headers", {}) or {}
            if any(str(key).lower() in ("authorization", "cookie") for key in headers):
                raise Blocked("Kick VOD yalnızca oturumsuz herkese açık erişimi destekliyor")
            try:
                response = super().urlopen(request)
            except Exception as exc:
                for inner in getattr(exc, "unexpected_errors", ()) or ():
                    if isinstance(inner, (Blocked, Retry, Paused)):
                        raise inner from None
                raise
            try:
                _check_deadline(deadline)
            except Retry:
                response.close()
                raise
            return response

    client = PlainYoutubeDL(options, auto_init=False)
    client.cookiejar.clear()
    client.cookiejar.set_policy(_NoCookies())
    client.add_info_extractor(KickVideosIE() if listing else KickVODIE())
    # If a future yt-dlp version changes transport construction, fail closed.
    handlers = list(client._request_director.handlers.values())
    if len(handlers) != 1 or type(handlers[0]) is not UrllibRH or client._get_available_impersonate_targets():
        client.close()
        raise Blocked("Düz HTTPS taşıması doğrulanamadı; yt-dlp uyumluluğunu kontrol edin")
    return client


def _pick_format(info_dict):
    formats = info_dict.get("formats")
    if not isinstance(formats, list) or not 1 <= len(formats) <= 1000:
        raise Blocked("Kick VOD oynatılabilir video formatı döndürmedi")
    eligible = []
    for item in formats:
        if not isinstance(item, dict) or item.get("has_drm"):
            continue
        if item.get("vcodec") == "none" or item.get("acodec") == "none":
            continue
        if item.get("ext") not in EXTENSIONS:
            continue
        protocol = item.get("protocol") or ("m3u8_native" if ".m3u8" in str(item.get("url", "")) else "https")
        if protocol not in PROTOCOLS:
            continue
        _remote_url(item.get("url"))
        eligible.append(item)
    if not eligible:
        raise Blocked("Korumalı olmayan, ses ve görüntü içeren uygun Kick VOD formatı yok")
    # Preserve the highest available source resolution, then frame rate/bitrate.
    return max(eligible, key=lambda f: (
        _number(f.get("height"), 0), _number(f.get("width"), 0),
        _number(f.get("fps"), 0), _number(f.get("tbr"), 0),
    ))


def _format_selector(context):
    yield _pick_format(context)


def _options(cfg, *, folder=None, hook=None, listing=False):
    timeout = cfg.get("kick_vod_socket_timeout", 20)
    retries = cfg.get("kick_vod_retries", 2)
    if _number(timeout, minimum=1, maximum=60) is None or type(retries) is not int or not 0 <= retries <= 3:
        raise Blocked("Kick VOD bağlantı sınırları geçersiz")
    opts = {
        "quiet": True, "no_warnings": True, "noprogress": True, "logger": _QuietLogger(),
        "socket_timeout": timeout, "retries": retries, "extractor_retries": retries,
        "fragment_retries": retries, "file_access_retries": 1,
        "continuedl": True, "overwrites": False, "nopart": False,
        "skip_unavailable_fragments": False, "concurrent_fragment_downloads": 1,
        "buffersize": 1024 * 1024, "noresizebuffer": True,
        "cachedir": False, "noplaylist": not listing,
        "extract_flat": True if listing else False,
        "cookiefile": None, "cookiesfrombrowser": None, "usenetrc": False,
        "proxy": "", "geo_bypass": False, "impersonate": None, "enable_file_urls": False,
        "nocheckcertificate": False, "ignoreerrors": False,
        "js_runtimes": {}, "remote_components": [],
        "http_headers": {"User-Agent": "VOD-Automation-Studio/0.2 (public VOD archive)"},
        "writeinfojson": False, "writethumbnail": False, "writesubtitles": False,
        "writeautomaticsub": False, "writedescription": False,
        "format": _format_selector, "fixup": "never", "postprocessors": [],
        "external_downloader": {"default": "native", "m3u8": "native", "dash": "native"},
    }
    if folder is not None:
        opts["outtmpl"] = str(Path(folder) / "kick-source.%(ext)s")
        opts["paths"] = {"home": str(folder), "temp": str(folder)}
        opts["max_filesize"] = int(cfg.get("max_download_bytes", 256_000_000_000))
        opts["progress_hooks"] = [hook] if hook else []
    return opts


def _base_metadata(cfg, raw, url, *, entry=False):
    if not isinstance(raw, dict) or raw.get("_type", "video") not in (
            ("url", "url_transparent", "video") if entry else ("video",)):
        raise Blocked("Kick tek bir VOD yerine farklı bir içerik döndürdü")
    expected_id = url.rsplit("/", 1)[-1]
    if raw.get("id") != expected_id:
        raise Blocked("Kick VOD kimliği bağlantıyla eşleşmiyor")
    if raw.get("availability") != "public":
        raise Blocked("Bu Kick VOD herkese açık değil veya erişim durumu doğrulanamadı")
    uploader_id = raw.get("uploader_id")
    if not isinstance(uploader_id, str) or not SLUG.fullmatch(uploader_id.lower()):
        raise Blocked("VOD yayıncısı metadata üzerinden doğrulanamadı")
    if uploader_id.lower() != _channel(cfg):
        raise Blocked("VOD farklı bir Kick yayıncısına ait")
    if raw.get("is_live") is not None and type(raw["is_live"]) is not bool:
        raise Blocked("Kick VOD canlılık bilgisi doğrulanamadı")
    if raw.get("is_live") is True or raw.get("live_status") in ("is_live", "is_upcoming", "post_live"):
        raise SourceNotReady()
    duration = _number(raw.get("duration"), minimum=0.01, maximum=7 * 86400)
    timestamp = _number(raw.get("timestamp"), minimum=0, maximum=4102444800)
    date = raw.get("upload_date")
    if not isinstance(date, str) or not re.fullmatch(r"\d{8}", date):
        date = datetime.fromtimestamp(timestamp, timezone.utc).strftime("%Y%m%d") if timestamp is not None else None
    return {
        "id": expected_id, "url": url, "title": clean_text(raw.get("title") or "FiveM RP", 100) or "FiveM RP",
        "channel_slug": uploader_id.lower(), "channel_verified": True, "availability": "public",
        "duration": duration, "upload_date": date, "timestamp": timestamp,
    }


def _metadata(cfg, raw, url):
    result = _base_metadata(cfg, raw, url)
    chosen = _pick_format(raw)
    size = _number(chosen.get("filesize")) or _number(chosen.get("filesize_approx"))
    bitrate = _number(chosen.get("tbr"))
    if size is None and bitrate and result["duration"]:
        size = result["duration"] * bitrate * 1000 / 8
    result.update({
        "format_id": clean_text(chosen.get("format_id") or "", 80),
        "width": _number(chosen.get("width")), "height": _number(chosen.get("height")),
        "fps": _number(chosen.get("fps")), "vcodec": clean_text(chosen.get("vcodec") or "unknown", 80),
        "acodec": clean_text(chosen.get("acodec") or "unknown", 80),
        "bitrate_kbps": bitrate, "estimated_size": int(size) if size else None,
        "ext": chosen["ext"], "quality_policy": "highest_source_resolution_fps_no_recode",
    })
    return result


def _disk_full(exc):
    """Recognize numeric disk-full errors, including retained yt-dlp causes."""
    pending, seen = [exc], set()
    while pending and len(seen) < 32:
        current = pending.pop()
        if not isinstance(current, BaseException) or id(current) in seen:
            continue
        seen.add(id(current))
        if isinstance(current, OSError) and (
                current.errno == errno.ENOSPC or getattr(current, "winerror", None) in (39, 112)):
            return True
        pending.extend(getattr(current, name, None) for name in ("__cause__", "__context__", "cause"))
        pending.extend(getattr(current, "unexpected_errors", None) or ())
        original = getattr(current, "exc_info", None)
        if isinstance(original, tuple) and len(original) == 3:
            pending.append(original[1])
    return False


def _error(exc):
    # yt-dlp may wrap callback exceptions. Preserve typed control-flow causes;
    # a pause outranks storage/source waits, which outrank a network retry.
    pending, seen, deferred = [exc], set(), {}
    priority = (WaitingForSpace, SourceNotReady, Retry)
    while pending and len(seen) < 32:
        current = pending.pop()
        if not isinstance(current, BaseException) or id(current) in seen:
            continue
        seen.add(id(current))
        if isinstance(current, Paused):
            return current
        for kind in priority:
            if isinstance(current, kind):
                deferred.setdefault(kind, current)
                break
        pending.extend(getattr(current, name, None) for name in ("__cause__", "__context__", "cause"))
        pending.extend(getattr(current, "unexpected_errors", None) or ())
        original = getattr(current, "exc_info", None)
        if isinstance(original, tuple) and len(original) == 3:
            pending.append(original[1])
    for kind in priority:
        if kind in deferred:
            return deferred[kind]
    if isinstance(exc, (Blocked, Retry)):
        return exc
    message = str(exc).lower()
    if re.search(r"\b(?:401|403)\b", message) or any(x in message for x in (
            "cloudflare", "captcha", "challenge", "login required", "sign in", "subscriber", "private video")):
        return Blocked("Kick anonim VOD erişimini reddetti veya oturum gerektiriyor; erişim engeli aşılmadı")
    if re.search(r"\b(?:404|410)\b", message) or any(x in message for x in ("not available", "not found", "unavailable", "removed")):
        return Blocked("Kick VOD artık bulunamıyor veya herkese açık değil")
    if "429" in message or "rate limit" in message:
        return Retry("Kick istek sınırına ulaşıldı", retry_after=600)
    if isinstance(exc, (TimeoutError, ConnectionError, socket.gaierror)) or any(x in message for x in (
            "timed out", "timeout", "connection reset", "connection aborted", "temporary failure", "502", "503", "504")):
        return Retry("Kick VOD bağlantısında geçici hata", retry_after=60)
    return Blocked("Kick VOD okunamadı; bağlantıyı ve yt-dlp sürümünü kontrol edin")


def info(cfg, url):
    require_active(cfg)
    url = _check_url(cfg, url)
    deadline = _deadline(cfg, metadata=True)
    try:
        with _client(_options(cfg), deadline) as client:
            raw = client.extract_info(url, download=False, process=False)
            _check_deadline(deadline)
            return _metadata(cfg, raw, url)
    except Exception as exc:
        raise _error(exc) from None


def archive(cfg, limit=200):
    """Read a bounded provider listing; never claim a complete historical archive.

    yt-dlp's KickVideos extractor exposes one provider VOD-list response, without
    a pagination contract. Exhausting it means that returned listing was consumed,
    not that deleted/expired/older history has been recovered. The raw-row budget
    also bounds malformed or unexpectedly unending injected/extractor iterators.
    """
    require_active(cfg)
    channel = _channel(cfg)
    if type(limit) is not int or not 1 <= limit <= MAX_ARCHIVE_ITEMS:
        raise ValueError("Kick VOD tarama sınırı 1–500 olmalı")
    deadline = _deadline(cfg, metadata=True)
    try:
        with _client(_options(cfg, listing=True), deadline, listing=True) as client:
            result = client.extract_info(f"https://kick.com/{channel}/videos", download=False, process=False)
            if not isinstance(result, dict) or result.get("_type") != "playlist" or result.get("id") != channel:
                raise Blocked("Kick kanal arşivi doğrulanamadı")
            entries = result.get("entries")
            if entries is None or isinstance(entries, (str, bytes, dict)):
                raise Blocked("Kick arşiv yanıtı geçersiz")
            output, seen = [], set()
            scanned = excluded = 0
            raw_truncated = False
            for index, raw in enumerate(itertools.islice(entries, MAX_ARCHIVE_ROWS + 1)):
                _check_deadline(deadline)
                if index == MAX_ARCHIVE_ROWS:
                    raw_truncated = True
                    break
                scanned += 1
                if not isinstance(raw, dict):
                    raise Blocked("Kick arşiv girdisi geçersiz")
                if raw.get("availability") in ("private", "subscriber_only", "premium_only", "needs_auth", "unlisted") or raw.get("is_live") or raw.get("live_status") in ("is_live", "is_upcoming", "post_live"):
                    excluded += 1
                    continue
                entry_url, fragment = urldefrag(raw.get("url", ""))
                if fragment and not fragment.startswith("__youtubedl_smuggle="):
                    raise Blocked("Kick arşiv bağlantısı doğrulanamadı")
                url = _check_url(cfg, entry_url)
                item = _base_metadata(cfg, raw, url, entry=True)
                if item["id"] in seen:
                    raise Blocked("Kick arşiv yanıtı tekrar eden kimlikler içeriyor")
                seen.add(item["id"])
                output.append(item)
            output.sort(key=lambda item: (item.get("timestamp") or 0, item["id"]), reverse=True)
            return {"channel": channel, "url": f"https://kick.com/{channel}", "items": output[:limit],
                    "scanned_count": scanned, "excluded_count": excluded,
                    "available_count": len(output), "truncated": raw_truncated or len(output) > limit,
                    "limit": limit, "coverage": "provider_listing", "history_complete": False,
                    "provider_exhausted": not raw_truncated}
    except Exception as exc:
        raise _error(exc) from None


def recent(cfg, limit=10):
    """Compatibility helper for a short, flat list of completed public VODs."""
    if type(limit) is not int or not 1 <= limit <= 50:
        raise ValueError("Kick VOD kısa liste sınırı 1–50 olmalı")
    return archive(cfg, limit=limit)["items"]


def _read_state(path):
    try:
        if path.stat().st_size > 65536:
            raise ValueError
        value = json.loads(path.read_text(encoding="utf-8"))
        if not isinstance(value, dict):
            raise ValueError
        return value
    except (OSError, ValueError):
        raise Blocked("Kick indirme kayıt dosyası bozuk; yeni iş oluşturun") from None


def _format_identity(meta):
    return {key: meta.get(key) for key in ("format_id", "width", "height", "fps", "vcodec", "acodec", "ext")}


def _cached_metadata(cfg, meta, url):
    if (not isinstance(meta, dict) or meta.get("url") != url
            or meta.get("id") != url.rsplit("/", 1)[-1]
            or meta.get("channel_slug") != _channel(cfg) or meta.get("channel_verified") is not True
            or meta.get("availability") != "public" or meta.get("ext") not in EXTENSIONS
            or meta.get("quality_policy") != "highest_source_resolution_fps_no_recode"):
        raise Blocked("Kaydedilmiş Kick metadata kaynağı doğrulanamadı")
    for key, limit in (("title", 100), ("format_id", 80), ("vcodec", 80), ("acodec", 80)):
        value = meta.get(key)
        if not isinstance(value, str) or len(value) > limit or clean_text(value, limit) != value:
            raise Blocked("Kaydedilmiş Kick metadata metni geçersiz")
    for key in ("duration", "timestamp", "width", "height", "fps", "bitrate_kbps", "estimated_size"):
        if meta.get(key) is not None and _number(meta[key]) is None:
            raise Blocked("Kaydedilmiş Kick metadata sayısı geçersiz")
    if meta.get("upload_date") is not None and (
            not isinstance(meta["upload_date"], str) or not re.fullmatch(r"\d{8}", meta["upload_date"])):
        raise Blocked("Kaydedilmiş Kick VOD tarihi geçersiz")
    allowed = ("id", "url", "title", "channel_slug", "channel_verified", "availability",
               "duration", "upload_date", "timestamp", "format_id", "width", "height", "fps",
               "vcodec", "acodec", "bitrate_kbps", "estimated_size", "ext", "quality_policy")
    return {key: meta.get(key) for key in allowed}


def download(cfg, job, folder, progress=None):
    """Return (local source Path, safe metadata), preserving original media."""
    require_active(cfg)
    url = _check_url(cfg, job["source"])
    raw_folder = Path(folder)
    if _is_link_or_reparse(raw_folder):
        raise Blocked("Kick çıktı klasörü bağlantı dosyası olamaz")
    folder = raw_folder.resolve()
    folder.mkdir(parents=True, exist_ok=True)
    marker = folder / "kick-source-state.json"
    cap = cfg.get("max_download_bytes", 256_000_000_000)
    if type(cap) is not int or cap <= 0:
        raise Blocked("Kick indirme boyut sınırı geçersiz")
    if any(not _is_ordinary_file(p) or not p.resolve().is_relative_to(folder) for p in folder.glob("kick-source*")):
        raise Blocked("Kick çıktı klasöründe beklenmeyen dosya bağlantısı var")
    state = _read_state(marker) if marker.exists() else None
    if state and (state.get("version") != 1 or type(state.get("complete")) is not bool
                  or state.get("id") != url.rsplit("/", 1)[-1] or state.get("url") != url):
        raise Blocked("Kick VOD kaynağı değişmiş; yeni iş oluşturun")
    if state and state.get("complete"):
        name, metadata = state.get("file"), state.get("metadata")
        if not isinstance(name, str) or name not in {f"kick-source.{ext}" for ext in EXTENSIONS} or not isinstance(metadata, dict):
            raise Blocked("Kaydedilmiş Kick VOD bilgisi geçersiz")
        metadata = _cached_metadata(cfg, metadata, url)
        if state.get("format") != _format_identity(metadata):
            raise Blocked("Kaydedilmiş Kick VOD formatı doğrulanamadı")
        cached = folder / name
        if (not _is_ordinary_file(cached) or cached.stat().st_size != state.get("size")
                or cached.stat().st_mtime_ns != state.get("mtime_ns") or cached.stat().st_size > cap):
            raise Blocked("Kaydedilmiş Kick VOD eksik veya değiştirilmiş")
        digest = state.get("sha256")
        if not isinstance(digest, str) or not re.fullmatch(r"[0-9a-f]{64}", digest) or sha256(cached) != digest:
            raise Blocked("Kaydedilmiş Kick VOD içeriği doğrulanamadı")
        probe(cached)
        return cached, metadata
    if not state and any(folder.glob("kick-source.*")):
        raise Blocked("Sahibi doğrulanamayan kısmi Kick dosyası var; yeni iş oluşturun")
    deadline = _deadline(cfg)
    reserve = cfg.get("minimum_free_gb", 5)
    check_space(folder, 1024 * 1024, reserve)
    last_notice = 0.0
    estimated = None

    def hook(update):
        nonlocal last_notice
        _check_deadline(deadline)
        amount = _number(update.get("downloaded_bytes"), 0)
        total = _number(update.get("total_bytes"))
        if amount > cap or (total is not None and total > cap):
            raise Blocked("Kick VOD yapılandırılmış indirme boyut sınırını aştı")
        check_space(folder, 1024 * 1024, reserve)
        if progress and (time.monotonic() - last_notice >= 2 or update.get("status") == "finished"):
            last_notice = time.monotonic()
            progress({"stage": "downloading", "downloaded_bytes": int(amount), "total_bytes": int(total) if total else None})

    try:
        with _client(_options(cfg, folder=folder, hook=hook), deadline) as client:
            raw = client.extract_info(url, download=False, process=False)
            metadata = _metadata(cfg, raw, url)
            selected = _format_identity(metadata)
            if state and state.get("format") != selected:
                raise Blocked("Kısmi Kick VOD formatı değişmiş; yeni iş oluşturun")
            final = folder / f"kick-source.{metadata['ext']}"
            if _is_link_or_reparse(final) or (final.exists() and not _is_ordinary_file(final)):
                raise Blocked("Kick çıktı yolu bağlantı dosyası olamaz")
            estimated = metadata.get("estimated_size")
            if estimated and estimated > cap:
                raise Blocked("Kick VOD tahmini boyutu indirme sınırını aşıyor")
            partial_bytes = sum(p.stat().st_size for p in folder.glob("kick-source.*") if _is_ordinary_file(p))
            # Reserve the source plus prepared copy and small working margin.
            # Unknown size still has per-chunk disk/cap guards.
            check_space(folder, max(1024 * 1024, int((estimated or 0) * 2.3) - partial_bytes), reserve)
            atomic_json(marker, {"version": 1, "url": url, "id": metadata["id"], "format": selected, "complete": False})
            # Metadata may have completed after a pause. The worker's callback
            # reads persisted state again before the first media request starts.
            require_active(cfg)
            if progress:
                progress({"stage": "downloading", "downloaded_bytes": int(partial_bytes),
                          "total_bytes": int(estimated) if estimated else None})
            # Normal yt-dlp resume uses its .part/.ytdl state. The extractor is not
            # re-run here and no lower-quality fallback or recode is configured.
            client.process_ie_result(raw, download=True)
            _check_deadline(deadline)
            if not _is_ordinary_file(final) or not 0 < final.stat().st_size <= cap:
                raise Blocked("Kick indirmesi geçerli tam dosya üretmedi")
            actual = probe(final)
            expected = metadata.get("duration")
            if expected and abs(actual["duration"] - expected) > max(3, expected * 0.02):
                raise Blocked("İndirilen Kick VOD süresi kaynakla uyuşmuyor")
            if metadata.get("width") and actual["width"] != metadata["width"]:
                raise Blocked("İndirilen Kick VOD çözünürlüğü seçilen kaynakla uyuşmuyor")
            if metadata.get("height") and actual["height"] != metadata["height"]:
                raise Blocked("İndirilen Kick VOD çözünürlüğü seçilen kaynakla uyuşmuyor")
            if metadata.get("fps"):
                fps = _number(actual.get("nominal_fps"))
                if fps is None or abs(fps - metadata["fps"]) > max(0.05, metadata["fps"] * 0.002):
                    raise Blocked("İndirilen Kick VOD kare hızı seçilen kaynakla uyuşmuyor")
            stat = final.stat()
            atomic_json(marker, {
                "version": 1, "url": url, "id": metadata["id"], "format": selected,
                "complete": True, "file": final.name, "size": stat.st_size,
                "mtime_ns": stat.st_mtime_ns, "sha256": sha256(final), "metadata": metadata,
            })
            return final, metadata
    except Exception as exc:
        if not isinstance(exc, (Blocked, Retry)) and _disk_full(exc):
            wait = storage_wait(folder, reserve)
            if estimated:
                partial_after = sum(p.stat().st_size for p in folder.glob("kick-source.*") if _is_ordinary_file(p))
                remaining = max(1024 * 1024, int(estimated * 2.3) - partial_after)
                required = max(wait.required_bytes, wait.reserve_bytes + remaining)
                raise WaitingForSpace(required, wait.free_bytes, reserve_bytes=wait.reserve_bytes) from None
            raise wait from None
        raise _error(exc) from None
