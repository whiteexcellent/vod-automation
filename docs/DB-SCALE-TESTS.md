# V1 SQLite scale and maintenance harness

Scope: V1-15.2 (performance and maintenance), V1-15.3 (data types and precision), V1-15.4 (scale tests); supporting evidence for A03/A05/A31. This is an isolated synthetic test harness, not a release acceptance verdict.

## Run contract

The opt-in tests are `TestV1JobsSQLiteScale` and `TestV1ChatSQLiteScale`. Without the relevant environment variable each test skips before opening a database. Each test creates its own `t.TempDir()` database using the real store's `Open`, including schema setup. No provider, real account, media, production database or existing application workspace is used.

| Dataset | Smoke (initially authorized) | Further tiers (coordinate first) |
| --- | --- | --- |
| Jobs | 1,000 | 10,000; 100,000 |
| Dependencies | 250 | 2,500; 25,000 |
| Assets (metadata only) | 100 | 1,000; 10,000 |
| Channels (jobs) | 1 | 10; 50 |
| Projects | 100 | 1,000; 1,000 |
| Chat messages | 10,000 | 100,000; 1,000,000; 5,000,000 |
| Chat channels | 1 | 10; 50; 50 |

The jobs fixture mixes succeeded prerequisites, future high-priority jobs, eligible normal-priority jobs and low-priority jobs; four jobs share a timestamp. Chat uses deterministic IDs, three messages per millisecond, a hot channel (100% in smoke, approximately 90% otherwise) and a selective username/text filter. The chat dataset is compact in time by design; it is not a realistic message-rate workload. Fixture population uses prepared SQL in batches of at most 250 rows against the migrated schema. Its timings measure fixture construction, not per-item public API throughput. Paging, claim/finish, create, append, snapshot, reopen and precision checks call the actual store interfaces.

From the repository root, pinned Windows PowerShell (smoke only):

```powershell
$env:GOPROXY='off'
$env:GOSUMDB='off'
$env:CGO_ENABLED='0'
$env:GOMAXPROCS='2'
$env:GOTOOLCHAIN='local'
$env:VOD_DB_SCALE_JOBS='1000'
$env:VOD_DB_SCALE_CHAT='10000'
Remove-Item Env:VOD_DB_SCALE_LARGE -ErrorAction SilentlyContinue
& .\.tools\go\bin\go.exe test -p 1 -count=1 -timeout=3m -run '^TestV1(Jobs|Chat)SQLiteScale$' -v ./internal/jobs ./internal/chat
```

The two smoke tests are sequential (`-p 1`), with a nominal 32 MiB scratch budget per database. A larger tier is rejected unless the exact tier value is selected, `VOD_DB_SCALE_LARGE=1` is explicitly set, and `VOD_DB_SCALE_BUDGET_MIB` is explicitly set to an integer in 32..8192. The latter is a **per-database** budget, not free disk space. Obtain coordination and confirm actual free space and other workloads before selecting any larger tier; use one package at a time, the approved budget, and a finite Go timeout appropriate to the coordinated run. The test has a 90-minute internal context deadline. The documented tier sizes are targets, not measurements or guaranteed fits. An insufficient budget fails the run rather than silently reducing the data set.

The main database uses `PRAGMA max_page_count` at half the budget. Fixture transactions are small and a successful TRUNCATE checkpoint follows every batch. The meter checks DB, WAL and SHM logical bytes at transaction/page/checkpoint boundaries and fails on sampled budget excess. Transient SQLite temp files, filesystem allocation overhead, Go build cache, and between-sample peaks are not included; this is not a hard host-disk quota. Do not treat the knob as a free-space reservation. No full disk is manufactured.

## Smoke evidence — 11 December 2026, local Windows

Observed on dirty develop/v1 HEAD `057479eff7e7ea28b4b296a8aaceec6dc5a7a5e5` (not an immutable build of that commit). Command above exited 0, 2 targeted tests passed, 0 targeted tests skipped. The first attempt failed on an unexpanded prepared-statement argument slice in the new helper; fixed with variadic expansion and rerun. Successful test durations: jobs 0.56 s, chat 1.16 s (package wall times 0.812 s and 3.300 s). The numbers below are from that one successful run.

