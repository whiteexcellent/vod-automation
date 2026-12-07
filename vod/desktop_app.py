"""Lightweight Windows desktop companion for local server control and web panel access.

Uses Python standard library modules only (tkinter, urllib, subprocess,
webbrowser, threading) so it runs under .venv\\Scripts\\pythonw.exe without
extra packages or direct access to queue.sqlite.
"""

from __future__ import annotations

import argparse
import ipaddress
import json
import os
import subprocess
import sys
import threading
import urllib.error
import urllib.request
import webbrowser
from pathlib import Path
from urllib.parse import urlsplit

from . import startup
from .config import ROOT, load as load_config

MAX_STATUS_BYTES = 1024 * 1024
HTTP_TIMEOUT_SECONDS = 3.0
STOP_TIMEOUT_SECONDS = 10.0
MIN_ADMIN_TOKEN_LENGTH = 24
LOOPBACK_HOSTS = frozenset(("127.0.0.1", "localhost", "::1"))


class _NoRedirectHandler(urllib.request.HTTPRedirectHandler):
    """Refuse HTTP redirects so admin bearer credentials never cross hosts."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def _format_host(host):
    if ":" in host and not host.startswith("["):
        return f"[{host}]"
    return host


def validate_server_url(url):
    """Validate and normalize a local loopback or HTTPS remote server URL."""
    if not isinstance(url, str) or not url.strip() or len(url) > 500:
        raise ValueError("Geçerli bir sunucu adresi girin")
    raw = url.strip()
    if any(ord(ch) < 32 or ch.isspace() for ch in raw) or "\\" in raw or "%" in raw:
        raise ValueError("Sunucu adresinde geçersiz karakter var")
    parsed = urlsplit(raw)
    try:
        port = parsed.port
    except ValueError:
        raise ValueError("Sunucu port numarası geçersiz") from None
    host = (parsed.hostname or "").lower().rstrip(".")
    if not host or parsed.username is not None or parsed.password is not None:
        raise ValueError("Sunucu adresinde kullanıcı adı/parola bulunamaz")
    if parsed.query or parsed.fragment or parsed.path not in ("", "/"):
        raise ValueError("Sunucu adresi sorgu, parça veya alt yol içeremez")
    if port is not None and not 1 <= port <= 65535:
        raise ValueError("Sunucu port numarası 1–65535 aralığında olmalı")
    loopback = host in LOOPBACK_HOSTS
    try:
        ip = ipaddress.ip_address(host)
    except ValueError:
        ip = None
    if ip is not None:
        ip = getattr(ip, "ipv4_mapped", None) or ip
        loopback = ip.is_loopback
        if ip.is_unspecified or ip.is_multicast or ip.is_link_local:
            raise ValueError("Geçersiz veya yerel bağlantı/çoklu yayın IP adresi reddedildi")
    if parsed.scheme == "http":
        if not loopback:
            raise ValueError("Uzak sunucu bağlantısı yalnızca HTTPS destekler")
    elif parsed.scheme != "https":
        raise ValueError("Yalnızca HTTPS veya yerel loopback HTTP adresi desteklenir")
    netloc = _format_host(host) + (f":{port}" if port is not None else "")
    return f"{parsed.scheme}://{netloc}"


def resolve_local_base_url(cfg):
    """Build the local loopback URL matching the server's configured bind and port."""
    bind = str(cfg.get("bind") or "127.0.0.1").strip()
    port = cfg.get("port", 8787)
    if type(port) is not int or not 1 <= port <= 65535:
        raise ValueError("Yapılandırmadaki port değeri geçersiz")
    if bind in ("", "0.0.0.0"):
        host = "127.0.0.1"
    elif bind in ("::", "[::]"):
        host = "::1"
    else:
        host = bind.strip("[]")
    return validate_server_url(f"http://{_format_host(host)}:{port}")


def read_local_admin_token(cfg):
    """Read local admin bearer token from config or data_dir/admin-token.txt without mutating anything."""
    configured = cfg.get("admin_token")
    if isinstance(configured, str) and len(configured.strip()) >= MIN_ADMIN_TOKEN_LENGTH:
        return configured.strip()
    data_dir = cfg.get("data_dir")
    if not data_dir:
        return ""
    token_file = Path(data_dir) / "admin-token.txt"
    try:
        if not token_file.is_file() or token_file.is_symlink():
            return ""
        token = token_file.read_text(encoding="ascii").strip()
    except OSError:
        return ""
    return token if len(token) >= MIN_ADMIN_TOKEN_LENGTH else ""


