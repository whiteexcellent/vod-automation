# Release evidence / Sürüm kanıtı

V1-21.2, 24.1, 24.2, 25.3 — A26/A28/A29/A32. This is an offline
developer and independent QA contract. It does not authorize a build,
installation, provider operation, signature generation, CI run, upload
or release. **Release remains HOLD.** See [the acceptance ledger](V1-ACCEPTANCE.md),
[execution plan](V1-EXECUTION-PLAN.md), [packaging contract](../packaging/README.md),
[update verification](UPDATE-ENGINE.md) and [release checklist](RELEASE-CHECKLIST.md).

## 1. Freeze one candidate / Tek aday sabitleme

Before a subsequent *authorized* QA run:

- Prime collects worker reports, resolves ownership and stops source
  writers for this candidate. Use the same private source checkout
  throughout or an explicitly reviewed isolated checkout; do not reset,
  stash or discard the dirty shared tree. A dirty HEAD is not a commit
  containing those changes. Record the branch, full HEAD, dirty status,
  version, changed-file inventory, exact tool versions and evidence root.
- Classify all tracked and non-ignored untracked paths before capture.
  Never read or copy user media, credentials, personal configuration,
  old packages, or protected directories into QA evidence. The new
  source capture enumerates Git tracked plus non-ignored untracked files,
  not arbitrary directory contents; suspicious paths, missing tracked
  files, collisions, links and excessive sizes fail closed. Tracked paths
  hidden by assume-unchanged or skip-worktree flags are also rejected. Deleted or
  renamed tracked paths require resolving the intended candidate first.
  Hashing is not a secret or license scan. Inspect ignored build inputs
  (toolchain/dependency caches, environment, generated output) separately.
- Make a new private ignored evidence root under '.cache' (or a separate
  authorized local scratch directory); never reuse W12 or overwrite an
  earlier candidate. Freeze source before compilation, after build and
  immediately before the browser run. Capture complete frozen web output
  under 'web/dist' inside that root, not a mutable live build directory.
  The Core binary tested by browser QA must be that exact frozen 'core.exe'.
  Pin source-manifest, Core and web-manifest SHA-256 in a separate
  reviewer-controlled record. Do not derive new expected pins from a
  potentially changed candidate during verification.
- Use only the authorized pinned tools and isolated synthetic data. Run
  heavy FFmpeg/browser/race/full suites sequentially when approved.
  Save command, environment (no secrets), exit status, stdout/stderr,
  duration, exact script and artifact hashes, unique top-level and
  subtest counts, skips/reasons and actual/mock/native/scale classification.
  A missing log, skipped required test or different source hash is not PASS.

Türkçe: Önce ajanların kaynak yazmasını durdurup dalı, tam commit'i ve kirli
çalışma ağacını kaydedin. Derleme öncesi, sonrası ve tarayıcı öncesi aynı
kaynak envanterini hash'leyin. Core EXE ile web dosyalarını ayrı, değişmeyen
aday dizininde saklayın. Beklenen hash'leri aday dışında güvenilir bir
kayıtta tutun. Eksik, değişmiş veya doğrulanamayan kanıt kabul edilmez.
Kullanıcı dosyaları, token'lar ve eski paketler korunur.

### Pinned local Windows commands

Use the explicit Windows PowerShell executable and the existing pinned
Node 24.19.0. Set the environment for any separately authorized Go QA
command: GOPROXY=off, GOSUMDB=off, CGO_ENABLED=0, GOMAXPROCS=2,
GOTOOLCHAIN=local; use the existing '.tools/go/bin/go.exe' with '-p 1'.
Do not run these example build/test phases against live data or while
other workers change the candidate.

    $repo = (Resolve-Path -LiteralPath .).Path
    $node = Join-Path $repo '.tools/node/node-v24.19.0-win-x64/node.exe'
    $helper = Join-Path $repo 'packaging/release-evidence.mjs'
    $go = Join-Path $repo '.tools/go/bin/go.exe'
    & $node --version
    & $go version
    git --no-optional-locks rev-parse --verify HEAD
    git --no-optional-locks status --porcelain=v1 --untracked-files=normal
    $env:GOPROXY = 'off'
    $env:GOSUMDB = 'off'
    $env:CGO_ENABLED = '0'
    $env:GOMAXPROCS = '2'
    $env:GOTOOLCHAIN = 'local'

