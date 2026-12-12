# Linux bundle distribution contract (offline, HOLD)

V1-20 / V1-24.2 / V1-21.1 / V1-21.2 / V1-25.3.
This contract is a packaging foundation. It does not authorize a native
installation, server activation, provider connection, signing or release.

## Two distinct verified trees

The full Linux distribution has the existing runtime payload and exact
source bytes for these five reviewed paths:

| Source | Distribution path |
| --- | --- |
| docs/LINUX-SERVER-SETUP.md | LINUX-SERVER-SETUP.md |
| deploy/linux/install.sh | install.sh |
| deploy/linux/preflight.sh | preflight.sh |
| deploy/linux/uninstall.sh | uninstall.sh |
| deploy/vod-automation.service | vod-automation.service |

No other script or executable can be copied into the distribution. The
three shell scripts and two native Go programs have tar mode 0755; all
other entries have mode 0644, UID/GID 0 and fixed timestamps. The source
guide and all scripts retain their original bytes. The guide describes
the prior packer and must be read with the generated LINUX-DELIVERY.txt.

The original installation scripts deliberately accept only the exact
runtime-only payload. They are unchanged. Do not pass the full
distribution to their --bundle argument. LINUX-DELIVERY.txt contains a
deterministic explicit list for copying the runtime payload to a new
separate canonical root-owned directory, plus these metadata aliases:

- LINUX-RUNTIME-MANIFEST.json -> MANIFEST.json
- LINUX-RUNTIME-SBOM.json -> SBOM.json
- LINUX-RUNTIME-SHA256SUMS.txt -> SHA256SUMS.txt
- LINUX-RUNTIME-NOTICES.txt -> THIRD-PARTY-NOTICES.txt

The runtime projection's existing manifest/SBOM and complete checksum
inventory are verified against the full distribution bytes and the
runtimeSumsSha256 field. After independent full archive, manifest,
signature and checksum verification, the operator copies only the listed
files (no links, no existing destination or user data). Verify the
runtime checksum-list hash against the independently reviewed delivery
record and every projected checksum entry. The unchanged preflight and
installer consume that separate projection and its reviewed checksum-list
pin. This is a manual copy step; no additional executable, Node runtime
requirement on the server, extraction script or auto-activation is
introduced. The current native setup/recovery acceptance remains open.

## Source freeze and metadata

Before any separately authorized build, quiesce writers, review the
complete tracked source and stage/track the new source files in the
reviewed checkout under separate owner authorization. The packaging
helper rejects any nonignored untracked source path, missing tracked
file, unsafe path, link or alias. Ignored outputs/caches are not copied.
The source manifest contains relative paths and SHA-256 hashes only,
not arbitrary source contents. It does not prove absence of credentials
inside an allowed file: independent secret/license review remains
required. The current shared dirty tree is not a reviewed release input.

The native and cross Linux build scripts capture the complete tracked
inventory to a fresh staging-parent source-before.sha256 before the
build, retain its independently recorded hash and HEAD, verify source
bytes at finalization and again before artifact publication, and refuse
any drift. Manifest schema 2 includes linuxSetup with the exact five
source mappings, source manifest hash and runtime checksum-list pin.
SOURCE-SHA256SUMS.txt is the exact frozen inventory; full payload hashes
include it, the script/doc files, the runtime projection metadata, the
generated instructions and the service. The SBOM contains the same
linuxSetup metadata and identifies Bash, GNU coreutils, systemd,
util-linux flock and local account tools as external prerequisites.
Notice bytes include the five exact source hashes and explicit
unconcluded license status. This is a dependency inventory, not a license
grant or an SPDX/CycloneDX certification.

Historical runtime-only schema 1/2 manifests remain verifiable through
the compatible existing verify command and unchanged release verifier.
They cannot be newly packaged with the strict Linux packer. Use the
following new strict checks for a new delivery. Never take expected
pins from the candidate being verified.

    node packaging/bundle.mjs capture-linux-source /reviewed/new/source-before.sha256
    node packaging/bundle.mjs check-linux-source /reviewed/new/source-before.sha256 "$REVIEWED_SOURCE_SHA"
    node packaging/bundle.mjs verify-linux-delivery "$STAGE" "$VERSION" "$REVIEWED_SOURCE_SHA"
    node scripts/pack-linux.mjs --verify "$STAGE" "$ARCHIVE" "$REVIEWED_SOURCE_SHA"

