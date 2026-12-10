# 0.3.0-dev validation record — 2026-12-10

Development candidate, not a V1.0 completion or public release. Existing
0.2.0 packages and ignored legacy data were preserved. Worktree remains
uncommitted. No real provider credentials or video upload, external VOD
download, public deployment, installer execution or registry changes.

## Implemented changes and verified checks

| Check | Evidence |
| --- | --- |
| Full root Go regression | Final rerun PASS, Go 1.27.5, `go test -p 2 -count=1 ./...`, both FFmpeg renderer flags enabled; `go vet ./...` PASS; 18 tested packages, three packages without direct tests |
| Desktop Go module | Test and vet PASS |
| Subsequent metadata/renderer changes | Core/update tests and chatrender/Core tests and targeted vet PASS; optional resource test below |
| Source integrity | Same-length corrupt original rejected before probe/export/chat overlay; unchanged rejected source |
| Queue pause | Durable workflow does not create an upload child while paused; advance resumes when unpaused |
| Composition | Legacy document migration; sequential 1–8 clips, trim/split/reorder, global overlays/audio/fades; real FFmpeg mixed 60/30/60 FPS fixture yields 120 expected PTS frames over 2.500 s; source SHA unchanged; empty selected VFR range rejected; silence for missing audio intervals |
| Kick | Strict channel/broadcaster response identity and status validation; stale/invalid identities not treated as verified end; API contract explicitly does not claim VOD discovery/historical chat |
| YouTube | Desktop application OAuth client JSON import and protected storage; mocked thumbnail-only retry with exact video/channel/visibility and hash check, no video upload request on retry, missing original accepted only for verified completed checkpoint |
| Chat template | Geometry, anchor, opacity, font/size, spacing, row count, message duration, signed offset, bounded message fades; old presets remain valid; invalid geometry and injection rejected; actual libass output |
| Cover | Local video seek, logo, independent text styles and coordinates, versioned template validation, JPG/PNG size limit; bounded source dimensions and decode deadlines |
| Svelte | 0 errors, 0 warnings |
| Node unit tests | 17/17 PASS |
| Production web build | PASS; 132 modules, JS 232.58 kB (gzip 80.04 kB), CSS 18.73 kB (gzip 4.82 kB) |
| Real isolated browser/Core | PASS; 60 FPS trim/overlay/composition, saved custom chat settings, imported cover template and actual 0.75 s local frame + logo PNG 1280×720 under 2 MiB, original JPG path, workflow authorization gates, revisions/undo/redo/SSE, pause/resume, resource settings, private default, demo and Turkish locale; zero runtime exceptions |
| API documentation | OpenAPI JSON and 27 internal references checked; not a complete external schema-validator run |

## Short resource profile smoke

`VOD_COMPOSITION_RESOURCE_SMOKE=1 go test ./internal/composition -run ^TestResourceProfileSmoke$ -count=1 -v` PASS, real Windows FFmpeg 9.1. Four-second synthetic 1920×1080 60 FPS source with 48 kHz stereo sine and identical timed text; identical CRF18 veryfast software H.264 and nominal AAC192 kbps.

| Profile | Threads | Render wall time | Observed maximum FFmpeg child working set | Output bytes |
| --- | ---: | ---: | ---: | ---: |
| Eco | 1 | 11.587 s | 211.8 MiB | 5503004 |
| Balanced | 2 | 6.014 s | 261.0 MiB | 5502492 |

Both outputs have 240 frames, 60 FPS, 1920×1080, 4.000 s, yuv420p and 48 kHz stereo AAC. Decoded outputs SSIM 0.999993; not a lossless/source SSIM measurement. Source SHA-256 unchanged. Sampled media/staging maximum 16.68 MiB. One sequential run on a shared loaded host, 50 ms sampling of maximum observed kernel peak across direct FFmpeg children; not aggregate process-tree RAM, OS quota or long-stream benchmark. One Eco process query race occurred.

## Local package verification

Windows amd64 portable ZIP and NSIS installer compiled; Linux amd64
Core/maintenance cross-built and archived with executable modes 0755.
Windows package and Linux cross-build use the exact web output already
built and tested above; Windows build used -SkipWebBuild intentionally.
Outer SHA-256 manifests matched independently calculated values; eight
Windows and seven Linux inner manifest entries matched, and all nine ZIP
entries matched their staged files. Linux runtime was not exercised.

| File (dist/) | Bytes | SHA-256 |
| --- | ---: | --- |
| vod-automation-studio-0.3.0-windows-amd64-setup.exe | 12049687 | a739ca9eec68d921ba671173b68a5e93d7620e52ca54dd9e162275a16f3edfca |
| vod-automation-studio-0.3.0-windows-amd64.zip | 17337834 | 0b5f59287683ed6c6e4870f9899ce79a22f5258feab33b3e431d3679d4011fb4 |
| vod-automation-studio-0.3.0-linux-amd64.tar.gz | 9636472 | 932e4dfa17f66f8d88e4024e7a8a5be9368bff947ff9ba6153035d00f5532c3e |

`scripts/Test-WindowsBundle.ps1 -Bundle dist/vod-automation-studio-0.3.0-windows-amd64 -NativeStudio`: PASS. Isolated tray PID 27572 owned Core PID 12028, duplicate launch reused Core, health/pause/resume/jobs/UI HTML passed, native WebView2 window opened, EOF shutdown stopped owned processes. WebView2 class unregister warning 1412 occurred at shutdown; no lifecycle failure. Test data retained at dist/smoke-004c2488c93949d79168d086326bf17e. Installer was not installed. All packages are unsigned development outputs.

## Remote process-boundary smoke

The local two-Core TLS smoke passed on run-3128804838: separate coordinator
and hybrid agent, protected DPAPI enrollment, one-use enrollment replay
rejection, synthetic MP4 probe, authenticated claim, metadata-only result,
duplicate-key idempotency/conflict, wrong-scope isolation, active cancel,
active revocation, graceful shutdown and all three loopback listeners closed.
The harness and remote tests were added/updated; no production remote Go
code changed after packaging. This is a two-process same-machine test, not
an actual multi-host deployment or artifact-transfer test.

## Remaining V1 gates

- Supported automatic Kick VOD discovery/retrieval and historical chat API
  remain unverified; use authorized explicit sources and permitted JSONL.
  Real official live polling and signed subscriptions require credentials.
- Real owner-authorized Google OAuth/channel and private upload/playlist
  verification, provider-driven scheduling.
- Full independently overlapping video tracks, transitions between clips,
  motion keyframes, combined chat/composition timeline, graphical emotes
  and badges, proxy workflow. Chat and cover previews are approximate;
  cover frame selection relies on browser-supported codecs.
- Authenticated multi-host management, unified remote artifact transfer and
  recovery, remote render/upload. Current coordinator/agent is scoped to
  probe/download, and agent assets remain local.
- Installed upgrade/uninstall/autostart, actual Linux systemd deployment,
  signed release/update installation and rollback; no code signing.
- Long VOD/resource/large archive scale benchmarks, GPU matrix and
  independent comprehensive security review.