After choosing a unique new evidence root, save the helper's ASCII checksum
rows as UTF-8 without BOM, LF terminated, with exclusive creation.
Windows PowerShell 5.1's ordinary redirection can write UTF-16; do not use
it for these manifests. The helper itself writes only to stdout.

    function Save-Inventory([string]$kind, [string]$root, [string]$output) {
        $rows = @(& $node $helper $kind $root)
        if ($LASTEXITCODE -ne 0 -or $rows.Count -eq 0) { throw 'Capture failed' }
        $raw = [Text.UTF8Encoding]::new($false).GetBytes(($rows -join [char]10) + [char]10)
        $stream = [IO.File]::Open($output, [IO.FileMode]::CreateNew)
        try { $stream.Write($raw, 0, $raw.Length) } finally { $stream.Dispose() }
    }

    # Run before the authorized build, with a newly created $evidence.
    Save-Inventory capture-source $repo (Join-Path $evidence 'source-before.sha256')
    # Run after the authorized build, with the actual frozen web/dist and core.exe.
    Save-Inventory capture-source $repo (Join-Path $evidence 'source-after.sha256')
    Save-Inventory capture-dist (Join-Path $evidence 'web/dist') (Join-Path $evidence 'web-dist.sha256')
    # Run immediately before authorized browser QA.
    Save-Inventory capture-source $repo (Join-Path $evidence 'source-pre-browser.sha256')
    # Run after browser QA, using the same frozen directory.
    Save-Inventory capture-dist (Join-Path $evidence 'web/dist') (Join-Path $evidence 'web-dist-after.sha256')

Before and after any run that consumes Core or dist, record and compare
the same independent pins. Before browser QA, compare source-before,
source-after and source-pre-browser, and rehash Core and dist. Do not
wait until the end to discover an incorrect input. At the end, the
complete read-only check is:

    & $node $helper verify-freeze $repo $evidence $reviewedCommit $reviewedCleanOrDirty $reviewedSourceSha $reviewedCoreSha $reviewedDistSha
    if ($LASTEXITCODE -ne 0) { throw 'Freeze verification failed' }

The state argument is exactly 'clean' or 'dirty'; hashes are 64 lowercase
hex digits. The source manifest uses 'sha256  relative/path' rows. The
verifier requires all three source manifests to have the reviewed exact
byte hash, verifies the current Git revision and complete source inventory
before/after the artifact check, checks both dist manifests against their
reviewed hash and actual allowlisted dist files, and checks Core bytes.
An old freeze is not valid for a changed tree. This is a cooperative local
freeze check, not a hostile-filesystem defense or cryptographic proof
that a compiler consumed those exact source files.

## 2. Package evidence / Paket kanıtı

Use the existing build contract only after separate authorization.
The existing Windows and Linux package tools already generate an
allowlisted staged bundle, MANIFEST.json schema 2, internal SHA256SUMS.txt,
dependency SBOM.json, notices, archive/installer and external checksum
list. CI's archive extraction must happen in a new isolated directory.
Record the exact archive hash before/after extraction, the command and
exit status. Never extract arbitrary or unreviewed input on the user's
host. The new verifier does not run the extraction or installer.

Prepare one immutable plan per target after recording the
source/dist/manifest/external-checksum pins. Use UTF-8, no BOM, two-space
JSON indentation and a final LF (the same encoding as JSON.stringify
with indentation 2 plus LF). Replace each EXAMPLE field with a value
obtained and reviewed independently; the example is deliberately invalid.
Paths are relative to the directory containing the plan. Source checkout
and trusted key are separately supplied CLI arguments.

    {
      "schema": 1,
      "target": "windows-amd64",
      "version": "0.3.2",
      "revision": {
        "commit": "EXAMPLE_FULL_COMMIT",
        "dirty": true
      },
      "source": {
        "path": "source-before.sha256",
        "sha256": "EXAMPLE_SOURCE_SHA"
      },
      "dist": {
        "path": "web-dist.sha256",
        "sha256": "EXAMPLE_DIST_SHA",
        "root": "web/dist"
      },
      "bundle": {
        "path": "windows-candidate/vod-automation-studio-0.3.2-windows-amd64",
        "manifestSha256": "EXAMPLE_BUNDLE_MANIFEST_SHA"
      },
      "extracted": "windows-extracted",
      "releaseSumsSha256": "EXAMPLE_OUTER_CHECKSUM_FILE_SHA",
      "signature": {
        "mode": "unsigned"
      }
    }

