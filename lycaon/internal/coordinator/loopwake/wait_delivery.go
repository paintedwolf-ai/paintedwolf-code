package loopwake

import (
	"context"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/watch"
)

const (
	waitResumeRetryInitial = time.Second
	waitResumeRetryMaximum = 30 * time.Second
)

// WaitDelivery binds one settled lease to its admission acknowledgement.
type WaitDelivery struct {
	LeaseID   string
	Condition awaitstore.Condition
	Pending   func() bool
	Admitted  func() error
}

type waitWinner struct {
	handoff        actionoutcome.Handoff
	LeaseID        string
	ProjectID      string
	Condition      awaitstore.Condition
	activity       WaitLease
	deliveryActive atomic.Bool
	retryScheduled atomic.Bool
	retryAttempt   atomic.Uint32
}

func waitResumeRetryDelay(attempt uint32) time.Duration {
	delay := waitResumeRetryInitial
	for step := uint32(1); step < attempt && delay < waitResumeRetryMaximum; step++ {
		delay *= 2
		if delay >= waitResumeRetryMaximum {
			return waitResumeRetryMaximum
		}
	}
	return delay
}

func processWakeReport(ctx context.Context, wake anchor.ID, env anchor.Envelope) string {
	switch wake {
	case anchor.ProcessFinished:
		return strings.TrimSpace(env.CommandCompletionDigest)
	case anchor.ProcessRefused:
		if env.CommandRefusal != nil {
			return strings.TrimSpace(env.CommandRefusal(ctx))
		}
		return ""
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

// WaitShows names the finished sources whose report the wait's end carries. An
// end that names only its condition shows nothing: the opening does.
func WaitShows(winner awaitstore.Condition) map[owedresults.Kind][]string {
	if winner.Kind != string(WaitTriggerProcessDone) || winner.Outcome != "satisfied" || winner.Report == "" {
		return nil
	}
	return map[owedresults.Kind][]string{owedresults.KindProcess: winner.Handles}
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
	if code := strings.TrimSpace(winner.Code); code != "" {
		text += ". Code: " + code
	}
	if report := strings.TrimSpace(winner.Report); report != "" {
		text += "\n\n" + report
	}
	return text
}
