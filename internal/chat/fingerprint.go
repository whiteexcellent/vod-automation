package chat

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"strings"
	"time"
	"unicode/utf8"
)

const MaxFingerprintMessages int64 = 5_000_000
const MaxFingerprintEvidence int64 = 1_000_000

var ErrFingerprintLimit = errors.New("chat archive fingerprint exceeds bounded message count")

// ArchiveFingerprint identifies the exact stored observations in one
// channel/time interval, including source and signed-delivery metadata.
// It does not certify complete delivery or a provider's historical coverage.
type ArchiveFingerprint struct {
	SHA256           string `json:"sha256"`
	MessageCount     int64  `json:"message_count"`
	SignedEventCount int64  `json:"signed_event_count"`
	ConflictCount    int64  `json:"conflict_count"`
}

func writeFingerprintBytes(h hash.Hash, b []byte) {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(b)))
	_, _ = h.Write(size[:])
	_, _ = h.Write(b)
}

func writeFingerprintInt(h hash.Hash, n int64) {
	var value [8]byte
	binary.BigEndian.PutUint64(value[:], uint64(n))
	_, _ = h.Write(value[:])
}

func (s archiveSnapshot) Fingerprint(ctx context.Context, channel string, start, end time.Time) (ArchiveFingerprint, error) {
	var out ArchiveFingerprint
	ctx, cancel, err := s.operationContext(ctx)
	if err != nil {
		return out, err
	}
	defer cancel()
	channel = strings.ToLower(channel)
	a, b := start.UnixMilli(), end.UnixMilli()
	if !slugPattern.MatchString(channel) || start.IsZero() || end.IsZero() || b <= a ||
		!utf8.ValidString(channel) || end.Sub(start) > 31*24*time.Hour ||
		start.UTC().Year() < 2000 || start.UTC().Year() > 2100 ||
		end.UTC().Year() < 2000 || end.UTC().Year() > 2101 ||
		!start.Equal(time.UnixMilli(a)) || !end.Equal(time.UnixMilli(b)) {
		return out, ErrInvalid
	}
	h := sha256.New()
	writeFingerprintBytes(h, []byte("vod-chat-archive-v1"))
	writeFingerprintBytes(h, []byte(channel))
	writeFingerprintInt(h, a)
	writeFingerprintInt(h, b)
	rows, err := s.tx.QueryContext(ctx, `SELECT channel,message_id,COALESCE(event_id,''),user_id,username,content,ts_ms,color,badges,emotes,source
	 FROM messages WHERE channel=? AND ts_ms>=? AND ts_ms<? ORDER BY ts_ms,message_id`, channel, a, b)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		if err = ctx.Err(); err != nil {
			_ = rows.Close()
			return ArchiveFingerprint{}, err
		}
		var ch, id, eventID, userID, username, content, color, badges, emotes, source string
		var ms int64
		if err = rows.Scan(&ch, &id, &eventID, &userID, &username, &content, &ms, &color, &badges, &emotes, &source); err != nil {
			_ = rows.Close()
			return ArchiveFingerprint{}, err
		}
		out.MessageCount++
		if out.MessageCount > MaxFingerprintMessages {
			_ = rows.Close()
			return ArchiveFingerprint{}, ErrFingerprintLimit
		}
		writeFingerprintBytes(h, []byte(ch))
		writeFingerprintBytes(h, []byte(id))
		writeFingerprintBytes(h, []byte(eventID))
		writeFingerprintBytes(h, []byte(userID))
		writeFingerprintBytes(h, []byte(username))
		writeFingerprintBytes(h, []byte(content))
		writeFingerprintInt(h, ms)
		writeFingerprintBytes(h, []byte(color))
		writeFingerprintBytes(h, []byte(badges))
		writeFingerprintBytes(h, []byte(emotes))
		writeFingerprintBytes(h, []byte(source))
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return ArchiveFingerprint{}, err
	}
	if err = rows.Close(); err != nil {
		return ArchiveFingerprint{}, err
	}
	writeFingerprintInt(h, out.MessageCount)

	// The lifecycle evidence belongs to the same archive revision. It
	// includes event fingerprints and unresolved conflict markers without
	// treating either as proof that chat messages were fully delivered.
	rows, err = s.tx.QueryContext(ctx, `SELECT event_id,fingerprint,broadcaster_id,start_ms,start_at,end_at
	 FROM stream_event_evidence WHERE channel=? AND start_ms>=? AND start_ms<? ORDER BY start_ms,event_id`, channel, a, b)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		if err = ctx.Err(); err != nil {
			_ = rows.Close()
			return ArchiveFingerprint{}, err
		}
		var eventID, fingerprint, broadcaster, startAt, endAt string
		var startMS int64
		if err = rows.Scan(&eventID, &fingerprint, &broadcaster, &startMS, &startAt, &endAt); err != nil {
			_ = rows.Close()
			return ArchiveFingerprint{}, err
		}
		out.SignedEventCount++
		if out.SignedEventCount > MaxFingerprintEvidence {
			_ = rows.Close()
			return ArchiveFingerprint{}, ErrFingerprintLimit
		}
		writeFingerprintBytes(h, []byte("signed-event"))
		writeFingerprintBytes(h, []byte(eventID))
		writeFingerprintBytes(h, []byte(fingerprint))
		writeFingerprintBytes(h, []byte(broadcaster))
		writeFingerprintInt(h, startMS)
		writeFingerprintBytes(h, []byte(startAt))
		writeFingerprintBytes(h, []byte(endAt))
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return ArchiveFingerprint{}, err
	}
	if err = rows.Close(); err != nil {
		return ArchiveFingerprint{}, err
	}
	writeFingerprintInt(h, out.SignedEventCount)
	rows, err = s.tx.QueryContext(ctx, `SELECT start_ms FROM stream_lifecycle_conflicts
	 WHERE channel=? AND start_ms>=? AND start_ms<? ORDER BY start_ms`, channel, a, b)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		if err = ctx.Err(); err != nil {
			_ = rows.Close()
			return ArchiveFingerprint{}, err
		}
		var ms int64
		if err = rows.Scan(&ms); err != nil {
			_ = rows.Close()
			return ArchiveFingerprint{}, err
		}
		out.ConflictCount++
		if out.ConflictCount > MaxFingerprintEvidence {
			_ = rows.Close()
			return ArchiveFingerprint{}, ErrFingerprintLimit
		}
		writeFingerprintBytes(h, []byte("lifecycle-conflict"))
		writeFingerprintInt(h, ms)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return ArchiveFingerprint{}, err
	}
	if err = rows.Close(); err != nil {
		return ArchiveFingerprint{}, err
	}
	writeFingerprintInt(h, out.ConflictCount)
	out.SHA256 = hex.EncodeToString(h.Sum(nil))
	return out, ctx.Err()
}

func (s *Store) Fingerprint(ctx context.Context, channel string, start, end time.Time) (ArchiveFingerprint, error) {
	var out ArchiveFingerprint
	err := s.WithArchiveSnapshot(ctx, func(reader ArchiveReader) error {
		var err error
		out, err = reader.Fingerprint(ctx, channel, start, end)
		return err
	})
	return out, err
}
