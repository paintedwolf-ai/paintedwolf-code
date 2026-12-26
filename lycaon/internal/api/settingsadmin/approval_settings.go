package settingsadmin

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/projectview"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settings"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Handler) HandleGetApprovals(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	cfg := s.Service.Approvals.Get(scope, ref)
	httpio.WriteJSON(w, http.StatusOK, s.approvalConfigResponse(r.Context(), scope, ref, cfg))
}

func (s *Handler) approvalConfigResponse(ctx context.Context, scope llm.SettingsScope, ref settings.ProjectRef, cfg settings.ApprovalConfig) wire.ApprovalConfigResponse {
	projectDir := ref.Dir
	resp := settings.ApprovalConfigToDTO(
		wire.SettingsScope(string(scope)),
		cfg,
		s.Service.Approvals.MergedFrom(scope, projectDir),
	)
	catalog := s.Sessions.Catalog.RuleLayers(ctx, ref.ID)
	managed := append([]settings.ApprovalRule(nil), catalog.Device...)
	if scope == llm.SettingsScopeProject {
		managed = append(managed, catalog.Project...)
	}
	for _, rule := range managed {
		resp.ManagedRules = append(resp.ManagedRules, wire.ManagedApprovalRule{
			Category: wire.ApprovalCategory(rule.Category), Pattern: rule.Pattern,
			Effect: wire.ApprovalEffect(rule.Effect), UnitID: rule.Source.UnitID,
			PackID: rule.Source.PackID, Scope: wire.ApprovalRuleScope(rule.Source.Scope),
		})
	}
	if scope == llm.SettingsScopeProject && projectDir != "" {
		overlay := s.Service.Approvals.ProjectOverlay(projectDir)
		global := s.Service.Approvals.Get(llm.SettingsScopeGlobal, settings.ProjectRef{})
		resp.FieldSources = &wire.ApprovalFieldSources{
			ApprovalPosture:    fieldSource(overlay.Config.Posture != ""),
			AIRationaleEnabled: fieldSource(overlay.Config.AIRationale != nil),
			NeverAsk:           fieldSource(overlay.Config.NeverAsk != nil),
		}
		for _, refused := range overlay.Rejected {
			resp.Rejected = append(resp.Rejected, wire.ApprovalOverlayRejectedRow{
				Entry: refused.Entry, Code: refused.Code, Detail: refused.Detail,
			})
		}
		ai := true
		if global.AIRationale != nil {
			ai = *global.AIRationale
		}
		resp.Defaults = &wire.ApprovalDefaults{
			ApprovalPosture:    string(global.Posture),
			AIRationaleEnabled: ai,
			NeverAsk:           global.NeverAsk != nil && *global.NeverAsk,
		}
	}
	return resp
}

func fieldSource(overridden bool) string {
	if overridden {
		return "override"
	}
	return "default"
}

// ProjectApprovalsWriteError answers a refused write over a project
// approvals.yaml the host could not fully apply. Reports whether it handled err.
func ProjectApprovalsWriteError(responses *httpio.Responder, w http.ResponseWriter, err error) bool {
	if !errors.Is(err, settings.ErrProjectApprovalsNeedRepair) {
		return false
	}
	responses.Fail(w, wire.ApiErrorCodeProjectApprovalsNeedRepair,
		"this project's approvals.yaml has parts that were not applied; fix the file before saving")
	return true
}

// ProjectSettingsWriteError answers a refused write over project limits,
// verify, or review content the host did not apply. Reports whether it handled err.
func ProjectSettingsWriteError(responses *httpio.Responder, w http.ResponseWriter, err error) bool {
	if !errors.Is(err, settings.ErrProjectSettingsNeedRepair) {
		return false
	}
	responses.Fail(w, wire.ApiErrorCodeProjectSettingsNeedRepair,
		"this project's settings file has content that was not applied; fix the file before saving")
	return true
}

// retiredRuleError answers a new rule that names a retired tool. field is the
// request list the rule came from. Reports whether it handled err.
func retiredRuleError(responses *httpio.Responder, w http.ResponseWriter, field string, err error) bool {
	var retired *settings.RetiredRuleError
	if !errors.As(err, &retired) {
		return false
	}
	responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest,
		map[string]any{"field": fmt.Sprintf("%s[%d]", field, retired.Index), "retired_tool": retired.Tool, "successor": retired.Use},
		retired.Error())
	return true
}

// requestedPosture parses a present, non-null approval_posture.
func requestedPosture(token *string) (gate.Posture, bool) {
	if token == nil {
		return "", false
	}
	posture, err := gate.ParsePosture(*token)
	return posture, err == nil
}

