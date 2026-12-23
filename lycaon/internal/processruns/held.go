package processruns

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
)

// HeldState is how far a held call has come.
type HeldState string

const (
	HeldRunning HeldState = "running"
	HeldStopped HeldState = "stopped"
	HeldSettled HeldState = "settled"
	HeldLost    HeldState = "lost"
)

// HeldCall is one held call as its record states it.
type HeldCall struct {
	Details
	State   HeldState
	Outcome Outcome
	// StopAsked reports a stop asked for before the call ended, whichever of
	// the two came to an end first. A running call's record does not have it.
	StopAsked bool
}

// HeldCalls reads the session's held calls in start order.
func HeldCalls(ctx context.Context, tx *sql.Tx, sessionID string) ([]HeldCall, error) {
	tasks, err := Tasks(ctx, tx, sessionID)
	if err != nil {
		return nil, err
	}
	details, err := ReadDetails(ctx, tx, sessionID, nil, 0)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]Details, len(details))
	for _, d := range details {
		byID[d.ID] = d
	}
	var out []HeldCall
	for _, task := range tasks {
		if task.Kind != KindHeldCall {
			continue
		}
		call := HeldCall{Details: byID[task.ID], State: HeldRunning, Outcome: task.Outcome}
		if task.State == TaskDone {
			switch task.SubState {
			case SubStateExited:
				call.State = HeldSettled
			case SubStateStopped:
				call.State = HeldStopped
			case SubStateLost:
				call.State = HeldLost
			case SubStateUnavailable:
				return nil, fmt.Errorf("held call %s ended as %q", task.ID, task.SubState)
			}
			// Only a stop gives a held call that ended here a reason.
			call.StopAsked = task.Reason != "" && call.State != HeldLost
		}
		out = append(out, call)
	}
	return out, nil
}

// HeldCall reads one held call of the session. found is false when it has none
// of that handle.
func (s *Store) HeldCall(ctx context.Context, sessionID, handle string) (call HeldCall, found bool, err error) {
	begin := func() (*sql.Tx, error) { return s.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true}) }
	if reader, ok := s.database.(db.ReadHandle); ok {
		begin = func() (*sql.Tx, error) { return reader.BeginReadTx(ctx) }
	}
	tx, err := begin()
	if err != nil {
		return HeldCall{}, false, fmt.Errorf("read held call: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	calls, err := HeldCalls(ctx, tx, sessionID)
	if err != nil {
		return HeldCall{}, false, err
	}
	for _, call := range calls {
		if call.ID == handle {
			return call, true, nil
		}
	}
	return HeldCall{}, false, nil
}
