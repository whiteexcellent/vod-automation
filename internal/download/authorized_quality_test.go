package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuthorizedQualityMalformedHLSBeforeMedia(t *testing.T) {
	master := func(attrs string) string {
		return "#EXTM3U\n#EXT-X-STREAM-INF:" + attrs + "\nvariant.m3u8\n"
	}
	media := func(version, target, duration string) string {
		return "#EXTM3U\n" + version + "#EXT-X-TARGETDURATION:" + target + "\n#EXTINF:" + duration + ",\na.ts\n#EXT-X-ENDLIST\n"
	}
	for _, tc := range []struct{ name, body string }{
		{"average exceeds peak", master("BANDWIDTH=1000,AVERAGE-BANDWIDTH=1001,RESOLUTION=1280x720,FRAME-RATE=60")},
		{"invalid fractional FPS", master("BANDWIDTH=1000,FRAME-RATE=59.9401")},
		{"invalid codec tokens", master(`BANDWIDTH=1000,CODECS="avc1..640028,mp4a.40.2"`)},
		{"duplicate codec tokens", master(`BANDWIDTH=1000,CODECS="avc1.640028,avc1.640028"`)},
		{"empty codec token", master(`BANDWIDTH=1000,CODECS="avc1.640028,"`)},
		{"ambiguous equal pixel area", master("BANDWIDTH=1000,RESOLUTION=1280x720,FRAME-RATE=60") + "#EXT-X-STREAM-INF:BANDWIDTH=2000,RESOLUTION=720x1280,FRAME-RATE=60\nportrait.m3u8\n"},
		{"fractional legacy version", media("#EXT-X-VERSION:2\n", "4", "3.5")},
		{"fractional implicit version", media("", "4", "3.5")},
		{"submillisecond segment", media("#EXT-X-VERSION:3\n", "1", "0.000001")},
		{"segment longer than target", media("#EXT-X-VERSION:3\n", "3", "3.500")},
		{"segment over day", media("#EXT-X-VERSION:3\n", "86400", "86400.001")},
		{"bare carriage return", strings.Replace(media("", "2", "2"), "#EXTINF:2,", "#EXTINF:2,malformed\rtitle", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, durable := range []bool{false, true} {
				req := hlsRequest(t, 64<<10)
				if durable {
					req.CheckpointID = "quality_invalid"
				}
				calls := 0
				_, err := downloadHLS(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					if calls != 1 {
						t.Fatal("malformed advertisement caused a media request")
					}
					return playlistResponse(r, tc.body), nil
				}))
				if !errors.Is(err, ErrUnsupportedHLS) || calls != 1 {
					t.Fatalf("durable=%v error=%v calls=%d", durable, err, calls)
				}
				if durable {
					proof, e := InspectCheckpoint(context.Background(), req, true)
					if e != nil || proof.State != CheckpointAbsent || proof.CommittedBytes != 0 {
						t.Fatalf("unexpected checkpoint %+v %v", proof, e)
					}
				} else {
					assertClean(t, req, false)
				}
				if _, e := os.Stat(req.Destination); !errors.Is(e, os.ErrNotExist) {
					t.Fatalf("invalid media published: %v", e)
				}
			}
		})
	}
}

func TestAuthorizedQualityHLSRejectsOutOfPacketAdaptationFields(t *testing.T) {
	for _, fields := range [][]byte{{1, 0x10}, {2, 0x02, 0xff}, {2, 0x01, 0xff}} {
		packet := tsFixture(1, 0x55)
		packet[3] = 0x30
		copy(packet[4:], fields)
		req := hlsRequest(t, int64(len(packet)))
		_, err := downloadHLS(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, ".m3u8") {
				return playlistResponse(r, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\na.ts\n#EXT-X-ENDLIST\n"), nil
			}
			return tsResponse(r, packet), nil
		}))
		if !errors.Is(err, ErrUnsupportedHLS) {
			t.Fatalf("malformed adaptation accepted: %x %v", fields, err)
		}
		assertClean(t, req, false)
	}
}