The example above is the historical schema-1 integrity-only plan. It can
be used for development evidence but does not require independent review
records, actual lock-graph verification, a clean checkout or fresh web
build. It must never be mistaken for the stronger schema-2 contract below.

The Linux target is 'linux-amd64'; use its matching staged bundle name,
tar.gz and extraction root containing the actual package files. The
Windows target requires the ZIP and setup EXE; the Linux target requires
the tar.gz. The outer checksum file must contain exactly the expected
names, no missing, extra, duplicate or case-colliding rows. Its SHA-256
pin is separate from the hashes it contains. Both staged and extracted
manifest bytes must match the reviewed manifest pin; all payload and
internal checksum entries are independently verified by the existing
bundle verifier with schema-2 SBOM mandatory.

    & $node $helper verify-package $repo $reviewedPlan $reviewedPlanSha
    if ($LASTEXITCODE -ne 0) { throw 'Package evidence verification failed' }

The plan SHA-256 itself comes from the reviewer-controlled record, not from
a new hash of an unknown plan. The command checks the complete current
source inventory before/after, frozen dist before/after and bundled web
hashes against the frozen dist, required lockfile SHA-256 values against
source, and recorded Go binary entrypoint/module/toolchain metadata.
It hashes actual binaries through the existing bundle manifest verifier.
It checks the notice inventory against recorded Go and npm dependencies,
requires notice text or the explicit matching npm missing-text declaration,
and matches project-license presence against the frozen source inventory.
SBOM is the existing schema-2 manifest's schema-1 dependency inventory,
not SPDX/CycloneDX certification or a proven analysis of emitted JS.
Missing required evidence, malformed paths, inconsistent notice/SBOM,
changed files or incorrect pins return nonzero.

The extracted tree must be separate from the staged tree. Both must match
the pinned manifest. Extracted-tree parity does not by itself prove which
archive was read or how extraction was performed. For a full Linux delivery,
even schema 1 now requires the embedded source binding to equal the external
plan source pin and independently validates the actual USTAR archive's exact
headers, payload hashes and boundaries using the existing Linux verifier.
For schema 2, the Windows ZIP32 verifier also checks the actual portable
archive against the pinned inventory without extraction. An installer EXE
receives only a bounded PE header/section-range sanity check, not installer
payload verification. Historical Windows ZIPs and runtime-only Linux
schema-1 plans retain their weaker parity-only evidence. The result reports
archiveProof and installerFormat separately; archiveExtraction still
records extracted-tree parity only. Retain the independent extraction
command/result and exact archive hash pins.
Actual binary metadata must also be inspected with the pinned
'go version -m' on each built executable during authorized QA; the new
helper verifies *recorded* metadata, and neither runs Go binaries nor
asserts their actual executable format. Native Linux executable modes,
service syntax, real Windows install/upgrade/uninstall, smoke and
installed rollback require separate evidence. A cross-build and an
unsigned local candidate cannot satisfy those gates.

### 2a. Strict reviewed evidence (plan schema 2; still HOLD)

For a new reviewed candidate, use the explicit `verify-reviewed-package`
command, which rejects schema 1 before reading source or artifacts. Keep
all existing plan fields but set `schema` to 2, record `revision.dirty`
as false only for a clean checkout, require a fresh web build, and add:

    "review": {
      "path": "reviews/record.json",
      "sha256": "EXAMPLE_INDEPENDENT_REVIEW_RECORD_SHA"
    }

The candidate's source manifest must independently pin the actual
go.sum and web/package-lock.json, and desktop/go.sum for Windows. Copy
their exact frozen bytes into `source-locks/` preserving those relative
paths. Also copy all root-level project license/notice files listed in
the frozen source (LICENSE, COPYING, NOTICE and the other recognized
builder names) to `source-locks/`. The verifier checks each against the
source pin; matches the npm SBOM's complete installed/absent optional
inventory, names, versions, scope, integrity and declared-license fields
against the pinned canonical npm v3 lockfile; and checks each recorded
Go module dependency checksum against the relevant pinned Go sum file.
The normalized project notice block must match the exact pinned source
license/notice texts. Unresolved project-license or dependency-notice
gaps fail the strict check; do not invent missing text or a project license.
These checks verify recorded metadata, not installed dependency bytes,
compiled binary provenance or a legal conclusion.

