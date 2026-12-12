VOD Automation Studio - Windows x64
===================================

Unsigned development bundle. Source candidate 0.3.2-dev; numeric package
version 0.3.2. Real provider operations, installed lifecycle acceptance
and public distribution are HOLD. Verify the provided SHA-256 checksums.

Run vod-tray.exe (or the Start menu shortcut).
The notification-area icon controls the local Core and opens Studio.
Closing the Studio window leaves the tray and its Core running.
Right-click the tray to pause/resume automation, inspect status, stop Core,
open Studio in the default browser, enable/disable start at Windows login,
or exit both the tray and the Core.

Optional local job/disk alerts are off at each tray startup. Enable them
from the tray menu for this session only. Every 30 seconds while enabled,
the tray checks its own running Core without starting it or contacting
providers. Alerts report observed transitions in the most recent 50 jobs
and crossings of the local storage reserve (including an initial low-space
reading). They are not a complete job history or provider connection check.
Windows may suppress notifications; use Core and job status for details.

The tray starts the PC Core on http://127.0.0.1:18765 with explicit
legacy local management (unauthenticated). It refuses server/hybrid mode;
those modes require a separately authenticated launcher/store. Real
deployment remains HOLD. Do not use legacy mode on an enrolled installation.
The tray will refuse to start if another process occupies that port.
The installer is per-user and does not require administrator rights.
Startup at login is opt-in. Uninstall preserves the application data folder.
Exit the tray and close any independently started Core, Studio or maintenance
process before setup or uninstall. Setup fences a new tray start and checks
installed binaries before replacing or removing them. Keep data separate
from web/dist. Upgrade refuses unexpected content in the existing web tree;
preserve and move custom files out before retrying. Unknown files and old
hashed static web assets are retained on uninstall; the application
directory may therefore remain. Inspect such
leftovers before manually removing them. Setup checks application-payload disk
space before writing and reports a failure if a required write/removal cannot
complete. Already completed changes may remain. If setup reports failure, keep
Studio closed, review the details and retry the trusted setup/uninstaller.
Setup is not an atomic rollback tool and does not certify media disk capacity.

Data: %LOCALAPPDATA%\VODAutomationStudio\data
Logs: core.log and studio.log in that directory (limited to 2 MiB per start).
WebView2 profile: data\webview2
Application: %LOCALAPPDATA%\Programs\VOD Automation Studio

Dependencies:
- Native Studio requires the Microsoft Edge WebView2 Evergreen Runtime.
  If unavailable, install it from:
  https://developer.microsoft.com/microsoft-edge/webview2/
  or choose "Open Studio in browser" from the tray.
- Obtain trusted FFmpeg and FFprobe yourself; place both executables in the
  ffmpeg folder beside Core or put their absolute local bin folder on PATH.
  The tray checks the pair and offers Local setup diagnostics. If unavailable,
  it starts Core in setup-only mode and retains queued jobs without running
  them. Exit/reopen the tray after fixing the tools. No automatic installation
  or unverified FFmpeg binary is provided.
- Use the system-browser Studio for Google OAuth consent, not embedded login.
  Real consent and uploads require separate authorization. No shared account
  or credentials are bundled. The default upload visibility is private.

Offline maintenance: close the Core first. Run vod-maintenance.exe --help
for backup, verify, restore and signed update verification. Restore to a
new directory; restored automation remains paused. Ordinary unencrypted
backups exclude credentials, accounts, protected checkpoints, operational job
and workflow data, remote state and unknown/unregistered files. Installed
encrypted scheduling is separately opted in through backup-installed-arm;
it requires an existing reviewed schedule and same-account protected key.
No setup or tray action arms a backup, creates a scheduler, or starts a tick.
For an existing installed binding, the tray's explicit --backup-binding-dir
and --backup-installation-id options display read-only status. Missing or
unavailable evidence does not prove backup health. Signed update verification
does not download, install or roll back software.

The installer and binaries are unsigned development builds. The installer
does not configure accounts, request credentials, start an automatic upload,
enable autostart, or remove user data. Native runtime GUI compatibility
requires manual acceptance testing on the target Windows version.
