package diagnostics

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustLog(t *testing.T, c Config) *Log {
	t.Helper()
	l, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	return l
}
func record(t *testing.T, l *Log, op Operation, c Code, cor Correlation) {
	t.Helper()
	if err := l.Record(op, c, cor); err != nil {
		t.Fatal(err)
	}
}
func snap(t *testing.T, l *Log, s Selection) Snapshot {
	t.Helper()
	out, err := l.Snapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestClosedVocabularyAndSelection(t *testing.T) {
	l := mustLog(t, Config{})
	for _, bad := range []Config{{-1, 1}, {1, 0}, {0, 1}, {MaxSegments + 1, 1}, {1, MaxEventsPerSegment + 1}, {math.MaxInt, math.MaxInt}} {
		if _, err := New(bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("config accepted: %v", bad)
		}
	}
	for _, op := range []Operation{0, Provider + 1, 255} {
		if l.Record(op, Started, Correlation{}) != ErrInvalid || Mask(op) != 0 {
			t.Fatalf("invalid operation accepted: %v", op)
		}
	}
	for _, code := range []Code{0, NeedsReview + 1, 255} {
		if l.Record(Core, code, Correlation{}) != ErrInvalid {
			t.Fatalf("invalid code accepted: %v", code)
		}
	}
	for _, s := range []Selection{{}, {Mask(Core), 0, false}, {0, 1, false}, {OperationMask(1 << 15), 1, false}, {AllOperations, MaxEvents + 1, false}, {AllOperations, -1, false}} {
		if _, err := l.Snapshot(s); err != ErrInvalid {
			t.Fatalf("invalid selection accepted: %v", s)
		}
	}
	if l.Stats() != (Stats{}) {
		t.Fatal("invalid calls mutated state")
	}
	var zero Log
	if zero.Record(Core, Started, Correlation{}) != ErrUnavailable {
		t.Fatal("zero log accepted")
	}
	if _, err := zero.Snapshot(Selection{Mask(Core), 1, false}); err != ErrUnavailable {
		t.Fatal("zero log exported")
	}
}

func TestPrivacyByConstruction(t *testing.T) {
	l := mustLog(t, Config{})
	// JSON cannot set the private correlation nonce, even with malicious
	// field names or content. No generic event-map API exists.
	payload := `{"nonce":"Bearer TEST-SECRET","correlation":"https://private.invalid/?token=secret","path":"C:\\PRIVATE\\chat.txt","chat":"PRIVATE CHAT","Nonce":[1,2,3]}`
	var forged Correlation
	if err := json.Unmarshal([]byte(payload), &forged); err != nil || forged != (Correlation{}) {
		t.Fatal("caller-injected correlation accepted")
	}
	c, err := NewCorrelation()
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewCorrelation()
	if err != nil || c == d {
		t.Fatal("correlation not independent")
	}
	record(t, l, Archive, Started, c)
	record(t, l, Provider, Failed, d)
	record(t, l, Archive, Completed, forged)
	selection := Selection{Mask(Archive), MaxEvents, false}
	out := snap(t, l, selection)
	if len(out.Events) != 2 || out.Events[0].Correlation != "" || out.Events[1].Correlation != "" || !reflect.DeepEqual(out.Operations, []string{"archive"}) {
		t.Fatalf("unexpected selection: %+v", out)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"TEST-SECRET", "private.invalid", "PRIVATE", "token=", "chat", "provider", "correlation\":\""} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("unexpected field %q", forbidden)
		}
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for k := range fields {
		switch k {
		case "version", "operations", "includes_correlation", "truncated", "events":
		default:
			t.Fatalf("extra key %s", k)
		}
	}
	var events []map[string]json.RawMessage
	if err = json.Unmarshal(fields["events"], &events); err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if len(e) != 4 {
			t.Fatalf("unexpected event keys: %v", e)
		}
		for _, k := range []string{"sequence", "time_utc", "operation", "code"} {
			if _, ok := e[k]; !ok {
				t.Fatalf("missing %s", k)
			}
		}
	}
	selection.IncludeCorrelation = true
	out = snap(t, l, selection)
	if !regexp.MustCompile("^[a-f0-9]{32}$").MatchString(out.Events[0].Correlation) || out.Events[1].Correlation != "" {
		t.Fatal("bad optional correlation")
	}
	if _, err = time.Parse(time.RFC3339Nano, out.Events[0].TimeUTC); err != nil || !strings.HasSuffix(out.Events[0].TimeUTC, "Z") {
		t.Fatal("non-UTC timestamp")
	}
	out.Events[0].Operation = "attacker supplied"
	if snap(t, l, selection).Events[0].Operation != "archive" {
		t.Fatal("snapshot mutates source")
	}
}

