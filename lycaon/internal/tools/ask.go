package tools

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/hostctx"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

// SessionModeReader reads a session record when the current round mode is not
// bound on ctx.
type SessionModeReader interface {
	Get(context.Context, string) (*api.Session, error)
}

// AllowedInAsk checks the compiled native contract or the connected tool's declaration.
func AllowedInAsk(meta ToolMeta) bool {
	if meta.IsMCP() {
		return meta.ReadOnlyHint
	}
	contract, ok := toolcontract.Lookup(meta.Name)
	return ok && contract.AskAllowed
}

func AskModeReject(tool string) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{
		Code: policycode.SessionAskModeActive,
		Data: map[string]any{
			"tool":                            tool,
			commandsurface.RejectRefusalCause: string(toolrejection.RefusalCauseAskMode),
		},
	}
}

// AskModeRefusalCause reports whether an invocation that started in Ask mode is
// still in Ask mode or has since been upgraded to Agent mode.
func AskModeRefusalCause(ctx context.Context, tc ToolContext, sessions SessionModeReader) (toolrejection.RefusalCause, error) {
	if mode, ok := hostctx.RoundMode(ctx, tc.ChatSessionID()); ok {
		return askCauseForMode(mode)
	}
	if sessID := tc.Identity.SessionID; sessID != "" && sessID != tc.ChatSessionID() {
		if mode, ok := hostctx.RoundMode(ctx, sessID); ok {
			return askCauseForMode(mode)
		}
	}
	if sessions != nil {
		sessionID := tc.ChatSessionID()
		if sessionID == "" {
			sessionID = tc.Identity.SessionID
		}
		if sessionID != "" {
			sess, err := sessions.Get(ctx, sessionID)
			if err != nil {
				return "", fmt.Errorf("read session mode for %s: %w", sessionID, err)
			}
			if sess != nil && sess.Mode != "" {
				return askCauseForMode(sess.Mode)
			}
		}
	}
	return toolrejection.RefusalCauseAskMode, nil
}

func askCauseForMode(mode api.SessionMode) (toolrejection.RefusalCause, error) {
	switch mode {
	case api.SessionModeAgent:
		return toolrejection.RefusalCauseStartedInAskMode, nil
	case api.SessionModeAsk:
		return toolrejection.RefusalCauseAskMode, nil
	default:
		return "", fmt.Errorf("unknown session mode %q", mode)
	}
}

// AskModeCommandFieldReject refuses command envelope parameters that are pruned
// from the read-only Ask schema. It checks key presence only and omits caller
// values from the rejection payload.
func AskModeCommandFieldReject(tool string, args map[string]any) *toolrejection.ToolReject {
	if !toolcontract.IsClass(tool, toolcontract.ClassAskReadOnlySurface) || len(args) == 0 {
		return nil
	}
	for _, field := range toolschema.CommandReadOnlyPrunedFields() {
		if _, present := args[field]; present {
			return &toolrejection.ToolReject{
				Code: policycode.SessionAskModeActive,
				Data: map[string]any{
					"tool":                            tool,
					"field":                           field,
					commandsurface.RejectRefusalCause: string(toolrejection.RefusalCauseAskMode),
				},
			}
		}
	}
	return nil
}
