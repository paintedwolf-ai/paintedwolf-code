package wiring

import (
	"net/http"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestBuildForTestComposition(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "custom-test",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "only"},
		},
	})
	h := BuildForTest(t, WithRecordingLLM(), WithManifestRegistry(map[string]workflowdef.Manifest{
		manifest.ID + "@" + manifest.Version: manifest,
	}))
	if h.Server == nil || h.Sessions.Manager == nil || h.Workflows.Manager == nil || h.DB == nil || h.ToolRegistry == nil {
		t.Fatalf("incomplete harness composition: %+v", h)
	}
	if h.Sessions.Manager.Coordinator.Guards.Policy() == nil {
		t.Fatal("rule engine required for posture-aware prompts")
	}
	if h.Recording == nil {
		t.Fatal("recording client required")
	}
	got, err := h.Workflows.Manager.Resolver.Overlay.Get(manifest.ID, manifest.Version)
	testutil.FailErr(t, "h.Workflows.Manager.Resolver.Overlay.Get failed", err)
	if got.ID != manifest.ID {
		t.Fatalf("manifest = %+v", got)
	}
}

func TestServedAppCompletesWorkerJob(t *testing.T) {
	h := BuildForTest(t)
	baseURL := h.Start(t)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/v1/projects", nil)
	testutil.FailErr(t, "create served request", err)
	req.Header.Set("Authorization", "Bearer "+h.APIToken)
	req.Close = true
	resp, err := http.DefaultClient.Do(req)
	testutil.FailErr(t, "read projects from listener", err)
	testutil.FailErr(t, "close projects response", resp.Body.Close())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("served projects status = %d", resp.StatusCode)
	}

	ctx := t.Context()
	dir := h.ProjectDir(t, "worker")
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "CreateHarnessSession failed", err)
	h.SeedProgress(t, ctx, sess.ID)

	_, err = h.ToolRegistry.Run(
		ctx,
		"task",
		TaskToolArgs(orchestration.ProfileRepoResearcher, "inspect feature"),
		h.CoordinatorToolContext(t, ctx, sess, dir),
	)
	testutil.FailErr(t, "task tool failed", err)

	testutil.WaitFor(t, "the worker job completes and its outcome is delivered", func() bool {
		FailOnEndedWorker(t, h, ctx, sess.ProjectID)
		jobs, err := h.Workers.Tasks.ListBySession(ctx, sess.ProjectID, sess.ID, wire.WorkerStatusComplete)
		if err != nil || len(jobs) != 1 {
			return false
		}
		pending, err := h.Workers.Tasks.ListPendingOutcomes(ctx)
		return err == nil && len(pending) == 0
	})
}

// A boot that swaps the bundled source makes the next boot inventory every
// stock pack again.
func TestBuildForTestKeepsTheBundledSourceGeneration(t *testing.T) {
	before := config.SourceGeneration()
	BuildForTest(t)
	if after := config.SourceGeneration(); after != before {
		t.Fatalf("bundled source generation moved from %d to %d during a boot", before, after)
	}
}

func TestBuildForTestAtReopensTheStoreItLeft(t *testing.T) {
	dir := t.TempDir()
	var sessionID string
	t.Run("first boot", func(t *testing.T) {
		h := BuildForTestAt(t, dir)
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, h.ProjectDir(t, "project"))
		testutil.FailErr(t, "create session", err)
		sessionID = sess.ID
	})
	h := BuildForTestAt(t, dir)
	sess, err := h.Store.Sessions.Get(t.Context(), sessionID)
	testutil.FailErr(t, "read the session the first boot created", err)
	if sess.ID != sessionID {
		t.Fatalf("second boot read session %q, want %q", sess.ID, sessionID)
	}
}
