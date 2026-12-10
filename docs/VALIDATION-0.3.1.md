# 0.3.1-dev / 0.3.1 development candidate validation

Date: 2026-12-10. Windows x64 local worktree, branch `main`, base HEAD `96d97ee` (uncommitted Go/Svelte/Wails rewrite and follow-up changes). This report describes the locally built candidate, not a GitHub release or a completed V1.0 product. Previous development bundles remain intact. No installation, deployment, push, commit, real OAuth, external provider/media request, or live publishing was performed for this validation. `.legacy-local` and KickGuard were not accessed or modified.

## Toolchain and executed checks

Go 1.27.5, Node 24.19.0, npm 11.17.0, NSIS 3.13, FFmpeg/ffprobe 9.1. Go dependency network access disabled (`GOTOOLCHAIN=local`, `GOPROXY=off`, `GOSUMDB=off`); Windows package built with offline npm cache. Build scripts pin the toolchain and stage allowlisted files.

| Check | Result |
| --- | --- |
| Root `go test -p 2 -count=1 ./...` with `VOD_CHATRENDER_FFMPEG_TEST=1` and `VOD_COMPOSITION_FFMPEG_TEST=1` | PASS, exit 0; 18 packages with tests, three packages without tests. `internal/core` 8.617 s, composition 17.496 s, media 8.166 s, remote 7.143 s. |
| Root `go vet ./...` | PASS, exit 0. |
| Desktop module `go test -p 2 -count=1 ./...` and `go vet ./...` | PASS, exit 0, tests 3.281 s. |
| Follow-up `go test -p 2 -count=1 ./internal/jobs ./internal/core ./internal/youtube ./internal/remote` and corresponding `go vet` | PASS, exit 0. Jobs 3.417 s, Core 8.088 s, YouTube 2.984 s, remote 6.848 s. Rechecked after a test-only change. |
| `node --test packaging/bundle.test.mjs` | PASS, 6/6, exit 0. |
| Fresh offline `npm ci`, `npm run check`, `npm test`, `npm run build -- --emptyOutDir` in Windows build | PASS; 45 packages installed from cache, Svelte 0 errors/0 warnings, 41/41 tests, 133 Vite modules transformed. |
| `go build -o .cache/web-smoke/core.exe ./cmd/vod-core` and `node web/tests/browser-smoke.mjs` | PASS, exit 0; 14 reported checks, actual synthetic media and production web bundle. |
| `go run ./scripts/Remote-Hybrid-Smoke.go` | PASS, exit 0; two isolated local Core processes with verified loopback TLS. |
| `scripts/Media-Quality-Smoke.ps1` | PASS; 19.883 s package test. Small generated 60 FPS source, no real VOD. |
| `scripts/Build-Windows.ps1 -Version 0.3.1` with explicit pinned Go/Node/NSIS paths | PASS, exit 0; fresh web, portable ZIP and unsigned NSIS EXE. |
| `scripts/Build-LinuxCross.ps1 -Version 0.3.1` with pinned Go/Node | PASS, exit 0; cross-built linux/amd64 binaries, reuses the newly built web assets (`webBuild: prebuilt`); not a native Linux runtime test. |
| Both archives extracted into a unique local cache directory and `node packaging/bundle.mjs verify` executed for each | PASS: manifests, SHA-256 and allowlisted contents. Outer checksum verification repeated independently; both Linux binary modes `-rwxr-xr-x`. The first extraction command's trailing PowerShell hash loop had an array-expression error; extraction/inner verification had passed, and the corrected outer verification passed. |
| `scripts/Test-WindowsBundle.ps1 -Bundle dist/vod-automation-studio-0.3.1-windows-amd64 -NativeStudio` | PASS, exit 0; isolated tray owns Core, single instance, health/queue/UI, WebView2 window, graceful EOF and owned-process shutdown. A Chromium window-class unregister diagnostic (1412) appeared during shutdown, without a failed lifecycle assertion. No installer execution. |
| `docs/openapi.json` JSON parse and local JSON-pointer reference walk | PASS, version 0.3.1-dev, 36 paths; not an independent full OpenAPI conformance certification. |

Initial intermediate test failures were corrected before the passing runs, including the HLS recovery fixture's required `.ts` extension and a transient frontend import/dependency mismatch during parallel edits. Source-only review found no newer compiled implementation files after the Windows manifest boundary; the later job test was rerun and docs continued to be updated. All artifacts below are the new 0.3.1 candidate, not prior 0.3.0 artifacts.

## Functional evidence and limits

