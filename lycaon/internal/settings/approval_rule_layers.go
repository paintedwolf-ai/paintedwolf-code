package settings

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// ApprovalRuleCatalogSource supplies trust-gated extension rules. An error says
// that they are unknown, never that there are none.
type ApprovalRuleCatalogSource interface {
	RuleLayers(ctx context.Context, projectID string) (ApprovalRuleLayers, error)
}

// EffectiveApprovalRuleLayers composes editable and extension policy by layer.
// Rules that cannot be read refuse what they would decide.
func EffectiveApprovalRuleLayers(
	ctx context.Context,
	store *ApprovalStore,
	source ApprovalRuleCatalogSource,
	scope llm.SettingsScope,
	ref ProjectRef,
) (ApprovalRuleLayers, error) {
	var layers ApprovalRuleLayers
	if store != nil {
		layers = store.RuleLayers(scope, ref)
	}
	if source == nil {
		return layers, nil
	}
	catalog, err := source.RuleLayers(ctx, ref.ID)
	if err != nil {
		slog.WarnContext(ctx, "approval rules of extensions could not be read", "project_id", ref.ID, "error", err)
		return ApprovalRuleLayers{}, &toolrejection.ToolReject{Code: policycode.PolicyRulesUnreadable}
	}
	layers.Device = append(layers.Device, catalog.Device...)
	layers.Project = append(layers.Project, catalog.Project...)
	return layers, nil
}

type inertApprovalRules struct{}

func (inertApprovalRules) RuleLayers(context.Context, string) (ApprovalRuleLayers, error) {
	return ApprovalRuleLayers{}, nil
}
