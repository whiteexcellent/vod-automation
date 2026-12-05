"""Run the repository's meaningful regression gates and record exact outcomes."""

import argparse
import json
import os
import platform
import shutil
import subprocess
import sys
import time
from datetime import datetime, timezone
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--browser", action="store_true", help="Include the rendered Chrome/Chromium checks")
    args = parser.parse_args()
    checks = [([sys.executable, "-m", "unittest", "discover", "-s", "tests", "-v"], "python")]
    if shutil.which("node"):
        checks.append((["node", "tests/test_panel.mjs"] + ([] if args.browser else ["--logic-only"]),
                       "panel_browser_and_logic" if args.browser else "panel_logic"))
    report = {"version": "0.2.0", "checked_at_utc": datetime.now(timezone.utc).isoformat(),
              "platform": platform.platform(), "python": sys.version.split()[0], "checks": [],
              "not_verified": ["Real OBS", "Real Kick webhook credentials and delivery", "Full-length public Kick VOD download",
                               "Real YouTube OAuth and upload", "Real Whisper transcription quality",
                               "Long-duration production load"]}
    if sys.platform != "win32":
        report["not_verified"].append("Windows execution in this run")
    if not args.browser:
        report["not_verified"].append("Rendered browser layout in this run")
    environment = dict(os.environ, PYTHONUTF8="1")
    for command, name in checks:
        start = time.monotonic()
        try:
            result = subprocess.run(command, cwd=ROOT, env=environment, capture_output=True, text=True,
                                    encoding="utf-8", errors="replace", timeout=300)
            check = {"name": name, "command": command, "exit_code": result.returncode,
                     "stdout": result.stdout, "stderr": result.stderr}
        except (OSError, subprocess.TimeoutExpired) as exc:
            check = {"name": name, "command": command, "exit_code": 1,
                     "stdout": "", "stderr": type(exc).__name__ + ": verification did not complete"}
        check["duration_seconds"] = round(time.monotonic() - start, 3)
        report["checks"].append(check)
        print(name + ": " + ("PASS" if check["exit_code"] == 0 else "FAIL"))
        print((check["stdout"] + check["stderr"])[-2000:])
    if not shutil.which("node"):
        report["not_verified"].append("Panel logic: Node.js unavailable")
        if args.browser:
            report["checks"].append({"name": "panel_browser_and_logic", "exit_code": 1,
                                     "stdout": "", "stderr": "Node.js is required for --browser"})
    target = ROOT / "docs" / "QA_REPORT.json"
    target.parent.mkdir(exist_ok=True)
    target.write_text(json.dumps(report, ensure_ascii=False, indent=2), encoding="utf-8")
    return int(any(check["exit_code"] for check in report["checks"]))


if __name__ == "__main__":
    raise SystemExit(main())
