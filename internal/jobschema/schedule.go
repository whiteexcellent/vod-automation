// Package jobschema holds the SQLite definitions shared by Core migrations
// and the offline backup schema verifier.
package jobschema

const AddPriority = "ALTER TABLE jobs ADD COLUMN priority INTEGER NOT NULL DEFAULT 0 CHECK(priority IN (-1,0,1))"
const AddNotBefore = "ALTER TABLE jobs ADD COLUMN not_before_ms INTEGER NOT NULL DEFAULT 0 CHECK(not_before_ms BETWEEN 0 AND 253402300799999)"
const DispatchIndex = "CREATE INDEX jobs_dispatch ON jobs(priority,max(created_ms,not_before_ms),created_ms,id) WHERE state='queued'"
const HistoryIndex = "CREATE INDEX jobs_history ON jobs(created_ms,id)"
