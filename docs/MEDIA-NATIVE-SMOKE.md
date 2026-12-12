# Native media smoke — 11 December 2026

Scope: V1-7.2/7.3/7.4/9.5/14.4/14.5; bounded local evidence for A05/A11/A15. New explicitly opted-in Windows tests only, using the existing production probe and semantic v2 staging interfaces. No provider, production footage, account, installation, driver change, automatic encoder selection, deployment or production job. No gate is closed by these results.

## Exact tools and invocation

Windows/amd64, pinned Go 1.27.5, moving `develop/v1` tree at HEAD `057479eff7e7ea28b4b296a8aaceec6dc5a7a5e5`. The prior W12 tool-path evidence is `.cache/v1-recovery-20261211-w12-distinct-b89b6039/invocation.txt` lines 10–11; the W12 `go-root.jsonl` contains the earlier FFmpeg version. Current tool paths match the prior paths. The native tests independently streamed and hashed the explicit local executables before use; version output was obtained in the media test. No PATH fallback is accepted by these tests.

Both binaries report `9.1-full_build-www.gyan.dev`:

| Binary | Bytes | SHA-256 |
|---|---:|---|
| ffmpeg.exe | 231,078,400 | `3ab4a9c404504ebff6662d6a48661db952f88ee7fb7d5949a711cad7a763b2cf` |
| ffprobe.exe | 230,862,848 | `ff181a5b52664aae7a9f673c3a718440706b33511e8a3e38064ff4f21f1a7bed` |

Run from `/vod-automation` using the existing Windows PowerShell 5.1. The resolved paths below are the W12 paths under the local user profile. Do not run with unverified replacement binaries or enable this opt-in for the general test suite.

```powershell
$env:GOPROXY='off'
$env:GOSUMDB='off'
$env:CGO_ENABLED='0'
$env:GOMAXPROCS='2'
$env:GOTOOLCHAIN='local'
$env:VOD_NATIVE_MEDIA_SMOKE='1'
$toolDir = Join-Path $env:LOCALAPPDATA 'Microsoft\WinGet\Packages\Gyan.FFmpeg_Microsoft.Winget.Source_8wekyb3d8bbwe\ffmpeg-9.1-full_build\bin'
$env:VOD_NATIVE_FFMPEG = Join-Path $toolDir 'ffmpeg.exe'
$env:VOD_NATIVE_FFPROBE = Join-Path $toolDir 'ffprobe.exe'
& .tools/go/bin/go.exe test -p 1 ./internal/media -run '^TestNativeHardwareEncoderSmoke$' -count=1 -timeout 120s -v
& .tools/go/bin/go.exe test -p 1 ./internal/core -run '^TestDenseNativeSemanticOverlay1080p60$' -count=1 -timeout 120s -v
```

These were executed sequentially, one child workload at a time, with the absolute tool paths in the environment. Both package commands exit 0: media 1 top-level + 4 subtests PASS, 0 skips, test 5.46 s/package 6.966 s; core 1 top-level PASS, 0 skips, test 29.92 s/package 30.245 s. No repeated attempts. `gofmt -l` for the new files returned no output. Normal test runs without the explicit opt-in skip these tests; the files are Windows build-tagged.

## 12-frame software baseline and hardware attempts

The CPU baseline uses the same fixed input, rate, frame count, bitrate, threading options and fragmented MP4 transport as the hardware probe, with `libx264` as an explicit baseline outside the hardware allowlist. Exact encode arguments (candidate encoder substituted only for the three fixed hardware candidates):

```text
-hide_banner -nostdin -loglevel error -xerror -filter_threads 1 -protocol_whitelist pipe -f lavfi -i testsrc2=size=320x192:rate=60:duration=0.2 -map 0:v:0 -an -sn -dn -frames:v 12 -pix_fmt nv12 -c:v libx264 -threads:v 1 -bf 0 -g 12 -b:v 1M -fs 1048576 -movflags +frag_keyframe+empty_moov+default_base_moof -f mp4 pipe:1
```

Exact verification arguments, feeding the encoded bytes on stdin:

```text
-v error -protocol_whitelist pipe -format_whitelist mov -f mov -err_detect explode -threads 1 -count_frames -show_error -show_entries stream=codec_name,codec_type,width,height,pix_fmt,r_frame_rate,avg_frame_rate,nb_read_frames -of json -i pipe:0
```

CPU encode: 170.2071 ms, 16,825-byte MP4, SHA-256 `1144d8ccd3637e021677720c5543b207ff270dee51f613c646d0648d0cbabbb9`. Independent probe: 94.9917 ms; exactly one H.264 video stream, 320x192, decoded yuv420p, 12 read frames, nominal and average rate both `60/1`. Both process calls succeeded without error diagnostics. The quality check independently regenerated the deterministic source and compared the actual MP4 using FFmpeg PSNR without materializing decoded video or writing media files:

