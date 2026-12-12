# Storage inventory UI

The Studio inventory view consumes the additive Core response from
GET /api/v1/storage/inventory. It describes direct entries in the app-owned
media root only:

- **scope** must be media_root_direct_entries.
- **accounting** must be logical_metadata_only.
- **cleanup_authorized** must be false.
- **observed_logical** and **observed_by_class** report logical sizes of regular
  files observed during the scan. Hard links can refer to the same physical
  blocks, so these totals are not physical disk usage or free space.
- **by_producer_channel** groups catalog assets by the same-ID producer job.
  It is capped at 200 channels. **unassigned_catalog** and
  **channel_overflow_catalog** account for catalog entries outside those groups.
- **job_associated_media** reports filename candidates associated with a
  same-ID media-producing job. **orphans** is shown as unregistered media
  candidates.
- **unknown_entries** includes non-regular entries. The UI shows
  **non_regular_entries** separately as a subset, and keeps both separate from
  catalog **missing** and **changed** findings.

Filename candidates and same-ID job associations do not establish ownership,
integrity, retention eligibility, or reclaimable space. The view offers no
delete or cleanup action and makes no freed-byte estimate. It does not inspect
chat archives, cover files, render workspaces, protected credentials, other
roots, or network mounts. It is not a retention ledger, a complete ownership
inventory, or proof that physical disk blocks can be reclaimed.

The client validates the full legacy and additive response before displaying
any totals. It rejects missing fields, unexpected scope/accounting values,
cleanup authorization, malformed or inconsistent counts, unsafe JavaScript
integer precision, more than 100,000 entries, more than 200 producer channels,
more than 32 observed classes, more than 64 media types, more than 32 roles,
and more than 50 examples in a finding. A rejected response is not partially
rendered. Channel and class maps are sorted before display.

The endpoint does not currently provide a server scan timestamp. The time
shown in Studio is when this device received the response; it is not the
filesystem observation time. The UI invalidates in-flight responses when the
view is disabled or a newer scan supersedes them, and clears the previous
report before refresh. It cannot determine the age of a completed scan from
the current API contract.

Loading and empty states use a polite live region, errors use an alert, and
the view has Turkish and English labels. Missing catalog entries, changed
catalog entries, unknown entries, and non-regular entries remain distinct.

Focused validation:

- node --test web/tests/inventory-report.test.ts
- Direct svelte-check after the serial API integration is complete.
