# Linux server setup / Linux sunucu kurulumu

V1-20 and V1-18.3 — offline installation and disaster recovery support.
**HOLD for service activation, native acceptance, public exposure and
release.** The new scripts are an operator-controlled setup foundation,
not a public distribution or a substitute for the independently
reviewed administrator-authentication startup policy.

The existing [systemd unit](../deploy/vod-automation.service) and
[server bundle](../deploy/README.md) are unchanged. The scripts require
that exact unit contract. A changed unit, active service, enabled entry,
drop-in or conflicting unit requires review. No script starts, enables,
stops, restarts or disables the service. No script invokes a provider,
downloads/install dependencies, generates credentials or binds a public
address. The service's management API remains on 127.0.0.1:18765.

## Türkçe — kurulum ve kaldırma

1. **Adayı doğrulayın.** Native Linux amd64 (hedef Ubuntu/Debian,
   modern systemd ve Bash 5+) için, güvenilir ve incelenmiş aynı kaynak
   adayından üretilen Linux paketini kullanın. İmza, arşiv SHA-256,
   manifest, SBOM ve lisans bildirimleri ayrı doğrulanmalıdır; mevcut
   geliştirme paketleri yayıma hazır değildir. Paket içindeki
   SHA256SUMS.txt dosyasının SHA-256 değerini güvenilir bağımsız
   kayıttan alın. Paket kendi hash'ini veya anahtarını güvenilir ilan
   edemez. [Sürüm kanıtı](RELEASE-EVIDENCE-CHECKLIST.md).
2. **Hazırlık.** Kurulum betiklerini ve incelenmiş servis dosyasını aynı
   kaynak sürümünden alın. Linux paketinin tamamını ayrı, kanonik,
   root sahipli, başka kullanıcıların yazamadığı bir dizinde hazırlayın.
   Paket açma ve imza kontrolü bu betiklerin dışında yapılır. Gerekli
   sistem araçları önceden mevcut olmalıdır. FFmpeg/FFprobe eksikse
   ön kontrol uyarır; medya hazırlığını zorunlu kılmak için
   --require-media seçilebilir. Betikler paket yöneticisi çalıştırmaz.
3. **Ön kontrol.** Yetkili ve ayrı onaylanmış Linux bakım ortamında,
   root olarak salt okunur --check-host modunu çalıştırın. Sistem
   kullanıcısı, veri dizini, servis durumu, sabit yollar, dosya hash'leri,
   gerekli bağımlılıklar ve boş alan denetlenir. Yerel dosya sisteminde
   uygulama boyutu ve 64 MiB asgari rezerv aranır; büyük medya için
   disk kapasitesini ayrıca hesaplayın. Mount doğrulaması yalnız hedef
   dosya sistemi türünü kapsar.
4. **Kurulum.** Ayrı gerçek kurulum onayı verilmişse --apply ve kurulum
   onayıyla devam edin. Var olan veri veya yapılandırma dizini için ayrıca doğrulanmış
   yedek ve ayrı geri yükleme incelemesi onayı gerekir. Aktif işleri
   bitirin veya güvenle duraklatın; Core ve bakım süreçleri kapalı
   olmalıdır. Mevcut uygulama yalnız aynı hash'li sahiplik kaydıyla
   yeniden kabul edilir; farklı sürüm veya yarım kurulum ezilmez.
   Servis kurulumu sonunda pasif ve devre dışı kalır.
5. **Kimlik bilgileri ve erişim.** Uygulama hesabı ayrı kilitli sistem
   kullanıcısıdır. Root'a ait yapılandırma dizini ve servis kullanıcısına
   ait veri dizini 0700'dür. Betik secret/key/token oluşturmaz ve
   yazdırmaz. Yönetici kimlik doğrulaması, AES-GCM kimlik anahtarı,
   OAuth ve ağ erişimi ayrı, yetkili kurulum adımlarıdır. Henüz kabul
   edilmemiş server/hybrid kimlik doğrulamasını atlamayın. İnternet
   portu açmayın, wildcard bind veya reverse proxy ile korumasız
   yönetim API'sini yayınlamayın.
