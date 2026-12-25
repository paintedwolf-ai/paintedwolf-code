package configuration

import (
	"context"

	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settings"
)

func HostResourcePolicyBinder(
	store *settings.ApprovalStore,
	source settings.ApprovalRuleCatalogSource,
) hostresources.PolicyBinder {
	return func(ctx context.Context, project hostresources.ProjectContext) (hostresources.PolicyEvaluator, error) {
		scope := llm.SettingsScopeGlobal
		if project.ID != "" || project.Dir != "" {
			scope = llm.SettingsScopeProject
		}
		ref := settings.ProjectRef{ID: project.ID, Dir: project.Dir}
		layers, err := settings.EffectiveApprovalRuleLayers(ctx, store, source, scope, ref)
		if err != nil {
			return nil, err
		}
		rules := append(append([]settings.ApprovalRule(nil), layers.Device...), layers.Project...)
		editable := store.RuleLayers(scope, ref)
		editableRules := append(append([]settings.ApprovalRule(nil), editable.Device...), editable.Project...)
		return func(resourceID, resourceFamily string) hostresources.PolicyDecision {
			effect, _, matched := settings.EvaluateHostResourceSubjects(
				rules,
				[]string{resourceID, resourceFamily},
			)
			if !matched {
				return hostresources.PolicyDecision{
					Access: hostresources.AccessAllow, Setting: hostresources.AccessSettingInherit,
				}
			}
			setting := hostresources.AccessSettingInherit
			if exactEffect, exact := settings.ExactHostResourceRule(editableRules, resourceID); exact {
				setting = hostresources.AccessSetting(exactEffect)
			}
			return hostresources.PolicyDecision{Access: hostresources.Access(effect), Setting: setting}
		}, nil
	}
}
