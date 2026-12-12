package jobs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

const ChatImportKind = "import_chat"
const chatImportPrefix = "chat-import:"
const MaxChatArchive = 2 << 20

// Only a digest and byte count enter public job records. The transient input
// is private to this jobs DB and is not a portable backup setting.
func (s *Store) CreateChatImport(ctx context.Context, dataID, nonce string, archive []byte) (Job, bool, error) {
	if len(dataID) != 32 || len(nonce) != 32 || len(archive) == 0 || len(archive) > MaxChatArchive || nonce != strings.ToLower(nonce) {
		return Job{}, false, ErrInvalid
	}
	if _, err := hex.DecodeString(nonce); err != nil {
		return Job{}, false, ErrInvalid
	}
	payload, _ := json.Marshal(map[string]any{"sha256": fmt.Sprintf("%x", sha256.Sum256(archive)), "bytes": len(archive), "data_id": dataID})
	return s.createWithChat(ctx, Request{Kind: ChatImportKind, Key: chatImportPrefix + nonce, Payload: payload}, dataID, archive)
}

func stageChat(ctx context.Context, tx *sql.Tx, id, dataID string, archive []byte, created bool) error {
	var actual string
	if err := tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='data_id_v1'").Scan(&actual); err != nil {
		return err
	}
	if actual != dataID {
		return ErrConflict
	}
	if !created {
		return nil
	}
	var total, count int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(sum(length(CAST(value AS BLOB))),0),count(*) FROM settings WHERE key GLOB 'chat-import:*'`).Scan(&total, &count); err != nil {
		return err
	}
	if count >= 16 || total+int64(len(archive)) > 16<<20 {
		return ErrConflict
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?)", chatImportPrefix+id, string(archive))
	return err
}

func clearChat(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM settings WHERE key=?", chatImportPrefix+id)
	return err
}

func (s *Store) ReadChatImport(ctx context.Context, j Job) ([]byte, error) {
	var p struct {
		SHA    string `json:"sha256"`
		Bytes  int    `json:"bytes"`
		DataID string `json:"data_id"`
	}
	if j.Kind != ChatImportKind || json.Unmarshal(j.Payload, &p) != nil || p.Bytes < 1 || p.Bytes > MaxChatArchive || fmt.Sprintf("%x", sha256.Sum256(j.Payload)) != j.PayloadSHA256 {
		return nil, ErrInvalid
	}
	if err := s.CheckLeaseChecked(ctx, j); err != nil {
		return nil, err
	}
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT CAST(value AS BLOB) FROM settings WHERE key=? AND length(CAST(value AS BLOB))=? AND EXISTS (SELECT 1 FROM settings WHERE key='data_id_v1' AND value=?)`, chatImportPrefix+j.ID, p.Bytes, p.DataID).Scan(&raw)
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(raw)) != p.SHA {
		return nil, ErrConflict
	}
	return raw, nil
}
