# P1 scale development candidate — 10/11 December 2026

Windows x64, `develop/v1`, HEAD `057479e`, uncommitted working tree; the 320 previous source hashes matched before changes. The local validation run crossed midnight Istanbul time. No real account, upload, provider mutation, installation, commit, push, deployment or release. Previous candidates are preserved. Independent agents covered range engine/editor, proxy, GC, chat, resumable transport, profiles, desktop and SBOM; prime integrated and verified them. Some older agent sessions could not be resumed and were replaced.

## Reproduction and results

Evidence directory: `.cache/v1-p1-scale-20261210/`. Run in repo root with pinned `.tools/go/bin/go.exe`, Go 1.27.5, Node 24.19.0, locked dependencies; offline Go (`GOPROXY=off`, `GOSUMDB=off`, `GOMAXPROCS=2`). No user media is used.

| Command | Result |
| --- | --- |
| `VOD_COMPOSITION_FFMPEG_TEST=1 VOD_CHATRENDER_FFMPEG_TEST=1 go test -json -count=1 -p 1 -timeout 240s ./internal/composition ./internal/core ./internal/assets ./internal/jobs ./internal/chat ./internal/chatrender ./internal/backup ./internal/download ./internal/media ./internal/remote ./internal/instance ./cmd/vod-core ./cmd/vod-maintenance ./cmd/vod-tray` | 13 test-bearing packages pass; Core command compiled with no test files. 663 pass events including 280 top-level tests, five optional skips (four resource tests and installed media version probe). `go-scoped.jsonl`. |
| `go vet -p 1` on the same packages | Exit 0; `go-vet.txt`. |
| `go test -p 1 -count=1 ./internal/core -run 'TestP1ChatRange|Test.*ChatWindow' -v` with chat FFmpeg enabled | Three PASS after platform-independent filename correction; `chat-window-portable.txt`. |
| `go test -p 1 -count=1 ./internal/composition -run '^TestMultitrackLongRangeResourceSmoke$' -v` with VOD_MULTITRACK_RESOURCE_SMOKE=1 | PASS, separate measured run; `long-range-resource.txt`. |
| Targeted real codec matrix, Core V2/V3 preview/export, proxy and asset identity | PASS; `codec-matrix.txt`, `core-range-integration.txt`, `asset-http.txt`, scoped JSONL. |
| `npm.cmd run check`, `npm.cmd test`, `npm.cmd run build` in web | 0/0 Svelte, 90/90 Node tests, production bundle built. `web-check.txt`, `web-tests.txt`, `web-build.txt`. |
| `node web/tests/browser-smoke.mjs` with STUDIO_SMOKE_CORE pointing to candidate core.exe and STUDIO_SMOKE_WORK to isolated browser directory | 23 PASS, zero browser runtime exceptions, exit 0. `browser-final.txt`. |
| `node --test packaging/bundle.test.mjs packaging/sbom.test.mjs` | 12/12 PASS. `packaging-tests.txt`. |
| `scripts/Build-Windows.ps1 -GoExe <pinned> -NodeDir <pinned> -NsisExe <pinned> -OutputDirectory <evidence>/windows-candidate -SkipWebBuild` | PASS; EXE/ZIP, staged manifest, SHA and SBOM verified. `windows-build.txt`. |
| `node scripts/Test-PackagedCore.mjs <windows-bundle> 0.3.2-dev` | PASS; loopback real process, web assets, graceful stop and persisted pause. `packaged-core.txt`. |
| `scripts/Build-LinuxCross.ps1 -GoExe <pinned> -NodeDir <pinned> -OutputDirectory <evidence>/linux-final` | PASS after filename correction; Linux amd64 cross-compile, archive, manifest/SBOM/hash. `linux-final.txt`. Not native service execution. |
| `CGO_ENABLED=1 go test -race -count=1 -p 1 ./internal/jobs -run TestProxyEviction` | BLOCKED: `cgo: C compiler "gcc" not found`. No compatible compiler installed by this work. `race.txt`. Remote CI not executed. |

