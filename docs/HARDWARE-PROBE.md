# Hardware encoder candidate probe and explicit media export

Status: opt-in runtime integration for `media_export`/`media.Service.Export`,
focused mock coverage, and one bounded Windows AMF export (evidence below).
This does not close A05 or A11. The existing
media capabilities endpoint describes compiled-in FFmpeg features; it does
not report a usable GPU. No general performance or visual-quality claim
follows from the implementation or mock tests; one bounded native run is
recorded below.

## Contract

The default export/proxy/composition encoder remains the existing software
`libx264` path for encoding, with the current quality, audio, frame timing and
resolution settings. Copy mode still copies. There is no startup scan or
automatic hardware selection; proxy/composition and chat-overlay job payloads
do not gain a hardware option here.

The explicit runtime export caller uses
`(*media.Service).ProbeHardwareEncoder(ctx, candidate)`. The injectable
`media.ProbeHardwareEncoder(ctx, candidate, runner)` has the same contract.
Each invocation probes at most one allowlisted candidate. No arbitrary encoder
names, device names, source paths, URLs, filters or command options are accepted.

| Candidate | Platform attempted | Fixed path |
| --- | --- | --- |
| `h264_nvenc` | Windows, Linux | NV12 input; default FFmpeg/device selection |
| `h264_qsv` | Windows, Linux | NV12 input; default FFmpeg/device selection |
| `h264_amf` | Windows | NV12 input; default FFmpeg/device selection |
| `h264_vaapi` | Linux | `/dev/dri/renderD128`; NV12 + hwupload |

Unsupported platform combinations are unprobed, not proof of absence. Linux AMF,
alternate render nodes, multi-GPU selection and explicit QSV device setup are
not tested by this foundation.

The result contains `encoder` (only a recognized candidate), `state` and a
fixed `reason` code. No raw stderr, executable paths, device enumeration or
runner error strings are returned.

| State | Reasons | Meaning |
| --- | --- | --- |
| `unknown` | `invalid_candidate`, `platform_not_probed`, `runner_unavailable`, `cancelled`, `timeout`, `encode_runner_failed`, `encode_output_limit`, `probe_failed`, `probe_output_limit`, `invalid_probe_response` | No complete trustworthy sample result; do not enable hardware. |
| `unavailable` | `encode_failed`, `encode_reported_error`, `empty_sample`, `decode_reported_error`, `sample_mismatch` | The configured probe attempt did not produce a valid sample. It does not identify a missing GPU or driver as the root cause. |
| `sample_verified` | `decoded_sample_matches` | The specific tiny sample was encoded and independently counted/inspected without reported errors. Not a general export, performance or quality guarantee. |

Before any attempt, a caller must display unknown/not checked rather than
derive availability from `ffmpeg -encoders` or `-hwaccels`. Results are
runtime observations; no cache or persistence is used for export authorization.
An explicit hardware export invokes a new sample with the configured local
tools inside that export's context. A previous or caller-supplied result is
never accepted as authorization. Even a fresh verified sample does not silently
change the selected encoder or a user's quality settings.

## Bounded execution

- A fixed in-memory synthetic testsrc2, 320x192, 60 FPS, 0.2 seconds / 12
  frames, no audio or source media. Fixed candidate encoder, NV12 input,
  1 Mbit/s, one filter/encoder thread option, no B frames; the fixed bitrate
  is for this fixture only and has no effect on production encoding.
- A fragmented MP4 is written to stdout; ffprobe receives those exact bytes
  on stdin, with pipe protocol and MOV demuxer restrictions. No temporary
  media file, network or user path is used. The FFmpeg file-size option is a
  backstop, not an exact byte ceiling. The runner's capture retains at most
  1 MiB of encoded output, 16 KiB of verification JSON and 8 KiB of diagnostic
  output per stage; truncation always fails the probe. The pipes are drained
  until completion or cancellation. These are capture limits, not a bound on
  driver allocation or all process memory.
- FFprobe decodes/counts frames with error detection. Exactly one H.264 video
  stream, 320x192, decoded yuv420p, 12 read frames, and nominal and average
  rates equivalent to 60/1 are required. An exit code alone or a container
  header frame count is insufficient. Nonempty error logs or verification
  mismatches cannot result in sample_verified.
- One 10-second context covers both stages, including slot waits. An earlier
  parent deadline or cancellation takes precedence. The Service adapter uses
  its configured resolved local executables, existing concurrency slots,
  exec.CommandContext (no shell), childproc containment, and one-second
  WaitDelay for pipe cleanup. Process termination/reaping may add cleanup time;
  this is not a hard real-time driver watchdog. An injected runner must
  synchronously honor the context, terminate/reap the child before returning,
  and write through the provided streams. A runner that ignores cancellation
  is outside this contract. There is no detached goroutine or retry loop.
- The two stages acquire the existing media slot separately, within the same
  deadline; this does not claim exclusive GPU ownership or introduce a separate
  scheduling policy. Only explicit eligible hardware exports invoke the probe;
  startup, software and stream-copy paths do not.

## Explicit export and fallback

Core's `media_export` payload accepts optional `hardware_encoder` only with
`mode: "encode"`; the Go export request uses `HardwareEncoder`. Empty selects
the established software behavior, and any other value outside the four
allowlisted candidates is rejected. Auto/copy requests with a GPU selection
are rejected rather than silently converted to encoding. A source with
unsupported pixel format or odd dimensions uses the original software path
with reason `unsupported_source_format`; HDR/wide-gamut sources remain subject
to the existing encode rejection. No arbitrary FFmpeg arguments, device
selection or externally supplied probe evidence is accepted.

