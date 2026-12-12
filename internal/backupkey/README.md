# Explicit local protected backup-key capability

This package is separate from OAuth credential stores. It supports Windows
current-user DPAPI and Linux user-scoped systemd encrypted credentials with a
host key (systemd 256 or later). Detection of the DPAPI DLL or the root-owned
systemd-creds executable/version is not evidence of an available protected key.
The Linux credential service must permit same-account encryption and decryption;
unsupported formats, access failures and other platforms fail closed. The
existing exact binary stdin pipe remains available for explicit manual recovery.

The trusted operator/launcher must independently know the installation ID,
existing data ID, exact schedule revision, source, destination, journal and key
reference. There is no native installed-application installation-ID broker or
automatic scheduler activation in this capability.

1. Retain an independently recoverable 32-byte CSPRNG key. A DPAPI record is
   not a portable recovery copy. No generation, key export or replacement
   command is provided.
2. Invoke `backup-schedule-key-reference --installation-id ID --data-id ID
   --key-stdin --confirm-recoverable-key` with a private binary pipe containing
   exactly the raw key and EOF. The returned public `bk1-` reference commits
   to the key and both identities. Never use passwords or low-entropy keys.
3. Explicitly initialize a schedule with that reference and the independently
   approved authority. Existing legacy arbitrary references remain pipe-only;
   no automatic conversion or reconfiguration occurs.
4. Invoke `backup-schedule-key-provision AUTHORITY --expected-sequence N
   --protected-key-dir NEW_PATH --key-stdin --confirm-recoverable-key --confirm`
   with the same key. The destination must be a new dedicated directory under
   a trusted existing local parent, outside source, archive and journal
   trees. The native directory and file checks require private ownership/ACL,
   local fixed NTFS on Windows or supported local Linux filesystems,
   canonical paths and a single-link file. Publication is
   no-replace; incomplete directories/records are preserved.
5. Invoke `backup-schedule-key-status AUTHORITY --expected-sequence N
   --protected-key-dir PATH` to check the exact protected record. The status
   distinguishes native library support from validated path/key availability;
   installed scheduler capability remains disabled.
6. With the same authority and exact journal sequence, explicit
   `backup-schedule-run`, `backup-schedule-reconcile` or bounded foreground
   `backup-schedule-watch` may use `--protected-key-dir PATH` instead of
   `--key-stdin`. Protected watch reloads and clears the key per due operation.
   No retries, key fallback, automatic reconciliation or retention deletion.

The Windows record is DPAPI protected with UI disabled and current-user scope.
Linux uses the host/user-scoped native authenticated format, with a fixed
root-owned executable, private binary pipes, no interactive authentication
and bounded output. A native encryption/decryption round trip is required
before publication. The credential name and encrypted payload are bound to
the same domain-separated entropy as DPAPI. This binds the approved installation/data/reference,
exact store, source, archive and journal paths, and backup mode. Policy-only
revision changes do not rotate the key. The journal and the operator-supplied
authority still fence every run; the source snapshot must prove the data ID.
This protects against accidental swapping and unauthenticated record edits,
not a compromised same-account or privileged process, malicious journal
rollback, physical disk replacement or inability to recover the external key.

Loss of the native record, Windows profile, Linux host key or OS account never silently creates a new
key. Inspect the journal before invoking another run. Explicitly supply the
original recovery key over the trusted pipe, or provision that exact same
committed key into a separately approved new directory. Existing incomplete
directories are not reused. A restored portable archive uses its original
raw recovery key; the restored data identity is distinct, so a new schedule
requires separately authorized provisioning. No key record is included in a
portable backup, and no actual OS service/task installation occurs.

## Installed opt-in lifecycle

After explicit manual provisioning above, stop Core through its normal
lifecycle and invoke:

```
vod-maintenance backup-installed-arm --binding-dir NEW_BINDING --installation-id ID --data-dir SOURCE --journal-dir JOURNAL --destination-dir DEST --protected-key-dir KEYDIR --data-id DATA_ID --revision N --mode catalog --key-ref bk1-REFERENCE --expected-sequence SEQ --confirm
vod-maintenance backup-installed-status --binding-dir BINDING --installation-id ID --data-dir SOURCE
vod-maintenance backup-installed-tick --binding-dir BINDING --installation-id ID --data-dir SOURCE --confirm
```

Use the same independently approved installation identifier on every invocation;
the immutable binding pins the actual maintenance executable directory, source
data identity, key and exact journal state. All installation, data, archive,
journal, key and binding directory trees must be separate; existing parents
must be trusted. Arming validates the native key and a private source database
snapshot. It does not register or activate any OS scheduler.

An administrator may separately create a Windows scheduled task using the
installed absolute maintenance executable and the exact tick arguments above.
Use the same OS account and loaded DPAPI profile as provisioning, limited
privileges, no parallel instances, no automatic restart-on-failure and a
bounded runtime; never include key bytes in task arguments or logs. The tray
can display read-only binding status using both `--backup-binding-dir` and
`--backup-installation-id`; it does not activate the task.

Linux ships inert `vod-automation-backup-template.service` and
`vod-automation-backup-template.timer` files. Only during separate explicit
administrator setup, copy to the corresponding systemd template names
`vod-automation-backup@.service` and `vod-automation-backup@.timer`. The
provided example uses the `vod-automation` service account, installed
`/opt/vod-automation` binaries, `/var/lib/vod-automation` source and
`/var/lib/vod-automation-backup/ID/installed` binding. Provision the protected
key with the same account, and place key, journal, binding and archive
directories as separate siblings under the approved private backup state tree.
Adjust the exact approved paths if the deployment differs; do not widen
filesystem access unnecessarily. Confirm native key access and unit behavior
on the target Linux host before separately enabling the timer. The template
checks due state every fifteen minutes, coalesces missed due intervals and
never stops Core. Linux native runtime and service activation have not been
verified by the Windows fixture run.

The installed tick durably records intent before key lookup and any archive
effect. A busy source/journal is deferred without an intent; verified archive
receipt and exact journal progression complete the intent. Key loss,
interrupted intent, uncertain publication, or changed journal prevents further
automatic execution. Status reports the local binding, not OS timer/task
activation or key availability. Do not delete or repair an incomplete binding:
disable the OS invocation, inspect the journal and archive with the explicit
manual recovery commands, and authorize a new separate binding only after
resolving the uncertainty. Never automatically replay or delete an archive.
The portable backup excludes remote coordinator state (remote.sqlite);
remote session identity/resume evidence is unavailable after restore.
