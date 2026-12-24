package worker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type stoppedWorkerRead struct {
	name    string
	stopped bool
	err     error
}

func (r stoppedWorkerRead) WorkerStoppedWithWorkLeft(context.Context, workerrecords.Actor, string) (string, bool, error) {
	return r.name, r.stopped, r.err
}

// A reply distinguishes a worker with nothing to report from one that could not be read.
func TestResultWorkerStateKeepsAFailedRead(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		read stoppedWorkerRead
		want api.ResultWorkerState
	}{
		"stopped with work left": {stoppedWorkerRead{name: "fixer", stopped: true}, api.ResultWorkerState{Worker: "fixer", WorkerStoppedWithWorkLeft: true}},
		"nothing left":           {stoppedWorkerRead{name: "fixer"}, api.ResultWorkerState{}},
		"unreadable":             {stoppedWorkerRead{err: errors.New("database read failed")}, api.ResultWorkerState{WorkerStateUnavailable: true}},
	} {
		if got := ReadResultWorkerState(t.Context(), tc.read, workerrecords.Actor{}, "result-1"); got != tc.want {
			t.Errorf("%s: state = %+v, want %+v", name, got, tc.want)
		}
	}
}

func TestFormatOverlayPromoteHostContentPrefix(t *testing.T) {
	out := api.WorkerMergeResult{
		JobID:        "job-a",
		ResultHandle: "result-a",
		Mode:         "merge",
		Status:       api.WorkerMergeStatusMerged,
	}
	content, err := formatOverlayPromoteHostContent(context.Background(), "job-a", out, api.ResultWorkerState{}, nil)
	if err != nil {
		t.Fatalf("formatOverlayPromoteHostContent: %v", err)
	}
	if !strings.HasPrefix(content, hostmarker.OverlayPromoteEventPrefix) {
		t.Fatalf("content = %q want host promote prefix", content)
	}
	if !strings.Contains(content, `"result_handle":"result-a"`) || strings.Contains(content, "job-a") {
		t.Fatalf("content = %q want the result handle and no job", content)
	}
}

func TestFormatOverlayPromoteHostContentRejectPayload(t *testing.T) {
	out := api.WorkerMergeResult{
		JobID:        "job-conflict",
		ResultHandle: "result-conflict",
		Conflicts:    []api.WorkerMergeConflict{{Path: "a.go"}},
	}
	content, err := formatOverlayPromoteHostContent(context.Background(), "job-conflict", out, api.ResultWorkerState{},
		errors.New("Rejected: overlay\nCode: OVERLAY_PROMOTE_CONFLICT"))
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.HasPrefix(content, hostmarker.OverlayPromoteEventPrefix) {
		t.Fatalf("content = %q want host promote prefix on reject payload", content)
	}
	if !strings.Contains(content, `"result_handle":"result-conflict"`) || strings.Contains(content, `"job_id"`) {
		t.Fatalf("content = %q want merge JSON payload by handle", content)
	}
}

func TestFormatOverlayPromoteHostContentEmptyPayloadOnBareReject(t *testing.T) {
	content, err := formatOverlayPromoteHostContent(context.Background(), "", api.WorkerMergeResult{}, api.ResultWorkerState{},
		errors.New("Rejected: missing\nCode: OVERLAY_PROMOTE_NOT_FOUND"))
	if err == nil {
		t.Fatal("expected error")
	}
	if content != "" {
		t.Fatalf("content = %q want empty", content)
	}
}

func TestFormatOverlayPromoteHostContentRecipientAuthority(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	t.Cleanup(func() { guidance.SetGuidanceRenderer(nil) })

	out := api.WorkerMergeResult{
		JobID:        "job-a",
		ResultHandle: "result-a",
		Status:       api.WorkerMergeStatusMerged,
		Rebased: []api.OverlayRebaseOutcome{{
			OverlayID: "result-b",
			Status:    api.WorkerMergeStatusRebasing,
			Conflicts: []string{"pkg/main.go"},
		}},
	}

	withoutReach, err := formatOverlayPromoteHostContent(context.Background(), "result-a", out, api.ResultWorkerState{}, nil)
	if err != nil {
		t.Fatalf("formatOverlayPromoteHostContent without reach: %v", err)
	}
	if !strings.Contains(withoutReach, "Code: OVERLAY_REBASE_CONFLICT") || !strings.Contains(withoutReach, "`pkg/main.go`") {
		t.Fatalf("missing conflict occurrence details:\n%s", withoutReach)
	}
	if strings.Contains(withoutReach, "`preview_overlay`") || strings.Contains(withoutReach, "`promote_overlay`") || strings.Contains(withoutReach, "`instruct_worker`") {
		t.Fatalf("unestablished context leaked stock tool instructions:\n%s", withoutReach)
	}

	admittedCtx := toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, "preview_overlay"))
	withPreview, err := formatOverlayPromoteHostContent(admittedCtx, "result-a", out, api.ResultWorkerState{}, nil)
	if err != nil {
		t.Fatalf("formatOverlayPromoteHostContent with preview reach: %v", err)
	}
	if !strings.Contains(withPreview, "`preview_overlay`") || strings.Contains(withPreview, "`promote_overlay`") {
		t.Fatalf("admitted reach did not match rendered instructions:\n%s", withPreview)
	}
}