```text
-hide_banner -nostdin -loglevel info -nostats -xerror -filter_complex_threads 1 -protocol_whitelist pipe -format_whitelist mov -f mov -threads 1 -i pipe:0 -f lavfi -i testsrc2=size=320x192:rate=60:duration=0.2 -filter_complex [0:v]settb=1/60,setpts=PTS-STARTPTS[enc];[1:v]settb=1/60,setpts=PTS-STARTPTS[ref];[enc][ref]psnr=shortest=1[out] -map [out] -frames:v 12 -an -threads:v 1 -f null -
```

PSNR succeeded in 115.7202 ms: **40.186132 dB average** (passes the test-only 25 dB guard). This is a lossy encode of one synthetic sample, not a general quality threshold for production.

The three candidate calls used the actual `Service.ProbeHardwareEncoder` and its fixed 10-second joint encode/probe deadline, in-memory 1 MiB encoded cap, bounded diagnostics and existing child containment. Their exact encode arguments are the above encode argument list with `h264_nvenc`, `h264_qsv`, or `h264_amf` replacing `libx264`; the independent probe arguments are identical above if the encode succeeds. No retry, device selection, listing-based inference, or software fallback was performed.

| Candidate | Observed state / reason | Wall | Observed peak direct FFmpeg working set | Sampled CPU lower bound |
|---|---|---:|---:|---:|
| CPU libx264 (encode, probe, PSNR) | Verified baseline | 381.9986 ms | 31,281,152 B | 0.265625 s |
| NVENC | unavailable / encode_failed | 127.7534 ms | 23,588,864 B | 0.125000 s |
| QSV | unavailable / encode_failed | 307.0393 ms | 24,965,120 B | 0.234375 s |
| AMF | sample_verified / decoded_sample_matches | 584.7354 ms | 41,328,640 B | 0.359375 s |

NVENC/QSV had observed ordinary nonzero child exits; the Service intentionally returns a fixed reason, not raw stderr or a numeric child exit code. Neither result identifies the GPU/driver root cause. AMF's sample was independently decoded and met the same exact 12-frame H.264, resolution, format and nominal/average rate requirements. The Service returns no encoded bytes/byte count, numeric exit, device identifier or quality metrics; no additional candidate invocation was made to acquire them. AMF PSNR, sustained speed, GPU utilization/VRAM and device/driver-specific support are unmeasured. A passing test of the unavailable state is not successful hardware encoding. No hardware was automatically enabled.

Windows observation uses the existing test-only process sampler, scoped to direct `ffmpeg.exe` children of the test process. CPU baseline: 14 samples, 2 sampled children, 1 memory and 1 time query error, 0 snapshot errors. NVENC 8, QSV 13, AMF 21 samples; each 1 sampled child with no query/snapshot errors. Peaks are observed direct-child kernel working-set peaks, not total simultaneous process-tree or Go Core RAM, and sampled CPU is a lower bound. FFprobe memory was not sampled in this media test. No production performance claim follows from this tiny sample.

## Real dense semantic v2 overlay, 1920x1080/60fps

One isolated synthetic SQLite chat/archive + Media Library fixture. 128 imported synthetic rows, each with one mapped badge and one mapped emote; 256 placements exactly, two local semi-transparent synthetic PNG images normalized to 24x24, 16 visible rows, fade/eviction, 2 s timeline. The v2 plan is prepared from the consistent archive snapshot under a 1 MiB quota; coverage remains incomplete. One live MOV is staged using the existing `stageSemanticOverlay` path, with the original 32 MiB output limit, 90 s parent deadline, no adaptive splitting or manifest identity changes. The production path performs PNG packet copy rather than lossy video encoding. Exact FFmpeg staging arguments (only the synthetic temporary output path varies):

```text
-hide_banner -loglevel error -nostdin -protocol_whitelist pipe -f image2pipe -framerate 60 -c:v png -i pipe:0 -fflags +bitexact -map 0:v:0 -map_metadata -1 -an -c:v copy -video_track_timescale 90000 -movie_timescale 1000 -frames:v 120 -fs 33554433 -y <synthetic-stage.mov>
```

The stage's existing header verifier uses `-v error -select_streams v:0 -show_entries stream=codec_name,width,height,r_frame_rate,nb_frames,pix_fmt -of json <synthetic-stage.mov>`. The new independent decoded-frame/PTS verifier uses one thread:

```text
-v error -protocol_whitelist file -format_whitelist mov -f mov -err_detect explode -threads 1 -count_frames -show_frames -show_entries stream=codec_name,codec_type,width,height,pix_fmt,r_frame_rate,avg_frame_rate,time_base,nb_read_frames:frame=best_effort_timestamp -of json -i <synthetic-stage.mov>
```

