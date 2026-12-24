package workers

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/test/wiring"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestSharedFindingReachesTheOtherWorkerAndThePerson(t *testing.T) {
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
		Status:          wire.WorkerStatusRunning,
		WorkspaceRoot:   overlayB,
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

	records := workerrecords.New(h.DB)
	coordinator := workerrecords.Actor{SessionID: parent.ID, Role: workerrecords.RoleCoordinator, PrincipalID: parent.ID}
	ids := map[string]string{}
	for job, child := range map[string]string{taskA.ID: childA.ID, taskB.ID: childB.ID} {
		created, err := records.CreateWorker(ctx, coordinator, workerrecords.Op{ID: "create-" + job}, workerrecords.WorkerSpec{Name: job, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: child})
		testutil.FailErr(t, "create worker record", err)
		_, err = records.AdmitRound(ctx, coordinator, workerrecords.Op{ID: "admit-" + job}, created.WorkerID, workerrecords.RoundSpec{JobID: job, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit round", err)
		ids[child] = created.WorkerID
	}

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

	notes := h.Sessions.Manager.Workers.Notes
	for child, want := range map[string]inject.FindingCounts{childA.ID: {}, childB.ID: {Total: 1, Unread: 1}} {
		counts, err := notes.FindingCounts(ctx, child)
		testutil.FailErr(t, "count findings", err)
		if counts != want {
			t.Fatalf("worker %s has %+v, want %+v", ids[child], counts, want)
		}
	}
	digest, err := notes.FindingsDigest(ctx, parent.ID)
	testutil.FailErr(t, "read digest", err)
	if len(digest.Findings) != 1 {
		t.Fatalf("digest = %+v", digest)
	}
	shown := digest.Findings[0]
	if shown.Summary != summary || shown.WorkerID != ids[childA.ID] || len(shown.Readers) != 1 ||
		shown.Readers[0].WorkerID != ids[childB.ID] || shown.Readers[0].ReadState != string(findings.ReadStateUnread) {
		t.Fatalf("person sees %+v", shown)
	}
}