- Local browser smoke: media import and HTTP Range 206; timeline cuts, undo/redo, revision autosave, conflict and copy; actual 60 FPS export with SSE; pause/resume; registered channel and manual chat JSONL; stale coverage invalidation and partial import; actual chat overlay; JPG and PNG cover exports below 2 MiB, video frame and logo; saved two-clip composition with timed text and actual 60 FPS output; Eco settings; authorization and URL-form validation; YouTube private default, no-account gate, demo no writes, Turkish locale, zero browser runtime exceptions.
- Queue/account safety: indexed channel lookup, source identity deduplication, local final-file reconciliation (no redownload), HLS recovery requires existing registration, account deletion blocked by uncertain/active work, exact ownership and recent verification, descriptor/hash checks, transport-boundary provider mutation fencing, conservative ambiguous checkpoint policy, durable known upload/session identity after late cancellation. YouTube behavior tested with mocks, not a live Google channel. Missing checkpoint in `needs_review` is fail-closed; a crash before a proven effect can therefore still require manual review. Only fresh `waiting_space` with durable provenance may retry without a checkpoint.
- Hybrid smoke: one-use enrollment and protected credentials, authenticated claims, scope isolation, idempotency, cancellation, revocation, graceful process shutdown, no enrollment code in logs. Actual application is still metadata-only and keeps artifacts on agent. A separate opt-in transfer protocol passed 14 remote tests (8 new, 6 existing); caps 8 MiB/file, 32 MiB aggregate logical reservations, 64 records, 48 KiB chunks; disabled in Core (`remote_artifact_transfer.available=false`). No full-size or automatic cross-device VOD transfer, asset-library registration, or multi-host deployment accepted.
- Maintenance: isolated synthetic backup/verify/restore and signed update verification pass, including tampered archives/signatures, no-overwrite and protected-record exclusion checks. Backups are unencrypted; restore paused/review-only. Actual release signing, automatic installation/rollback and native Linux maintenance remain unverified.

## Bounded media quality measurements

Actual FFmpeg/ffprobe 9.1, generated 640x360 CFR 60 FPS video, 4 seconds, 240 frames, AAC 48 kHz stereo. All three profiles preserved 240 decoded frames and zero normalized PTS delta.

| Profile | Threads | Wall seconds | Sampled child CPU seconds (lower bound) | Peak child working set MiB | Source SSIM |
| --- | ---: | ---: | ---: | ---: | ---: |
| Eco | 1 | 2.850 | 2.969 | 71.20 | 0.997000 |
| Balanced | 2 | 2.089 | 4.375 | 79.49 | 0.997000 |
| Performance | 8 | 1.219 | 4.203 | 102.37 | 0.996990 |

VFR remux: all 84 video and 95 AAC packet hashes identical, decoded normalized PTS delta 0. Mixed 120 CFR + 84 VFR decoded frames retained; cadence delta 0. Non-keyframe 517-1483 ms trim: 57 frames, normalized PTS delta at most 1 microsecond, decoded interval SSIM 0.991385. Disk byte ceiling failed closed. Sampled fixture/staging peak 3,773,373 bytes; active cancellation after 0.347 s and staged bytes observed, no publication, no leftover staging, source digest unchanged. These are microbenchmarks, not OS quotas, system-wide RAM, long-VOD, 4K, GPU or production load acceptance.

## Produced local packages

All paths relative to project root. Outer checksum files are alongside the packages; `MANIFEST.json`, `SHA256SUMS.txt`, `THIRD-PARTY-NOTICES.txt` and FFmpeg requirements are included in both portable bundles. FFmpeg itself is not bundled.

| File under `dist/` | Bytes | SHA-256 |
| --- | ---: | --- |
| `vod-automation-studio-0.3.1-windows-amd64.zip` | 17462492 | `8f1a74f57b69b9d7ed4b10754d86290c7ea00e77a7266a98c8f7c4445e354c7c` |
| `vod-automation-studio-0.3.1-windows-amd64-setup.exe` | 12139792 | `8146893629445c8f7ea7652092853ff631dbebabcd0ae04024d58a7e1125bdff` |
| `vod-automation-studio-0.3.1-linux-amd64.tar.gz` | 9730833 | `2d6e36423b8c6636534da38a8bb087ef299d01ddd3b5f98f2de3cb17a074368b` |

Extracted bundle directories: `dist/vod-automation-studio-0.3.1-windows-amd64` and `dist/vod-automation-studio-0.3.1-linux-amd64`. Windows contains Core, tray, native Studio and maintenance executables. Windows portable lifecycle tested, installer built but not run. Linux package cross-built, extracted and checked, not started on a native Linux host.

Selected retained fixture evidence: `.cache/validation-031-f040138eb4454539820c707a5c400490/go-test.txt`, corresponding `go-vet.txt`, `.cache/remote-hybrid-smoke/run-135100395`, `dist/smoke-88877924c6b3435885df76bd2f48294d`. Keep private test scratch out of distributions.

## Release disposition

**Local development candidate: PASS for the bounded tests above. V1.0 / production / public distribution: HOLD.** No supported documented Kick completed-VOD discovery or historical-chat provider API was established; authorized manual media/URL and JSONL/forward-chat paths remain the honest fallback. Actual end-to-end automatic VOD pipeline, real Kick/YouTube authorization and uploads, long-duration quality/scale, multi-host artifact transfer, native Linux/service, installer upgrade/uninstall/autostart, complete advanced editing, legacy migration and a full independent security scan are not accepted by this report. Project root license is absent; package manifests record missing notice texts for `is-reference@3.0.3` and `locate-character@3.0.0` (declared MIT). Public redistribution and signing require owner decisions. The development packages are unsigned. No claim of V1.0 completion, live access, or zero vulnerabilities is made.
