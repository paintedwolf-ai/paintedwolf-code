package workers

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/test/wiring"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/findings/findingstest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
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
		Status:          wire.WorkerStatusRunning,
		WorkerFolders:   wire.WorkerFolders{WorkspaceRoot: overlayA},
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"src/**"}},
		CreatedAt:       spawnAt,
	}
	taskB := wire.WorkerTask{
		ID:              "job-b",
		ParentSessionID: parent.ID,
		AgentType:       "implementer",
		Prompt:          "leg b",
		Brief:           "fixture",
		Status:          wire.WorkerStatusRunning,
		WorkerFolders:   wire.WorkerFolders{WorkspaceRoot: overlayB},
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"pkg/**"}},
		CreatedAt:       spawnAt,
	}
	testutil.FailErr(t, "defaults a", worker.ApplyEnqueueDefaults(&taskA, project.ProjectScope{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: dir}, worker.DefaultWorkersConfig()))
	testutil.FailErr(t, "defaults b", worker.ApplyEnqueueDefaults(&taskB, project.ProjectScope{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: dir}, worker.DefaultWorkersConfig()))
	_, err = h.Workers.Queue.Enqueue(ctx, taskA)
	testutil.FailErr(t, "enqueue a", err)
	_, err = h.Workers.Queue.Enqueue(ctx, taskB)
	testutil.FailErr(t, "enqueue b", err)

	childA, err := h.Store.Sessions.CreateChild(ctx, parent, wire.SpawnChildRequest{AgentType: "implementer", Prompt: "leg a"})
	testutil.FailErr(t, "create child a", err)
	childB, err := h.Store.Sessions.CreateChild(ctx, parent, wire.SpawnChildRequest{AgentType: "implementer", Prompt: "leg b"})
	testutil.FailErr(t, "create child b", err)
	testutil.FailErr(t, "link a", h.Workers.Queue.SetChildSessionID(ctx, taskA.ID, childA.ID))
	testutil.FailErr(t, "link b", h.Workers.Queue.SetChildSessionID(ctx, taskB.ID, childB.ID))
	_, err = h.Workers.Queue.Branches.ClaimWorkerBranch(ctx, taskB.ID)
	testutil.FailErr(t, "claim branch b", err)

	summary := "config resolver lives in internal/config/resolve.go:1"
	_, err = findingstest.Over(h.DB, findings.NewSQLStore(h.DB)).Append(ctx, parent.ID, taskA.ID, summary, "internal/config/resolve.go:1", "")
	testutil.FailErr(t, "share the finding of worker a", err)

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
