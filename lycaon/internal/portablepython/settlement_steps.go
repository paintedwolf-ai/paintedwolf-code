package portablepython

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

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
	finished  bool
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
		var published sql.NullString
		var content []byte
		if err := rows.Scan(&change, &content, &operations, &expected, &published, &step.finished); err != nil {
			return step, err
		}
		err = errors.Join(json.Unmarshal([]byte(change), &step.change), json.Unmarshal([]byte(operations), &step.operations),
			json.Unmarshal([]byte(expected), &step.expected))
		if published.Valid {
			err = errors.Join(err, json.Unmarshal([]byte(published.String), &step.published))
		}
		step.change.Data = content
		return step, err
	}, `SELECT change_json, content, operations_json, expected_json, published_json, finished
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
	var published any
	if step.published != nil {
		raw, err := json.Marshal(step.published)
		if err != nil {
			return err
		}
		published = string(raw)
	}
	res, err := s.db.ExecContext(context.WithoutCancel(ctx), `
		UPDATE python_settlement_steps
		SET operations_json = ?, expected_json = ?, published_json = ?, finished = ?, content = CASE WHEN ? THEN NULL ELSE content END
		WHERE execution_id = ? AND position = ?`,
		string(operations), string(expected), published, step.finished, step.finished, executionID, position)
	if err != nil {
		return fmt.Errorf("save file change %d of settlement %s: %w", position, executionID, err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(fmt.Errorf("file change %d of settlement %s has no record", position, executionID), err)
	}
	return nil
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
	if rec.Status == pythondocuments.OperationCommitted {
		next.expect(l.landing.Folders(ctx))
	}
	return l.save(ctx, next)
}

func (l *stepLedger) save(ctx context.Context, next settlementStep) error {
	if err := l.store.saveStep(ctx, l.executionID, l.position, next); err != nil {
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
