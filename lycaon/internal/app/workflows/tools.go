package workflows

import (
	"context"
	"fmt"

	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowstatetools "github.com/lycaon/lycaon/internal/workflow/statetools"
)

// RegisterTools registers the state_start and compose tools.
func (r *Runtime) RegisterTools(reg *tools.DefaultRegistry, sessions sessionstore.SessionRepository, surfaceGate *settings.ProjectSurfaceGate) error {
	if err := workflowstatetools.RegisterStateTools(reg, workflowstatetools.StateToolDeps{
		Resolver: &r.Manager.Resolver,
		Starts:   r.Manager.Starts,
		Scaffold: r.Manager.Blueprints.Scaffold,
		Sessions: sessions,
	}); err != nil {
		return fmt.Errorf("state_start tool: %w", err)
	}

	if err := workflow.RegisterComposeTool(reg, r.Composer); err != nil {
		return fmt.Errorf("workflow_compose tool: %w", err)
	}
	if err := workflow.RegisterComposeFromTemplateTool(reg, r.Composer); err != nil {
		return fmt.Errorf("workflow_compose_from_template tool: %w", err)
	}

	var appliesPath func(context.Context, string) bool
	if surfaceGate != nil {
		appliesPath = surfaceGate.AppliesPath
	}
	catalogResolver := workflowcatalog.Resolver{
		SessionStore:       r.Drafts,
		ProjectTierApplies: appliesPath,
	}
	if err := workflow.RegisterCatalogSummariesTool(reg, catalogResolver, r.Drafts, r.Composer.Templates); err != nil {
		return fmt.Errorf("workflow_catalog_summaries tool: %w", err)
	}
	if err := workflow.RegisterPersistTool(reg, r.Persister); err != nil {
		return fmt.Errorf("workflow_persist tool: %w", err)
	}
	return nil
}
