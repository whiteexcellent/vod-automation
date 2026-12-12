# P1 multitrack development candidate — 2026-12-10

`develop/v1`, HEAD `057479e`, uncommitted working tree. All 292 hashes of the previous candidate matched before changes. Previous evidence and packages preserved. GPT-6.2/xhigh parallel work covered renderer, chat, proxy, cover, profile and frontend; prime integrated Core/API/backup/build and QA. Failed old worker revivals were replaced. No real provider calls, credentials, uploads, commit, push, deployment, installation or release.

## Reproduction

Evidence: `.cache/v1-p1-multitrack-20261210/`. Windows x64, pinned `.tools/go/bin/go.exe`, Node 24.19.0, locked frontend dependencies; GOPROXY=off/GOSUMDB=off. Isolated synthetic data only.

| Command | Result |
| --- | --- |
| `go test -json -count=1 -p 1 -timeout 240s ./internal/composition ./internal/core ./internal/assets ./internal/jobs ./internal/chat ./internal/chatrender ./internal/backup ./internal/download ./internal/media ./cmd/vod-core ./cmd/vod-maintenance` with VOD_COMPOSITION_FFMPEG_TEST=1, VOD_CHATRENDER_FFMPEG_TEST=1 | Exit 0; 532 pass events, 215 top-level, 10 test-bearing packages. Core command compiled without tests. Four opt-in performance tests skipped; new resource test separately passed. go-final.jsonl. |
| `go test -count=1 -p 1 -v ./internal/backup -run '^TestMultitrackProjectPortableRestore$'` | PASS after final canonical V2 fixture update; revision/document/media exact, sanitized review-only jobs, paused claim. restore-v2-final.txt. |
| `go vet -p 1 ./internal/composition ./internal/core ./internal/jobs ./internal/assets ./internal/backup ./internal/chat ./internal/chatrender ./cmd/vod-core` | Exit 0, vet.txt. |
| `go build -p 1 -o .cache/v1-p1-multitrack-20261210/core.exe ./cmd/vod-core` | Exit 0, new Core used in final browser smoke. |
| Web: `npm run check`, `npm test`, `npm run build` | 0 errors/0 warnings; 80/80; build success. web-check-final.txt, web-test-final.txt, web-build-final.txt. |
| `node web/tests/browser-smoke.mjs`, STUDIO_SMOKE_CORE=new Core, STUDIO_SMOKE_WORK=isolated browser subdirectory | Exit 0; 21 PASS, no browser runtime exceptions. browser-final.txt. Includes DOM DataTransfer track/clip drag, actual V2 preview/export, roles, V1 60 FPS, proxy reuse, chat filter/JSONL, V2 cover, authorized local workflow, provider gates. |
| VOD_MULTITRACK_RESOURCE_SMOKE=1 `go test -count=1 -p 1 -v ./internal/composition -run '^TestMultitrackResourceSmoke$'` | PASS, resource-smoke.txt. |
| `node --test packaging/bundle.test.mjs` | 6/6, packaging-tests.txt. |
| `scripts/Build-Windows.ps1 -GoExe <pinned> -NodeDir <pinned> -NsisExe <pinned> -OutputDirectory <evidence>/windows-candidate -SkipWebBuild` | Exit 0; independently rebuilt Vite then packaged Core/maintenance/Studio/tray/NSIS/ZIP. windows-build.txt, windows-verify.txt. |
| `scripts/Build-LinuxCross.ps1 -GoExe <pinned> -NodeDir <pinned> -OutputDirectory <evidence>/linux-candidate` | Exit 0, linux-amd64 cross-build; linux-build.txt, linux-verify.txt. Not native runtime. |
| `node scripts/Test-PackagedCore.mjs <windows-bundle> 0.3.2-dev` | PASS actual process, web assets, graceful exit, pause across restart. windows-smoke.txt. |
| CGO_ENABLED=1 `go test -race -p 1 ./internal/jobs -run '^TestP0'` | BLOCKED: cgo C compiler gcc not found. GCC/clang/cl unavailable on PATH. race.txt. Linux race CI retained, real FFmpeg CI step added; no remote CI run. |

