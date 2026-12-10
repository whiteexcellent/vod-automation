# Distribution build

Development source 0.3.1-dev; default numeric package version 0.3.1.
Public redistribution and real installation/deployment remain HOLD.
Build only after the source is stabilized and explicitly approved; the
existing 0.3.0 outputs and their recorded hashes are historical.

Pinned toolchain: Go 1.27.5, Node 24.19.0 LTS (bundled npm 11.17.0),
Wails 3.1.0 in a separate module with committed go.sum, NSIS 3.13.
GitHub Actions versions are pinned to exact commits; npm ci uses the checked-in
web/package-lock.json. Build output is under the ignored dist/ directory.

On Windows x64, from the project root:

    powershell -NoProfile -ExecutionPolicy Bypass -File scripts/Build-Windows.ps1

With portable Go/Node/NSIS instead of system-installed developer tools:

    powershell -NoProfile -ExecutionPolicy Bypass -File scripts/Build-Windows.ps1 -GoExe .tools/fast/go/bin/go.exe -NodeDir .tools/node/node-v24.19.0-win-x64 -NsisExe .tools/nsis/nsis-3.13/makensis.exe

The script checks toolchain versions, rebuilds and tests the web app, builds
Core, offline maintenance, Win32 Tray and Wails Studio, stages allowlisted
static assets, external FFmpeg instructions, license notices, manifest and checksums, then
compiles an NSIS installer and a portable ZIP. It refuses to replace previous
outputs; move them aside or use a new version. Without -NsisExe, the script
obtains a portable NSIS archive pinned to its official SHA-256. It never
installs NSIS, runs the product installer or modifies startup settings.
-SkipWebBuild uses a previously verified web/dist; -SkipInstaller produces
only the portable archive. These are explicit partial-build modes.

The ZIP uses stable entry order and timestamps; Go builds use trimpath and
exclude local VCS metadata. Exact output hashes are recorded. Bit-identical
NSIS binaries across machines have not been asserted.

The native Studio uses Wails/WebView2 and navigates to the verified local
Core rather than running a second backend. It has no bound Go services.
The native process can exit without interrupting jobs; Tray remains active.
The Core exits gracefully on the owning Tray's stdin EOF. For OAuth consent
use the default-browser option on the tray menu. Uninstall preserves user data.

See deploy/README.md for the Linux service example and docs/SETUP.md for
actual optional TLS coordinator/agent flags. The coordinator currently
dispatches scoped probe/authorized download metadata only. A small-artifact
protocol foundation (8 MiB/file, 32 MiB total logical reservation) exists
behind `Config.Artifacts`, but the application passes nil, advertises the
capability as unavailable and has no end-to-end agent/Core media-library
integration. Only isolated package tests opt in. Production service and
multi-host rollout remain HOLD.
No project license has been chosen on the owner's behalf. Missing dependency
notices must be resolved before public redistribution.
Manual Windows installation/uninstallation, graphical behavior on supported
WebView2 versions, and Authenticode signing are separate release acceptance
steps; CI intentionally does not install software or use real account credentials.
