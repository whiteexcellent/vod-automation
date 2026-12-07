"""Encrypted local secret storage using Windows DPAPI, Fernet, or env references.

Supports transparent migration from existing plaintext config/OAuth JSON files,
fail-closed tampered-ciphertext rejection, and link-safe atomic persistence.
Error messages and status helpers never expose plaintext secrets or keys.
"""

from __future__ import annotations

import base64
import binascii
import ctypes
import json
import os
import re
import stat
import sys
import tempfile
from pathlib import Path

from .errors import Blocked

ENVELOPE_VERSION = 1
MAX_SECRET_FILE_BYTES = 256 * 1024
ENV_NAME_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")
CRYPTPROTECT_UI_FORBIDDEN = 0x1
REPARSE_POINT_ATTRIBUTE = 0x400
VALID_SCHEMES = frozenset(("auto", "dpapi", "fernet"))
ENVELOPE_SCHEMES = frozenset(("dpapi", "fernet"))


def _is_link_or_reparse(path):
    try:
        st = Path(path).lstat()
    except FileNotFoundError:
        return False
    return stat.S_ISLNK(st.st_mode) or bool(getattr(st, "st_file_attributes", 0) & REPARSE_POINT_ATTRIBUTE)


def _check_safe_secret_path(path, *, for_write=False):
    target = Path(path)
    if _is_link_or_reparse(target.parent):
        raise Blocked("Gizli dosya dizini sembolik bağlantı olamaz")
    if _is_link_or_reparse(target):
        raise Blocked("Gizli dosya sembolik bağlantı veya reparse point olamaz")
    try:
        st = target.lstat()
    except FileNotFoundError:
        if for_write:
            return target
        raise
    if not stat.S_ISREG(st.st_mode) or st.st_nlink != 1:
        raise Blocked("Gizli dosya yalnızca tek bağlantılı normal bir dosya olmalıdır")
    return target


def dpapi_available():
    """Return True when running on Windows with DPAPI support."""
    return sys.platform == "win32"


def fernet_key_configured():
    """Return True when VOD_SECRETS_KEY is set without inspecting or exposing it."""
    return bool(os.environ.get("VOD_SECRETS_KEY", "").strip())


def _dpapi_call(data, *, protect):
    if not dpapi_available():
        raise Blocked("Windows DPAPI yalnızca Windows üzerinde kullanılabilir")
    from ctypes import wintypes

    class _DataBlob(ctypes.Structure):
        _fields_ = [
            ("cbData", wintypes.DWORD),
            ("pbData", ctypes.POINTER(ctypes.c_ubyte)),
        ]

    crypt32 = ctypes.WinDLL("crypt32", use_last_error=True)
    kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)
    kernel32.LocalFree.argtypes = [ctypes.c_void_p]
    kernel32.LocalFree.restype = ctypes.c_void_p

    if protect:
        crypt32.CryptProtectData.argtypes = [
            ctypes.POINTER(_DataBlob), wintypes.LPCWSTR, ctypes.POINTER(_DataBlob),
            ctypes.c_void_p, ctypes.c_void_p, wintypes.DWORD, ctypes.POINTER(_DataBlob),
        ]
        crypt32.CryptProtectData.restype = wintypes.BOOL
    else:
        crypt32.CryptUnprotectData.argtypes = [
            ctypes.POINTER(_DataBlob), ctypes.POINTER(wintypes.LPWSTR), ctypes.POINTER(_DataBlob),
            ctypes.c_void_p, ctypes.c_void_p, wintypes.DWORD, ctypes.POINTER(_DataBlob),
        ]
        crypt32.CryptUnprotectData.restype = wintypes.BOOL

    raw = bytes(data)
    buffer = (ctypes.c_ubyte * max(1, len(raw))).from_buffer_copy(raw if raw else b"\x00")
    in_blob = _DataBlob(len(raw), buffer)
    out_blob = _DataBlob()
    if protect:
        ok = crypt32.CryptProtectData(
            ctypes.byref(in_blob), "vod-automation-secret", None, None, None,
            CRYPTPROTECT_UI_FORBIDDEN, ctypes.byref(out_blob),
        )
    else:
        ok = crypt32.CryptUnprotectData(
            ctypes.byref(in_blob), None, None, None, None,
            CRYPTPROTECT_UI_FORBIDDEN, ctypes.byref(out_blob),
        )
    if not ok:
        raise Blocked("Windows DPAPI gizli veriyi işleyemedi")
    try:
        return ctypes.string_at(out_blob.pbData, out_blob.cbData) if out_blob.cbData else b""
    finally:
        if out_blob.pbData:
            kernel32.LocalFree(out_blob.pbData)


