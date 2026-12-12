package core

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestChatImportHTTPQueueAndDuplicate(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s, e := jobs.Open(ctx, filepath.Join(dir, "studio.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	c, e := chat.Open(ctx, filepath.Join(dir, "chat.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	lib, e := assets.Open(filepath.Join(dir, "files"), s, 0, assets.MiB)
	if e != nil {
		t.Fatal(e)
	}
	defer lib.Close()
	dataID, e := s.DataID(ctx)
	if e != nil {
		t.Fatal(e)
	}
	const host = "127.0.0.1:8765"
	server := (&Server{Store: s, Chat: c, Library: lib, Bus: jobs.NewBus(), AllowedHosts: map[string]bool{host: true}, InstanceID: "current", Capabilities: map[string]Capability{jobs.ChatImportKind: {Available: true}, "chat_import": {Available: true}}}).Handler()
	const msg = `{"channel":"studio","message_id":"msg","username":"sample","content":"private-text","timestamp":"2026-01-01T01:00:00Z"}`
	send := func(nonce, body, instance string, want int) jobs.Job {
		t.Helper()
		r := httptest.NewRequest("POST", "http://"+host+"/api/v1/chat/import/queue/"+strings.Repeat(nonce, 32), strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Origin", "http://"+host)
		r.Header.Set("Content-Type", "application/x-ndjson")
		if instance != "" {
			r.Header.Set("X-VOD-Data-ID", dataID)
			r.Header.Set("X-VOD-Instance-ID", instance)
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		var j jobs.Job
		if w.Code != want || strings.Contains(w.Body.String(), "private-text") || want < 300 && json.Unmarshal(w.Body.Bytes(), &j) != nil {
			t.Fatalf("%d want %d", w.Code, want)
		}
		return j
	}
	send("a", msg, "", 409)
	send("a", msg, "old", 409)
	send("a", msg+"\n{", "current", 400)
	send("a", strings.Repeat(msg+"\n", 2001), "current", 400)
	send("a", strings.Repeat(" ", jobs.MaxChatArchive+1), "current", 400)
	for i, key := range []string{"a", "b"} {
		j := send(key, msg, "current", 201)
		if send(key, msg, "current", 200).ID != j.ID {
			t.Fatal("unstable retry")
		}
		send(key, msg+"\n", "current", 409)
		next, err := s.Claim(ctx, time.Minute)
		if err != nil || next.ID != j.ID {
			t.Fatal(err)
		}
		result := (MediaJobs{Library: lib, Chat: c}).ImportChat(ctx, next, nil)
		var report chat.ImportResult
		if result.State != jobs.Succeeded || json.Unmarshal(result.Result, &report) != nil || report.Inserted != 1-i || report.Duplicates != i {
			t.Fatalf("receipt %+v %s", result, result.Result)
		}
		if e = s.Finish(ctx, j.ID, next.LeaseToken, result.State, result.Result, ""); e != nil {
			t.Fatal(e)
		}
		if send(key, msg, "current", 200).State != jobs.Succeeded {
			t.Fatal("completed task was recreated")
		}
	}
}
