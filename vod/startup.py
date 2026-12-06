"""Opt-in Windows user-logon registration; management never launches the app.

Only this installation's exact HKCU Run value is read or changed. Importing this
module, building a plan, and querying status do not create files, read the job
database, load credentials, or start a process. The separate runner preserves
the application's existing configuration and persisted pause state.
"""

from __future__ import annotations

import codecs
import contextlib
import hashlib
import json
import logging
from logging.handlers import RotatingFileHandler
import ntpath
import os
from pathlib import Path
import stat
import subprocess
import sys
import threading


ROOT = Path(__file__).resolve().parents[1]
RUN_KEY = r"Software\Microsoft\Windows\CurrentVersion\Run"
RUN_LIMIT = 260
LOG_BYTES = 1024 * 1024
LOG_BACKUPS = 3
RESTART_DELAYS = (10, 30, 60)
# A clean exit, argument/configuration refusal, or an intentional signal must
# not restart. Windows reports CTRL+C as an unsigned NTSTATUS in some versions.
STOP_CODES = frozenset((0, 2, 130, 143, 0xC000013A, -1073741510))


class StartupError(ValueError):
    """A safe, user-facing refusal; no conflicting registration is replaced."""

    def __init__(self, message, code="startup_error"):
        super().__init__(message)
        self.code = code


def _is_windows():
    return sys.platform == "win32"


def _path(value):
    raw = os.fspath(value)
    if (not isinstance(raw, str) or any(ord(char) < 32 or 0xD800 <= ord(char) <= 0xDFFF for char in raw)
            or '"' in raw or "%" in raw):
        raise StartupError("Başlangıç yolu denetim karakteri, çift tırnak veya % içeremez.", "invalid_path")
    # A logon launcher must use local files. Reject UNC/device paths before
    # resolving or stat-ing them, so even planning cannot probe a network share.
    if raw.startswith(("\\\\", "//")):
        raise StartupError("Başlangıç için ağ paylaşımı yerine yerel bir proje ve ayar dosyası kullanın.", "invalid_path")
    return Path(raw).resolve()


def plan(config_path=None, project_root=None):
    """Return a concrete, read-only launch plan, including failed prerequisites.

    An explicitly supplied relative config path follows normal CLI semantics:
    it is relative to the caller's current directory. The default is config.json
    in the project. Never resolve the venv executables to their base interpreter.
    """
    root = _path(project_root if project_root is not None else ROOT)
    config = _path(config_path if config_path is not None else root / "config.json")
    identity = hashlib.sha256(json.dumps(
        [ntpath.normcase(str(root)), ntpath.normcase(str(config))],
        ensure_ascii=True, separators=(",", ":")).encode("utf-8")).hexdigest()[:24]
    python = root / ".venv" / "Scripts" / "python.exe"
    pythonw = root / ".venv" / "Scripts" / "pythonw.exe"
    runner = root / "tools" / "startup_runner.py"
    launch_argv = [str(pythonw), str(runner), "--config", str(config)]
    app_argv = [str(python), "-u", "-m", "vod.app", "--config", str(config), "serve"]
    command = subprocess.list2cmdline(launch_argv)
    command_length = len(command.encode("utf-16-le")) // 2
    checks = {"python": python.is_file(), "pythonw": pythonw.is_file(),
              "runner": runner.is_file(), "application": (root / "vod" / "app.py").is_file(),
              "config": config.is_file(), "command_length": command_length <= RUN_LIMIT}
    labels = {"python": ".venv\\Scripts\\python.exe bulunamadı.",
              "pythonw": ".venv\\Scripts\\pythonw.exe bulunamadı.",
              "runner": "tools\\startup_runner.py bulunamadı.",
              "application": "vod\\app.py bulunamadı.",
              "config": "Seçilen ayar dosyası bulunamadı.",
              "command_length": "Windows Run komutu 260 karakteri aşıyor; kurulumdan önce daha kısa bir proje/ayar yolu kullanın."}
    issues = [labels[key] for key, ok in checks.items() if not ok]
    supported = _is_windows()
    if not supported:
        issues.insert(0, "Oturum açılışı kaydı yalnızca Windows'ta desteklenir.")
    return {"supported": supported, "ready": supported and all(checks.values()),
            "scope": "current_user_logon", "mechanism": "hkcu_run", "identity": identity,
            "value_name": "VOD Automation Studio " + identity,
            "registry_key": "HKEY_CURRENT_USER\\" + RUN_KEY,
            "project_root": str(root), "config_path": str(config),
            "launch_argv": launch_argv, "app_argv": app_argv, "command": command,
            "command_length": command_length, "command_limit": RUN_LIMIT,
            "working_directory": str(root), "log_dir": str(root / "data" / "startup" / identity),
            "checks": checks, "issues": issues,
            "starts_immediately": False, "changes_pause": False, "changes_dry_run": False,
            "boot_before_logon": False, "requires_admin": False, "requires_password": False,
            "restart_delays_seconds": list(RESTART_DELAYS),
            "log_max_bytes": LOG_BYTES, "log_backup_count": LOG_BACKUPS}


