package wiring

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/resultdecisions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/decisiontest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// RecordInsert is a command that inserts one row into the session records.
func RecordInsert(id string, relation recordrelations.Name, columns map[string]any) api.ToolCall {
	names := slices.Sorted(maps.Keys(columns))
	values := make([]string, len(names))
	for i, name := range names {
		if text, ok := columns[name].(string); ok {
			values[i] = recordrelations.SQLText(text)
			continue
		}
		raw, err := json.Marshal(columns[name])
		if err != nil {
			panic(err)
		}
		values[i] = recordrelations.SQLText(string(raw))
	}
	sql := "INSERT INTO " + string(relation) + "(" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(values, ", ") + ");"
	return api.ToolCall{ID: id, Name: "command", Args: map[string]any{"command": recordrelations.SQLiteCommand(`"$db/records.db"`, sql)}}
}

// Delivery is the command with which a worker delivers its result.
func Delivery(id string, columns map[string]any) api.ToolCall {
	return RecordInsert(id, recordrelations.Deliveries, columns)
}

// Decide inserts a coordinator's decision on a result in the call of tc, which then ends.
func (h *Harness) Decide(t testing.TB, tc tools.ToolContext, relation recordrelations.Name, columns map[string]any) (resultdecisions.Decision, error) {
	t.Helper()
	return decisiontest.Host{DB: h.DB, Merge: h.Workers.Merge, Results: h.Workers.Ops}.Decide(t, tc, relation, columns)
}

// StartWorker inserts a worker in the call of tc, by the service its command writes through.
func (h *Harness) StartWorker(t testing.TB, tc tools.ToolContext, columns map[string]any) (recordcommits.RowResult, error) {
	t.Helper()
	return h.workerRow(t, tc, recordcommitstest.Row{Operation: "workers.insert", Values: columns})
}

// InstructWorker inserts an instruction to a worker in the call of tc.
func (h *Harness) InstructWorker(t testing.TB, tc tools.ToolContext, columns map[string]any) (recordcommits.RowResult, error) {
	t.Helper()
	return h.workerRow(t, tc, recordcommitstest.Row{Operation: "instructions.insert", Values: columns})
}

// StopWorker asks a worker to stop in the call of tc.
func (h *Harness) StopWorker(t testing.TB, tc tools.ToolContext, name, reason string) (recordcommits.RowResult, error) {
	t.Helper()
	actor := workerrecords.Actor{SessionID: tc.Identity.SessionID, Role: workerrecords.RoleCoordinator, PrincipalID: tc.Identity.SessionID}
	w, err := h.Workers.Records.ResolveIdentity(t.Context(), actor, name)
	testutil.FailErr(t, "find worker "+name, err)
	return h.workerRow(t, tc, recordcommitstest.Row{
		Operation: "workers.stop", Values: map[string]any{"stop": "requested", "stop_reason": reason},
		Before: map[string]any{"worker_id": w.ID, "name": w.Name},
	})
}

func (h *Harness) workerRow(t testing.TB, tc tools.ToolContext, row recordcommitstest.Row) (recordcommits.RowResult, error) {
	t.Helper()
	service, err := recordrelations.WriteService(recordrelations.Workers)
	testutil.FailErr(t, "find the service of workers", err)
	out, err := recordcommitstest.Write(t, h.Sessions.Records, tc.Identity.SessionID, tc.Identity.ToolCallID, recordcommits.Admission{
		Admit: func(context.Context, []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
			return map[string]recordcommits.Preparer{service: worker.WorkerRowPreparer{Rows: h.Workers.Rows, Tool: tc}}, nil
		},
	}, row)
	if err != nil {
		return recordcommits.RowResult{}, err
	}
	return out[0], nil
}
