package worker

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBeginMergeApplyClaimsPendingOnce(t *testing.T) {
	ctx := context.Background()
	sqlDB := testdbfixture.Open(t, "store.db")
	store := NewSQLStore(sqlDB)
	qServices := NewSQLServices(sqlDB, 8)
	q := qServices.Queue
	dir := t.TempDir()
	testdbseed.InsertSessionWithRoot(t, sqlDB, "parent-1", testdbseed.DefaultProjectID, dir)
	id, err := q.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: "parent-1",
		ProjectID:       testdbseed.DefaultProjectID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Prompt:          "write",
		Brief:           "Update a.go",
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"a.go"}},
	})
	testutil.FailErr(t, "Enqueue", err)
	bound, err := store.SetWorkerWorkspace(ctx, id, filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches", id), testbaseline.Durable(t, "root", sqlDB, id, t.TempDir()))
	testutil.FailErr(t, "SetWorkerWorkspace", err)
	if !bound {
		t.Fatal("expected workspace root CAS to win on an unbound job")
	}
	testutil.FailErr(t, "SetMergeStatus", qServices.Promotions.SetMergeStatus(ctx, id, api.WorkerMergeStatusPending))

	token, ok, err := qServices.Promotions.BeginMergeApply(ctx, id)
	testutil.FailErr(t, "BeginMergeApply first", err)
	if !ok || token == "" {
		t.Fatalf("expected first claim with token, got ok=%v token=%q", ok, token)
	}
	_, ok, err = qServices.Promotions.BeginMergeApply(ctx, id)
	testutil.FailErr(t, "BeginMergeApply second", err)
	if ok {
		t.Fatal("expected second claim to fail while applying")
	}
	task, found := qServices.Tasks.Get(id)
	if !found || task.MergeStatus != api.WorkerMergeStatusApplying {
		t.Fatalf("status = %q found=%v", task.MergeStatus, found)
	}
}

func TestPromotionMutationsRequirePersistence(t *testing.T) {
	for _, store := range []*PromotionStore{nil, {}} {
		if err := store.SetMergeStatus(t.Context(), "job", api.WorkerMergeStatusRejected); err == nil {
			t.Fatal("promotion state mutation accepted absent persistence")
		}
		if err := store.ClearWorkerWorkspace(t.Context(), "job"); err == nil {
			t.Fatal("workspace metadata mutation accepted absent persistence")
		}
	}
}