| Operation | Samples | p50 | p95 | p99 |
| --- | ---: | ---: | ---: | ---: |
| Jobs fixture transaction (250 rows) | 4 | 14.4486 ms | 16.1984 ms | 16.1984 ms |
| Jobs list (200/page) | 5 | 3.9004 ms | 4.5578 ms | 4.5578 ms |
| Asset list (200/page) | 1 | 1.5081 ms | 1.5081 ms | 1.5081 ms |
| Projects list (100/page) | 1 | 0.5323 ms | 0.5323 ms | 0.5323 ms |
| Jobs claim | 32 | 3.3647 ms | 4.2799 ms | 4.4713 ms |
| Chat fixture transaction (250 rows) | 40 | 11.3371 ms | 14.0181 ms | 14.3349 ms |
| Chat range (500/page) | 20 | 4.0381 ms | 7.0917 ms | 7.777 ms |
| Chat filtered range (16 matches) | 1 | 8.6602 ms | 8.6602 ms | 8.6602 ms |

Nearest-rank percentiles; very small samples (especially one page) are descriptive only, not statistically robust SLOs. Jobs fixture insert elapsed 79.118 ms; chat 668.8999 ms, including batch maintenance. No release performance threshold is asserted.

| Sampled logical bytes / memory | Jobs | Chat |
| --- | ---: | ---: |
| DB file peak | 815,104 | 2,715,648 |
| WAL file peak | 1,425,552 | 156,592 |
| DB + WAL + SHM peak (same sample) | 2,252,944 | 2,806,536 |
| Go heap start | 508,408 | 267,160 |
| Go heap sampled peak | 3,775,328 | 3,618,864 |
| Go runtime Sys sampled peak | 13,330,680 | 12,880,120 |
| Test process working set start | 12,636,160 | 11,231,232 |
| Test process working set peak | 35,577,856 | 22,736,896 |

Sum of per-test sampled DB/WAL/SHM peaks: 5,059,480 B (approximately 4.83 MiB), below 64 MiB. Individual peaks need not coincide. Working set uses the Windows process counters (or Linux /proc/self/status on supported hosts), includes the Go test process and prior initialization, and is neither isolated SQLite memory nor total host RAM. Go memory and file sizes are sampled. Other platforms may report working set unavailable.

### Actual query plans and correctness

- Jobs first page: `SCAN jobs USING INDEX jobs_history`; cursor page: `SEARCH jobs USING INDEX jobs_history ((created_ms,id)<(?,?))`. The first-page ordered scan is not a full table scan claim. The full production columns include correlated settings/dependency lookups using their primary/covering indexes; `USE TEMP B-TREE FOR json_group_array(ORDER BY)` was present. It is not correct to claim all temporary sorting has been eliminated.
- Due candidate from the production `nextDueJob`: `SEARCH jobs USING INDEX jobs_dispatch (priority=? AND <expr><?)`. Actual Claim/Finish selected 32 expected normal-priority eligible jobs ahead of far-future higher-priority and low-priority records, with ready dependencies. This is candidate-plan evidence, not an EXPLAIN of the full Claim transaction.
- Asset keyset: `SEARCH a USING INDEX sqlite_autoindex_assets_1 (id>?)` and indexed jobs left join; project keyset: `SEARCH projects USING INDEX sqlite_autoindex_projects_1 (id>?)`. All fixture jobs/assets/projects and channel counts validated.
- Chat range and filtered range: `SEARCH messages USING INDEX messages_time (channel=? AND ts_ms>? AND ts_ms<?)`. Full hot-channel cursor traversal verified ordering, tie-break IDs, exact offsets, no missing/duplicate records (10,000 unfiltered; 16 filtered). Filtering username/text still evaluates candidates within the time range; no dedicated full-text index or constant-time selective search claim.

### Maintenance and precision

