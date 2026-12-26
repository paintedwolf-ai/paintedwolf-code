package projectsource

import (
	"context"
	"database/sql"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
)

// heldReads keeps a reclamation pass inside its first read until the pass is cancelled.
type heldReads struct {
	db.Handle
	entered chan struct{}
	ended   int
}

func (h *heldReads) QueryContext(ctx context.Context, _ string, _ ...any) (*sql.Rows, error) {
	h.entered <- struct{}{}
	<-ctx.Done()
	h.ended++
	return nil, ctx.Err()
}

func TestCloseEndsARunningReclamationAndStartsNoOther(t *testing.T) {
	service := NewSourceMutationService(nil, nil)
	held := &heldReads{entered: make(chan struct{}, 1)}
	service.History.db = held
	scheduleReclamation(service)
	testutil.Receive(t, "the pass reads the history", held.entered)

	testutil.FailErr(t, "close", service.Close(t.Context()))
	if held.ended != 1 {
		t.Fatal("the pass was still running after the close")
	}
	scheduleReclamation(service)
	beginForegroundExecution(service)
	endForegroundExecution(service)
	testutil.FailErr(t, "close again", service.Close(t.Context()))
	if len(held.entered) != 0 {
		t.Fatal("a pass started after the close")
	}
}