def _fernet_instance():
    raw_key = os.environ.get("VOD_SECRETS_KEY", "").strip()
    if not raw_key:
        raise Blocked("Fernet şifrelemesi için VOD_SECRETS_KEY ortam değişkeni gerekir")
    try:
        from cryptography.fernet import Fernet
    except ImportError:
        raise Blocked("Fernet şifrelemesi için cryptography paketi kurulu olmalıdır") from None
    try:
        return Fernet(raw_key.encode("ascii"))
    except (ValueError, TypeError, UnicodeError):
        raise Blocked("VOD_SECRETS_KEY biçimi geçersiz") from None


def resolve_scheme(scheme="auto"):
    """Select an available protection scheme without falling back to plaintext."""
    if scheme not in VALID_SCHEMES:
        raise ValueError("Geçersiz şifreleme şeması; 'auto', 'dpapi' veya 'fernet' olmalıdır")
    if scheme != "auto":
        return scheme
    if fernet_key_configured():
        return "fernet"
    if dpapi_available():
        return "dpapi"
    raise Blocked("Şifreli saklama için Windows DPAPI veya VOD_SECRETS_KEY gerekir")


def protect_value(plaintext, scheme="auto"):
    """Encrypt a secret string using DPAPI or Fernet."""
    if not isinstance(plaintext, str):
        raise ValueError("Gizli değer metin olmalıdır")
    selected = resolve_scheme(scheme)
    raw = plaintext.encode("utf-8")
    if selected == "dpapi":
        cipher = _dpapi_call(raw, protect=True)
        return "dpapi:" + base64.b64encode(cipher).decode("ascii")
    token = _fernet_instance().encrypt(raw)
    return "fernet:" + token.decode("ascii")


def unprotect_value(value):
    """Resolve dpapi:, fernet:, or env: secret values transparently."""
    if not isinstance(value, str):
        raise ValueError("Gizli değer metin olmalıdır")
    if value.startswith("dpapi:"):
        encoded = value[6:]
        if not encoded:
            raise Blocked("DPAPI gizli verisi boş veya bozuk")
        try:
            cipher = base64.b64decode(encoded.encode("ascii"), validate=True)
            plain = _dpapi_call(cipher, protect=False)
            return plain.decode("utf-8")
        except (binascii.Error, UnicodeError, Blocked):
            raise Blocked("DPAPI gizli verisi bozuk veya bu kullanıcıda çözülemiyor") from None
    if value.startswith("fernet:"):
        token = value[7:]
        if not token:
            raise Blocked("Fernet gizli verisi boş veya bozuk")
        try:
            from cryptography.fernet import InvalidToken
        except ImportError:
            raise Blocked("Fernet çözümü için cryptography paketi kurulu olmalıdır") from None
        try:
            plain = _fernet_instance().decrypt(token.encode("ascii"))
            return plain.decode("utf-8")
        except (InvalidToken, ValueError, TypeError, UnicodeError, Blocked):
            raise Blocked("Fernet gizli verisi bozuk veya VOD_SECRETS_KEY eşleşmiyor") from None
    if value.startswith("env:"):
        var_name = value[4:]
        if not ENV_NAME_RE.fullmatch(var_name):
            raise ValueError("Ortam değişkeni adı geçersiz")
        resolved = os.environ.get(var_name)
        if not resolved:
            raise Blocked(f"Gerekli ortam değişkeni tanımlı değil: {var_name}")
        return resolved
    return value


def describe_value(value):
    """Return only the protection kind of a config value, never the secret."""
    if value is None or value == "":
        return "empty"
    if not isinstance(value, str):
        return "invalid"
    if value.startswith("dpapi:"):
        return "dpapi"
    if value.startswith("fernet:"):
        return "fernet"
    if value.startswith("env:"):
        return "env"
    return "plaintext"


