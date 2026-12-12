package chat

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestP0ArchiveFingerprintPinsMessagesProvenanceAndSignedEvidence(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "chat.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	m := Message{Channel: "fixture", ID: "one", EventID: "delivery-one", UserID: "9007199254740993", Username: "viewer", Content: "hello", Timestamp: start.Add(time.Minute), Color: "#AABBCC", Badges: []byte(`[{"type":"moderator"}]`), Emotes: []byte(`[{"emote_id":"123"}]`), Source: "official_webhook"}
	if _, err = s.Append(ctx, m); err != nil {
		t.Fatal(err)
	}
	before, err := s.Fingerprint(ctx, "fixture", start, end)
	if err != nil || before.MessageCount != 1 || before.SignedEventCount != 0 || before.ConflictCount != 0 {
		t.Fatalf("initial %+v %v", before, err)
	}
	if _, err = s.db.Exec("UPDATE messages SET source='imported',event_id='' WHERE message_id='one'"); err != nil {
		t.Fatal(err)
	}
	provenance, err := s.Fingerprint(ctx, "fixture", start, end)
	if err != nil || provenance.MessageCount != 1 || provenance.SHA256 == before.SHA256 {
		t.Fatalf("provenance change missed %+v %v", provenance, err)
	}
	streamStart := start.Add(2 * time.Minute)
	streamEnd := streamStart.Add(20 * time.Minute)
	stream := Stream{Channel: "fixture", BroadcasterID: "9007199254740993", Title: "live", StartedAt: streamStart, EndedAt: &streamEnd, EndSource: "signed_webhook", LastObserved: streamEnd.Add(time.Second)}
	if err = s.ObserveStream(ctx, stream, false, "stream-end"); err != nil {
		t.Fatal(err)
	}
	signed, err := s.Fingerprint(ctx, "fixture", start, end)
	if err != nil || signed.SignedEventCount != 1 || signed.SHA256 == provenance.SHA256 {
		t.Fatalf("signed evidence change missed %+v %v", signed, err)
	}
	if err = s.ObserveStream(ctx, stream, false, "stream-end"); err != nil {
		t.Fatal(err)
	}
	replay, err := s.Fingerprint(ctx, "fixture", start, end)
	if err != nil || replay.SHA256 != signed.SHA256 {
		t.Fatalf("idempotent replay changed fingerprint %+v %v", replay, err)
	}
	changed := stream
	changed.Title = "different"
	if err = s.ObserveStream(ctx, changed, false, "stream-end"); err == nil {
		t.Fatal("conflicting delivery accepted")
	}
	conflict, err := s.Fingerprint(ctx, "fixture", start, end)
	if err != nil || conflict.ConflictCount != 1 || conflict.SHA256 == signed.SHA256 {
		t.Fatalf("conflict marker not fingerprinted %+v %v", conflict, err)
	}
}

func TestP0ArchiveFingerprintUsesPinnedSnapshotWhileWriterAdvances(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "chat.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	for _, id := range []string{"one", "three"} {
		if _, err = s.Append(ctx, Message{Channel: "fixture", ID: id, Username: "viewer", Content: id, Timestamp: start.Add(time.Minute), Source: "imported"}); err != nil {
			t.Fatal(err)
		}
	}
	var pinned ArchiveFingerprint
	err = s.WithArchiveSnapshot(ctx, func(reader ArchiveReader) error {
		var e error
		pinned, e = reader.Fingerprint(ctx, "fixture", start, end)
		if e != nil {
			return e
		}
		if _, e = s.Append(ctx, Message{Channel: "fixture", ID: "two", Username: "viewer", Content: "two", Timestamp: start.Add(time.Minute), Source: "imported"}); e != nil {
			return e
		}
		again, e := reader.Fingerprint(ctx, "fixture", start, end)
		if e != nil || again != pinned {
			t.Fatalf("snapshot fingerprint changed %+v %+v %v", pinned, again, e)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.Fingerprint(ctx, "fixture", start, end)
	if err != nil || current.MessageCount != 3 || current.SHA256 == pinned.SHA256 {
		t.Fatalf("new archive not detected %+v %v", current, err)
	}
}
