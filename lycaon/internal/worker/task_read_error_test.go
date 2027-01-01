package worker

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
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
	return api.WorkerFailure{Code: "worker_workspace_unavailable"}
}

func TestKeptChangesDescribeSetsFolderFoundOnlyWhenFolderExists(t *testing.T) {
	existing := t.TempDir()
	missing := filepath.Join(existing, "gone")

	kFound := keptChanges{
		changes: RoundChanges{Err: errors.New("inspect failed")},
		unsaved: errors.New("inspect failed"),
	}
	rFound := &captureFailureRenderer{}
	kFound.describe(rFound, existing, false)
	uFound, ok := errors.AsType[*UnsavedChangesError](rFound.seen)
	if !ok || !uFound.Inspection || !uFound.FolderFound || uFound.Folder != existing {
		t.Fatalf("existing folder describe = %+v, want Inspection=true FolderFound=true", uFound)
	}

	kMissing := keptChanges{
		changes: RoundChanges{Err: errors.New("inspect failed")},
		unsaved: errors.New("inspect failed"),
	}
	rMissing := &captureFailureRenderer{}
	kMissing.describe(rMissing, missing, false)
	uMissing, ok := errors.AsType[*UnsavedChangesError](rMissing.seen)
	if !ok || !uMissing.Inspection || uMissing.FolderFound || uMissing.Folder != missing {
		t.Fatalf("missing folder describe = %+v, want Inspection=true FolderFound=false", uMissing)
	}
}
