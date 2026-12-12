package jobschema

// KickChannelTracking preserves the registered channel as the archive key.
// A positive unique provider ID pins its identity across provider renames.
const KickChannelTracking = `CREATE TABLE kick_channel_tracking (
 channel_id TEXT PRIMARY KEY REFERENCES channels(id) ON DELETE CASCADE,
 broadcaster_id INTEGER UNIQUE CHECK(broadcaster_id>0),
 provider_slug TEXT NOT NULL DEFAULT '',
 checked_ms INTEGER NOT NULL DEFAULT 0,
 enabled INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
 collect_chat INTEGER NOT NULL DEFAULT 1 CHECK(collect_chat IN (0,1)))`
