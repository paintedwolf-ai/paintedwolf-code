package kick_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func configRoot(t *testing.T) string {
	t.Helper()
	return testpath.ModuleRoot()
}

// The task-finished notice renders every result shape with and without the
// session records: supplied values appear, a statement only for a reader that
// can run it.
func TestWorkerResultNoticeRendersEveryShape(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configRoot(t)})
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	withRecords, err := prompts.NewReader(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		WebSearch:   true,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader withRecords", err)
	withoutRecords, err := prompts.NewReader(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		WebSearch:   true,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Offered:   []string{"skills_read"},
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader withoutRecords", err)
	shapes := map[string]map[string]any{
		"changed": {"worker": "fixer", "leg_status": "complete", "result_handle": "result-1",
			"changed": []string{"src/a.go"}, "changed_omitted": 2},
		"no changes": {"worker": "fixer", "leg_status": "complete", "result_handle": "result-2",
			"changed": []string(nil)},
		"no result": {"worker": "fixer", "leg_status": "failed", "changed": []string(nil)},
	}
	for name, notice := range shapes {
		for _, offered := range []bool{true, false} {
			reader := withoutRecords
			if offered {
				reader = withRecords
			}
			data := map[string]any{"worker_result": notice}
			prompts.MergeCoordinatorKickVarsForTools(data, reader)
			out, err := engine.RenderKick(t.Context(), reader, "coordinator-worker-task-finished", data)
			testutil.FailErr(t, name, err)
			for _, want := range []string{"`fixer`", notice["leg_status"].(string)} {
				if !strings.Contains(out, want) {
					t.Fatalf("%s offered=%v: missing %q\n%s", name, offered, want, out)
				}
			}
			if h, ok := notice["result_handle"].(string); ok && !strings.Contains(out, "`"+h+"`") {
				t.Fatalf("%s: missing handle %q\n%s", name, h, out)
			}
			for _, p := range notice["changed"].([]string) {
				if !strings.Contains(out, "`"+p+"`") {
					t.Fatalf("%s: missing changed path %q\n%s", name, p, out)
				}
			}
			if !offered {
				if strings.Contains(out, "sqlite3") {
					t.Fatalf("%s states a statement that the reader cannot run\n%s", name, out)
				}
			}
		}
	}
}

func TestCoordinatorNoticesRenderEveryNextRefusedReason(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configRoot(t)})
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	fullReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader full", err)
	readOnlyReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Offered:   []string{"skills_read"},
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader readOnly", err)

	for _, kickName := range []string{"coordinator-worker-task-finished", "coordinator-leg-finished"} {
		seen := make(map[string]api.WorkerRoundNextRefused)
		for _, refused := range api.AllWorkerRoundNextRefusedValues() {
			for _, canWrite := range []bool{true, false} {
				reader := readOnlyReader
				if canWrite {
					reader = fullReader
				}
				fw := anchor.FinishedWorker{
					Worker:       "fixer",
					LegStatus:    "partial",
					ResultHandle: "result-1",
					NextRefused:  refused,
				}
				data := map[string]any{
					"worker_result": fw.Vars(),
				}
				prompts.MergeCoordinatorKickVarsForTools(data, reader)
				out, err := engine.RenderKick(t.Context(), reader, kickName, data)
				testutil.FailErr(t, kickName+"/"+string(refused), err)
				wantCode := "`" + string(refused) + "`"
				if !strings.Contains(out, wantCode) {
					t.Fatalf("%s (%s, canWrite=%v): missing typed reason %s\n%s", kickName, refused, canWrite, wantCode, out)
				}
				desc := workerstate.DescribeNextRefused(refused, workerstate.NextRefusedDetail{})
				if !canWrite {
					if strings.Contains(out, "INSERT INTO instructions") || strings.Contains(out, "UPDATE workers SET stop") || strings.Contains(out, "Close this worker") {
						t.Fatalf("%s (%s, readOnly): offered write action\n%s", kickName, refused, out)
					}
				} else {
					if desc.CanInstruct && !strings.Contains(out, "INSERT INTO instructions(worker_id, text) VALUES ('fixer'") {
						t.Fatalf("%s (%s): expected act-instruct-worker with worker name\n%s", kickName, refused, out)
					}
					if desc.CanClose && !strings.Contains(out, "UPDATE workers SET stop = 'requested' WHERE name = 'fixer'") {
						t.Fatalf("%s (%s): expected act-stop-worker with worker name\n%s", kickName, refused, out)
					}
					if prev, dup := seen[out]; dup {
						t.Fatalf("%s: %q and %q rendered identical text", kickName, prev, refused)
					}
					seen[out] = refused
				}
			}
		}
	}
}
