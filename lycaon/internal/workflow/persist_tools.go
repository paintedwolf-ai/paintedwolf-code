package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/workflow/toolguard"

	"github.com/lycaon/lycaon/internal/tools"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	workflowdrafts "github.com/lycaon/lycaon/internal/workflow/drafts"
)

// RegisterPersistTool registers workflow_persist for coordinator sessions.
func RegisterPersistTool(reg *tools.DefaultRegistry, persister *workflowcomposition.Persister) error {
	if reg == nil || persister == nil {
		return fmt.Errorf("registry and persister required")
	}
	if err := reg.Register("workflow_persist", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		if !toolguard.IsCoordinatorAgent(tctx.Identity.Agent) {
			return "", fmt.Errorf("workflow_persist requires coordinator role")
		}
		workflowID, _ := args["workflow_id"].(string)
		version, _ := args["version"].(string)
		confirm, _ := args["confirm"].(bool)
		if !confirm {
			return "", &workflowcomposition.PersistNotConfirmedError{}
		}
		trigger, _ := args["trigger"].(string)
		result, err := persister.Persist(ctx, workflowcomposition.PersistRequest{
			SessionID:  tctx.Identity.SessionID,
			ProjectDir: tctx.ActiveRootPath(),
			WorkflowID: workflowID,
			Version:    version,
			Confirm:    true,
			Trigger:    trigger,
			CreatedBy:  workflowdrafts.Coordinator,
			Review: func(ctx context.Context, file workflowcomposition.PersistFile) error {
				target := filepath.Join(tctx.ActiveRootPath(), filepath.FromSlash(file.Rel))
				return tctx.ReviewFileChanges(ctx, tools.ContentChange(tctx, target, tools.FileBeforeBytes(file.Before, file.Exists), file.After))
			},
		})
		if err != nil {
			return "", err
		}
		raw, _ := json.Marshal(result)
		return string(raw), nil
	}); err != nil {
		return err
	}
	return nil
}
