# Linux secure credential files

This package is opt-in. It is independent of Core and the Windows DPAPI
implementation. It does not connect accounts, create directories, provision
keys implicitly, or fall back to plaintext or a different secret store.

## Provisioning and integration

Use a dedicated Linux service account and two stable private directories
(owned by that account, mode 0700), preferably one outside the media/state
backup tree for the master key. The configured key file must be a regular,
single-link, mode-0600 file owned by the running effective UID, with exactly
32 raw bytes. Hex, base64, passphrases and environment variables are not key
file formats. Never expose the bytes in a command line or log. Do not use
.legacy-local paths. The package rejects symbolic links in all path components
and unsafe writable ancestors; root/current-user-owned sticky ancestors such
as /tmp are allowed for isolated testing. A local Linux filesystem with
atomic rename and working file/directory fsync is required.

Only an explicitly invoked provisioning command should call
`GenerateKeyFile(path)`. It generates cryptographically random bytes,
uses an exclusive private temporary file and publishes it atomically using
Linux RENAME_NOREPLACE. It never replaces an existing key. If the filesystem
does not support this operation, generation fails closed. Never call this
function as part of app startup or a retry path.

Example API (paths are illustrative; create the two private directories first):

    store, err := securestore.Open(securestore.Config{
        KeyFile: "/var/lib/vod-keys/master.key",
        File:    "/var/lib/vod-state/secrets/account-123.bin",
        Account: "youtube/account-123/token",
    })
    // Handle err before use. No automatic creation of key or parent paths.
    // store.Load(ctx), store.Save(ctx, bytes), store.Delete(ctx).
    // Load returns securestore.ErrNoProtectedData only for a missing record.
    // The caller owns loaded plaintext; clear it as soon as practical.

For systemd, a documented equivalent to transient LoadCredential is to
provision a long-lived key in a separate private service-account-owned
directory (mode 0700, key mode 0600). Allow the service read access to that
directory and write access to its private state directory. A systemd
StateDirectory may host the encrypted records, provided its mode/ownership
satisfy these checks and the supplied path contains no symlinks.
Do not use DynamicUser if its state path contains a systemd-managed symlink
or the provisioned key cannot be reliably accessed under the current UID.
The package intentionally rejects direct 0400/read-only systemd credential
files; use the explicit protected key-file arrangement instead. No unit or
credential file is installed by this package.

## Format and operational limits

Records contain a version marker, a random 96-bit nonce, and AES-256-GCM
ciphertext with its authentication tag. Length-prefixed associated data binds
the exact canonical absolute record path and stable account/job identity.
Copying a record to a different path, using a different account, modifying
its bytes or substituting a different key fails authentication. This is not
protection against rollback to an older valid ciphertext at the same path.
The key is revalidated on each operation; no long-lived key is cached.

Plaintext is limited to 1–64 KiB; this is for credential/checkpoint blobs,
not media. Save verifies any prior ciphertext before replacement, writes
ciphertext only to an exclusive 0600 temporary file in the destination
directory, fsyncs it, renames atomically and fsyncs the directory. Delete
also requires successful authentication of an existing record. Corrupt or
foreign records are preserved for explicit operator reconciliation. If
ErrDurability is returned, the rename/unlink already occurred but persistence
after a crash is uncertain; read/reconcile before retrying external effects.

Operations are serialized per Store instance. A caller must serialize
separate instances/processes for the same file; no multi-writer CAS or
transaction across records is provided. Use stable account/job identities
and never reuse the same destination file for multiple identities. The
random-nonce construction must not exceed 2^32 encryptions per key; this
package targets low-volume credentials, not an unbounded message stream.
Key rotation, moving a record to another path, and backup recovery require
explicit migration. Losing the key loses access to its records. Protect the
key separately from ciphertext backups. This does not defend against root,
malicious code running under the same UID, or an already compromised host;
the application must avoid logging credentials and protect plaintext in
memory. Deletion is not guaranteed secure erasure of disk blocks/backups.
A crash may leave a private temporary file (ciphertext for Save, or a raw
new key for explicit key generation); do not copy such files into backups.

The storage backend is Linux-only. Other platforms return ErrUnsupported,
while crypto-format unit tests are cross-platform. No real credentials are
needed for testing.
