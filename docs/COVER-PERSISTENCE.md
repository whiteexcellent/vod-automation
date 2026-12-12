# Local cover drafts and derived cover publication (v1)

The cover editor keeps its existing portable v1/v2 template and browser
canvas preview. When Core advertises `cover_persistence`, the editor can
save named designs, reopen them, make independent copies, and save the
current rendered image into the media library. Saved designs retain
layer locks. Undo history remains session-local. Portable template JSON
does not include layer locks or media bytes.

## Durability and conflicts

The existing SQLite settings table holds strict versioned records under
`cover_draft_v1:<32-lowercase-hex-id>` and
`cover_export_v1:<32-lowercase-hex-asset-id>`. No new schema migration
is needed. A draft starts at revision 1; updates compare the exact
expected revision under the store write fence. A stale competing change
returns 409. An exact retry of the immediately previous write returns
its already-committed revision. Template SHA-256 is over the exact UTF-8
template string. Invalid/unknown fields, duplicate keys, incorrect lock
counts and out-of-range settings are rejected. Drafts may refer to
unavailable assets so edits can be recovered and repaired.

The explicit image-save action first saves the current draft if needed,
then submits the rendered bytes and ordered input identities. Its
deterministic operation ID covers the draft revision, template digest,
file name, language, input identities and output digest. The client
checks the response against its exact request. A retry with the same ID
and identical committed publication returns the historical receipt,
including after the draft has advanced. An ID collision with different
content fails rather than replacing an asset.

Core validates the encoded output limit (2 MiB), PNG/JPEG format, exact
1280×720 dimensions, successful image decoding, and SHA-256. It checks
input asset IDs, catalog digests, byte sizes, media types and availability;
bounded raster inputs are independently hashed. A video input is checked
against the catalog and local file identity, **not** independently decoded
to reproduce the selected frame. The receipt labels its renderer
`browser_canvas_declared_v1` and input verification
`catalog_and_raster_sha256_v1`. This is a declared browser derivation with
verified publication bytes, not server-side proof of visual fidelity.

The file is flushed and published without replacement. The final DB
transaction checks the draft and input identities again, then commits
the asset row and export receipt atomically. An uncertain or failed
database commit may leave an unregistered file for explicit review;
the implementation never overwrites or silently adopts that file.
Receipt reads check the catalog association and the current file hash.

The catalog classifies only a valid receipt with exactly matching asset
identity and no conflicting job producer as role `cover`; invalid
receipts are `review`. Ordinary imported images remain `source`.
Storage inventory calls the new class `registered_cover`. Advisory and
transactional proxy cleanup scans include cover references and fail
closed on malformed records. Portable backup preserves only validated
cover settings, checks receipt/catalog associations and uses existing
archive media-integrity verification; ordinary operational settings
remain subject to the existing redaction rules.

## Local API

All routes except the content route require both `X-VOD-Data-ID` and
`X-VOD-Instance-ID`, matched to the current local Core. The existing
loopback/host/origin middleware still applies. Content URLs require the
exact four query fields `data_id`, `instance_id`, `sha256`, `bytes`;
the latter is canonical positive decimal. The content route supports
HTTP range requests for browser video seeking.

| Method | Path | Result |
| --- | --- | --- |
| GET | /api/v1/covers?cursor=&limit=10 | 200, items and next_cursor (limit 1–20) |
| POST | /api/v1/covers | 200, created draft; expected_revision=0 |
| GET | /api/v1/covers/{id} | 200, draft |
| PUT | /api/v1/covers/{id} | 200, revised draft; expected_revision>=1 |
| POST | /api/v1/covers/{id}/export | 200, asset and immutable provenance |
| GET | /api/v1/covers/exports/{id} | 200, verified asset and provenance |
| GET | /api/v1/covers/media/{id}/content | 200/206, fenced media bytes |

Draft write fields: `id`, `expected_revision`, `name`, `template`
(JSON string, maximum 32 KiB), `locks` (boolean array). Draft records
also expose revision, template_sha256, references, created_at and
updated_at. Export write fields: `export_id`, `revision`,
`template_sha256`, `name`, `language` (tr/en), `inputs` (ordered
kind/id/sha256/bytes), `image_base64`. Input kinds: source_image,
source_video, logo, layer_image, layer_logo. Repeated references remain
ordered. Record bodies are capped at 128 KiB and export requests at
3 MiB. The response contains asset plus provenance (including exact
draft snapshot, inputs, output SHA-256/bytes/MIME/dimensions).

When the capability is absent on an older Core, the explicit save action
can still import a plain image under the same identity fence, but the
editor clearly reports that no revision or provenance was registered.
An advertised but unavailable capability does not fall back silently.
No provider call, upload, account mutation, hardware encoder or FFmpeg
is required by this feature.

## Validation scope

Focused synthetic Go tests cover strict record validation, CAS races,
fenced HTTP requests, real in-memory PNG decoding/publication,
idempotent replay, tampered publication, backup/restore and corrupt
receipt refusal. The Node unit tests exercise exact client-side operation
identity and receipt validation. Browser/desktop delivery is outside
this run; existing browser evidence and its recorded failures remain
untouched. The real visual rendering accuracy and provider upload path
are not established by these tests.
