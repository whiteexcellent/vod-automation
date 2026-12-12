package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/jobschema"
	"github.com/whiteexcellent/vod-automation/internal/resource"
	_ "modernc.org/sqlite"
)

// Copy only explicitly known databases under the application's exclusive lock.
// Rebuild every table into a clean file; copying a raw SQLite database into the
// archive could leak deleted rows, upload checkpoints or job error messages.
const reviewMessage = "Restored offline; reconcile before creating a replacement job."

var studioSchema = []string{
	`CREATE TABLE jobs (
		id TEXT PRIMARY KEY, kind TEXT NOT NULL, idem_key TEXT NOT NULL UNIQUE,
		payload TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('queued','running','succeeded','failed','canceled','needs_review','waiting_space')),
		progress INTEGER NOT NULL DEFAULT 0 CHECK(progress BETWEEN 0 AND 100),
		attempts INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '', result TEXT,
		created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
		cancel_requested INTEGER NOT NULL DEFAULT 0 CHECK(cancel_requested IN (0,1)),
		lease_token TEXT NOT NULL DEFAULT '', lease_until_ms INTEGER NOT NULL DEFAULT 0
	)`,
	"CREATE INDEX jobs_queue ON jobs(state,created_ms,id)",
	"CREATE INDEX jobs_lease ON jobs(state,lease_until_ms)",
	"CREATE TABLE settings (key TEXT PRIMARY KEY,value TEXT NOT NULL)",
	"CREATE TABLE channels (id TEXT PRIMARY KEY, platform TEXT NOT NULL, slug TEXT NOT NULL, created_ms INTEGER NOT NULL, UNIQUE(platform,slug))",
	"CREATE TABLE projects (id TEXT PRIMARY KEY,name TEXT NOT NULL,document TEXT NOT NULL,revision INTEGER NOT NULL DEFAULT 1,created_ms INTEGER NOT NULL,updated_ms INTEGER NOT NULL)",
	"CREATE TABLE assets (id TEXT PRIMARY KEY,name TEXT NOT NULL,filename TEXT NOT NULL UNIQUE,bytes INTEGER NOT NULL CHECK(bytes>0),sha256 TEXT NOT NULL,created_ms INTEGER NOT NULL)",
	"CREATE TABLE youtube_accounts (id TEXT PRIMARY KEY,label TEXT NOT NULL,channel_id TEXT NOT NULL UNIQUE,created_ms INTEGER NOT NULL)",
}

const workflowSchema = "CREATE TABLE workflows (id TEXT PRIMARY KEY,channel TEXT NOT NULL,source_id TEXT NOT NULL,spec TEXT NOT NULL,download_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),upload_job_id TEXT UNIQUE REFERENCES jobs(id),canceled INTEGER NOT NULL DEFAULT 0 CHECK(canceled IN (0,1)),error TEXT NOT NULL DEFAULT '',created_ms INTEGER NOT NULL,updated_ms INTEGER NOT NULL,UNIQUE(channel,source_id))"
const workflowIndex = "CREATE INDEX workflows_pending ON workflows(canceled,upload_job_id,created_ms,id)"

var chatSchema = []string{
	"CREATE TABLE IF NOT EXISTS messages(channel TEXT NOT NULL,message_id TEXT NOT NULL,event_id TEXT UNIQUE,user_id TEXT NOT NULL,username TEXT NOT NULL,content TEXT NOT NULL,ts_ms INTEGER NOT NULL,color TEXT NOT NULL,badges TEXT,emotes TEXT,source TEXT NOT NULL,PRIMARY KEY(channel,message_id))",
	"CREATE INDEX IF NOT EXISTS messages_time ON messages(channel,ts_ms,message_id)",
	"CREATE TABLE IF NOT EXISTS chat_events(event_id TEXT PRIMARY KEY,channel TEXT NOT NULL,message_id TEXT NOT NULL)",
	"CREATE TABLE IF NOT EXISTS streams(channel TEXT NOT NULL,broadcaster_id TEXT NOT NULL,title TEXT NOT NULL,start_ms INTEGER NOT NULL,end_ms INTEGER,end_source TEXT NOT NULL DEFAULT '',observed_ms INTEGER NOT NULL,PRIMARY KEY(channel,start_ms))",
	"CREATE INDEX IF NOT EXISTS streams_latest ON streams(channel,start_ms DESC)",
	"CREATE TABLE IF NOT EXISTS stream_events(event_id TEXT PRIMARY KEY)",
}
var chatEvidenceSchema = []string{
	"CREATE TABLE IF NOT EXISTS stream_event_evidence(event_id TEXT PRIMARY KEY,fingerprint TEXT NOT NULL,channel TEXT NOT NULL,broadcaster_id TEXT NOT NULL,start_ms INTEGER NOT NULL,start_at TEXT NOT NULL,end_at TEXT NOT NULL)",
	"CREATE INDEX IF NOT EXISTS stream_evidence_interval ON stream_event_evidence(channel,start_ms,end_at)",
	"CREATE TABLE IF NOT EXISTS stream_lifecycle_conflicts(channel TEXT NOT NULL,start_ms INTEGER NOT NULL,PRIMARY KEY(channel,start_ms))",
}