The independent reviewer must record the exact candidate identities and
provide four separate nonempty reports. For example (deliberately invalid
placeholder values):

    {
      "schema": 1,
      "target": "windows-amd64",
      "version": "0.3.2",
      "sourceSha256": "EXAMPLE_SOURCE_SHA",
      "distSha256": "EXAMPLE_DIST_SHA",
      "bundleManifestSha256": "EXAMPLE_MANIFEST_SHA",
      "releaseSumsSha256": "EXAMPLE_OUTER_CHECKSUM_SHA",
      "reviews": [
        { "kind": "license", "reviewer": "EXAMPLE_REVIEWER", "status": "pass", "report": { "path": "reviews/license.txt", "sha256": "EXAMPLE_LICENSE_REPORT_SHA" } },
        { "kind": "sbom", "reviewer": "EXAMPLE_REVIEWER", "status": "pass", "report": { "path": "reviews/sbom.txt", "sha256": "EXAMPLE_SBOM_REPORT_SHA" } },
        { "kind": "secret-scan", "reviewer": "EXAMPLE_REVIEWER", "status": "pass", "report": { "path": "reviews/secret-scan.txt", "sha256": "EXAMPLE_SECRET_REPORT_SHA" } },
        { "kind": "security", "reviewer": "EXAMPLE_REVIEWER", "status": "pass", "report": { "path": "reviews/security.txt", "sha256": "EXAMPLE_SECURITY_REPORT_SHA" } }
      ]
    }

Serialize the complete actual record with two-space JSON indentation and
a final LF (canonical JSON.stringify form). Keep the review files in a
separate private `reviews/` tree, not beside the candidate archives or
inside a staged/extracted bundle. Categories are in the exact order above;
each has a distinct report path and digest. Missing, nonpassing,
duplicated, changed, empty or stale-bound review records fail closed.
The reviewer must independently review and pin the actual report bytes and
the complete plan SHA; do not calculate a new expected pin from an
untrusted candidate at verification time. A text file saying 'pass' is
not a security scan or license review. This verifier authenticates neither
the reviewer nor the content of the report; the result explicitly reports
`pinned-review-records-verified-only`, `reviewerAuthenticity: not-verified`
and `reviewContents: not-independently-assessed`. Report verdicts are
declared statuses, never a local scanner result.

    & $node $helper verify-reviewed-package $repo $reviewedPlan $reviewedPlanSha
    if ($LASTEXITCODE -ne 0) { throw 'Strict reviewed evidence verification failed' }

For an independently signed candidate, append the separately supplied
trusted public key as in section 3. Unsigned evidence remains explicitly
unsigned. Schema 2 requires the actual full Linux delivery or a Windows
portable ZIP32 payload proof, including exact local/central headers,
allowed entry paths, compressed/decompressed bounds and exact SHA-256
payload bytes. It accepts the seekable stored/deflate ZIP dialect emitted
by the existing Windows builder, not arbitrary ZIP, ZIP64, encrypted
entries, links, unknown extra fields or alternative layouts. It does not
extract, install, sign, fetch, scan or publish. Native lifecycle,
actual binary/tool metadata, Authenticode, installer contents, licensing,
reviewer authority and the release decision remain independent gates.
Even a fully matching record and signature returns `releaseStatus: HOLD`.

Türkçe: Paket içi dosya ve manifest hash'leri, dış arşiv hash listesi,
kaynak lock dosyaları, sabitlenmiş web çıktısı, lisans bildirimleri ve
SBOM birlikte kontrol edilir. Arşivin bağımsız açılma komutu ve sonucu
ayrıca saklanır; çıkarılmış klasörün eşleşmesi arşivin gerçekten ondan
çıkarıldığını tek başına kanıtlamaz. İmza, lisans ve gerçek kurulum
denemeleri tamamlanmadan yayımlama kararı HOLD kalır.

## 3. Signature and release status / İmza ve yayın durumu

Two distinct controls are required by V1-21.2:

| Control | Evidence |
| --- | --- |
| Ed25519 update manifest | Exact manifest bytes, raw 64-byte signature and independently trusted raw 32-byte public key; exact target/version/name/size/SHA-256 binding to each artifact. |
| Windows Authenticode | Independent native publisher/certificate-chain/timestamp verification of the actual setup EXE and any signed binaries. This helper does not verify it. |

