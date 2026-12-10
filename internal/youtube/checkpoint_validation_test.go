package youtube

import (
	"strings"
	"testing"
)

func TestValidResumableCheckpoint(t *testing.T) {
	valid := Checkpoint{
		SessionURL:   "https://www.googleapis.com/upload/youtube/v3/videos?uploadType=resumable&upload_id=synthetic",
		SourceSize:   1024,
		SourceSHA256: strings.Repeat("ab", 32),
		Offset:       512,
	}
	for _, tc := range []struct {
		name string
		edit func(*Checkpoint)
		want bool
	}{
		{"valid partial", func(*Checkpoint) {}, true},
		{"zero offset", func(cp *Checkpoint) { cp.Offset = 0 }, true},
		{"last byte pending", func(cp *Checkpoint) { cp.Offset = cp.SourceSize - 1 }, true},
		{"alternate Google host", func(cp *Checkpoint) {
			cp.SessionURL = strings.Replace(cp.SessionURL, "www.googleapis.com", "youtube.googleapis.com", 1)
		}, true},
		{"uppercase hex", func(cp *Checkpoint) { cp.SourceSHA256 = strings.ToUpper(cp.SourceSHA256) }, true},
		{"completed video", func(cp *Checkpoint) { cp.Video.ID = "synthetic01" }, false},
		{"source verification failed", func(cp *Checkpoint) { cp.SourceVerificationFailed = true }, false},
		{"zero source size", func(cp *Checkpoint) { cp.SourceSize = 0 }, false},
		{"negative source size", func(cp *Checkpoint) { cp.SourceSize = -1 }, false},
		{"negative offset", func(cp *Checkpoint) { cp.Offset = -1 }, false},
		{"completed offset", func(cp *Checkpoint) { cp.Offset = cp.SourceSize }, false},
		{"oversized offset", func(cp *Checkpoint) { cp.Offset = cp.SourceSize + 1 }, false},
		{"missing digest", func(cp *Checkpoint) { cp.SourceSHA256 = "" }, false},
		{"short digest", func(cp *Checkpoint) { cp.SourceSHA256 = strings.Repeat("ab", 31) }, false},
		{"long digest", func(cp *Checkpoint) { cp.SourceSHA256 = strings.Repeat("ab", 33) }, false},
		{"nonhex digest", func(cp *Checkpoint) { cp.SourceSHA256 = strings.Repeat("zz", 32) }, false},
		{"missing session", func(cp *Checkpoint) { cp.SessionURL = "" }, false},
		{"foreign HTTPS host", func(cp *Checkpoint) {
			cp.SessionURL = "https://example.invalid/upload/youtube/v3/videos?upload_id=synthetic"
		}, false},
		{"host suffix", func(cp *Checkpoint) {
			cp.SessionURL = strings.Replace(cp.SessionURL, "www.googleapis.com", "www.googleapis.com.example.invalid", 1)
		}, false},
		{"loopback test host", func(cp *Checkpoint) {
			cp.SessionURL = "http://127.0.0.1:1234/upload/youtube/v3/videos?upload_id=synthetic"
		}, false},
		{"insecure scheme", func(cp *Checkpoint) { cp.SessionURL = strings.Replace(cp.SessionURL, "https:", "http:", 1) }, false},
		{"alternate port", func(cp *Checkpoint) {
			cp.SessionURL = strings.Replace(cp.SessionURL, "www.googleapis.com", "www.googleapis.com:444", 1)
		}, false},
		{"wrong path", func(cp *Checkpoint) {
			cp.SessionURL = strings.Replace(cp.SessionURL, "/videos?", "/thumbnails/set?", 1)
		}, false},
		{"missing upload id", func(cp *Checkpoint) {
			cp.SessionURL = "https://www.googleapis.com/upload/youtube/v3/videos?uploadType=resumable"
		}, false},
		{"empty upload id", func(cp *Checkpoint) { cp.SessionURL = "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=" }, false},
		{"userinfo", func(cp *Checkpoint) { cp.SessionURL = strings.Replace(cp.SessionURL, "https://", "https://mock@", 1) }, false},
		{"fragment", func(cp *Checkpoint) { cp.SessionURL += "#invalid" }, false},
		{"malformed URL", func(cp *Checkpoint) { cp.SessionURL = "https://%zz" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := valid
			tc.edit(&cp)
			if got := ValidResumableCheckpoint(cp); got != tc.want {
				t.Fatalf("ValidResumableCheckpoint = %t, want %t", got, tc.want)
			}
		})
	}
}
