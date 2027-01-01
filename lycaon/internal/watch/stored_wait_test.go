package watch

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/await/awaittest"
)

// SelectRequest is a wait on watches as an earlier build took it.
type SelectRequest struct {
	Owner     Owner
	Handles   []string
	ParkLease awaitstore.Lease
	AllowPark bool
}

// SelectOrPark takes what the named watches hold. When they hold nothing and
// req allows it, it leaves the stored wait that the host still has to end.
func SelectOrPark(ctx context.Context, t testing.TB, s *Store, req SelectRequest) (SelectResult, error) {
	t.Helper()
	now := s.clock.Now()
	owner := req.Owner.Normalized()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SelectResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if stopped, err := isStoppedOrStopping(ctx, tx, s, owner.SessionID); err != nil {
		return SelectResult{}, err
	} else if stopped {
		return SelectResult{}, ErrSessionStopped
	}
	regs := make([]Registration, 0, len(req.Handles))
	for _, handle := range req.Handles {
		reg, err := loadRegistrationByHandleTx(ctx, tx, owner, handle)
		if err != nil {
			return SelectResult{}, err
		}
		regs = append(regs, reg)
	}
	expired, err := expireSelectedTx(ctx, s, tx, regs, now)
	if err != nil {
		return SelectResult{}, err
	}
	destination := strings.TrimSpace(req.ParkLease.ToolCallID)
	if destination == "" {
		destination = uuid.NewString()
	}
	taken, ready, err := claimSelectedImmediateTx(ctx, s, tx, owner, regs, DestinationRequest, destination, now)
	if err != nil {
		return SelectResult{}, err
	}
	if err := commitSelection(s, tx, expired); err != nil {
		return SelectResult{}, err
	}
	if ready {
		for _, reg := range regs {
			if reg.Lifecycle.State == StateTerminal {
				retireWatchRuntime(s, reg.WatchID)
			}
		}
		return taken, nil
	}
	if !req.AllowPark {
		return SelectResult{ActiveHandles: activeHandleNames(regs)}, nil
	}
	lease := awaittest.ArmOnWatches(t, &awaitstore.Store{DB: s.db}, req.ParkLease, req.Handles...)
	due := lease.Deadline
	for _, reg := range regs {
		if expires := reg.Lifecycle.ExpiresAt; due.IsZero() || expires.Before(due) {
			due = expires
		}
	}
	s.heap.Upsert(KindWaitDeadline, lease.ID, due.In(time.UTC))
	return SelectResult{Parked: true, Lease: lease, ActiveHandles: activeHandleNames(regs)}, nil
}
