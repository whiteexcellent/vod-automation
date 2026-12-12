# Linux server bundle

Development candidate 0.3.2-dev (numeric package 0.3.2). **HOLD for real
service activation, multi-host rollout, provider operations and public release.**
The current source has not yet passed final candidate acceptance. See the
repository's docs/SETUP.md for TR/EN instructions and docs/CAPABILITIES.md
for the capability matrix. Existing 0.3.0 artifacts are historical.

The server bundle contains Core, offline maintenance and Studio static assets.
It does not contain a Windows tray or native Wails executable. The management
API is loopback-only. A separate, explicitly configured TLS agent listener is
supported; it does not expose the management API. Linux credentials require
an explicitly provisioned private AES-GCM key file.

After source stabilization and explicit build authorization, build on Linux
amd64 with Go 1.27.5, Node 24.19.0 and npm 11.17.0:

    bash scripts/build-linux.sh 0.3.2

Unpack the resulting archive and verify its SHA-256 manifest. A local PC-profile
test can run without root using the explicit unauthenticated loopback policy:

    ./vod-core --listen 127.0.0.1:18765 --mode pc --admin-auth-legacy-local --data-dir "$HOME/.local/state/vod-automation-local-test" --web-dir "$PWD/web/dist"

Open http://127.0.0.1:18765 on the same machine. This PC-only policy has no admin
sessions or CSRF protection. Server/hybrid Core startup requires a pre-enrolled,
OS-verified verifier store via --admin-auth-required and --admin-auth-store;
there is no supported enrollment console yet, so the shipped systemd unit fails
closed until that store is provisioned and accepted. Install FFmpeg/FFprobe
using your OS package manager if media processing is required.

For a future separately authorized administrator-managed deployment, provision a dedicated
`vod-automation` system user/group and put the verified bundle at
`/opt/vod-automation`, owned by root and read-only to that service user. Put
`vod-automation.service` in `/etc/systemd/system/`. The unit uses
`StateDirectory=vod-automation vod-automation-admin-auth` to create writable
data and separate verifier directories for the service. The verifier directory
starts empty and Core deliberately refuses to start until a trusted enrollment
flow provisions a ready record. Then review the unit with
`systemd-analyze verify`. Service installation and activation are separate
acceptance steps, not part of local testing; do not enable or start the unit
while service deployment is HOLD. None of those privileged actions are
performed by the build script. Stop the service gracefully before
replacing the Core or migrating the database. Preserve and back up the state
directory; the application bundle never includes it.

The example service runs without ambient or bounding capabilities, under a
dedicated unprivileged account, with a private temporary directory, restricted
address families and kernel/system protections. `KillMode=mixed` sends the
initial SIGTERM to Core so it can cancel and reconcile its workers itself;
systemd retains a 45-second upper bound before forcibly cleaning up any
remaining service processes. A stop timeout requires recovery review. The
service definition assumes an amd64 Linux userspace and modern systemd;
its directives and actual cancellation behavior need native acceptance.

For login setup or OAuth on Windows, use the system browser rather than
embedded authentication. The Windows DPAPI secret store is not portable to
this Linux bundle; do not copy protected credential blobs between machines.

For Linux encrypted storage, create a private directory owned by the service
user (mode 0700). Run `./vod-core --generate-credential-key /absolute/private/key`
once as that user, and pass `--credential-key-file /absolute/private/key`
on subsequent starts. Never replace a key while encrypted records depend on it.
The key is not included in backups; a headless OAuth flow is not provided.

The shipped unit does not provision a credential key or configure an account.
For a future authorized service deployment, store a separately provisioned
key under the private state directory (for example
`/var/lib/vod-automation/credential.key`, owned by the service user, mode 0600)
and add the corresponding `--credential-key-file` argument to `ExecStart` in
the administrator-managed unit override. Keep the key outside exported backup
archives and the read-only application bundle. Do not put it under a home
directory, because the unit intentionally protects home directories.

Optional coordinator (blocked until authenticated admin setup is accepted): server/hybrid mode also needs a separately pre-enrolled verifier store and a client that logs in for management calls. The shipped tray and historical hybrid smoke do not implement that client. The TLS listener fragment below is therefore documentation only; do not start it until the verifier store and management client are provisioned:

`--remote-tls-listen 127.0.0.1:18766 --remote-cert CERT.pem --remote-key KEY.pem`.
Use a trusted certificate valid for the intended address. A different-machine
rollout is not accepted; do not publish the management port. The coordinator
and every hybrid agent also require separate pre-enrolled admin verifier stores
and authenticated management clients. The tray and historical
Remote-Hybrid-Smoke harness currently refuse this mode because the trusted
enrollment console and authenticated management UI/client are not available.
The agent uses `--mode hybrid --agent-origin https://COORDINATOR:18766`
with optional `--agent-ca CA.pem`, plus
`--admin-auth-required --admin-auth-store /absolute/pre-enrolled-admin-store`.
Use a separate data directory and verifier
store per Core process and the Linux credential key when applicable. Only
authorized probe/direct HTTPS/finite HLS jobs are dispatched. Results
reference agent-local assets, not transferred media. The package contains an
Only authorized probe/direct HTTPS/finite HLS jobs are dispatched. Results
reference agent-local assets, not transferred media. The package contains an
optional small-artifact protocol foundation (8 MiB/file, 32 MiB total logical
reservation), but `cmd/vod-core` passes `Config.Artifacts=nil` and Health
reports `remote_artifact_transfer.available=false`. The isolated package
tests opt in directly; there is no agent/UI/Core asset-library wiring or
end-to-end remote file transfer. No remote user login, distributed editing or
remote YouTube upload is provided yet.

Stop Core before running `vod-maintenance backup` or `restore`. Use absolute
paths and restore into a new directory. See `vod-maintenance --help`.
Archives are unencrypted; credentials, protected checkpoints, account records,
operational workflow/job payloads and results, leases and remote state are
excluded. Unknown/unregistered media is not copied. Restore pauses the queue
and marks unresolved work for review. No legacy data migration or automatic
signed update download/install/rollback is provided.
