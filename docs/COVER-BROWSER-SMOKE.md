# Offline cover editor browser smoke

Scope: V1-10.1–10.4; bounded local evidence for A16/A27, not full acceptance.

`web/tests/cover-browser.mjs` exercises the production Svelte bundle using a single installed Chrome session and a freshly built isolated Core, with `--disable-media` (no FFmpeg/FFprobe processes). It generates a 32×24 RGBA PNG in browser memory, imports it through the Studio file control, and navigates to the existing YouTube tab solely to use its local CoverPanel. No account, provider, credential, upload job, or external service is used. The only permitted browser writes are three local `POST /api/v1/assets` imports; external requests and provider action routes are blocked.

## Run (Windows PowerShell; existing tools, offline)

From the repository root, after API and UI integration has settled:

```powershell
$work = Join-Path (Resolve-Path .cache).Path ('cover-browser-w10-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $work | Out-Null
$env:GOPROXY = 'off'; $env:GOSUMDB = 'off'; $env:GOTOOLCHAIN = 'local'
$env:CGO_ENABLED = '0'; $env:GOMAXPROCS = '2'
& .\.tools\go\bin\go.exe build -p 1 -o (Join-Path $work 'vod-core.exe') ./cmd/vod-core
if ($LASTEXITCODE -ne 0) { throw 'Core build failed' }
Push-Location web
try {
  & ..\.tools\node\node-v24.19.0-win-x64\node.exe node_modules/vite/bin/vite.js build --outDir (Join-Path $work 'web-dist') --emptyOutDir
  if ($LASTEXITCODE -ne 0) { throw 'Vite build failed' }
} finally { Pop-Location }
$env:VOD_COVER_BROWSER_WORK = $work
& .\.tools\node\node-v24.19.0-win-x64\node.exe web/tests/cover-browser.mjs
```

Optional `VOD_COVER_BROWSER_CHROME` selects an existing installed Chrome executable. Never reuse a run directory or overwrite older packages. The harness samples only its own scratch tree against 64 MiB and allows up to 165 seconds for work, reserving the remaining 15 seconds for cleanup. This is a sampled limit rather than a filesystem quota. The browser profile is removed after shutdown; the isolated data, downloaded template/images, screenshots, logs and evidence JSON remain for review.

## Assertions and limits

- Exact input asset identity, SHA-256, content and alpha; background and logo selection; per-layer focus, reorder, edit/removal/crossing locks, duplicate, text, undo/redo, keyboard nudge.
- Actual downloaded v2 JSON template is imported into a newly mounted editor, then exported again and compared. Asset IDs and layer values are preserved; session locks are intentionally not persisted.
- Actual PNG/JPG download and local library save; independent browser image decode validates 1280×720 dimensions, fully opaque composition over the chosen background (including transparent input pixels), file type signature, ≤2 MiB and exact bytes/SHA match against Core. The imported original is unchanged.
- No selected-layer state or cover project revision/CAS exists in the current CoverPanel. Do not confuse JSON schema version with revision fencing. Cover saves use ordinary `importAsset`, which registers a catalog `source`, not a verified derived role. Report this as an explicit gap, not a passing derived-role assertion.
- `PASS_SUPPORTED_SCOPE` means the implemented local assertions passed, not that all V1-10 tasks or A16/A27 passed. Actual revision conflict, derived provenance, video-frame cover and provider acceptance are outside this smoke.

## First bounded run — 2026-12-11 (TR)

**FAIL / partial local evidence, not a gate pass.** `.cache/cover-browser-w10-6493bc6023c8497ab74daa8e01dcff53/` contains the preserved failure evidence. Pinned Go 1.27.5 offline build and pinned Node 24.19.0 Vite build both exited 0; direct Svelte check reported 0 errors/0 warnings. API SHA-256 `15830931D49E24DA18EB0CC170FF647B227C73D1B249AA5E5397DCDFC270FA47` and OpenAPI SHA-256 `490D20FAFCD26DF73532F30A3E1DBB0C7C067DDD0A82BE3EAA2A766F874D42CE` were unchanged during build and run. Explicit worker12 settlement confirmation was unavailable during prime ownership transition.

- Browser command: `& .\.tools\node\node-v24.19.0-win-x64\node.exe web/tests/cover-browser.mjs` with the unique directory in `VOD_COVER_BROWSER_WORK`, installed Chrome in `VOD_COVER_BROWSER_CHROME`; exit 1, 17,683 ms, two logged check groups passed. Peak sampled scratch 32,487,597 bytes; retained scratch 25,568,342 bytes. Both Core and Chrome exited 0, profile removed, no owned process remains. No FFmpeg, external browser request or runtime exception.
- Actual source `717c7172904f1a2bb5048687cf9540df`: catalog role `source`, 146 bytes, SHA-256 `0EED21C7A77A9A3240CFDB6D83050BE4EE0F52DC6CEC34081F13E5ECE010037C`, decoded 32×24, alpha 0–255, 384 nonopaque pixels. Initial Core content matched source exactly. Actual layer reorder/lock/duplicate/text/undo/redo/keyboard assertions passed. Downloaded template (1,261 bytes) SHA-256 `E31CC5C5695715EA685E5129F3C80BE248A17F4983F906B54FAE1C7A5F4D597B` preserved image/text/text order, source/logo identity and 55% keyboard-moved X position.
- First failure: `Timed out: template imported` (original harness line 285). Failure screenshot shows a freshly mounted blank editor. Likely test race: initial render can leave the template file input disabled, and `DOM.setFileInputFiles` does not respect that disabled state. CDP also reported `Request content was evicted from inspector cache` while attempting exact POST response capture. The template roundtrip and PNG/JPG export/save/decoded dimensions/post-export original integrity assertions did not run. No derived-role pass is claimed.
- The harness was then corrected to wait for an enabled file input and observe exact XHR response bodies without modifying request/response content, alongside independent CDP HTTP status capture. Syntax check exited 0. This corrected candidate has **not** been browser-run: the one-browser limit was honored. Failed invocation harness SHA-256 `665D7239620DA8C27C4DF4DD04D9CA0ADE304A5D080F1132BB1370B0CCCE082A`; corrected candidate SHA-256 `D441DF2F6D87D539CE0FD67EF3168716CDEF9EED0B77E5395DD3BA6003FC141F`.
- Evidence SHA-256 `844B5602AD9EC6442633255FECB7AF8CDBCF3537202223C21B95B688E2D2EFE0`; failure screenshot SHA-256 `C917F4B9295CB204FBE7706DE9CC54589DD0E59A94C25F60BC33BF5A135903EA`. Preserve these as failure/partial evidence, not a successful E2E. A16/A27 remain open.