For an explicitly unsigned development candidate use 'signature.mode'
'unsigned'. Both expected update sidecars must be absent for each
artifact; status is 'update-signature-absent', not an assertion about
Authenticode. For signed verification, replace the signature object with
'{"mode":"ed25519","keySha256":"REVIEWED_KEY_SHA"}' (properly indented in
the plan). For each archive/setup artifact, place its independently
produced '<artifact-name>.update.json' and '<artifact-name>.update.sig'
beside it, and pass the trusted raw public-key file **outside** the
candidate evidence directory:

    & $node $helper verify-package $repo $reviewedPlan $reviewedPlanSha $trustedRawPublicKey
    if ($LASTEXITCODE -ne 0) { throw 'Signed evidence verification failed' }

The signed manifest has exactly the existing update schema fields:
schema=1, version, os, arch=amd64, file, bytes, sha256. The helper
verifies the exact raw signature and the exact artifact identity.
Duplicate/escaped JSON keys, noncanonical number encodings and missing
sidecars are refused. This verification is deliberately narrower than
the updater: it does not determine the installed version, enforce its
downgrade policy or activate an update. Use the actual 'internal/update'
engine and independently reviewed trust root for installed update QA.
Never accept a key supplied by the candidate itself.

No production private key is requested or used by this helper. The test
suite generates only ephemeral in-process Ed25519 test keys and signs
inert synthetic text to exercise positive and negative verification.
No real package is signed. Even a valid signed local evidence check
reports 'releaseStatus: HOLD'; the tool has no publication, CI upload,
signing, installation or activation command.

Türkçe: Ed25519 güncelleme manifesti doğrulaması Windows Authenticode
yayımcı imzasından ayrıdır. Gerçek anahtar yalnızca güvenilir harici
kayıttan gelmelidir. Test anahtarları yayın anahtarı değildir; hiçbir
gerçek paket imzalanmaz. İmzasız aday açıkça belirtilir ve yayımlanmaz.

## 4. CI and independent acceptance handoff

The existing '.github/workflows/build.yml' has pinned actions, Windows
and Linux Go test/vet/mod verify, desktop tests, Linux race and FFmpeg,
frontend build checks through the build scripts, package validation and
artifact upload. It is currently a CI definition, not new executed CI
evidence. Both distribution steps now run the bundle, Linux delivery,
release-evidence and CI source-contract tests. Linux captures an independent
pre-build source pin and verifies the archive before extraction. The strict
reviewed evidence command still requires a separately reviewed immutable
plan and real report files; CI must not manufacture its review verdicts.
Add SBOM and Windows installer-localization/lifecycle source-contract tests
under exclusive CI ownership, not by editing shared workflows concurrently.

For the next reviewed candidate, the CI owner should run the dedicated
command alongside the existing bundle/SBOM and installer-localization
tests (then integrate into the corresponding CI steps under ownership).
Record actual results of gofmt, root/desktop tests, vet, module and lock
integrity, Svelte/TypeScript, Node tests, production web build, browser
E2E, API contract checks, authorized FFmpeg, race, package/native smoke,
security/secret/license review. Do not treat a defined CI job as executed.
The existing P1 race attempt was blocked because gcc was absent; that is
not PASS. Run native, provider, physical two-host and long-scale acceptance
separately under authorization.

    & .tools/node/node-v24.19.0-win-x64/node.exe --test --test-concurrency=1 --test-timeout=120000 packaging/release-evidence.test.mjs packaging/sbom.test.mjs packaging/linux-delivery.test.mjs packaging/bundle.test.mjs packaging/ci-distribution-contract.test.mjs

Required handoff per candidate: full reviewed source identity, source
manifest pins, exact test commands and results, toolchain pins, Core/dist
and package/manifest/checksum hashes, SBOM and notice review, signature
and Authenticode status, independent native and security results, all
A01-A32 dispositions, release notes and explicit owner permission.
Any missing item remains OPEN; no artifact can be published on the basis
of a PASS from this helper alone. A26 needs actual installed migration/
update/rollback; A28 needs independently reviewed current API/design
contracts; A29 needs a clean user walkthrough; A32 needs all accepted
gates, reviewed source, complete CI/security/license and signing evidence
and publication authorization.

Türkçe: Bu yerel doğrulayıcı CI çalıştırmaz. Test ve komut çıktıları ayrı
kaydedilmeli, güncel OpenAPI/devri, gerçek kurulum ve geri alma, bağımsız
güvenlik ve lisans incelemesi, imzalar ve sahibinin yayın onayı ayrı
kanıtlanmalıdır. A26/A28/A29/A32 açık kalır.

