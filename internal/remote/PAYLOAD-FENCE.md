# Remote payload revision fence

Every job returned by the coordinator includes `payload_sha256`, the SHA-256 of
the exact compact JSON payload. New jobs pin that digest in
`remote_payload_identity` in the same transaction that creates the job. An
explicit artifact authorization may pin an older job only while it is still
queued and before it has been claimed.

Heartbeat and finish requests must repeat the digest from the claimed job.
Artifact begin, append, seal and recovery requests are bound to the same digest;
append carries it in `X-Remote-Payload-SHA256`. The coordinator compares the
request digest, current payload, durable pin, lease owner and fence in its write
transaction. Heartbeat and finish also use the observed `updated_ms` and payload
in their update predicate. A changed payload cannot be made current by sending
a newly calculated digest.

The identity table is an additive migration in the existing coordinator
database. Existing rows are not bulk backfilled because their original payload
revision cannot be proven retrospectively. A pre-migration job that is still
queued may be pinned atomically at its first claim, before any worker can act on
it. A pre-migration active lease with no pin fails closed and expires into
review. A legacy terminal sealed record can still be inspected through the
read-only status API when it has the old result shape. It cannot be resumed,
reconciled as a new finish, or published without a durable pin. A new-format
result whose pin is missing is rejected.

The Core attaches the local `CheckUnaccountedTransfer` policy to remote enqueue,
claim and artifact receive paths. When full-local accounting is active, remote
download and HLS payload work is denied before a request body is read; metadata
probes remain claimable. The agent checks the same policy before starting a
download or recovering a resumable spool.

The coordinator identity, device sessions and sealed remote transfer ledger
live in the separate `remote.sqlite` database. Portable project backups do not
carry that database. Restoring a portable project therefore does not restore
remote identity or resumable-session continuity; restore reporting must state
that explicitly.
