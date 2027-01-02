package anchor_test

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func kickPartsEngine(t *testing.T) (prompts.PromptTemplateEngine, prompts.Reader) {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, WebSearch: true, SessionMode: "agent"},
		prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, SurfaceID: "implement_investigate", Declared: true})
	testutil.FailErr(t, "NewReader", err)
	return prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root}), reader
}

func completedResult() map[string]any {
	return map[string]any{
		"worker": "builder", "leg_status": "complete", "result_handle": "result-1",
		"disposition": "pending", "changed": []string{"main.go"},
	}
}

func renderCatalogKick(t *testing.T, engine prompts.PromptTemplateEngine, reader prompts.Reader, render string, parts kick.PartLayout) (kick.RenderedKick, error) {
	t.Helper()
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(engine)
	kicks.QueueDeferred("s1", render, kick.WithTemplateTarget(parts), kick.WithSubject("job-1"))
	kicks.TakePendingKickIDUnless("s1", nil)
	rendered, _, _, err := kicks.RenderPendingNudgeParts(t.Context(), "s1", kick.CoordinatorKickRenderContext{
		Reader:          reader,
		CompletedResult: completedResult(),
	})
	return rendered, err
}

// Every catalog kick's template separates worker data exactly when its binding
// declares instruction and worker data parts, so instructions are never
// delivered as data and worker data is never delivered as instruction. A split
// kick renders a leading host instruction followed by worker data only.
func TestCatalogKicksKeepInstructionAndWorkerDataApart(t *testing.T) {
	reg := loadTestRegistry(t)
	engine, reader := kickPartsEngine(t)
	const boundary = "\x1ecatalog-part-boundary\x1e"
	split := 0
	for _, binding := range reg.AllInform() {
		if binding.HintCode != "" {
			continue
		}
		t.Run(binding.Render, func(t *testing.T) {
			raw, err := engine.RenderKick(t.Context(), reader, binding.Render, map[string]any{
				kick.SplitPartsVar: boundary,
				"worker_result":    completedResult(),
			})
			testutil.FailErr(t, "render template", err)
			declared := binding.Parts == kick.PartsInstructionThenWorkerData
			if separates := strings.Contains(raw, boundary); separates != declared {
				t.Fatalf("template separates worker data = %v, binding declares parts %q", separates, binding.Parts)
			}
			if !declared {
				return
			}
			split++
			rendered, err := renderCatalogKick(t, engine, reader, binding.Render, binding.Parts)
			testutil.FailErr(t, "render declared layout", err)
			if len(rendered.Parts) != 2 {
				t.Fatalf("split kick rendered %d parts, want instruction and worker data", len(rendered.Parts))
			}
			if first := rendered.Parts[0]; first.Source != api.ContentSourceKickInstruction || first.Authority != api.ContentAuthoritySystem {
				t.Fatalf("leading part is not a host instruction: %+v", first)
			}
			if data := rendered.Parts[1]; data.Source != api.ContentSourceWorkerResultData || data.Authority != api.ContentAuthorityNone {
				t.Fatalf("part after the instruction is not worker data: %+v", data)
			}
		})
	}
	if split == 0 {
		t.Fatal("no catalog kick declares worker data parts")
	}
}

// A kick waits in its queue while folders and their databases change, so a
// template that lists folders lists those current at delivery.
func TestCatalogKicksThatListFoldersListCurrentOnes(t *testing.T) {
	reg := loadTestRegistry(t)
	engine, reader := kickPartsEngine(t)
	folders := func(variable string) map[string]any {
		return map[string]any{
			"after_count": 1,
			"after":       []map[string]any{{"id": "root", "label": variable, "variable": variable}},
		}
	}
	listing := 0
	for _, binding := range reg.AllInform() {
		if binding.HintCode != "" {
			continue
		}
		t.Run(binding.Render, func(t *testing.T) {
			data := folders("QUEUED_FOLDER")
			data["worker_result"] = completedResult()
			raw, err := engine.RenderKick(t.Context(), reader, binding.Render, data)
			testutil.FailErr(t, "render template", err)
			if lists := strings.Contains(raw, "QUEUED_FOLDER"); lists != binding.CurrentRoots {
				t.Fatalf("template lists folders = %v, binding declares current_roots %v", lists, binding.CurrentRoots)
			}
			if !binding.CurrentRoots {
				return
			}
			listing++
			kicks := &kick.KickEngine{}
			kicks.SetPromptEngine(engine)
			kicks.SetRootRows(func(_ context.Context, _, _ string, data map[string]any) {
				data["after"] = folders("CURRENT_FOLDER")["after"]
			})
			bus := anchor.NewBus(kicks)
			bus.SetRegistry(reg)
			bus.Emit(t.Context(), "s1", binding.On, anchor.Envelope{Vars: folders("QUEUED_FOLDER")})
			kicks.TakePendingKickIDUnless("s1", nil)
			text, _, ok, err := kicks.RenderPendingNudge(t.Context(), "s1", kick.CoordinatorKickRenderContext{Reader: reader})
			testutil.FailErr(t, "render queued kick", err)
			if !ok || !strings.Contains(text, "CURRENT_FOLDER") || strings.Contains(text, "QUEUED_FOLDER") {
				t.Fatalf("delivered folders are not current:\n%s", text)
			}

			// Same root queued without a database reflects a database newly available at delivery.
			kicksDB := &kick.KickEngine{}
			kicksDB.SetPromptEngine(engine)
			kicksDB.SetRootRows(func(_ context.Context, _, _ string, data map[string]any) {
				data["after"] = []map[string]any{{
					"id":       "root",
					"label":    "SAME_FOLDER",
					"variable": "SAME_FOLDER",
					"database": map[string]any{"Operand": "$db_same", "Index": true},
				}}
			})
			busDB := anchor.NewBus(kicksDB)
			busDB.SetRegistry(reg)
			busDB.Emit(t.Context(), "s1", binding.On, anchor.Envelope{Vars: folders("SAME_FOLDER")})
			kicksDB.TakePendingKickIDUnless("s1", nil)
			dbText, _, dbOK, err := kicksDB.RenderPendingNudge(t.Context(), "s1", kick.CoordinatorKickRenderContext{Reader: reader})
			testutil.FailErr(t, "render queued kick with new database", err)
			if !dbOK || !strings.Contains(dbText, "$db_same") || !strings.Contains(dbText, "Source index") {
				t.Fatalf("delivered nudge did not reflect database newly available on same root:\n%s", dbText)
			}
		})
	}
	if listing == 0 {
		t.Fatal("no catalog kick lists folders")
	}
}

func TestBindingRejectsAnInvalidInformLayout(t *testing.T) {
	for name, doc := range map[string]anchor.WorkflowInject{
		"unknown layout":          {On: "worker.task.finished", Effect: "inform", Render: "coordinator-worker-task-finished", Parts: "data_first"},
		"hint target":             {On: "worker.task.finished", Effect: "inform", Render: "coordinator-worker-task-finished", HintCode: "SOME_HINT", Parts: "instruction_then_worker_data"},
		"current roots of a hint": {On: "project.roots.changed", Effect: "inform", Render: "coordinator-roots-changed", HintCode: "SOME_HINT", CurrentRoots: true},
		"inform without render":   {On: "worker.task.finished", Effect: "inform"},
		"hint without inform":     {On: "worker.task.finished", Effect: "warn", HintCode: "SOME_HINT"},
	} {
		if _, err := anchor.NewWorkflowBinding(doc, "wf", "1"); err == nil {
			t.Fatalf("%s: binding accepted", name)
		}
	}
}
