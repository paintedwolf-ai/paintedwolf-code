// Package workflowrowstest writes the rows with which a coordinator acts on its
// workflow run, through the service that applies them.
package workflowrowstest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/internal/workflow/runrows"
)

// Writer stands for the record commit of a tool call.
type Writer struct {
	// Ask makes each call part of an Ask round.
	Ask bool
	// Stop ends the host after a commit, before what follows from it.
	Stop bool
	// BeforeApply runs between the decision about the rows and their commit.
	BeforeApply func()

	t        *testing.T
	database db.Handle
	runs     runrows.Runs
	service  *runrows.Service
}

// New writes rows of the runs that mgr keeps in database.
func New(t *testing.T, database db.Handle, mgr *workflow.RunManager) *Writer {
	t.Helper()
	return &Writer{
		t: t, database: database, runs: mgr.Store.Runs,
		service: &runrows.Service{Fanout: mgr.Fanout, Phases: mgr.Phases, Verdicts: mgr.Verdicts},
	}
}

// Insert commits rows of one relation as one commit. A column may hold a value
// that its JSON text stands for.
func (w *Writer) Insert(ctx context.Context, sessionID, operation string, rows ...map[string]any) ([]recordcommits.RowResult, error) {
	w.t.Helper()
	requests := make([]recordrelations.WriteRequest, len(rows))
	for i, row := range rows {
		requests[i] = w.request(operation, recordrelations.RequestInsert, i, row)
		requests[i].ID = uuid.NewString()
	}
	return w.commit(ctx, sessionID, requests)
}

// Update commits the change of one row.
func (w *Writer) Update(ctx context.Context, sessionID, operation string, before, change map[string]any) ([]recordcommits.RowResult, error) {
	w.t.Helper()
	after := maps.Clone(before)
	maps.Copy(after, change)
	request := w.request(operation, recordrelations.RequestUpdate, 0, after)
	request.Before = w.request(operation, recordrelations.RequestUpdate, 0, before).Values
	return w.commit(ctx, sessionID, []recordrelations.WriteRequest{request})
}

func (w *Writer) request(operation string, op recordrelations.RequestOp, position int, row map[string]any) recordrelations.WriteRequest {
	w.t.Helper()
	relation, _, _ := strings.Cut(operation, ".")
	values := map[string]any{}
	for column, value := range row {
		switch value.(type) {
		case nil, string, int64, float64:
			values[column] = value
		default:
			raw, err := json.Marshal(value)
			testutil.FailErr(w.t, "encode column "+column, err)
			values[column] = string(raw)
		}
	}
	return recordrelations.WriteRequest{
		Relation: recordrelations.Name(relation), Operation: operation, Op: op, Values: values, Position: position + 1,
	}
}

func (w *Writer) commit(ctx context.Context, sessionID string, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	w.t.Helper()
	call := uuid.NewString()
	c := recordcommits.Commit{Key: recordcommits.Key{SessionID: sessionID, OperationID: call, Position: 1}, ToolCallID: call}
	prepared, err := runrows.Preparer{Runs: w.runs, Ask: w.Ask}.Prepare(ctx, c, requests)
	if err != nil {
		return nil, err
	}
	for i := range requests {
		requests[i].Prepared = prepared[i]
	}
	leave, err := w.service.Enter(ctx, c, requests)
	if err != nil {
		return nil, err
	}
	if w.BeforeApply != nil {
		w.BeforeApply()
	}
	results, err := w.apply(ctx, c, requests)
	leave()
	if err != nil {
		return nil, err
	}
	if !w.Stop {
		w.service.Committed(ctx, c, results)
	}
	return results, nil
}

func (w *Writer) apply(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	tx, err := w.database.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin row transaction: %w", err)
	}
	results, err := w.service.Apply(ctx, tx, c, requests)
	if err != nil {
		return nil, errors.Join(err, tx.Rollback())
	}
	return results, tx.Commit()
}

// RequireRefusal returns the refusal that err is, which must have that code.
func RequireRefusal(t *testing.T, err error, code policycode.Code) *toolrejection.ToolReject {
	t.Helper()
	reject := Refusal(err)
	if reject == nil || reject.Code != code {
		t.Fatalf("row refusal = %v, want %s", err, code)
	}
	return reject
}

// Refusal is the refusal of a row through the product's database stop path, or nil.
func Refusal(err error) *toolrejection.ToolReject {
	var refused *recordrelations.RequestRefusedError
	if !errors.As(err, &refused) {
		return nil
	}
	return projectpaths.DatabaseStop(shell.Kind(err), err, shell.Result{Status: 1})
}