type Redactions struct {
	Jobs                     int64  `json:"jobs_sanitized"`
	NeedsReview              int64  `json:"jobs_needs_review"`
	Accounts                 int64  `json:"youtube_accounts_omitted"`
	Workflows                int64  `json:"workflows_omitted"`
	Settings                 int64  `json:"other_settings_omitted"`
	ResourceBudgetVersion    int    `json:"resource_budget_schema,omitempty"`
	ResourceBudgetChunks     int64  `json:"resource_budget_chunks,omitempty"`
	ResourceBudgetContinuity string `json:"resource_budget_continuity,omitempty"`
}

const portableLeaseFingerprint = "0000000000000000000000000000000000000000000000000000000000000000"

func validBudgetRedactions(r Redactions) bool {
	return (r.ResourceBudgetVersion == 0 && r.ResourceBudgetChunks == 0 && r.ResourceBudgetContinuity == "") ||
		(r.ResourceBudgetVersion == jobs.ResourceBudgetSchemaVersion && r.ResourceBudgetChunks >= 0 && r.ResourceBudgetChunks <= jobs.MaxResourceBudgetRows && r.ResourceBudgetContinuity == jobs.ResourceBudgetRestoreUnverified)
}

type budgetQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func budgetSchemaPresent(ctx context.Context, q budgetQueryer, schema string) (bool, error) {
	var n int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM `+schema+`.sqlite_schema WHERE
		(type='table' AND name IN ('resource_budget_meta','resource_budget_chunks')) OR
		(type='index' AND name IN ('resource_budget_settled','resource_budget_open'))`).Scan(&n); err != nil || (n != 0 && n != 4) {
		return false, ErrDatabase
	}
	return n == 4, nil
}

func budgetRestoreMarker(ctx context.Context, q budgetQueryer, schema string) (string, error) {
	var marker string
	err := q.QueryRowContext(ctx, `SELECT CASE value WHEN ? THEN ? WHEN ? THEN ? ELSE 'invalid' END FROM `+schema+`.settings WHERE key=?`,
		jobs.ResourceBudgetRestoreUnverified, jobs.ResourceBudgetRestoreUnverified, jobs.ResourceBudgetRestoreNewEpoch, jobs.ResourceBudgetRestoreNewEpoch, jobs.ResourceBudgetRestoreKey).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil || marker == "invalid" {
		return "", ErrDatabase
	}
	return marker, nil
}

// Reuse the exact independent ledger DDL rather than maintaining another
// copy that could diverge from the production migration. No coverage starts.
func createSchemaWithBudget(ctx context.Context, db *sql.DB, studio bool, version int, present bool) error {
	if err := createSchema(ctx, db, studio, version); err != nil {
		return err
	}
	if !present {
		return nil
	}
	if !studio || version != 5 {
		return ErrDatabase
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return ErrDatabase
	}
	defer tx.Rollback()
	if err = jobs.MigrateResourceBudgetV1(ctx, tx); err != nil {
		return ErrDatabase
	}
	if err = tx.Commit(); err != nil {
		return ErrDatabase
	}
	return nil
}

// Validate bounded metadata against the actual rows. The historical coverage
// start may precede a gap, or follow older rows after an explicit new epoch;
// only the restore marker determines whether it is trusted for admission.
func validateBudgetRows(ctx context.Context, q budgetQueryer, schema string, portable bool) (int64, error) {
	marker, err := budgetRestoreMarker(ctx, q, schema)
	if err != nil || (portable && marker != jobs.ResourceBudgetRestoreUnverified) {
		return 0, ErrDatabase
	}
	var version int
	var start sql.NullInt64
	var last, recorded, actual int64
	if q.QueryRowContext(ctx, `SELECT version,coverage_started_ms,last_observed_ms,row_count,
		(SELECT count(*) FROM `+schema+`.resource_budget_chunks) FROM `+schema+`.resource_budget_meta WHERE id=1`).Scan(&version, &start, &last, &recorded, &actual) != nil ||
		version != jobs.ResourceBudgetSchemaVersion || last < 0 || recorded < 0 || recorded > jobs.MaxResourceBudgetRows || recorded != actual ||
		(start.Valid && (start.Int64 < 0 || start.Int64 > last)) || (!start.Valid && (last != 0 || recorded != 0 || marker == jobs.ResourceBudgetRestoreNewEpoch)) {
		return 0, ErrDatabase
	}
	var bad int64
	if q.QueryRowContext(ctx, `SELECT count(*) FROM `+schema+`.resource_budget_chunks WHERE reserved_ms>? OR settled_ms>?`, last, last).Scan(&bad) != nil || bad != 0 {
		return 0, ErrDatabase
	}
	if portable {
		if q.QueryRowContext(ctx, `SELECT count(*) FROM `+schema+`.resource_budget_chunks WHERE channel_id<>'' OR lease_fingerprint<>?`, portableLeaseFingerprint).Scan(&bad) != nil || bad != 0 {
			return 0, ErrDatabase
		}
	}
	return recorded, nil
}

type assetRecord struct {
	ID, Name, Filename, SHA256 string
	Bytes                      int64
}

func cleanProfile(raw string) (string, error) {
	// Persist the complete portable settings, never the local revision or
	// data identity. Shared strict decoding also accepts the original profile
	// shape; zero-valued nested fields remain omitted in its canonical JSON.
	p, err := resource.DecodeSettings([]byte(raw))
	if err != nil {
		return "", ErrDatabase
	}
	out, err := json.Marshal(p)
	if err != nil {
		return "", ErrDatabase
	}
	return string(out), nil
}

func dbURI(path, mode string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: "mode=" + mode}
	if mode == "ro" {
		u.RawQuery += "&immutable=1"
	}
	return u.String()
}
func openDB(ctx context.Context, path string, readOnly bool) (*sql.DB, error) {
	dsn := filepath.ToSlash(path)
	if readOnly {
		dsn = dbURI(path, "ro")
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, ErrDatabase
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	for _, q := range []string{"PRAGMA trusted_schema=OFF", "PRAGMA busy_timeout=5000", "PRAGMA cache_size=-4096", "PRAGMA temp_store=FILE"} {
		if _, err = db.ExecContext(ctx, q); err != nil {
			db.Close()
			return nil, ErrDatabase
		}
	}
	if readOnly {
		if _, err = db.ExecContext(ctx, "PRAGMA query_only=ON"); err != nil {
			db.Close()
			return nil, ErrDatabase
		}
	}
	return db, nil
}

func createSchema(ctx context.Context, db *sql.DB, studio bool, version int) error {
	queries := chatSchema
	if studio {
		if version < 2 || version > 5 {
			return ErrDatabase
		}
		queries = append([]string{}, studioSchema...)
		if version >= 3 {
			queries = append(queries, workflowSchema, workflowIndex)
		}
		if version >= 4 {
			queries = append(queries, jobschema.AddPriority, jobschema.AddNotBefore, jobschema.DispatchIndex, jobschema.HistoryIndex)
		}
		if version >= 5 {
			queries = append(queries, jobschema.JobDependencies, jobschema.DependencyReverseIndex, jobschema.KickChannelTracking, jobschema.AddRetryNotBefore, jobschema.DropDispatchIndex, jobschema.RetryDispatchIndex, jobschema.AddJobChannelID, jobschema.ChannelQueueIndex)
		}
		queries = append(queries, fmt.Sprintf("PRAGMA user_version=%d", version))
	} else {
		if version < 0 || version > 1 {
			return ErrDatabase
		}
		if version == 1 {
			queries = append(append([]string{}, chatSchema...), chatEvidenceSchema...)
			queries = append(queries, "PRAGMA user_version=1")
		}
	}
	for _, q := range queries {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return ErrDatabase
		}
	}
	return nil
}

// SQLite's stored DDL strips IF NOT EXISTS and can retain formatting.
// Ignore whitespace only outside quoted literals/identifiers.
func normalizedDDL(s string) string {
	// Preserve boundaries between word tokens (INTEGER NOT NULL must not
	// compare equal to INTEGERNOTNULL), and the exact text inside literals.
	var tokens []string
	word := func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
	}
	for i := 0; i < len(s); {
		c := s[i]
		if c == ' ' || c == '\r' || c == '\n' || c == '\t' {
			i++
			continue
		}
		start := i
		i++
		switch {
		case word(c):
			for i < len(s) && word(s[i]) {
				i++
			}
		case c == '\'' || c == '"' || c == '`':
			for i < len(s) {
				if s[i] == c {
					i++
					if i < len(s) && s[i] == c {
						i++
						continue
					}
					break
				}
				i++
			}
		}
		tokens = append(tokens, s[start:i])
	}
	return strings.Join(tokens, "\x00")
}