def _registry():
    if not _is_windows():
        raise StartupError("Oturum açılışı kaydı yalnızca Windows'ta desteklenir.", "unsupported")
    import winreg
    return winreg


def _access(reg, write=False):
    # Use the same view regardless of whether Python is 32-bit or 64-bit.
    return reg.KEY_QUERY_VALUE | (reg.KEY_SET_VALUE if write else 0) | getattr(reg, "KEY_WOW64_64KEY", 0)


def _query(reg, key, name):
    try:
        return reg.QueryValueEx(key, name)
    except FileNotFoundError:
        return None


def _read(reg, current):
    try:
        with reg.OpenKey(reg.HKEY_CURRENT_USER, RUN_KEY, 0, _access(reg)) as key:
            return _query(reg, key, current["value_name"])
    except FileNotFoundError:
        return None


def _owned(reg, value, current):
    return value == (current["command"], reg.REG_SZ)


def _describe(current, state, detail, **extra):
    return dict(current, state=state, installed=state == "installed", registered=state == "installed",
                enabled=None, detail=detail, **extra)


def _status(reg, value, current):
    if value is None:
        return _describe(current, "not_installed", "Bu proje ve ayar dosyası için oturum açılışı kaydı yok.")
    if _owned(reg, value, current):
        return _describe(current, "installed",
                         "Bu kullanıcının oturum açılışı kaydı mevcut. Windows Başlangıç Uygulamaları/ilke durumu ayrıca kontrol edilmelidir.")
    # Do not expose another application's value, which may contain credentials.
    return _describe(current, "conflict", "Aynı kayıt adı farklı bir komut veya tür içeriyor; değiştirilmedi.")


def status(config_path=None, project_root=None):
    """Read only our exact value; registration is not proof of OS enablement."""
    current = plan(config_path, project_root)
    if not current["supported"]:
        return _describe(current, "unsupported", "Oturum açılışı kaydı yalnızca Windows'ta desteklenir.")
    try:
        reg = _registry()
        return _status(reg, _read(reg, current), current)
    except (OSError, ImportError):
        return _describe(current, "unavailable", "Windows başlangıç kaydı okunamadı; herhangi bir değişiklik yapılmadı.")


def _is_link(info):
    return stat.S_ISLNK(info.st_mode) or bool(getattr(info, "st_file_attributes", 0) & 0x400)


def _safe_log_dir(current):
    root = Path(current["project_root"])
    folder = Path(current["log_dir"])
    if not folder.is_relative_to(root) or folder == root:
        raise StartupError("Başlangıç günlük yolu proje dışında olamaz.", "unsafe_log_path")
    # Refuse symlinks, junctions and other reparse points instead of following
    # one into a different folder. Only an explicit install/run creates these.
    info = root.lstat()
    if _is_link(info) or not stat.S_ISDIR(info.st_mode):
        raise StartupError("Proje günlük klasörü bağlantı olamaz.", "unsafe_log_path")
    path = root
    for name in folder.relative_to(root).parts:
        path = path / name
        path.mkdir(exist_ok=True)
        info = path.lstat()
        if _is_link(info) or not stat.S_ISDIR(info.st_mode):
            raise StartupError("Başlangıç günlük klasörü bağlantı veya dosya olamaz.", "unsafe_log_path")
    return folder


def _safe_file(path, allow_missing=True):
    try:
        info = path.lstat()
    except FileNotFoundError:
        if allow_missing:
            return
        raise
    if _is_link(info) or not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
        raise StartupError("Başlangıç günlüğü/kilidi normal, tek bağlantılı bir dosya olmalıdır.", "unsafe_log_path")


def _secure_open(path, binary=False):
    _safe_file(path)
    flags = os.O_CREAT | os.O_APPEND | (os.O_RDWR if binary else os.O_WRONLY) | getattr(os, "O_NOFOLLOW", 0)
    fd = os.open(path, flags, 0o600)
    try:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
            raise StartupError("Başlangıç günlüğü/kilidi güvenli biçimde açılamadı.", "unsafe_log_path")
        _safe_file(path, allow_missing=False)
        other = path.stat()
        if (info.st_dev, info.st_ino) != (other.st_dev, other.st_ino):
            raise StartupError("Başlangıç günlük yolu açılırken değişti.", "unsafe_log_path")
        if binary:
            return os.fdopen(fd, "a+b")
        return os.fdopen(fd, "a", encoding="utf-8", errors="replace")
    except BaseException:
        os.close(fd)
        raise


