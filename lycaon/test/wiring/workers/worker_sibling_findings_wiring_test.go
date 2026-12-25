package workers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/test/wiring"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerseed"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestParallelWorkerRecordFindingSiblingInjectWiring(t *testing.T) {
	h := wiring.BuildForTest(t)
	ctx := context.Background()
	dir := t.TempDir()

	parent, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create parent", err)

	overlayA := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-a")
	overlayB := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-b")
	spawnAt := time.Now().UTC()

	taskA := wire.WorkerTask{
		ID:              "job-a",
		ParentSessionID: parent.ID,
		AgentType:       "implementer",
		Prompt:          "leg a",
		Brief:           "fixture",
		WorkspaceRoot:   overlayA,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"src/**"}},
		CreatedAt:       spawnAt,
	}
	taskB := wire.WorkerTask{
		ID:              "job-b",
		ParentSessionID: parent.ID,
		AgentType:       "implementer",
		Prompt:          "leg b",
		Brief:           "fixture",
		WorkspaceRoot:   overlayB,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"pkg/**"}},
		CreatedAt:       spawnAt,
	}
	testutil.FailErr(t, "defaults a", worker.ApplyEnqueueDefaults(&taskA, project.ProjectScope{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: dir}, worker.DefaultWorkersConfig()))
	testutil.FailErr(t, "defaults b", worker.ApplyEnqueueDefaults(&taskB, project.ProjectScope{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: dir}, worker.DefaultWorkersConfig()))
	workerseed.Send(t, h.DB, h.Workers.Queue, taskA)
	workerseed.Claim(t, h.Workers.Queue, taskA.ID)
	workerseed.Send(t, h.DB, h.Workers.Queue, taskB)
	workerseed.Claim(t, h.Workers.Queue, taskB.ID)

	childA := workerseed.OpenChat(t, h.DB, h.Workers.Queue, taskA.ID)
	childB := workerseed.OpenChat(t, h.DB, h.Workers.Queue, taskB.ID)

	configDir := filepath.Join(dir, "internal", "config")
	testutil.FailErr(t, "create config dir", os.MkdirAll(configDir, 0o755))
	testutil.FailErr(t, "write resolver", os.WriteFile(
		filepath.Join(configDir, "resolve.go"), []byte("package config\n"), 0o644,
	))
	testutil.FailErr(t, "store finding evidence", h.Store.Evidence.UpsertEvidenceRecord(ctx, childA.ID, evidence.Record{
		Handle: "read#1", Kind: "read", Shape: "file_region", Fidelity: "structured",
		SourceTool: "read", Path: "internal/config/resolve.go",
		LineRanges: []evidence.LineRange{{Start: 1, End: 1}}, Body: []string{"package config"},
	}))
	tctx := wiring.WiringToolContext(childA.ID, dir, taskA.ID)

	summary := "config resolver lives in internal/config/resolve.go:1"
	_, err = h.ToolRegistry.Run(ctx, "record_finding", map[string]any{
		"summary": summary,
		"ref":     "internal/config/resolve.go:1",
	}, tctx)
	testutil.FailErr(t, "record_finding worker a", err)

	notes, _, err := h.Sessions.Manager.Workers.Notes.RecentSiblingNotes(ctx, childB.ID, 0, 5)
	testutil.FailErr(t, "read sibling notes", err)
	if len(notes) != 1 || notes[0].Summary != summary {
		t.Fatalf("sibling notes for B = %+v want summary %q", notes, summary)
	}

	page, err := h.Sessions.Manager.Workers.Notes.PrepareSiblingNotes(workercontext.WithJob(ctx, taskB.ID), childB.ID, 5)
	testutil.FailErr(t, "prepare sibling notes", err)
	if len(page.Notes) != 1 || page.Notes[0].Summary != summary || page.Notes[0].Ref != "internal/config/resolve.go:1" {
		t.Fatalf("prepared sibling notes for B = %+v", page.Notes)
	}
	leg, err := h.Workers.ContextLoader.BuildWorkerPromptContext(workercontext.WithJob(ctx, taskB.ID), childB.ID, childB)
	testutil.FailErr(t, "build worker leg context", err)
	leg.SiblingNotes = page.Notes
	reader, err := prompts.DeclaredReader(nil, "implement")
	testutil.FailErr(t, "DeclaredReader implement", err)
	block, err := inject.RenderWorkerLegInject(ctx, prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})), reader, childB.ID, leg)
	testutil.FailErr(t, "render worker leg", err)
	for _, want := range []string{summary, page.Notes[0].Ref} {
		if !strings.Contains(block, want) {
			t.Fatalf("worker leg inject missing %q: %q", want, block)
		}
	}
}
