# Dense chat graphics — bounded semantic v2 evidence (11 December 2026)

Scope: V1-9.3/9.4/9.5, 14.1/14.6; partial evidence for A04/A05/A15. This is a local synthetic engine test, not a full acceptance-gate closure. No actual chat, network, provider, FFmpeg or upload operations were performed.

## Engine change

The PNG stream previously evaluated every placement on every frame, even when no placement could change. It now schedules the first visible frame, fade evaluations, and the first frame outside the half-open interval using integer frame time. Constant opaque intervals jump to the next possible fade-out or end. A frame-indexed calendar holds at most one pending evaluation per placement; the existing 600-second/60fps and 256-placement bounds imply at most 72,768 bytes of logical calendar storage (allocator size classes are reported below). The renderer still draws changed frames in the original placement order, uses the same RGBA PNG encoder, and charges each emitted packet (including repeated frames) and each rerasterized canvas to the original budgets. Clipped placements retain their original event fade phase. Invalid constructor dimensions, rate, frame duration or placement count fail before scheduling. No change to canonical placement JSON, ASS, archive identity, v2 section proofs, legacy v1 manifest format, placement limits, or one-live-overlay staging.

## Focused local results

Windows/amd64, AMD Ryzen 7 5825U, pinned Go 1.27.5, `GOPROXY=off GOSUMDB=off CGO_ENABLED=0 GOMAXPROCS=2 GOTOOLCHAIN=local`, `-p 1`. Focused command:

```powershell
& .tools/go/bin/go.exe test -p 1 ./internal/core -run '^(TestDenseChatGraphicCalendarAllFrameRates|TestDenseChatGraphicStreamPixelOrderAndBudget|TestDenseSemanticChatWindowLimitAndReplay)$' -count=1 -v
```

Exit 0, 3 top-level tests and 7 subtests passed, 0 skips, package 1.526 s.

- Former full-scan alpha oracle vs calendar: 256 placements, 600 seconds each at 24/25/30/50/60 fps (113,400 total frames, 29,030,400 placement-frame comparisons). Changed-frame detection and every alpha value matched. Includes subframe intervals, opaque plateaus, fades, cut carries and overlaps.
- Dense 64x64/60fps, 2 seconds, 256 deliberately overlapping placements, two synthetic semi-transparent images: all 120 PNG packets byte-identical to the former scan/draw/encode algorithm and all decoded pixel buffers matched. 120 raster frames, 259,866 encoded bytes, concatenated PNG SHA-256 `26ef1e8e5ecf66d53cbfe22c24d4672c6b0373d55d8653304d8eefd3e3675241`. Encoded and raster budget failures emit no packet; repeated error, constant-packet charging, cancellation, EOF and partial reads verified. No video encoding or MOV decoding is inferred from this test.
- Real isolated SQLite archive and asset library: 128 imported synthetic messages (64 on each side of a 300-second boundary), one badge and one emote per message, one 600-second semantic window at 60fps, 256 placements / 36,000 frames. Planning took 76.094 ms, produced 96,134 plan bytes + 160 normalized asset bytes, zero MOVs; coverage remained incomplete. Independent replay took 28.7634 ms and reproduced the exact manifest and window proofs. Snapshot SHA-256 `54890d17043741e30496cd3c615a8ad8b487ae1f1f12f1b90257c36e1f0692fc` (run-specific fixture asset IDs).
- An additional mapped message gives 258 placements; the same window fails closed and leaves no scratch files. Explicit frame-aligned split into two 300-second windows succeeds with 128 and 134 placements (two carried message rows contribute four extra clipped placements). 97,949 plan bytes + 160 asset bytes, zero MOVs, 34.9893 ms. Snapshot `14dc8c277decb1d4a531a2ebf435c1d826a5bd9f4ab1d03f9f017ab14c38c9d4`. Verified placement digests/counts and cleanup. Planning quota 1 MiB, not a physical disk pressure test.

## Alpha-only benchmark

```powershell
& .tools/go/bin/go.exe test -p 1 ./internal/core -run '^$' -bench '^BenchmarkDenseChatGraphicCalendar$' -benchtime=5x -count=1 -benchmem
& .tools/go/bin/go.exe test -p 1 ./internal/core -run '^$' -bench '^BenchmarkDenseChatGraphicCalendar/short-burst' -benchtime=100x -count=1 -benchmem
```

Both commands exit 0. The first was run before adding the independent short-burst benchmark; both long fixture definitions are unchanged. The comparison measures only the former full alpha scan vs the new calendar, including initialization, not image decoding, draw, PNG encoding, FFmpeg, or full process resources. Timings are single-run observations on a shared workstation, not throughput guarantees.

| 256 placements / 60fps fixture | Frames | Scan ns/op | Calendar ns/op | Scan B/op | Calendar B/op |
|---|---:|---:|---:|---:|---:|
| Distributed over 600 s | 36,000 | 68,409,960 | 506,280 | 256 | 74,496 |
| Dense 2 s burst in 600 s window | 36,000 | 70,346,820 | 370,600 | 256 | 74,496 |
| Dense 2 s burst alone | 120 | 328,415 | 155,231 | 256 | 1,008 |

All scan cases had 1 allocation/op; all calendar cases 3 allocations/op. The calendar reduces repeated alpha computation substantially in long windows and also improves this short dense fixture, at a bounded memory cost. A workload where all placements continuously fade has less opportunity to skip evaluation; changed-frame drawing and PNG encoding remain the dominant unmeasured costs at high resolution.

## Limits and follow-up

- 256 placements per window, 512 KiB placement JSON, raster-pixel and encoded-byte limits remain enforced. A window containing more than 256 visible placements still needs an explicit valid split; automatic adaptive splitting would require coordinated composition/checkpoint planning. The test proves a particular split, not arbitrary density completion.
- The 600-second test prepares semantic plans, not a 600-second encoded overlay. The 120-frame pixel test does not demonstrate 1080p60 long-VOD throughput, actual libass synchronization, final checkpoint recovery on these dense plans, or full process-tree CPU/RAM/VRAM/I/O. Existing one-live-overlay checkpoint tests remain a separate proof; they were read, not re-run here.
- Real archive coverage, animated/remote graphics, cache/license evaluation, physical ENOSPC and multi-hour soak remain open. A04/A05/A15 are not closed by this evidence.

Source fingerprints (SHA-256):

- `internal/core/chat_graphics_stream.go`: `2a3608302da4361c8dbf0e25956308f8d7dc02ae6a830a1c6cc7e593d8c2bc73` (initial `a9bad12c258ece61317a04ecddfbfc6d9d1239b8f3c443f2629ef922a5c86b78`).
- `internal/core/chat_graphics_dense_test.go`: `42f1635692284a1965708e8046660e419ceba4bf34c100825b42b9ea81c413cf`.
- Unchanged inspected files: `internal/chatrender/window.go` `69cdbbafcc577d959ecd3415f84e453f24e2bcac65752100a020ef0caecd37dd`; `internal/chatrender/graphics.go` `72f2ffbf73747acc7a51dc6776b27dbd0f5f50a0dd08c99e4ddb179e9a1d324a`; `internal/core/chat_layer_staging.go` `d7a957a45429cc3fc9203ec0f7f6e6195f98ffeca5f05d28a0236b1b604c1f68`.
