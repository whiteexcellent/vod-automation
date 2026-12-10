# Composition V1

The composition document is an immutable edit description. Rendering creates a new MP4; input assets are never edited or replaced.

## Integration

Use `Decode(io.Reader)` for untrusted JSON (64 KiB limit, unknown fields rejected), then `Document.Validate()` as needed. Construct the service with `New(Config{...})`, optionally supply a nonblocking progress channel, and call `Render(ctx, document, resolver, trustedOutputPath)`. The resolver must verify the registered asset's digest and return its absolute local path, under the app-owned asset-operation lease for the entire render. Neither the resolver nor the output path is a user-facing document field. Keep the progress channel open while rendering. Register the completed artifact in the asset store only after successful publication.

`Capabilities(ctx)` reports availability of the local FFmpeg features; it is not a guarantee that all codecs or glyphs can render. FFmpeg 7+ (including support for option values read from a file), ffprobe, libx264, and AAC when audio is needed are required. Text additionally needs drawtext and a supported local system font. No font download is performed.

Example document:

```json
{
  "version": 1,
  "clip": {
    "assetId": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    "startMS": 1000,
    "endMS": 11000
  },
  "canvas": {"width": 1920, "height": 1080},
  "layers": [
    {
      "kind": "image",
      "assetId": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
      "startMS": 0, "endMS": 10000,
      "x": 20, "y": 20, "width": 160, "height": 90
    },
    {
      "kind": "text",
      "text": "Highlights",
      "color": "#FFFFFF",
      "fontSize": 32,
      "startMS": 0, "endMS": 3000,
      "x": 20, "y": 120
    }
  ],
  "originalVolumePermille": 750,
  "soundtrack": {
    "assetId": "cccccccccccccccccccccccccccccccc",
    "sourceStartMS": 0,
    "startMS": 1000,
    "endMS": 9000,
    "volumePermille": 250
  },
  "fadeInMS": 250,
  "fadeOutMS": 250
}
```

The legacy single `clip` remains supported. Alternatively, replace it with an ordered `clips` array (one to eight entries, each with the same fields). Do not include both fields. Clips are placed consecutively, with no overlap or gap; the same asset may be reused with different source ranges. For example:

```json
{
  "version": 1,
  "clips": [
    {"assetId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","startMS":1000,"endMS":6000},
    {"assetId":"dddddddddddddddddddddddddddddddd","startMS":2000,"endMS":5000}
  ]
}
```

This produces an eight-second timeline, with the second source beginning at timeline second five. For multiple clips the canvas defaults to the first clip, and each additional source is scaled and padded to fit without stretching. Each video frame keeps its local timestamp relative to the selected cut; source-rate changes are represented as variable frame timing. Frames cannot be split at an arbitrary millisecond. A selected range that decodes no video frames fails rather than silently omitting a clip. When at least one source has an audio stream, missing audio intervals (including cuts after the audio stream ends) receive silence for their own selected duration. If every source has no audio stream, a soundtrack is optional and no audio stream is created unless one is provided.

All layer and soundtrack placement times are relative to the assembled timeline, not to the original videos. The order is the stacking order (later layers are on top). Image dimensions specify a fitting box; aspect ratio is retained. Text uses a fixed local font, literal UTF-8, and canvas-edge clipping, not a wrapping/layout engine. An explicit canvas scales and pads each source without stretching. Fade in/out applies to the resulting picture and sound together. Original audio gain defaults to 1000 (100%); if soundtrack is present the two gains must sum to at most 1000.

The report contains actual input/output probe metadata, re-encode status, expected duration and quality/metadata warnings. No fixed output frame-rate conversion is requested. The output is H.264 CRF 18 (veryfast), 8-bit yuv420p; audio is AAC 192 kbps stereo 48 kHz. Additional streams and metadata are omitted. Composition is never described as lossless.

## Limits

Up to eight source clips and eight timed layers; maximum 12 hours total; 64–3840 pixels per canvas dimension and at most 3840×2160 total pixels, even dimensions. V1 accepts square-pixel SDR 8-bit video with nominal/average FPS 5–120 and mono/stereo audio. Rotation, HDR, wide gamut and unsupported pixel formats fail closed. Multi-clip renders require the reported `multiClip` FFmpeg capability and are limited to four times 3840×2160 combined source pixels, counting repeated decoder inputs separately, with one decoder thread per video input. PNG/JPEG image inputs are bounded to 16 MiB each and 4K-equivalent pixels; combined decoded and requested image areas are limited. The codec thread count is 1–4 and the filter graph uses one thread. There is a job timeout and a strictly enforced published-output byte ceiling; transient staging writes may exceed the requested ceiling slightly. The service does not enforce an operating-system-wide RSS or CPU quota. Any failure/cancellation leaves no published partial file, with the usual filesystem cleanup caveat on I/O failure. The caller must hold the asset lease and choose a destination that does not exist.

Not implemented in V1: overlapping source video tracks or crossfades between clips, arbitrary filters, animation, speed changes, custom fonts, arbitrary paths/URLs, preview player, or GPU rendering.

## Tests

Run `go test ./internal/composition` for validation, graph and publication tests. Set `VOD_COMPOSITION_FFMPEG_TEST=1` to include synthetic real-render tests (no network, real accounts or external media): pixels, text injection, 60 FPS, mixed 60/30 FPS frame timestamps, cut order and cross-cut overlays, fade timing, audio mixing, delayed input audio, soundtrack-only and video-only exports, source hashes, byte cap, no overwrite, cleanup, and running subprocess cancellation.

