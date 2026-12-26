package execution

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
)

func (r *Runner) publishWarming(ctx context.Context) {
	if r == nil || r.runs == nil || r.Coordinator == nil {
		return
	}
	ids, err := r.runs.WarmingObligationIDs(ctx, 8)
	if err != nil {
		slog.WarnContext(ctx, "list warming scan obligations", "error", err)
		return
	}
	for _, id := range ids {
		if !r.publicationDue(id) {
			continue
		}
		err := r.Coordinator.PublishPending(ctx, id)
		if err == nil {
			r.clearPublishAttempts(id)
			continue
		}
		if ctx.Err() != nil {
			return
		}
		attempts := r.notePublishFailure(id)
		slog.WarnContext(ctx, "publish warming scan obligation",
			"scan_id", id, "attempt", attempts, "max_attempts", maxPublishAttempts, "error", err)
		if damaged, ok := unreadableScan(err); ok && damaged.ScanID == id {
			if err := r.endUnreadable(ctx, damaged); err != nil {
				slog.ErrorContext(ctx, "end unreadable scan", "scan_id", id, "error", err)
				continue
			}
			r.clearPublishAttempts(id)
			continue
		}
		if attempts < maxPublishAttempts {
			// Retry at the publication deadline even if no new work arrives.
			continue
		}
		r.clearPublishAttempts(id)
		if err := r.endPending(ctx, id, scanbase.FailureSourceUnavailable, fmt.Sprintf("publish source snapshot: %v", err)); err != nil {
			slog.ErrorContext(ctx, "end unpublished scan", "scan_id", id, "error", err)
		}
	}
}

func unreadableScan(err error) (*scanbase.UnreadableError, bool) {
	var damaged *scanbase.UnreadableError
	ok := errors.As(err, &damaged)
	return damaged, ok
}

// endUnreadable fails a scan whose own state is damaged and keeps it in the
// list with the part that could not be read.
func (r *Runner) endUnreadable(ctx context.Context, damaged *scanbase.UnreadableError) error {
	slog.ErrorContext(ctx, "scan cannot run", "scan_id", damaged.ScanID, "error", damaged)
	return r.endPending(ctx, damaged.ScanID, scanbase.FailureUnreadable,
		fmt.Sprintf("This scan didn't run because its stored %s can't be read. Start a new scan.", damaged.Part))
}

func (r *Runner) endPending(ctx context.Context, id, code, message string) error {
	won, err := r.runs.FinalizePendingFailure(ctx, id, code, message)
	if err != nil {
		return fmt.Errorf("end scan %s: %w", id, err)
	}
	if !won {
		return nil
	}
	ended, err := r.reads.Get(ctx, id)
	if err != nil {
		return err
	}
	r.notifyTerminal(ctx, ended)
	return nil
}

func (r *Runner) notePublishFailure(id string) int {
	r.publishMu.Lock()
	defer r.publishMu.Unlock()
	if r.publishAttempts == nil {
		r.publishAttempts = map[string]int{}
		r.publishAfter = map[string]time.Time{}
	}
	r.publishAttempts[id]++
	r.publishAfter[id] = time.Now().Add(r.retryDelay())
	return r.publishAttempts[id]
}

func (r *Runner) clearPublishAttempts(id string) {
	r.publishMu.Lock()
	defer r.publishMu.Unlock()
	delete(r.publishAttempts, id)
	delete(r.publishAfter, id)
}
