package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/youtube"
)

const recoveryVideoID = "MockVideo01"

type thumbnailRecoveryFixture struct {
	m          *YouTubeManager
	account    jobs.YouTubeAccount
	payload    uploadPayload
	checkpoint youtube.Checkpoint
	image      []byte
}

func newThumbnailRecoveryFixture(t *testing.T) thumbnailRecoveryFixture {
	t.Helper()
	m := newYouTubeTestManager(t)
	a := effectMockAccount(t, m)
	var imageBytes bytes.Buffer
	if err := png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	thumb, err := m.library.Import(context.Background(), "cover.png", int64(imageBytes.Len()), bytes.NewReader(imageBytes.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	kids := false
	return thumbnailRecoveryFixture{
		m: m, account: a, image: imageBytes.Bytes(),
		payload: uploadPayload{AccountID: a.ID, AssetID: strings.Repeat("f", 32),
			ThumbnailAssetID: thumb.ID, Title: "Synthetic", Privacy: youtube.Private, MadeForKids: &kids},
		checkpoint: youtube.Checkpoint{ChannelID: a.ChannelID, SourceSize: 1024, Offset: 1024,
			SourceSHA256: strings.Repeat("ab", 32), SourcePath: filepath.Join(t.TempDir(), "missing.mp4"),
			Video: youtube.Video{ID: recoveryVideoID, Snippet: youtube.Snippet{ChannelID: a.ChannelID},
				Status: youtube.Status{Privacy: youtube.Private}}},
	}
}

func (f thumbnailRecoveryFixture) result(videoID, channel, stage string, set bool) json.RawMessage {
	body := map[string]any{"video": youtube.Video{ID: videoID,
		Snippet: youtube.Snippet{ChannelID: channel}, Status: youtube.Status{Privacy: youtube.Private}}, "thumbnail_set": set}
	if stage != "" {
		body["review_stage"] = stage
	}
	raw, _ := json.Marshal(body)
	return raw
}

func (f thumbnailRecoveryFixture) review(t *testing.T, result json.RawMessage, canceled, missing bool) jobs.Job {
	t.Helper()
	j := effectReviewJob(t, f.m, "youtube_upload", f.payload, canceled, result)
	if !missing {
		cp, err := f.m.checkpoint(f.account.ID, j.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = cp.Save(context.Background(), j.ID, f.checkpoint); err != nil {
			t.Fatal(err)
		}
	}
	return j
}

func (f thumbnailRecoveryFixture) claim(t *testing.T, j jobs.Job) jobs.Job {
	t.Helper()
	ctx := context.Background()
	if err := f.m.CanResume(ctx, j); err != nil {
		t.Fatalf("valid recovery rejected: %v", err)
	}
	if _, err := f.m.store.Requeue(ctx, j.ID, j.State); err != nil {
		t.Fatal(err)
	}
	running, err := f.m.store.Claim(ctx, 30*time.Second)
	if err != nil || running.ID != j.ID {
		t.Fatalf("claim: %+v %v", running, err)
	}
	return running
}

func (f thumbnailRecoveryFixture) finish(t *testing.T, j jobs.Job, out jobs.Outcome) jobs.Job {
	t.Helper()
	ctx := context.Background()
	if err := f.m.store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
		t.Fatal(err)
	}
	durable, err := f.m.store.Get(ctx, j.ID)
	if err != nil || durable.State != out.State || !bytes.Equal(durable.Result, out.Result) {
		t.Fatalf("unexpected durable state: %+v %v", durable, err)
	}
	return durable
}

func TestYouTubeThumbnailRecoveryRejectsConflictingEvidence(t *testing.T) {
	for _, name := range []string{
		"foreign checkpoint channel", "missing protected video channel", "foreign protected video channel",
		"invalid protected video ID", "unverified source", "incomplete receipt", "known video with partial checkpoint",
		"known video without checkpoint", "different durable video", "different durable channel", "missing durable video channel",
		"malformed durable result", "contradictory thumbnail stage", "thumbnail success without requested thumbnail",
		"unconfirmed public", "canceled review",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newThumbnailRecoveryFixture(t)
			foreign := "UC" + strings.Repeat("z", 22)
			result := f.result(recoveryVideoID, f.account.ChannelID, "thumbnail", false)
			canceled, missing := false, false
			switch name {
			case "foreign checkpoint channel":
				f.checkpoint.ChannelID = foreign
			case "missing protected video channel":
				f.checkpoint.Video.Snippet.ChannelID = ""
			case "foreign protected video channel":
				f.checkpoint.Video.Snippet.ChannelID = foreign
			case "invalid protected video ID":
				f.checkpoint.Video.ID = "wrong"
			case "unverified source":
				f.checkpoint.SourceVerificationFailed = true
			case "incomplete receipt":
				f.checkpoint.Offset--
			case "known video with partial checkpoint":
				f.checkpoint.Video = youtube.Video{}
				f.checkpoint.Offset--
				f.checkpoint.SessionURL = "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=fixture"
			case "known video without checkpoint":
				missing = true
			case "different durable video":
				result = f.result("OtherVide01", f.account.ChannelID, "thumbnail", false)
			case "different durable channel":
				result = f.result(recoveryVideoID, foreign, "thumbnail", false)
			case "missing durable video channel":
				result = f.result(recoveryVideoID, "", "thumbnail", false)
			case "malformed durable result":
				result = json.RawMessage(`{"video":"bad"}`)
			case "contradictory thumbnail stage":
				result = f.result(recoveryVideoID, f.account.ChannelID, "thumbnail", true)
			case "thumbnail success without requested thumbnail":
				f.payload.ThumbnailAssetID = ""
				result = f.result(recoveryVideoID, f.account.ChannelID, "", true)
			case "unconfirmed public":
				f.payload.Privacy = youtube.Public
			case "canceled review":
				canceled = true
			}
			j := f.review(t, result, canceled, missing)
			if err := f.m.CanResume(ctx, j); !errors.Is(err, jobs.ErrConflict) {
				t.Fatalf("review gate: %v", err)
			}
			// Even a caller bypassing the HTTP gate cannot invoke the provider
			// with inconsistent evidence. Retain the original durable result.
			out := f.m.runUpload(ctx, j, func(int) error { t.Fatal("invalid retry progressed"); return nil },
				func(context.Context, string) (jobs.YouTubeAccount, *youtube.Client, error) {
					t.Fatal("invalid retry contacted provider")
					return jobs.YouTubeAccount{}, nil, nil
				})
			if out.State != jobs.NeedsReview || !bytes.Equal(out.Result, j.Result) {
				t.Fatalf("handler review: %+v", out)
			}
			requireReviewUnchanged(t, f.m, j)
		})
	}
}

