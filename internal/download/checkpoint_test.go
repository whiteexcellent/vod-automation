package download

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const checkpointTag = `"fixture-validator"`

func durableRequest(t *testing.T, n int64, hls bool) Request {
	t.Helper()
	r := testRequest(t, n)
	if hls {
		r.URL = "https://media.example.test/v/master.m3u8"
		r.Destination = filepath.Join(filepath.Dir(r.Destination), "video.ts")
	}
	r.CheckpointID = "test_job"
	return r
}

func directFixtureResponse(r *http.Request, data []byte, tag string, body io.Reader) *http.Response {
	resp := response(r, 200, int64(len(data)), body)
	if tag != "" {
		resp.Header.Set("ETag", tag)
	}
	return resp
}

func partialDirect(t *testing.T, req Request, data []byte) {
	t.Helper()
	_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Range") != "" {
			t.Fatal("unexpected in-process range retry")
		}
		return directFixtureResponse(r, data, checkpointTag, io.MultiReader(bytes.NewReader(data[:2048]), brokenReader{})), nil
	}))
	if !errors.Is(err, ErrInterrupted) {
		t.Fatalf("interruption: %v", err)
	}
	if _, ok := RetryDelay(err); !ok {
		t.Fatal("transient interruption lost retry classification")
	}
	i, e := InspectCheckpoint(context.Background(), req, false)
	if e != nil || i.State != CheckpointPartial || i.CommittedBytes != 2048 {
		t.Fatalf("partial proof %+v %v", i, e)
	}
}

func resumeDirect(t *testing.T, req Request, data []byte, offset int64) (Result, error) {
	t.Helper()
	return download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Range") == "" {
			return directFixtureResponse(r, data, checkpointTag, brokenReader{}), nil
		}
		if r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", offset) || r.Header.Get("If-Range") != checkpointTag {
			t.Fatalf("wrong range %v", r.Header)
		}
		resp := response(r, 206, int64(len(data))-offset, bytes.NewReader(data[offset:]))
		resp.Header.Set("ETag", checkpointTag)
		resp.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, len(data)-1, len(data)))
		return resp, nil
	}))
}

func requirePublished(t *testing.T, req Request, hls bool, want []byte) CheckpointInspection {
	t.Helper()
	i, err := InspectCheckpoint(context.Background(), req, hls)
	if err != nil || i.State != CheckpointPublished || i.Result.Bytes != int64(len(want)) || i.Result.SHA256 != digestBytes(want) {
		t.Fatalf("published receipt %+v %v", i, err)
	}
	got, err := os.ReadFile(req.Destination)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("incorrect published bytes", err)
	}
	return i
}

func TestDurableDirectInterruptedRestartAndReceiptCleanup(t *testing.T) {
	data := fixture(9000)
	req := durableRequest(t, int64(len(data)), false)
	partialDirect(t, req, data)
	s, _ := checkpointPaths(req, false)
	raw, err := os.ReadFile(s.metadata)
	if err != nil || bytes.Contains(raw, []byte(req.URL)) || bytes.Contains(raw, []byte("fixture-validator")) {
		t.Fatal("checkpoint leaks provider URL or validator", err)
	}
	// A crash can leave data after the last committed prefix. It is discarded
	// only after the prefix and unchanged source have both been verified.
	f, err := os.OpenFile(s.part, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write([]byte("uncommitted tail")); err != nil {
		t.Fatal(err)
	}
	f.Close()
	req.RequireCheckpoint = true
	got, err := resumeDirect(t, req, data, 2048)
	if err != nil || got.SHA256 != digestBytes(data) {
		t.Fatalf("resume %+v %v", got, err)
	}
	requirePublished(t, req, false, data)
	_, err = download(context.Background(), req, roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("published download made network request")
		return nil, nil
	}))
	if !errors.Is(err, ErrDestination) {
		t.Fatal(err)
	}
	if err = CleanupCheckpoint(context.Background(), req, false); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{s.part, s.metadata} {
		if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("sidecar retained after cleanup", err)
		}
	}
	if got, err := os.ReadFile(req.Destination); err != nil || !bytes.Equal(got, data) {
		t.Fatal("cleanup touched final")
	}
}