The independent RGBA decoder uses one decoder/output thread, no frame insertion or duplication, and streams to a bounded per-frame SHA-256 comparison sink:

```text
-hide_banner -nostdin -v error -xerror -protocol_whitelist file -format_whitelist mov -f mov -err_detect explode -threads 1 -i <synthetic-stage.mov> -map 0:v:0 -an -sn -dn -fps_mode passthrough -pix_fmt rgba -c:v rawvideo -threads:v 1 -f rawvideo pipe:1
```

All native processes succeeded. The reference frame hashes were calculated from the exact frozen placement JSON, verified normalized images, the previous full-scan alpha calculation and original draw order, independent of the calendar, PNG encoder and native decoder. Only one 8,294,400-byte reference canvas and 120 per-frame hashes are required; the actual decoded byte stream was incrementally hashed, never saved or retained as a bulk raw buffer.

| Measurement | Result |
|---|---|
| Frozen plan scratch (including normalized assets) | 94,880 B; 102.6073 ms; no MOVs |
| Frozen snapshot SHA-256 (run-specific asset IDs) | `ff53453ca6d4f0321a333ee39998e0910b73e816d06a5d77eb3d0f07005537eb` |
| Native stage | 6,966,881 B; 23.3164027 s |
| MOV SHA-256 | `9fe8dc3078fd90ed46c4ff09ed9659ac1e0df5c3bdbc8dfcad66b21bd6cb8b66` |
| Independent decoded count + PTS | 120 RGBA PNG frames; 1920x1080; nominal/average 60/1; 1/90000 timebase; frame i PTS = i × 1500; 576.1422 ms |
| Pixel comparison | 120/120 exact full-frame hashes; 106 visible reference frames, 14 fully transparent frames |
| Streamed RGBA bytes and wall | 995,328,000 B; 3.3314368 s |
| Concatenated decoded RGBA SHA-256 | `87650ab8e4107cb677b1f801a8d58e73a8cfa7bf939d3cd2b0b00ab222f35d70` |
| Sampled total logical synthetic fixture peak | 9,545,916 B, 999 samples; below 128 MiB scratch cap |
| Observed direct FFmpeg peak working set | 113,618,944 B |
| Observed direct FFprobe peak working set | 36,655,104 B |

Two process queries failed; no snapshot errors. Memory values are maximum observed kernel peak working sets for direct children by executable name, not simultaneous process-tree peaks or total Core/VRAM/CPU usage. Scratch size is sampled logical file size (not physical allocation). The test retains the original plan/output caps, has an outer 90 s context and sampled 128 MiB guard, and creates no rawvideo file. The second live-stage request was rejected before another encoder could start. The active receipt-less stage and archive identity were reverified; cleanup removed reproducible plan files and retained exactly the original MOV/hash until synthetic fixture cleanup. No fake durable receipt or checkpoint version change was introduced.

The stage took over 23 s for 2 s of 1080p60 graphics; this is real bounded correctness evidence, not realtime or long-VOD throughput. No full final composition, libass text alignment, audio, HDR/SDR/color or VFR test was added by this run. The earlier alpha-only benchmark remains distinct evidence. A05/A11/A15 remain open for representative 2/4/8/12-hour 1080p60, whole-system resource measurements, audio/color/VFR/codec compatibility, actual archive coverage/drift, and sustained hardware quality/driver/device evidence.

## Source fingerprints

Only the new test files and this evidence document were written during this task. The existing graphics and probe implementation hashes match their initial observations; no cap, semantic identity, or shared integration code changed.

| File | SHA-256 |
|---|---|
| `internal/media/hardware_probe_native_test.go` | `a479b845cc6850193eed76534cb3f038caf9d769405191ff74067b3666d11716` |
| `internal/core/chat_graphics_dense_native_test.go` | `26e255d6a43e9488eadd08eae2079438173bd0be66c6abab80c7ab85f5a9f526` |
| `internal/media/hardware_probe.go` | `fbc22b54524b57a4a44a8e3d81501733e8ed486eab1ee415c5bdfbd235d9bc51` |
| `internal/core/chat_graphics_stream.go` | `2a3608302da4361c8dbf0e25956308f8d7dc02ae6a830a1c6cc7e593d8c2bc73` |
| `internal/core/chat_graphics_dense_test.go` | `42f1635692284a1965708e8046660e419ceba4bf34c100825b42b9ea81c413cf` |
| `internal/core/chat_layer_staging.go` | `d7a957a45429cc3fc9203ec0f7f6e6195f98ffeCA5f05d28a0236b1b604c1f68` |
| `internal/core/chat_layer_freeze.go` | `841ce3d3fba8a0428b3e744bd27dd31bfd0826faceba7a0de3c8fe3eeb072ff8` |