def _http_get_json(url, *, token="", timeout=HTTP_TIMEOUT_SECONDS, opener=None):
    headers = {"Accept": "application/json"}
    if token:
        headers["Authorization"] = f"Bearer {token}"
    request = urllib.request.Request(url, headers=headers, method="GET")
    active_opener = opener or urllib.request.build_opener(_NoRedirectHandler())
    try:
        with active_opener.open(request, timeout=timeout) as response:
            status = getattr(response, "status", None) or response.getcode()
            raw = response.read(MAX_STATUS_BYTES + 1)
    except urllib.error.HTTPError as exc:
        return exc.code, None, f"HTTP {exc.code}"
    except (urllib.error.URLError, OSError, TimeoutError, ValueError) as exc:
        return None, None, type(exc).__name__
    if len(raw) > MAX_STATUS_BYTES:
        return status, None, "Yanıt boyutu sınırı aşıldı"
    try:
        data = json.loads(raw.decode("utf-8"))
    except (UnicodeError, json.JSONDecodeError):
        return status, None, "Geçersiz JSON yanıtı"
    if not isinstance(data, dict):
        return status, None, "Beklenmeyen JSON biçimi"
    return status, data, ""


def _summarize_status(payload):
    runtime_info = payload.get("runtime") if isinstance(payload.get("runtime"), dict) else {}
    queue = payload.get("queue") if isinstance(payload.get("queue"), dict) else {}
    disk = payload.get("disk") if isinstance(payload.get("disk"), dict) else {}
    warnings = payload.get("warnings") if isinstance(payload.get("warnings"), list) else []
    active_count = sum(
        int(queue.get(name, 0) or 0)
        for name in ("queued", "running", "retry", "prepared", "uploaded", "processing")
    )
    return {
        "version": payload.get("version", ""),
        "execution_profile": payload.get("execution_profile", ""),
        "channel_slug": payload.get("channel_slug", ""),
        "paused": runtime_info.get("paused"),
        "dry_run": payload.get("dry_run"),
        "disk": {"free_gb": disk.get("free_gb"), "total_gb": disk.get("total_gb")},
        "queue": queue,
        "active_jobs": active_count,
        "waiting_space": int(queue.get("waiting_space", 0) or 0),
        "completed_jobs": int(queue.get("completed", 0) or 0),
        "problem_jobs": int(queue.get("blocked", 0) or 0) + int(queue.get("failed", 0) or 0),
        "warnings": [str(item) for item in warnings[:10]],
    }


def probe_server(base_url, *, token="", timeout=HTTP_TIMEOUT_SECONDS, opener=None):
    """Query /health and /api/status safely without leaking bearer credentials."""
    clean_url = validate_server_url(base_url)
    health_code, health_body, health_err = _http_get_json(
        f"{clean_url}/health", timeout=timeout, opener=opener
    )
    if health_code is None:
        return {
            "url": clean_url,
            "reachable": False,
            "health_ok": False,
            "auth_state": "unreachable",
            "error": health_err or "Sunucuya ulaşılamadı",
            "status": None,
        }
    health_ok = health_code == 200 and isinstance(health_body, dict) and bool(health_body.get("ok"))
    if not health_ok:
        return {
            "url": clean_url,
            "reachable": True,
            "health_ok": False,
            "auth_state": "unhealthy",
            "error": health_err or f"Sağlık kontrolü başarısız (HTTP {health_code})",
            "status": None,
        }
    status_code, status_body, status_err = _http_get_json(
        f"{clean_url}/api/status", token=token, timeout=timeout, opener=opener
    )
    if status_code in (401, 403):
        return {
            "url": clean_url,
            "reachable": True,
            "health_ok": True,
            "auth_state": "unauthorized",
            "error": f"Yönetici anahtarı gerekli veya geçersiz (HTTP {status_code})",
            "status": None,
        }
    if status_code != 200 or status_body is None:
        return {
            "url": clean_url,
            "reachable": True,
            "health_ok": True,
            "auth_state": "status_error",
            "error": status_err or f"Durum alınamadı (HTTP {status_code})",
            "status": None,
        }
    return {
        "url": clean_url,
        "reachable": True,
        "health_ok": True,
        "auth_state": "authenticated",
        "error": "",
        "status": _summarize_status(status_body),
    }


