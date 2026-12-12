package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func overlaySealProxy(t *testing.T, s *Store, source Asset, key string) (Job, json.RawMessage, json.RawMessage, Asset, json.RawMessage) {
	t.Helper()
	ctx := context.Background()
	j, pin := atomicRoleProxyClaim(t, s, source, key)
	receipt, a, result := proxyStageProof(t, j, source)
	if err := s.PrepareProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	if err := s.SealProxyStage(ctx, j.ID, j.LeaseToken, pin, receipt); err != nil {
		t.Fatal(err)
	}
	return j, pin, receipt, a, result
}

func overlayProxyResultAsset(t *testing.T, raw json.RawMessage, a Asset) json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	fields["asset"], _ = json.Marshal(a)
	result, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func overlayStageEvidence(t *testing.T, s *Store, j Job, pin, receipt json.RawMessage) {
	t.Helper()
	gotPin, gotReceipt, err := s.ProxyStage(context.Background(), j.ID)
	wantPin, e := proxyStageObject(pin, 4096)
	wantReceipt, f := proxyStageObject(receipt, proxyStageReceiptLimit)
	if err != nil || e != nil || f != nil || !bytes.Equal(gotPin, wantPin) || !bytes.Equal(gotReceipt, wantReceipt) {
		t.Fatalf("sealed evidence changed: %v %v %v", err, e, f)
	}
}

func overlayAssertRole(t *testing.T, s *Store, a Asset, role string) {
	t.Helper()
	got, err := s.CatalogAsset(context.Background(), a.ID)
	if err != nil || got.Role != role || !gcSameAsset(got.Asset, a) {
		t.Fatalf("catalog role/identity mismatch: %+v %v", got, err)
	}
}

func overlayAssertReview(t *testing.T, s *Store, id string) Job {
	t.Helper()
	j, err := s.Get(context.Background(), id)
	if err != nil || j.State != NeedsReview || len(j.Result) != 0 || j.LeaseToken != "" {
		t.Fatalf("expected review without success result: %+v %v", j, err)
	}
	return j
}