## 5. Static CI and packaging audit (historical 2026-12-11 initial review)

Reviewed the current shared copies of '.github/workflows/build.yml',
'scripts/Build-Windows.ps1', 'scripts/Build-LinuxCross.ps1',
'scripts/build-linux.sh', 'scripts/Get-NSIS.ps1', 'scripts/pack-linux.mjs',
'scripts/Test-PackagedCore.mjs', 'packaging/bundle.mjs',
'packaging/sbom.mjs', and the existing packaging tests. This is a
read-only inspection of the moving tree, not an executed CI run.

| Finding | Current evidence | Required owner action before release |
| --- | --- | --- |
| Source provenance is incomplete | 'bundle.mjs' finalization records HEAD/dirty status and lock hashes after build; build scripts use trimpath and disable embedded VCS metadata. None establishes a complete pre/post source snapshot. | Apply the freeze protocol in section 1 to the exact reviewed commit and compare the recorded bundle locks, source inventory and frozen web files. Build metadata alone cannot prove the source consumed by a compiler. |
| Verification can accept legacy manifest schema | The existing bundle verifier intentionally supports schema 1 unless 'requireSBOM' is requested; ordinary CLI verify and 'pack-linux.mjs' use the compatible default. | Preserve compatibility for historical artifacts; require schema 2 with the new evidence verifier for any new release candidate. Do not promote a legacy package by recomputing checksums. |
| Outer checksum policy differs between targets | Windows CI checks expected names and count; Linux uses 'sha256sum -c' and separately checks a known tar path. A checksum list can otherwise name additional files. | Require the exact target-specific artifact set and a separately reviewed checksum-file pin before extraction/upload. The new helper rejects extra/missing/duplicate entries. |
| Extraction and actual binary metadata are separate | Existing CI extracts packages and verifies contents; Linux tests service syntax and an extracted loopback Core restart. The new helper checks hashes and independent extracted-tree parity. | Retain extraction command/exit and before/after archive SHA-256; inspect each actual binary using pinned Go metadata tooling. No native installation or service lifecycle claim follows from an extracted smoke. |
| No-overwrite is not multi-file publication atomicity | Windows and cross-Linux move stage, archive, installer/checksum files separately; native Linux likewise uses per-item no-clobber moves. An interrupted sequence can leave a partial output set. | Reserve a unique candidate location, verify the full set, preserve partial evidence on failure, and never upload or reuse an incomplete output. Separate authorized publication from packaging. |
| Tool bootstrap is not an offline check | 'Get-NSIS.ps1' may fetch a portable package and expand it; the inner archive has a pinned hash, while a previously extracted compiler is checked by presence/version. Build scripts can install locked npm dependencies or resolve Go modules. | For offline QA supply the existing reviewed toolchain explicitly, record tool/file hashes and dependency inputs, and do not invoke bootstrap or fetch. Independent CI owner should review extraction and cached tool integrity before relying on those paths. |
| Tests are not all wired into CI | The two distribution-test steps name only 'bundle.test.mjs'; Go/vet/module and Linux race/FFmpeg checks exist, but source freeze, the new tests, gofmt, browser/API handoff, independent security/secret/license review and complete native acceptance are not all enforced by the current workflow. | Under exclusive CI ownership, add the explicit new test and evidence checks to the reviewed pipeline and retain actual command/exit logs. No modification to the shared workflow in this task. |
| Build artifact upload is not a signed release | Current CI uploads target artifacts; default numeric package version is 0.3.2 while source is development-versioned. No release-signing authority or native Authenticode validation was established. | Use a distinct reviewed release version, exact candidate artifact names rather than broad glob-based release selection, verified update signatures, independent Authenticode status, license review and explicit owner approval. Keep unsigned development evidence HOLD. |

The table records the initial audit, not the current Linux CI state. The
later Linux delivery/CI integration closes the corresponding source-pin and
pre-extraction verification hooks, while the strict reviewed evidence
contract above adds independent review-record and lock-graph checks.
The current release-evidence update does not modify the builders or workflows.
Release checks cannot establish independent native, provider, security,
license, API contract or user acceptance. These remain open.

## 6. Local evidence and limitations (2026-12-11)