Hardware replaces only generated video codec options; the source selection,
range/concat/overlay graph, audio mapping, `-fps_mode:v passthrough`,
`-enc_time_base:v filter`, threads, output format and byte guard remain in use.
VAAPI appends a fixed upload after the final video filter. Hardware is limited
to 8-bit 4:2:0 input (yuv420p/nv12) with positive even dimensions.

| Encoder | Fixed quality controls |
| --- | --- |
| `libx264` | `-preset fast -crf 18` |
| `h264_nvenc` | `-preset p5 -tune hq -rc constqp -qp 18 -pix_fmt nv12` |
| `h264_qsv` | `-preset medium -global_quality 18 -pix_fmt nv12` |
| `h264_amf` | `-quality quality -rc cqp -qp_i 18 -qp_p 18 -qp_b 18 -pix_fmt nv12` |
| `h264_vaapi` | `-rc_mode CQP -qp 18`, fixed render node, `format=nv12,hwupload` |

These settings are not numerically equivalent to software CRF 18 or proof of
visual quality; no resolution/FPS/bitrate downgrade is requested. A sample
may succeed while the full encoder options, driver or source fail.

Only `sample_verified` with `decoded_sample_matches` for the requested
candidate can start hardware encoding. Clean unavailable results and an
unsupported platform use CPU with `probe_<reason>`; unknown runner, probe
timeout, output-capture limit and unverifiable results stop without retry.
An ordinary positive child exit (not joined containment failure, signal,
truncated diagnostics, cancellation or deadline) can trigger one CPU retry.
The private partial must be absent or a regular file below the byte ceiling,
removed successfully and confirmed absent before the retry. No retry after
an output limit, cancellation, uncertain cleanup or post-encode quality
failure. Both attempts use one outer deadline and the original byte budget;
the fallback receives the unmodified software arguments. Publication remains
no-overwrite and follows output metadata checks, the shared quality gate and
a bounded, cancellable SHA-256 pass. Core registration verifies that digest
against the live lease. Core also re-hashes each unique source file after
rendering (one additional full-file read per unique source, using a bounded
64 KiB buffer) and rechecks its catalog role, SHA-256 and size before registration.
Any mismatch, I/O uncertainty or cancellation leaves the already-published
output in `needs_review`.

The result's `quality` report records `requestedEncoder`, `usedEncoder`,
`encoderParameters`, `hardwareProbe` when attempted, and `fallbackReason`
when software was selected as a fallback. `usedEncoder` and parameters are
set only after successful encoding, with a distinct warning for hardware.
`quality.quality` contains the shared metadata quality checks (unknown is
not a claim of a passing measurement); `outputSha256` identifies the actual
published bytes. These fields do not establish full-frame decode, visual
equivalence, throughput or memory/VRAM limits.

## Remaining acceptance work

The focused mock export suite uses synthetic bytes and probe results and is
not native encoder evidence. The bounded native run below covers one Windows
AMF export on the installed local build. Broader acceptance still needs a
separately measured CPU baseline, representative codec/source combinations,
permissions and driver failure checks, timeout/reaping, alternate devices,
and sustained resource use (including VRAM). No hardware decode path is
implemented.

For any later explicit hardware export policy, keep software as the default,
respect user settings, and perform fallback only as a clean, reported
software retry under the same quality requirements, never as an implicit
resolution/FPS/bitrate downgrade. Do not publish incomplete output or reuse
partial hardware output as a successful software render. A05 still requires
whole-process CPU/RAM/I/O and long-running measurements. A11 still requires
real output quality, exact frame/PTS/CFR/VFR, HDR/color and audio timing
comparison on representative long sources. This sample does not establish
visual equivalence, speedup, VRAM limits, or even a working hardware decode.

## Bounded native AMF export evidence (2026-12-11)

One opt-in Windows `Service.Export` run used the installed Gyan FFmpeg 9.1 full
build and an in-memory generated 320x192, 60 FPS, 1.5-second `testsrc2` plus
48 kHz stereo sine fixture. The source used 8-bit `yuv420p` and stayed below
8 MiB. Export had a 24 MiB output ceiling and a monitored 64 MiB total scratch
ceiling. No production job, provider or upload was involved.

The export performed its own fresh AMF sample probe, which returned
`sample_verified / decoded_sample_matches`. `Service.Export` then used
`h264_amf` successfully with `-quality quality -rc cqp -qp_i 18 -qp_p 18
-qp_b 18 -pix_fmt nv12`; CPU fallback was not used. The export process took
2.780 seconds. The output SHA-256 was
`7fa5f0d14a619c0740f96cc481d27ddd0d277baa89e167db2c165830040322fa`.

Independent FFprobe checks found H.264 320x192 `yuv420p`, 90 decoded frames,
60/1 nominal and average rates, 1.500000 seconds, and AAC 48 kHz stereo.
All 90 best-effort frame PTS values were strictly increasing at 1/60-second
cadence. Source and output relative audio/video start and end offsets were
both 0.000000 seconds. A separate FFmpeg decode of both output streams passed.
The source SHA-256 comparison before and after export passed. The temporary
`.vod-media-*` directory was removed; scratch measured 520,032 bytes after
export, below the 64 MiB ceiling. The complete focused native test passed in
5.03 seconds.

The shared quality gate was nonblocking with status `unknown`, because the
synthetic source did not carry complete color/HDR metadata. It did confirm
duration, frame count/rate metadata, stream inventory, audio sample rate and
channel layout, and relative A/V offsets. The independent PTS and full decode
checks supplement those metadata checks. This run establishes that this
specific AMF setup can export this tiny SDR-style 8-bit 4:2:0 fixture; it does
not establish visual equivalence to CPU CRF 18, long-form reliability, speedup,
VRAM limits or broader driver/device compatibility.