func TestDurableDirectRejectsTamperAndBindingChangesBeforeNetwork(t *testing.T) {
	for _, name := range []string{"prefix", "truncated", "metadata", "wrong destination", "wrong source", "wrong cap", "hard link"} {
		t.Run(name, func(t *testing.T) {
			data := fixture(9000)
			req := durableRequest(t, int64(len(data)), false)
			partialDirect(t, req, data)
			s, _ := checkpointPaths(req, false)
			switch name {
			case "prefix":
				f, e := os.OpenFile(s.part, os.O_WRONLY, 0600)
				if e != nil {
					t.Fatal(e)
				}
				_, e = f.WriteAt([]byte{0x81}, 1000)
				f.Close()
				if e != nil {
					t.Fatal(e)
				}
			case "truncated":
				if e := os.Truncate(s.part, 1024); e != nil {
					t.Fatal(e)
				}
			case "metadata":
				b, e := os.ReadFile(s.metadata)
				if e != nil {
					t.Fatal(e)
				}
				b = append(b[:len(b)-1], []byte(`,"unexpected":true}`)...)
				if e = os.WriteFile(s.metadata, b, 0600); e != nil {
					t.Fatal(e)
				}
			case "wrong destination":
				req.Destination = filepath.Join(filepath.Dir(req.Destination), "other.mp4")
			case "wrong source":
				req.URL += "-changed"
			case "wrong cap":
				req.MaxBytes++
			case "hard link":
				if e := os.Link(s.part, filepath.Join(filepath.Dir(s.part), "unrelated.bin")); e != nil {
					t.Fatal(e)
				}
			}
			req.RequireCheckpoint = true
			_, err := download(context.Background(), req, roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("invalid checkpoint contacted network")
				return nil, nil
			}))
			if !errors.Is(err, ErrCheckpoint) {
				t.Fatalf("invalid evidence accepted: %v", err)
			}
			if _, ok := RetryDelay(err); ok {
				t.Fatal("integrity failure marked retryable")
			}
			if _, err = os.Stat(s.part); err != nil {
				t.Fatal("review evidence was removed", err)
			}
		})
	}
}

func TestDurableDirectRejectsChangedRemoteBeforeAppending(t *testing.T) {
	for _, name := range []string{"ETag changed", "weak ETag", "length changed", "range 200", "range validator changed", "redirect changed"} {
		t.Run(name, func(t *testing.T) {
			data := fixture(9000)
			req := durableRequest(t, int64(len(data)), false)
			partialDirect(t, req, data)
			s, _ := checkpointPaths(req, false)
			before, _ := os.ReadFile(s.part)
			_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Range") == "" {
					resp := directFixtureResponse(r, data, checkpointTag, brokenReader{})
					switch name {
					case "ETag changed":
						resp.Header.Set("ETag", `"changed"`)
					case "weak ETag":
						resp.Header.Set("ETag", `W/"fixture-validator"`)
					case "length changed":
						resp.ContentLength--
					case "redirect changed":
						resp.StatusCode = 302
						resp.Header.Set("Location", "https://media.example.test/other.mp4")
						if r.URL.Path == "/other.mp4" {
							resp.StatusCode = 200
						}
					}
					return resp, nil
				}
				if name == "range 200" {
					return directFixtureResponse(r, data, checkpointTag, bytes.NewReader(data)), nil
				}
				if name != "range validator changed" {
					t.Fatal("changed source reached range")
				}
				resp := response(r, 206, int64(len(data)-2048), bytes.NewReader(data[2048:]))
				resp.Header.Set("ETag", `"changed"`)
				resp.Header.Set("Content-Range", fmt.Sprintf("bytes 2048-%d/%d", len(data)-1, len(data)))
				return resp, nil
			}))
			if !errors.Is(err, ErrSourceChanged) {
				t.Fatalf("changed source %v", err)
			}
			if _, ok := RetryDelay(err); ok {
				t.Fatal("changed source marked retryable")
			}
			after, e := os.ReadFile(s.part)
			if e != nil || !bytes.Equal(before, after) {
				t.Fatal("changed source altered prefix", e)
			}
		})
	}
}