6. **Kaldırma.** Önce ayrı yetkili işlemle servisi güvenle durdurun ve
   otomatik başlangıcı kapatın. Gerekiyorsa işleri incelemeye alın,
   yedeği doğrulayın. Betik yalnız bağımsız pinle eşleşen kurulu
   uygulama dosyalarını ve servis tanımını kaldırabilir; veri, medya,
   yapılandırma ve sistem hesabı kalır. Kaldırma onayı açıkça tüm
   verilerin saklanmasını belirtir. Verileri silme seçeneği yoktur.

## English — installation and removal

1. Obtain a reviewed native Linux amd64 bundle, its independent trusted
   archive/signature and evidence records. Ubuntu/Debian with modern
   systemd and GNU tools are the intended targets, not yet accepted.
   Verify the archive, update signature, schema-2 bundle manifest, SBOM,
   notices and redistribution rights separately. Record the independent
   hash of the exact bundle SHA256SUMS.txt. A candidate-provided hash is
   not a trust root.
2. Prepare a separate canonical, root-owned extracted bundle whose
   ancestors and files are not group/world writable. Obtain these
   scripts and the exact unit from the same reviewed source. The current
   packer does not include the new scripts automatically; use the
   reviewed source files separately. No tar extraction, dependency
   download or installer execution occurs in preflight. Missing
   FFmpeg/FFprobe produces an explicit warning; --require-media turns
   it into a failure. Tool presence is not a codec or authenticity test.
3. In a separately approved native maintenance window, use the
   read-only --check-host mode as root. Verify the account, paths,
   dependencies, exact payload hashes, filesystem type, minimum 64 MiB
   reserve and inactive/disabled unit state. The application reserve
   also includes bundle bytes on a fresh install. Calculate media,
   backup and future migration capacity independently.
4. Apply only after explicit approval. Existing state requires a
   verified independent backup and restore review. Close Core and all
   maintenance processes. The scripts never adopt unknown installs,
   change existing ownership or recursively modify data. An exact
   owned reinstallation is a no-op; a different candidate requires a
   separate upgrade/rollback procedure. The unit is installed but
   deliberately left inactive and disabled.
5. No credential provisioning or public binding takes place. Prepare
   operator authorization, private Linux credential storage and account
   reconnection independently before any service activation. Do not
   expose the management API through a reverse proxy or firewall while
   the actual authenticated server-mode policy is unaccepted.
6. Before removal, separately arrange graceful service stop, disabled
   startup and backup verification. Remove only the exact pinned
   installed bundle and unit. Data, media, configuration, user and group
   are retained. There is no purge option or automatic account deletion.

## Layout and permissions / Dizinler ve izinler

| Path | Policy |
| --- | --- |
| /opt/vod-automation | root:root, 0755, only the allowlisted bundle and setup ownership marker; executables 0755, other files 0644 |
| /etc/systemd/system/vod-automation.service | root:root, 0644, exact shipped unit, no drop-ins |
| /etc/vod-automation | root:root, 0700, reserved operator configuration; the shipped unit does not consume this directory automatically |
| /var/lib/vod-automation | dedicated vod-automation UID/GID, 0700, persistent state, never recursively changed or removed |
| Existing core.lock | dedicated UID/GID, 0600, empty regular single-link file; cooperative nonblocking flock held during apply |
| Service account | local dedicated system UID/GID 1–999, no shared UID/GID or supplementary groups, home /var/lib/vod-automation, /usr/sbin/nologin, locked password |

The native checks target Bash 5+, GNU tools and local accounts on
Ubuntu/Debian. Trusted root-owned
ancestors, plain canonical directories, no symlink or hardlink payload,
and exact private data/config directory modes are required. Local
filesystem types are conservatively restricted to ext-family, XFS,
Btrfs, F2FS and ZFS as reported by GNU stat. Network, overlay, unknown
and indirect paths are refused. Existing data directories are checked
at their actual mount. These are shell-level checks on a trusted,
quiescent host; they are not descriptor-based defense against a malicious
concurrent administrator, mount namespace change or arbitrary ACL.
Check filesystem/ACL policy, actual backing disk, systemd version and
service-user access independently. Data contents are never recursively
enumerated for hashes or ownership changes; only immediate layout and
the expected Core lock are checked.

