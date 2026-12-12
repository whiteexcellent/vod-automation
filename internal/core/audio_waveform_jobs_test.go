package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

type waveformEngineFunc func(context.Context, string, composition.AudioWaveformRequest) (composition.AudioWaveformAnalysis, error)

func (f waveformEngineFunc) AnalyzeAudioWaveform(ctx context.Context, path string, r composition.AudioWaveformRequest) (composition.AudioWaveformAnalysis, error) {
	return f(ctx, path, r)
}

func waveformTestAnalysis(r composition.AudioWaveformRequest) composition.AudioWaveformAnalysis {
	start, end, index := r.StartMS*48, r.EndMS*48, 0
	stat := composition.AudioWaveformChannelStats{Min: .25, Max: .25, Peak: .25, RMS: .25}
	a := composition.AudioWaveformAnalysis{Status: "ok", DecoderSHA256: strings.Repeat("a", 64), SampleRate: 48000, Channels: 1,
		StreamIndex: &index, StartSample: &start, EndSample: &end, SampleCount: end - start,
		ChannelStats: []composition.AudioWaveformChannelStats{stat}, Bins: make([]composition.AudioWaveformBin, r.Bins)}
	for i := range a.Bins {
		a.Bins[i] = composition.AudioWaveformBin{StartSample: start + int64(i)*(end-start)/int64(r.Bins), EndSample: start + int64(i+1)*(end-start)/int64(r.Bins), ChannelStats: []composition.AudioWaveformChannelStats{stat}}
	}
	return a
}

func waveformFixture(t *testing.T) (*assets.Library, *jobs.Store, jobs.Asset, AudioWaveformPayload) {
	t.Helper()
	lib, store := proxyLibrary(t)
	body := []byte("synthetic source for pin and lease checks")
	a, err := lib.Import(context.Background(), "source.wav", int64(len(body)), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return lib, store, a, AudioWaveformPayload{Version: 1, AssetID: a.ID, SourceSHA256: a.SHA256, SourceBytes: a.Bytes, StartMS: 10, EndMS: 110, Bins: 7}
}

func waveformClaim(t *testing.T, store *jobs.Store, p AudioWaveformPayload, key string) jobs.Job {
	t.Helper()
	ctx := context.Background()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	created, _, err := store.Create(ctx, jobs.Request{Kind: AudioWaveformKind, Key: key, Payload: raw})
	if err != nil {
		t.Fatal(err)
	}
	j, err := store.Claim(ctx, time.Minute)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim %s %v", j.ID, err)
	}
	return j
}

