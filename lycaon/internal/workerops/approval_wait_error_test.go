package workerops

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

type failingApprovals struct {
	err error
}

func (f failingApprovals) ListPending(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, f.err
}

func TestNewReaderApprovalWaitPropagatesLookupError(t *testing.T) {
	boom := errors.New("approval store unavailable")
	reader := NewReader(nil, nil, nil, nil, failingApprovals{err: boom})

	waiting, err := reader.ApprovalWait(t.Context(), "child-1")
	if !errors.Is(err, boom) || waiting {
		t.Fatalf("ApprovalWait = (%v, %v), want (false, %v)", waiting, err, boom)
	}
}