## Commands (read-only fixture, then separately approved native apply)

All examples use Bash. Run from the reviewed source checkout; invoke
scripts explicitly with Bash rather than changing file modes.

Synthetic QA only:

    bash deploy/linux/preflight.sh --dry-run --root "$FIXTURE_ROOT" --bundle "$FIXTURE_BUNDLE" --sums-sha256 "$REVIEWED_SUMS_SHA"
    bash deploy/linux/install.sh --dry-run --root "$FIXTURE_ROOT" --bundle "$FIXTURE_BUNDLE" --sums-sha256 "$REVIEWED_SUMS_SHA"
    bash deploy/linux/uninstall.sh --dry-run --root "$FIXTURE_ROOT" --sums-sha256 "$REVIEWED_SUMS_SHA"

Dry-run requires an existing temporary fixture root, never /.
The fixture has opt, etc/systemd/system, var/lib, etc/passwd and
etc/group, with inert dependency markers in usr/bin and usr/sbin.
The tests generate this layout automatically, outside any existing
application path. They execute no marker, inspect no actual host
account database, and mutate no fixture bytes during the scripts.
Native mode checks real dependencies, ELF magic/class/architecture,
ownership and systemd state, which dry-run deliberately does not claim.

The following are **future, separately authorized operator commands**.
Do not execute these on the current Windows development machine or on
an unreviewed server. A root operator should use a trusted clean shell
environment and a private maintenance window (no concurrent deployment,
systemd operations, external Core or backup writers).

    bash deploy/linux/preflight.sh --check-host --bundle "$REVIEWED_BUNDLE" --sums-sha256 "$REVIEWED_SUMS_SHA" --require-media

Only after review:

    bash deploy/linux/install.sh --apply --bundle "$REVIEWED_BUNDLE" --sums-sha256 "$REVIEWED_SUMS_SHA"

The interactive prompt is INSTALL-REVIEWED-BUNDLE. If there is
existing data or configuration, an additional VERIFIED-BACKUP-AND-RESTORE-REVIEW
prompt is mandatory. The non-interactive equivalents are
--confirm-install and --backup-reviewed, respectively. These are
operator attestations, not automatic backup verification. Never use
them for a backup that has not actually been verified and restored in
a separate test directory.

The apply flow acquires a cooperative setup lock, repeats all
preflight checks, locks an existing Core lock, creates only absent
private account/directories, stages allowlisted files on the target
filesystem, rehashes the staged payload and ownership marker, publishes
the application without replacement, checks the real unit using
systemd-analyze verify, publishes the unit without replacement, reloads
the manager and verifies the inactive/disabled exact unit. Native
systemd state inspection must succeed; a host that cannot establish it
fails closed. No start or enable takes place. The service unit itself
contains Restart=on-failure, a bounded stop grace period, UMask=0077,
empty capabilities, and kernel/system protections. The setup script
does not override resource limits, journald rotation or media mounts.

For a later separately approved removal, retain the exact independent
checksum-list hash from the installed version:

    bash deploy/linux/uninstall.sh --apply --sums-sha256 "$INSTALLED_SUMS_SHA"

The prompt is REMOVE-APP-RETAIN-ALL-DATA; existing data or configuration requires
VERIFIED-BACKUP-AND-RESTORE-REVIEW. Non-interactive equivalents:
--confirm-retain-data and --backup-reviewed. The installer ownership
marker alone is not authority to remove unknown files. The removal
verifier rehashes the entire allowlisted installed payload, verifies the
unit and requires it inactive/disabled. It moves application and unit
to unique same-filesystem quarantine locations, reloads and checks the
manager, and only then deletes the exact verified files and empty
known directories. An unknown file or changed hash prevents removal.
If application and unit are already absent, removal is a no-op.

