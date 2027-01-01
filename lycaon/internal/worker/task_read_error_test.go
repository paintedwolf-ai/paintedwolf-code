package worker

import (
	"context"
	"errors"
	"testing"

	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubFailingTasks struct {
	WorkerTasks
	err error
}

func (s *stubFailingTasks) ReadTask(context.Context, string) (*api.WorkerTask, bool, error) {
	return nil, false, s.err
}

type stubNonNilQueue struct{ WorkerQueue }
type stubNonNilDecisions struct{ sessiondecisions.Store }
type stubNonNilResolver struct{ DecisionResolver }
type stubNonNilShown struct{}

func (stubNonNilShown) Take(string, string, api.WorkerDecisionRequest) bool { return false }

func TestAnswerDecisionServicePropagatesTaskReadError(t *testing.T) {
	boom := errors.New("task store offline")
	svc := &AnswerDecisionService{
		Queue:     &stubNonNilQueue{},
		Tasks:     &stubFailingTasks{err: boom},
		Decisions: &stubNonNilDecisions{},
		Resolver:  &stubNonNilResolver{},
		Shown:     stubNonNilShown{},
	}
	_, err := svc.AnswerJob(t.Context(), "sess-1", "w-1", "job-1", "yes", DecisionResolvedByCoordinator)
	if !errors.Is(err, boom) {
		t.Fatalf("AnswerJob err = %v, want %v", err, boom)
	}
}

func TestRecoverExpiredWorkerJobsReportsTaskReadError(t *testing.T) {
	boom := errors.New("task read failed")
	recovered, err := recoverExpiredWorkerJobs(t.Context(), &stubNonNilQueue{}, &stubFailingTasks{err: boom}, []string{"job-1"})
	if !errors.Is(err, boom) || len(recovered) != 0 {
		t.Fatalf("recoverExpiredWorkerJobs = (%v, %v), want (nil, %v)", recovered, err, boom)
	}
}

type captureFailureRenderer struct {
	seen error
}

func (c *captureFailureRenderer) RenderExecuteFailure(err error) api.WorkerFailure {
	c.seen = err
	out := api.WorkerFailure{Code: "worker_workspace_unavailable"}
	if unsaved, ok := errors.AsType[*UnsavedChangesError](err); ok {
		out.Message = string(unsaved.Files.Place) + " " + unsaved.Files.Folder
	}
	return out
}

func TestAStoredResultNamesWhereItsFilesWentLast(t *testing.T) {
	renderer := &captureFailureRenderer{}
	kept := keptChanges{unsaved: errors.New("save failed")}
	kept.describe(renderer, workspace.WorkerFiles{Place: workspace.FilesInFolder, Folder: "/workers/one"})
	result := api.WorkerResult{Summary: "Done so far."}
	kept.addRecoveryNotice(&result)
	renameUnsaved(renderer, &result, workspace.WorkerFiles{Place: workspace.FilesRecovered, Folder: "/recovery/one"})
	if want := "recovered /recovery/one"; result.UnsavedChanges != want || result.Summary != "Done so far.\n\n"+want {
		t.Fatalf("result after the folder moved: %+v", result)
	}
}
