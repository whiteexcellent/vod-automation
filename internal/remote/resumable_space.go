package remote

import (
	"context"
	"os"
)

func (r *ResumableArtifacts) checkStageSpace(ctx context.Context, need int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if need < 0 {
		return ErrInvalid
	}
	rootInfo, err := r.root.Stat(".")
	if err != nil {
		return ErrUnavailable
	}
	entry, err := os.Lstat(r.cfg.Directory)
	if err != nil || !entry.IsDir() || entry.Mode()&os.ModeSymlink != 0 || !os.SameFile(rootInfo, entry) {
		return ErrConflict
	}
	free, err := resumableFreeBytes(r.cfg.Directory)
	if err != nil || free < uint64(r.cfg.MinFreeBytes) || uint64(need) > free-uint64(r.cfg.MinFreeBytes) {
		return ErrUnavailable
	}
	return nil
}
