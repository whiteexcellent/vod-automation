package jobs

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type Asset struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Filename  string    `json:"-"`
	Bytes     int64     `json:"bytes"`
	SHA256    string    `json:"sha256"`
	CreatedAt time.Time `json:"created_at"`
}

func scanAsset(row scanner) (Asset, error) {
	var a Asset
	var created int64
	err := row.Scan(&a.ID, &a.Name, &a.Filename, &a.Bytes, &a.SHA256, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Asset{}, ErrNotFound
	}
	if err != nil {
		return Asset{}, err
	}
	a.CreatedAt = time.UnixMilli(created).UTC()
	return a, nil
}

const assetCols = "id,name,filename,bytes,sha256,created_ms"

func (s *Store) AddAsset(ctx context.Context, a Asset) (Asset, error) {
	if a.ID == "" || a.Name == "" || a.Filename == "" || a.Bytes < 1 || len(a.SHA256) != 64 {
		return Asset{}, ErrInvalid
	}
	return scanAsset(s.db.QueryRowContext(ctx, "INSERT INTO assets(id,name,filename,bytes,sha256,created_ms) VALUES(?,?,?,?,?,?) RETURNING "+assetCols, a.ID, a.Name, a.Filename, a.Bytes, a.SHA256, time.Now().UnixMilli()))
}
func (s *Store) Asset(ctx context.Context, id string) (Asset, error) {
	return scanAsset(s.db.QueryRowContext(ctx, "SELECT "+assetCols+" FROM assets WHERE id=?", id))
}
func (s *Store) Assets(ctx context.Context, cursor string, limit int) ([]Asset, string, error) {
	if limit < 1 || limit > 200 {
		return nil, "", ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+assetCols+" FROM assets WHERE id>? ORDER BY id LIMIT ?", cursor, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]Asset, 0, limit)
	for rows.Next() {
		a, e := scanAsset(rows)
		if e != nil {
			return nil, "", e
		}
		out = append(out, a)
	}
	if err = rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = out[len(out)-1].ID
	}
	return out, next, nil
}
