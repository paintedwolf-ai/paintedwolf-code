package loopwake

import (
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/watch"
)

// WaitDelivery binds one settled lease to its admission acknowledgement.
type WaitDelivery struct {
	LeaseID   string
	Condition awaitstore.Condition
	Pending   func() bool
	Admitted  func() error
}

type waitWinner struct {
	claims         awaitstore.BatchClaims
	handoff        actionoutcome.Handoff
	LeaseID        string
	ProjectID      string
	Condition      awaitstore.Condition
	activity       WaitLease
	deliveryActive atomic.Bool
	// waiting holds from a failed delivery until the queue's next pass.
	waiting atomic.Bool
	// surfaced holds once the person was told of an unknown end.
	surfaced atomic.Bool
}

func processWakeReport(wake anchor.ID, env anchor.Envelope) string {
	switch wake {
	case anchor.ProcessFinished:
		return strings.TrimSpace(env.CommandCompletionDigest)
	case anchor.ProcessRefused:
		return strings.TrimSpace(env.CommandRefusalDigest)
	default:
		return ""
	}
}

// ObserveProcessWait records exits delivered by a satisfied process wait.
func ObserveProcessWait(sessionID string, winner awaitstore.Condition, observe func(string, string)) {
	if observe == nil || winner.Kind != string(WaitTriggerProcessDone) || winner.Outcome != awaitstore.OutcomeSatisfied || winner.Report == "" {
		return
	}
	for _, handle := range winner.Handles {
		observe(sessionID, handle)
	}
}

// WaitEndedText is how a wait's end reaches the turn that follows it: the
// winning condition, its outcome and code, and the report it carries.
func WaitEndedText(winner awaitstore.Condition) string {
	var prefix strings.Builder
	if strings.TrimSpace(winner.Kind) == watch.ConditionWatchMatch {
		for _, h := range watch.WinnerMatchReceiptHandles(winner.Report) {
			prefix.WriteString("[")
			prefix.WriteString(h)
			prefix.WriteString("]\n")
		}
	}
	text := prefix.String() + "Wait ended: " + strings.TrimSpace(winner.Kind)
	if outcome := strings.TrimSpace(string(winner.Outcome)); outcome != "" {
		text += " (" + outcome + ")"
	}
	if winner.Outcome == awaitstore.Outcome(workeroutcomes.WaitInterruptInstructions) && len(winner.Handles) > 0 {
		text += " · " + strings.Join(winner.Handles, ", ")
	}
	if code := strings.TrimSpace(winner.Code); code != "" {
		text += ". Code: " + code
	}
	if report := strings.TrimSpace(winner.Report); report != "" {
		text += "\n\n" + report
	}
	return text
}