The browser run exposed a same-identity catalog-refresh reset in ProxyRangePanel; fixed with scalar identity key and restart instance fencing. The smoke assertions were updated to accept either verified full proxy producer (the new range can equal the whole short source) and to wait for cover save acknowledgment before selecting a template. Final full browser run passed. Linux initial cross-build failed because the common chat helper had an accidental `_windows.go` suffix; renamed to `chat_layer_windowset.go` without changing logic and reran chat tests and cross-build. The first resource fixture exceeded its bounded 20 MiB cap and ended at 469.3 s; reran with CRF34 and a bounded 620 s fixture, not an unbounded disk increase.

## Measurements and precise limits

- V3 620 s actual 64x64 H.264/30 FPS source: 271,144 B, original SHA-256 unchanged; 611.5–613.5 s at project 5h+11.5 s produced 60 decoded frames, exact color transition at frame 15, 3,122 B output, measured 1.060 s in worker's isolated run. Different 4h+800ms sparse document range matched reference with max RGB MAE 3.441, audio correlation 1.00000 and energy ratio 0.99986. A timestamp-irregular fixture was rejected before publication. Animated scale was pixel-tested; audio-only late range tested silence and signal phase.
- New resource smoke: 620 s moving 160x90 source, 5,955,445 B, source 560–590 s at project 5h+60 s, one encoder thread, 900 frames, wall 1.709 s, output 582,319 B, sampled peak disk 6,539,298 B. FFmpeg direct-child observed working set 30.53 MiB (35 samples, 2 query errors, 0 snapshot errors); not process-tree memory. Source hash unchanged. No multi-hour, GPU or 1080p throughput claim.
- Core integration: two-hour sparse project with unavailable early media, one-second late range, real chat and output; preview/export decoded video and ASS digests equal, original/revision preserved. Browser separately saved an independent two-hour V3 copy, verified viewport and rendered selected range, retained V2.
- Proxy: actual 61 s source split into [0,60000) and [60000,61000), verified coverage and restart reuse. Source pin, tamper, lease and protected-reference tests. Offline exact GC actually removed a synthetic derivative with durable receipt, unchanged source, rollback/fault/review cases. No user media deletion or automatic GC.
- Chat: one-snapshot window carry, provenance counts and bounded gap report. 24fps FFmpeg range comparison (36 frames) max channel difference 3. Real archive completeness and graphical emotes unknown/not implemented.
- Hybrid: 9,437,307 bytes transferred on local TLS, dropped ACK, reopened receiver, resumed verified prefix, sealed/published with full SHA. Receiver/permit scope/lease/cancellation/receipt corruption/quota tested. Product listener, dispatcher, asset registration and real two-host acceptance are not enabled.
- H.264 60 fps and H.265/AV1 30 fps tiny real fixtures: stream copy packet hashes and CPU proxy decoded timestamp comparisons passed. V3 only supports bounded audited frame-grid sources, not arbitrary VFR. No perceptual or production quality claim.

## Unsigned isolated development artifacts

All were built using independently rebuilt `web/dist` (`webBuild=prebuilt`); existing distribution packages were not overwritten. Windows package was built before the portable chat-helper rename (same Windows code); Linux was rebuilt after it. No installer executed. SBOM distinguishes Go binary module metadata from installed locked npm build graph and external FFmpeg/WebView2. Unknown licenses and notices still require release review.

| File | Bytes | SHA-256 |
| --- | ---: | --- |
| vod-automation-studio-0.3.2-windows-amd64-setup.exe | 13378521 | 18aa27668fb27481693e8aabde704d600ea496f9603c2223207204a97cfecc47 |
| vod-automation-studio-0.3.2-windows-amd64.zip | 18792824 | 71bc90a83fdb589512e76b819f0d273159fe09042a931ab52869d3cf071ea84c |
| vod-automation-studio-0.3.2-linux-amd64.tar.gz | 11039477 | b23e36363df4ebebb35caf1a04cefcdd276a60405c87e86fd3a962e758793568 |

## Remaining gates

Exact change list and source hash manifest: `changed-files.txt`, `source-sha256.txt` under the evidence directory. [Long timeline](LONG-TIMELINE.md) describes actual UI/API limits. Whole multi-hour segmented render/checkpoint/assembly with A/V boundary proof; continuous proxy playback/partial encode recovery; graphical chat; physical folders; GPU; app-level resumable transfer integration; fresh installer/autostart/native systemd; independent security audit; race; actual providers; signing/license review/release remain open. [V1 acceptance](V1-ACCEPTANCE.md) keeps all 32 product gates open.
