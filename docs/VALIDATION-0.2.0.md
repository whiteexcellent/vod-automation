# 0.2.0-dev validation record — 2026-12-10

Local development baseline, not a production release. No real provider
credentials, live upload, external media access, installation or registry
change, push or publication was performed. Legacy data was not read or migrated.

## Executed acceptance checks

| Check | Result |
| --- | --- |
| Go test -p 2 -count=1 ./... (both FFmpeg renderer flags enabled) | PASS, 18 tested packages; cmd/vod-core and internal/assets have no direct package tests |
| go vet ./... | PASS |
| Svelte diagnostics | 0 errors / 0 warnings |
| Node unit tests | 3/3 |
| Production web build | PASS; JS 198.37 kB, gzip 68.85 kB |
| Real browser / isolated Core | PASS: import and byte range, timeline undo/redo, autosave and revision conflict, real 60 FPS FFmpeg export, SSE and pause/resume, JSONL and chat overlay, cover JPEG, saved text composition and 60 FPS output, persisted Eco/bandwidth settings, authorization gates, private default, demo isolation, TR/EN; zero runtime exceptions |
| Windows portable package | PASS: isolated tray/Core ownership, single instance, health and pause/resume, UI HTML, WebView2 native window, graceful EOF shutdown |
| NSIS setup | Compiled, not installed/uninstalled |
| Linux amd64 | Cross-built Core and maintenance with CGO disabled; tar file modes 0755 on executables; no complete Linux process/service acceptance run |
| Maintenance | Packaged command help; backup/verify/restore and Ed25519 update verification covered by synthetic Go tests |
| Remote coordinator | Local TLS integration, concurrent claims, fencing, cancellation, revocation, expiration/restart; not an actual multi-host deployment |

Initial browser run failed because a generic checkbox selector matched a
hidden composition control before the chat coverage request finished. The
test now waits for the specific enabled time-zero acknowledgment and
selects visible controls. The full expanded browser run passed.
WebView2 reported Windows class unregister error 1412 during shutdown;
the window and owned processes still stopped correctly.

## Local artifacts in dist/

| File | Bytes | SHA-256 |
| --- | ---: | --- |
| vod-automation-studio-0.2.0-windows-amd64.zip | 17311711 | 52c69fe76ee4e04a5f60da51b2f207761c445fca297cfba3668b842bf3cb3bc2 |
| vod-automation-studio-0.2.0-windows-amd64-setup.exe | 12030211 | 5320ad696941f084b87050d353bcc1e1507915c2340adbf0dbcaec39824a1877 |
| vod-automation-studio-0.2.0-linux-amd64.tar.gz | 9613393 | 1d8062855f9cec9ef0fe077f3a2f3f49701a23f42240fa9b5d0135780e0b522b |

SHA-256 values were recalculated and matched the manifests. The Windows
and Linux packages contain the same tested web build. These checks are
not a code-signing or production-update trust claim.

## Open V1 gates

- Verified official Kick VOD discovery and historical chat retrieval; live
  polling/subscription and permitted-source end-to-end tests with owner credentials.
- Provider-driven scheduling, live resumable upload and private visibility,
  owned library/playlist operations on a real explicitly authorized account.
- Multi-clip layered composition, arbitrary motion/keyframes, transitions,
  rich chat emotes/badges and reusable cover/chat template management.
- Authenticated multi-host deployment, unified asset transfer/resume and
  integrity, remote render/upload, durable remote/local reconciliation.
- Actual installed-user upgrade/uninstall/autostart, service runtime, signed
  release and update download/install/rollback; backups are unencrypted.
- Long-duration high-resolution and large chat archive resource benchmarks,
  GPU matrix, independent full security review.

See ARCHITECTURE.md and README.md for supported scope. The previous
0.1.0 outputs and Git history remain separate. This development baseline
does not meet all original V1.0 acceptance gates.