// lookupLimitedQueue serves its task for the first reads only, so a job can
// vanish between the lookup that picks the promote lock and the reread under it.
type lookupLimitedQueue struct {
	task  api.WorkerTask
	reads int
	limit int
}

func (q *lookupLimitedQueue) Get(string) (*api.WorkerTask, bool) {
	q.reads++
	if q.reads > q.limit {
		return nil, false
	}
	task := q.task
	return &task, true
}

// Every overlay operation refuses a job it cannot find, one that disappears
// under the promote lock, and one another session owns, with that typed code.
func TestOverlayOperationsRefuseJobsTheyCannotAct(t *testing.T) {
	t.Parallel()
	const session = "sess-owner"
	operations := map[string]func(context.Context, *MergeService, string) error{
		"preview": func(ctx context.Context, s *MergeService, id string) error {
			_, err := s.PreviewForSession(ctx, session, id, "", nil)
			return err
		},
		"promote": func(ctx context.Context, s *MergeService, id string) error {
			_, err := s.PromoteOverlay(ctx, session, id, api.PromoteOverlayInput{})
			return err
		},
		"reject": func(ctx context.Context, s *MergeService, id string) error {
			_, err := s.RejectOverlay(ctx, session, id, "")
			return err
		},
		"rebase": func(ctx context.Context, s *MergeService, id string) error {
			_, err := s.RebaseChildren(ctx, session, id)
			return err
		},
	}
	states := []struct {
		name   string
		owner  string
		limit  int
		status api.WorkerMergeStatus
		want   policycode.Code
	}{
		{name: "absent", owner: session, limit: 0, want: policycode.OverlayPromoteNotFound},
		{name: "vanished under the lock", owner: session, limit: 1, want: policycode.OverlayPromoteNotFound},
		{name: "another session", owner: "sess-other", limit: 3, want: policycode.OverlayPromoteSessionMismatch},
	}
	for opName, op := range operations {
		for _, state := range states {
			queue := &lookupLimitedQueue{limit: state.limit, task: api.WorkerTask{
				ID: "job-1", ParentSessionID: state.owner, WorkspacePath: t.TempDir(),
				MergeStatus: api.WorkerMergeStatusPending,
			}}
			svc := &MergeService{Queue: queue, DataDir: t.TempDir()}
			err := op(t.Context(), svc, "job-1")
			if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != state.want {
				t.Fatalf("%s of a job %s = %v, want %s", opName, state.name, err, state.want)
			}
		}
		if opName == "rebase" {
			continue
		}
		err := op(t.Context(), &MergeService{Queue: &lookupLimitedQueue{}}, " ")
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.OverlayPromoteNotFound {
			t.Fatalf("%s without an overlay id = %v, want %s", opName, err, policycode.OverlayPromoteNotFound)
		}
	}
}

func TestPreviewRefusesAnOverlayThatIsNotPending(t *testing.T) {
	t.Parallel()
	queue := &lookupLimitedQueue{limit: 2, task: api.WorkerTask{
		ID: "job-1", ParentSessionID: "sess", WorkspacePath: t.TempDir(), WorkspaceRoot: t.TempDir(),
		MergeStatus: api.WorkerMergeStatusMerged,
	}}
	_, err := (&MergeService{Queue: queue, DataDir: t.TempDir()}).PreviewForSession(t.Context(), "sess", "job-1", "", nil)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.OverlayPromoteNotPending {
		t.Fatalf("preview of a merged overlay = %v, want %s", err, policycode.OverlayPromoteNotPending)
	}
}
