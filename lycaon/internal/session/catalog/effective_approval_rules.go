package catalog

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/settings"
)

// RuleLayers returns trusted device and project approval rules. A catalog that
// cannot be read or compiled is an error; a project that no longer exists has
// no rules of its own.
func (m *Service) RuleLayers(ctx context.Context, projectID string) (settings.ApprovalRuleLayers, error) {
	// Settings reads use the catalog published to this process.
	deviceView := m.PublishedDeviceView(ctx)
	if deviceView == nil {
		return settings.ApprovalRuleLayers{}, nil
	}
	if deviceView.Unavailable != nil {
		return settings.ApprovalRuleLayers{}, deviceView.Unavailable
	}
	if projectID == "" {
		return ruleLayersFromViews(deviceView, nil), nil
	}
	projectView := m.projectCatalogView(ctx, projectID)
	if errors.Is(projectView.Unavailable, project.ErrNotFound) {
		projectView = nil
	} else if projectView.Unavailable != nil {
		return settings.ApprovalRuleLayers{}, projectView.Unavailable
	}
	return ruleLayersFromViews(deviceView, projectView), nil
}

func ruleLayersFromViews(deviceView, projectView *catalogview.View) settings.ApprovalRuleLayers {
	device := approvalRulesFromUnits(deviceView.ApprovalRules, settings.ApprovalRuleScopeDevice)
	if projectView == nil || projectView.Catalog == deviceView.Catalog {
		return settings.ApprovalRuleLayers{Device: device}
	}
	deviceIDs := make(map[string]struct{}, len(deviceView.ApprovalRules))
	for _, rule := range deviceView.ApprovalRules {
		deviceIDs[rule.UnitID] = struct{}{}
	}
	projectOnly := make([]extpacks.ApprovalRuleUnit, 0, len(projectView.ApprovalRules))
	for _, rule := range projectView.ApprovalRules {
		if _, exists := deviceIDs[rule.UnitID]; !exists {
			projectOnly = append(projectOnly, rule)
		}
	}
	return settings.ApprovalRuleLayers{
		Device:  device,
		Project: approvalRulesFromUnits(projectOnly, settings.ApprovalRuleScopeProject),
	}
}

func approvalRulesFromUnits(units []extpacks.ApprovalRuleUnit, scope settings.ApprovalRuleScope) []settings.ApprovalRule {
	out := make([]settings.ApprovalRule, 0, len(units))
	for _, unit := range units {
		out = append(out, settings.ApprovalRule{
			Category: settings.ApprovalCategory(unit.Category),
			Pattern:  unit.Pattern,
			Effect:   settings.ApprovalEffect(unit.Effect),
			Source:   settings.ApprovalRuleSource{UnitID: unit.UnitID, PackID: unit.PackID, Scope: scope},
		})
	}
	return out
}