func TestYouTubeThumbnailRecoveryDurableRetryAndCancel(t *testing.T) {
	for _, mode := range []string{"retry", "cancel before lookup", "cancel at ownership read", "cancel after thumbnail effect", "already set", "foreign lookup", "different video lookup", "privacy mismatch"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			f := newThumbnailRecoveryFixture(t)
			prior := f.result(recoveryVideoID, f.account.ChannelID, "thumbnail", false)
			if mode == "already set" {
				prior = f.result(recoveryVideoID, f.account.ChannelID, "", true)
				path, err := f.m.library.LocalPath(ctx, f.payload.ThumbnailAssetID)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			j := f.claim(t, f.review(t, prior, false, false))
			lookups, writes, channelReads := 0, 0, 0
			failThumbnail := mode == "retry"
			f.m.httpClient = &http.Client{Transport: studioMockTransport(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "Bearer fixture-access" || r.URL.Host != "www.googleapis.com" {
					t.Fatal("unexpected mock endpoint")
				}
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels":
					channelReads++
					return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q}]}`, f.account.ChannelID), 200), nil
				case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/videos":
					lookups++
					if r.URL.Query().Get("id") != recoveryVideoID {
						t.Fatal("wrong video lookup")
					}
					if mode == "cancel at ownership read" && lookups == 2 {
						if _, err := f.m.store.Cancel(ctx, j.ID); err != nil {
							t.Fatal(err)
						}
					}
					videoID, owner, privacy := recoveryVideoID, f.account.ChannelID, "private"
					if mode == "foreign lookup" {
						owner = "UC" + strings.Repeat("z", 22)
					}
					if mode == "different video lookup" {
						videoID = "OtherVide01"
					}
					if mode == "privacy mismatch" {
						privacy = "public"
					}
					return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":%q}}]}`, videoID, owner, privacy), 200), nil
				case r.Method == http.MethodPost && r.URL.Path == "/upload/youtube/v3/thumbnails/set":
					writes++
					body, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Equal(body, f.image) || r.URL.Query().Get("videoId") != recoveryVideoID ||
						r.Header.Get("Content-Type") != "image/png" {
						t.Fatal("wrong thumbnail identity or bytes")
					}
					if mode == "cancel after thumbnail effect" {
						if _, err := f.m.store.Cancel(ctx, j.ID); err != nil {
							t.Fatal(err)
						}
					}
					if failThumbnail {
						return effectResponse(r, "", 503), nil
					}
					return effectResponse(r, "", 200), nil
				default:
					t.Fatalf("unexpected provider operation %s %s", r.Method, r.URL.Path)
					return nil, nil
				}
			})}
			if mode == "cancel before lookup" {
				if _, err := f.m.store.Cancel(ctx, j.ID); err != nil {
					t.Fatal(err)
				}
			}
			run := func() jobs.Outcome {
				return f.m.upload(ctx, j, func(n int) error { return f.m.store.Progress(ctx, j.ID, j.LeaseToken, n) })
			}
			out := run()
			switch mode {
			case "retry":
				if out.State != jobs.NeedsReview || writes != 1 || lookups != 2 || !strings.Contains(string(out.Result), `"review_stage":"thumbnail"`) {
					t.Fatalf("first retry: %+v reads=%d writes=%d", out, lookups, writes)
				}
				durable := f.finish(t, j, out)
				failThumbnail = false
				j = f.claim(t, durable)
				out = run()
				if out.State != jobs.Succeeded || writes != 2 || lookups != 4 || !strings.Contains(string(out.Result), `"thumbnail_set":true`) {
					t.Fatalf("second retry: %+v reads=%d writes=%d", out, lookups, writes)
				}
			case "already set":
				if out.State != jobs.Succeeded || writes != 0 || lookups != 1 || !bytes.Equal(out.Result, prior) {
					t.Fatalf("already confirmed: %+v reads=%d writes=%d", out, lookups, writes)
				}
			case "cancel after thumbnail effect":
				if out.State != jobs.Succeeded || writes != 1 || !strings.Contains(string(out.Result), `"thumbnail_set":true`) {
					t.Fatalf("late cancel lost known success: %+v writes=%d", out, writes)
				}
			default:
				if out.State != jobs.NeedsReview || writes != 0 || !strings.Contains(string(out.Result), recoveryVideoID) {
					t.Fatalf("unsafe recovery: %+v reads=%d writes=%d", out, lookups, writes)
				}
				if mode == "cancel before lookup" && (lookups != 0 || channelReads != 0) {
					t.Fatal("canceled work contacted provider")
				}
				if mode != "cancel at ownership read" && !bytes.Equal(out.Result, prior) {
					t.Fatal("original evidence overwritten")
				}
			}
			final := f.finish(t, j, out)
			if final.CancelRequested && final.State == jobs.NeedsReview {
				if err := f.m.CanResume(ctx, final); !errors.Is(err, jobs.ErrConflict) {
					t.Fatalf("canceled review became resumable: %v", err)
				}
			}
			cp, err := f.m.checkpoint(f.account.ID, j.ID, nil)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := cp.Load(ctx, j.ID)
			if err != nil || saved.Video.ID != recoveryVideoID || saved.ChannelID != f.account.ChannelID || saved.SessionURL != "" {
				t.Fatal("protected receipt changed during recovery", err)
			}
		})
	}
}