Both stores verified WAL, synchronous FULL (2), busy timeout 5,000 ms, file temp store (1), and cache sizes -4096 KiB (jobs) / -2048 KiB (chat). Jobs schema 5 with foreign_keys enabled; chat schema 1.

- A separate connection retained an old read snapshot while a real public store write committed. PASSIVE checkpoint returned busy=0, log=16, checkpointed=0 (jobs) and busy=0, log=4, checkpointed=0 (chat). A complete TRUNCATE checkpoint succeeded after the reader closed. The chat store's actual WithArchiveSnapshot also allowed Append and kept its original view until completion.
- A peer transaction held the writer lock while the read API remained available. A test-local 100 ms busy timeout produced SQLite primary code 5 after 103.9444 ms (jobs) and 104.6317 ms (chat), with unchanged count. After rollback, restore of the 5,000 ms timeout and subsequent public writes succeeded.
- A test-only max-page-count clamp caused logical SQLite primary code 13 (`SQLITE_FULL`) on a probe insert, with no inserted row or change to existing count; subsequent public writes succeeded after restoring the cap. This simulates SQLite capacity exhaustion, not OS ENOSPC, filesystem faults or a power cut.
- Integrity check returned exactly `ok`; foreign_key_check returned no rows in both stores before close and after reopen. Reopen retained 1,004 jobs and stable data ID; 10,005 chat messages; precision probes remained exact. These counts include deliberate maintenance inserts.
- Jobs Create/canonicalization retained decimal-string source ID `9007199254740993` and the exact integer JSON token with that value. Asset byte count `9007199254740993` survived int64 storage and Go JSON decoding with UseNumber. The numeric JSON wire token is **not** proof that a JS Number client preserves it; browser or protocol-level decimal-string compatibility needs a separately coordinated test.
- Chat Append and range retained 20-digit user ID `18446744073709551615` as an exact JSON string, converted UTC+03 input to UTC at millisecond precision, retained offset, and treated repeated delivery as idempotent.

## Coordinated intermediate tier evidence — 11 December 2026

Prime authorized one sequential increment only (10,000 jobs then 100,000 chat), 64 MiB per run, no overlapping database workloads and no retry/budget increase on failure. Available temp-volume space immediately before the runs was 35,768,438,784 bytes; pinned toolchain reported `go version go1.27.5 windows/amd64`. Use the same offline Go environment as the smoke command. The exact per-run commands were:

```powershell
$env:VOD_DB_SCALE_LARGE='1'
$env:VOD_DB_SCALE_BUDGET_MIB='64'
$env:VOD_DB_SCALE_JOBS='10000'
& .\.tools\go\bin\go.exe test -p 1 -count=1 -timeout=5m -run '^TestV1JobsSQLiteScale$' -v ./internal/jobs
# After the jobs command has completed successfully:
$env:VOD_DB_SCALE_CHAT='100000'
& .\.tools\go\bin\go.exe test -p 1 -count=1 -timeout=5m -run '^TestV1ChatSQLiteScale$' -v ./internal/chat
```

Both commands exited 0 (jobs session 33659, chat session 13710). Jobs test 3.67 s / package 3.984 s; chat test 18.13 s / package 20.318 s. Jobs fixture: 10,000 jobs, 2,500 dependencies, 1,000 assets, 10 channels and 1,000 projects. Chat fixture: 100,000 messages on 10 channels, with 90,000 on the hot channel.

| Operation | Samples | p50 | p95 | p99 |
| --- | ---: | ---: | ---: | ---: |
| Jobs fixture transaction | 40 | 26.0826 ms | 32.381 ms | 35.8908 ms |
| Jobs list (200/page) | 50 | 5.0248 ms | 7.0291 ms | 7.6005 ms |
| Assets list (200/page) | 5 | 1.1277 ms | 1.6594 ms | 1.6594 ms |
| Projects list (100/page) | 10 | 0.5439 ms | 0.5735 ms | 0.5735 ms |
| Jobs claim | 32 | 4.4071 ms | 6.5241 ms | 7.6567 ms |
| Chat fixture transaction | 400 | 13.0285 ms | 15.26 ms | 16.2728 ms |
| Chat range (500/page) | 180 | 34.4921 ms | 64.0173 ms | 71.7775 ms |
| Chat filtered range (143 matches) | 1 | 139.6717 ms | 139.6717 ms | 139.6717 ms |