func TestP0ProxyPublicationOverlay(t *testing.T) {
	ctx := context.Background()
	t.Run("role-change-before-registration", func(t *testing.T) {
		s := testStore(t)
		source := atomicRoleProducer(t, s)
		j, pin, receipt, a, result := overlaySealProxy(t, s, source, "pre-registration")
		for _, tc := range []struct {
			kind     string
			state    State
			canceled bool
			role     string
		}{
			{"media_proxy", Succeeded, false, "proxy"},
			{"multitrack_preview", Succeeded, false, "preview"},
			{"media_export", NeedsReview, false, "review"},
			{"media_export", Succeeded, true, "review"},
		} {
			atomicRoleChange(t, s, source, tc.kind, tc.state, tc.canceled, tc.role)
			if _, err := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, a); !errors.Is(err, ErrConflict) {
				t.Fatalf("%s source registered: %v", tc.role, err)
			}
			if _, err := s.Asset(ctx, j.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("blocked registration wrote row: %v", err)
			}
			overlayStageEvidence(t, s, j, pin, receipt)
		}
		if err := s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, result, ""); err != nil {
			t.Fatal(err)
		}
		review := overlayAssertReview(t, s, j.ID)
		if _, err := s.ReconcileProxyStage(ctx, review, pin, receipt, a, result); !errors.Is(err, ErrConflict) {
			t.Fatalf("ineligible sealed recovery: %v", err)
		}
		atomicRoleChange(t, s, source, "media_export", Succeeded, false, "render")
		done, err := s.ReconcileProxyStage(ctx, review, pin, receipt, a, result)
		if err != nil || done.State != Succeeded || done.Attempts != j.Attempts {
			t.Fatalf("valid sealed recovery: %+v %v", done, err)
		}
		registered, err := s.Asset(ctx, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		overlayAssertRole(t, s, registered, "proxy")
		if _, err = s.ReconcileProxyStage(ctx, review, pin, receipt, a, result); !errors.Is(err, ErrConflict) {
			t.Fatalf("stale recovery accepted: %v", err)
		}
	})
	t.Run("role-change-after-registration", func(t *testing.T) {
		s := testStore(t)
		source := atomicRoleProducer(t, s)
		j, pin, receipt, a, result := overlaySealProxy(t, s, source, "post-registration")
		registered, err := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, a)
		if err != nil {
			t.Fatal(err)
		}
		overlayAssertRole(t, s, registered, "review")
		result = overlayProxyResultAsset(t, result, registered)
		atomicRoleChange(t, s, source, "media_proxy", Succeeded, false, "proxy")
		if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, result, ""); err != nil {
			t.Fatal(err)
		}
		review := overlayAssertReview(t, s, j.ID)
		overlayStageEvidence(t, s, j, pin, receipt)
		overlayAssertRole(t, s, registered, "review")
		if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, result, ""); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("terminal replay: %v", err)
		}
		if _, err = s.ReconcileProxyStage(ctx, review, pin, receipt, registered, result); !errors.Is(err, ErrConflict) {
			t.Fatalf("ineligible recovery: %v", err)
		}
		atomicRoleChange(t, s, source, "media_export", Succeeded, false, "render")
		done, err := s.ReconcileProxyStage(ctx, review, pin, receipt, registered, result)
		if err != nil || done.State != Succeeded {
			t.Fatalf("recovery %+v %v", done, err)
		}
		overlayAssertRole(t, s, registered, "proxy")
	})
	t.Run("valid-registration-finish-replay", func(t *testing.T) {
		s := testStore(t)
		source := atomicRoleProducer(t, s)
		j, pin, receipt, a, result := overlaySealProxy(t, s, source, "valid")
		registered, err := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, a)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.AddAssetForJob(ctx, j.ID, j.LeaseToken, a); err == nil {
			t.Fatal("duplicate registration succeeded")
		}
		overlayAssertRole(t, s, registered, "review")
		result = overlayProxyResultAsset(t, result, registered)
		if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, result, ""); err != nil {
			t.Fatal(err)
		}
		done, err := s.Get(ctx, j.ID)
		if err != nil || done.State != Succeeded || !bytes.Equal(done.Result, result) || done.Progress != 100 {
			t.Fatalf("valid terminal result %+v %v", done, err)
		}
		overlayAssertRole(t, s, registered, "proxy")
		if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, result, ""); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("stale terminal replay: %v", err)
		}
		overlayStageEvidence(t, s, j, pin, receipt)
	})
	t.Run("cancellation-before-registration", func(t *testing.T) {
		s := testStore(t)
		source := atomicRoleProducer(t, s)
		j, pin, receipt, a, result := overlaySealProxy(t, s, source, "cancel-before")
		if _, err := s.Cancel(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, a); !errors.Is(err, ErrCancelRequested) {
			t.Fatalf("canceled register: %v", err)
		}
		if err := s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, result, ""); err != nil {
			t.Fatal(err)
		}
		review := overlayAssertReview(t, s, j.ID)
		if !review.CancelRequested {
			t.Fatal("lost cancellation")
		}
		overlayStageEvidence(t, s, j, pin, receipt)
		if _, err := s.Asset(ctx, j.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("canceled registration survived: %v", err)
		}
		if _, err := s.ReconcileProxyStage(ctx, review, pin, receipt, a, result); !errors.Is(err, ErrConflict) {
			t.Fatalf("canceled recovery: %v", err)
		}
	})
	t.Run("cancellation-after-registration", func(t *testing.T) {
		s := testStore(t)
		source := atomicRoleProducer(t, s)
		j, pin, receipt, a, result := overlaySealProxy(t, s, source, "cancel-after")
		registered, err := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, a)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.Cancel(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
		result = overlayProxyResultAsset(t, result, registered)
		if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, result, ""); err != nil {
			t.Fatal(err)
		}
		review := overlayAssertReview(t, s, j.ID)
		if !review.CancelRequested {
			t.Fatal("lost cancellation")
		}
		overlayStageEvidence(t, s, j, pin, receipt)
		overlayAssertRole(t, s, registered, "review")
		if _, err = s.ReconcileProxyStage(ctx, review, pin, receipt, registered, result); !errors.Is(err, ErrConflict) {
			t.Fatalf("canceled recovery: %v", err)
		}
	})
	t.Run("prepared-cache-output-is-not-source", func(t *testing.T) {
		s := testStore(t)
		source := atomicRoleProducer(t, s)
		producer, _, _, a, raw := overlaySealProxy(t, s, source, "cache-producer")
		registered, err := s.AddAssetForJob(ctx, producer.ID, producer.LeaseToken, a)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Finish(ctx, producer.ID, producer.LeaseToken, Succeeded, overlayProxyResultAsset(t, raw, registered), ""); err != nil {
			t.Fatal(err)
		}
		overlayAssertRole(t, s, registered, "proxy")
		var fields map[string]json.RawMessage
		if err = json.Unmarshal(overlayProxyResultAsset(t, raw, registered), &fields); err != nil {
			t.Fatal(err)
		}
		fields["reused"] = json.RawMessage(`true`)
		fields["reused_from_job_id"], _ = json.Marshal(producer.ID)
		aliasResult, _ := json.Marshal(fields)
		for _, mode := range []string{"valid", "source-drift"} {
			j, pin := atomicRoleProxyClaim(t, s, source, "alias-"+mode)
			if err = s.PrepareProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
				t.Fatal(err)
			}
			if mode == "source-drift" {
				atomicRoleChange(t, s, source, "media_proxy", Succeeded, false, "proxy")
			}
			if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, aliasResult, ""); err != nil {
				t.Fatal(err)
			}
			if mode == "source-drift" {
				overlayAssertReview(t, s, j.ID)
			} else {
				got, e := s.Get(ctx, j.ID)
				if e != nil || got.State != Succeeded || !bytes.Equal(got.Result, aliasResult) {
					t.Fatalf("cache success %+v %v", got, e)
				}
			}
			if _, err = s.Asset(ctx, j.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("alias created output row: %v", err)
			}
			overlayAssertRole(t, s, registered, "proxy")
		}
	})
	t.Run("legacy-stageless-valid-missing-and-ineligible", func(t *testing.T) {
		for _, mode := range []string{"source", "render", "missing", "proxy", "preview", "review", "wrong-pin"} {
			t.Run(mode, func(t *testing.T) {
				s := testStore(t)
				source := atomicRoleProducer(t, s)
				if mode == "source" {
					var err error
					source, err = s.AddAsset(ctx, Asset{ID: strings.Repeat("a", 32), Name: "original.mp4", Filename: "original.mp4", Bytes: source.Bytes, SHA256: source.SHA256})
					if err != nil {
						t.Fatal(err)
					}
				}
				j, _ := atomicRoleProxyClaim(t, s, source, "legacy-"+mode)
				_, a, result := proxyStageProof(t, j, source)
				switch mode {
				case "missing":
					if _, err := s.db.ExecContext(ctx, "DELETE FROM assets WHERE id=?", source.ID); err != nil {
						t.Fatal(err)
					}
				case "proxy":
					atomicRoleChange(t, s, source, "media_proxy", Succeeded, false, "proxy")
				case "preview":
					atomicRoleChange(t, s, source, "multitrack_preview", Succeeded, false, "preview")
				case "review":
					atomicRoleChange(t, s, source, "media_export", NeedsReview, false, "review")
				case "wrong-pin":
					payload, _ := json.Marshal(map[string]any{"asset_id": source.ID, "height": 360, "source_sha256": strings.Repeat("e", 64), "source_bytes": source.Bytes, "profile_version": "h264-aac-v1", "range_version": "grid-60s-v1"})
					if _, err := s.db.ExecContext(ctx, "UPDATE jobs SET payload=? WHERE id=?", string(payload), j.ID); err != nil {
						t.Fatal(err)
					}
				}
				registered, err := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, a)
				valid := mode == "source" || mode == "render"
				if valid {
					if err != nil {
						t.Fatal(err)
					}
					result = overlayProxyResultAsset(t, result, registered)
				} else {
					if !errors.Is(err, ErrConflict) {
						t.Fatalf("ineligible legacy registration: %v", err)
					}
				}
				if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, result, ""); err != nil {
					t.Fatal(err)
				}
				if valid {
					overlayAssertRole(t, s, registered, "proxy")
				} else {
					overlayAssertReview(t, s, j.ID)
					if _, err = s.Asset(ctx, j.ID); !errors.Is(err, ErrNotFound) {
						t.Fatalf("ineligible legacy output: %v", err)
					}
				}
			})
		}
	})
	t.Run("exact-stage-attempt-and-pin", func(t *testing.T) {
		for _, mode := range []string{"attempt", "lease", "source-created", "encoding-unsealed"} {
			t.Run(mode, func(t *testing.T) {
				s := testStore(t)
				source := atomicRoleProducer(t, s)
				j, pin := atomicRoleProxyClaim(t, s, source, "exact-"+mode)
				receipt, a, result := proxyStageProof(t, j, source)
				if err := s.PrepareProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
					t.Fatal(err)
				}
				if err := s.BeginProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
					t.Fatal(err)
				}
				if mode != "encoding-unsealed" {
					if err := s.SealProxyStage(ctx, j.ID, j.LeaseToken, pin, receipt); err != nil {
						t.Fatal(err)
					}
				}
				switch mode {
				case "attempt":
					if _, err := s.db.ExecContext(ctx, "UPDATE jobs SET attempts=attempts+1 WHERE id=?", j.ID); err != nil {
						t.Fatal(err)
					}
				case "lease":
					token := strings.Repeat("c", 32)
					if _, err := s.db.ExecContext(ctx, "UPDATE jobs SET lease_token=? WHERE id=?", token, j.ID); err != nil {
						t.Fatal(err)
					}
					if _, err := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, a); !errors.Is(err, ErrLeaseLost) {
						t.Fatalf("stale lease accepted: %v", err)
					}
					j.LeaseToken = token
				case "source-created":
					if _, err := s.db.ExecContext(ctx, "UPDATE assets SET created_ms=created_ms+1 WHERE id=?", source.ID); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, a); !errors.Is(err, ErrConflict) {
					t.Fatalf("stale proof registered: %v", err)
				}
				if err := s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, result, ""); err != nil {
					t.Fatal(err)
				}
				overlayAssertReview(t, s, j.ID)
				if _, err := s.Asset(ctx, j.ID); !errors.Is(err, ErrNotFound) {
					t.Fatalf("stale proof inserted: %v", err)
				}
				if mode != "encoding-unsealed" {
					overlayStageEvidence(t, s, j, pin, receipt)
				} else {
					if _, got, err := s.ProxyStage(ctx, j.ID); err != nil || len(got) != 0 {
						t.Fatalf("unsealed proof changed: %v", err)
					}
				}
			})
		}
	})
	// An unrelated download/render registration retains its existing contract;
	// the source-only proxy fence must never become a global output filter.
	t.Run("nonproxy-output-unaffected", func(t *testing.T) {
		s := testStore(t)
		created, _, err := s.Create(ctx, Request{Kind: "media_download", Key: "unrelated", Payload: json.RawMessage(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		j, err := s.Claim(ctx, time.Minute)
		if err != nil || j.ID != created.ID {
			t.Fatal(err)
		}
		a, err := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, Asset{ID: j.ID, Name: "download.mp4", Filename: j.ID + ".mp4", Bytes: 20, SHA256: strings.Repeat("d", 64)})
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, nil, ""); err != nil {
			t.Fatal(err)
		}
		overlayAssertRole(t, s, a, "source")
	})
}
