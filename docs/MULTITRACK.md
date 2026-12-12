# Multitrack V2 / Çok kanallı video editörü

Geliştirme adayı, `develop/v1` — 2026-12-10. Önceki timeline-v1 ve composition-v1 projeleri olduğu gibi açılır; otomatik biçim dönüşümü yoktur. Yeni projeler ayrı Multitrack ekranından oluşturulur.

## Kullanıcı akışı / User workflow

1. Yetkili video, ses ve görselleri Studio medya kütüphanesine içe aktarın. Kaynakları seçin; proxy ve önizleme çıktıları orijinalin yerine otomatik geçirilmez.
2. Multitrack ekranında tuval, FPS ve süre seçin. Video/image/text/audio track ekleyin. Katmanları aynı track içinde zaman üzerinde sürükleyin; track tutamacıyla sıralayın veya klavye ile erişilebilir önce/sonra düğmelerini kullanın. Seçili katmanın kaynak başlangıcı, süre, başlangıç zamanı, boyutu, merkezi, ölçeği, dönüşü, opaklığı, gain ve fade değerleri düzenlenebilir. Bölme, fade/keyframe içermeyen statik katmanlarda çalışır. Undo/redo, kaydedilmiş projede revision-fenced autosave ve yerel kurtarma vardır.
3. Gerçek önizleme ile dışa aktarma aynı CPU FFmpeg render yolunu kullanır. Yerleşim scrub kutuları yalnız geometrik yaklaşık gösterimdir. Gerçek önizleme tüm timeline için en çok 30 s/64 MiB; final en çok 600 s/1 GiB. Her iş ayrı, doğrulanan kaynak ve çıktı kimliğiyle kayıt altındadır. Kaynak değişikliği veya eksik dosya reddedilir; proje değiştirilmez.
4. İsterseniz yalnız yerel arşivden, saat dilimi belirtilmiş UTC aralık + timeline offset ile sohbeti ekleyin. Görsel katmanlardan sonra burn-in yapılır. Literal kullanıcı/metin filtresi, rozet/emote metin etiketleri ve saklanmış şablon desteklenir. Arşiv kapsamı doğrulanmış değildir. Gerçek zamanlı değişen arşivde ayrı preview/export çağrılarının mesaj kümesi değişebilir; sonuçtaki sohbet özeti karşılaştırılmalıdır.
5. İlk projeyi bir kez açıkça kaydedin. Çökme/yeniden açma sonrası kurtarma aynı `data_id` ve revision için geçerlidir; revision çatışmasında kopya oluşturun. Restore, farklı veri dizini kimliği ve duraklatılmış/review-only görevlerle başlar.

English: import authorized local media, open Multitrack, add and reorder tracks, drag clips within a track or edit numerical times, set transforms/fades/keyframes, save the project, and render the preview or export. The preview uses the same final renderer. Layout scrub is not a decoded-frame preview. After a revision conflict, recover a copy rather than replacing the server document. Do not submit provider operations without separate authorization.

## API and stable handoff contract

- Project wrapper: `{"kind":"multitrack-v2","document":{...},"chat":{...}}`; optional `chat` omitted when absent. `POST /api/v1/projects`, `PUT /api/v1/projects/{id}`. `X-VOD-Data-ID` may fence writes to the current data directory.
- `POST /api/v1/jobs`, kinds `multitrack_preview`, `multitrack_export`; payload `{document,name?,chat?}`. Use a fresh idempotency key only for a new intention, and reuse the exact key for an unresolved request. No automatic retry of uncertain published output.
- Minimal document (replace the example asset ID with an existing authorized asset):

