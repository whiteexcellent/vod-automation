# VOD Automation Studio

Windows-first Go/Svelte Studio for authorized media archiving, local editing and deliberate YouTube publishing, with an optional Linux Core. Current source version: **0.3.2-dev**; package version: **0.3.2**.

**Development / HOLD:** real provider operations, automatic Kick VOD discovery, production server or multi-host deployment, installed upgrade/uninstall acceptance, and public distribution are not approved release paths. Existing packages and validation records belong to earlier development snapshots; they do not prove the current worktree. No account is connected by default, and no public release is authorized.

Start with [Türkçe / English setup](docs/SETUP.md), see the [detailed YouTube setup](docs/YOUTUBE-SETUP.md), then check the [capability and release-gate matrix](docs/CAPABILITIES.md). The [architecture](docs/ARCHITECTURE.md) and [local API contract](docs/openapi.json) describe the development implementation.

## Run on Windows

For an explicitly approved local development bundle, verify its hashes, extract the portable ZIP into a new folder, or use the per-user NSIS installer. Start `vod-tray.exe` from that folder or the installed shortcut. The notification-area controller owns Core and opens Studio; closing Studio does not stop the tray or jobs. Exit from the tray to stop its owned processes gracefully. The browser interface is at http://127.0.0.1:18765. Native Studio requires WebView2; use the default-browser menu item for Google consent.

The installer is unsigned, installation/upgrade/uninstall are not accepted for production, and startup at login is opt-in. Portable means no installer is needed; the default data directory is still outside the executable folder.

FFmpeg and FFprobe must be supplied separately on PATH, or with Core's `--ffmpeg` and `--ffprobe` executable flags. Software H.264/AAC and libass are needed for corresponding render features; Core advertises the capabilities it detects. No FFmpeg binary, credentials, old videos or automatic runtime downloads are bundled.

Development from the repository root, after obtaining the pinned tools (isolated local Core; stop a running tray first):

~~~powershell
cd web
npm ci --no-audit --no-fund
npm run check
npm test
npm run build
cd ..
$data = Join-Path $env:LOCALAPPDATA 'VODAutomationStudio\dev-data'
go run ./cmd/vod-core --mode pc --listen 127.0.0.1:18765 --data-dir $data --web-dir web/dist --admin-auth-legacy-local
~~~

