"""Run unittest with loopback-only Python networking and local media subprocesses.

This is a regression guard, not an operating-system firewall. It covers Python
socket/DNS calls, Python descendants, and the subprocesses used by this suite.
The browser suite has its own loopback request guard.
"""

from __future__ import annotations

import argparse
import contextlib
import ipaddress
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
LOG_ENV = "VOD_QA_OFFLINE_LOG"
BOOTSTRAP_ENV = "VOD_QA_OFFLINE_BOOTSTRAP"


class OfflineViolation(PermissionError):
    """An attempted operation is outside the offline test boundary."""


def _literal_loopback(value):
    if isinstance(value, bytes):
        try:
            value = value.decode("ascii")
        except UnicodeError:
            return None
    if not isinstance(value, str) or "%" in value:
        return None
    try:
        address = ipaddress.ip_address(value)
    except ValueError:
        return None
    mapped = getattr(address, "ipv4_mapped", None)
    return str(address) if address.is_loopback or (mapped and mapped.is_loopback) else None


def _local_host(value, family=0):
    if isinstance(value, bytes):
        value = value.decode("ascii", errors="replace")
    if isinstance(value, str) and value.lower() in ("localhost", "localhost."):
        return "::1" if family == socket.AF_INET6 else "127.0.0.1"
    return _literal_loopback(value)


def _argv(value):
    if isinstance(value, (list, tuple)):
        return [os.fsdecode(item) for item in value]
    if not isinstance(value, str):
        raise ValueError("Unsupported subprocess arguments")
    if os.name != "nt":
        raise ValueError("Shell command strings are not allowed")
    # CPython's Windows subprocess audit receives a quoted command line.
    import ctypes
    from ctypes import wintypes
    count = ctypes.c_int()
    parse = ctypes.WinDLL("shell32", use_last_error=True).CommandLineToArgvW
    parse.argtypes = [wintypes.LPCWSTR, ctypes.POINTER(ctypes.c_int)]
    parse.restype = ctypes.POINTER(wintypes.LPWSTR)
    pointer = parse(value, ctypes.byref(count))
    if not pointer:
        raise ValueError("Invalid Windows subprocess arguments")
    try:
        return [pointer[index] for index in range(count.value)]
    finally:
        free = ctypes.WinDLL("kernel32", use_last_error=True).LocalFree
        free.argtypes = [wintypes.HLOCAL]
        free.restype = wintypes.HLOCAL
        free(pointer)


def _executable(value):
    value = os.fsdecode(value)
    found = shutil.which(value) or value
    return os.path.normcase(os.path.realpath(found))


