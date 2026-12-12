# Opt-in transfer payload accounting

Scope: V1-6.4 / 11.3 / 14.2 / 14.3; transport boundary increment only. This is
local/mock evidence for parts of A01/A05/A18/A24/A31. It does not close any
acceptance gate or enable the dormant resource-budget ledger.

## Runtime contract

- Set `download.Request.Accounting` or `youtube.UploadRequest.Accounting`
  to a job/lease-scoped `*transferbudget.Hooks`. Nil preserves legacy
  behavior. Configured hooks require both Reserve and Settle; an incomplete
  pair fails before provider work. Hooks do not alter immutable checkpoint
  identity or grant provider/channel/asset authority.
- Reserve receives a fresh random 32-character lowercase hex operation ID,
  resource.Download or resource.Upload, and positive requested bytes (at most
  resource.MaxTransferChunkBytes). The runtime must bind trusted job, lease,
  attempt, channel, policy, automatic/metered/live facts, and local rate limits.
  Invoke `Store.ReserveResourceBudget` with this exact operation ID and trusted
  evidence, return its Allowed, OperationID, GrantBytes, BytesPerSecond and
  NotAfter. The reservation transaction must be durably committed before I/O;
  retain the operation ID for inspection after an ambiguous result. Do not
  derive it from a byte offset or reuse it for retries.
- Settle receives that exact ID and measured application body bytes. Map to
  `Store.SettleResourceBudget` under the same job/lease. Zero requires positive
  evidence of no application payload. Missing settlement, lost commit response,
  invalid grant, mismatched ID, replay, or time-boundary ambiguity must never
  be treated as proof of zero. Inspect `GetResourceBudgetChunk` read-only;
  an existing row is not a fresh I/O authorization. If its authoritative
  settlement is absent, keep its full reservation charged.
- Runtime translates ErrDenied to a visible budget wait; ErrExpired requires
  fresh policy/lease evaluation, and ErrUncertain requires inspecting durable
  accounting/remote state before allowing more payload. These are not ordinary
  transport retry classifications. Settlement runs with a bounded detached
  context (5 seconds) after cancellation; no new provider work is authorized.
  Hooks must honor context and share a serialized durable authority. A global
  cross-job rate limiter, coverage activation, ledger retention/compaction,
  settings/lease integration and UI wait states are still required.

## Measurement and recovery

Direct and HLS download account every application response-body read through
the configured transport, before passing bytes to media parsing/writing.
Reservations are bounded to 64 KiB or the remaining known Content-Length and
may be smaller; settlement includes returned bytes even when a read is partial
or the data is rejected/discarded. This includes HLS manifests, bytes consumed
during redirect handling and hash-based segment revalidation. A strong
validator-only revalidation that does not consume a body adds no body bytes.
Local checkpoint verification, disk writes, already committed prefixes and
terminal receipt replay do not add payload. The response request is canceled
on grant expiration or failure; budget failure is sticky for that invocation,
including redirect handling. Existing valid direct prefixes and complete HLS
segments remain eligible for same-job recovery. An incomplete segment is not
published. Content-Length framing establishes EOF at the declared boundary;
an unknown-length stream must reserve another bounded read to observe EOF
and therefore may conservatively stop at exactly exhausted quota.

YouTube reserves before each media PUT, caps it to 8 MiB, honors the smaller
grant, preserves 256 KiB nonfinal alignment and the final short chunk, and
settles bytes actually returned from its request body reader to HTTP. A grant
smaller than a legal nonfinal chunk settles zero and denies that PUT. The
request body is frozen before settlement, including transports that close it
asynchronously. The provider's acknowledged offset is an independent fact:
a lost ACK is not evidence of no attempted payload, and retransmission gets a
new reservation. Session creation/checkpoint persistence and status probes
retain their prior behavior. A settlement failure stops new provider requests
in that invocation; a valid already received offset/video ID is preserved.
On subsequent authorized recovery, probe the exact existing session or use the
terminal checkpoint. Do not create a replacement upload to fix accounting.

Grant deadlines cap application I/O through request contexts and clock checks;
if nonzero bytes might cross the deadline or clock moves backward, settlement
is withheld. This may conservatively retain uncertainty when a response arrives
after the deadline. Download pacing uses the tighter request/grant rate before
reading; upload pacing uses the tighter rate on the body reader. These are
per-transfer bounds, not an aggregate limiter.

This is **application payload**, not actual NIC/TCP/TLS traffic or carrier
billing. It excludes headers, automatic network buffering, unconsumed bodies,
provider metadata/control requests, authentication and status probes. GET
headers and upload session setup/probes may precede a media/body reservation;
network-level blocking/admission for that control traffic needs its own
runtime policy. It is intentionally not a wire-byte meter. A per-read download
reservation may generate many ledger rows (especially short reads); the
current finite ledger capacity and representative long-VOD throughput must be
resolved/measured before production activation. No schema/migration/ledger
activation or remote transfer accounting is performed here.

## Evidence

Use the pinned Windows Go tool with GOPROXY=off, GOSUMDB=off, CGO_ENABLED=0,
GOMAXPROCS=2, GOTOOLCHAIN=local and `-p 1`:

```powershell
& .\.tools\go\bin\go.exe test -p 1 ./internal/transferbudget ./internal/download ./internal/youtube -run '^TestAccounting' -count=1 -v
```

The tests use deterministic fake clocks, local transport fixtures, bounded
synthetic media and a localhost mock server. They verify partial/retry/ACK
semantics, denial, uncertain reserve/settle, cancellation, grant validation,
exact checkpoint identity, terminal replay, and HLS recovery. They do not
perform a genuine YouTube upload, external fetch, installed-app test, long
representative VOD or two-host transfer.

Recorded on the moving shared candidate (develop/v1 base
057479eff7e7ea28b4b296a8aaceec6dc5a7a5e5), Go 1.27.5 windows/amd64:
the accounting command exited 0, with 10 top-level tests and 23 subtests
passing, zero skips. A separate selected regression run exited 0 with 14
top-level tests and 16 subtests passing, zero skips. The selected legacy
tests covered direct checkpoint restart, validator/range/source fences,
disk denial and ready receipt, HLS revalidation and duplicate redirect,
YouTube same-session restart/expired session/completion-save failure,
privacy mismatch, mutation guard, premature identity and channel binding.
gofmt and the tracked-file diff whitespace check passed. This is a scoped
moving-source result; the final candidate requires independent frozen QA.