func (s *Handler) HandleUpdateApprovals(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	projectDir := ref.Dir
	var raw map[string]any
	var req wire.UpdateApprovalsSettingsRequest
	if err := httpio.DecodeJSONWithRaw(w, r, &req, &raw); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}

	var rules []settings.ApprovalRule
	rulesPresent := false
	if _, ok := raw["rules"]; ok {
		rulesPresent = true
		if raw["rules"] != nil {
			rules = settings.ApprovalRulesFromDTO(req.Rules)
			for i, rule := range rules {
				if err := settings.ValidatePolicyRules([]settings.ApprovalRule{rule}); err != nil {
					s.responses.Logger.DebugContext(r.Context(), "approval rule rejected", "index", i, "err", err)
					s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": fmt.Sprintf("rules[%d]", i)},
						"the approval rule has an unknown category or effect, or an invalid pattern")
					return
				}
			}
		}
	}

	switch scope {
	case llm.SettingsScopeProject:
		existing := s.Service.Approvals.ProjectOverlay(projectDir).Config
		if !rulesPresent {
			rules = existing.Rules
		}

		posture := existing.Posture
		if _, ok := raw["approval_posture"]; ok {
			if raw["approval_posture"] == nil {
				posture = ""
			} else {
				parsed, ok := requestedPosture(req.ApprovalPosture)
				if !ok {
					s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": "approval_posture"}, "unknown approval_posture (light|balanced|strict)")
					return
				}
				posture = parsed
			}
		}
		if global := s.Service.Approvals.Posture(); gate.Stricter(global, posture) != posture && posture != "" {
			s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": "approval_posture"},
				"project approval_posture may only be stricter than the global posture ("+string(global)+")")
			return
		}

		aiRationale := existing.AIRationale
		if _, ok := raw["ai_rationale_enabled"]; ok {
			if raw["ai_rationale_enabled"] == nil {
				aiRationale = nil
			} else if req.AIRationaleEnabled != nil {
				v := *req.AIRationaleEnabled
				aiRationale = &v
			}
		}

		neverAsk := existing.NeverAsk
		if _, ok := raw["never_ask"]; ok {
			if raw["never_ask"] == nil {
				neverAsk = nil
			} else if req.NeverAsk != nil && *req.NeverAsk {
				s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": "never_ask"},
					"project never_ask may only be false to restore approvals")
				return
			} else if req.NeverAsk != nil {
				v := false
				neverAsk = &v
			}
		}

		beforePosture := s.Service.Approvals.Get(scope, ref).Posture
		cfg := settings.ApprovalConfig{
			Rules:       rules,
			Posture:     posture,
			AIRationale: aiRationale,
			NeverAsk:    neverAsk,
		}
		if err := s.Service.Approvals.PutProject(projectDir, cfg); err != nil {
			if !retiredRuleError(s.responses, w, "rules", err) && !ProjectApprovalsWriteError(s.responses, w, err) {
				s.responses.InternalError(w, r, err)
			}
			return
		}
		afterPosture := s.Service.Approvals.Get(scope, ref).Posture
		if s.Sessions != nil && s.Sessions.ProjectControl != nil {
			s.Sessions.ProjectControl.EnqueuePostureChangedKick(r.Context(), ref.ID, beforePosture, afterPosture)
		}
	default:
		beforePosture := s.Service.Approvals.Posture()
		existingRules := s.Service.Approvals.OverlayRules()
		if !rulesPresent {
			rules = existingRules
		}

		posture := s.Service.Approvals.Posture()
		if _, ok := raw["approval_posture"]; ok {
			if raw["approval_posture"] == nil {
				posture = gate.PostureBalanced
			} else {
				parsed, ok := requestedPosture(req.ApprovalPosture)
				if !ok {
					s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": "approval_posture"}, "unknown approval_posture (light|balanced|strict)")
					return
				}
				posture = parsed
			}
		}

		aiRationale := s.Service.Approvals.AIRationaleEnabled()
		if _, ok := raw["ai_rationale_enabled"]; ok {
			if raw["ai_rationale_enabled"] == nil {
				aiRationale = true
			} else if req.AIRationaleEnabled != nil {
				aiRationale = *req.AIRationaleEnabled
			}
		}

		neverAsk := s.Service.Approvals.NeverAsk()
		if _, ok := raw["never_ask"]; ok {
			if raw["never_ask"] == nil {
				neverAsk = false
			} else if req.NeverAsk != nil {
				neverAsk = *req.NeverAsk
			}
		}

		cfg := settings.ApprovalConfig{
			Rules:       rules,
			Grants:      s.Service.Approvals.GlobalGrants(),
			Posture:     posture,
			AIRationale: &aiRationale,
			NeverAsk:    &neverAsk,
		}
		if err := s.Service.Approvals.PutGlobal(cfg); err != nil {
			if !retiredRuleError(s.responses, w, "rules", err) {
				s.responses.InternalError(w, r, err)
			}
			return
		}
		confine.SetEgressPosture(s.Service.Approvals.EgressPosture())
		afterPosture := s.Service.Approvals.Posture()
		if s.Sessions != nil && s.Sessions.ProjectControl != nil {
			s.Sessions.ProjectControl.EnqueuePostureChangedKick(r.Context(), "", beforePosture, afterPosture)
		}
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaApprovals, string(scope), projectDir, "updated")
	httpio.WriteJSON(w, http.StatusOK, s.approvalConfigResponse(r.Context(), scope, ref, s.Service.Approvals.Get(scope, ref)))
}
