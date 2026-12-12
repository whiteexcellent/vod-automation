# P1 full — 2026-12-11 validation

Branch `develop/v1`, HEAD `057479e`, dirty candidate. All 362 prior source SHA-256 values matched before edits. No commit, push, provider request, account operation, installation or release. Prior validation is in VALIDATION-2026-12-10-P1-SCALE.md. Evidence directory `.cache/v1-p1-full-20261211/`, exact candidate source and change manifests `source-sha256.txt` and `changed-files.txt`.

## Reproduce on the local Windows development host

From repository root, use pinned `.tools/go/bin/go.exe`, Node 24.19.0 in `.tools/node/node-v24.19.0-win-x64` and local FFmpeg/FFprobe. `GOPROXY=off`, `GOSUMDB=off`, `GOMAXPROCS=2`. Use isolated fixture data, never the user's production database.

| Command / scope | Result |
| --- | --- |
| `go test -json -count=1 -p 1 -timeout 300s ./internal/composition ./internal/core ./internal/assets ./internal/jobs ./internal/chat ./internal/chatrender ./internal/backup ./internal/remote ./cmd/vod-core` with `VOD_COMPOSITION_FFMPEG_TEST=1 VOD_CHATRENDER_FFMPEG_TEST=1 VOD_REMOTE_FFMPEG_TEST=1 VOD_COMPOSITION_LONG_FFMPEG_TEST=1 VOD_MULTITRACK_FULL_RESOURCE_SMOKE=1` | exit 0; 513 pass events, 244 top-level, 4 test skips, cmd/vod-core has no tests. go-scoped.jsonl. |
| `go vet -p 1` same package list | exit 0, vet.txt. |
| `go test -p 1 ./internal/core -run '^TestFullRenderCrashResume$' -count=1 -v` with composition FFmpeg flag | exit 0; full-crash-final.txt; rerun also in scoped suite. |
| `npm run check`, `npm test`, `npm run build` in web | all exit 0; Svelte 0 errors/warnings, 103/103 Node tests; web-{check,test,build}.txt. |
| Isolated real Core + `web/tests/browser-smoke.mjs` | 24 PASS; saved V3 full MP4/catalog/receipts, range and V2 regression, cover/chat/profile and private gate, no browser runtime exceptions; browser-smoke.txt. This run preceded final remote panel-only change; final panel unit tests and check/build passed. |
| `web/tests/browser-range-continuity.mjs` against isolated Core/web | Worker local real browser PASS: 181 s fixture, ready adjacent ranges, stop at missing range, stale and cancellation guards; 6 focused unit tests. No gapless guarantee. |
| `node --test packaging/bundle.test.mjs packaging/sbom.test.mjs` | 12/12 exit 0; package-tests.txt. |
| `scripts/Build-Windows.ps1 -GoExe <pinned-go> -NodeDir <pinned-node> -NsisExe <local-nsis> -OutputDirectory <evidence>/windows-candidate -SkipWebBuild` | exit 0; local EXE/ZIP, uses separately passed web build. |
| `scripts/Build-LinuxCross.ps1 -GoExe <pinned-go> -NodeDir <pinned-node> -OutputDirectory <evidence>/linux-candidate` | exit 0, amd64 cross build, verified bundle and SBOM. Not native Linux. |
| `CGO_ENABLED=1 go test -race -p 1 ./internal/jobs -run TestRenderCheckpoint` | blocked, exit 1: gcc not found. race.txt. No compiler installed. |

Skipped tests: TestMultitrackResourceSmoke, TestMultitrackLongRangeResourceSmoke, TestResourceProfileSmoke (their independent opt-in resource flags not enabled), TestFullRenderCrashChild (helper invoked and killed by parent test). No unrelated package root sweep claimed. Prior P0 tests not in the scoped run retain previous evidence. Expected negative TLS certificate test may log handshake failure.

## Whole render and transfer evidence