Distribution scripts pin Go 1.27.5, Node 24.19.0, npm 11.17.0 and NSIS 3.13. The root module declares Go 1.26.0. See [build commands and verification](docs/SETUP.md#developer-builds). Build scripts describe the expanded package: Core, maintenance, Windows tray/Studio where applicable, allowlisted web assets, FFmpeg instructions, notices, manifest and SHA-256 sums. A fresh current-source build remains required for release acceptance. Do not distribute while licensing review is unresolved; no root project license is selected here.

## Local data and security

The Windows tray defaults to `%LOCALAPPDATA%\VODAutomationStudio\data` (configuration-directory fallback if LOCALAPPDATA is absent). Direct Core defaults to `os.UserConfigDir()/VODAutomationStudio` and may use a different location. Use an explicit fresh `--data-dir` for independent testing. Core stores SQLite job/project/account metadata, a separate chat SQLite database, and a media library with SHA-256 records. It reserves 2 GiB free disk space by default and limits individual imports/downloads to 64 GiB (adjust with `--reserve-mib`, `--max-import-mib`). A single local runner handles jobs; the instance lock prevents two Core processes from sharing a data directory. These limits are application guards, not filesystem quotas.

**Never use `.legacy-local/` or an alias to it as the data or configuration directory.** It is a protected historical location, not a migration source for the new application. There is no automatic migration of old databases, tokens, upload checkpoints, jobs or media. Leave the historical data intact; bring only separately authorized media/chat exports into a fresh library. Do not copy credential blobs or reuse old queue files.

Core now requires an explicit management policy at startup. `--admin-auth-required --admin-auth-store PATH` accepts only a pre-enrolled, OS-verified store bound to the exact Core data directory; startup refuses before any listener on missing, empty, pending, unsafe or unsupported storage. Core never creates or enrolls this store. Windows public verifier storage remains unsupported, and the trusted enrollment console/browser login UI and Linux native-runtime acceptance are still outstanding. The explicit `--admin-auth-legacy-local` option preserves the old PC-only unauthenticated loopback policy; it is not authentication, is not allowed for server/hybrid, and must never be used for an enrolled installation. With neither policy selected, Core exits. PC, server and hybrid profiles are selected with `--mode`; server/hybrid can separately enable a TLS agent listener, and hybrid can enroll as an outbound agent. Remote jobs are currently metadata-only: only scoped media probe/authorized download work is dispatched, and downloaded assets remain on the agent. A separate small-artifact protocol foundation exists in `internal/remote` (8 MiB/file, 32 MiB total reserved logical bytes, 48 KiB chunks), but Core passes `Config.Artifacts=nil` and Health reports `remote_artifact_transfer.available=false`. It is only opted into by isolated package tests, with no app agent, UI or asset-library integration; do not treat it as remote file transfer. Windows uses DPAPI; Linux requires an explicitly provisioned private AES-GCM key for protected credentials. No plaintext fallback or headless OAuth. See [actual Core flags and profiles](docs/SETUP.md#core-cli-reference). Production service activation and public exposure remain HOLD.

## Typical local workflow

1. Import a permitted media file, or submit an authorized direct HTTPS download or finite unencrypted same-origin MPEG-TS HLS VOD (no keys, query credentials, fMP4, live playlists or discontinuities). Real external-media tests are on HOLD.
2. Inspect the source and preview in Studio; create a project and trim/arrange clips. Full-source auto export uses stream copy when supported; accurate editing and chat overlay encode. Inspect the output quality report. Structural FFprobe validation and SHA-256 checks do not prove every packet decodes.
3. Import permitted chat JSONL, inspect its time range and coverage, and optionally render a chat panel into one video with explicit UTC start/end alignment. Adjust geometry, colors/opacity, font, timing and offset; save browser-local presets or exchange versioned JSON. Missing intervals are unknown. Chat rendering and composition are separate operations.
4. Design a local cover from a color, local image or a seeked local video frame (browser-supported codecs). Adjust title/subtitle styles, coordinates and logo; import/export validated JSON templates; export 1280×720 JPG/PNG within 2 MiB or add it to the library. Templates reference existing local assets rather than copying media.
5. In a future owner-authorized provider validation, configure a new Google Desktop OAuth client, specify the intended channel's full UC ID, and consent in a system browser on the Core host. Saved credentials alone are not a verified connection. Manual uploads default to private; unlisted is a separate choice and public requires explicit confirmation. Keep real provider operations and public publishing on HOLD. Do not create a duplicate upload if the previous outcome is uncertain.
6. The workflow panel accepts an explicitly authorized completed source with stable channel/source identity and a time range. It queues a download requiring verification, then optionally one private YouTube upload, with an Istanbul-date title template. Identical sources are deduplicated; conflicting data is rejected. This is a manual-input durable chain, not provider-triggered discovery or scheduled public publishing.
7. The composition editor supports up to eight sequential trimmed clips (12 hours combined), timed text/image/logo overlays (up to eight), canvas size, gains, optional soundtrack and opening/closing fades. Cut, split, reorder, undo and redo without modifying originals. Legacy single-clip project documents remain readable. FFmpeg renders a new file; the approximate browser preview is not an exact render guarantee. Independently overlapping video tracks, inter-clip crossfades and motion keyframes are not implemented.
8. Choose Eco, Balanced or Performance and optional transfer limits; changes apply to future jobs. YouTube library code lists owned videos/playlists and queues checked playlist insertion; live operation remains unverified.
9. In the development build after 0.3.2, open **Schedule next local job** to choose a priority and earliest start in your local time. In **Task queue**, use **Edit schedule** while the job is queued. Core saves both settings across restarts and runs the highest-priority eligible job when the queue is active.

## Offline maintenance

A metadata-only backup fits on separate storage when the media archive is large. Restore can verify and reconnect a separate media copy. See the [recovery guide](docs/RECOVERY.md). V1 work and acceptance evidence are tracked in the [roadmap](docs/ROADMAP.md) and [test matrix](docs/TEST-MATRIX.md).

Stop Core, then use the bundled `vod-maintenance` (Windows: `vod-maintenance.exe`):

    vod-maintenance backup --data-dir ABSOLUTE_DATA --archive NEW.zip
    vod-maintenance verify --archive ABSOLUTE_BACKUP.zip
    vod-maintenance restore --archive ABSOLUTE_BACKUP.zip --data-dir NEW_DIRECTORY
    vod-maintenance verify-update --manifest FILE --signature FILE --public-key FILE --package FILE

Use absolute paths, a new archive outside the data directory, and a new restore directory. The sanitized backup includes registered media and selected database records, but excludes credentials, YouTube account records, protected checkpoints, operational job payloads/results, workflows, leases and remote state. Nonterminal job records are restored as review-only and automation is paused. Unknown/unregistered files are not copied. Archives are unencrypted and can contain private media and chat. A process crash during backup can leave private temporary database scratch files; never publish or share them.

Update verification requires an independently trusted raw 32-byte Ed25519 public key, raw 64-byte signature, exact signed update-manifest bytes, a newer matching platform/version package and SHA-256/size match. A distribution `MANIFEST.json` or unsigned checksum list is not that signed update manifest. Verification never downloads, installs, replaces or rolls back software. Current development packages are unsigned. See [maintenance limits](docs/SETUP.md#offline-maintenance).

## Kick integration

The official app token + channels API polling adapter is opt-in. In a separately authorized live test, supply newly created JSON with `client_id` and `client_secret` in a private file outside version control using `--kick-client-file`. Register channels in Studio. Nominal polling is every 60 seconds with rate-limit/authorization backoff. No live access is assumed just because the config exists. Keep the flag unset for offline use.

Signed ingress accepts configured `chat.message.sent` and `livestream.status.updated` events on its own loopback listener. The configured subscription identity and signature are checked. A real subscription/HTTPS relay is a separate integration task on HOLD; it is not provisioned automatically. `channel.followed` is not an accepted event in this Core configuration and is not VOD-completion evidence.

No supported documented automatic completed-VOD discovery/download or historical chat API has been established. A stream ending does not mean a VOD exists, and missing chat intervals are unknown. Use permitted source files/direct URLs and chat JSONL; no undocumented endpoint is enabled as a discovery workaround.

## Verification and status

The [0.3.2 validation record](docs/VALIDATION-0.3.2.md) identifies the local packages and their source commit. The previous [0.3.1-dev validation record](docs/VALIDATION-0.3.1.md) contains executed local regression and smoke results, new package paths, exact SHA-256 values and outstanding release gates. The earlier [0.3.0-dev record](docs/VALIDATION-0.3.0.md) belongs to a different snapshot. New changes require new evidence. Run `go test -p 2 -count=1 ./...`, `go vet ./...`, desktop module checks, `npm run check`, `npm test`, `npm run build`, and `node --test packaging/bundle.test.mjs` as appropriate. Additional synthetic FFmpeg checks use `VOD_CHATRENDER_FFMPEG_TEST=1` and `VOD_COMPOSITION_FFMPEG_TEST=1`.

Account verification/removal, local download reconciliation and upload cancellation/resume passed bounded local Core/mock checks. The Windows portable bundle passed native lifecycle smoke; the installer is unexecuted and Linux is cross-built only. Keep real provider operations, service deployment, installer activation and public exposure on HOLD. No claim of V1.0 completion is made.
