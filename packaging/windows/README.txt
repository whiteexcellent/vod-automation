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

The tray starts the local Core on http://127.0.0.1:18765.
Optional coordinator/agent TLS mode requires direct Core CLI configuration;
the management UI remains loopback-only. Real deployment remains HOLD.
The tray will refuse to start if another process occupies that port.
The installer is per-user and does not require administrator rights.
Startup at login is opt-in. Uninstall preserves the application data folder.

Data: %LOCALAPPDATA%\VODAutomationStudio\data
Logs: core.log and studio.log in that directory (limited to 2 MiB per start).
WebView2 profile: data\webview2
Application: %LOCALAPPDATA%\Programs\VOD Automation Studio

Dependencies:
- Native Studio requires the Microsoft Edge WebView2 Evergreen Runtime.
  If unavailable, install it from:
  https://developer.microsoft.com/microsoft-edge/webview2/
  or choose "Open Studio in browser" from the tray.
- Install FFmpeg and FFprobe yourself and put them on PATH. Media export is
  unavailable if they are missing. No unverified FFmpeg binary is bundled.
- Use the system-browser Studio for Google OAuth consent, not embedded login.
  Real consent and uploads require separate authorization. No shared account
  or credentials are bundled. The default upload visibility is private.

Offline maintenance: close the Core first. Run vod-maintenance.exe --help
for backup, verify, restore and signed update verification. Restore to a
new directory; restored automation remains paused. Backups are not encrypted
and exclude credentials, accounts, protected checkpoints, operational job and
workflow data, remote state and unknown/unregistered files. Signed update
verification does not download, install or roll back software.

The installer and binaries are unsigned development builds. The installer
does not configure accounts, request credentials, start an automatic upload,
enable autostart, or remove user data. Native runtime GUI compatibility
requires manual acceptance testing on the target Windows version.