Do not manually enable or start this server candidate merely because
preflight succeeds. The approved native acceptance procedure must
verify actual authenticated startup, no unauthenticated management
access, exact loopback listener, unit user/mode, graceful stop, restart
and durable job reconciliation before any autostart approval. Native
administrator enrollment, encrypted secret setup, supported remote
agent authorization, HTTPS and reverse proxy are separate reviews.
No server/hybrid exposure or remote enrollment is authorized by this
guide. See [admin authentication](ADMIN-AUTH.md), [setup](SETUP.md) and
the [server contract](../deploy/README.md).

## Failure handling, backup and recovery / Hata ve kurtarma

**Always retain the old state and exact evidence.** For an install
failure before successful publication/manager verification, the script
tries to move only its exact published unit and application identities
back to their unique staging paths and reloads systemd if needed.
It retains stage bytes, any newly created locked service account,
configuration and data; a failure creating the account can leave a
group or user. It never performs a broad deletion or automatic data
rollback. Removal failure before the manager confirms absent state
similarly tries to restore exact quarantined objects; after removal
commit, a cleanup failure leaves remaining evidence, not a partially
restored application. Unknown destinations are never overwritten.

Power loss or SIGKILL cannot be handled by a shell trap. Remaining
'.vod-automation-stage.*', '.vod-automation-unit.*' and
'.vod-automation-remove.*' directories, partial app/unit layouts,
changed ownership or failed manager reload require independent operator
review before retry. Do not delete a directory just to bypass the
refusal. Keep the original pin, both versions and logs; confirm actual
unit state, path ownership, content hashes, service-account identity
and database compatibility. No automatic upgrade or in-place data
restore is implemented. An identical install can be retried only when
the complete owned state and unit verify. Actual old-to-new-to-old
rollback remains an independent native acceptance test.

Before any state migration or removal, arrange an approved graceful
stop and verify no independent Core/maintenance writer owns the data
lock. Use the same reviewed maintenance binary as the backup format
requires, under the dedicated service identity with a private,
separate mounted backup destination. Do not run the backup tool as
root merely for convenience. The following commands illustrate the
existing maintenance CLI, not automated steps in setup:

    vod-maintenance backup --data-dir /var/lib/vod-automation --archive /reviewed-backups/full-new.zip
    vod-maintenance verify --archive /reviewed-backups/full-new.zip
    vod-maintenance restore --archive /reviewed-backups/full-new.zip --data-dir /reviewed-restore/new-data

Prepare actual directories/ownership separately; restore target must
be new and absent. Never restore over /var/lib/vod-automation. For a
catalog-only backup use --metadata-only, retain the separate media
copy and supply --media-from with the actual separately verified
media directory when restoring. The result reports missing/external
media; verify file hashes and open restored projects before promoting
anything. The restored queue is paused and operational identities,
account credentials and provider-effect checkpoints are sanitized.
Do not blindly restart an uncertain upload or copy a credential key
from another installation. The backup does not include all
unregistered media. Back up it and separately protected configuration
under a reviewed retention policy. ZIP backups are not encrypted.

Where the independently reviewed encrypted maintenance CLI is
available, use backup-encrypted, verify-encrypted and restore-encrypted
with --key-stdin and the same new-path rules. The exact raw 32-byte
backup key must be supplied from an independently protected key
source via stdin, never as an argument or log; it is distinct from
the Linux credential encryption key. Protect and test recovery of
keys separately. This guide does not generate or retrieve keys.

| Scenario / Senaryo | Safe recovery / Guvenli kurtarma |
| --- | --- |
| Power loss / crash | Preserve SQLite WAL/SHM and job receipts, avoid deletion or forced retry. Inspect the exact stopped data root and old binary version; reconcile uncertain jobs with the same identity. |
| Corrupt SQLite | Stop writers; retain DB/WAL/SHM and verified old snapshots. Use verified backup restore into an absent directory; independently verify integrity, schema, data ID, paused queue and media. |
| Deleted/missing media | Retain catalog and source IDs, verify hashes of trusted backup copies, restore/rebind explicitly; never invent availability or replace original identity with proxy data. |
| Lost Linux agent | Revoke or isolate the lost device through an independently authorized workflow; preserve coordinator receipts and unresolved lease/fence state. Do not dispatch the same uncertain external effect to a new agent. |
| Failed application update | Keep both candidate and prior exact artifacts and verified pre-migration snapshot. Use the independently reviewed signed activation/rollback procedure; do not launch an old binary against an unsupported newer schema. |
| Lost credentials | Preserve encrypted blobs and separate key backup. If key cannot be recovered, use supported account reconnection/rotation after authorization; no plaintext fallback, no automatic re-enrollment or upload replay. |

