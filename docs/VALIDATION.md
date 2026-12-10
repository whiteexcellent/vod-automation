# Development baseline validation — 2026-12-10

Core version: 0.1.0-dev. Local unsigned Windows artifacts use 0.1.0 in filenames.

| Gate | Evidence |
| --- | --- |
| Go packages | Full `go test -p 2 -count=1 ./...` passed with renderer pixel checks enabled; targeted HTTP instance-fencing test also passed after the full run. |
| Static analysis | `go vet ./...` passed; targeted Core vet passed after HTTP guard. |
| Media | Synthetic 60 FPS remux, trim, concat, export cap and chat overlay; original SHA-256 unchanged. |
| Download | Mock direct/HLS transport tests passed; download package 79.7% statement coverage; no live provider fetch. |
| Web | Svelte check 0 errors/0 warnings; 3 unit tests; Vite build; real isolated Chrome + Core smoke passed, including range preview, optimistic project conflict, export, chat overlay, cover, SSE, HLS authorization gate, private upload gate, demo isolation and no runtime exceptions. |
| Windows | Tray 7/7, Wails 2/2, native EXE builds, NSIS compile and final portable ZIP validation. |
| Final lifecycle | Actual Tray launched owned Core on 18765; duplicate launcher reused identity; health, pause/resume, jobs and HTML passed; actual Wails WebView2 window observed; EOF and owned-process shutdown passed. WebView2 emitted a nonfatal class-unregister warning 1412 at shutdown. |
| Linux | amd64 Core cross-build passed (no live Linux runtime test). |
| Core idle | Windows working set 55.1 MiB, private memory 50 MiB, CPU time delta 0 ms over a 3-second sample; excludes browser, tray and render. Initial PowerShell HTTP smoke stalled; curl and exact process identity verified health and memory, empty isolated fixture cleaned up, independent bundle lifecycle verified graceful EOF. |

Port 18765 chosen because the user's 8765 is occupied by Chat On Steroids; its process was not touched. Default Core remains loopback-only. Installer compiled, not installed; registry/autostart integration was not activated.

## Verified local output

- dist/vod-automation-studio-0.1.0-windows-amd64-setup.exe — 9,540,219 bytes — SHA256 b6f8cc8df3d536664c51e3f19b6e3b24e529ac4971f7bcdb018941f55df18904
- dist/vod-automation-studio-0.1.0-windows-amd64.zip — 13,319,184 bytes — SHA256 ddab64b6e01208b1d37cfb49342fdf0773d05081ce90b34f846eab7d3866a2be
- dist/vod-automation-studio-0.1.0-windows-amd64-SHA256SUMS.txt — both hashes independently matched.

The portable ZIP contains eight entries, checked against its inner manifest; the outer checksum manifest matches both final outputs. No publish, commit or push. Legacy data remained ignored and untouched.

## Remaining release gates

See ARCHITECTURE.md. This is a development baseline, not the completed V1.0. Real Kick/YouTube access, automated VOD discovery, historical chat, advanced editing, remote/hybrid execution, long-running scale and backup/update/installer activation gates remain open.
