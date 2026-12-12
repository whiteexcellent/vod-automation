package jobschema

// JobDependencies stores immutable, directed prerequisites for local jobs.
const JobDependencies = `CREATE TABLE job_dependencies (
 job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
 prerequisite_id TEXT NOT NULL REFERENCES jobs(id),
 PRIMARY KEY(job_id,prerequisite_id),
 CHECK(job_id<>prerequisite_id))`

const DependencyReverseIndex = `CREATE INDEX job_dependencies_prerequisite ON job_dependencies(prerequisite_id,job_id)`

// Existing workflows already guarantee this dependency logically. Preserve
// their original child identities when upgrading.
const BackfillWorkflowDependencies = `INSERT INTO job_dependencies(job_id,prerequisite_id)
 SELECT upload_job_id,download_job_id FROM workflows WHERE upload_job_id IS NOT NULL`