@contextlib.contextmanager
def _file_lock(current, name):
    folder = _safe_log_dir(current)
    handle = _secure_open(folder / name, binary=True)
    locked = False
    try:
        if os.fstat(handle.fileno()).st_size == 0:
            handle.write(b"0")
            handle.flush()
        handle.seek(0)
        try:
            if os.name == "nt":
                import msvcrt
                msvcrt.locking(handle.fileno(), msvcrt.LK_NBLCK, 1)
            else:
                import fcntl
                fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
            locked = True
        except OSError:
            raise StartupError("Bu başlangıç işlemi zaten başka bir süreçte çalışıyor.", "busy") from None
        yield
    finally:
        try:
            if locked:
                if os.name == "nt":
                    import msvcrt
                    handle.seek(0)
                    msvcrt.locking(handle.fileno(), msvcrt.LK_UNLCK, 1)
                else:
                    import fcntl
                    fcntl.flock(handle, fcntl.LOCK_UN)
        finally:
            handle.close()


def install(config_path=None, project_root=None):
    """Register future user logons only; never run, resume, or reconfigure."""
    current = plan(config_path, project_root)
    if not current["ready"]:
        raise StartupError(" ".join(current["issues"]), "not_ready" if current["supported"] else "unsupported")
    reg = _registry()
    try:
        # Refuse conflicts before even creating our management lock directory.
        previous = _read(reg, current)
        if previous is not None and not _owned(reg, previous, current):
            raise StartupError("Aynı başlangıç kaydı başka bir komuta ait; üzerine yazılmadı.", "conflict")
        with _file_lock(current, "registration.lock"):
            with reg.CreateKeyEx(reg.HKEY_CURRENT_USER, RUN_KEY, 0, _access(reg, True)) as key:
                previous = _query(reg, key, current["value_name"])
                if previous is not None and not _owned(reg, previous, current):
                    raise StartupError("Başlangıç kaydı değişti; üzerine yazılmadı.", "conflict")
                changed = previous is None
                if changed:
                    reg.SetValueEx(key, current["value_name"], 0, reg.REG_SZ, current["command"])
                observed = _query(reg, key, current["value_name"])
                if not _owned(reg, observed, current):
                    raise StartupError("Başlangıç kaydı yazma sırasında değişti; yeniden yazılmadı.", "changed")
                return dict(_status(reg, observed, current), changed=changed)
    except OSError:
        raise StartupError("Windows başlangıç kaydı yazılamadı; kayıt durumu yeniden kontrol edilmelidir.", "registry_error") from None


def remove(config_path=None, project_root=None):
    """Remove only the exact owned entry, even if its executable went missing.

    This does not stop a currently running application and never deletes the Run
    key, other values, logs, configuration, or queued work.
    """
    current = plan(config_path, project_root)
    if not current["supported"]:
        raise StartupError("Oturum açılışı kaydı yalnızca Windows'ta desteklenir.", "unsupported")
    reg = _registry()
    try:
        previous = _read(reg, current)
        if previous is None:
            return dict(_status(reg, None, current), changed=False)
        if not _owned(reg, previous, current):
            raise StartupError("Başlangıç kaydı beklenen komutla eşleşmiyor; silinmedi.", "conflict")
        with _file_lock(current, "registration.lock"):
            try:
                with reg.OpenKey(reg.HKEY_CURRENT_USER, RUN_KEY, 0, _access(reg, True)) as key:
                    previous = _query(reg, key, current["value_name"])
                    if previous is None:
                        return dict(_status(reg, None, current), changed=False)
                    if not _owned(reg, previous, current):
                        raise StartupError("Başlangıç kaydı değişti; silinmedi.", "conflict")
                    reg.DeleteValue(key, current["value_name"])
                    if _query(reg, key, current["value_name"]) is not None:
                        raise StartupError("Kaldırma sırasında başlangıç kaydı değişti; tekrar silinmedi.", "changed")
            except FileNotFoundError:
                return dict(_status(reg, None, current), changed=False)
        return dict(_status(reg, None, current), changed=True)
    except OSError:
        raise StartupError("Windows başlangıç kaydı kaldırılamadı; kayıt durumu yeniden kontrol edilmelidir.", "registry_error") from None


