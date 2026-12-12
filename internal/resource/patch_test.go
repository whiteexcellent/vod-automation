package resource

import (
	"encoding/json"
	"strings"
	"testing"
)

func patchFixture() Settings {
	return Settings{
		Profile: "custom", DownloadBytesPerSecond: 131072, UploadBytesPerSecond: 262144,
		Custom:   CustomSettings{Threads: 4, ConcurrentJobs: 2, ProcessPriority: "idle", ProxyHeight: 720},
		Transfer: TransferSettings{DailyBytes: 1000, MonthlyBytes: 10000, TimeZone: "UTC", WindowEnabled: true, StartMinute: 60, EndMinute: 120, BlockMetered: true, LiveBytesPerSecond: 65536},
	}
}

func TestSettingsStrictDecode(t *testing.T) {
	want := patchFixture()
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := DecodeSettings(raw); err != nil || got != want {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	if got, err := DecodeSettings([]byte(`{"profile":"eco"}`)); err != nil || got != (Settings{Profile: "eco"}) {
		t.Fatalf("legacy: %+v %v", got, err)
	}
	for _, raw := range []string{
		`{}`, `null`, `[]`, `{"profile":null}`, `{"Profile":"eco"}`,
		`{"profile":"eco","profile":"eco"}`, `{"profile":"eco","pro\u0066ile":"eco"}`,
		`{"profile":"eco","extra":1}`, `{"profile":"eco","expected_revision":1}`,
		`{"profile":"eco","download_bytes_per_second":null}`,
		`{"profile":"eco","download_bytes_per_second":1}`,
		`{"profile":"eco","download_bytes_per_second":65536.0}`,
		`{"profile":"eco","custom":null}`, `{"profile":"eco","custom":[]}`,
		`{"profile":"eco","custom":{"threads":null}}`,
		`{"profile":"eco","custom":{"Threads":4}}`,
		`{"profile":"eco","custom":{"threads":4,"threads":4}}`,
		`{"profile":"eco","custom":{"threads":9}}`,
		`{"profile":"eco","transfer":{"daily_bytes":-1}}`,
		`{"profile":"eco","transfer":{"window_enabled":true,"start_minute":0,"end_minute":0}}`,
		`{"profile":"eco","transfer":{"block_metered":null}}`,
		`{"profile":"eco","transfer":{"block_metered":true,"block_metered":false}}`,
		`{"profile":"eco","transfer":{"time_zone":"Local"}}`,
		`{"profile":"eco","transfer":{"unknown":true}}`,
		`{"profile":"eco"} {}`, `{"profile":"eco"} trailing`,
		`{"profile":"eco"}` + strings.Repeat(" ", MaxSettingsJSONBytes),
		"{\"profile\":\"eco\",\"custom\":{\"process_priority\":\"\xff\"}}",
	} {
		if got, err := DecodeSettings([]byte(raw)); err == nil {
			t.Fatalf("accepted invalid full settings %q: %+v", raw, got)
		}
	}
}

func TestPatchPresenceAndExplicitReset(t *testing.T) {
	base := patchFixture()
	for _, tc := range []struct {
		raw    string
		change func(*Settings)
		rev    int64
		modern bool
	}{
		{`{"profile":"eco"}`, func(s *Settings) { s.Profile = "eco" }, 0, false},
		{`{"download_bytes_per_second":0}`, func(s *Settings) { s.DownloadBytesPerSecond = 0 }, 0, false},
		{`{"expected_revision":0,"custom":{"threads":0,"process_priority":""},"transfer":{"daily_bytes":0,"block_metered":false}}`, func(s *Settings) {
			s.Custom.Threads, s.Custom.ProcessPriority = 0, ""
			s.Transfer.DailyBytes, s.Transfer.BlockMetered = 0, false
		}, 0, true},
		{`{"expected_revision":3,"transfer":{"end_minute":60,"window_enabled":false},"custom":{}}`, func(s *Settings) {
			s.Transfer.EndMinute, s.Transfer.WindowEnabled = 60, false
		}, 3, true},
		{`{"expected_revision":9007199254740991,"transfer":{"time_zone":"","live_bytes_per_second":0},"upload_bytes_per_second":0}`, func(s *Settings) {
			s.Transfer.TimeZone, s.Transfer.LiveBytesPerSecond, s.UploadBytesPerSecond = "", 0, 0
		}, MaxRevision, true},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			raw := []byte(tc.raw)
			p, err := DecodePatch(raw)
			if err != nil {
				t.Fatal(err)
			}
			rev, modern := p.ExpectedRevision()
			if rev != tc.rev || modern != tc.modern {
				t.Fatalf("revision: %d %v", rev, modern)
			}
			// The caller may release or reuse its original request buffer.
			clear(raw)
			want := base
			tc.change(&want)
			if got, err := p.Apply(base); err != nil || got != want || base != patchFixture() {
				t.Fatalf("merge: %+v want %+v err %v", got, want, err)
			}
		})
	}
}

