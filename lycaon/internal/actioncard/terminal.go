package actioncard

import (
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

func init() {
	register(terminalResult, toolcontract.ToolsByOwner(toolcontract.OwnerTerminals)...)
}

// terminalResult describes one call of a terminal session. Calls on one
// terminal share a fold key, and Den shows the session as one card.
func terminalResult(in ResultInput) Parts {
	result := in.Result
	parts := Parts{Noun: "command", FoldKey: terminalFoldKey(result)}
	if command, ok := result.ToolArgs["command"].(string); ok && strings.TrimSpace(command) != "" {
		parts.Ran = command
	}
	step := toolpresentation.SessionStep(result.Tool)
	parts.Facts = append(parts.Facts, api.ActionFact{Kind: api.ActionFactSteps, Count: 1, Unit: "actions", Sequence: []string{step}})
	switch {
	case resultStatus(result) == statusError:
		parts.Row = []api.ActionFactKind{api.ActionFactResult}
	case step == "close":
		parts.Facts = append(parts.Facts, resultFact(api.ActionResultOutcomeCompleted))
		parts.Row = []api.ActionFactKind{api.ActionFactResult, api.ActionFactSteps}
	default:
		parts.Facts = append(parts.Facts, processFact("running"))
		parts.Row = []api.ActionFactKind{api.ActionFactSteps}
	}
	if handle := terminalHandle(result); handle != "" {
		parts.Opener = &api.ActionOpener{Kind: "terminal", ProcessHandle: handle}
	}
	return parts
}

// terminalHandle is the session: the handle terminal_open returned, or the
// id a later call names.
func terminalHandle(result api.ToolResult) string {
	if result.Process != nil && result.Process.Handle != "" {
		return result.Process.Handle
	}
	id, _ := result.ToolArgs["id"].(string)
	return strings.TrimSpace(id)
}

func terminalFoldKey(result api.ToolResult) string {
	if handle := terminalHandle(result); handle != "" {
		return "terminal:" + handle
	}
	return ""
}
