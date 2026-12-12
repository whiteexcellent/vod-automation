package update

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReviewedPlanStrictBytesAndIndependentPin(t *testing.T) {
	ctx := context.Background()
	f := makeSignedFixture(t)
	p := mustPlan(t, offlineInput(f))
	path := filepath.Join(f.dir, "reviewed.json")
	raw := append(planRecord(p), '\n')
	writeFixture(t, path, raw)
	got, err := ReadReviewedPlan(ctx, path, shaHex(raw))
	if err != nil || got != p {
		t.Fatal("reviewed plan round trip", err)
	}
	if _, err := ReadReviewedPlan(ctx, path, strings.Repeat("0", 64)); !errors.Is(err, ErrIntegrity) {
		t.Fatal("wrong independent pin accepted", err)
	}
	if _, err := ReadReviewedPlan(ctx, path, strings.ToUpper(shaHex(raw))); !errors.Is(err, ErrInvalid) {
		t.Fatal("noncanonical pin accepted", err)
	}
	for name, altered := range map[string][]byte{
		"duplicate":        bytes.Replace(raw, []byte(`"schema":1`), []byte(`"schema":1,"schema":1`), 1),
		"nested duplicate": bytes.Replace(raw, []byte(`"bytes":`), []byte(`"bytes":1,"bytes":`), 1),
		"unknown":          bytes.Replace(raw, []byte(`"schema":1`), []byte(`"schema":1,"extra":false`), 1),
		"case":             bytes.Replace(raw, []byte(`"schema":1`), []byte(`"Schema":1`), 1),
		"null":             bytes.Replace(raw, []byte(`"schema":1`), []byte(`"schema":null`), 1),
		"no LF":            raw[:len(raw)-1],
		"trailing":         append(bytes.Clone(raw), []byte(`{}`)...),
		"noncanonical":     append([]byte(" "), raw...),
		"oversize":         bytes.Repeat([]byte("x"), ReviewedPlanMaxBytes+1),
		"bad ID":           bytes.Replace(raw, []byte(p.ID), []byte(strings.Repeat("0", 64)), 1),
	} {
		t.Run(name, func(t *testing.T) {
			writeFixture(t, path, altered)
			if _, err := ReadReviewedPlan(ctx, path, shaHex(altered)); !errors.Is(err, ErrInvalid) {
				t.Fatal("malformed re-pinned plan accepted", err)
			}
		})
	}
	writeFixture(t, path, raw)
	alias := filepath.Join(f.dir, "plan-link.json")
	if err := os.Link(path, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadReviewedPlan(ctx, path, shaHex(raw)); !errors.Is(err, ErrInvalid) {
		t.Fatal("multiply linked plan accepted", err)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ReadReviewedPlan(cancelled, path, shaHex(raw)); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation ignored", err)
	}
	if err := RequireExternalUpdateFiles(f.dir, path); !errors.Is(err, ErrInvalid) {
		t.Fatal("workspace-derived plan accepted", err)
	}
	if err := RequireExternalUpdateFiles(offlineRoot(t), path, f.key); err != nil {
		t.Fatal("external reviewed plan refused", err)
	}
}

func TestReviewedActivationInspectionIsHistoricalOnly(t *testing.T) {
	ctx := context.Background()
	p, key, ops := activationFixture(t)
	tx, err := InspectOffline(ctx, p.StagingRoot, p.Stage, key)
	assertState(t, tx, err, StateStaged)
	if tx.ActivationEvidencePresent {
		t.Fatal("activation evidence invented")
	}
	path := filepath.Join(t.TempDir(), "reviewed-activation.json")
	raw := append(activationPlanBytes(p), '\n')
	writeFixture(t, path, raw)
	loaded, err := ReadReviewedActivationPlan(ctx, path, shaHex(raw))
	if err != nil || loaded != p {
		t.Fatal("activation plan round trip", err)
	}
	got, err := InspectActivation(ctx, loaded, key)
	assertActivation(t, got, err, ActivationAbsent)
	if len(ops.calls) != 0 {
		t.Fatal("read-only inspection invoked adapter", ops.calls)
	}
	got, err = ActivateOffline(ctx, p, key, "activate:"+p.ID, ops)
	assertActivation(t, got, err, ActivationCommitted)
	tx, err = InspectOffline(ctx, p.StagingRoot, p.Stage, key)
	assertState(t, tx, err, StateStaged)
	if !tx.ActivationEvidencePresent {
		t.Fatal("staging report concealed activation evidence")
	}
	// The exact historic receipt remains inspectable even if live fixture
	// data later changes. InspectActivation has no health/restore adapter.
	writeFixture(t, filepath.Join(p.DataRoot, "data.bin"), []byte("changed after receipt"))
	before, _ := json.Marshal(ops.calls)
	got, err = InspectActivation(ctx, loaded, key)
	assertActivation(t, got, err, ActivationCommitted)
	after, _ := json.Marshal(ops.calls)
	if !bytes.Equal(before, after) {
		t.Fatal("inspection invoked lifecycle operations")
	}
	bad := bytes.Replace(raw, []byte(`"id":`), []byte(`"extra":false,"id":`), 1)
	writeFixture(t, path, bad)
	if _, err = ReadReviewedActivationPlan(ctx, path, shaHex(bad)); !errors.Is(err, ErrInvalid) {
		t.Fatal("ambiguous activation plan accepted", err)
	}
}
