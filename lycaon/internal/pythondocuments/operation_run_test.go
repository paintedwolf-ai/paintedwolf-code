package pythondocuments

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// stoppingLedger loses every record from the nth save on, as a stopped host does.
type stoppingLedger struct {
	records map[string]OperationRecord
	saves   int
	stop    int
}

func (l *stoppingLedger) LoadOperation(_ context.Context, id string) (OperationRecord, bool, error) {
	rec, ok := l.records[id]
	return rec, ok, nil
}

func (l *stoppingLedger) SaveOperation(_ context.Context, rec OperationRecord) error {
	l.saves++
	if l.stop != 0 && l.saves >= l.stop {
		return errors.New("stopped")
	}
	l.records[rec.OperationID] = rec
	return nil
}

// Wherever a step stops, a change that is on disk is not made again, and a step
// without an effect can still run.
func TestInterruptedOperationHasOneEffect(t *testing.T) {
	failures := map[string]error{
		"succeeds":  nil,
		"fails":     errors.New("failed"),
		"conflicts": &RevisionConflictError{Conflict: pythonruntime.RevisionConflict{ActualRevision: "other"}},
	}
	for _, owner := range []OperationOwner{OperationOwnerDisk, OperationOwnerEditor} {
		for name, failure := range failures {
			for _, begins := range []bool{true, false} {
				if failure == nil && !begins {
					continue
				}
				for stop := range 4 {
					ledger := &stoppingLedger{records: map[string]OperationRecord{}, stop: stop}
					want := PublishWriteRequest{OperationID: "op"}.Operation()
					want.Owner = owner
					applied := false
					var landed func() (PublishResult, bool)
					if owner == OperationOwnerDisk {
						landed = func() (PublishResult, bool) { return PublishResult{BytesWritten: 1}, applied }
					}
					_, first := RunOperation(t.Context(), ledger, want, landed, func(began func()) (PublishResult, error) {
						if begins {
							began()
							applied = true
						}
						return PublishResult{BytesWritten: 1}, failure
					})
					ledger.stop = 0
					ran := false
					again, second := RunOperation(t.Context(), ledger, want, landed, func(func()) (PublishResult, error) {
						ran = true
						return PublishResult{BytesWritten: 1}, nil
					})
					if ran && applied && owner == OperationOwnerDisk {
						t.Errorf("%s, %s, stop %d: an applied change ran again", owner, name, stop)
					}
					if !applied && name == "fails" && !ran {
						t.Errorf("%s, %s, stop %d: a change that was never made cannot run: %v", owner, name, stop, second)
					}
					if !ran && second == nil && (!applied || again.BytesWritten != 1) {
						t.Errorf("%s, %s, stop %d: %+v reported for a step that ended with %v", owner, name, stop, again, first)
					}
				}
			}
		}
	}
}