```json
{
  "version": 2,
  "canvas": {"width": 320, "height": 180},
  "fps": 30,
  "durationMS": 2000,
  "tracks": [
    {"id": "base", "kind": "video", "layers": [
      {"id": "clip", "assetId": "0123456789abcdef0123456789abcdef", "startMS": 0, "durationMS": 2000, "width": 320, "height": 180}
    ]},
    {"id": "title", "kind": "text", "layers": [
      {"id": "label", "text": "Example", "color": "#ffffff", "fontSize": 20, "width": 200, "height": 50, "startMS": 500, "durationMS": 1000, "x": 160, "y": 90, "fadeInMS": 200, "keyframes": {"x": [{"timeMS": 1000, "value": 220}]}}
    ]}
  ]
}
```

FPS choices 24/25/30/50/60. Visual start, duration and document duration must lie on the integer-ms frame grid. Intervals are half-open; track and layer order is bottom-to-top. Coordinates are center-anchored pixels; rotation is clockwise. Linear keys use base-at-zero, then hold the last key. Static scale 0.25–2; animated scale is not supported. Opacity and gain 0–1; fades multiply these values. Audio is mixed on the timeline, clipped rather than normalized. Canvas even dimensions 64–1920 and maximum 1920×1080 area; maximum 8 tracks, 12 layers, 8 visuals, 6 input occurrences, 8 keys per property. Actual decoder/surface/output limits may reject otherwise valid-looking projects.

V2 always encodes the composite to H.264 CRF18, yuv420p and AAC 48 kHz stereo with explicit CFR, on CPU. The old sequential editor retains its eligible stream-copy/remux and VFR behavior. Reported input and output FFprobe metadata, timing, frame count and hashes distinguish them. No GPU acceleration or HDR/rotated input support is claimed for V2.

Mapped chat contract uses `channel`, `mapping:{archive_start,archive_end,timeline_start_ms,timeline_duration_ms}`, validated `template` matching the canvas, optional `filter:{username,text}`. See `internal/chatrender/render.go` and `mapping.go` for exact bounds and `web/src/chat-template.ts` for defaults. `GET /api/v1/chat/messages` and `/chat/export` accept case-sensitive `username` and `text` filters; coverage is not filtered or inferred. JSONL export is bounded.

## Media, storage and design handoff

- Media asset catalog includes advisory `role` (`source`, `proxy`, `preview`, `render`, `review`). Role alone is not hash proof.
- Proxy: exact source ID/size/SHA-256, profile version, height and requested interval identify a reusable completed output. Reuse records original producer ID without another encode. 360p/540p ranges are bounded to 10 min/256 MiB, 4 GiB logical quota. `GET /api/v1/storage/proxies` reports read-only cleanup candidates and protected references. It never deletes. Uncertain, incomplete or unfamiliar references fail closed. Full-length source substitution is not performed for partial proxies.
- Cover: version 1 remains valid. Version 2 adds up to eight ordered text/image/logo overlays, with rotation, opacity and local media identities; save/load JSON templates, video-frame background, bounded PNG/JPG 1280×720 ≤2 MiB. Templates reference but do not embed media.
- Channel profiles: optional `quality_height` (0 automatic; positive exact advertised HLS height) is bound to the saved revision; direct HTTPS/local workflows cannot apply a positive HLS preference. Detach to change the saved policy. Physical output-folder routing is not implemented. Title templates use `{source_title}`, `{channel}`, `{date}` (Istanbul).
- UI components: `web/src/MultitrackPanel.svelte`, `multitrack.ts`, `project-recovery.ts`, `CoverPanel.svelte`, `cover-template.ts`, `InventoryPanel.svelte`, `ChatPanel.svelte`, `WorkflowPanel.svelte`; local theme and CSS remain editable. `docs/openapi.json`, the example above, and `web/tests/browser-smoke.mjs` provide reproducible sample contracts without production data.

## Remaining boundaries

Multi-hour V2 render, scalable chunked proxy coverage and actual GC, animated scale, animated split, cross-track clip drag, custom V2 chat template UI and graphical emotes, native Linux runtime, actual two-machine media transfer, clean Windows installer lifecycle, real provider acceptance and release approval remain open. See V1-ACCEPTANCE.md. No AI/Shorts/automatic subtitles.
