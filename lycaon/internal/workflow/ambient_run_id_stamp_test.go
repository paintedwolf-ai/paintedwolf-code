package workflow

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAmbientRunStampsRowsAtCreation(t *testing.T) {
	ctx := context.Background()
	sqlDB := testdbfixture.Open(t, "ambient-stamp.db")

	store := store.NewSQL(sqlDB)
	bundledDir := filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "workflows")
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	mgr := NewManager(workflowpersistence.New(sqlDB), store, reg, nil)

	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "store.Create failed", err)
	ref, err := workflowdef.LoadRegistryConfig(extpacks.OnDisk(bundledDir))
	testutil.FailErr(t, "LoadRegistryConfig", err)
	ambient, err := mgr.Ambient.StartAmbient(ctx, sess.ID, ref.ID, ref.Version)
	testutil.FailErr(t, "StartAmbient failed", err)

	rows := []api.Message{{Role: api.MessageRoleAssistant, Content: "ambient turn"}}
	testutil.FailErr(t, "stamp the row", mgr.Transcript.StampMessages(ctx, sess.ID, rows))
	if rows[0].WorkflowRunID != ambient.ID {
		t.Fatalf("workflow_run_id = %q, want the ambient run %q", rows[0].WorkflowRunID, ambient.ID)
	}
}
