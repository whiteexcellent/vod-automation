package jobschema

// The nullable local registration ID is independent of provider names. A
// manual job need not belong to a channel.
const AddJobChannelID = "ALTER TABLE jobs ADD COLUMN channel_id TEXT REFERENCES channels(id)"
const ChannelQueueIndex = "CREATE INDEX jobs_channel_history ON jobs(channel_id,created_ms,id)"

// Older workflows stored the stable archive slug. Resolve it only against
// existing registrations, never infer ownership from a provider display name.
const BackfillDownloadChannel = `UPDATE jobs SET channel_id=(
 SELECT c.id FROM workflows w JOIN channels c ON c.platform='kick' AND c.slug=w.channel
 WHERE w.download_job_id=jobs.id)
 WHERE id IN (SELECT download_job_id FROM workflows)`
const BackfillUploadChannel = `UPDATE jobs SET channel_id=(
 SELECT d.channel_id FROM workflows w JOIN jobs d ON d.id=w.download_job_id
 WHERE w.upload_job_id=jobs.id)
 WHERE id IN (SELECT upload_job_id FROM workflows WHERE upload_job_id IS NOT NULL)`