def _local_python_executable(project_root=ROOT):
    venv_python = Path(project_root) / ".venv" / "Scripts" / "python.exe"
    if venv_python.is_file():
        return str(venv_python)
    sibling = Path(sys.executable).with_name("python.exe")
    if sibling.is_file():
        return str(sibling)
    return sys.executable


class LocalServerManager:
    """Manage a local `vod.app serve` subprocess started by this desktop session."""

    def __init__(self, project_root=ROOT, popen_fn=subprocess.Popen):
        self.project_root = Path(project_root)
        self._popen = popen_fn
        self._process = None
        self._config_path = None

    def is_running(self):
        return self._process is not None and self._process.poll() is None

    def build_command(self, config_path):
        python_exe = _local_python_executable(self.project_root)
        return [python_exe, "-u", "-m", "vod.app", "--config", str(Path(config_path).resolve()), "serve"]

    def start(self, config_path):
        if self.is_running():
            return {"started": False, "already_running": True, "pid": getattr(self._process, "pid", None)}
        resolved = Path(config_path).resolve()
        if not resolved.is_file():
            raise FileNotFoundError(f"Yapılandırma dosyası bulunamadı: {resolved}")
        argv = self.build_command(resolved)
        flags = getattr(subprocess, "CREATE_NO_WINDOW", 0x08000000) if sys.platform == "win32" else 0
        self._process = self._popen(
            argv,
            cwd=str(self.project_root),
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            shell=False,
            creationflags=flags,
        )
        self._config_path = resolved
        return {"started": True, "already_running": False, "pid": getattr(self._process, "pid", None)}

    def stop(self, timeout=STOP_TIMEOUT_SECONDS):
        process = self._process
        if process is None or process.poll() is not None:
            self._process = None
            return {"stopped": False, "was_running": False}
        process.terminate()
        try:
            process.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)
        self._process = None
        return {"stopped": True, "was_running": True}


class DesktopController:
    """Testable coordination layer between local/remote panel servers and Tk UI."""

    def __init__(self, config_path=None, *, project_root=ROOT, process_manager=None, opener=None, browser_open=None):
        self.project_root = Path(project_root)
        self.config_path = Path(config_path or self.project_root / "config.json").resolve()
        self.process_manager = process_manager or LocalServerManager(self.project_root)
        self._opener = opener
        self._browser_open = browser_open or webbrowser.open

    def resolve_target(self, *, mode="local", config_path=None, server_url="", remote_token=""):
        if mode not in ("local", "remote"):
            raise ValueError("Bağlantı modu 'local' veya 'remote' olmalıdır")
        target_cfg = Path(config_path).resolve() if config_path else self.config_path
        if mode == "remote":
            raw_url = str(server_url or "").strip()
            if not raw_url and target_cfg.is_file():
                cfg = load_config(target_cfg)
                raw_url = str(cfg.get("server_url") or "").strip()
            base_url = validate_server_url(raw_url)
            token = str(remote_token or os.environ.get("VOD_REMOTE_ADMIN_TOKEN", "")).strip()
            return {
                "mode": "remote",
                "base_url": base_url,
                "config_path": str(target_cfg),
                "config_exists": target_cfg.is_file(),
                "token": token,
            }
        cfg = load_config(target_cfg)
        base_url = resolve_local_base_url(cfg)
        token = read_local_admin_token(cfg)
        return {
            "mode": "local",
            "base_url": base_url,
            "config_path": str(target_cfg),
            "config_exists": target_cfg.is_file(),
            "token": token,
        }

    def check_status(self, *, mode="local", config_path=None, server_url="", remote_token=""):
        target = self.resolve_target(
            mode=mode, config_path=config_path, server_url=server_url, remote_token=remote_token
        )
        probe = probe_server(target["base_url"], token=target["token"], opener=self._opener)
        result = {
            "mode": target["mode"],
            "url": target["base_url"],
            "panel_url": f"{target['base_url']}/",
            "maintenance_url": f"{target['base_url']}/maintenance",
            "config_path": target["config_path"],
            "config_exists": target["config_exists"],
            "token_configured": bool(target["token"]),
            "local_process_running": self.process_manager.is_running(),
            "reachable": probe["reachable"],
            "health_ok": probe["health_ok"],
            "auth_state": probe["auth_state"],
            "error": probe["error"],
            "status": probe["status"],
        }
        if target["mode"] == "local":
            try:
                result["startup"] = startup.status(target["config_path"], self.project_root)
            except (ValueError, OSError, RuntimeError) as exc:
                result["startup"] = {"state": "error", "detail": str(exc)}
        return result

    def panel_urls(self, *, mode="local", config_path=None, server_url=""):
        target = self.resolve_target(mode=mode, config_path=config_path, server_url=server_url)
        return {
            "panel": f"{target['base_url']}/",
            "maintenance": f"{target['base_url']}/maintenance",
        }

    def open_panel(self, which="panel", *, mode="local", config_path=None, server_url=""):
        urls = self.panel_urls(mode=mode, config_path=config_path, server_url=server_url)
        if which not in urls:
            raise ValueError("Geçersiz panel hedefi")
        self._browser_open(urls[which], new=2)
        return urls[which]

    def start_local_server(self, config_path=None):
        target_cfg = Path(config_path).resolve() if config_path else self.config_path
        return self.process_manager.start(target_cfg)

    def stop_local_server(self):
        return self.process_manager.stop()

    def startup_status(self, config_path=None):
        target_cfg = Path(config_path).resolve() if config_path else self.config_path
        return startup.status(target_cfg, self.project_root)

    def startup_install(self, config_path=None):
        target_cfg = Path(config_path).resolve() if config_path else self.config_path
        return startup.install(target_cfg, self.project_root)

    def startup_remove(self, config_path=None):
        target_cfg = Path(config_path).resolve() if config_path else self.config_path
        return startup.remove(target_cfg, self.project_root)


