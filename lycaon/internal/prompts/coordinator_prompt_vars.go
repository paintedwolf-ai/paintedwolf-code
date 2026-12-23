package prompts

import (
	"strings"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// MergeCoordinatorPromptVars adds turn-occurrence transition and verification variables.
func MergeCoordinatorPromptVars(
	surfaceID string,
	transition ExecutionModePromptTransition,
	verifyCommand string,
	into map[string]any,
) error {
	if into == nil {
		return nil
	}
	if _, err := loadCoordinatorSurfaceRow(surfaceID); err != nil {
		return err
	}
	into["execution_mode_previous"] = strings.TrimSpace(transition.ExecutionModePrevious)
	into["execution_mode_entered"] = strings.TrimSpace(transition.ExecutionModeEntered)
	into["execution_mode_left"] = strings.TrimSpace(transition.ExecutionModeLeft)
	into["product_writes_allowed"] = strings.TrimSpace(surfaceID) == toolcontract.SurfaceImplementInvestigate
	into["direct_work_returns"] = transition.DirectWorkReturns
	into["siblings_in_flight"] = transition.SiblingsInFlight
	into["verify_command"] = strings.TrimSpace(verifyCommand)
	if cmd := strings.TrimSpace(verifyCommand); cmd != "" {
		into["verify_command_call"] = VerifyCommandCall(cmd)
	}
	return nil
}

// ExecutionModePromptTransition carries execution-mode template data.
type ExecutionModePromptTransition struct {
	ExecutionModePrevious string
	ExecutionModeEntered  string
	ExecutionModeLeft     string
	DirectWorkReturns     bool
	SiblingsInFlight      int
}

// VerifyCommandCall is the command call that runs the selected project check
// as verification.
func VerifyCommandCall(cmd string) hostsyntax.ToolCall {
	return hostsyntax.NewToolCall("command", map[string]any{"command": cmd, "verification": true}, false)
}