Jobs fixture insert including checkpoints took 1.6463 s; chat 9.2855214 s. The same history, dispatch, asset, project and chat indexes were observed as in smoke, including the jobs dependency aggregate temporary B-tree. Chat's plan still reports the channel/time range but does not establish an efficient tuple-cursor seek; the higher per-page latency and filtered traversal cost are material scale risks. Profile early versus deep pages, compare a cursor-leading bound and verify plan/duplicate handling before proposing any store/index change. No SLO or release claim follows from these measurements.

| Sampled logical bytes / memory | Jobs | Chat |
| --- | ---: | ---: |
| DB file peak | 6,713,344 | 26,681,344 |
| WAL file peak | 1,462,632 | 358,472 |
| DB + WAL + SHM peak (same sample) | 8,192,360 | 26,937,032 |
| Go heap start | 506,704 | 268,896 |
| Go heap sampled peak | 3,728,848 | 3,830,776 |
| Go runtime Sys sampled peak | 17,598,712 | 17,336,568 |
| Test process working set start | 12,812,288 | 11,300,864 |
| Test process working set peak | 66,854,912 | 24,805,376 |

No sampled named SQLite scratch exceeded 64 MiB; the runs were sequential. Test directories were checked after completion using the exact scale-test name pattern in the OS temp directory: `matching_temp_directories=0` (session 89230). No explicit deletion was issued. Both runs passed the same precision, integrity/FK, logical SQLITE_FULL and busy recovery checks; pinned read snapshots yielded PASSIVE checkpoint log/checkpointed frames 8/0 and 4/0 with busy=0, then TRUNCATE passed. Contended writes returned SQLITE_BUSY after 103.7279 ms and 105.0931 ms. Reopen counts were 10,004 jobs (stable data ID) and 100,005 chat messages. Both runs are single synthetic observations, not representative load tests.

## Chat cursor seek follow-up

After the intermediate baseline, prime assigned narrow query-only ownership of `internal/chat/store.go`. The production range query previously kept `ts_ms>=originalStart` on every page, with a strict tuple cursor predicate. SQLite's observed channel/time index range therefore had a fixed lower parameter. The range-specific query now passes `max(originalStartMS, cursor.TimestampMS)` as the inclusive time lower bound, while retaining the strict `(ts_ms,message_id)>(?,?)` predicate, exclusive end, unchanged filter and original-start offset calculation. Both the live Store and archive snapshot use the same range path. No schema/index change or migration was made; archive export's original query helper is unchanged.

Focused regression (pinned offline environment, `-p 1 -count=1 -timeout=2m -run '^(TestV1ChatCursorSeek.*|TestArchiveDedupPaginationAndCoverage|TestP1ChatLiteralFilterArchiveRoundTrip|TestP1ArchiveSnapshotIsStableAcrossPages|TestEscapedArchiveRoundTrip)$' -v ./internal/chat`) exited 0, session 1990, six top-level and eleven subtests passed. New tests cover cursors before/start/interior/absent/at-end/after-end and int64 extremes, tie ordering, literal case-sensitive filters, exact decimal ID, UTC and original offset, canceled context and a stable snapshot across an interior page and concurrent inserts.

Same 100,000-row fixture and 64 MiB budget, same exact chat command as intermediate tier (session 35829, exit 0): 90,000 hot-channel rows, 180 pages, 143 filtered matches, all validated. EXPLAIN still reported `SEARCH messages USING INDEX messages_time (channel=? AND ts_ms>? AND ts_ms<?)` for both ranges. The actual production query bound at the example deep cursor was 1735689616666 (original start 1735689600000). Plan text alone is not proof of a seek; the bound and full traversal evidence are complementary.

