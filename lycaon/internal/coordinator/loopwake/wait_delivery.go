package loopwake

import (
	"context"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/tools"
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

// WaitShows names the finished sources whose report the wait's end carries. An
// end that names only its condition shows nothing: the opening does.
func WaitShows(winner awaitstore.Condition) map[owedresults.Kind][]string {
	if winner.Kind == watch.ConditionWatchMatch {
		if commands := watch.WinnerCommands(winner.Report); len(commands) > 0 {
			return map[owedresults.Kind][]string{owedresults.KindProcess: commands}
		}
		return nil
	}
	if winner.Kind == string(WaitTriggerProgramDone) {
		return owedresults.Sources(winner.Shown)
	}
	if winner.Kind != string(WaitTriggerProcessDone) || winner.Outcome != awaitstore.OutcomeSatisfied || winner.Report == "" {
		return nil
	}
	return map[owedresults.Kind][]string{owedresults.KindProcess: winner.Handles}
}

// showCommandEnds records the ended commands whose report the wait's result
// carries.
func showCommandEnds(tctx tools.ToolContext, winner awaitstore.Condition) {
	for _, handle := range WaitShows(winner)[owedresults.KindProcess] {
		tctx.Effects.Out.AddShownEnd(owedresults.KindProcess.End(handle))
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
	if winner.Outcome == awaitstore.OutcomeRunning {
		// What was awaited has not happened.
		text = prefix.String() + "Wait ended before " + strings.TrimSpace(winner.Kind)
	}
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
