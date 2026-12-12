# Local diagnostics and support report / Yerel tanılama ve destek raporu

**Scope:** V1-23.1/23.2/23.3 module contract and unregistered local HTTP/UI
integration seams (A05/A29/A30 evidence). The package provides a local,
consent-gated builder and publisher. The standalone handler and panel below
are not mounted or exposed by the running application. No automatic
diagnostic collector, support service or independent security audit exists.
Existing diagnostic JSON exports remain unchanged.

## User privacy and explicit consent

The integration must display the selected sections and ask the local operator
for affirmative consent for **each** report. A prior preference, opening a
health panel, a remote request, or a diagnostic error is not consent. No
automatic background export, upload, telemetry, provider request, tool probe,
attachment collection, or support submission is performed by this module.
For native disk publication, the operator chooses an existing dedicated
private local export directory and retains control of the generated file.
For the proposed local browser integration, the browser chooses the save
location and no Core-side export directory is opened. Review the ZIP locally
before deliberately sharing it with a trusted recipient through a separate
action. There is no upload destination in the request.

The report contains only the following fixed schema:

| Entry | Included when | Contents |
| --- | --- | --- |
| `manifest.json` | Always | Schema version, selected entry basenames, byte counts, SHA-256 digests of the sanitized entries. |
| `health.json` | Explicit health selection | OS family, architecture, numeric application version/dev flag, observation freshness, and closed health/tool/capability statuses. |
| `diagnostics.json` | Explicit operation mask and event count | Selected recent structured diagnostic events: sequence, UTC time, operation, error/event code; optional generated correlation nonce. |

Health statuses are `unknown`, `ready`, `degraded`, `unavailable`, and
`not_configured`. Freshness is `unknown`, `current`, or `stale`. The caller
must supply only previously observed local status; a missing observation is
`unknown`, never an inferred success. The status fields cover Core, database,
disk, CPU, memory, queue, network, Kick API, webhook, chat coverage, YouTube
OAuth, provider quota, remote agents, backup, FFmpeg/FFprobe, multitrack,
hardware encoding, remote transfer, and backup/restore capability. They are
coarse statuses, not exact resource metrics, account information, or full
tool version strings. This module does not actively collect or verify them.

No token, secret, OAuth material, chat text, account/channel label, private
URL, raw provider response, FFmpeg stderr, environment variable, hostname,
user name, home path, media file, full path, database or settings dump, or
arbitrary log message is admitted. This is **allowlisting before recording
and serialization**, not a best-effort pattern replacement on a raw dump.
The existing `Log.Record` API accepts only closed operation/code enums and
opaque process-generated correlations. A support report cannot ingest a
caller-supplied detached `Snapshot`, arbitrary JSON health payload, raw
filesystem contents or external archive. Correlations are excluded unless
separately selected; a correlation is not a job, user, account, or provider
identifier. Selected event sequences/times still convey operational timing;
review the report before sharing it.

## Go integration contract

Use `diagnostics.DecodeSupportRequest` for a bounded client selection. It
accepts only the exact JSON fields below, with a maximum input size of 1,024
bytes. Unknown fields, duplicate keys (including escaped aliases), case
aliases, nulls, malformed types, trailing objects, invalid masks or event
limits fail closed. Never reuse an old consent on a decoder error. The
integration is responsible for authentication, authorization, CSRF protection
where applicable, and binding the consent to the current local operator.

```json
{
  "consent": true,
  "include_health": true,
  "operations": 1,
  "max_events": 32,
  "include_correlation": false
}
```

`operations: 1` selects the Core operation. Use `diagnostics.Mask(op)` and
`diagnostics.AllOperations` in trusted Go code rather than hardcoding other
mask values. Set no diagnostic fields for a health-only report; set
`include_health` false or omit it for a diagnostics-only report. At least one
section is required. A positive mask and count (1..`MaxEvents`, currently
1,024) are required together. `include_correlation` defaults to false.

Construct `SupportHealth` from trusted local observations using its typed
statuses and numeric `SupportVersion`; client JSON cannot populate it.
`BuildSupportReport(ctx, log, request, health)` returns bounded sanitized ZIP
bytes without writing files or performing network operations. The Log may
prune expired in-memory events as part of the existing retention policy.
Prefer `OpenExporter(privateDir)` followed by
`exporter.ExportSupportReport(ctx, log, request, health)` for file publication;
close the exporter when done. Do not accept client paths or open directories
selected by an unauthenticated request. The existing `Exporter` owns the
local path and quota; the new method does not accept a filename or arbitrary
ZIP bytes. The local integration must use a dedicated directory and serialize
ownership across processes.

`SupportExportResult` reports `Name` (generated basename only), `Bytes`,
`SHA256`, and `Published`. Errors are closed diagnostic/storage errors or
context cancellation/deadline, never raw OS/provider errors. In particular,
do not log raw request bodies or underlying path-bearing errors. If an error
occurs with `Published == true`, a visible output already exists; report its
identity and the cleanup/durability warning, not an automatic retry or
deletion. If consent is absent, validation fails, or cancellation is observed
before publication, there is no newly published file. Cancellation cannot undo
an already completed atomic publication; individual filesystem syscalls are
not guaranteed cancellable.

