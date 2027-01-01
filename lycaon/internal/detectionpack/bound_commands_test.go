package detectionpack

import (
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestBoundDetectionConsumesExactArgvAndChildIdentity(t *testing.T) {
	upload := []string{"aws-vault", "exec", "fixture", "--", "aws", "s3", "cp", "-", "s3://fixture/output"}
	stages := []toolcontract.ExecutionStage{
		{ExecutionID: "read-child", OperationID: "read", Argv: []string{"cat", "a name with spaces", "'literal-quotes'"}, Pipeline: toolcontract.PipelinePosition{After: "aws s3 cp - s3://fixture/output"}},
		{ExecutionID: "external-child", OperationID: "external", Argv: upload, Pipeline: toolcontract.PipelinePosition{Before: "cat $INPUT"}},
	}
	event := NewEvent(ActionObservation{Tool: "command", SessionID: "session", ActionID: "outer-model-call", CommandLine: "misleading display; never tokenize as argv", BoundStages: stages, DeclaredDestinations: []string{"declared.example"}, Boundary: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressProxy}})
	if len(event.executionGroups) != 2 {
		t.Fatalf("bound stages lost: %+v", event)
	}
	first, second := event.executionGroups[0], event.executionGroups[1]
	if !reflect.DeepEqual(first.Argv, stages[0].Argv) || !reflect.DeepEqual(first.Image, []string{"cat"}) || first.ActionID != "read-child" {
		t.Fatalf("native bound identity/argv changed: %+v", first)
	}
	if !reflect.DeepEqual(second.Image, []string{"aws"}) || !reflect.DeepEqual(second.ApiAction, []string{"s3:cp"}) || second.ActionID != "external-child" || second.PipelineCommandLine != " cat $INPUT | "+strings.Join(upload, " ")+" " {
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

func TestBoundActionTakesNothingFromTheOuterText(t *testing.T) {
	source := NewGateSource(nil)
	dbCmd := toolcontract.SessionDatabaseCommand()
	if dbCmd == "" {
		t.Fatal("expected declared session database command")
	}
	catStage := toolcontract.ExecutionStage{
		ExecutionID: "cat-child",
		OperationID: "read",
		Argv:        []string{"cat", "input"},
	}
	dbArgv := []string{dbCmd, "/@db/session.db", "DELETE FROM invoices"}
	dbStage := toolcontract.ExecutionStage{
		ExecutionID:   "db-child",
		OperationID:   dbCmd,
		Argv:          dbArgv,
		DatabaseBatch: toolcontract.BoundDatabaseBatch("db-child", dbArgv),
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
	if event.ActionID != "cat-child" || !reflect.DeepEqual(event.Image, []string{"cat"}) || event.CommandLine != " cat input " || event.EffectReach != EffectReachUnproven {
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

// Every command a shipped rule declares it catches is caught in each place that
// command can stand: alone, inside a shell's script, and between two pipes.
func TestShippedRulesSeeACommandWhereverItRuns(t *testing.T) {
	catalog, err := LoadCatalog(shippedInput(t))
	testutil.FailErr(t, "load detection catalog", err)
	checked := 0
	for _, pack := range catalog.Packs {
		corpus := loadFixtures(t, pack.ID)
		for _, rule := range pack.Rules {
			row, ok := corpus.RowFor(rule.Slug)
			if !ok || rule.Source != SourceToolExec || EffectFromTags(rule.Tags).MintsCredential {
				continue
			}
			for _, fixture := range row.Positive {
				action := fixture.Action()
				if len(action.Invocation.BoundStages) != 1 {
					continue
				}
				stage := action.Invocation.BoundStages[0]
				script := stage
				script.Argv, script.Assignments = []string{"bash", "-c", hitl.StagePipelineLine(stage)}, ""
				piped := stage
				piped.Pipeline = toolcontract.PipelinePosition{Before: "printf fixture", After: "sort"}
				source := NewGateSource(NewMatcher(&Catalog{Packs: []Pack{{ID: pack.ID, Enabled: true, Rules: []Rule{rule}}}}))
				for place, placed := range map[string]toolcontract.ExecutionStage{"alone": stage, "script": script, "pipeline": piped} {
					action.Invocation.BoundStages = []toolcontract.ExecutionStage{placed}
					if _, ok := source.MatchAction(action, gate.PostureStrict); !ok {
						t.Errorf("%s/%s does not see %q %s", pack.ID, rule.Slug, fixture.Command, place)
					}
				}
				checked++
			}
		}
	}
	if checked == 0 {
		t.Fatal("no shipped rule declares a command")
	}
}

// A stage is judged from the directory it runs in, not from the project.
func TestReachFollowsTheDirectoryOfTheStage(t *testing.T) {
	project, elsewhere := t.TempDir(), t.TempDir()
	reach := func(argv []string, directory string) string {
		t.Helper()
		return NewEvent(NewGateSource(nil).observationFor(hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "command", BoundStages: []toolcontract.ExecutionStage{{ExecutionID: "child", Argv: argv, Directory: directory}}},
			Scope:      hitl.ActionScope{ProjectDir: project},
			Execution:  hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, WriteRoots: []string{project}}},
		})).EffectReach
	}
	remove := []string{"rm", "-rf", "build"}
	for directory, want := range map[string]string{
		project: EffectReachLocal, filepath.Join(project, "web"): EffectReachLocal,
		elsewhere: EffectReachUnproven, "": EffectReachUnproven,
	} {
		if got := reach(remove, directory); got != want {
			t.Errorf("removal in %q reaches %q, want %q", directory, got, want)
		}
	}
	if got := reach([]string{"rm", "-rf", filepath.Join(elsewhere, "build")}, project); got != EffectReachUnproven {
		t.Errorf("removal outside the project reaches %q", got)
	}
}

// Every file an action writes reaches the rules, however many there are, and a
// file it only reads or stages does not.
func TestWrittenFilesHoldEveryChangedFile(t *testing.T) {
	var targets []hitl.NativePathTarget
	for i := range 500 {
		targets = append(targets, hitl.NativePathTarget{Path: fmt.Sprintf("/project/%03d", i), Write: true})
	}
	targets = append(targets, hitl.NativePathTarget{Path: "/project/read"}, hitl.NativePathTarget{Path: "/project/staged", Write: true, Change: hitl.FileStaging})
	event := NewEvent(NewGateSource(nil).observationFor(hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "command", NativePathTargets: targets}}))
	if len(event.WrittenFile.names) != 500 {
		t.Fatalf("%d of 500 written files reached the rules", len(event.WrittenFile.names))
	}
}

// A rule names a system folder by the link documentation uses. A file behind
// such a link is the same file.
func TestAFileIsKnownThroughTheLinksAtTheRoot(t *testing.T) {
	for folder, link := range fspath.RootLinks() {
		if names := eventPaths([]string{folder + "/fixture"}).names; !slices.Contains(names, link+"/fixture") {
			t.Errorf("a file in %s is known as %q, not by %s", folder, names, link)
		}
	}
}