func TestAudioWaveformJobValidationAndRoleDenial(t *testing.T) {
	ctx := context.Background()
	lib, store, _, p := waveformFixture(t)
	m := AudioWaveformJobs{Library: lib, Engine: waveformEngineFunc(func(context.Context, string, composition.AudioWaveformRequest) (composition.AudioWaveformAnalysis, error) {
		t.Fatal("validation must not decode")
		return composition.AudioWaveformAnalysis{}, nil
	})}
	raw, _ := json.Marshal(p)
	validate := func(raw []byte) error { return m.Validate(ctx, jobs.Request{Kind: AudioWaveformKind, Payload: raw}) }
	if err := validate(raw); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]string{
		"unknown":       strings.TrimSuffix(string(raw), "}") + `,"filter":"anull"}`,
		"path":          strings.TrimSuffix(string(raw), "}") + `,"path":"C:/unapproved.wav"}`,
		"case":          strings.Replace(string(raw), `"start_ms"`, `"START_MS"`, 1),
		"null":          strings.Replace(string(raw), `"start_ms":10`, `"start_ms":null`, 1),
		"missing":       strings.Replace(string(raw), `"start_ms":10,`, "", 1),
		"duplicate":     strings.TrimSuffix(string(raw), "}") + `,"start_ms":10}`,
		"wrong-version": strings.Replace(string(raw), `"version":1`, `"version":2`, 1),
		"too-many-bins": strings.Replace(string(raw), `"bins":7`, `"bins":513`, 1),
		"noninteger":    strings.Replace(string(raw), `"start_ms":10`, `"start_ms":10.5`, 1),
		"wrong-id":      strings.Replace(string(raw), p.AssetID, "../escape", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if err := validate([]byte(bad)); !errors.Is(err, jobs.ErrInvalid) {
				t.Fatalf("accepted malformed payload: %v", err)
			}
		})
	}
	bad := p
	bad.SourceSHA256 = strings.Repeat("b", 64)
	raw, _ = json.Marshal(bad)
	if err := validate(raw); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("wrong pin: %v", err)
	}
	// Catalog roles are derived from the actual producer's terminal state,
	// not from the filename or a caller-provided role hint.
	for _, tc := range []struct {
		kind, role string
		state      jobs.State
	}{
		{"media_proxy", "proxy", jobs.Succeeded},
		{"multitrack_preview", "preview", jobs.Succeeded},
		{"media_export", "render", jobs.Succeeded},
		{"media_export", "review", jobs.NeedsReview},
	} {
		t.Run(tc.role, func(t *testing.T) {
			payload := json.RawMessage(`{}`)
			if tc.kind == "media_proxy" {
				// Model a legitimately published legacy stage-less proxy, not
				// an unpinned output whose producer must remain in review.
				source := proxyImport(t, lib, []byte("synthetic original video for waveform role checks"))
				var err error
				payload, err = json.Marshal(proxyPayload{AssetID: source.ID, Height: 360, EndMS: 2000, SourceSHA256: source.SHA256, SourceBytes: source.Bytes, RangeVersion: ProxyRangeVersion, ProfileVersion: ProxyProfileVersion})
				if err != nil {
					t.Fatal(err)
				}
				if err = (ProxyJobs{Library: lib}).Validate(ctx, jobs.Request{Kind: tc.kind, Payload: payload}); err != nil {
					t.Fatalf("invalid proxy fixture source pin: %v", err)
				}
			}
			created, _, err := store.Create(ctx, jobs.Request{Kind: tc.kind, Key: "waveform-role-" + tc.role, Payload: payload})
			if err != nil {
				t.Fatal(err)
			}
			j, err := store.Claim(ctx, time.Minute)
			if err != nil || j.ID != created.ID {
				t.Fatalf("claim producer: %v", err)
			}
			body := []byte("synthetic derivative")
			sum := sha256.Sum256(body)
			output := jobs.Asset{ID: j.ID, Name: "derivative.mp4", Filename: j.ID + ".mp4", Bytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
			if err = os.WriteFile(filepath.Join(lib.Path, output.Filename), body, 0600); err != nil {
				t.Fatal(err)
			}
			a, err := store.AddAssetForJob(ctx, j.ID, j.LeaseToken, output)
			if err != nil {
				t.Fatal(err)
			}
			if err = store.Finish(ctx, j.ID, j.LeaseToken, tc.state, nil, "fixture"); err != nil {
				t.Fatal(err)
			}
			role, err := store.CatalogAsset(ctx, a.ID)
			if err != nil || role.Role != tc.role {
				t.Fatalf("fixture role %s %v", role.Role, err)
			}
			if err = lib.VerifyIntegrity(ctx, a.ID); err != nil {
				t.Fatalf("fixture output digest: %v", err)
			}
			req := p
			req.AssetID = a.ID
			req.SourceBytes = a.Bytes
			req.SourceSHA256 = a.SHA256
			raw, _ := json.Marshal(req)
			if err = validate(raw); !errors.Is(err, jobs.ErrInvalid) {
				t.Fatalf("derivative role accepted: %v", err)
			}
			// A direct queue insertion must not bypass validation at execution.
			w := waveformClaim(t, store, req, "waveform-deny-"+tc.role)
			out := m.Render(ctx, w, nil)
			if out.State == jobs.Succeeded || len(out.Result) != 0 {
				t.Fatalf("derivative result published %+v", out)
			}
			if err = store.Finish(ctx, w.ID, w.LeaseToken, out.State, out.Result, out.Message); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAudioWaveformJobResultAndSourceFences(t *testing.T) {
	for _, mode := range []string{"ok", "no_audio", "prehash", "posthash", "cancel", "stale-lease", "bad-result", "decode-error", "pre-progress-cancel", "post-progress-cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			lib, store, source, p := waveformFixture(t)
			j := waveformClaim(t, store, p, "waveform-"+mode)
			called := 0
			sourcePath := filepath.Join(lib.Path, source.Filename)
			before, err := os.ReadFile(sourcePath)
			if err != nil {
				t.Fatal(err)
			}
			tamper := func() {
				t.Helper()
				changed := append([]byte(nil), before...)
				changed[0] ^= 1
				if err := os.WriteFile(sourcePath, changed, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "prehash" {
				tamper()
			}
			m := AudioWaveformJobs{Library: lib, Engine: waveformEngineFunc(func(c context.Context, path string, r composition.AudioWaveformRequest) (composition.AudioWaveformAnalysis, error) {
				called++
				if path != sourcePath || r != p.request() {
					t.Fatalf("untrusted engine inputs %s %+v", path, r)
				}
				switch mode {
				case "no_audio":
					return composition.AudioWaveformAnalysis{Status: "no_audio", DecoderSHA256: strings.Repeat("a", 64)}, nil
				case "posthash":
					// Keep the same inode, length and recorded mtime. Only
					// the post-decode content digest can detect this change.
					prior, e := os.Stat(sourcePath)
					if e != nil {
						t.Fatal(e)
					}
					tamper()
					if e = os.Chtimes(sourcePath, prior.ModTime(), prior.ModTime()); e != nil {
						t.Fatal(e)
					}
					after, e := os.Stat(sourcePath)
					if e != nil || !os.SameFile(prior, after) || prior.Size() != after.Size() || !prior.ModTime().Equal(after.ModTime()) {
						t.Fatalf("tamper fixture did not preserve identity/size/mtime: %v", e)
					}
				case "cancel":
					if _, e := store.Cancel(c, j.ID); e != nil {
						t.Fatal(e)
					}
				case "stale-lease":
					if e := store.Finish(c, j.ID, j.LeaseToken, jobs.NeedsReview, nil, "lease lost fixture"); e != nil {
						t.Fatal(e)
					}
				case "bad-result":
					a := waveformTestAnalysis(r)
					a.Bins[0].EndSample++
					return a, nil
				case "decode-error":
					return composition.AudioWaveformAnalysis{}, composition.ErrAudioWaveformTiming
				}
				return waveformTestAnalysis(r), nil
			})}
			progress := func(n int) error {
				if mode == "pre-progress-cancel" && n == 10 || mode == "post-progress-cancel" && n == 95 {
					_, e := store.Cancel(ctx, j.ID)
					if e != nil {
						t.Fatal(e)
					}
				}
				return nil
			}
			out := m.Render(ctx, j, progress)
			if mode == "ok" || mode == "no_audio" {
				if out.State != jobs.Succeeded || len(out.Result) == 0 || len(out.Result) > maxAudioWaveformResultBytes {
					t.Fatalf("outcome %+v", out)
				}
				var r AudioWaveformResult
				if json.Unmarshal(out.Result, &r) != nil || r.Version != 1 || r.Profile != composition.AudioWaveformProfile || r.DecoderSHA256 != strings.Repeat("a", 64) ||
					r.AssetID != source.ID || r.SourceSHA256 != source.SHA256 || r.SourceBytes != source.Bytes || r.StartMS != p.StartMS || r.EndMS != p.EndMS || r.RequestedBins != p.Bins {
					t.Fatalf("result pin %+v", r)
				}
				r.Analysis.DecoderSHA256 = r.DecoderSHA256
				if !validAudioWaveformAnalysis(r.Analysis, p) {
					t.Fatal("invalid durable result")
				}
				if mode == "no_audio" && r.Analysis.Status != "no_audio" {
					t.Fatal("invented audio")
				}
				if err = store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
					t.Fatal(err)
				}
				done, e := store.Get(ctx, j.ID)
				if e != nil || done.State != jobs.Succeeded || !bytes.Equal(done.Result, out.Result) {
					t.Fatalf("durable result %v", e)
				}
			} else {
				if out.State == jobs.Succeeded || len(out.Result) != 0 {
					t.Fatalf("unsafe successful result: %+v", out)
				}
				if (mode == "prehash" || mode == "posthash" || mode == "stale-lease") && out.State != jobs.NeedsReview {
					t.Fatalf("identity conflict not quarantined: %+v", out)
				}
				if mode == "prehash" || mode == "pre-progress-cancel" {
					if called != 0 {
						t.Fatal("unverified/canceled source reached decoder")
					}
				}
				if mode == "cancel" || mode == "pre-progress-cancel" || mode == "post-progress-cancel" {
					if out.State != jobs.Canceled {
						t.Fatalf("cancel state %s", out.State)
					}
				}
			}
			if mode != "prehash" && mode != "posthash" {
				got, e := os.ReadFile(sourcePath)
				if e != nil || !bytes.Equal(before, got) {
					t.Fatal("source changed")
				}
			}
			if _, e := store.Asset(ctx, j.ID); !errors.Is(e, jobs.ErrNotFound) {
				t.Fatalf("analysis registered an asset: %v", e)
			}
			entries, e := os.ReadDir(lib.Path)
			if e != nil || len(entries) != 1 || entries[0].Name() != source.Filename {
				t.Fatalf("analysis wrote scratch: %v %v", entries, e)
			}
		})
	}
}