class _SafeRotatingHandler(RotatingFileHandler):
    def __init__(self, current):
        self.current = current
        folder = _safe_log_dir(current)
        self._check_files(folder / "startup.log")
        super().__init__(folder / "startup.log", maxBytes=LOG_BYTES, backupCount=LOG_BACKUPS,
                         encoding="utf-8", errors="replace")

    @staticmethod
    def _check_files(path):
        for file in [path, *(Path(str(path) + "." + str(index)) for index in range(1, LOG_BACKUPS + 1))]:
            _safe_file(file)

    def _open(self):
        _safe_log_dir(self.current)
        return _secure_open(Path(self.baseFilename))

    def doRollover(self):
        _safe_log_dir(self.current)
        self._check_files(Path(self.baseFilename))
        super().doRollover()


def _logger(current):
    logger = logging.getLogger("vod.startup." + current["identity"])
    logger.setLevel(logging.INFO)
    logger.propagate = False
    handler = _SafeRotatingHandler(current)
    handler.setFormatter(logging.Formatter("%(asctime)s %(levelname)s %(message)s"))
    logger.addHandler(handler)
    return logger, handler


def _run_child(current, logger):
    """Copy output in bounded chunks, never buffering an unbounded log line."""
    env = dict(os.environ, PYTHONIOENCODING="utf-8", PYTHONUNBUFFERED="1")
    # Preserve app secrets and any offline-test bootstrap while making the
    # selected project importable even if PYTHONSAFEPATH is set by the user.
    env["PYTHONPATH"] = current["project_root"] + (os.pathsep + env["PYTHONPATH"] if env.get("PYTHONPATH") else "")
    env.pop("PYTHONHOME", None)  # Do not redirect the selected venv to another Python installation.
    process = subprocess.Popen(current["app_argv"], cwd=current["working_directory"], env=env,
                               stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                               shell=False, close_fds=True,
                               creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0x08000000))
    try:
        with process.stdout as stream:
            read = getattr(stream, "read1", stream.read)
            decoder = codecs.getincrementaldecoder("utf-8")(errors="replace")
            while True:
                chunk = read(8192)
                if not chunk:
                    break
                decoded = decoder.decode(chunk)
                if decoded:
                    logger.info("%s", decoded.rstrip("\r\n"))
            tail = decoder.decode(b"", final=True)
            if tail:
                logger.info("%s", tail)
        return process.wait()
    except BaseException:
        if process.poll() is None:
            process.terminate()
            try:
                process.wait(timeout=15)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=5)
        raise


def supervise(current, logger, stop=None):
    """At most three crash retries per invocation; never retry clean stops."""
    stop = stop if stop is not None else threading.Event()
    for attempt in range(len(RESTART_DELAYS) + 1):
        if stop.is_set():
            return 0
        # Removal prevents subsequent crash retries. This only reads registry.
        if status(current["config_path"], current["project_root"])["state"] != "installed":
            logger.info("Oturum açılışı kaydı yok veya değişmiş; başlatıcı durdu.")
            return 2
        try:
            code = _run_child(current, logger)
        except OSError as exc:
            logger.error("Sunucu başlatılamadı (%s); tekrar denenmeyecek.", type(exc).__name__)
            return 2
        logger.info("Sunucu çıkış kodu: %s", code)
        if code in STOP_CODES or code < 0:
            return code
        if attempt == len(RESTART_DELAYS):
            logger.error("Oturum başına yeniden başlatma sınırına ulaşıldı; başlatıcı durdu.")
            return code
        delay = RESTART_DELAYS[attempt]
        logger.warning("Sunucu %s saniye sonra yeniden denenecek (%s/%s).", delay, attempt + 1, len(RESTART_DELAYS))
        if stop.wait(delay):
            return 0
    return 0


def run(config_path=None, project_root=None):
    """Entry point used only by the registered hidden Windows logon runner."""
    current = plan(config_path, project_root)
    if not current["ready"]:
        raise StartupError(" ".join(current["issues"]), "not_ready")
    if status(current["config_path"], current["project_root"])["state"] != "installed":
        raise StartupError("Bu başlatıcı için eşleşen oturum açılışı kaydı yok.", "not_installed")
    with _file_lock(current, "supervisor.lock"):
        logger, handler = _logger(current)
        try:
            # Validate without a DB constructor or any configuration write.
            from .config import load
            try:
                load(current["config_path"])
            except (OSError, ValueError, TypeError):
                logger.error("Ayar dosyası okunamadı veya geçersiz; başlatılmadı.")
                return 2
            logger.info("Oturum başlatıcısı çalışıyor; kayıtlı duraklatma ve dry_run ayarları korunur.")
            return supervise(current, logger)
        except KeyboardInterrupt:
            logger.info("Başlatıcı kullanıcı tarafından durduruldu.")
            return 130
        finally:
            logger.removeHandler(handler)
            handler.close()
