package projectremoval

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestAcceptDoesNotOverwriteSettledResultWhenRunEndsMidReplay(t *testing.T) {
	owner, reg, projectID := fixture(t)
	ctx := t.Context()
	opID := uuid.NewString()
	req := wire.ProjectRemovalRequest{OperationID: opID, RemoveExtensions: []string{}}
	encoded, err := json.Marshal(req)
	testutil.FailErr(t, "marshal request", err)

	initial := wire.ProjectRemovalResult{
		OperationID:  opID,
		ProjectID:    projectID,
		ProjectState: "unknown",
		CleanupState: "not_requested",
		Extensions:   []string{},
	}
	testutil.FailErr(t, "begin removal", owner.Store.begin(ctx, record{
		ProjectID: projectID,
		Request:   string(encoded),
		Result:    initial,
	}))
	owner.track(initial)

	// Hold activeMu so accept reads the unsettled row under owner.mu, then blocks
	// at owner.live while the run finishes, saves its settled result, and forgets.
	owner.activeMu.Lock()
	type acceptOut struct {
		accepted acceptedRemoval
		err      error
	}
	done := make(chan acceptOut, 1)
	go func() {
		accepted, acceptErr := owner.accept(ctx, projectID, req)
		done <- acceptOut{accepted: accepted, err: acceptErr}
	}()

	testutil.WaitFor(t, "accept acquired owner.mu and reached live check", func() bool {
		if owner.mu.TryLock() {
			owner.mu.Unlock()
			return false
		}
		return true
	})

	delete(reg.rows, projectID)
	final := wire.ProjectRemovalResult{
		OperationID:  opID,
		ProjectID:    projectID,
		ProjectState: "deleted",
		CleanupState: "not_requested",
		Extensions:   []string{},
	}
	testutil.FailErr(t, "save final settled result", owner.Store.save(ctx, record{ProjectID: projectID, Result: final, Settled: true}))
	delete(owner.active, opID)
	owner.activeMu.Unlock()

	got := testutil.Receive(t, "accept completion", done)
	testutil.FailErr(t, "accept replay", got.err)
	if got.accepted.start {
		t.Fatal("replayed operation unexpectedly requested start")
	}
	if got.accepted.result.ProjectState != "deleted" || got.accepted.result.CleanupState != "not_requested" || got.accepted.result.FailureCode != "" {
		t.Fatalf("accept returned %+v, want final settled result %+v", got.accepted.result, final)
	}

	stored, found, err := owner.Store.read(ctx, opID)
	testutil.FailErr(t, "read stored result", err)
	if !found || !stored.Settled || stored.Result.CleanupState != "not_requested" || stored.Result.FailureCode != "" {
		t.Fatalf("stored row overwritten: found=%v settled=%v result=%+v", found, stored.Settled, stored.Result)
	}
}
