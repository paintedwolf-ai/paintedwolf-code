package orchestration

import "fmt"

// WorkspaceMode controls whether topology legs share a tree.
type WorkspaceMode string

const (
	WorkspaceShared   WorkspaceMode = "shared"
	WorkspaceIsolated WorkspaceMode = "isolated"
)

// DefaultWorkspaceMode is the topology grammar's value for an omitted
// workspace_mode. ParseTopology applies it, so a parsed spec always names a
// declared mode and nothing after parsing defaults.
const DefaultWorkspaceMode = WorkspaceShared

func validateWorkspaceMode(mode WorkspaceMode) error {
	switch mode {
	case WorkspaceShared, WorkspaceIsolated:
		return nil
	}
	return fmt.Errorf("unknown workspace_mode %q", mode)
}

// TopologyRequiresIsolation reports whether a topology binds separate worker
// workspaces. A pack or fan-out spec shares a tree only when it declares
// shared; any other value isolates.
func TopologyRequiresIsolation(spec TopologySpec) bool {
	switch spec.Pattern {
	case TopologyPack, TopologyFanOut:
		switch spec.WorkspaceMode {
		case WorkspaceShared:
			return false
		case WorkspaceIsolated:
		}
		return true
	default:
		return false
	}
}
