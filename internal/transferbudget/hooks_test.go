package transferbudget

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
)

func TestAccountingGrantValidationFailsClosed(t *testing.T) {
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	for _, mode := range []string{"denied", "contradictory denial", "replay", "wrong ID", "zero", "excess", "bad rate", "expired"} {
		t.Run(mode, func(t *testing.T) {
			h := &Hooks{
				Clock: func() time.Time { return now },
				Reserve: func(_ context.Context, req Request) (Grant, error) {
					g := Grant{Allowed: true, OperationID: req.OperationID, Bytes: req.Bytes, NotAfter: now.Add(time.Minute)}
					switch mode {
					case "denied":
						return Grant{}, nil
					case "contradictory denial":
						g.Allowed = false
					case "replay":
						return g, errors.New("operation already reserved")
					case "wrong ID":
						g.OperationID = "wrong"
					case "zero":
						g.Bytes = 0
					case "excess":
						g.Bytes++
					case "bad rate":
						g.BytesPerSecond = 1
					case "expired":
						g.NotAfter = now
					}
					return g, nil
				},
				Settle: func(context.Context, string, int64) error { t.Fatal("invalid grant settled"); return nil },
			}
			r, err := h.Begin(context.Background(), resource.Download, 64)
			want := ErrUncertain
			if mode == "denied" {
				want = ErrDenied
			}
			if r != nil || !errors.Is(err, want) {
				t.Fatal("invalid grant", r, err)
			}
		})
	}
}

func TestAccountingSettlementSingleUseCancellationAndClock(t *testing.T) {
	for _, mode := range []string{"cancel", "backward", "expired-zero", "invalid-count", "settlement-error"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var id string
			calls := 0
			h := &Hooks{
				Clock: func() time.Time { return now },
				Reserve: func(_ context.Context, req Request) (Grant, error) {
					id = req.OperationID
					return Grant{Allowed: true, OperationID: id, Bytes: 32, NotAfter: now.Add(time.Minute)}, nil
				},
				Settle: func(c context.Context, op string, n int64) error {
					calls++
					if c.Err() != nil || op != id || n < 0 || n > 32 {
						t.Fatal("bad detached settlement", c.Err(), op, n)
					}
					if mode == "settlement-error" {
						return errors.New("unknown commit")
					}
					return nil
				},
			}
			r, err := h.Begin(ctx, resource.Upload, 64)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Cancel()
			var n int64 = 17
			switch mode {
			case "cancel":
				cancel()
			case "backward":
				now = now.Add(-time.Second)
			case "expired-zero":
				now = now.Add(time.Minute)
				n = 0
			case "invalid-count":
				n = 33
			}
			err = r.Finish(n)
			wantCalls := 1
			switch mode {
			case "cancel":
				if err != nil {
					t.Fatal(err)
				}
			case "expired-zero":
				if !errors.Is(err, ErrExpired) {
					t.Fatal(err)
				}
			default:
				if !errors.Is(err, ErrUncertain) {
					t.Fatal(err)
				}
				if mode != "settlement-error" {
					wantCalls = 0
				}
			}
			if !errors.Is(r.Finish(0), ErrUncertain) || calls != wantCalls {
				t.Fatal("settlement replay", calls, wantCalls)
			}
		})
	}
}