type schemaObject struct{ Kind, Name, Table, DDL string }

func schemaObjects(ctx context.Context, db *sql.DB, schema string) ([]schemaObject, error) {
	var count, bad int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*),coalesce(SUM(CASE WHEN length(name)>128 OR length(tbl_name)>128 OR length(sql)>32768 THEN 1 ELSE 0 END),0) FROM "+schema+".sqlite_schema").Scan(&count, &bad); err != nil || count > 64 || bad != 0 {
		return nil, ErrDatabase
	}
	rows, err := db.QueryContext(ctx, "SELECT type,name,tbl_name,coalesce(sql,'') FROM "+schema+".sqlite_schema ORDER BY name,type")
	if err != nil {
		return nil, ErrDatabase
	}
	defer rows.Close()
	var out []schemaObject
	for rows.Next() {
		var v schemaObject
		if rows.Scan(&v.Kind, &v.Name, &v.Table, &v.DDL) != nil {
			return nil, ErrDatabase
		}
		v.DDL = normalizedDDL(v.DDL)
		out = append(out, v)
	}
	if rows.Err() != nil {
		return nil, ErrDatabase
	}
	return out, nil
}
func equalSchemas(a, b []schemaObject) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
func checkIntegrity(ctx context.Context, db *sql.DB, schema string) error {
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA "+schema+".integrity_check(1)").Scan(&result); err != nil || result != "ok" {
		return ErrDatabase
	}
	// SQLite integrity_check does not validate foreign key references. Reject
	// inconsistent source catalogs and restored databases before publication.
	return checkForeignKeys(ctx, db, schema)
}
func copyDBFile(ctx context.Context, source, dest string, optional bool) (bool, error) {
	f, err := openRegular(source)
	if errors.Is(err, os.ErrNotExist) && optional {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() > maxDBBytes || st.Size() < 0 {
		return false, ErrLimit
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return false, err
	}
	defer out.Close()
	n, err := io.CopyBuffer(out, contextReader{ctx, io.LimitReader(f, st.Size()+1)}, make([]byte, bufferSize))
	if err != nil {
		return false, err
	}
	if n != st.Size() {
		return false, ErrIntegrity
	}
	// A changing source is not a coherent offline snapshot, even if the
	// number of bytes copied happens to match. The source lock is the primary
	// fence; this also catches accidental concurrent noncooperative changes.
	after, err := f.Stat()
	if err != nil || !os.SameFile(st, after) || after.Size() != st.Size() || !after.ModTime().Equal(st.ModTime()) {
		return false, ErrIntegrity
	}
	current, err := os.Lstat(source)
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(st, current) {
		return false, ErrIntegrity
	}
	if err = ctx.Err(); err != nil {
		return false, err
	}
	if err = out.Close(); err != nil {
		return false, err
	}
	return true, nil
}

type snapshotIdentity struct {
	expected    string
	observed    string
	verifiedZIP [32]byte
}

func snapshotDB(ctx context.Context, sourceDir, scratch, dest, name string, studio bool, identity *snapshotIdentity) (bool, Redactions, error) {
	var red Redactions
	rawDir, err := os.MkdirTemp(scratch, "raw-")
	if err != nil {
		return false, red, err
	}
	defer os.RemoveAll(rawDir)
	raw := filepath.Join(rawDir, name)
	present, err := copyDBFile(ctx, filepath.Join(sourceDir, name), raw, !studio)
	if err != nil {
		return false, red, err
	}
	// A private copy includes the durable WAL or rollback journal. The source
	// SHM is deliberately omitted; SQLite rebuilds it only in scratch.
	for _, suffix := range []string{"-wal", "-journal", "-shm"} {
		src := filepath.Join(sourceDir, name+suffix)
		if suffix == "-shm" {
			f, e := openRegular(src)
			if e == nil {
				f.Close()
				if !present {
					return false, red, ErrDatabase
				}
			} else if !errors.Is(e, os.ErrNotExist) {
				return false, red, e
			}
			continue
		}
		copied, e := copyDBFile(ctx, src, raw+suffix, true)
		if e != nil {
			return false, red, e
		}
		if copied && !present {
			return false, red, ErrDatabase
		}
	}
	if !present {
		return false, red, nil
	}
	// Ensure the raw copy is a genuine existing SQLite file. ATTACH may
	// recover a hot journal, but it can only write to the private copy.
	st, err := os.Stat(raw)
	if err != nil || st.Size() < 100 {
		return false, red, ErrDatabase
	}
	db, err := openDB(ctx, dest, false)
	if err != nil {
		return false, red, err
	}
	defer db.Close()
	if _, err = db.ExecContext(ctx, "PRAGMA journal_mode=DELETE"); err != nil {
		return false, red, ErrDatabase
	}
	if _, err = db.ExecContext(ctx, "ATTACH DATABASE ? AS original", filepath.ToSlash(raw)); err != nil {
		return false, red, ErrDatabase
	}
	var version int
	if err = db.QueryRowContext(ctx, "PRAGMA original.user_version").Scan(&version); err != nil {
		return false, red, ErrDatabase
	}
	withBudget := false
	if studio {
		withBudget, err = budgetSchemaPresent(ctx, db, "original")
		if err != nil {
			return false, red, err
		}
	}
	if err = createSchemaWithBudget(ctx, db, studio, version, withBudget); err != nil {
		return false, red, err
	}
	expected, err := schemaObjects(ctx, db, "main")
	if err != nil {
		return false, red, err
	}
	actual, err := schemaObjects(ctx, db, "original")
	if err != nil || !equalSchemas(expected, actual) {
		return false, red, ErrDatabase
	}
	if err = checkIntegrity(ctx, db, "original"); err != nil {
		return false, red, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, red, ErrDatabase
	}
	defer tx.Rollback()
	var observed string
	if identity != nil {
		// Read identity from the same recovered private original snapshot as
		// the sanitized tables, never from a separate live database read.
		if !studio || identity.expected == "" || tx.QueryRowContext(ctx, "SELECT value FROM original.settings WHERE key='data_id_v1' AND typeof(value)='text' AND length(CAST(value AS BLOB))=32").Scan(&observed) != nil || observed != identity.expected {
			return false, red, ErrSourceIdentity
		}
	}
	exec := func(q string, args ...any) error {
		if _, e := tx.ExecContext(ctx, q, args...); e != nil {
			return ErrDatabase
		}
		return nil
	}
	if studio {
		if e := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM original.jobs").Scan(&red.Jobs); e != nil {
			return false, red, ErrDatabase
		}
		if e := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM original.jobs WHERE state IN ('queued','running','waiting_space','needs_review')").Scan(&red.NeedsReview); e != nil {
			return false, red, ErrDatabase
		}
		if e := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM original.youtube_accounts").Scan(&red.Accounts); e != nil {
			return false, red, ErrDatabase
		}
		if e := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM original.settings WHERE key NOT IN ('paused','resource_profile_v1')").Scan(&red.Settings); e != nil {
			return false, red, ErrDatabase
		}
		if withBudget {
			count, e := validateBudgetRows(ctx, tx, "original", false)
			if e != nil {
				return false, red, e
			}
			// Drop the initial empty metadata row created by the shared DDL;
			// the private destination retains all historical accounting facts.
			for _, q := range []string{
				"DELETE FROM resource_budget_meta WHERE id=1",
				"INSERT INTO resource_budget_meta SELECT id,version,coverage_started_ms,last_observed_ms,row_count FROM original.resource_budget_meta",
			} {
				if e = exec(q); e != nil {
					return false, red, e
				}
			}
			if e = exec(`INSERT INTO resource_budget_chunks(operation_id,job_id,channel_id,attempt,lease_fingerprint,policy_fingerprint,direction,requested_bytes,granted_bytes,rate,reserved_ms,deadline_ms,settled_ms,actual_bytes)
				SELECT operation_id,job_id,'',attempt,?,policy_fingerprint,direction,requested_bytes,granted_bytes,rate,reserved_ms,deadline_ms,settled_ms,actual_bytes FROM original.resource_budget_chunks`, portableLeaseFingerprint); e != nil {
				return false, red, e
			}
			if e = exec(`INSERT INTO settings(key,value) VALUES(?,?)`, jobs.ResourceBudgetRestoreKey, jobs.ResourceBudgetRestoreUnverified); e != nil {
				return false, red, e
			}
			red.ResourceBudgetVersion, red.ResourceBudgetChunks, red.ResourceBudgetContinuity = jobs.ResourceBudgetSchemaVersion, count, jobs.ResourceBudgetRestoreUnverified
		} else {
			marker, e := budgetRestoreMarker(ctx, tx, "original")
			if e != nil || marker != "" {
				return false, red, ErrDatabase
			}
		}
		if version >= 3 {
			if e := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM original.workflows").Scan(&red.Workflows); e != nil {
				return false, red, ErrDatabase
			}
		}
		var bad int
		if e := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM original.jobs WHERE length(id)!=32 OR id GLOB '*[^0-9a-f]*'").Scan(&bad); e != nil || bad != 0 {
			return false, red, ErrDatabase
		}
		for _, q := range []string{
			"INSERT INTO channels SELECT id,platform,slug,created_ms FROM original.channels",
			"INSERT INTO projects SELECT id,name,document,revision,created_ms,updated_ms FROM original.projects",
			"INSERT INTO assets SELECT id,name,filename,bytes,sha256,created_ms FROM original.assets",
			"INSERT INTO settings(key,value) VALUES('paused','1')",
		} {
			if e := exec(q); e != nil {
				return false, red, e
			}
		}
		// No raw payload, result, error, lease, or original idempotency key
		// enters the fresh DB, even for terminal jobs.
		scheduleColumns := ""
		if version >= 4 {
			scheduleColumns = ",priority,not_before_ms"
		}
		if version >= 5 {
			// Retain the audit timestamp; all nonterminal jobs are sanitized to
			// review-only and the operational dependency graph is omitted.
			scheduleColumns += ",retry_not_before_ms"
		}
		if e := exec(`INSERT INTO jobs(id,kind,idem_key,payload,state,progress,attempts,error,result,created_ms,updated_ms,cancel_requested,lease_token,lease_until_ms`+scheduleColumns+`)
			SELECT id, CASE WHEN kind IN ('media_probe','media_verify_import','media_export','media_proxy','media_download','media_hls_download','chat_overlay','youtube_upload','youtube_metadata','youtube_thumbnail','youtube_playlist_add','composition_export','multitrack_export','multitrack_preview','multitrack_full_export','channel_archive') THEN kind ELSE 'restored_unknown' END,
			'restored:'||id,'{}',CASE WHEN state IN ('queued','running','waiting_space','needs_review') THEN 'needs_review' ELSE state END,
			progress,attempts,CASE WHEN state IN ('queued','running','waiting_space','needs_review') THEN ? ELSE '' END,NULL,created_ms,updated_ms,0,'',0`+scheduleColumns+` FROM original.jobs`, reviewMessage); e != nil {
			return false, red, e
		}
		var profileRaw string
		e := tx.QueryRowContext(ctx, "SELECT value FROM original.settings WHERE key='resource_profile_v1' AND length(CAST(value AS BLOB))<=?", resource.MaxSettingsJSONBytes).Scan(&profileRaw)
		if e == nil {
			clean, e := cleanProfile(profileRaw)
			if e != nil {
				return false, red, e
			}
			if e = exec("INSERT INTO settings(key,value) VALUES('resource_profile_v1',?)", clean); e != nil {
				return false, red, e
			}
		} else if errors.Is(e, sql.ErrNoRows) {
			var count int
			if tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM original.settings WHERE key='resource_profile_v1'").Scan(&count) != nil || count != 0 {
				return false, red, ErrDatabase
			}
		} else {
			return false, red, ErrDatabase
		}
		retained, e := copyCoverSettings(ctx, tx)
		if e != nil || retained > red.Settings {
			return false, red, ErrDatabase
		}
		red.Settings -= retained
	} else {
		for _, q := range []string{
			"INSERT INTO messages SELECT channel,message_id,event_id,user_id,username,content,ts_ms,color,badges,emotes,source FROM original.messages",
			"INSERT INTO chat_events SELECT event_id,channel,message_id FROM original.chat_events",
			"INSERT INTO streams SELECT channel,broadcaster_id,title,start_ms,end_ms,end_source,observed_ms FROM original.streams",
			"INSERT INTO stream_events SELECT event_id FROM original.stream_events",
		} {
			if e := exec(q); e != nil {
				return false, red, e
			}
		}
		if version >= 1 {
			for _, q := range []string{
				"INSERT INTO stream_event_evidence SELECT event_id,fingerprint,channel,broadcaster_id,start_ms,start_at,end_at FROM original.stream_event_evidence",
				"INSERT INTO stream_lifecycle_conflicts SELECT channel,start_ms FROM original.stream_lifecycle_conflicts",
			} {
				if e := exec(q); e != nil {
					return false, red, e
				}
			}
			if e := verifyChatEvidence(ctx, tx); e != nil {
				return false, red, e
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return false, red, ErrDatabase
	}
	if err = checkIntegrity(ctx, db, "main"); err != nil {
		return false, red, err
	}
	if _, err = db.ExecContext(ctx, "DETACH DATABASE original"); err != nil {
		return false, red, ErrDatabase
	}
	if err = db.Close(); err != nil {
		return false, red, ErrDatabase
	}
	if err = os.RemoveAll(rawDir); err != nil {
		return false, red, err
	}
	if identity != nil {
		identity.observed = observed
	}
	return true, red, nil
}

func verifyDB(ctx context.Context, path string, studio bool, red Redactions) ([]assetRecord, error) {
	f, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	header := make([]byte, 100)
	_, readErr := io.ReadFull(f, header)
	st, statErr := f.Stat()
	f.Close()
	if readErr != nil || statErr != nil || string(header[:16]) != "SQLite format 3\x00" || header[18] != 1 || header[19] != 1 {
		return nil, ErrDatabase
	}
	db, err := openDB(ctx, path, true)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var pages, pageSize int64
	if db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages) != nil || db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize) != nil || pages < 1 || pageSize < 512 || pageSize > 65536 || pages > maxDBBytes/pageSize || pages*pageSize != st.Size() {
		return nil, ErrDatabase
	}
	var version int
	if err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return nil, ErrDatabase
	}
	expectedDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, ErrDatabase
	}
	expectedDB.SetMaxOpenConns(1)
	defer expectedDB.Close()
	if !validBudgetRedactions(red) || (!studio && red.ResourceBudgetVersion != 0) {
		return nil, ErrDatabase
	}
	if err = createSchemaWithBudget(ctx, expectedDB, studio, version, red.ResourceBudgetVersion != 0); err != nil {
		return nil, err
	}
	expected, err := schemaObjects(ctx, expectedDB, "main")
	if err != nil {
		return nil, err
	}
	actual, err := schemaObjects(ctx, db, "main")
	if err != nil || !equalSchemas(expected, actual) {
		return nil, ErrDatabase
	}
	if err = checkIntegrity(ctx, db, "main"); err != nil {
		return nil, err
	}
	var free int
	if err = db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&free); err != nil || free != 0 {
		return nil, ErrDatabase
	}
	if !studio {
		if version >= 1 {
			if e := verifyChatEvidence(ctx, db); e != nil {
				return nil, e
			}
		}
		return nil, nil
	}
	var count int64
	for _, q := range []string{
		"SELECT COUNT(*) FROM youtube_accounts",
		"SELECT COUNT(*) FROM settings WHERE key NOT IN ('paused','resource_profile_v1','" + jobs.ResourceBudgetRestoreKey + "') AND NOT " + coverSettingsPredicate,
		"SELECT COUNT(*) FROM jobs WHERE state IN ('queued','running','waiting_space') OR payload!='{}' OR result IS NOT NULL OR lease_token!='' OR lease_until_ms!=0 OR cancel_requested!=0 OR idem_key!='restored:'||id OR length(id)!=32 OR id GLOB '*[^0-9a-f]*' OR kind NOT IN ('media_probe','media_verify_import','media_export','media_proxy','media_download','media_hls_download','chat_overlay','youtube_upload','youtube_metadata','youtube_thumbnail','youtube_playlist_add','composition_export','multitrack_export','multitrack_preview','multitrack_full_export','channel_archive','restored_unknown')",
	} {
		if db.QueryRowContext(ctx, q).Scan(&count) != nil || count != 0 {
			return nil, ErrDatabase
		}
	}
	if version >= 3 {
		if db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workflows").Scan(&count) != nil || count != 0 {
			return nil, ErrDatabase
		}
	}
	if version >= 5 {
		for _, q := range []string{"SELECT COUNT(*) FROM job_dependencies", "SELECT COUNT(*) FROM kick_channel_tracking", "SELECT COUNT(*) FROM jobs WHERE channel_id IS NOT NULL"} {
			if db.QueryRowContext(ctx, q).Scan(&count) != nil || count != 0 {
				return nil, ErrDatabase
			}
		}
	}
	if version == 2 && red.Workflows != 0 {
		return nil, ErrDatabase
	}
	if red.ResourceBudgetVersion != 0 {
		count, e := validateBudgetRows(ctx, db, "main", true)
		if e != nil || count != red.ResourceBudgetChunks {
			return nil, ErrDatabase
		}
	} else {
		marker, e := budgetRestoreMarker(ctx, db, "main")
		if e != nil || marker != "" {
			return nil, ErrDatabase
		}
	}
	if db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE (state='needs_review' AND error!=?) OR (state!='needs_review' AND error!='')", reviewMessage).Scan(&count) != nil || count != 0 {
		return nil, ErrDatabase
	}
	if db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs").Scan(&count) != nil || count != red.Jobs {
		return nil, ErrDatabase
	}
	if db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE state='needs_review'").Scan(&count) != nil || count != red.NeedsReview {
		return nil, ErrDatabase
	}
	var paused string
	if db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='paused'").Scan(&paused) != nil || paused != "1" {
		return nil, ErrDatabase
	}
	var raw string
	e := db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='resource_profile_v1' AND length(CAST(value AS BLOB))<=?", resource.MaxSettingsJSONBytes).Scan(&raw)
	if e == nil {
		clean, e := cleanProfile(raw)
		if e != nil || raw != clean {
			return nil, ErrDatabase
		}
	} else if errors.Is(e, sql.ErrNoRows) {
		if db.QueryRowContext(ctx, "SELECT COUNT(*) FROM settings WHERE key='resource_profile_v1'").Scan(&count) != nil || count != 0 {
			return nil, ErrDatabase
		}
	} else {
		return nil, ErrDatabase
	}
	if _, e := walkCoverSettings(ctx, db, "main", nil); e != nil {
		return nil, e
	}
	if db.QueryRowContext(ctx, "SELECT COUNT(*) FROM assets").Scan(&count) != nil || count > maxAssets {
		return nil, ErrLimit
	}
	if db.QueryRowContext(ctx, "SELECT COUNT(*) FROM assets WHERE length(id)!=32 OR length(filename)>40 OR length(sha256)!=64 OR length(name)>200").Scan(&count) != nil || count != 0 {
		return nil, ErrDatabase
	}
	rows, err := db.QueryContext(ctx, "SELECT id,name,filename,sha256,bytes FROM assets ORDER BY filename")
	if err != nil {
		return nil, ErrDatabase
	}
	defer rows.Close()
	var assets []assetRecord
	for rows.Next() {
		var a assetRecord
		if rows.Scan(&a.ID, &a.Name, &a.Filename, &a.SHA256, &a.Bytes) != nil || !canonicalMedia(a.Filename) || a.Filename[:32] != a.ID || !hexDigest(a.SHA256) || a.Bytes < 1 || a.Bytes > maxMediaBytes {
			return nil, ErrDatabase
		}
		assets = append(assets, a)
	}
	if rows.Err() != nil {
		return nil, ErrDatabase
	}
	return assets, nil
}

