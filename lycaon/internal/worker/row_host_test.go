package worker

import (
	"cmp"
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// The operations that a RowHost writes.
const (
	StartRow    = insertWorkerRow
	StopRow     = stopWorkerRow
	InstructRow = insertInstructionRow
)

// RowHost starts, stops and instructs workers as a coordinator's command does.
type RowHost struct {
	DB     *db.Store
	Starts StartDeps
	Stops  StopDeps
	Rounds *NextRounds
	Queue  *SQLQueue
	// Rules judges each row; nil allows every one.
	Rules *rowRules
}

// rowRules is an answer of the rules about a row.
type rowRules struct {
	judge func(ctx context.Context, sessionID string, op recordrelations.WriteOperation, row map[string]any) error
}

var allowsEveryRow = rowRules{judge: func(context.Context, string, recordrelations.WriteOperation, map[string]any) error { return nil }}

// Write commits one row. A start or an instruction takes its columns; a stop
// takes the worker's name and a reason.
func (h RowHost) Write(t testing.TB, operation string, tc tools.ToolContext, args map[string]any) (recordcommits.RowResult, error) {
	t.Helper()
	row := recordcommitstest.Row{Operation: operation, Values: args}
	if operation == StopRow {
		name, _ := args["worker"].(string)
		w, err := workerrecords.New(h.DB).ResolveIdentity(t.Context(), coordinatorActor(tc), name)
		if err != nil {
			return recordcommits.RowResult{}, ToolRejectFromError(t.Context(), operation, name, "", err)
		}
		row.Before = map[string]any{"worker_id": w.ID, "name": w.Name}
		row.Values = map[string]any{"stop": "requested", "stop_reason": args["reason"]}
	}
	if err := row.Authorize(t, recordaccess.Topology(tc)); err != nil {
		return recordcommits.RowResult{}, err
	}
	rows := NewWorkerRows(h.Starts, h.Stops, h.Queue, h.Rounds, RowGuard{
		Start:    func(context.Context, string, map[string]any, []api.WorkerTask) error { return nil },
		Instruct: func(context.Context, string, map[string]any) error { return nil },
		Rules:    cmp.Or(h.Rules, &allowsEveryRow).judge,
	})
	store := recordcommits.New(h.DB, db.New(h.DB), recordcommits.Options{Services: map[string]recordcommits.Service{workersService: rows}, Roots: committedRoots{}})
	out, err := recordcommitstest.Write(t, store, tc.Identity.SessionID, tc.Identity.ToolCallID, recordcommits.Admission{
		Admit: func(context.Context, []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
			return map[string]recordcommits.Preparer{workersService: WorkerRowPreparer{Rows: rows, Tool: tc}}, nil
		},
	}, row)
	if err != nil {
		return recordcommits.RowResult{}, err
	}
	return out[0], nil
}
