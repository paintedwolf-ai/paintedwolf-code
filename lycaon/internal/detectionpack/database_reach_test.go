package detectionpack

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Exercise the shipped filters on exactly the same argv, changing only the
// execution owner's transient evidence. A command spelling is never proof.
func TestDatabaseEffectReach(t *testing.T) {
	source := bundledGateSource(t)
	for _, sql := range []string{"DROP TABLE invoices", "DELETE FROM invoices", "UPDATE invoices SET amount = 0"} {
		stage := toolcontract.ExecutionStage{ExecutionID: "child", OperationID: "sqlite3", Argv: []string{"sqlite3", "/@db/root.db", sql}, CommandLine: "sqlite3 /@db/root.db '" + sql + "'"}
		stage.PipelineCommandLine = stage.CommandLine
		managed := stage
		managed.DatabaseBatch = toolcontract.BoundDatabaseBatch(stage.ExecutionID, stage.Argv)
		device := managed
		device.OperationID = "command"
		copied := managed
		copied.ExecutionID = "different"
		changed := managed
		changed.Argv = []string{"sqlite3", "./project.db", sql}
		stdin := managed
		stdin.Argv = stage.Argv[:2]
		stdin.CommandLine = "sqlite3 /@db/root.db"
		redirect := toolcontract.ExecutionStage{ExecutionID: "output", OperationID: "write", Argv: []string{">", "result"}}
		action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "command", Args: map[string]any{"command": "sqlite3 /@db/root.db"}}}
		for _, tc := range []struct {
			name    string
			stages  []toolcontract.ExecutionStage
			reaches []string
			detect  bool
		}{
			{"managed", []toolcontract.ExecutionStage{managed}, []string{"local"}, false},
			{"no binding", []toolcontract.ExecutionStage{stage}, []string{"unproven"}, true},
			{"device", []toolcontract.ExecutionStage{device}, []string{"unproven"}, true},
			{"other child", []toolcontract.ExecutionStage{copied}, []string{"unproven"}, true},
			{"other target", []toolcontract.ExecutionStage{changed}, []string{"unproven"}, true},
			{"deferred", []toolcontract.ExecutionStage{stdin}, []string{"unproven"}, false},
			{"redirect", []toolcontract.ExecutionStage{managed, redirect}, []string{"local", "unproven"}, false},
			{"mixed", []toolcontract.ExecutionStage{managed, device}, []string{"local", "unproven"}, true},
			{"reverse", []toolcontract.ExecutionStage{device, managed}, []string{"unproven", "local"}, true},
		} {
			action.Invocation.BoundStages = tc.stages
			obs := source.observationFor(action)
			if !slices.Equal(obs.ProcessEffectReach, tc.reaches) || (len(tc.stages) > 1 && obs.EffectReach != "unproven") {
				t.Fatalf("%s %s process reach=%v action=%s", tc.name, sql, obs.ProcessEffectReach, obs.EffectReach)
			}
			hit, ok := source.MatchAction(action, "strict")
			t.Logf("owner=%s reaches=%v pack=%s rule=%s matched=%t", tc.name, obs.ProcessEffectReach, hit.PackID, hit.RuleID, ok)
			if ok != tc.detect || (ok && hit.PackID != "database-cli") {
				t.Fatalf("%s %s hit=%+v ok=%v", tc.name, sql, hit, ok)
			}
		}
	}
}