func TestRotationNewestAndTruncation(t *testing.T) {
	l := mustLog(t, Config{2, 3})
	for i := 0; i < 7; i++ {
		record(t, l, Core, Started, Correlation{})
	}
	if got := l.Stats(); got != (Stats{Retained: 4, Evicted: 3}) {
		t.Fatalf("stats %+v", got)
	}
	out := snap(t, l, Selection{AllOperations, MaxEvents, false})
	if len(out.Events) != 4 || out.Events[0].Sequence != 4 || out.Events[3].Sequence != 7 || out.Truncated {
		t.Fatalf("rotation %+v", out)
	}
	record(t, l, Archive, Failed, Correlation{})
	out = snap(t, l, Selection{Mask(Core), 2, false})
	if len(out.Events) != 2 || out.Events[0].Sequence != 6 || out.Events[1].Sequence != 7 || !out.Truncated {
		t.Fatalf("selection %+v", out)
	}
	out = snap(t, l, Selection{Mask(Archive), 1, false})
	if out.Truncated || len(out.Events) != 1 || out.Events[0].Sequence != 8 {
		t.Fatalf("exact count %+v", out)
	}
}

func TestAgeAndSequenceExhaustion(t *testing.T) {
	l := mustLog(t, Config{1, 3})
	record(t, l, Core, Started, Correlation{})
	l.segments[0][0].at = time.Now().Add(-MaxEventAge - time.Second)
	record(t, l, Core, Completed, Correlation{})
	if got := l.Stats(); got != (Stats{1, 1}) {
		t.Fatalf("expired event retained: %+v", got)
	}
	l.segments[0][0].at = time.Now().Add(-MaxEventAge)
	if got := snap(t, l, Selection{AllOperations, 3, false}); len(got.Events) != 0 {
		t.Fatal("snapshot exposed expired event")
	}
	l.sequence = math.MaxUint64
	if l.Record(Core, Started, Correlation{}) != ErrUnavailable {
		t.Fatal("sequence wrapped")
	}
}

func TestBoundedConcurrentLog(t *testing.T) {
	l := mustLog(t, Config{MaxSegments, MaxEventsPerSegment})
	c, err := NewCorrelation()
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 512; j++ {
				if e := l.Record(Authentication, IntegrityMismatch, c); e != nil {
					t.Error(e)
					return
				}
				if j%64 == 0 {
					if _, e := l.Snapshot(Selection{AllOperations, MaxEvents, true}); e != nil {
						t.Error(e)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	s := l.Stats()
	if s.Retained > MaxEvents || uint64(s.Retained)+s.Evicted != 2048 {
		t.Fatalf("invalid bounded counters: %+v", s)
	}
	out := snap(t, l, Selection{AllOperations, MaxEvents, true})
	if len(out.Events) != s.Retained {
		t.Fatal("inconsistent snapshot")
	}
	for i, e := range out.Events {
		if i > 0 && e.Sequence <= out.Events[i-1].Sequence {
			t.Fatal("out of order")
		}
	}
	raw, err := json.Marshal(out)
	if err != nil || len(raw)+1 > MaxSnapshotBytes {
		t.Fatalf("maximum snapshot size %d err=%v", len(raw), err)
	}
}