func TestRequireCheckpointAndInitialReserveDenial(t *testing.T) {
	data := fixture(9000)
	req := durableRequest(t, int64(len(data)), false)
	req.RequireCheckpoint = true
	_, err := download(context.Background(), req, roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("missing checkpoint began download")
		return nil, nil
	}))
	if !errors.Is(err, ErrCheckpoint) {
		t.Fatal(err)
	}
	req.RequireCheckpoint = false
	// Metadata creation succeeds, then the first media-buffer reservation
	// fails. No partial proof may be presented as recoverable downloaded data.
	mediaDenied := false
	req.CheckSpace = func(_ context.Context, n int64) error {
		if n == 512 {
			mediaDenied = true
			return ErrSpace
		}
		return nil
	}
	_, err = download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return directFixtureResponse(r, data, checkpointTag, bytes.NewReader(data)), nil
	}))
	if !errors.Is(err, ErrSpace) || !mediaDenied {
		t.Fatal("first write not stopped", err)
	}
	i, err := InspectCheckpoint(context.Background(), req, false)
	if err != nil || i.State != CheckpointAbsent || i.CommittedBytes != 0 {
		t.Fatalf("empty evidence %+v %v", i, err)
	}
}

func TestDiskReserveDuringDirectTransferAndReadyRecovery(t *testing.T) {
	data := fixture(9000)
	req := durableRequest(t, int64(len(data)), false)
	// Deny the second media write but allow the small checkpoint update.
	req.CheckSpace = func(_ context.Context, n int64) error {
		if n > 8000 {
			return ErrSpace
		}
		return nil
	}
	_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return directFixtureResponse(r, data, checkpointTag, bytes.NewReader(data)), nil
	}))
	if !errors.Is(err, ErrSpace) {
		t.Fatal(err)
	}
	i, e := InspectCheckpoint(context.Background(), req, false)
	if e != nil || i.State != CheckpointPartial || i.CommittedBytes != 512 {
		t.Fatalf("disk prefix %+v %v", i, e)
	}
	req.RequireCheckpoint = true
	req.CheckSpace = nil
	if _, err = resumeDirect(t, req, data, 512); err != nil {
		t.Fatal(err)
	}
	requirePublished(t, req, false, data)
	// Simulate failure after final checkpoint persistence, before publication.
	req = durableRequest(t, int64(len(data)), false)
	mediaSeen := false
	req.CheckSpace = func(_ context.Context, n int64) error {
		if n >= 512 {
			mediaSeen = true
		}
		if n == 0 && mediaSeen {
			return ErrSpace
		}
		return nil
	}
	_, err = download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return directFixtureResponse(r, data, checkpointTag, bytes.NewReader(data)), nil
	}))
	if !errors.Is(err, ErrSpace) {
		t.Fatal(err)
	}
	i, e = InspectCheckpoint(context.Background(), req, false)
	if e != nil || i.State != CheckpointReady || i.Result.SHA256 != digestBytes(data) {
		t.Fatalf("ready %+v %v", i, e)
	}
	req.RequireCheckpoint = true
	req.CheckSpace = nil
	if _, err = download(context.Background(), req, roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("ready recovery contacted provider")
		return nil, nil
	})); err != nil {
		t.Fatal(err)
	}
	requirePublished(t, req, false, data)
}

