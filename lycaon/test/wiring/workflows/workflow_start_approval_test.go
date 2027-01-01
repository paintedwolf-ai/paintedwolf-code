package workflows

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"

	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestASlashCommandStartsAWorkflow(t *testing.T) {
	h := wiring.BuildForTest(t)
	dir := t.TempDir()
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{
		Posture: wire.SessionPostureBuild,
	}, dir)
	testutil.FailErr(t, "create session in store", err)

	_, handled, err := h.Workflows.Manager.Slash.TrySlashPrompt(context.Background(), sess.ID, "/plan", "")
	testutil.FailErr(t, "h.Workflows.Manager.Slash.TrySlashPrompt failed", err)
	if !handled {
		t.Fatal("expected /plan handled")
	}
	active, err := h.Workflows.Manager.Store.Runs.ActiveBySession(context.Background(), sess.ID)
	testutil.FailErr(t, "h.Workflows.Manager.GetActive failed", err)
	if active.WorkflowID != "plan" {
		t.Fatalf("workflow_id = %q", active.WorkflowID)
	}
}
