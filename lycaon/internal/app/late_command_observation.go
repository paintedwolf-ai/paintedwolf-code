package app

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourceledger"
)

// observedCommandRunes bounds how much of a command line names it to the agent.
const observedCommandRunes = 200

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
			"subject":                    map[string]any{"kind": "tool_call", "id": late.ToolCallID},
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
