"""Hidden per-user logon runner. Registration is managed by vod.app startup.

This file deliberately has no install, resume, or environment setup action.
Its absolute path is launched by this project's existing pythonw.exe.
"""

import argparse
from pathlib import Path
import sys


ROOT = Path(__file__).resolve().parents[1]


def main():
    # pythonw starts a script with tools/ on sys.path, regardless of the logon
    # working directory. Load this exact project without shell activation.
    sys.path.insert(0, str(ROOT))
    from vod.startup import StartupError, run
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", required=True)
    args = parser.parse_args()
    try:
        return run(args.config, ROOT)
    except (StartupError, OSError):
        # pythonw may have no stderr. Refusal must never fall through to serve.
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
