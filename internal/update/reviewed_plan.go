package update

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ReviewedPlanMaxBytes is the maximum exact-byte externally retained plan.
// This is separate from the signed candidate's manifest and journal records.
const ReviewedPlanMaxBytes = 16 << 10

// readReviewedPlan accepts only the compact canonical JSON representation
// emitted by json.Encoder (one final LF). Exact comparison rejects unknown,
// duplicate, missing or differently cased fields, trailing values and nulls.
// The independently supplied SHA-256 pins the full file, including that LF.
func readReviewedPlan(ctx context.Context, path, expectedSHA256 string, dst any) error {
	if ctx == nil || !isSHA(expectedSHA256) {
		return ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := openLocal(path)
	if err != nil {
		return err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil || before.Size() <= 0 || before.Size() > ReviewedPlanMaxBytes {
		return ErrInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(f, ReviewedPlanMaxBytes+1))
	if err != nil || int64(len(raw)) != before.Size() || len(raw) > ReviewedPlanMaxBytes {
		return ErrInvalid
	}
	after, err := f.Stat()
	byPath, pathErr := os.Lstat(path)
	if err != nil || pathErr != nil || after.Size() != before.Size() ||
		!after.ModTime().Equal(before.ModTime()) || !byPath.Mode().IsRegular() ||
		!os.SameFile(before, byPath) || checkLocalHandle(f, path) != nil {
		return ErrInvalid
	}
	if shaHex(raw) != expectedSHA256 {
		return ErrIntegrity
	}
	if err = json.Unmarshal(raw, dst); err != nil {
		return ErrInvalid
	}
	canonical, err := json.Marshal(dst)
	if err != nil || !bytes.Equal(raw, append(canonical, '\n')) {
		return ErrInvalid
	}
	return ctx.Err()
}

// ReadReviewedPlan loads an independently pinned plan, not a workspace intent.
// A valid plan is not a trust root or permission to install.
func ReadReviewedPlan(ctx context.Context, path, expectedSHA256 string) (Plan, error) {
	var p Plan
	if err := readReviewedPlan(ctx, path, expectedSHA256, &p); err != nil {
		return Plan{}, err
	}
	if !validPlan(p) {
		return Plan{}, ErrInvalid
	}
	return p, nil
}

// ReadReviewedActivationPlan is only a parser for externally retained review
// evidence. It does not bind a new activation, observe health or invoke ops.
func ReadReviewedActivationPlan(ctx context.Context, path, expectedSHA256 string) (ActivationPlan, error) {
	var p ActivationPlan
	if err := readReviewedPlan(ctx, path, expectedSHA256, &p); err != nil {
		return ActivationPlan{}, err
	}
	if !validActivationPlan(p) {
		return ActivationPlan{}, ErrInvalid
	}
	return p, nil
}

// RequireExternalUpdateFiles keeps candidate/reviewer inputs out of a mutable
// transaction tree. Existing openLocal/safeDir checks also reject links,
// noncanonical physical spellings and nonlocal volumes when actually opened.
// The caller must use a dedicated private root, not an installed data tree.
func RequireExternalUpdateFiles(root string, paths ...string) error {
	validPath := func(path string) bool {
		return filepath.IsAbs(path) && filepath.Clean(path) == path && filepath.Dir(path) != path &&
			!protectedPath(path) && !strings.ContainsAny(path, "\x00\r\n?#") &&
			!strings.Contains(strings.TrimPrefix(path, filepath.VolumeName(path)), ":") && localVolume(path)
	}
	if !validPath(root) {
		return ErrInvalid
	}
	for _, path := range paths {
		if !validPath(path) {
			return ErrInvalid
		}
		a, b := root, path
		if runtime.GOOS == "windows" {
			a, b = strings.ToLower(a), strings.ToLower(b)
		}
		rel, err := filepath.Rel(a, b)
		if err != nil {
			// Distinct local volumes are permitted; other comparison errors
			// are not evidence of separation.
			if filepath.VolumeName(a) != filepath.VolumeName(b) {
				continue
			}
			return ErrInvalid
		}
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return ErrInvalid
		}
	}
	return nil
}
