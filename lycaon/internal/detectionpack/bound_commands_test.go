package detectionpack

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestBoundDetectionConsumesExactArgvAndChildIdentity(t *testing.T) {
	stages := []toolcontract.ExecutionStage{
		{ExecutionID: "read-child", OperationID: "read", Argv: []string{"cat", "a name with spaces", "'literal-quotes'"}, CommandLine: "cat 'a name with spaces' \"'literal-quotes'\"", PipelineCommandLine: "cat input | aws s3 cp - s3://fixture/output"},
		{ExecutionID: "external-child", OperationID: "external", Argv: []string{"aws-vault", "exec", "fixture", "--", "aws", "s3", "cp", "-", "s3://fixture/output"}, CommandLine: "aws-vault exec fixture -- aws s3 cp - s3://fixture/output", PipelineCommandLine: "cat input | aws s3 cp - s3://fixture/output"},
	}
	event := NewEvent(ActionObservation{Tool: "command", SessionID: "session", ActionID: "outer-model-call", CommandLine: "misleading display; never tokenize as argv", BoundStages: stages, DeclaredDestinations: []string{"declared.example"}, Boundary: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressProxy}})
	if len(event.executionGroups) != 2 {
		t.Fatalf("bound stages lost: %+v", event)
	}
	first, second := event.executionGroups[0], event.executionGroups[1]
	if !reflect.DeepEqual(first.Argv, stages[0].Argv) || !reflect.DeepEqual(first.Image, []string{"cat"}) || first.ActionID != "read-child" {
		t.Fatalf("native bound identity/argv changed: %+v", first)
	}
	if !reflect.DeepEqual(second.Image, []string{"aws"}) || !reflect.DeepEqual(second.ApiAction, []string{"s3:cp"}) || second.ActionID != "external-child" || second.PipelineCommandLine != stages[1].PipelineCommandLine {
		t.Fatalf("wrapper/pipeline identity lost: %+v", second)
	}
	stages[0].Argv[1] = "changed after boundary"
	if first.Argv[1] != "a name with spaces" {
		t.Fatal("event retained mutable argv")
	}
	if !reflect.DeepEqual(first.DeclaredDestination, []string{"declared.example"}) {
		t.Fatal("declared destination facts lost")
	}
	literalAssignment := NewEvent(ActionObservation{Tool: "command", BoundStages: []toolcontract.ExecutionStage{{ExecutionID: "literal-assignment", Argv: []string{"FIXTURE=program", "argument"}}}})
	if !reflect.DeepEqual(literalAssignment.Image, []string{"fixture=program"}) {
		t.Fatalf("bound executable became a variable assignment: %+v", literalAssignment.Image)
	}
	quoted := NewEvent(ActionObservation{Tool: "command", BoundStages: []toolcontract.ExecutionStage{{ExecutionID: "literal", Argv: []string{"'curl'", "fixture"}}}})
	if !reflect.DeepEqual(quoted.Image, []string{"'curl'"}) {
		t.Fatalf("bound literal quote became syntax: %+v", quoted.Image)
	}
}

func TestBoundActionUsesSharedDetectionProjectionWithoutInventedReach(t *testing.T) {
	source := NewGateSource(nil)
	dbCmd := toolcontract.SessionDatabaseCommand()
	if dbCmd == "" {
		t.Fatal("expected declared session database command")
	}
	catStage := toolcontract.ExecutionStage{
		ExecutionID:         "cat-child",
		OperationID:         "read",
		Argv:                []string{"cat", "input"},
		CommandLine:         "cat input",
		PipelineCommandLine: "cat input",
	}
	dbArgv := []string{dbCmd, "/@db/session.db", "DELETE FROM invoices"}
	dbStage := toolcontract.ExecutionStage{
		ExecutionID:         "db-child",
		OperationID:         dbCmd,
		Argv:                dbArgv,
		CommandLine:         dbCmd + " /@db/session.db 'DELETE FROM invoices'",
		PipelineCommandLine: dbCmd + " /@db/session.db 'DELETE FROM invoices'",
		DatabaseBatch:       toolcontract.BoundDatabaseBatch("db-child", dbArgv),
	}

	// Single non-database bound stage never invents local reach or falls back to args text.
	single := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:        "command",
			ActionID:    "outer",
			Args:        map[string]any{"command": "rm misleading"},
			BoundStages: []toolcontract.ExecutionStage{catStage},
		},
		Scope: hitl.ActionScope{SessionID: "session"},
	}
	observation := source.observationFor(single)
	event := NewEvent(observation)
	if event.ActionID != "cat-child" || !reflect.DeepEqual(event.Image, []string{"cat"}) || event.EffectReach != EffectReachUnproven {
		t.Fatalf("bound action used legacy text or invented local proof: %+v", event)
	}

	// Single session-database bound stage receives local reach.
	singleDB := single
	singleDB.Invocation.BoundStages = []toolcontract.ExecutionStage{dbStage}
	dbObs := source.observationFor(singleDB)
	dbEvent := NewEvent(dbObs)
	if dbObs.EffectReach != EffectReachLocal || !reflect.DeepEqual(dbObs.ProcessEffectReach, []string{EffectReachLocal}) || dbEvent.EffectReach != EffectReachLocal {
		t.Fatalf("single session database stage lost local reach: obs=%+v event=%+v", dbObs, dbEvent)
	}

	// Two bound stages keep per-stage reach in either order while leaving overall reach unproven.
	for _, tc := range []struct {
		name        string
		stages      []toolcontract.ExecutionStage
		wantReaches []string
		wantIDs     []string
	}{
		{
			name:        "database-first",
			stages:      []toolcontract.ExecutionStage{dbStage, catStage},
			wantReaches: []string{EffectReachLocal, EffectReachUnproven},
			wantIDs:     []string{"db-child", "cat-child"},
		},
		{
			name:        "database-second",
			stages:      []toolcontract.ExecutionStage{catStage, dbStage},
			wantReaches: []string{EffectReachUnproven, EffectReachLocal},
			wantIDs:     []string{"cat-child", "db-child"},
		},
	} {
		multi := single
		multi.Invocation.BoundStages = tc.stages
		obs := source.observationFor(multi)
		if obs.EffectReach != EffectReachUnproven || !reflect.DeepEqual(obs.ProcessEffectReach, tc.wantReaches) {
			t.Fatalf("%s: obs reach=%q process=%v want %q / %v", tc.name, obs.EffectReach, obs.ProcessEffectReach, EffectReachUnproven, tc.wantReaches)
		}
		ev := NewEvent(obs)
		if len(ev.executionGroups) != 2 {
			t.Fatalf("%s: executionGroups=%d want 2", tc.name, len(ev.executionGroups))
		}
		for i, wantReach := range tc.wantReaches {
			grp := ev.executionGroups[i]
			if grp.ActionID != tc.wantIDs[i] || grp.EffectReach != wantReach {
				t.Fatalf("%s stage %d: action=%q reach=%q want %q / %q", tc.name, i, grp.ActionID, grp.EffectReach, tc.wantIDs[i], wantReach)
			}
		}
	}
}