func TestDurableHLSRestartRevalidatesCompletedSegments(t *testing.T) {
	for _, mode := range []string{"strong", "hash", "changed segment", "changed manifest", "changed validator", "tampered local"} {
		t.Run(mode, func(t *testing.T) {
			a, b := tsFixture(2, 0x31), tsFixture(400, 0x32)
			want := append(bytes.Clone(a), b...)
			req := durableRequest(t, int64(len(want)), true)
			strong := mode != "hash" && mode != "changed segment"
			_, err := downloadHLS(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v/master.m3u8":
					return playlistResponse(r, mediaVOD), nil
				case "/v/a.ts":
					resp := tsResponse(r, a)
					if strong {
						resp.Header.Set("ETag", checkpointTag)
					}
					return resp, nil
				case "/v/b.ts":
					resp := response(r, 200, int64(len(b)), io.MultiReader(bytes.NewReader(b[:tsPacketSize*350]), brokenReader{}))
					resp.Header.Set("Content-Type", "video/mp2t")
					return resp, nil
				default:
					t.Fatal("unexpected request")
					return nil, nil
				}
			}))
			if !errors.Is(err, ErrInterrupted) {
				t.Fatal(err)
			}
			i, e := InspectCheckpoint(context.Background(), req, true)
			if e != nil || i.State != CheckpointPartial || i.CommittedBytes != int64(len(a)) {
				t.Fatalf("HLS partial %+v %v", i, e)
			}
			s, _ := checkpointPaths(req, true)
			before, _ := os.ReadFile(s.part)
			if mode == "tampered local" {
				f, e := os.OpenFile(s.part, os.O_WRONLY, 0600)
				if e != nil {
					t.Fatal(e)
				}
				_, e = f.WriteAt([]byte{0x99}, 20)
				f.Close()
				if e != nil {
					t.Fatal(e)
				}
			}
			req.RequireCheckpoint = true
			calls := []string{}
			got, err := downloadHLS(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls = append(calls, r.URL.Path)
				switch r.URL.Path {
				case "/v/master.m3u8":
					body := mediaVOD
					if mode == "changed manifest" {
						body = strings.Replace(body, "5.125", "5.250", 1)
					}
					return playlistResponse(r, body), nil
				case "/v/a.ts":
					if mode == "changed segment" {
						return tsResponse(r, tsFixture(2, 0x77)), nil
					}
					if strong {
						resp := response(r, 200, int64(len(a)), brokenReader{})
						resp.Header.Set("Content-Type", "video/mp2t")
						resp.Header.Set("ETag", checkpointTag)
						if mode == "changed validator" {
							resp.Header.Set("ETag", `"changed"`)
						}
						return resp, nil
					}
					return tsResponse(r, a), nil
				case "/v/b.ts":
					return tsResponse(r, b), nil
				default:
					t.Fatal("unexpected request")
					return nil, nil
				}
			}))
			if mode == "strong" || mode == "hash" {
				if err != nil || got.SHA256 != digestBytes(want) || got.Segments != 2 || got.DurationMS != 11000 || len(calls) != 3 {
					t.Fatalf("HLS resume %+v %v calls=%v", got, err, calls)
				}
				i = requirePublished(t, req, true, want)
				if i.HLS != got {
					t.Fatal("HLS receipt lost variant proof")
				}
			} else {
				expected := ErrSourceChanged
				if mode == "tampered local" {
					expected = ErrCheckpoint
					if len(calls) != 0 {
						t.Fatal("tamper contacted network")
					}
				}
				if !errors.Is(err, expected) {
					t.Fatalf("unsafe recovery %v calls=%v", err, calls)
				}
				if mode != "tampered local" {
					after, e := os.ReadFile(s.part)
					if e != nil || !bytes.Equal(before, after) {
						t.Fatal("failed source validation altered local bytes", e)
					}
				}
			}
		})
	}
}

// Exit without running defers to model an abruptly terminated process after
// one durable checkpoint and an additional uncommitted media buffer.
type abruptReader struct{ body *bytes.Reader }

func (r abruptReader) Read(p []byte) (int, error) {
	if r.body.Len() == 0 {
		os.Exit(0)
	}
	return r.body.Read(p)
}