// Evidence is local observational data, not a credential or an upload grant.
// Keep conflict markers even for an interval without a current stream row.
func verifyChatEvidence(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	var invalid int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM stream_event_evidence e WHERE length(e.event_id) NOT BETWEEN 1 AND 128
	OR length(e.fingerprint)<>64 OR e.fingerprint GLOB '*[^0-9a-f]*'
	OR length(e.channel) NOT BETWEEN 1 AND 25 OR e.channel GLOB '*[^a-z0-9_-]*'
	OR length(e.broadcaster_id) NOT BETWEEN 1 AND 19 OR e.broadcaster_id GLOB '*[^0-9]*' OR substr(e.broadcaster_id,1,1)='0'
	OR e.start_ms<=0 OR length(e.start_at) NOT BETWEEN 20 AND 35 OR length(e.end_at)>35
	OR NOT EXISTS(SELECT 1 FROM stream_events s WHERE s.event_id=e.event_id)`).Scan(&invalid)
	if err != nil || invalid != 0 {
		return ErrDatabase
	}
	err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM stream_lifecycle_conflicts WHERE length(channel) NOT BETWEEN 1 AND 25 OR channel GLOB '*[^a-z0-9_-]*' OR start_ms<=0`).Scan(&invalid)
	if err != nil || invalid != 0 {
		return ErrDatabase
	}
	return nil
}