| Operation | Samples | Baseline p50 / p95 / p99 (ms) | Follow-up p50 / p95 / p99 (ms) |
| --- | ---: | --- | --- |
| Chat range (500/page) | 180 | 34.4921 / 64.0173 / 71.7775 | 2.5935 / 4.6207 / 6.8057 |
| Chat filtered range | 1 | 139.6717 / 139.6717 / 139.6717 | 133.0629 / 133.0629 / 133.0629 |

Follow-up first 45 pages p50/p95/p99 3.4017/5.2555/7.8818 ms; last 45 pages 2.999/4.072/4.5161 ms. Test 11.72 s; package 14.124 s. Fixture transactions (400 samples) p50/p95/p99 12.5809/15.0951/16.0983 ms, fixture elapsed 8.8355661 s. Filtered single-page scan still takes approximately 133 ms; a separate filter index or FTS design would require new scope, migrations and semantic tests. Before/after results are one observation each, not a universal speed guarantee.

Follow-up bytes: sampled DB 26,681,344; WAL 358,472; DB/WAL/SHM 26,937,032; Go heap start 268,688; sampled heap peak 3,737,048; Go Sys peak 13,142,264; process working set start 11,165,696, peak 24,354,816. PASSIVE checkpoint frames 4/0 with busy=0; lock timeout 104.3015 ms, logical FULL recovery, precision, integrity/FK, stable snapshot and 100,005-row reopen all passed.

## Coordinated 100,000-job tier

The separate 100,000-job run was explicitly authorized with 256 MiB per-run scratch budget, at most five minutes, one database workload, and at least 30 GiB free on the temp volume. Precheck (session 61275) found 35,733,446,656 bytes free; exit 0. Same pinned offline Go environment:

```powershell
$env:VOD_DB_SCALE_LARGE='1'
$env:VOD_DB_SCALE_BUDGET_MIB='256'
$env:VOD_DB_SCALE_JOBS='100000'
& .\.tools\go\bin\go.exe test -p 1 -count=1 -timeout=5m -run '^TestV1JobsSQLiteScale$' -v ./internal/jobs
```

Exit 0 (session 91485), test 52.73 s, package 52.994 s. Validated 100,000 jobs, 25,000 dependencies, 10,000 asset metadata rows, 50 channels and 1,000 projects; main page cap 134,217,728 bytes. All expected history/dispatch/asset/project indexes persisted, including the dependency aggregate temporary B-tree. The jobs fixture insert elapsed 30.4828448 s, including checkpoints.

| Operation | Samples | p50 | p95 | p99 |
| --- | ---: | ---: | ---: | ---: |
| Jobs fixture transaction | 400 | 35.433 ms | 44.8538 ms | 55.0803 ms |
| Jobs list (200/page) | 500 | 7.5289 ms | 11.4588 ms | 12.8381 ms |
| Assets list (200/page) | 50 | 1.7783 ms | 3.1443 ms | 4.4118 ms |
| Projects list (100/page) | 10 | 0.570 ms | 1.8383 ms | 1.8383 ms |
| Jobs claim | 32 | 5.18 ms | 7.5952 ms | 8.4998 ms |

Sampled DB peak 64,770,048 B; WAL 1,281,352 B; DB+WAL+SHM 66,067,784 B (below 256 MiB); Go heap start 506,544 B, sampled peak 3,816,424 B; Go Sys peak 17,598,712 B; test process working set start 12,787,712 B, peak 69,865,472 B. PASSIVE checkpoint busy=0, log=8, checkpointed=0 while reader pinned; subsequent TRUNCATE, busy timeout 104.3683 ms, logical SQLITE_FULL recovery, integrity/FK and precision all passed. Reopen retained 100,004 jobs and stable data ID. All jobs tiers in this harness have now been executed; this is not a real dispatch throughput or production-load assertion.

## Coordinated 1,000,000-chat tier

Prime explicitly authorized this single isolated chat run with a 512 MiB named SQLite scratch budget, an eight-minute timeout and at least 30 GiB free on the temp volume. No jobs workload was run concurrently. Precheck session 25753 (exit 0) found 35,596,369,920 bytes free on C:, zero matching scale temp directories, pinned Go 1.27.5 windows/amd64, and unchanged chat store, filter, scale harness and paging-regression hashes from the previous handoff. The exact command in the repository root (Windows PowerShell) was:

