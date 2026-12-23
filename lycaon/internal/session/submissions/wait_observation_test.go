package submissions

import (
	"errors"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/await/awaittest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAWaitResultIsAdmittedOnceItsDeliveryIsAcknowledged(t *testing.T) {
	winner := awaitstore.Condition{Kind: "process_done", Outcome: "satisfied", Handles: []string{"command-1"}, Report: "exit_code=0"}
	var admitted int
	phaseCtx := awaittest.CapturePhases(t, func(rec awaitstore.PhaseRecord) {
		if rec.Phase == "transcript_result_admitted" && rec.LeaseID == "lease-1" && rec.Handle == "command-1" {
			admitted++
		}
	})
	svc := &Service{}
	errAck := errors.New("failed acknowledgement")
	if err := svc.waitObservation(phaseCtx, "session", "lease-1", winner, func() error { return errAck }).AfterCommit(); !errors.Is(err, errAck) || admitted != 0 {
		t.Fatalf("delivery error = %v with %d admitted, want %v and none", err, admitted, errAck)
	}
	testutil.FailErr(t, "admit completion", svc.waitObservation(phaseCtx, "session", "lease-1", winner, nil).AfterCommit())
	if admitted != 1 {
		t.Fatalf("admitted phase events = %d, want 1", admitted)
	}
}
