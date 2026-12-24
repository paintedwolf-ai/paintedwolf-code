package toolexecution

import (
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// TypingTerminals answers what the host knows of a session's terminals.
type TypingTerminals interface {
	// Typing returns the unfinished line.
	Typing(sessionID, terminalID string) hitl.HeldTyping
	// MayReachShell reports whether a shell may read what is typed now.
	MayReachShell(sessionID, terminalID string) bool
}

// SetTypingTerminals supplies the terminals that earlier calls typed into.
func (e *Boundary) SetTypingTerminals(terminals TypingTerminals) {
	if e != nil {
		e.typingTerminals = terminals
	}
}

// continueTypedLine joins terminal input to the line it continues, so a command
// typed in parts is judged as the command that runs.
func (e *Boundary) continueTypedLine(args map[string]any, tc *tools.ToolContext) *toolrejection.ToolReject {
	arg := tc.Invocation.Contract.KeystrokeArg
	if arg == "" || e.typingTerminals == nil {
		return nil
	}
	id, _ := args["id"].(string)
	id = strings.TrimSpace(id)
	typed := e.typingTerminals.Typing(tc.Identity.SessionID, id).Continue(arg, args)
	if typed.RunsChanged && e.typingTerminals.MayReachShell(tc.Identity.SessionID, id) {
		return &toolrejection.ToolReject{Code: policycode.TerminalLineUnknown}
	}
	if typed.Next.Line.TooLong() {
		return &toolrejection.ToolReject{
			Code: policycode.TerminalCommandTooLong,
			Data: map[string]any{"max_bytes": commandsurface.MaxTypedCommandBytes},
		}
	}
	tc.Invocation.Typed = &typed
	return nil
}
