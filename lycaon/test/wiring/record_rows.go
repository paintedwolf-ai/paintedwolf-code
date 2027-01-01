package wiring

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/resultdecisions"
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

// Decide inserts a coordinator's decision on a result in the call of tc, which then ends.
func (h *Harness) Decide(t testing.TB, tc tools.ToolContext, relation recordrelations.Name, columns map[string]any) (resultdecisions.Decision, error) {
	t.Helper()
	return decisiontest.Host{DB: h.DB, Merge: h.Workers.Merge, Results: h.Workers.Ops}.Decide(t, tc, relation, columns)
}