```powershell
$env:GOPROXY='off'; $env:GOSUMDB='off'; $env:CGO_ENABLED='0'
$env:GOMAXPROCS='2'; $env:GOTOOLCHAIN='local'
$env:VOD_DB_SCALE_CHAT='1000000'
$env:VOD_DB_SCALE_LARGE='1'
$env:VOD_DB_SCALE_BUDGET_MIB='512'
Remove-Item Env:VOD_DB_SCALE_JOBS -ErrorAction SilentlyContinue
& .\.tools\go\bin\go.exe test -p 1 -count=1 -timeout=8m -run '^TestV1ChatSQLiteScale$' -v ./internal/chat
```

Session 96231 exited 0: one targeted test PASS, test duration 201.21 s, package duration 203.818 s, no skips. Fixture generation inserted exactly 1,000,000 messages across 50 channels, in 4,000 batches of 250 rows (elapsed 2m42.9241759s, including checkpoints). Full hot-channel traversal validated 900,000 messages across 1,800 pages; the literal username/text filter validated 1,431 matching rows across three pages. No fixture or source changes were made for this run.

| Operation | Samples | p50 | p95 | p99 | Max |
| --- | ---: | ---: | ---: | ---: | ---: |
| Chat fixture transaction | 4,000 | 16.5522 ms | 24.1597 ms | 33.7212 ms | 153.3361 ms |
| Chat range (500/page) | 1,800 | 6.0661 ms | 10.846 ms | 12.7708 ms | 39.3319 ms |
| Chat range first quarter | 450 | 6.6299 ms | 11.8825 ms | 18.0125 ms | 39.3319 ms |
| Chat range last quarter | 450 | 4.628 ms | 9.0782 ms | 10.2631 ms | 12.7708 ms |
| Chat filtered range | 3 | 501.7045 ms | 527.9435 ms | 527.9435 ms | 527.9435 ms |

Both range plans reported `SEARCH messages USING INDEX messages_time (channel=? AND ts_ms>? AND ts_ms<?)`. The example effective time lower bound advanced to 1735689766666 from original 1735689600000, exactly the cursor timestamp. Compared with the optimized 100,000-chat observation, the million-row unfiltered p95 was 10.846 ms versus 4.6207 ms. Last-quarter p95 remained below first-quarter p95. The selective filter still scans the channel/time range and now costs approximately 0.5 s per page in this small three-page sample; no filter-performance SLO is asserted.

Observed PRAGMAs: WAL, busy_timeout=5000, synchronous=2, temp_store=1, cache_size=-2048, page size 4096; named scratch budget 536,870,912 bytes, main database page cap 268,435,456 bytes.

| Resource | Bytes |
| --- | ---: |
| Sampled DB peak | 267,137,024 |
| Sampled WAL peak | 552,112 |
| Sampled DB + WAL + SHM peak | 267,503,976 |
| Go heap at start | 268,520 |
| Sampled Go heap peak | 3,849,464 |
| Sampled Go Sys peak | 17,729,784 |
| Test process working set at start | 11,145,216 |
| Test process working set peak | 27,426,816 |

Peak combined named scratch remained within 512 MiB (approximately 255.1 MiB). The main database was close to its separate 256 MiB page cap (1,298,432 bytes of headroom). Neither budget nor timeout was exceeded. WAL/snapshot checks: concurrent Append retained a stable archive view; pinned PASSIVE checkpoint returned busy=0, log=4, checkpointed=0; subsequent TRUNCATE passed. The contended public write returned SQLITE_BUSY after 102.7613 ms under the test-local 100 ms busy timeout; rollback and recovery passed. Logical SQLITE_FULL and subsequent public write passed, without manufacturing physical disk exhaustion. Integrity check returned ok and foreign_key_check empty before and after reopening; final reopened count 1,000,005. Exact 20-digit decimal ID, UTC millisecond timestamp and duplicate-delivery idempotence passed.

