package wiring

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/resultdecisions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker/decisiontest"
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

// StartWorker starts a worker by a row that the coordinator of tc writes.
func (h *Harness) StartWorker(t testing.TB, ctx context.Context, tc tools.ToolContext, agentType, goal string, writePaths ...string) {
	t.Helper()
	columns := TaskToolArgs(agentType, goal, writePaths...)
	if _, writes := columns["scope"]; !writes {
		columns["scope"] = map[string]any{"mode": "read"}
	}
	_, err := h.ToolRegistry.Run(ctx, "command", RecordInsert(tc.Identity.ToolCallID, recordrelations.Workers, columns).Args, tc)
	testutil.FailErr(t, "start a worker", err)
}

// Decide inserts a coordinator's decision on a result in the call of tc, which then ends.
func (h *Harness) Decide(t testing.TB, tc tools.ToolContext, relation recordrelations.Name, columns map[string]any) (resultdecisions.Decision, error) {
	t.Helper()
	return decisiontest.Host{DB: h.DB, Merge: h.Workers.Merge, Results: h.Workers.Ops}.Decide(t, tc, relation, columns)
}