The release-evidence.mjs verifier now also binds a full Linux delivery's
embedded source hash to the independent plan source pin and verifies the
actual USTAR archive against the pinned stage, even for a historical
schema-1 evidence plan. For new reviewed evidence, use the explicit
verify-reviewed-package command with plan schema 2; it requires the full
Linux delivery, clean source, fresh web output, pinned lock and project
notice files, and independently pinned review records. See
RELEASE-EVIDENCE-CHECKLIST.md for the exact contract and remaining
limitations. Continue using the same independent source pin for the
standalone verify-linux-delivery and archive checks before extraction.
All local results remain HOLD. No signature generation, release upload
or native service mutation is implemented.

## Archive boundary and CI source contract

The Linux packer writes only the fixed sorted manifest entries plus the
manifest and checksum list, with exclusive output creation. It checks
the exact canonical USTAR header for every expected entry, including
name/prefix, mode, size, type, ownership, timestamp and header checksum.
Every payload and zero padding byte, exactly two zero terminator blocks,
bounded decompressed length, exact compressed bytes and unchanged stage
are checked before writing the outer checksum list. Verification
does not extract any path. Duplicate, traversal, link, PAX/GNU, extra or
truncated entries fail closed. The verifier is intentionally limited to
the archive dialect emitted by this packer; it is not a general tar
extractor. A partial failed archive remains evidence, never an approved
output. The independent outer hash/signature still authenticates the
exact compressed file; source and archive checks assume a private frozen
tree, not a hostile concurrent filesystem.

Both distribution validation jobs run the focused bundle, Linux delivery,
release evidence and CI source contract tests serially on pinned Node.
The Linux job requires a clean checkout and captures a separate source
inventory in a unique private directory under RUNNER_TEMP before packaging.
The capture step validates and retains its source SHA-256, inventory path
and Git HEAD as step outputs. The build scripts independently freeze the
source before staging. After the build, the workflow checks the original
inventory, its pin, the unchanged HEAD and clean checkout again. It verifies
the staged delivery against that pre-build pin and checks that its manifest
records the expected HEAD, a clean source and a fresh web build.

The existing outer checksum check and strict source-pinned archive
verification both precede tar extraction. The expected source pin comes
only from the earlier capture step, never from the staged or extracted
manifest, embedded SOURCE-SHA256SUMS.txt, or archive. Extraction uses a
separate fresh runner temporary directory. The extracted delivery is checked
against the same pin, its manifest compared with the verified stage, and
its complete checksums and all five executable modes checked before the
existing loopback packaged Core smoke. The CI artifact upload depends on
successful verification; it is not a release authorization. These CI
checks do not replace independent release evidence, security and license
review, signature validation or native lifecycle acceptance.

The dedicated source contract test checks the two test invocations, the
capture and verification step wiring, required ordered shell commands,
and the existing artifact upload dependency. In-memory negative mutations
exercise reordered packaging/extraction, package-derived pins, missing
checks and conditional or ignored verification failures. It does not
execute the workflow or replace YAML validation or runner acceptance.

Pinned Windows development validation command:

    .tools/node/node-v24.19.0-win-x64/node.exe --test --test-concurrency=1 --test-timeout=120000 packaging/linux-delivery.test.mjs packaging/bundle.test.mjs packaging/release-evidence.test.mjs packaging/ci-distribution-contract.test.mjs

Tests use only small synthetic payloads, a synthetic unborn Git index
(no commit), exact reviewed setup source bytes and a temporary fixture
root for the unchanged preflight's --dry-run. They do not run a real
installer, systemd, sudo or account creation. Native and cross-build
entrypoints were syntax-checked, not executed. A23/A26/A29/A32 require
separate native lifecycle, signed activation/rollback, clean-user,
independent security/license and release evidence.

Türkçe: Tam dağıtım paketi ile kurulum betiklerinin kabul ettiği çalışma
ağacı ayrıdır. LINUX-DELIVERY.txt içindeki sabit listeyle yalnız doğrulanmış
dosyaları yeni özel dizine kopyalayın; runtime hash listesini bağımsız
incelemeden doğrulayın. Betikler ve asıl servis dosyası değişmedi.
Kaynak manifesti tüm izlenen dosyaları kapsar; izlenmeyen kaynak,
değişmiş içerik, fazladan dosya veya yanlış arşiv başlığı reddedilir.
İmzasız aday ve gerçek Linux kabulü tamamlanmamış aday HOLD kalır.