Shared branch 'develop/v1', HEAD
057479eff7e7ea28b4b296a8aaceec6dc5a7a5e5, moving dirty tree.
No shared build scripts or workflow files changed. The dedicated pinned
Node 24.19.0 test suite uses only unique synthetic scratch directories,
small inert files, ephemeral test keys and the existing bundle/SBOM
validation APIs. Scratch is removed by the test owner. No actual build,
installer, production pack, external network, Git commit or publication.

Final focused run: Node 24.19.0, explicit Windows PowerShell,
'node --check packaging/release-evidence.mjs' exit 0;
'node --test --test-concurrency=1 packaging/release-evidence.test.mjs'
exit 0, 24 tests passed, 0 failed, 0 skipped (10.538 seconds).
The synthetic unborn Git repository test intentionally rejects complete
source capture without HEAD ('Needed a single revision'); the negative
check passed. It exercises the actual Git tracked/untracked inventory
and source drift without creating any commit. All unique test scratch
directories were removed. The combined full verifier has not yet been
run on a newly frozen real build candidate.

The earlier W12 frozen evidence was inspected, not re-run. A read-only
Get-FileHash check matched these existing six files under
'.cache/v1-integrated-20261211-w12-0155':

| File(s) | SHA-256 |
| --- | --- |
| source-before.sha256, source-after.sha256, source-pre-browser.sha256 (465 rows each) | 7f18dcb5d5e7b89b922ac82ae6c82357d878aba45f5d3e2dc5318f74977f3a63 |
| core.exe | d69f1e3c9c64578caf6d8efd9c6456d8fd7acd07ab3e3e12237718376b5063b1 |
| web-dist.sha256, web-dist-after.sha256 (3 rows each) | b51f56364866b8035e88508bd0a5d270aece289565bba71399662cd66a86fda3 |

These are historical pins. The moving current source cannot be assumed
to match W12, and W12's browser recovery result uses the old frozen
Core/dist plus a separately hashed final fixture. The earlier P1 FULL
unsigned package hashes are also historical, not this candidate's
release evidence. Do not reuse any of these expected hashes for a new
build. See the W12 ledger for counts and skipped tests.

Bounds: up to 10,000 paths, 4 MiB checksum metadata, 32 MiB per source
file and 256 MiB total source/dist; 2 GiB per package/bundle tree and
16 MiB for bundle metadata. Files are read in bounded chunks and checked
for identity changes, with directory/link/collision checks. The caller
must control the private local filesystem and prevent concurrent writers;
these are not OS-level adversarial guarantees. Actual extraction operations,
installer payload, actual Go binary metadata, actual dependency licenses, Authenticode,
installed lifecycle, CI execution and all product release decisions
remain independent checks. The helper records status and fails closed
on invalid local evidence, not on the mere explicit absence of a
production signature in an unsigned development candidate.

## 7. Subsequent local release-chain reconciliation (2026-12-11)

The retained W4 scratch patch/candidate was compared with the actual shared
tree: all nine W4 source/test/script paths matched their recorded candidate
hashes; the Linux distribution document had the later CI contract update.
The old 0.3.1 extraction scratch contains schema-1 manifests without SBOM;
it is historical, not a current reviewed candidate. No old package or
scratch artifact was rebuilt, overwritten or promoted.

The pinned Node 24.19.0 combined source/synthetic regression command in
section 4 returned exit 0: 67 tests passed, zero failed, skipped or
cancelled, in 65.600 seconds. This includes 34 release-evidence tests,
three SBOM tests, thirteen existing Linux delivery tests, nine bundle
tests and eight CI source-contract tests. An initial separate run was
30/31 because a new fixture shared the expected revision object with the
mutated manifest; the fixture was corrected. A FileHandle listener warning
in that run was addressed by bounded positional reads. The final run had
no listener warning. The existing unborn-Git negative diagnostic is not
an acceptance failure.

A separate two-file, 36-byte-payload synthetic ZIP produced by the same
seekable .NET ZipArchive API as the Windows builder was verified by the
new ZIP32 reader (SHA-256
`a56bacda2f025a5f3a3ef5f0158128162f878f89af4f5652021621832d1f19ae`).
The strict installer test uses inert PE header bytes, not a runnable
installer. Actual compiler metadata, installer contents, real
Authenticode, GitHub runner execution, independent review reports,
redistribution rights and native lifecycle remain unverified. No actual
package build, install, network call, real signing, release, workflow
trigger, commit or push was performed. A26/A28/A29/A32 remain open.
