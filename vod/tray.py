"""Windows system-tray controller and multi-size icon generator (stdlib ctypes + Pillow)."""

from __future__ import annotations

import ctypes
import os
import sys
import tempfile
import threading
from pathlib import Path

ICON_PATH = Path(__file__).resolve().parent / "assets" / "vod_studio.ico"

WM_NULL = 0x0000
WM_DESTROY = 0x0002
WM_CLOSE = 0x0010
WM_LBUTTONUP = 0x0202
WM_LBUTTONDBLCLK = 0x0203
WM_RBUTTONUP = 0x0205
WM_APP = 0x8000
WM_TRAYICON = WM_APP + 20

NIM_ADD = 0x00000000
NIM_MODIFY = 0x00000001
NIM_DELETE = 0x00000002
NIF_MESSAGE = 0x00000001
NIF_ICON = 0x00000002
NIF_TIP = 0x00000004

IMAGE_ICON = 1
LR_LOADFROMFILE = 0x0010
LR_DEFAULTSIZE = 0x0040
IDI_APPLICATION = 32512

MF_STRING = 0x0000
MF_SEPARATOR = 0x0800
TPM_LEFTALIGN = 0x0000
TPM_BOTTOMALIGN = 0x0020
TPM_RIGHTBUTTON = 0x0002
TPM_RETURNCMD = 0x0100

CMD_TOGGLE_WINDOW = 1001
CMD_OPEN_PANEL = 1002
CMD_OPEN_MAINTENANCE = 1003
CMD_TOGGLE_SERVER = 1004
CMD_QUIT = 1005


def ensure_icon(path=ICON_PATH):
    """Create the multi-size VOD Automation Studio .ico asset atomically if missing."""
    target = Path(path)
    if target.is_file():
        return target
    from PIL import Image, ImageDraw

    target.parent.mkdir(parents=True, exist_ok=True)
    size = 256
    img = Image.new("RGBA", (size, size), (0, 0, 0, 0))
    draw = ImageDraw.Draw(img)

    # Dark rounded tile (#0C121B) with Kick green border (#53FC18).
    draw.rounded_rectangle((8, 8, 247, 247), radius=48, fill=(12, 18, 27, 255), outline=(83, 252, 24, 255), width=16)

    # Bold geometric "V" + "S" monogram in #53FC18 so all icon sizes (16..64) stay sharp.
    green = (83, 252, 24, 255)
    # "V" on the left
    draw.line([(48, 76), (84, 180), (120, 76)], fill=green, width=22, joint="curve")
    # Crisp white highlight dot
    draw.ellipse((110, 174, 128, 192), fill=(242, 247, 252, 255))
    # Geometric "S" on the right
    draw.line(
        [(204, 86), (156, 86), (148, 124), (204, 134), (196, 178), (144, 178)],
        fill=green,
        width=22,
        joint="curve",
    )

    fd, temporary = tempfile.mkstemp(prefix=target.name + ".", suffix=".tmp", dir=target.parent)
    os.close(fd)
    try:
        img.save(temporary, format="ICO", sizes=[(16, 16), (32, 32), (48, 48), (64, 64)])
        os.replace(temporary, target)
    finally:
        Path(temporary).unlink(missing_ok=True)
    return target


