package settingsadmin

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/projectview"
	"github.com/lycaon/lycaon/internal/api/requestscope"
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
	s.writeApprovals(w, r, scope, ref)
}

func (s *Handler) writeApprovals(w http.ResponseWriter, r *http.Request, scope llm.SettingsScope, ref settings.ProjectRef) {
	if err := s.Service.Approvals.Check(); err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, s.approvalConfigResponse(r.Context(), scope, ref, s.Service.Approvals.Get(scope, ref)))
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

// requestedPosture parses a present, non-null approval_posture.
func requestedPosture(token *string) (gate.Posture, bool) {
	if token == nil {
		return "", false
	}
	posture, err := gate.ParsePosture(*token)
	return posture, err == nil
}

// invalidApproval refuses one field of an approvals request.
type invalidApproval struct{ field, reason string }

func (e *invalidApproval) Error() string { return e.reason }

// approvalChange turns a request into a change of the scope's own policy. Null
// clears a field, so the layer below decides.
func (s *Handler) approvalChange(scope llm.SettingsScope, raw map[string]any, req wire.UpdateApprovalsSettingsRequest) (func(*settings.ApprovalConfig) error, error) {
	project := scope == llm.SettingsScopeProject
	rules := settings.ApprovalRulesFromDTO(req.Rules)
	for i, rule := range rules {
		if err := settings.ValidatePolicyRules([]settings.ApprovalRule{rule}); err != nil {
			return nil, &invalidApproval{fmt.Sprintf("rules[%d]", i), "the approval rule has an unknown category or effect, or an invalid pattern"}
		}
	}
	_, setPosture := raw["approval_posture"]
	posture, known := requestedPosture(req.ApprovalPosture)
	if raw["approval_posture"] != nil {
		if !known {
			return nil, &invalidApproval{"approval_posture", "unknown approval_posture (light|balanced|strict)"}
		}
		if global := s.Service.Approvals.Posture(); project && gate.Stricter(global, posture) != posture {
			return nil, &invalidApproval{"approval_posture", "project approval_posture may only be stricter than the global posture (" + string(global) + ")"}
		}
	}
	if project && req.NeverAsk != nil && *req.NeverAsk {
		return nil, &invalidApproval{"never_ask", "project never_ask may only be false to restore approvals"}
	}
	_, setRationale := raw["ai_rationale_enabled"]
	_, setNeverAsk := raw["never_ask"]
	return func(cfg *settings.ApprovalConfig) error {
		cfg.SetRules(rules)
		if setPosture {
			cfg.Posture = posture
		}
		if setRationale {
			cfg.AIRationale = req.AIRationaleEnabled
		}
		if setNeverAsk {
			cfg.NeverAsk = req.NeverAsk
		}
		return nil
	}, nil
}

func (s *Handler) HandleUpdateApprovals(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	var raw map[string]any
	var req wire.UpdateApprovalsSettingsRequest
	if err := httpio.DecodeJSONWithRaw(w, r, &req, &raw); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	change, err := s.approvalChange(scope, raw, req)
	var invalid *invalidApproval
	if errors.As(err, &invalid) {
		s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": invalid.field}, invalid.reason)
		return
	}

	before := s.Service.Approvals.Get(scope, ref).Posture
	if scope == llm.SettingsScopeProject {
		err = s.Service.Approvals.UpdateProject(ref.Dir, change)
	} else {
		err = s.Service.Approvals.UpdateGlobal(change)
	}
	if err != nil {
		if !ProjectApprovalsWriteError(s.responses, w, err) {
			s.responses.InternalError(w, r, err)
		}
		return
	}
	if s.Sessions != nil && s.Sessions.ProjectControl != nil {
		s.Sessions.ProjectControl.EnqueuePostureChangedKick(r.Context(), ref.ID, before, s.Service.Approvals.Get(scope, ref).Posture)
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaApprovals, string(scope), ref.Dir, "updated")
	s.writeApprovals(w, r, scope, ref)
}