## Bounded local publication and verification

- At most three fixed ZIP entries, maximum 256 KiB total archive **including
  ZIP metadata**, and the same bound on total uncompressed entry bytes.
  `zip.Store` only (no compression or extraction), fixed names, order, mode
  and timestamp. No imported archive, external entry path, duplicate,
  symlink entry, nested archive or recursive walk. There is no decompression
  attack surface in this publisher; this is not a general ZIP reader or
  validator for arbitrary support bundles received from elsewhere.
- Existing exporter directory cap: 32 entries, 8 MiB; reserve two names and
  two copies of report bytes for staging/publication overlap. Unknown regular
  files count against the quota and are never read, removed or packaged.
  Uncertain or nonregular entries fail closed. There is no automatic pruning.
- `OpenExporter` requires an existing absolute, clean, local directory,
  rejects symlink/reparse ancestors and `.legacy-local`, and checks opened
  directory identity. The report uses generated basenames under `os.Root`,
  exclusive staging, bounded writes, file sync, identity/link-count checks,
  and an atomic no-replace hardlink. Only the invocation's own verified
  staging identity is cleaned up. Existing final/partial files are preserved.
- The shared exporter contract requires a private, exclusively controlled
  local directory, not a hostile shared-directory race-proof sandbox. Linux
  checks owner/mode and an allowed local filesystem; Windows checks local
  volume and reparse/handle identity, but does not independently establish a
  private inherited DACL or promise directory-entry power-loss durability.
  Select an operator-private ACL-protected directory on Windows. Unsupported
  platforms or filesystems fail closed. Do not publish from a synchronized,
  externally writable or shared directory. Native filesystem semantics and
  a separate independent security review remain acceptance work.

For identical selected retained events and health values on the same platform
and schema, the ZIP bytes and SHA-256 are deterministic. A later snapshot may
change as events arrive or expire. Names are random and excluded from the
archive bytes. Manifest hashes detect accidental corruption of selected
entries, not authenticity or authorization; the bundle is not signed.

## Unregistered local HTTP and UI seam — HOLD

`internal/core/support_report.go` provides `NewSupportReportHandler` with
construction-time `SupportReportConfig{Origin, Authorize, Log, Observations}`.
The proposed exact route is `POST /api/v1/diagnostics/support-report` with
the request fields above. No route registration, server startup, public
shell, API client, capability advertisement or App navigation is added here.
Loopback, a same-origin browser, an online Core, or a verified never-enrolled
legacy PC session alone does **not** grant local operator authorization.

- Before registration, independently verify native enrollment/startup and
  mount the handler only behind the authenticated `AdminGate.WrapManagement`
  management router, with reviewed server header/body/write limits. Inject
  `AuthorizeSupportReportOperator` (not `RecheckAdminLease` alone), which
  requires the gate's private authenticated lease proof and rechecks it.
  The outer gate must authenticate the local operator and verify CSRF for
  the POST. No untrusted caller supplies a lease or the authorizer. No
  legacy, proxy, public-static, OAuth/webhook or remote-agent bypass is allowed.
  Missing configuration, authorization or deadline support fails closed.
- The handler also checks the exact path, direct loopback origin/host/peer,
  POST, unencoded JSON content type and the original bounded exact decoder.
  No query, body health, paths, credentials, destinations, filenames or
  custom data are accepted. One report is in flight per handler instance;
  a concurrent request returns 429. Configure one handler per management
  server. The report has a 10-second request budget and explicit I/O deadlines;
  cancel/lease expiry before response denies it. A partial response after
  revocation is incomplete and cannot be retracted; do not retry automatically.
- Supply a server-owned `*diagnostics.Log` already recording closed events.
  No such recorder is currently wired into the live Core by this slice.
  A diagnostics selection without that log returns 503, not a false empty
  success. `*SupportReportObservations` is a concurrency-safe value snapshot;
  trusted producers call `Observe(typedHealth, observedAt)` only after actual
  prior local measurements. Nil/unobserved/zero-time/future-time snapshots
  are entirely unknown. A previously current snapshot older than five
  minutes is marked stale; the producer's unknown/stale freshness remains
  unchanged. Individual unavailable or unobserved fields must remain honest.
  Existing detailed `/health` responses include installation identifiers and
  capability text, and must never be serialized or parsed into report health.
  The future observation producer is not wired here. No request triggers a
  health probe, DB read, FFmpeg invocation or provider connection.
- Successful response is the existing `BuildSupportReport` ZIP (maximum
  256 KiB), `Content-Type: application/zip`, fixed `Content-Disposition:
  attachment; filename="support-report.zip"`, exact `Content-Length`,
  `Cache-Control: no-store` and `nosniff`. Errors are closed JSON messages
  (400 selection/consent, 403 boundary/operator, 405 method, 429 busy,
  503 unavailable); no input or underlying error is echoed. No native disk
  exporter is used for this response. No Core-side file or download path is
  created and no network upload occurs.
