package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestProxyNativeContentIdentityFence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, e := jobs.Open(ctx, filepath.Join(dir, "db.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	lib, e := assets.Open(filepath.Join(dir, "media"), store, 0, 1<<20)
	if e != nil {
		t.Fatal(e)
	}
	defer lib.Close()
	source, e := lib.Import(ctx, "source.mp4", 5, strings.NewReader("hello"))
	if e != nil {
		t.Fatal(e)
	}
	payload, e := json.Marshal(proxyPayload{AssetID: source.ID, Height: 360})
	if e != nil {
		t.Fatal(e)
	}
	j, _, e := store.Create(ctx, jobs.Request{Kind: "media_proxy", Key: "fixture", Payload: payload})
	if e != nil {
		t.Fatal(e)
	}
	j, e = store.Claim(ctx, time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	data := []byte("proxy fixture")
	sum := sha256.Sum256(data)
	a := jobs.Asset{ID: j.ID, Name: "proxy.mp4", Filename: j.ID + ".mp4", Bytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	if e = os.WriteFile(filepath.Join(lib.Path, a.Filename), data, 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = store.AddAssetForJob(ctx, j.ID, j.LeaseToken, a); e != nil {
		t.Fatal(e)
	}
	did, e := store.DataID(ctx)
	if e != nil {
		t.Fatal(e)
	}
	s := (&Server{Store: store, Library: lib, InstanceID: "instance-a", Bus: jobs.NewBus(), AllowedHosts: map[string]bool{"127.0.0.1:8765": true}}).Handler()
	tuple := func(a jobs.Asset) string {
		return url.Values{"data_id": {did}, "instance_id": {"instance-a"}, "sha256": {a.SHA256}, "bytes": {strconv.FormatInt(a.Bytes, 10)}}.Encode()
	}
	req := func(id, q string, want int) {
		t.Helper()
		r := httptest.NewRequest("GET", "http://127.0.0.1:8765/api/v1/assets/"+id+"/content"+q, nil)
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Range", "bytes=0-3")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("code=%d want=%d %s", w.Code, want, w.Body.String())
		}
	}
	req(a.ID, "?"+tuple(a), 409) // not a settled producer
	if e = store.Finish(ctx, j.ID, j.LeaseToken, jobs.Succeeded, nil, ""); e != nil {
		t.Fatal(e)
	}
	req(a.ID, "?"+tuple(a), 206)
	req(a.ID, "?"+strings.Replace(tuple(a), "instance-a", "instance-b", 1), 409)
	req(a.ID, "?"+tuple(a)+"&bytes=1", 409)
	req(a.ID, "?data_id="+did, 409)
	req(a.ID, "?"+strings.Replace(tuple(a), a.SHA256, strings.Repeat("a", 64), 1), 409)
	req(source.ID, "?"+tuple(source), 409)
	req(source.ID, "", 206)
}