class TrayController:
    """Native Windows Shell_NotifyIconW tray controller with thread-safe UI dispatch."""

    def __init__(
        self,
        *,
        on_show_window,
        on_toggle_window,
        on_open_panel,
        on_open_maintenance,
        on_toggle_server,
        on_quit,
        dispatch=None,
        is_server_running=None,
        icon_path=ICON_PATH,
        tooltip="VOD Automation Studio",
        panel_label="Ana Web Panelini Aç (8787)",
    ):
        self.on_show_window = on_show_window
        self.on_toggle_window = on_toggle_window
        self.on_open_panel = on_open_panel
        self.on_open_maintenance = on_open_maintenance
        self.on_toggle_server = on_toggle_server
        self.on_quit = on_quit
        self._dispatch = dispatch or (lambda fn: fn())
        self._is_server_running = is_server_running or (lambda: False)
        self.icon_path = Path(icon_path)
        self.tooltip = str(tooltip)[:127]
        self.panel_label = str(panel_label)

        self._thread = None
        self._hwnd = None
        self._hicon = None
        self._ready = threading.Event()
        self._stop_event = threading.Event()
        self._active = False
        self._start_error = ""

    @property
    def active(self):
        return self._active and self._thread is not None and self._thread.is_alive()

    @property
    def start_error(self):
        return self._start_error

    def _invoke(self, callback):
        if callback is not None:
            self._dispatch(callback)

    def handle_command(self, command_id):
        """Route a tray menu selection or double-click action cleanly."""
        mapping = {
            CMD_TOGGLE_WINDOW: self.on_toggle_window,
            CMD_OPEN_PANEL: self.on_open_panel,
            CMD_OPEN_MAINTENANCE: self.on_open_maintenance,
            CMD_TOGGLE_SERVER: self.on_toggle_server,
            CMD_QUIT: self.on_quit,
        }
        cb = mapping.get(command_id)
        if cb is not None:
            self._invoke(cb)

    def menu_items(self):
        server_text = "Sunucuyu Durdur" if self._is_server_running() else "Sunucuyu Başlat"
        return [
            (CMD_TOGGLE_WINDOW, "Pencereyi Göster / Gizle"),
            (CMD_OPEN_PANEL, self.panel_label),
            (CMD_OPEN_MAINTENANCE, "Bakım Panelini Aç (/maintenance)"),
            (CMD_TOGGLE_SERVER, server_text),
            (None, None),
            (CMD_QUIT, "Tamamen Çık"),
        ]

    def start(self, timeout=3.0):
        if sys.platform != "win32":
            self._start_error = "System tray yalnızca Windows üzerinde desteklenir"
            return False
        if self.active:
            return True
        self._stop_event.clear()
        self._ready.clear()
        self._start_error = ""
        try:
            ensure_icon(self.icon_path)
        except Exception as exc:
            self._start_error = f"Simge oluşturulamadı: {type(exc).__name__}"
        self._thread = threading.Thread(target=self._run_loop, name="vod-tray", daemon=True)
        self._thread.start()
        self._ready.wait(timeout=timeout)
        return self._active

    def stop(self, timeout=3.0):
        self._stop_event.set()
        hwnd = self._hwnd
        if sys.platform == "win32" and hwnd:
            try:
                user32 = ctypes.WinDLL("user32", use_last_error=True)
                user32.PostMessageW.argtypes = [
                    ctypes.wintypes.HWND, ctypes.wintypes.UINT,
                    ctypes.wintypes.WPARAM, ctypes.wintypes.LPARAM,
                ]
                user32.PostMessageW(hwnd, WM_CLOSE, 0, 0)
            except Exception:
                pass
        if self._thread is not None and self._thread.is_alive():
            self._thread.join(timeout=timeout)
        self._active = False
        self._hwnd = None

    def _run_loop(self):
        from ctypes import wintypes

        LRESULT = ctypes.c_ssize_t
        WNDPROC = ctypes.WINFUNCTYPE(LRESULT, wintypes.HWND, wintypes.UINT, wintypes.WPARAM, wintypes.LPARAM)

        class WNDCLASSEXW(ctypes.Structure):
            _fields_ = [
                ("cbSize", wintypes.UINT),
                ("style", wintypes.UINT),
                ("lpfnWndProc", WNDPROC),
                ("cbClsExtra", ctypes.c_int),
                ("cbWndExtra", ctypes.c_int),
                ("hInstance", wintypes.HINSTANCE),
                ("hIcon", wintypes.HICON),
                ("hCursor", wintypes.HANDLE),
                ("hbrBackground", wintypes.HBRUSH),
                ("lpszMenuName", wintypes.LPCWSTR),
                ("lpszClassName", wintypes.LPCWSTR),
                ("hIconSm", wintypes.HICON),
            ]

        class _GUID(ctypes.Structure):
            _fields_ = [
                ("Data1", wintypes.DWORD),
                ("Data2", wintypes.WORD),
                ("Data3", wintypes.WORD),
                ("Data4", ctypes.c_ubyte * 8),
            ]

        class NOTIFYICONDATAW(ctypes.Structure):
            _fields_ = [
                ("cbSize", wintypes.DWORD),
                ("hWnd", wintypes.HWND),
                ("uID", wintypes.UINT),
                ("uFlags", wintypes.UINT),
                ("uCallbackMessage", wintypes.UINT),
                ("hIcon", wintypes.HICON),
                ("szTip", ctypes.c_wchar * 128),
                ("dwState", wintypes.DWORD),
                ("dwStateMask", wintypes.DWORD),
                ("szInfo", ctypes.c_wchar * 256),
                ("uTimeoutOrVersion", wintypes.UINT),
                ("szInfoTitle", ctypes.c_wchar * 64),
                ("dwInfoFlags", wintypes.DWORD),
                ("guidItem", _GUID),
                ("hBalloonIcon", wintypes.HICON),
            ]

        user32 = ctypes.WinDLL("user32", use_last_error=True)
        kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)
        shell32 = ctypes.WinDLL("shell32", use_last_error=True)

        kernel32.GetModuleHandleW.argtypes = [wintypes.LPCWSTR]
        kernel32.GetModuleHandleW.restype = wintypes.HMODULE
        user32.DefWindowProcW.argtypes = [wintypes.HWND, wintypes.UINT, wintypes.WPARAM, wintypes.LPARAM]
        user32.DefWindowProcW.restype = LRESULT
        user32.RegisterClassExW.argtypes = [ctypes.POINTER(WNDCLASSEXW)]
        user32.RegisterClassExW.restype = wintypes.ATOM
        user32.UnregisterClassW.argtypes = [wintypes.LPCWSTR, wintypes.HINSTANCE]
        user32.UnregisterClassW.restype = wintypes.BOOL
        user32.CreateWindowExW.argtypes = [
            wintypes.DWORD, wintypes.LPCWSTR, wintypes.LPCWSTR, wintypes.DWORD,
            ctypes.c_int, ctypes.c_int, ctypes.c_int, ctypes.c_int,
            wintypes.HWND, wintypes.HMENU, wintypes.HINSTANCE, wintypes.LPVOID,
        ]
        user32.CreateWindowExW.restype = wintypes.HWND
        user32.DestroyWindow.argtypes = [wintypes.HWND]
        user32.DestroyWindow.restype = wintypes.BOOL
        user32.PostQuitMessage.argtypes = [ctypes.c_int]
        user32.GetMessageW.argtypes = [ctypes.POINTER(wintypes.MSG), wintypes.HWND, wintypes.UINT, wintypes.UINT]
        user32.GetMessageW.restype = wintypes.BOOL
        user32.TranslateMessage.argtypes = [ctypes.POINTER(wintypes.MSG)]
        user32.DispatchMessageW.argtypes = [ctypes.POINTER(wintypes.MSG)]
        user32.DispatchMessageW.restype = LRESULT
        user32.LoadImageW.argtypes = [
            wintypes.HINSTANCE, wintypes.LPCWSTR, wintypes.UINT, ctypes.c_int, ctypes.c_int, wintypes.UINT,
        ]
        user32.LoadImageW.restype = wintypes.HANDLE
        user32.LoadIconW.argtypes = [wintypes.HINSTANCE, wintypes.LPCWSTR]
        user32.LoadIconW.restype = wintypes.HICON
        user32.DestroyIcon.argtypes = [wintypes.HICON]
        user32.CreatePopupMenu.restype = wintypes.HMENU
        user32.AppendMenuW.argtypes = [wintypes.HMENU, wintypes.UINT, wintypes.UINT, wintypes.LPCWSTR]
        user32.TrackPopupMenu.argtypes = [
            wintypes.HMENU, wintypes.UINT, ctypes.c_int, ctypes.c_int, ctypes.c_int,
            wintypes.HWND, ctypes.c_void_p,
        ]
        user32.TrackPopupMenu.restype = wintypes.BOOL
        user32.DestroyMenu.argtypes = [wintypes.HMENU]
        user32.SetForegroundWindow.argtypes = [wintypes.HWND]
        user32.GetCursorPos.argtypes = [ctypes.POINTER(wintypes.POINT)]
        user32.PostMessageW.argtypes = [wintypes.HWND, wintypes.UINT, wintypes.WPARAM, wintypes.LPARAM]
        user32.RegisterWindowMessageW.argtypes = [wintypes.LPCWSTR]
        user32.RegisterWindowMessageW.restype = wintypes.UINT
        shell32.Shell_NotifyIconW.argtypes = [wintypes.DWORD, ctypes.POINTER(NOTIFYICONDATAW)]
        shell32.Shell_NotifyIconW.restype = wintypes.BOOL
        wm_taskbar_created = user32.RegisterWindowMessageW("TaskbarCreated")
        nid_ref = [None]

        def show_context_menu(hwnd):
            hmenu = user32.CreatePopupMenu()
            if not hmenu:
                return
            try:
                for cmd_id, label in self.menu_items():
                    if cmd_id is None:
                        user32.AppendMenuW(hmenu, MF_SEPARATOR, 0, None)
                    else:
                        user32.AppendMenuW(hmenu, MF_STRING, cmd_id, label)
                pt = wintypes.POINT()
                user32.GetCursorPos(ctypes.byref(pt))
                user32.SetForegroundWindow(hwnd)
                selected = user32.TrackPopupMenu(
                    hmenu, TPM_LEFTALIGN | TPM_BOTTOMALIGN | TPM_RIGHTBUTTON | TPM_RETURNCMD,
                    pt.x, pt.y, 0, hwnd, None,
                )
                user32.PostMessageW(hwnd, WM_NULL, 0, 0)
                if selected:
                    self.handle_command(int(selected))
            finally:
                user32.DestroyMenu(hmenu)

        def wnd_proc(hwnd, msg, wparam, lparam):
            if wm_taskbar_created and msg == wm_taskbar_created and nid_ref[0] is not None:
                shell32.Shell_NotifyIconW(NIM_ADD, ctypes.byref(nid_ref[0]))
                return 0
            if msg == WM_TRAYICON:
                event = int(lparam) & 0xFFFF
                if event in (WM_LBUTTONUP, WM_LBUTTONDBLCLK):
                    self._invoke(self.on_show_window)
                elif event == WM_RBUTTONUP:
                    show_context_menu(hwnd)
                return 0
            if msg == WM_CLOSE:
                user32.DestroyWindow(hwnd)
                return 0
            if msg == WM_DESTROY:
                user32.PostQuitMessage(0)
                return 0
            return user32.DefWindowProcW(hwnd, msg, wparam, lparam)

        wnd_proc_cb = WNDPROC(wnd_proc)
        hinst = kernel32.GetModuleHandleW(None)
        class_name = f"VODStudioTray_{os.getpid()}_{id(self)}"

        wc = WNDCLASSEXW()
        wc.cbSize = ctypes.sizeof(WNDCLASSEXW)
        wc.lpfnWndProc = wnd_proc_cb
        wc.hInstance = hinst
        wc.lpszClassName = class_name
        atom = user32.RegisterClassExW(ctypes.byref(wc))
        if not atom:
            self._start_error = "Tepsi pencere sınıfı kaydedilemedi"
            self._ready.set()
            return

        hwnd = None
        hicon = None
        icon_added = False
        try:
            hwnd = user32.CreateWindowExW(
                0, class_name, "VOD Automation Studio Tray", 0, 0, 0, 0, 0, None, None, hinst, None
            )
            if not hwnd:
                self._start_error = "Tepsi mesaj penceresi oluşturulamadı"
                self._ready.set()
                return
            self._hwnd = hwnd

            if self.icon_path.is_file():
                hicon = user32.LoadImageW(
                    None, str(self.icon_path), IMAGE_ICON, 0, 0, LR_LOADFROMFILE | LR_DEFAULTSIZE
                )
            if not hicon:
                hicon = user32.LoadIconW(None, ctypes.cast(IDI_APPLICATION, wintypes.LPCWSTR))
            self._hicon = hicon

            nid = NOTIFYICONDATAW()
            nid.cbSize = ctypes.sizeof(NOTIFYICONDATAW)
            nid.hWnd = hwnd
            nid.uID = 1
            nid.uFlags = NIF_MESSAGE | NIF_ICON | NIF_TIP
            nid.uCallbackMessage = WM_TRAYICON
            nid.hIcon = hicon
            nid.szTip = self.tooltip
            nid_ref[0] = nid

            if not shell32.Shell_NotifyIconW(NIM_ADD, ctypes.byref(nid)):
                self._start_error = "Windows sistem tepsisi simgesi eklenemedi"
                self._ready.set()
                return
            icon_added = True
            self._active = True
            self._ready.set()

            msg = wintypes.MSG()
            while not self._stop_event.is_set():
                ret = user32.GetMessageW(ctypes.byref(msg), None, 0, 0)
                if ret <= 0:
                    break
                user32.TranslateMessage(ctypes.byref(msg))
                user32.DispatchMessageW(ctypes.byref(msg))
        finally:
            self._active = False
            if icon_added and hwnd:
                nid_del = NOTIFYICONDATAW()
                nid_del.cbSize = ctypes.sizeof(NOTIFYICONDATAW)
                nid_del.hWnd = hwnd
                nid_del.uID = 1
                shell32.Shell_NotifyIconW(NIM_DELETE, ctypes.byref(nid_del))
            if hwnd:
                try:
                    user32.DestroyWindow(hwnd)
                except Exception:
                    pass
            if hicon and self.icon_path.is_file():
                try:
                    user32.DestroyIcon(hicon)
                except Exception:
                    pass
            try:
                user32.UnregisterClassW(class_name, hinst)
            except Exception:
                pass
            self._hwnd = None
            self._hicon = None
            self._ready.set()