func TestDurableCheckpointSurvivesProcessExit(t *testing.T) {
	const total = checkpointInterval + 2*bufferSize
	if dir := os.Getenv("VOD_CHECKPOINT_CRASH_FIXTURE"); dir != "" {
		req := Request{URL: "https://media.example.test/video.mp4", Destination: filepath.Join(dir, "video.mp4"), CheckpointID: "crash_fixture", MaxBytes: total}
		data := fixture(total)
		_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return directFixtureResponse(r, data, checkpointTag, abruptReader{bytes.NewReader(data[:checkpointInterval+bufferSize])}), nil
		}))
		t.Fatalf("child should have exited before transfer returned: %v", err)
	}
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestDurableCheckpointSurvivesProcessExit$")
	cmd.Env = append(os.Environ(), "VOD_CHECKPOINT_CRASH_FIXTURE="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child crash fixture: %v %s", err, out)
	}
	req := Request{URL: "https://media.example.test/video.mp4", Destination: filepath.Join(dir, "video.mp4"), CheckpointID: "crash_fixture", MaxBytes: total, RequireCheckpoint: true}
	i, err := InspectCheckpoint(context.Background(), req, false)
	if err != nil || i.State != CheckpointPartial || i.CommittedBytes < checkpointInterval || i.CommittedBytes >= total {
		t.Fatalf("lost cross-process proof %+v %v", i, err)
	}
	data := fixture(total)
	if _, err = resumeDirect(t, req, data, i.CommittedBytes); err != nil {
		t.Fatal(err)
	}
	requirePublished(t, req, false, data)
}

func TestDurableHLSReserveAndAdvertisedQualityReceipt(t *testing.T) {
	a, b := tsFixture(2, 0x31), tsFixture(400, 0x32)
	want := append(bytes.Clone(a), b...)
	req := durableRequest(t, int64(len(want)), true)
	req.QualityHeight = 720
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000,RESOLUTION=1280x720,FRAME-RATE=60\nselected.m3u8\n"
	req.CheckSpace = func(_ context.Context, n int64) error {
		if n >= 65000 {
			return ErrSpace
		}
		return nil
	}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v/master.m3u8":
			return playlistResponse(r, master), nil
		case "/v/selected.m3u8":
			return playlistResponse(r, mediaVOD), nil
		case "/v/a.ts":
			return tsResponse(r, a), nil
		case "/v/b.ts":
			return tsResponse(r, b), nil
		default:
			t.Fatal("unexpected fixture request")
			return nil, nil
		}
	})
	if _, err := downloadHLS(context.Background(), req, transport); !errors.Is(err, ErrSpace) {
		t.Fatal(err)
	}
	i, err := InspectCheckpoint(context.Background(), req, true)
	if err != nil || i.State != CheckpointPartial || i.CommittedBytes != int64(len(a)) {
		t.Fatalf("HLS reserve proof %+v %v", i, err)
	}
	req.RequireCheckpoint = true
	req.CheckSpace = nil
	got, err := downloadHLS(context.Background(), req, transport)
	if err != nil || got.Width != 1280 || got.Height != 720 || got.FPS != 60 || got.Bandwidth != 1000 {
		t.Fatalf("HLS quality proof %+v %v", got, err)
	}
	i = requirePublished(t, req, true, want)
	if i.HLS != got {
		t.Fatal("receipt did not retain advertised quality")
	}
	// The destination is a hard link to the verified part. Mutation of either
	// name must invalidate publication proof before reconciliation or cleanup.
	f, e := os.OpenFile(req.Destination, os.O_WRONLY, 0600)
	if e != nil {
		t.Fatal(e)
	}
	_, e = f.WriteAt([]byte{0x99}, 20)
	f.Close()
	if e != nil {
		t.Fatal(e)
	}
	if _, err = InspectCheckpoint(context.Background(), req, true); !errors.Is(err, ErrCheckpoint) {
		t.Fatal("tampered final accepted", err)
	}
	if err = CleanupCheckpoint(context.Background(), req, true); !errors.Is(err, ErrCheckpoint) {
		t.Fatal("cleanup accepted tampered final", err)
	}
}

func TestDurableConcurrentUseCannotObserveOrMutateActiveJob(t *testing.T) {
	data := fixture(9000)
	req := durableRequest(t, int64(len(data)), false)
	_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if _, e := InspectCheckpoint(context.Background(), req, false); !errors.Is(e, ErrCheckpoint) {
			t.Fatal("active lock not respected", e)
		}
		if _, e := download(context.Background(), req, roundTripFunc(func(*http.Request) (*http.Response, error) { t.Fatal("second job accessed network"); return nil, nil })); !errors.Is(e, ErrCheckpoint) {
			t.Fatal("second invocation entered active job", e)
		}
		return directFixtureResponse(r, data, checkpointTag, bytes.NewReader(data)), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	requirePublished(t, req, false, data)
}
