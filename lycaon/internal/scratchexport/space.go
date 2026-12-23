package scratchexport

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
)

// DefaultSpillCeilingBytes is the default per-export byte ceiling (64 MiB) when
// no tighter configured spill ceiling is supplied.
const DefaultSpillCeilingBytes int64 = 64 << 20

// EffectiveCeiling returns the minimum of the configured spill ceiling (default
// 64 MiB when <= 0), available scratch quota (ignored when < 0), and producer
// limit (ignored when <= 0).
func EffectiveCeiling(configuredSpillCeiling, availableQuota, producerLimit int64) int64 {
	limit := configuredSpillCeiling
	if limit <= 0 {
		limit = DefaultSpillCeilingBytes
	}
	if availableQuota >= 0 && availableQuota < limit {
		limit = availableQuota
	}
	if producerLimit > 0 && producerLimit < limit {
		limit = producerLimit
	}
	return limit
}

// SessionQuota bounds the bytes a scratch folder may hold when a result is
// saved to it. The files in the folder are the only record of what is used.
type SessionQuota struct {
	limit int64
}

// NewSessionQuota bounds a scratch folder to limit bytes; limit <= 0 is no bound.
func NewSessionQuota(limit int64) *SessionQuota {
	return &SessionQuota{limit: limit}
}

// Available reports the bytes scratchRoot still has room for, or -1 without a
// bound. The answer holds only while the caller holds the folder's lock.
func (q *SessionQuota) Available(ctx context.Context, scratchRoot string) (int64, error) {
	if q == nil || q.limit <= 0 {
		return -1, nil
	}
	used, err := folderBytes(ctx, scratchRoot)
	if err != nil {
		return 0, err
	}
	return max(q.limit-used, 0), nil
}

// folderBytes sums every regular file below root, staged files included.
func folderBytes(ctx context.Context, root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}