func TestAuthorizedQualityHLSResumeRejectsChangedAdvertisement(t *testing.T) {
	a, b := tsFixture(2, 0x12), tsFixture(400, 0x34)
	want := append(bytes.Clone(a), b...)
	req := durableRequest(t, int64(len(want)), true)
	req.QualityHeight = 720
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000,AVERAGE-BANDWIDTH=900,RESOLUTION=1280x720,FRAME-RATE=59.940,CODECS=\"avc1.640028,mp4a.40.2\"\nselected.m3u8\n"
	req.CheckSpace = func(_ context.Context, n int64) error {
		if n >= 65000 {
			return ErrSpace
		}
		return nil
	}
	var paths []string
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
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
			return nil, fmt.Errorf("unexpected fixture request")
		}
	})
	ctx := context.Background()
	if _, err := downloadHLS(ctx, req, transport); !errors.Is(err, ErrSpace) {
		t.Fatal(err)
	}
	proof, err := InspectCheckpoint(ctx, req, true)
	if err != nil || proof.State != CheckpointPartial || proof.CommittedBytes != int64(len(a)) {
		t.Fatalf("ordered prefix %+v %v", proof, err)
	}
	req.CheckSpace = nil
	req.RequireCheckpoint = true
	original := master
	master = strings.Replace(master, "59.940", "30.000", 1)
	paths = nil
	if _, err = downloadHLS(ctx, req, transport); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("changed quality was accepted: %v", err)
	}
	if len(paths) != 2 {
		t.Fatalf("changed advertisement re-requested segments: %v", paths)
	}
	if after, e := InspectCheckpoint(ctx, req, true); e != nil || after != proof {
		t.Fatalf("changed quality altered prefix %+v %v", after, e)
	}
	master = original
	paths = nil
	got, err := downloadHLS(ctx, req, transport)
	if err != nil || got.Width != 1280 || got.Height != 720 || got.FPS != 59.94 || got.DurationMS != 11000 {
		t.Fatalf("resume %+v %v", got, err)
	}
	if strings.Join(paths, ",") != "/v/master.m3u8,/v/selected.m3u8,/v/a.ts,/v/b.ts" {
		t.Fatalf("incorrect segment order %v", paths)
	}
	if complete := requirePublished(t, req, true, want); complete.HLS != got {
		t.Fatal("final receipt differs from selected advertisement")
	}
}

func TestAuthorizedQualityDirectRejectsMalformedExtendedAtom(t *testing.T) {
	for _, durable := range []bool{false, true} {
		for _, atom := range []byte{8, 16} {
			data := fixture(128)
			copy(data[:16], []byte{0, 0, 0, 1, 'f', 't', 'y', 'p', 0, 0, 0, 0, 0, 0, 0, atom})
			req := testRequest(t, int64(len(data)))
			if durable {
				req.CheckpointID = "quality_direct"
			}
			got, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return response(r, 200, int64(len(data)), bytes.NewReader(data)), nil
			}))
			if atom == 8 {
				if !errors.Is(err, ErrUnsupportedMedia) {
					t.Fatalf("invalid extended atom accepted: %v", err)
				}
				if _, err := os.Stat(req.Destination); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("invalid media published", err)
				}
				continue
			}
			digest := sha256.Sum256(data)
			actual, readErr := os.ReadFile(req.Destination)
			if err != nil || readErr != nil || got.SHA256 != hex.EncodeToString(digest[:]) || !bytes.Equal(actual, data) {
				t.Fatalf("valid direct bytes changed: %+v %v %v", got, err, readErr)
			}
		}
	}
}

func TestAuthorizedQualityNonDurablePublicationRechecksReserve(t *testing.T) {
	for _, hls := range []bool{false, true} {
		t.Run(fmt.Sprintf("hls=%t", hls), func(t *testing.T) {
			data := fixture(2048)
			req := testRequest(t, int64(len(data)))
			if hls {
				data = tsFixture(3, 0x13)
				req = hlsRequest(t, int64(len(data)))
			}
			zeroChecks, bytesChecks := 0, 0
			req.CheckSpace = func(_ context.Context, n int64) error {
				if n == 0 {
					zeroChecks++
					if zeroChecks == 2 {
						return ErrSpace
					}
				} else {
					bytesChecks++
				}
				return nil
			}
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if hls {
					if strings.HasSuffix(r.URL.Path, ".m3u8") {
						return playlistResponse(r, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\na.ts\n#EXT-X-ENDLIST\n"), nil
					}
					return tsResponse(r, data), nil
				}
				return response(r, 200, int64(len(data)), bytes.NewReader(data)), nil
			})
			var err error
			if hls {
				_, err = downloadHLS(context.Background(), req, transport)
			} else {
				_, err = download(context.Background(), req, transport)
			}
			if !errors.Is(err, ErrSpace) || zeroChecks != 2 || bytesChecks < 1 {
				t.Fatalf("missing reserve fence: %v zero=%d write=%d", err, zeroChecks, bytesChecks)
			}
			assertClean(t, req, false)
			if _, e := os.Stat(filepath.Dir(req.Destination)); e != nil {
				t.Fatal(e)
			}
		})
	}
}
