package jobs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestChatStageBoundAndAtomicRelease(t *testing.T) {
	ctx := t.Context()
	s := testStore(t)
	dataID, err := s.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 16; i++ {
		if _, _, err = s.CreateChatImport(ctx, dataID, fmt.Sprintf("%032x", i), []byte("test")); err != nil {
			t.Fatal(err)
		}
	}
	nonce := strings.Repeat("a", 32)
	if _, _, err = s.CreateChatImport(ctx, dataID, nonce, []byte("next")); !errors.Is(err, ErrConflict) {
		t.Fatal("stage cap bypassed", err)
	}
	j, e := s.Claim(ctx, time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, json.RawMessage(`{"inserted":1}`), ""); err != nil {
		t.Fatal(err)
	}
	if _, created, err := s.CreateChatImport(ctx, dataID, nonce, []byte("next")); err != nil || !created {
		t.Fatal("failed stage left an orphan job or did not release quota", err)
	}
}

func TestChatImportStageIdentityPrivacyAndRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "queue.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	dataID, err := s.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("b", 32)
	data := []byte("private chat body")
	j, created, err := s.CreateChatImport(ctx, dataID, key, data)
	if err != nil || !created {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(j); bytes.Contains(raw, data) {
		t.Fatal("private input in job")
	}
	if _, _, err = s.CreateChatImport(ctx, dataID, key, []byte("changed")); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, _, err = s.CreateChatImport(ctx, strings.Repeat("0", 32), strings.Repeat("e", 32), data); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, _, err = s.Create(ctx, Request{Key: "forged", Kind: ChatImportKind, Payload: j.Payload}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	again, created, err := s.CreateChatImport(ctx, dataID, key, data)
	if err != nil || created || again.ID != j.ID {
		t.Fatal("lost identity", err)
	}
	claimed, err := s.Claim(ctx, time.Minute)
	if err != nil || claimed.ID != j.ID {
		t.Fatal(err)
	}
	if got, e := s.ReadChatImport(ctx, claimed); e != nil || !bytes.Equal(got, data) {
		t.Fatal(e)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=?", strings.Repeat("x", len(data)), chatImportPrefix+j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReadChatImport(ctx, claimed); err == nil {
		t.Fatal("same-size change accepted")
	}
	if err = s.Finish(ctx, j.ID, claimed.LeaseToken, Failed, nil, "invalid"); err != nil {
		t.Fatal(err)
	}
	assertNoChatStage(t, s)
}

func assertNoChatStage(t *testing.T, s *Store) {
	t.Helper()
	var n int
	if e := s.db.QueryRow("SELECT count(*) FROM settings WHERE key GLOB 'chat-import:*'").Scan(&n); e != nil || n != 0 {
		t.Fatalf("private input retained: %d %v", n, e)
	}
}

func TestChatImportCancellationAndExpiry(t *testing.T) {
	ctx := t.Context()
	s := testStore(t)
	id, err := s.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"a", "b", "c"} {
		j, _, e := s.CreateChatImport(ctx, id, strings.Repeat(key, 32), []byte("test"))
		if e != nil {
			t.Fatal(e)
		}
		switch key {
		case "a":
			_, e = s.Cancel(ctx, j.ID)
		case "b":
			_, e = s.CancelQueued(ctx, id, []QueuedSelection{{ID: j.ID, Kind: j.Kind, UpdatedAt: j.UpdatedAt}})
		case "c":
			if _, e = s.Claim(ctx, time.Minute); e != nil {
				t.Fatal(e)
			}
			if _, e = s.db.ExecContext(ctx, "UPDATE jobs SET lease_until_ms=1 WHERE id=?", j.ID); e != nil {
				t.Fatal(e)
			}
			var n int64
			n, e = s.RecoverExpired(ctx)
			if n != 1 {
				t.Fatal(n, e)
			}
		}
		if e != nil {
			t.Fatal(e)
		}
		assertNoChatStage(t, s)
	}
}
