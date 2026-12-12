package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type Channel struct {
	ID            string     `json:"id"`
	Platform      string     `json:"platform"`
	Slug          string     `json:"slug"`
	CreatedAt     time.Time  `json:"created_at"`
	BroadcasterID string     `json:"broadcaster_id,omitempty"`
	ProviderSlug  string     `json:"provider_slug,omitempty"`
	LastChecked   *time.Time `json:"last_checked,omitempty"`
	Enabled       bool       `json:"enabled"`
	CollectChat   bool       `json:"collect_chat"`
}

var slugPattern = regexp.MustCompile(`^[a-z0-9_][a-z0-9_-]{0,24}$`)

func (s *Store) CreateChannel(ctx context.Context, platform, slug string) (Channel, error) {
	slug = strings.ToLower(strings.TrimSpace(slug))
	if strings.HasPrefix(slug, "https://") || strings.HasPrefix(slug, "http://") {
		u, err := url.Parse(slug)
		if err != nil || (u.Host != "kick.com" && u.Host != "www.kick.com") || u.User != nil || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return Channel{}, ErrInvalid
		}
		slug = strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/")
	}
	if platform != "kick" || !slugPattern.MatchString(slug) {
		return Channel{}, ErrInvalid
	}
	id, err := randomID()
	if err != nil {
		return Channel{}, err
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO channels(id,platform,slug,created_ms) VALUES(?,?,?,?) ON CONFLICT(platform,slug) DO NOTHING", id, platform, slug, time.Now().UnixMilli())
	if err != nil {
		return Channel{}, err
	}
	return s.RegisteredChannel(ctx, platform, slug)
}

const channelSelect = `SELECT c.id,c.platform,c.slug,c.created_ms,COALESCE(t.broadcaster_id,''),COALESCE(t.provider_slug,''),COALESCE(t.checked_ms,0),COALESCE(t.enabled,1),COALESCE(t.collect_chat,1)
 FROM channels c LEFT JOIN kick_channel_tracking t ON t.channel_id=c.id`

func (s *Store) RegisteredChannel(ctx context.Context, platform, slug string) (Channel, error) {
	return scanChannel(s.db.QueryRowContext(ctx, channelSelect+" WHERE c.platform=? AND c.slug=?", platform, slug))
}

func (s *Store) RegisteredKickChannelByID(ctx context.Context, id string) (Channel, error) {
	if !validChannelID(id) {
		return Channel{}, ErrInvalid
	}
	return scanChannel(s.db.QueryRowContext(ctx, channelSelect+" WHERE c.platform='kick' AND c.id=?", id))
}

func scanChannel(row scanner) (Channel, error) {
	var c Channel
	var ms, checked int64
	err := row.Scan(&c.ID, &c.Platform, &c.Slug, &ms, &c.BroadcasterID, &c.ProviderSlug, &checked, &c.Enabled, &c.CollectChat)
	c.CreatedAt = time.UnixMilli(ms).UTC()
	if checked != 0 {
		at := time.UnixMilli(checked).UTC()
		c.LastChecked = &at
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return c, err
}

func (s *Store) Channels(ctx context.Context) ([]Channel, error) {
	return s.channelRows(ctx, channelSelect+" ORDER BY c.platform,c.slug LIMIT 200")
}

// ActiveKickChannels pages by immutable registration ID, independently of the
// UI's 200-channel listing and any name changes during a sweep.
func (s *Store) ActiveKickChannels(ctx context.Context, after string) ([]Channel, error) {
	return s.channelRows(ctx, channelSelect+" WHERE c.platform='kick' AND COALESCE(t.enabled,1)=1 AND c.id>? ORDER BY c.id LIMIT 50", after)
}

func (s *Store) channelRows(ctx context.Context, query string, args ...any) ([]Channel, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]Channel, 0)
	for rows.Next() {
		c, e := scanChannel(rows)
		if e != nil {
			return nil, e
		}
		result = append(result, c)
	}
	return result, rows.Err()
}

type Project struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Document  json.RawMessage `json:"document"`
	Revision  int64           `json:"revision"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

func scanProject(row scanner) (Project, error) {
	var p Project
	var raw string
	var created, updated int64
	err := row.Scan(&p.ID, &p.Name, &raw, &p.Revision, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Project{}, ErrNotFound
	}
	if err != nil {
		return Project{}, err
	}
	p.Document = json.RawMessage(raw)
	p.CreatedAt = time.UnixMilli(created).UTC()
	p.UpdatedAt = time.UnixMilli(updated).UTC()
	return p, nil
}

const projectCols = "id,name,document,revision,created_ms,updated_ms"

func (s *Store) CreateProject(ctx context.Context, name string, document json.RawMessage) (Project, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 {
		return Project{}, ErrInvalid
	}
	doc, err := canonicalObject(document)
	if err != nil {
		return Project{}, err
	}
	id, err := randomID()
	if err != nil {
		return Project{}, err
	}
	now := time.Now().UnixMilli()
	return scanProject(s.db.QueryRowContext(ctx, "INSERT INTO projects(id,name,document,created_ms,updated_ms) VALUES(?,?,?,?,?) RETURNING "+projectCols, id, name, doc, now, now))
}

func (s *Store) Project(ctx context.Context, id string) (Project, error) {
	return scanProject(s.db.QueryRowContext(ctx, "SELECT "+projectCols+" FROM projects WHERE id=?", id))
}

// The revision protects the non-destructive project document from overwrites by
// another Studio window or device. Media files are never changed here.
func (s *Store) UpdateProject(ctx context.Context, id, name string, document json.RawMessage, revision int64) (Project, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 || revision < 1 {
		return Project{}, ErrInvalid
	}
	doc, err := canonicalObject(document)
	if err != nil {
		return Project{}, err
	}
	p, err := scanProject(s.db.QueryRowContext(ctx, "UPDATE projects SET name=?,document=?,revision=revision+1,updated_ms=? WHERE id=? AND revision=? RETURNING "+projectCols, name, doc, time.Now().UnixMilli(), id, revision))
	if errors.Is(err, ErrNotFound) {
		if _, e := s.Project(ctx, id); e != nil {
			return Project{}, e
		}
		return Project{}, ErrConflict
	}
	return p, err
}

func (s *Store) Projects(ctx context.Context, cursor string, limit int) ([]Project, string, error) {
	if limit < 1 || limit > 100 {
		return nil, "", ErrInvalid
	}
	var rows *sql.Rows
	var err error
	if cursor == "" {
		rows, err = s.db.QueryContext(ctx, "SELECT "+projectCols+" FROM projects ORDER BY id LIMIT ?", limit+1)
	} else {
		rows, err = s.db.QueryContext(ctx, "SELECT "+projectCols+" FROM projects WHERE id>? ORDER BY id LIMIT ?", cursor, limit+1)
	}
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]Project, 0, limit)
	for rows.Next() {
		p, e := scanProject(rows)
		if e != nil {
			return nil, "", e
		}
		out = append(out, p)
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