- Actual short 30/60 FPS assemblies compare decoded frames and audio: 51/102 exact section-versus-final pixel frames, 81,600 presentation samples; single AAC encode after ALAC intermediates; silence and seam timing. Incompatible profile/PTS and existing output rejected. No GPU encoding or broad VFR acceptance.
- `TestFullRenderCrashResume`: actual child killed after first committed section, expired lease goes to needs_review; same-size section tamper rejected; explicit same job resume reuses 1/2; final 2,107,875 bytes, scoped recovery+render 6.644 s. Original SHA unchanged. Separate fault injected after final proof and before publication: same verified final reconciled without re-encoding; SHA-256 2ec286be92110cdc64a063ffd2f79aa290859fcc33b027759b6f125e80f86db4.
- Actual 600.1 s 64x64/30 FPS synthetic motor assembly: 18,003 decoded frames, 28,804,800 presentation audio samples, 929,789 B, scoped elapsed 11.135 s. Not a full product crash/restore test at this duration.
- `TestMultitrackFullResourceSmoke`: 120 s moving 160x90/30 FPS, 2 sections; source 2,155,891 B, wall 13.536 s, final 6,096,171 B, 3,600 frames, sampled peak logical disk 13,581,129 B, source hash unchanged. Observed direct FFmpeg child peak working set 32.22 MiB, 271 samples, 7 query errors, 0 snapshot errors. Not total process-tree memory, CPU utilization, physical allocation or representative 1080p/60 throughput.
- Frozen chat uses one SQLite archive snapshot with deterministic fingerprint and bounded ASS section generation; changed archive fails closed. Three-section real FFmpeg comparison. Graphic badges/emotes not implemented.
- Product opt-in TLS transfer: source download fixture, real local TLS lost committed-chunk response, explicit same-live-fence repeat, exact sealed proof, explicit coordinator local asset publication and repeat hash verification. No real media provider fetch or physical two-host run. No process restart/new-lease transfer recovery; legacy metadata-only download lease issue is not repaired by v2. Retention cleanup remains open. Coordinator flags `--remote-resumable-dir`, `--remote-resumable-max-file-bytes` (default 4 GiB), `--remote-resumable-max-total-bytes` (default 16 GiB); agent `--agent-resumable`. Existing private staging directory outside local data root; configure TLS and explicit device permission. Defaults disabled. See internal/remote/RESUMABLE.md. Remote UI opt-in/publish/resume exact identity and 6 focused tests; no two-host UI acceptance.

## Unsigned development artifacts

Under evidence `windows-candidate/` and `linux-candidate/`, version 0.3.2 (no release/installation). Source includes uncommitted changes. Previous packages preserved.

| File | Bytes | SHA-256 |
| --- | ---: | --- |
| vod-automation-studio-0.3.2-windows-amd64-setup.exe | 13510144 | 846a734be9d40c22f7844659de83f40d5874cc1d29d49dca94abd782e4e9483b |
| vod-automation-studio-0.3.2-windows-amd64.zip | 18966328 | 3ac85f4b951a7fa9c3f49da7daed191fe1bd7128183176017740cca5818f8fb1 |
| vod-automation-studio-0.3.2-linux-amd64.tar.gz | 11210795 | 7d45ef5733023d8d130cca39ac21e87239659aade1ebec3ede7dfde07e39ff3e |

## Remaining gates

32 acceptance records updated, zero full-product acceptance gates closed. Actual 2/4/8/12-hour 1080p/60 media; whole-system CPU/RAM and ENOSPC/power loss; frame-level partial encoder recovery, gapless proxy, broad VFR/HDR and GPU; physical channel folder and graphical chat; transfer new lease/restart/retention; native Linux/systemd, clean Windows install/update/uninstall/autostart, independent security audit/race, licensing/signing and real providers. No real Kick/YouTube authorization or V1.0 publication. New checkpoint metadata is operational, deliberately omitted from sanitized portable restore. Unknown files are retained. Source and final hash checks do not guarantee behavior under physical hardware failure.
