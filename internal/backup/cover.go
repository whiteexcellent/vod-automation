package backup

import (
	"context"
	"database/sql"
	"strings"

	"github.com/whiteexcellent/vod-automation/internal/cover"
)

const coverSettingsPredicate = "(key GLOB 'cover_draft_v1:*' OR key GLOB 'cover_export_v1:*')"

type coverSettingsReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// Walk the portable allowlist in small batches. Every export must match an
// existing asset row and must not alias a job producer. The embedded draft
// and input manifest are historical snapshots, not claims of present input
// availability. Do not copy unvalidated arbitrary settings.
func walkCoverSettings(ctx context.Context, q coverSettingsReader, schema string, visit func(string, string) error) (int64, error) {
	if schema != "main" && schema != "original" {
		return 0, ErrDatabase
	}
	cursor := ""
	var count int64
	for {
		rows, err := q.QueryContext(ctx, `SELECT s.key,CASE WHEN length(CAST(s.value AS BLOB))<=? THEN s.value ELSE '' END,
			COALESCE(a.id,''),COALESCE(a.name,''),COALESCE(a.filename,''),COALESCE(a.sha256,''),COALESCE(a.bytes,0),COALESCE(j.id,'')
			FROM `+schema+`.settings s
			LEFT JOIN `+schema+`.assets a ON s.key='cover_export_v1:'||a.id
			LEFT JOIN `+schema+`.jobs j ON j.id=a.id
			WHERE (s.key GLOB 'cover_draft_v1:*' OR s.key GLOB 'cover_export_v1:*') AND s.key>? ORDER BY s.key LIMIT 32`, cover.RecordLimit, cursor)
		if err != nil {
			return count, ErrDatabase
		}
		var batch [][2]string
		for rows.Next() {
			var key, raw, id, name, filename, sha, job string
			var size int64
			if rows.Scan(&key, &raw, &id, &name, &filename, &sha, &size, &job) != nil || cover.ValidateSetting(key, raw) != nil {
				rows.Close()
				return count, ErrDatabase
			}
			if strings.HasPrefix(key, cover.ExportPrefix) {
				e, err := cover.DecodeExport([]byte(raw))
				if err != nil || job != "" || !e.MatchesAsset(id, name, filename, sha, size) {
					rows.Close()
					return count, ErrDatabase
				}
			}
			batch = append(batch, [2]string{key, raw})
			cursor = key
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return count, ErrDatabase
		}
		for _, item := range batch {
			if visit != nil {
				if err = visit(item[0], item[1]); err != nil {
					return count, ErrDatabase
				}
			}
			count++
		}
		if len(batch) < 32 {
			return count, nil
		}
	}
}

func copyCoverSettings(ctx context.Context, tx *sql.Tx) (int64, error) {
	return walkCoverSettings(ctx, tx, "original", func(key, value string) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?)", key, value)
		return err
	})
}
