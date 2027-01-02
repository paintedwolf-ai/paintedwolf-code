// Package toolkit provides shared argument parsing, survey envelopes, and path guards.
package toolkit

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// MissingArg is the fail-closed last line when a catalog schema should have
// rejected the call before the subsystem owner ran.
func MissingArg(key string) error {
	return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
		"reason": fmt.Sprintf("missing %q argument", key),
		"field":  key,
	})
}

// PathEscapeReject is the shared rejection for a tool argument that resolves
// outside every attached root.
func PathEscapeReject(path string) error {
	return &toolrejection.ToolReject{
		Code: policycode.SurveyPathEscape,
		Data: map[string]any{"path": strings.TrimSpace(path)},
	}
}
