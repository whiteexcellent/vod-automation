"""Create Windows Desktop and Start Menu shortcuts for VOD Automation Studio."""

from __future__ import annotations

import argparse
import json
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))

from vod.tray import ICON_PATH, ensure_icon  # noqa: E402

SHORTCUT_NAME = "VOD Automation Studio.lnk"


def _ps_quote(value):
    text = str(value)
    if any(ord(ch) < 32 for ch in text):
        raise ValueError("Kısayol yolunda geçersiz denetim karakteri var")
    return "'" + text.replace("'", "''") + "'"


def build_shortcut_script(
    *,
    target_path,
    arguments,
    working_dir,
    icon_path,
    shortcut_name=SHORTCUT_NAME,
    desktop_dir=None,
    programs_dir=None,
):
    """Build a shell-safe PowerShell COM script creating Desktop & Start Menu .lnk files."""
    targets = []
    if desktop_dir is not None:
        targets.append(f"Join-Path {_ps_quote(desktop_dir)} {_ps_quote(shortcut_name)}")
    else:
        targets.append(f"Join-Path $ws.SpecialFolders('Desktop') {_ps_quote(shortcut_name)}")
    if programs_dir is not None:
        targets.append(f"Join-Path {_ps_quote(programs_dir)} {_ps_quote(shortcut_name)}")
    else:
        targets.append(f"Join-Path $ws.SpecialFolders('Programs') {_ps_quote(shortcut_name)}")

    lines = [
        "$ErrorActionPreference = 'Stop'",
        "$ws = New-Object -ComObject WScript.Shell",
        "$created = @()",
    ]
    for path_expr in targets:
        lines.extend([
            f"$lnkPath = ({path_expr})",
            "$parentDir = Split-Path -Parent $lnkPath",
            "if (-not (Test-Path -LiteralPath $parentDir)) { New-Item -ItemType Directory -Path $parentDir -Force | Out-Null }",
            "$sc = $ws.CreateShortcut($lnkPath)",
            f"$sc.TargetPath = {_ps_quote(target_path)}",
            f"$sc.Arguments = {_ps_quote(arguments)}",
            f"$sc.WorkingDirectory = {_ps_quote(working_dir)}",
            f"$sc.IconLocation = {_ps_quote(icon_path)}",
            "$sc.Description = 'VOD Automation Studio Masaustu Uygulamasi'",
            "$sc.Save()",
            "$created += $lnkPath",
        ])
    lines.append("$created | ConvertTo-Json -Compress")
    return "; ".join(lines)


def resolve_shortcut_target(project_root=ROOT):
    """Prefer native Tauri .exe if present; otherwise fall back to pythonw.exe -m vod.desktop_app."""
    root = Path(project_root).resolve()
    tauri_exe = root / "desktop" / "VOD-Automation-Studio.exe"
    if tauri_exe.is_file():
        return str(tauri_exe), ""
    pythonw = root / ".venv" / "Scripts" / "pythonw.exe"
    if not pythonw.is_file():
        raise FileNotFoundError(f".venv\\Scripts\\pythonw.exe bulunamadı: {pythonw}")
    cfg_path = root / "config.json"
    return str(pythonw), f'-m vod.desktop_app --config "{cfg_path}"'


def install_shortcuts(
    *,
    project_root=ROOT,
    desktop_dir=None,
    programs_dir=None,
    runner=subprocess.run,
):
    """Ensure the .ico asset exists and install Desktop + Start Menu shortcuts."""
    if sys.platform != "win32" and runner is subprocess.run:
        raise OSError("Windows kısayolu yalnızca Windows üzerinde oluşturulabilir")
    root = Path(project_root).resolve()
    target_path, arguments = resolve_shortcut_target(root)
    icon = ensure_icon(root / "vod" / "assets" / "vod_studio.ico" if root != ROOT else ICON_PATH)
    script = build_shortcut_script(
        target_path=target_path,
        arguments=arguments,
        working_dir=str(root),
        icon_path=str(icon),
        desktop_dir=desktop_dir,
        programs_dir=programs_dir,
    )
    completed = runner(
        ["powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", script],
        cwd=str(root),
        shell=False,
        capture_output=True,
        text=True,
        timeout=30,
    )
    if completed.returncode != 0:
        detail = (completed.stderr or completed.stdout or "").strip()[:240]
        raise RuntimeError(f"Kısayol oluşturulamadı: {detail or completed.returncode}")
    raw = (completed.stdout or "").strip()
    try:
        parsed = json.loads(raw)
        paths = parsed if isinstance(parsed, list) else [str(parsed)]
    except json.JSONDecodeError:
        paths = [line.strip() for line in raw.splitlines() if line.strip()]
    return {
        "ok": True,
        "target_path": target_path,
        "arguments": arguments,
        "working_directory": str(root),
        "icon_path": str(icon),
        "shortcuts": paths,
    }


def main(argv=None):
    parser = argparse.ArgumentParser(description="VOD Automation Studio Windows Kısayol Kurucusu")
    parser.add_argument("--project-root", default=str(ROOT))
    args = parser.parse_args(argv)
    outcome = install_shortcuts(project_root=args.project_root)
    print(json.dumps(outcome, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
