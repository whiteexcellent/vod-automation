package kick

// Provider limitations checked against the official API documentation on
// 2026-12-12 (https://docs.kick.com/llms.txt). The public channels and
// livestreams APIs describe live observations. The public chat API supports
// sending/deleting messages; signed events deliver new messages, not a replay.
// A stream ending or a successful connection does not establish media or chat
// coverage. Revisit these reasons when the official provider contract changes.
const (
	VODDiscoveryUnavailableReason   = "No documented official Kick VOD listing or playback/download endpoint has been verified. A stream ending does not establish that a VOD exists. Supply an authorized media source."
	HistoricalChatUnavailableReason = "No documented official Kick historical chat read/replay endpoint has been verified. Signed chat webhooks only provide delivered events; missing intervals remain unknown. Import an authorized chat archive if available."
)
