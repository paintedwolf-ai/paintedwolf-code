package portablepython

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// settlementStep is one file change of a settlement and how far it got.
type settlementStep struct {
	change pythondocuments.StagedFileMutation
	// operations are the parts of the change that the write door has recorded.
	operations map[string]pythondocuments.OperationRecord
	// expected is what later steps must find because of this one.
	expected  map[string]pythondocuments.DocumentRevision
	published *pythonruntime.PublishedChange
	// failure is why the change, or the rest of it, is not on disk.
	failure  *stepFailure
	finished bool
}

type stepFailure struct {
	Reason   pythonruntime.FileChangeFailure `json:"reason"`
	Conflict *pythonruntime.RevisionConflict `json:"conflict,omitempty"`
}

// reportSteps tells what became of each file change that has an end.
func reportSteps(steps []settlementStep) *pythonruntime.SettlementReport {
	report := &pythonruntime.SettlementReport{CleanCompletion: true}
	for _, step := range steps {
		if step.published != nil {
			report.Published = append(report.Published, *step.published)
		}
		if step.failure != nil {
			report.CleanCompletion = false
			report.Failed = append(report.Failed, pythonruntime.FailedChange{
				Target: step.change.Target, Operation: step.change.Operation, Reason: step.failure.Reason, Conflict: step.failure.Conflict,
			})
		} else if !step.finished {
			report.CleanCompletion = false
			report.Waiting = append(report.Waiting, step.change.Target)
		}
	}
	return report
}

func openSteps(steps []settlementStep) bool {
	return slices.ContainsFunc(steps, func(step settlementStep) bool { return !step.finished })
}

func newSettlementSteps(changes []pythondocuments.StagedFileMutation) []settlementStep {
	steps := make([]settlementStep, len(changes))
	for i, change := range changes {
		steps[i].change = change
	}
	return steps
}

func (s *SettlementStore) steps(ctx context.Context, executionID string) ([]settlementStep, error) {
	return queryAll(ctx, s.db, func(rows *sql.Rows) (step settlementStep, err error) {
		var change, operations, expected string
		var published, failure sql.NullString
		var content []byte
		if err := rows.Scan(&change, &content, &operations, &expected, &published, &failure, &step.finished); err != nil {
			return step, err
		}
		err = errors.Join(json.Unmarshal([]byte(change), &step.change), json.Unmarshal([]byte(operations), &step.operations),
			json.Unmarshal([]byte(expected), &step.expected))
		if published.Valid {
			err = errors.Join(err, json.Unmarshal([]byte(published.String), &step.published))
		}
		if failure.Valid {
			err = errors.Join(err, json.Unmarshal([]byte(failure.String), &step.failure))
		}
		step.change.Data = content
		return step, err
	}, `SELECT change_json, content, operations_json, expected_json, published_json, failure_json, finished
		FROM python_settlement_steps WHERE execution_id = ? ORDER BY position`, executionID)
}

// saveStep writes how far a file change got. The write that finishes the change
// clears its content.
func (s *SettlementStore) saveStep(ctx context.Context, executionID string, position int, step settlementStep) error {
	if s == nil {
		return nil
	}
	operations, err := json.Marshal(cloned(step.operations))
	if err != nil {
		return err
	}
	expected, err := json.Marshal(cloned(step.expected))
	if err != nil {
		return err
	}
	published, err := optionalJSON(step.published)
	if err != nil {
		return err
	}
	failure, err := optionalJSON(step.failure)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(context.WithoutCancel(ctx), `
		UPDATE python_settlement_steps
		SET operations_json = ?, expected_json = ?, published_json = ?, failure_json = ?, finished = ?, content = CASE WHEN ? THEN NULL ELSE content END
		WHERE execution_id = ? AND position = ?`,
		string(operations), string(expected), published, failure, step.finished, step.finished, executionID, position)
	if err != nil {
		return fmt.Errorf("save file change %d of settlement %s: %w", position, executionID, err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(fmt.Errorf("file change %d of settlement %s has no record", position, executionID), err)
	}
	return nil
}

func optionalJSON[T any](v *T) (any, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := json.Marshal(v)
	return string(raw), err
}

// cloned returns a copy of m that is never nil.
func cloned[V any](m map[string]V) map[string]V {
	out := make(map[string]V, len(m))
	maps.Copy(out, m)
	return out
}

// stepLedger records the parts of one file change in its step.
type stepLedger struct {
	store       *SettlementStore
	executionID string
	position    int
	step        *settlementStep
	landing     *pythondocuments.Landing
	// unsaved is why the record could not be written.
	unsaved error
}

var _ pythondocuments.OperationLedger = (*stepLedger)(nil)

func (l *stepLedger) LoadOperation(_ context.Context, opID string) (pythondocuments.OperationRecord, bool, error) {
	rec, ok := l.step.operations[opID]
	return rec, ok, nil
}

func (l *stepLedger) SaveOperation(ctx context.Context, rec pythondocuments.OperationRecord) error {
	next := *l.step
	next.operations = cloned(next.operations)
	next.operations[rec.OperationID] = rec
	switch rec.Status {
	case pythondocuments.OperationPending:
		next.expect(l.landing.Unsettled())
	case pythondocuments.OperationCommitted:
		next.expect(l.landing.Folders(ctx))
	case pythondocuments.OperationNotApplied, pythondocuments.OperationRejected:
		next.expect(l.landing.Before())
	}
	return l.save(ctx, next)
}

func (l *stepLedger) save(ctx context.Context, next settlementStep) error {
	if err := l.store.saveStep(ctx, l.executionID, l.position, next); err != nil {
		l.unsaved = err
		return err
	}
	if next.finished {
		next.change.Data = nil
	}
	*l.step = next
	return nil
}

func (s *settlementStep) expect(revisions map[string]pythondocuments.DocumentRevision) {
	s.expected = cloned(s.expected)
	maps.Copy(s.expected, revisions)
}