PowerShell 5.1 initially stopped package commands because successful native stderr licensing notices were converted to errors by the logging pipeline. Scripts now resolve executables, preserve diagnostics and gate native exit status. Both builds passed. Notices still unresolved; release HOLD. Both extracted ZIP/tar.gz and staged bundles verified using `node packaging/bundle.mjs verify`; archive checksum files matched actual SHA-256.

## Measurements

V2 overlap 320x180 30 FPS 2s: 60 decoded frames, color and audio timing checks. Fixed initial audio onset 500ms too early; explicit silence/rebase, correct 0.5–1.5s signal. Second 25 FPS non-keyframe trim/transform tested. V2 CPU CFR encoding, V1 remux/VFR path retained.

TestP1MultitrackProjectPreviewExport: preview/export 8085 B each; decoded frame sequence and chat SHA-256 matched. Corrupted same-size input rejected without successful output or project mutation. SQLite reopened with exact project and result. Chat archive may change between separate jobs.

120s synthetic 320x180 30 FPS overlapping video/text, 1 encoder thread: 3600 frames, render 29.556s, output 8,657,239 B, peak sampled disk 14,545,126 B, source digest unchanged. FFmpeg direct-child peak working set 48.61 MiB, 592 samples, 2 query errors, 0 snapshot errors. Not total process-tree RAM or real multi-hour 1080p VOD.

Proxy source/profile/range hit returns original producer asset ID via a new job without new encode/file. Protected references checked conservatively; cleanup remains read-only.

## Isolated unsigned 0.3.2 development packages

| File | Bytes | SHA-256 |
| --- | ---: | --- |
| vod-automation-studio-0.3.2-windows-amd64-setup.exe | 12439375 | 18ea02e387b2997636f8b735342a46c00b729f6ec3cff11327817c23105588d9 |
| vod-automation-studio-0.3.2-windows-amd64.zip | 17816753 | 2e62dc0f5cefa1322b85a8ac0212a6bdb0d909cd26d3e4eecd6400717ab41a13 |
| vod-automation-studio-0.3.2-linux-amd64.tar.gz | 10088472 | 0d1f5832602a0f3e4e445e04c0b51c154f639061acbed08526d4ab3c49ff3351 |

Manifest webBuild=prebuilt because the independently built web/dist was reused. Not a clean CI release. Installer not executed; Linux not executed natively. Old packages preserved.

## Changed files and acceptance

Exact comparison against previous 292 hashes: evidence `changed-files.txt`, current `source-sha256.txt`. Main source groups: internal/composition/multitrack_*, internal/core/multitrackjobs*, proxy_reuse*, proxy_storage.go, proxy_http.go, chat_layer*, internal/jobs/proxy_catalog*, assets.go, workflow_profile*, store.go, workflow.go, internal/assets/library.go, render_registration_test.go, internal/chat/filter*, internal/chatrender/mapping*, metadata.go, internal/backup/db.go and p1_multitrack_test.go, cmd/vod-core/main.go, Svelte/TS editor/recovery/cover/chat/inventory/workflow/API, tests, scripts/Build-Windows.ps1, scripts/Build-LinuxCross.ps1, CI and docs.

[MULTITRACK.md](MULTITRACK.md) details supported model and use. [V1-ACCEPTANCE.md](V1-ACCEPTANCE.md) records all 32 criteria; all product gates remain open. No animated scale, animated/faded split, cross-track drag, multi-hour V2, full chunked proxy playback/GC, graphical emote or physical channel folder routing. Native Linux/systemd, actual two-machine media transfer, clean installation and real provider acceptance require separate authorized environments. Standalone bounded remote protocol remains disabled in Core. No AI/Shorts/automatic subtitles.
