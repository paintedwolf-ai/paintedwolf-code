package call

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// HandoffToolDeps wires handoff_* tool executors.
type HandoffToolDeps struct {
	Calls CallManager
}

// RegisterHandoffTools registers handoff_* sibling coordination tools.
func RegisterHandoffTools(reg *tools.DefaultRegistry, deps HandoffToolDeps) error {
	if reg == nil || deps.Calls == nil {
		return fmt.Errorf("registry and call manager required")
	}
	return registerHandoffReservationTools(reg, deps)
}

func handoffSessionID(args map[string]any, tctx tools.ToolContext) string {
	if s, _ := args["session_id"].(string); strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	if s := strings.TrimSpace(tctx.Identity.HandoffSessionID); s != "" {
		return s
	}
	if s := strings.TrimSpace(tctx.Identity.ParentSessionID); s != "" {
		return s
	}
	return strings.TrimSpace(tctx.Identity.SessionID)
}

func handoffAgentID(args map[string]any, tctx tools.ToolContext) string {
	if s, _ := args["agent"].(string); strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	if s := strings.TrimSpace(tctx.Identity.HandoffAgentID); s != "" {
		return s
	}
	return strings.TrimSpace(tctx.Identity.Agent)
}

func parsePathList(raw any) ([]string, error) {
	var paths []string
	switch items := raw.(type) {
	case []string:
		paths = items
	case []any:
		for _, item := range items {
			path, _ := item.(string)
			paths = append(paths, path)
		}
	}
	if len(paths) == 0 || slices.Contains(paths, "") {
		return nil, toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"field": "paths"})
	}
	return paths, nil
}
