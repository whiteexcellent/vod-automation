package jobschema

// Retry timing is independent of the operator's schedule: reprioritizing a
// job must not circumvent a provider's Retry-After deadline.
const AddRetryNotBefore = "ALTER TABLE jobs ADD COLUMN retry_not_before_ms INTEGER NOT NULL DEFAULT 0 CHECK(retry_not_before_ms BETWEEN 0 AND 253402300799999)"
const DropDispatchIndex = "DROP INDEX jobs_dispatch"
const RetryEligibility = "max(created_ms,not_before_ms,retry_not_before_ms)"
const RetryDispatchIndex = "CREATE INDEX jobs_dispatch ON jobs(priority," + RetryEligibility + ",created_ms,id) WHERE state='queued'"