class DesktopApp:
    """Thin Tkinter frontend delegating all business logic to DesktopController."""

    def __init__(self, controller, *, mode="local", server_url=""):
        import tkinter as tk
        from tkinter import messagebox, ttk

        self._tk = tk
        self._ttk = ttk
        self._messagebox = messagebox
        self.controller = controller
        self.root = tk.Tk()
        self.root.title("VOD Automation Studio — Masaüstü")
        self.root.minsize(560, 440)
        self._refresh_busy = False

        self.mode_var = tk.StringVar(value=mode if mode in ("local", "remote") else "local")
        self.config_var = tk.StringVar(value=str(controller.config_path))
        self.server_url_var = tk.StringVar(value=server_url)
        self.token_var = tk.StringVar(value="")

        self.conn_var = tk.StringVar(value="Hazır (yenileme bekleniyor)")
        self.runtime_var = tk.StringVar(value="—")
        self.queue_var = tk.StringVar(value="—")
        self.disk_var = tk.StringVar(value="—")
        self.startup_var = tk.StringVar(value="—")
        self.error_var = tk.StringVar(value="")

        self._build_ui()
        self._on_mode_change()
        self.root.protocol("WM_DELETE_WINDOW", self._on_close)
        self.refresh_async()

    def _build_ui(self):
        ttk = self._ttk
        frame = ttk.Frame(self.root, padding=14)
        frame.pack(fill="both", expand=True)

        mode_box = ttk.LabelFrame(frame, text="Bağlantı Modu", padding=10)
        mode_box.pack(fill="x", pady=(0, 8))
        ttk.Radiobutton(
            mode_box, text="Yerel Sunucu (local)", variable=self.mode_var, value="local",
            command=self._on_mode_change,
        ).pack(side="left", padx=(0, 16))
        ttk.Radiobutton(
            mode_box, text="Uzak Web Paneli (remote HTTPS)", variable=self.mode_var, value="remote",
            command=self._on_mode_change,
        ).pack(side="left")

        target_box = ttk.LabelFrame(frame, text="Hedef Ayarları", padding=10)
        target_box.pack(fill="x", pady=(0, 8))
        target_box.columnconfigure(1, weight=1)

        ttk.Label(target_box, text="Yapılandırma:").grid(row=0, column=0, sticky="w", pady=3)
        self.config_entry = ttk.Entry(target_box, textvariable=self.config_var)
        self.config_entry.grid(row=0, column=1, sticky="ew", padx=(8, 0), pady=3)

        ttk.Label(target_box, text="Uzak URL:").grid(row=1, column=0, sticky="w", pady=3)
        self.url_entry = ttk.Entry(target_box, textvariable=self.server_url_var)
        self.url_entry.grid(row=1, column=1, sticky="ew", padx=(8, 0), pady=3)

        ttk.Label(target_box, text="Uzak Anahtar:").grid(row=2, column=0, sticky="w", pady=3)
        self.token_entry = ttk.Entry(target_box, textvariable=self.token_var, show="*")
        self.token_entry.grid(row=2, column=1, sticky="ew", padx=(8, 0), pady=3)

        status_box = ttk.LabelFrame(frame, text="Canlı Durum", padding=10)
        status_box.pack(fill="both", expand=True, pady=(0, 8))
        status_box.columnconfigure(1, weight=1)
        rows = (
            ("Bağlantı:", self.conn_var),
            ("Çalışma:", self.runtime_var),
            ("Kuyruk:", self.queue_var),
            ("Disk:", self.disk_var),
            ("Başlangıç:", self.startup_var),
            ("Not:", self.error_var),
        )
        for idx, (label, var) in enumerate(rows):
            ttk.Label(status_box, text=label).grid(row=idx, column=0, sticky="nw", pady=2)
            ttk.Label(status_box, textvariable=var, wraplength=420).grid(
                row=idx, column=1, sticky="w", padx=(8, 0), pady=2
            )

        local_bar = ttk.Frame(frame)
        local_bar.pack(fill="x", pady=(0, 6))
        self.start_btn = ttk.Button(local_bar, text="Sunucuyu Başlat", command=self._start_server)
        self.start_btn.pack(side="left", padx=(0, 6))
        self.stop_btn = ttk.Button(local_bar, text="Sunucuyu Durdur", command=self._stop_server)
        self.stop_btn.pack(side="left", padx=(0, 6))
        self.startup_install_btn = ttk.Button(
            local_bar, text="Başlangıcı Kur", command=self._install_startup
        )
        self.startup_install_btn.pack(side="left", padx=(0, 6))
        self.startup_remove_btn = ttk.Button(
            local_bar, text="Başlangıcı Kaldır", command=self._remove_startup
        )
        self.startup_remove_btn.pack(side="left")

        action_bar = ttk.Frame(frame)
        action_bar.pack(fill="x")
        ttk.Button(action_bar, text="Durumu Yenile", command=self.refresh_async).pack(side="left", padx=(0, 6))
        ttk.Button(action_bar, text="Web Paneli (/)", command=lambda: self._open("panel")).pack(
            side="left", padx=(0, 6)
        )
        ttk.Button(
            action_bar, text="Bakım Paneli (/maintenance)", command=lambda: self._open("maintenance")
        ).pack(side="left")

    def _on_mode_change(self):
        is_local = self.mode_var.get() == "local"
        state_local = "normal" if is_local else "disabled"
        state_remote = "disabled" if is_local else "normal"
        self.config_entry.configure(state=state_local)
        self.url_entry.configure(state=state_remote)
        self.token_entry.configure(state=state_remote)
        for btn in (self.start_btn, self.stop_btn, self.startup_install_btn, self.startup_remove_btn):
            btn.configure(state=state_local)

    def _apply_status(self, result):
        self._refresh_busy = False
        if result.get("reachable"):
            auth = result.get("auth_state")
            conn_label = {
                "authenticated": f"Bağlı ({result['url']})",
                "unauthorized": f"Yetki gerekli ({result['url']})",
                "unhealthy": f"Sağlıksız ({result['url']})",
            }.get(auth, f"Erişildi ({result['url']})")
        else:
            conn_label = f"Erişilemiyor ({result['url']})"
        if result.get("local_process_running"):
            conn_label += " [Yerel süreç açık]"
        self.conn_var.set(conn_label)

        summary = result.get("status")
        if summary:
            paused_label = "Duraklatılmış" if summary.get("paused") else "Etkin"
            dry_label = "dry_run=true" if summary.get("dry_run") else "dry_run=false"
            self.runtime_var.set(f"{paused_label} · {dry_label} · profil={summary.get('execution_profile', '-')}")
            self.queue_var.set(
                f"etkin={summary.get('active_jobs', 0)}, "
                f"waiting_space={summary.get('waiting_space', 0)}, "
                f"tamamlanan={summary.get('completed_jobs', 0)}, "
                f"sorunlu={summary.get('problem_jobs', 0)}"
            )
            disk = summary.get("disk") or {}
            self.disk_var.set(f"{disk.get('free_gb', '?')} / {disk.get('total_gb', '?')} GB boş")
        else:
            self.runtime_var.set("—")
            self.queue_var.set("—")
            self.disk_var.set("—")

        boot = result.get("startup")
        if isinstance(boot, dict):
            self.startup_var.set(str(boot.get("state", "—")))
        else:
            self.startup_var.set("Uzak modda geçersiz")
        self.error_var.set(result.get("error") or "")

    def refresh_async(self):
        if self._refresh_busy:
            return
        self._refresh_busy = True
        mode = self.mode_var.get()
        cfg_path = self.config_var.get().strip() or None
        url = self.server_url_var.get().strip()
        token = self.token_var.get().strip()

        def worker():
            try:
                outcome = self.controller.check_status(
                    mode=mode, config_path=cfg_path, server_url=url, remote_token=token
                )
            except Exception as exc:
                outcome = {
                    "url": url or "-",
                    "reachable": False,
                    "auth_state": "invalid",
                    "local_process_running": self.controller.process_manager.is_running(),
                    "error": str(exc),
                    "status": None,
                }
            self.root.after(0, lambda: self._apply_status(outcome))

        threading.Thread(target=worker, daemon=True).start()

    def _start_server(self):
        try:
            self.controller.start_local_server(self.config_var.get().strip() or None)
        except Exception as exc:
            self._messagebox.showerror("Sunucu Başlatılamadı", str(exc))
            return
        self.root.after(700, self.refresh_async)

    def _stop_server(self):
        self.controller.stop_local_server()
        self.refresh_async()

    def _open(self, which):
        try:
            self.controller.open_panel(
                which,
                mode=self.mode_var.get(),
                config_path=self.config_var.get().strip() or None,
                server_url=self.server_url_var.get().strip(),
            )
        except Exception as exc:
            self._messagebox.showerror("Panel Açılamadı", str(exc))

    def _install_startup(self):
        if not self._messagebox.askyesno(
            "Windows Başlangıcı",
            "Mevcut kullanıcı oturum açtığında paneli gizli başlatmak için HKCU Run kaydı eklensin mi?",
        ):
            return
        try:
            self.controller.startup_install(self.config_var.get().strip() or None)
        except Exception as exc:
            self._messagebox.showerror("Başlangıç Hatası", str(exc))
            return
        self.refresh_async()

    def _remove_startup(self):
        if not self._messagebox.askyesno(
            "Windows Başlangıcı",
            "Bu projeye ait Windows oturum açılışı kaydı kaldırılsın mı?",
        ):
            return
        try:
            self.controller.startup_remove(self.config_var.get().strip() or None)
        except Exception as exc:
            self._messagebox.showerror("Başlangıç Hatası", str(exc))
            return
        self.refresh_async()

    def _on_close(self):
        if self.controller.process_manager.is_running():
            choice = self._messagebox.askyesnocancel(
                "Yerel Sunucu",
                "Bu pencereden başlatılan yerel sunucu kapatılsın mı?",
            )
            if choice is None:
                return
            if choice:
                self.controller.stop_local_server()
        self.root.destroy()

    def run(self):
        self.root.mainloop()


def parse_args(argv=None):
    parser = argparse.ArgumentParser(description="VOD Automation Studio Masaüstü Uygulaması")
    parser.add_argument("--config", help="Yerel ayar dosyası yolu (varsayılan: config.json)")
    parser.add_argument("--mode", choices=("local", "remote"), default="local")
    parser.add_argument("--server-url", default="", help="Uzak sunucu HTTPS adresi")
    parser.add_argument(
        "--check-only", action="store_true", help="Pencere açmadan durum JSON çıktısı ver"
    )
    return parser.parse_args(argv)


def main(argv=None):
    args = parse_args(argv)
    controller = DesktopController(args.config)
    if args.check_only:
        try:
            result = controller.check_status(
                mode=args.mode, config_path=args.config, server_url=args.server_url
            )
        except (ValueError, OSError) as exc:
            print(json.dumps({"ok": False, "error": str(exc)}, ensure_ascii=False, indent=2))
            return 2
        result["ok"] = True
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return 0
    app = DesktopApp(controller, mode=args.mode, server_url=args.server_url)
    app.run()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
