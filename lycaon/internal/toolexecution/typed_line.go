package toolexecution

import (
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// HeldTypingSource returns the unfinished line of one of the session's terminals.
type HeldTypingSource func(sessionID, terminalID string) hitl.HeldTyping

// SetHeldTyping supplies what earlier calls typed into a terminal.
func (e *Boundary) SetHeldTyping(fn HeldTypingSource) {
	if e != nil {
		e.heldTyping = fn
	}
}

// continueTypedLine joins terminal input to the line it continues, so a command
// typed in parts is judged as the command that runs.
func (e *Boundary) continueTypedLine(args map[string]any, tc *tools.ToolContext) error {
	arg := tc.Invocation.Contract.KeystrokeArg
	if arg == "" || e.heldTyping == nil {
		return nil
	}
	id, _ := args["id"].(string)
	typed := e.heldTyping(tc.Identity.SessionID, strings.TrimSpace(id)).Continue(arg, args)
	if typed.Next.Line.TooLong() {
		return &toolrejection.ToolReject{
			Code: policycode.TerminalCommandTooLong,
			Data: map[string]any{"limit_kb": commandsurface.MaxTypedCommandBytes >> 10},
		}
	}
	tc.Invocation.Typed = &typed
	return nil
}