func TestPatchRejectsMalformedAndInvalidMerge(t *testing.T) {
	for _, raw := range []string{
		`{}`, `null`, `[]`, `{"expected_revision":0}`, `{"expected_revision":0,"custom":{}}`,
		`{"profile":null}`, `{"PROFILE":"eco"}`, `{"profile":"eco","profile":"balanced"}`,
		`{"profile":"eco","data_id":"x"}`, `{"profile":"eco","unknown":1}`,
		`{"profile":"eco","custom":{}}`, `{"transfer":{"daily_bytes":1}}`,
		`{"expected_revision":null,"profile":"eco"}`, `{"expected_revision":-1,"profile":"eco"}`,
		`{"expected_revision":9007199254740992,"profile":"eco"}`,
		`{"expected_revision":"0","profile":"eco"}`, `{"expected_revision":0.0,"profile":"eco"}`,
		`{"expected_revision":0,"expected_revision":0,"profile":"eco"}`,
		`{"expected_revision":0,"custom":null}`, `{"expected_revision":0,"custom":{"threads":null}}`,
		`{"expected_revision":0,"custom":{"threads":1,"thr\u0065ads":2}}`,
		`{"expected_revision":0,"custom":{"THREADS":1}}`,
		`{"expected_revision":0,"custom":{"threads":"1"}}`,
		`{"expected_revision":0,"transfer":{"block_metered":0}}`,
		`{"expected_revision":0,"transfer":{"window_enabled":null}}`,
		`{"expected_revision":0,"transfer":{"daily_bytes":1,"daily_bytes":2}}`,
		`{"expected_revision":0,"transfer":{"daily_bytes":9223372036854775808}}`,
		`{"expected_revision":0,"transfer":{"wrong":1}}`,
		`{"profile":"eco"} {}`, `{"profile":"eco"}` + strings.Repeat(" ", MaxSettingsJSONBytes),
	} {
		if _, err := DecodePatch([]byte(raw)); err == nil {
			t.Fatalf("accepted malformed patch %q", raw)
		}
	}
	for _, raw := range []string{
		`{"profile":"bad"}`, `{"download_bytes_per_second":1}`,
		`{"expected_revision":0,"custom":{"threads":9}}`,
		`{"expected_revision":0,"transfer":{"end_minute":60}}`,
		`{"expected_revision":0,"transfer":{"time_zone":"Local"}}`,
		`{"expected_revision":0,"transfer":{"daily_bytes":-1}}`,
	} {
		p, err := DecodePatch([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := p.Apply(patchFixture()); err == nil {
			t.Fatalf("accepted invalid merge %q: %+v", raw, got)
		}
	}
	if _, err := (Patch{}).Apply(patchFixture()); err == nil {
		t.Fatal("accepted zero-value patch")
	}
}