Türkçe: Hata oluştuğunda yarım kurulum ve geçici kanıtları saklayın.
Veri dizinini silmeyin, izinleri topluca değiştirmeyin, bozuk DB'yi
üzerine yazarak onarmayın. Doğrulanmış yedeği boş ve yeni dizine
geri yükleyin; medya hash'lerini, duraklatılmış kuyruğu ve proje
kimliklerini kontrol edin. Kaybolan ajanın belirsiz görevini yeni
kimlikle yeniden başlatmayın. Eski binary'yi yeni şema üstünde
denemeyin. Kimlik anahtarını kaybederseniz yetkili yeniden bağlantı
ve güvenli rotasyon gerekir. Asıl veri, harici medya ve yedek anahtarları
ayrı korunmalıdır.

For exact maintenance formats and current limitations see
[recovery](RECOVERY.md), [backup scheduling](BACKUP-SCHEDULE.md),
[offline update](UPDATE-ENGINE.md) and
[activation transaction foundation](UPDATE-ACTIVATION-LOCAL.md).

## Developer verification / Geliştirici doğrulaması

From the repository root on the Windows development host, use the
already installed Git Bash and pinned Node 24.19.0:

    & 'C:\Program Files\Git\bin\bash.exe' --noprofile --norc -n deploy/linux/preflight.sh
    & 'C:\Program Files\Git\bin\bash.exe' --noprofile --norc -n deploy/linux/install.sh
    & 'C:\Program Files\Git\bin\bash.exe' --noprofile --norc -n deploy/linux/uninstall.sh
    & .tools/node/node-v24.19.0-win-x64/node.exe --test --test-concurrency=1 deploy/linux/setup-dry-run.test.mjs

The tests create unique small fixtures under ignored build/, use inert
synthetic files with exact checksum rows, exercise actual Bash dry-run
parsing, and compare before/after file inventories and hashes. They
include missing dependency, bad pin, changed/extra/linked bundle,
unsafe unit, path confinement, existing data, interrupted stage,
partial install and unknown ownership cases. The static contract
checks apply gates and rollback/retention fences. It does not inject
failures into a real privileged install or systemd manager.

Local evidence (2026-12-11, develop/v1, HEAD
057479eff7e7ea28b4b296a8aaceec6dc5a7a5e5, moving dirty tree):
Git Bash 5.3.15 on Windows, Node 24.19.0. The initial complete dry-run
suite passed 17/17 with zero failures or skips (exit 0, 245.733 s).
After additional UID/GID alias rejection, configuration-only backup
confirmation and native filesystem checks, the three final bash -n
checks passed (exit 0 each). The affected focused suite passed 6/6,
zero failures or skips (exit 0, 86.945 s):

    & .tools/node/node-v24.19.0-win-x64/node.exe --test --test-concurrency=1 --test-name-pattern 'retained state|configuration-only|existing private|existing data without|shared UID|static apply contract' deploy/linux/setup-dry-run.test.mjs

The final file contains 19 top-level tests; the complete 19-test suite
was not rerun after those final changes. No native installation,
systemd mutation, user creation, actual service activation, dependency
fetch or package build was performed. The existing service file
remained SHA-256 254b635200625ea545202dbf169076884388f2caee1ec8f34dadddda4114da8a.

Remaining independent acceptance: A21 Windows native installation
(unrelated to Linux dry-run), A23 real Linux/systemd lifecycle,
A27 native UI and both languages, A29 independent clean-user
walkthrough. V1-18.3 disaster cases need actual backup/restore and
physical/process fault acceptance (A25/A26/A31); documentation and
synthetic evidence do not close those gates. Native account creation,
permissions, ACL and mount behavior, systemd state output, actual
failure rollback, native media, resource limits, log rotation, safe
agent enrollment and authenticated startup are not demonstrated here.
The actual release remains HOLD.
