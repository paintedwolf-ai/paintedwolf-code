package submissions

import (
	"context"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/queue"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/submissionstate"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromptWorkerContinuationUsesHostSignal(t *testing.T) {
	st := openCompletionStore(t)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	var seen []promptinput.Input
	svc := New(st.Sessions, st.Submissions, st.People, queue.New(), lifecycle.New(st.Sessions),
		nil, nil, nil, &submissionstate.Service{}, &promptstate.MutexRegistry{},
		func(_ context.Context, _ lifecycle.Turn, _ string, in promptinput.Input, lock *promptstate.Lock) (*promptresult.Result, error) {
			defer lock.Unlock()
			seen = append(seen, in)
			return &promptresult.Result{MessageID: "m1"}, nil
		}, nil, func(context.Context, string) bool { return true },
		func(context.Context, string) (bool, error) { return false, nil })

	_, err = svc.PromptWorkerContinuation(t.Context(), sess.ID, "job-2", "continuation opening")
	testutil.FailErr(t, "prompt continuation with text", err)
	_, err = svc.PromptWorkerContinuation(t.Context(), sess.ID, "job-2", "")
	testutil.FailErr(t, "prompt continuation retry empty text", err)

	if len(seen) != 2 {
		t.Fatalf("captured %d inputs, want 2", len(seen))
	}
	for i, in := range seen {
		testutil.FailErr(t, fmt.Sprintf("input %d opens a turn", i), in.Validate())
	}
	first := seen[0]
	if first.WorkerAssignment || first.WorkerJobID != "job-2" || first.HostSignal == nil ||
		first.HostSignal.Kind != api.MessageKindWorkerContinuation || first.HostSignal.ID != "worker_continuation:job-2" {
		t.Fatalf("first input = %+v", first)
	}
	second := seen[1]
	if second.WorkerAssignment || second.WorkerJobID != "job-2" || second.HostSignal != nil {
		t.Fatalf("second input = %+v", second)
	}
}