Post-run cleanup/hash session 89861 exited 0, matching temp directories=0. Chat store, filter, chat scale test, paging regression, and all three scale helper hashes matched precheck exactly. No code or schema was edited; only this evidence section and remaining-tier statement were added to the documentation. These are sampled synthetic observations, not a hard filesystem quota, production load guarantee or acceptance closure. The 5,000,000-chat tier had not yet been run at this stage; its separately authorized result follows below.

## Coordinated 5,000,000-chat tier

Prime explicitly authorized one isolated invocation of the highest chat tier, with a 3 GiB named SQLite scratch cap, at most 25 minutes, and a precondition of at least 30 GiB free on C:. No concurrent jobs or other SQLite test was scheduled for this run. Precheck session 83869 exited 0: 35,255,541,760 bytes free on C:, zero matching scale temp directories, pinned Go 1.27.5 windows/amd64, and unchanged chat store, filter, scale harness, paging regression and helper hashes. Process precheck session 43831 exited 0 with zero running Go test processes. The immediate launch recheck reported 35,265,949,696 bytes free and zero matching scale temp directories. HEAD remained `057479eff7e7ea28b4b296a8aaceec6dc5a7a5e5` on the dirty shared tree.

Exact single test invocation, after the immediate disk/temp-directory guard, in the repository root (Windows PowerShell):

```powershell
$env:GOPROXY='off'; $env:GOSUMDB='off'; $env:CGO_ENABLED='0'
$env:GOMAXPROCS='2'; $env:GOTOOLCHAIN='local'
$env:VOD_DB_SCALE_CHAT='5000000'
$env:VOD_DB_SCALE_LARGE='1'
$env:VOD_DB_SCALE_BUDGET_MIB='3072'
Remove-Item Env:VOD_DB_SCALE_JOBS -ErrorAction SilentlyContinue
& .\.tools\go\bin\go.exe test -p 1 -count=1 -timeout=25m -run '^TestV1ChatSQLiteScale$' -v ./internal/chat
```

Session 17555 exited 0: one targeted test PASS, no skips, test duration 1444.41 s (24m4.41s), package duration 1446.759 s. Exactly 5,000,000 fixture messages across 50 channels in 20,000 batches of 250 rows (elapsed 13m4.7343741s, including checkpoints). Full hot-channel traversal validated 4,500,000 rows across 9,000 pages; the literal username/text filter validated 7,155 rows across 15 pages. No retry, budget increase, test code, fixture or schema change occurred.

| Operation | Samples | p50 | p95 | p99 | Max |
| --- | ---: | ---: | ---: | ---: | ---: |
| Chat fixture transaction | 20,000 | 16.7188 ms | 23.5016 ms | 32.2788 ms | 74.6879 ms |
| Chat range (500/page) | 9,000 | 7.4055 ms | 14.4954 ms | 24.0147 ms | 66.9874 ms |
| Chat range first quarter | 2,250 | 6.8187 ms | 11.9656 ms | 14.899 ms | 38.0987 ms |
| Chat range last quarter | 2,250 | 8.6459 ms | 20.6511 ms | 32.3647 ms | 51.7706 ms |
| Chat filtered range | 15 | 3.4759916 s | 3.8794905 s | 3.8794905 s | 3.8794905 s |
| Filtered range first quarter | 3 | 3.7189295 s | 3.8794905 s | 3.8794905 s | 3.8794905 s |
| Filtered range last quarter | 3 | 3.1890928 s | 3.6866666 s | 3.6866666 s | 3.6866666 s |

Both plans reported `SEARCH messages USING INDEX messages_time (channel=? AND ts_ms>? AND ts_ms<?)`; the example effective time lower bound advanced to 1735690433333 from the original 1735689600000, exactly the cursor timestamp. The same fixture and production range/maintenance paths were retained.

