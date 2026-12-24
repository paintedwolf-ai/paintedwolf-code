package app

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/pkg/api"
)

// observedCommandRunes bounds how much of a command line names it to the agent.
const observedCommandRunes = 200

// observedCallKind makes the command's tool call the subject of its late report.
const observedCallKind = "tool_call"

// lateObservationSignal is the host signal of the message that told the agent.
func lateObservationSignal(toolCallID string) string {
	return api.RepairSignal(api.ToolFeedback{
		Code:    policycode.CommandObservationIncomplete.String(),
		Subject: &api.FeedbackSubject{Kind: observedCallKind, ID: toolCallID},
	})
}

// registerLateObservationRecovery queues again what the stop of an earlier
// process kept from the agent. The queue lives in memory; the finding and its
// delivery are stored.
func (b *serveBuilder) registerLateObservationRecovery() error {
	return b.registerRecovery(bootrecovery.Entry{
		Name: "late-command-observations", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
		Run: func(ctx context.Context) error {
			return b.storage.SourceLedger.Commands.ReportUnheard(ctx, lateObservationSignal, b.sessionRoots)
		},
	})
}

func (b *serveBuilder) sessionRoots(ctx context.Context, sessionID string) ([]projectroot.RootRef, error) {
	sess, err := b.storage.Sessions.Sessions.Get(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return b.sessions.Manager.Workspace.Roots(ctx, sess)
}

type lateObservationNudger interface {
	QueueNudge(ctx context.Context, sessionID, code string, data map[string]any)
}

// tellLateObservation queues what a command's result could not say yet for the
// agent's next round.
func tellLateObservation(guidance lateObservationNudger) func(context.Context, sourceledger.LateObservation) {
	return func(ctx context.Context, late sourceledger.LateObservation) {
		guidance.QueueNudge(ctx, late.SessionID, policycode.CommandObservationIncomplete.String(), map[string]any{
			"command":                    observedCommand(late.CommandLine),
			"unrestorable_files":         late.Unkept.Paths,
			"unrestorable_files_omitted": late.Unkept.Omitted,
			"uncompared_folders":         late.Uncompared,
			"earlier_content_unread":     late.UnkeptUnread,
			"subject":                    map[string]any{"kind": observedCallKind, "id": late.ToolCallID},
		})
	}
}

func observedCommand(line string) string {
	first, _, more := strings.Cut(strings.TrimSpace(line), "\n")
	if runes := []rune(first); len(runes) > observedCommandRunes {
		first, more = string(runes[:observedCommandRunes]), true
	}
	if more {
		return first + " …"
	}
	return first
}
