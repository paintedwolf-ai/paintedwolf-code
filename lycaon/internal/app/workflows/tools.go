package workflows

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
	workflowinputs "github.com/lycaon/lycaon/internal/workflow/inputs"
)

// RegisterTools registers the ask_user tool.
func (r *Runtime) RegisterTools(reg *tools.DefaultRegistry, boundary *sandbox.Boundary) error {
	if err := workflowinputs.RegisterAskUserTool(reg, r.Manager.Asks, boundary); err != nil {
		return fmt.Errorf("ask_user tool: %w", err)
	}
	return nil
}
