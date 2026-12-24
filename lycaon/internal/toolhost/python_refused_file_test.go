package toolhost

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// A declined file change is answered as one, whether or not the program could
// also have changed a database.
func TestRefusedPythonFileChangeKeepsItsOwnRefusal(t *testing.T) {
	declined := &toolrejection.ChangeRefused{Err: &toolrejection.ToolReject{
		Code: policycode.FileChangeApprovalUnavailable, Data: map[string]any{"path": "b.txt"},
	}}
	settlement := &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseRefused, Reason: portablepython.FileChangeRefusedReason}
	for _, tc := range []struct {
		name      string
		databases *portablepython.DatabaseSettlement
		published []pythonruntime.PublishedChange
		want      policycode.Code
	}{
		{"nothing saved", settlement, nil, policycode.FileChangeApprovalUnavailable},
		{"an earlier file saved", settlement, []pythonruntime.PublishedChange{{Operation: "write"}}, policycode.FileChangeApprovalUnavailable},
		{"no databases", nil, nil, policycode.FileChangeApprovalUnavailable},
		{"a database saved", &portablepython.DatabaseSettlement{
			Outcome: portablepython.DatabasePartialSettlement, Reason: portablepython.FileChangeRefusedReason,
			RootOutcomes: []portablepython.DatabaseRootOutcome{{Root: "app", Outcome: portablepython.DatabasePublished}},
		}, nil, policycode.CommandDatabaseStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop := pythonTerminalRejectionForTurn(&portablepython.ToolResponse{
				Databases:  tc.databases,
				Settlement: &pythonruntime.SettlementReport{Published: tc.published, PartialFailure: declined},
			}, tools.ToolContext{})
			if stop == nil || stop.Code != tc.want {
				t.Fatalf("stop %+v, want %s", stop, tc.want)
			}
			if tc.want != policycode.FileChangeApprovalUnavailable {
				return
			}
			if stop.Data["path"] != "b.txt" || stop.Data["program_completed_effects"] != int64(len(tc.published)) {
				t.Fatalf("facts %+v", stop.Data)
			}
		})
	}
}