| Comparable measured operation | 1,000,000 chat | 5,000,000 chat |
| --- | ---: | ---: |
| Hot-channel unfiltered pages | 1,800 | 9,000 |
| Unfiltered p50 / p95 / p99 (ms) | 6.0661 / 10.846 / 12.7708 | 7.4055 / 14.4954 / 24.0147 |
| Filtered p50 / p95 / p99 (s) | 0.5017045 / 0.5279435 / 0.5279435 | 3.4759916 / 3.8794905 / 3.8794905 |
| Sampled named DB/WAL/SHM peak (B) | 267,503,976 | 1,335,671,648 |
| Test process working set peak (B) | 27,426,816 | 28,274,688 |
| Test duration (s) | 201.21 | 1444.41 |

Unfiltered paging retained the indexed time seek; the 5M last-quarter p95 is higher than first-quarter p95, so these single observations do not establish constant latency. The selective filter still scans candidates in the indexed channel/time range, with multi-second page latency at 5M and only 15 measured pages. No filter SLO or production throughput guarantee is asserted.

Observed PRAGMAs: WAL, busy_timeout=5000, synchronous=2, temp_store=1, cache_size=-2048, page size 4096; scratch budget 3,221,225,472 bytes and main database page cap 1,610,612,736 bytes.

| Resource | Bytes |
| --- | ---: |
| Sampled DB peak | 1,335,214,080 |
| Sampled WAL peak | 605,672 |
| SHM size in external live file samples | 32,768 |
| Sampled DB + WAL + SHM peak (same sample) | 1,335,671,648 |
| Go heap at start | 263,128 |
| Sampled Go heap peak | 4,011,832 |
| Sampled Go Sys peak | 17,729,784 |
| Test process working set at start | 11,165,696 |
| Test process working set peak | 28,274,688 |

The harness records separate DB/WAL peaks and simultaneous combined peak, not a separate SHM peak; the SHM value above is an observed live sample, not an independently measured maximum. Named scratch peak was approximately 1.244 GiB, below 3 GiB; the main database remained below its separate 1.5 GiB cap. Repeated external disk checks remained above 30 GiB free, including 33,715,994,624 bytes during the second integrity check. Test duration left 55.59 s against the configured 25-minute test timeout, so a slower host or additional workload could exhaust this margin.

Maintenance: stable `WithArchiveSnapshot` view across concurrent Append; pinned PASSIVE checkpoint busy=0, log=4, checkpointed=0; subsequent TRUNCATE passed. Contended public write produced SQLITE_BUSY in 110.0788 ms with the test-local 100 ms timeout; rollback/recovery and logical SQLITE_FULL with subsequent public write passed. Both pre-close and post-reopen integrity checks returned ok and foreign_key_check empty. Reopen retained exactly 5,000,005 messages; 20-digit decimal-string identity, UTC millisecond timestamps and idempotent delivery all passed. No physical ENOSPC was manufactured.

Post-run session 87214 verified the owned temp directory no longer existed, zero matching scale temp directories, free space 35,046,551,552 bytes, and unchanged source/test/helper hashes; its cleanup/process subcommand exited 1 because the finished PID was absent, while hash and HEAD commands exited 0. An explicit read-only confirmation (session 34631, exit 0) verified owned_temp_exists=False, matching_temp_directories=0, owned_process_present=False and C: free 35,055,534,080 bytes. The Go test removed its own t.TempDir; no manual deletion or unrelated cleanup was performed. All scale tiers in this harness have now been run successfully, with no new code/schema changes during this final tier.

## Follow-up and acceptance boundary

The specified jobs and chat scale tiers have now been executed successfully. Do not repeat or increase the highest tier without new coordination and free-space/budget confirmation. Compare results against agreed thresholds only after representative repeated runs. Exercise sustained concurrent writers/readers, larger multi-channel ranges and selective filters, disk-pressure/real OS ENOSPC on disposable controlled storage, long-running retention/checkpoint cadence, and browser/remote integer parsing separately. Revalidate against the final integrated tree; schema/query changes may require harness adjustment. No production maintenance changes, full suite, real media, real disk exhaustion or live workload were executed here. A03/A05/A31 remain open pending their complete acceptance evidence.
