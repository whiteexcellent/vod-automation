# VOD Automation Studio web

The Studio is a Svelte 5 + TypeScript + Vite frontend served from the
same loopback origin as the Go core. Node 24 or newer is required for the
web development/test scripts.

From this directory:

```sh
npm ci
npm run check
npm test
npm run build
```

Start the core from the repository root with its normal `web/dist` directory.
Open the loopback address printed by the core. For development, run
`npm run dev` while the core listens on `127.0.0.1:8765`; Vite's loopback
proxy forwards API requests without requiring a remote CORS exception.

The interface uses capability flags from the core, actual task states and
revision-checked project updates. Demo mode contains only a sample timeline;
it does not issue mutation requests. The real editor preserves source files,
and project saves retain the server revision. A conflicting revision keeps
the local edits and offers a separate copy or explicit reload.

Browser preview is dependent on browser codec support. FFmpeg may support
inputs a browser cannot play. Local filenames with characters outside the
ASCII header-safe set are normalized before import and the displayed name
change is reported. Direct video downloads require authorized HTTPS files;
Kick webpages and protected/signed links are unsupported. The separate HLS
form accepts authorized, finite, same-origin, unencrypted MPEG-TS playlists
only, with core-side verification; no automatic Kick discovery. Imported chat
and webhook observations do not establish complete historical coverage.
Chat overlay renders observed messages onto a new MP4 with the default
resolution-matched template and explicit source time alignment.
YouTube operations require a configured account and explicit authorization;
the default upload visibility is private. The cover maker creates local
1280×720 JPG/PNG files and can add compatible images to the library.

## Isolated Windows browser smoke

With FFmpeg and Chrome or Edge installed, build a fresh core binary from the
repository root:

```powershell
New-Item -ItemType Directory -Path .cache/web-smoke -Force
go build -o .cache/web-smoke/core.exe ./cmd/vod-core
cd web
npm run build
npm run test:browser
```

If the repository uses the portable Go installation, substitute its
`go.exe` path. Optionally set `STUDIO_SMOKE_BROWSER` to the exact Chromium
executable path. The smoke uses a new disposable core directory, an OS-assigned
loopback port, synthetic 60 FPS media and JSONL, and an isolated browser
profile. It verifies the built UI, actual local API/media operations and
conflict handling without connecting provider accounts or uploading remotely.
It shuts down only the child processes it owns. Browser screenshots remain
under `.cache/web-smoke/`.