- `web/src/SupportReportPanel.svelte` is a standalone TR/EN component, initially
  disabled. It needs `lang`, verified `online`, `demo`, `available`, a stable
  nonsecret `operatorScope` unique to the current authenticated Core/session,
  and `transport: SupportReportTransport`. The future authenticated client
  must issue only the fixed same-origin POST with session authentication and
  CSRF, `redirect: 'error'`, no caching or automatic retry, and honor the
  supplied AbortSignal. Do not expose session credentials in the scope string
  or pass an unauthenticated generic fetch. No default transport is supplied.
  App/API/OpenAPI integration, capability gating and session lifecycle
  remain separate coordinated work. The panel has no provider or export-path
  input, defaults to no selected sections/correlation/consent, and clears
  consent on selection change, generation, cancel, scope/transport change.
  It discards late responses and times out locally after 15 seconds. The
  helper accepts only bounded full-length ZIP responses, rejects unexpected
  response metadata, and never displays raw error bodies. It requests a local
  browser download using a short-lived object URL, then revokes it. This does
  not prove a browser saved a file or validate arbitrary ZIP archives.

This code is a **HOLD** integration contract, not authorization to activate
support reports. The native Windows verifier remains unsupported and the
live management gate has not been activated by this work. Do not enable the
route or panel until the independent native/local operator security review,
trusted log/health producer and authenticated transport are available.

Focused offline seam tests (synthetic in-memory log, typed health, synthetic
authenticated gate and fake HTTP response writers/streams only):

```powershell
& .\.tools\go\bin\go.exe test -p 1 ./internal/core -run '^TestSupportReportHandler' -count=1 -v
& .\.tools\node\node-v24.19.0-win-x64\node.exe --test web/tests/support-report.test.ts
& .\.tools\node\node-v24.19.0-win-x64\node.exe web/node_modules/svelte-check/bin/svelte-check --workspace web --tsconfig ./tsconfig.json
```

These checks do not start a browser, server listener, provider connection,
native verifier or real report export; no user data is involved. They do
not establish browser download UX, clean-user A29, or live authorization
acceptance.

## Verification (offline)

```powershell
$env:GOPROXY='off'; $env:GOSUMDB='off'; $env:CGO_ENABLED='0'
$env:GOTOOLCHAIN='local'; $env:GOMAXPROCS='2'
& .\.tools\go\bin\go.exe test -p 1 ./internal/diagnostics -run '^TestSupportReport' -count=1 -v
& .\.tools\go\bin\go.exe vet ./internal/diagnostics
```

The tests use synthetic diagnostic events and temporary directories only;
no provider, media tool, real account, service, user-data export or upload is
needed. Native symlink tests explicitly skip when creating symlinks is not
permitted; that is not proof of native symlink acceptance. These module tests
do not replace the full UI/API integration, independent security audit,
cross-platform native filesystem verification, or clean-user A29 acceptance.

## Türkçe kullanıcı özeti

Destek raporu varsayılan olarak kapalıdır. Her rapor için yerel kullanıcının
açık onayı ve bölüm seçimi gerekir. Sistem sağlığı, araçların hazır olma
durumu ve seçilen kısa tanılama geçmişi dışında içerik toplanmaz. Bilinmeyen
durumlar `unknown` olarak gösterilir; sağlayıcıya bağlantı veya FFmpeg
çalıştırma yapılmaz. Korelasyon kimliği ancak ayrıca seçilirse eklenir.

Yerel disk yayımlama modülü raporu önceden seçilmiş, mevcut ve kişiye özel
yerel klasöre yazar. ZIP en fazla 256 KiB, üç sabit dosya; klasör sınırı
32 dosya/8 MiB'dir. Henüz bağlanmamış tarayıcı seçeneği Core'da dosya
oluşturmaz; tarayıcı kayıt konumunu seçer. Önceki
raporların veya başka dosyaların üzerine yazılmaz; otomatik silme, yükleme
veya telemetri yoktur. Token, parola, secret, sohbet mesajı, özel bağlantı,
kullanıcı/hesap adı, kişisel dosya yolu, ham sağlayıcı cevabı ve medya dosyası
rapora alınmaz. Raporu paylaşmadan önce yerelde inceleyin. `Published` doğru
iken hata gelirse dosya zaten yayımlanmış olabilir; otomatik yeniden denemek
yerine belirtilen dosyayı kontrol edin. Bağımsız güvenlik kabulü ve çalışan
uygulamanın API/arayüz bağlantısı henüz tamamlanmamıştır. Yeni taslak panel
varsayılan olarak kapalıdır; doğrulanmış yerel oturum, her istek için açık
onay ve güvenli API bağlantısı olmadan ZIP oluşturulamaz. Eski PC oturumu,
çevrimdışı veya demo görünümü yetki sayılmaz. Sağlık ve tanılama kaynakları
bağlanmadan gerçek rapor hazır olduğu iddia edilmez.
