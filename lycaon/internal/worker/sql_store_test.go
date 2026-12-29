package worker

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerprogress"
	"github.com/lycaon/lycaon/pkg/api"
	"sync"
	"testing"
)

func TestSQLStoreClaimNextAtomic(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")

	store := NewSQLStore(sqlDB)
	testdbseed.InsertProject(t, sqlDB, testdbseed.DefaultProjectID)
	task := api.WorkerTask{
		ProjectID:       testdbseed.DefaultProjectID,
		AgentType:       "implementer",
		Prompt:          "fixture",
		Brief:           "fixture",
		ExecutionTarget: api.ExecutionTargetLocal,
		Status:          api.WorkerStatusPending,
	}
	if err := store.InsertTask(context.Background(), task); err != nil {
		testutil.FailErr(t, "store.InsertTask failed", err)
	}
	pending, err := store.List(context.Background(), testdbseed.DefaultProjectID, api.WorkerStatusPending)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %#v err=%v", pending, err)
	}
	wantID := pending[0].ID

	var wg sync.WaitGroup
	claims := make(chan string, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := store.ClaimNext(context.Background(), ClaimRequest{
				ClaimedBy:       "claimer",
				ExecutionTarget: api.ExecutionTargetLocal,
			}, 0, nil)
			if errors.Is(err, ErrNoPendingJobs) {
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			claims <- got.ID
		}()
	}
	wg.Wait()
	close(claims)

	var ids []string
	for id := range claims {
		ids = append(ids, id)
	}
	if len(ids) != 1 {
		t.Fatalf("expected exactly one claim, got %d ids=%v", len(ids), ids)
	}
	if ids[0] != wantID {
		t.Fatalf("claimed id = %q want %q", ids[0], wantID)
	}
}

func TestSQLStoreProgressIsScopedToWorkerJob(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")

	store := NewSQLStore(sqlDB)
	testdbseed.InsertProject(t, sqlDB, testdbseed.DefaultProjectID)
	base := api.WorkerTask{
		ProjectID:       testdbseed.DefaultProjectID,
		AgentType:       "repo-researcher",
		Prompt:          "fixture",
		Brief:           "fixture",
		ExecutionTarget: api.ExecutionTargetLocal,
		Status:          api.WorkerStatusPending,
	}
	first := base
	first.ID = "11111111-1111-4111-8111-111111111111"
	second := base
	second.ID = "22222222-2222-4222-8222-222222222222"
	testutil.FailErr(t, "insert first worker", store.InsertTask(t.Context(), first))
	testutil.FailErr(t, "insert second worker", store.InsertTask(t.Context(), second))
	secondBefore, ok := store.getTask(t.Context(), second.ID)
	if !ok {
		t.Fatal("second worker not found before progress update")
	}

	testutil.FailErr(t, "set first progress", store.SetProgress(t.Context(), first.ID, workerprogress.Snapshot{
		ToolLoopsUsed: 12,
		ToolCallsUsed: 45,
	}))

	gotFirst, ok := store.getTask(t.Context(), first.ID)
	if !ok {
		t.Fatal("first worker not found")
	}
	gotSecond, ok := store.getTask(t.Context(), second.ID)
	if !ok {
		t.Fatal("second worker not found")
	}
	if gotFirst.ToolLoopsUsed != 12 || gotFirst.ToolCallsUsed != 45 {
		t.Fatalf("first progress = %+v", gotFirst)
	}
	if gotSecond.ToolLoopsUsed != secondBefore.ToolLoopsUsed ||
		gotSecond.ToolCallsUsed != secondBefore.ToolCallsUsed {
		t.Fatalf("second progress changed = %+v", gotSecond)
	}
}

func TestInsertTaskRejectsUnknownStatus(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	store := NewSQLStore(sqlDB)
	testdbseed.InsertProject(t, sqlDB, testdbseed.DefaultProjectID)

	bad := api.WorkerTask{
		ProjectID:       testdbseed.DefaultProjectID,
		AgentType:       "implementer",
		Prompt:          "fixture",
		Brief:           "fixture",
		ExecutionTarget: api.ExecutionTargetLocal,
		Status:          api.WorkerStatus("bogus"),
	}
	if err := store.InsertTask(t.Context(), bad); err == nil {
		t.Fatal("InsertTask with unknown status = nil error, want fail-closed error")
	}
}