class OfflineGuard:
    def __init__(self, log_path=None, bootstrap=None):
        self.log_path = Path(log_path) if log_path else None
        self.bootstrap = os.fspath(bootstrap) if bootstrap else None
        self.violations = []
        self.python = _executable(sys.executable)
        self.media = {_executable(found): name for name in ("ffmpeg", "ffprobe")
                      if (found := shutil.which(name))}

    def _deny(self, event, reason):
        # Never record command arguments, source URLs, headers or credentials.
        record = {"event": event, "reason": reason, "pid": os.getpid()}
        self.violations.append(record)
        if self.log_path is not None:
            data = (json.dumps(record, ensure_ascii=True) + "\n").encode("utf-8")
            fd = os.open(self.log_path, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
            try:
                os.write(fd, data)
            finally:
                os.close(fd)
        raise OfflineViolation("Offline QA blocked " + reason)

    def _socket_address(self, event, sock, address):
        if getattr(sock, "family", None) == getattr(socket, "AF_UNIX", object()):
            return  # Local filesystem IPC; never an Internet destination.
        if (not isinstance(address, tuple) or not address
                or _literal_loopback(address[0]) is None):
            self._deny(event, "non-loopback socket operation")

    def _media_command(self, event, name, argv):
        # Network output URLs, URLs hidden in filter expressions, and UNC paths
        # are excluded as well as network inputs.
        for arg in argv[1:]:
            scheme = re.match(r"^([A-Za-z][A-Za-z0-9+.-]*):", arg)
            drive = bool(re.match(r"^[A-Za-z]:[\\/]", arg))
            if ("://" in arg or arg.startswith(("\\\\", "//"))
                    or (scheme and not drive and scheme[1] not in ("file", "pipe"))):
                self._deny(event, "network media arguments")
        whitelist_indices = [i for i, value in enumerate(argv) if value == "-protocol_whitelist"]
        for index in whitelist_indices:
            if index + 1 >= len(argv) or not set(argv[index + 1].split(",")) <= {"file", "pipe"}:
                self._deny(event, "network media protocols")
        if name == "ffprobe":
            if not whitelist_indices:
                self._deny(event, "unguarded media probe")
            return
        previous_input = 0
        inputs = 0
        for index, value in enumerate(argv):
            if value != "-i":
                continue
            inputs += 1
            options = argv[previous_input:index]
            if index + 1 >= len(argv):
                self._deny(event, "incomplete media input")
            source = argv[index + 1]
            synthetic = (len(options) >= 2 and options[-2:] == ["-f", "lavfi"]
                         and re.fullmatch(r"(?:testsrc2?|color|sine|anullsrc)(?:=[A-Za-z0-9_:.=/+-]+)?", source))
            guarded = any(previous_input <= position < index for position in whitelist_indices)
            if not synthetic and not guarded:
                self._deny(event, "unguarded media input")
            previous_input = index + 2
        if not inputs:
            self._deny(event, "unrecognized media command")

    def _subprocess(self, event, args):
        executable, command, _, environment = args
        try:
            argv = _argv(command)
            if not argv:
                raise ValueError
            program = _executable(executable or argv[0])
        except (TypeError, ValueError, OSError):
            self._deny(event, "unrecognized subprocess")
        if program == self.python:
            index = 1
            while index < len(argv):
                arg = argv[index]
                if arg in ("-c", "-m", "--") or not arg.startswith("-"):
                    break
                if arg in ("-W", "-X", "--check-hash-based-pycs"):
                    index += 2
                    continue
                if not arg.startswith("--") and any(flag in arg[1:] for flag in "EIS"):
                    self._deny(event, "Python child bypassing offline bootstrap")
                index += 1
            env = os.environ if environment is None else environment
            paths = os.fsdecode(env.get("PYTHONPATH", "")).split(os.pathsep)
            if (not self.bootstrap or not env.get(LOG_ENV)
                    or env.get(LOG_ENV) != str(self.log_path)
                    or env.get(BOOTSTRAP_ENV) != self.bootstrap
                    or self.bootstrap not in paths):
                self._deny(event, "unguarded Python child")
            return
        if program in self.media:
            self._media_command(event, self.media[program], argv)
            return
        self._deny(event, "unapproved subprocess")

    def audit(self, event, args):
        if event in ("socket.connect", "socket.bind", "socket.sendto", "socket.sendmsg"):
            self._socket_address(event, args[0], args[1])
        elif event in ("socket.getaddrinfo", "socket.gethostbyname", "socket.gethostbyname_ex",
                       "socket.gethostbyaddr"):
            if _literal_loopback(args[0]) is None:
                self._deny(event, "external name resolution")
        elif event == "socket.getnameinfo":
            if not isinstance(args[0], tuple) or _literal_loopback(args[0][0]) is None:
                self._deny(event, "external reverse name resolution")
        elif event == "subprocess.Popen":
            self._subprocess(event, args)
        elif event == "os.posix_spawn":
            # CPython 3.13 may use this optimization after the Popen audit.
            # A direct posix_spawn must meet the exact same child restrictions.
            executable, command, environment = args
            self._subprocess(event, (executable, command, None, environment))
        elif event in ("os.system", "os.exec", "os.spawn", "os.startfile", "os.startfile/2"):
            self._deny(event, "unapproved process launch")


def install_guard():
    old = getattr(sys, "_vod_qa_offline_guard", None)
    if old is not None:
        return old
    log_path, bootstrap = os.environ.get(LOG_ENV), os.environ.get(BOOTSTRAP_ENV)
    if not log_path or not bootstrap:
        raise RuntimeError("Offline runner must configure its log and bootstrap")
    guard = OfflineGuard(log_path, bootstrap)
    sys.addaudithook(guard.audit)
    # Resolve loopback names without consulting DNS. Native non-loopback
    # resolution is still blocked by the audit hook.
    original_addrinfo = socket.getaddrinfo
    original_byname = socket.gethostbyname
    original_byname_ex = socket.gethostbyname_ex
    original_byaddr = socket.gethostbyaddr
    original_nameinfo = socket.getnameinfo

    def addrinfo(host, port, family=0, type=0, proto=0, flags=0):
        local = _local_host(host, family)
        return original_addrinfo(local or host, port, family, type, proto, flags)

    def byname(host):
        local = _local_host(host)
        return original_byname(local or host)

    def byname_ex(host):
        local = _local_host(host)
        return ("localhost", [], [local]) if local else original_byname_ex(host)

    def byaddr(host):
        local = _local_host(host)
        return ("localhost", [], [local]) if local else original_byaddr(host)

    def nameinfo(address, flags):
        if isinstance(address, tuple) and _literal_loopback(address[0]):
            flags |= socket.NI_NUMERICHOST | socket.NI_NUMERICSERV
        return original_nameinfo(address, flags)

    socket.getaddrinfo, socket.gethostbyname = addrinfo, byname
    socket.gethostbyname_ex, socket.gethostbyaddr = byname_ex, byaddr
    socket.getnameinfo = nameinfo
    sys._vod_qa_offline_guard = guard
    return guard


def read_violations(path):
    path = Path(path)
    if not path.exists():
        return []
    if path.stat().st_size > 2 * 1024 * 1024:
        raise ValueError("Offline violation log exceeded its bounded report size")
    records = []
    for line in path.read_text(encoding="utf-8").splitlines():
        row = json.loads(line)
        if not isinstance(row, dict) or set(row) != {"event", "reason", "pid"}:
            raise ValueError("Invalid offline violation record")
        records.append(row)
    return records


SELF_CHECK = r'''
import json, os, socket, subprocess, sys
guard = getattr(sys, "_vod_qa_offline_guard", None)
assert guard is not None, "Offline bootstrap was not installed"
blocked = []
def denied(label, callback):
    before = len(guard.violations)
    try:
        callback()
    except PermissionError:
        pass
    else:
        raise AssertionError("Offline guard allowed " + label)
    assert len(guard.violations) == before + 1
    blocked.append(label)
denied("external DNS", lambda: socket.getaddrinfo("offline-probe.invalid", 443))
with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as connection:
    denied("external TCP", lambda: connection.connect(("198.51.100.23", 443)))
with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as connection:
    denied("external UDP", lambda: connection.sendto(b"blocked", ("198.51.100.23", 9)))
denied("unapproved process", lambda: subprocess.run(["curl", "--version"], capture_output=True))
denied("Python bootstrap bypass", lambda: subprocess.run([sys.executable, "-I", "-c", "pass"], capture_output=True))
child_code = (
    "import socket,sys; assert getattr(sys,'_vod_qa_offline_guard',None) is not None; "
    "socket.getaddrinfo('offline-child.invalid',443)"
)
child = subprocess.run([sys.executable, "-c", child_code], capture_output=True, timeout=10)
assert child.returncode != 0 and b"Offline QA blocked" in child.stderr
print(json.dumps({"passed":True,"direct_block_checks":blocked,"guarded_child":True}))
'''


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--pattern", default="test*.py", help="Unittest filename pattern")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="vod-offline-qa-") as temporary:
        folder = Path(temporary)
        bootstrap = folder / "bootstrap"
        bootstrap.mkdir()
        (bootstrap / "sitecustomize.py").write_text(
            "import os\ntry:\n    from offline_check import install_guard\n    install_guard()\n"
            "except BaseException:\n    os._exit(125)\n", encoding="utf-8")
        environment = dict(os.environ, PYTHONUTF8="1", PYTHONNOUSERSITE="1")
        environment[BOOTSTRAP_ENV] = str(bootstrap)
        environment["PYTHONPATH"] = os.pathsep.join(
            [str(bootstrap), str(ROOT / "tools"), str(ROOT)] +
            ([environment["PYTHONPATH"]] if environment.get("PYTHONPATH") else []))
        environment[LOG_ENV] = str(folder / "self-check.jsonl")
        # Every intentional negative probe runs with the guard already installed.
        check = subprocess.run([sys.executable, "-c", SELF_CHECK], cwd=ROOT, env=environment,
                               capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=20)
        if check.returncode != 0:
            print(json.dumps({"ok": False, "network_guard": {"policy": "loopback_only",
                  "active": False, "self_check": "failed"}, "error": "Offline guard self-check failed"}))
            print(check.stderr[-2000:], file=sys.stderr)
            return 1
        self_check = json.loads(check.stdout)
        self_check["expected_blocked_attempts"] = len(read_violations(environment[LOG_ENV]))
        environment[LOG_ENV] = str(folder / "violations.jsonl")
        os.environ.update(environment)
        guard = install_guard()
        sys.path.insert(0, str(ROOT))
        with contextlib.redirect_stdout(sys.stderr):
            suite = unittest.defaultTestLoader.discover(str(ROOT / "tests"), pattern=args.pattern)
            result = unittest.TextTestRunner(verbosity=2).run(suite)
        violations = read_violations(environment[LOG_ENV])
        # An I/O error writing the current process's violation log cannot turn
        # a blocked network attempt into a clean result.
        if len(violations) < len(guard.violations):
            violations = list(guard.violations)
        report = {
            "ok": result.wasSuccessful() and not violations,
            "tests_run": result.testsRun, "failures": len(result.failures),
            "errors": len(result.errors), "skipped": len(result.skipped),
            "network_guard": {
                "policy": "loopback_only", "active": True,
                "python_children_guarded": True,
                "subprocess_policy": "same Python with bootstrap; local FFmpeg/ffprobe",
                "blocked_attempts": len(violations), "violations": violations,
                "self_check": self_check,
                "scope": "Python socket/DNS and approved child processes; not an OS firewall",
            },
        }
        print(json.dumps(report, ensure_ascii=False, indent=2))
        return int(not report["ok"])


if __name__ == "__main__":
    raise SystemExit(main())
