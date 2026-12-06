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
sys.path.insert(0, str(ROOT))
from vod import __version__


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--browser", action="store_true", help="Include the rendered Chrome/Chromium checks")
    parser.add_argument("--offline", action="store_true", help="Reject external Python networking; run only local and simulated checks")
    args = parser.parse_args()
    python_check = ([sys.executable, "tools/offline_check.py"] if args.offline else
                    [sys.executable, "-m", "unittest", "discover", "-s", "tests", "-v"])
    checks = [(python_check, "python")]
    if shutil.which("node"):
        checks.append((["node", "tests/test_panel.mjs", "--logic-only"], "panel_logic"))
        checks.append((["node", "tests/test_maintenance.mjs", "--logic-only"], "maintenance_logic"))
        if args.browser:
            checks.append((["node", "tests/test_panel.mjs"], "panel_browser"))
            checks.append((["node", "tests/test_maintenance.mjs"], "maintenance_browser"))
    report = {"version": __version__, "checked_at_utc": datetime.now(timezone.utc).isoformat(),
              "platform": platform.platform(), "python": sys.version.split()[0], "checks": [],
              "offline_mode": args.offline, "network_policy": "loopback_only" if args.offline else "not_enforced",
              "not_verified": ["Real OBS", "Real Kick webhook credentials and delivery", "Full-length public Kick VOD download",
                               "Live bounded Kick sample compatibility", "Real Windows logon and registry activation",
                               "Real production file cleanup",
                               "Real YouTube OAuth and upload", "Real Whisper transcription quality",
                               "Long-duration production load"]}
    if sys.platform != "win32":
        report["not_verified"].append("Windows execution in this run")
    if not args.browser:
        report["not_verified"].append("Rendered browser layout in this run")
    environment = dict(os.environ, PYTHONUTF8="1")
    if args.offline:
        environment.update(HF_HUB_OFFLINE="1", TRANSFORMERS_OFFLINE="1", VOD_QA_OFFLINE="1")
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
        if args.offline and name in ("python", "panel_browser", "maintenance_browser"):
            try:
                summary = json.loads(check["stdout"])
                guard = summary["network_guard"]
                if not isinstance(guard, dict):
                    raise ValueError("Offline guard report must be an object")
                check["network_guard"] = guard
                valid = guard.get("policy") == "loopback_only" and summary.get("ok") is True
                if name == "python":
                    self_check = guard.get("self_check")
                    valid = (valid and guard.get("active") is True and guard.get("blocked_attempts") == 0
                             and type(guard.get("blocked_attempts")) is int
                             and isinstance(self_check, dict) and self_check.get("passed") is True)
                    check["test_summary"] = {key: summary.get(key) for key in
                                             ("tests_run", "failures", "errors", "skipped")}
                else:
                    valid = valid and type(guard.get("blocked_requests")) is int and guard["blocked_requests"] == 0
                if not valid:
                    raise ValueError("Offline guard did not confirm a clean run")
            except (KeyError, TypeError, ValueError):
                check["exit_code"] = 1
                check["stderr"] += "\nOffline verification failed: inspect the test results and network guard report."
        check["duration_seconds"] = round(time.monotonic() - start, 3)
        report["checks"].append(check)
        print(name + ": " + ("PASS" if check["exit_code"] == 0 else "FAIL"))
        print((check["stdout"] + check["stderr"])[-2000:])
    if not shutil.which("node"):
        report["not_verified"].append("Panel and maintenance logic: Node.js unavailable")
        if args.browser:
            for name in ("panel_browser", "maintenance_browser"):
                report["checks"].append({"name": name, "exit_code": 1,
                                         "stdout": "", "stderr": "Node.js is required for --browser"})
    target = ROOT / "docs" / "QA_REPORT.json"
    target.parent.mkdir(exist_ok=True)
    target.write_text(json.dumps(report, ensure_ascii=False, indent=2), encoding="utf-8")
    return int(any(check["exit_code"] for check in report["checks"]))


if __name__ == "__main__":
    raise SystemExit(main())