def _load_json_dict(path):
    target = _check_safe_secret_path(path, for_write=False)
    with target.open("rb") as handle:
        raw = handle.read(MAX_SECRET_FILE_BYTES + 1)
    if len(raw) > MAX_SECRET_FILE_BYTES:
        raise Blocked("Gizli dosya boyut sınırı aşıldı")
    try:
        parsed = json.loads(raw.decode("utf-8-sig"))
    except (UnicodeError, json.JSONDecodeError):
        raise Blocked("Gizli JSON dosyası okunamadı veya bozuk") from None
    if not isinstance(parsed, dict):
        raise Blocked("Gizli JSON dosyası nesne biçiminde olmalıdır")
    return parsed


def read_secret_json_with_meta(path):
    """Read a plaintext or encrypted envelope JSON object and return (data, scheme)."""
    parsed = _load_json_dict(path)
    if "vod_secret_envelope" not in parsed:
        return parsed, "plaintext"
    if (set(parsed.keys()) != {"vod_secret_envelope", "scheme", "ciphertext"}
            or type(parsed.get("vod_secret_envelope")) is not int
            or parsed["vod_secret_envelope"] != ENVELOPE_VERSION
            or parsed.get("scheme") not in ENVELOPE_SCHEMES
            or not isinstance(parsed.get("ciphertext"), str)
            or not parsed["ciphertext"]):
        raise Blocked("Şifreli gizli dosya zarfı geçersiz veya bozulmuş")
    scheme = parsed["scheme"]
    plaintext = unprotect_value(f"{scheme}:{parsed['ciphertext']}")
    try:
        inner = json.loads(plaintext)
    except (ValueError, TypeError):
        raise Blocked("Çözülen gizli JSON içeriği geçersiz") from None
    if not isinstance(inner, dict):
        raise Blocked("Çözülen gizli JSON nesne biçiminde olmalıdır")
    return inner, scheme


def read_secret_json(path):
    """Read a plaintext or encrypted envelope JSON object safely."""
    data, _ = read_secret_json_with_meta(path)
    return data


def write_plain_json_atomic(path, data):
    """Write a JSON dictionary atomically with link checks and restricted POSIX mode."""
    if not isinstance(data, dict):
        raise ValueError("JSON verisi nesne olmalıdır")
    target = Path(path)
    target.parent.mkdir(parents=True, exist_ok=True)
    _check_safe_secret_path(target, for_write=True)
    contents = json.dumps(data, ensure_ascii=False, indent=2, allow_nan=False) + "\n"
    fd, temporary = tempfile.mkstemp(prefix=target.name + ".", suffix=".tmp", dir=target.parent)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write(contents)
            handle.flush()
            os.fsync(handle.fileno())
        if os.name == "posix":
            os.chmod(temporary, 0o600)
        os.replace(temporary, target)
    finally:
        Path(temporary).unlink(missing_ok=True)


def write_secret_json(path, data, scheme="auto"):
    """Encrypt a JSON dictionary into an atomic secret envelope without plaintext fallback."""
    if not isinstance(data, dict):
        raise ValueError("Şifrelenecek JSON verisi nesne olmalıdır")
    target = Path(path)
    target.parent.mkdir(parents=True, exist_ok=True)
    _check_safe_secret_path(target, for_write=True)
    plaintext = json.dumps(data, ensure_ascii=False, separators=(",", ":"), allow_nan=False)
    protected = protect_value(plaintext, scheme=scheme)
    actual_scheme, _, ciphertext = protected.partition(":")
    envelope = {
        "vod_secret_envelope": ENVELOPE_VERSION,
        "scheme": actual_scheme,
        "ciphertext": ciphertext,
    }
    write_plain_json_atomic(target, envelope)
    return actual_scheme


def describe_file(path):
    """Return file protection state ('missing', 'dpapi', 'fernet', 'plaintext', or 'invalid')."""
    target = Path(path)
    if _is_link_or_reparse(target.parent) or _is_link_or_reparse(target):
        return "invalid"
    if not target.exists():
        return "missing"
    try:
        parsed = _load_json_dict(target)
    except (Blocked, OSError):
        return "invalid"
    if "vod_secret_envelope" not in parsed:
        return "plaintext"
    if (set(parsed.keys()) == {"vod_secret_envelope", "scheme", "ciphertext"}
            and type(parsed.get("vod_secret_envelope")) is int
            and parsed["vod_secret_envelope"] == ENVELOPE_VERSION
            and parsed.get("scheme") in ENVELOPE_SCHEMES
            and isinstance(parsed.get("ciphertext"), str)
            and bool(parsed["ciphertext"])):
        return parsed["scheme"]
    return "invalid"
