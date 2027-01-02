package settings

import (
	"strings"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// ApprovalConfigToDTO converts internal config to API response.
func ApprovalConfigToDTO(scope wire.SettingsScope, cfg ApprovalConfig, mergedFrom []string) wire.ApprovalConfigResponse {
	rules := make([]wire.ApprovalRule, 0, len(cfg.Rules))
	for _, r := range cfg.Rules {
		rules = append(rules, wire.ApprovalRule{
			Category: wire.ApprovalCategory(r.Category),
			Pattern:  r.Pattern,
			Effect:   wire.ApprovalEffect(r.Effect),
		})
	}
	aiRationaleEnabled := true
	if cfg.AIRationale != nil {
		aiRationaleEnabled = *cfg.AIRationale
	}
	neverAsk := false
	if cfg.NeverAsk != nil {
		neverAsk = *cfg.NeverAsk
	}
	return wire.ApprovalConfigResponse{
		Scope:              scope,
		Rules:              rules,
		ManagedRules:       []wire.ManagedApprovalRule{},
		NeverAsk:           neverAsk,
		MergedFrom:         mergedFrom,
		ApprovalPosture:    string(cfg.Posture),
		AIRationaleEnabled: aiRationaleEnabled,
	}
}

// ApprovalRulesFromDTO converts wire rules to internal rules (no granted_at).
func ApprovalRulesFromDTO(rules []wire.ApprovalRule) []ApprovalRule {
	out := make([]ApprovalRule, 0, len(rules))
	for _, r := range rules {
		out = append(out, ApprovalRule{
			Category: ApprovalCategory(r.Category),
			Pattern:  r.Pattern,
			Effect:   ApprovalEffect(r.Effect),
		})
	}
	return out
}

// LimitsToDTO converts internal limits to API response.
func LimitsToDTO(scope wire.SettingsScope, lim SessionLimits, mergedFrom []string, rejected []ProjectRejection) wire.SettingsLimitsResponse {
	nanoUSD, _ := cost.USDToNano(lim.SessionSpendCeilingUSD)
	return wire.SettingsLimitsResponse{
		Scope:                        scope,
		MaxIterations:                lim.MaxIterations,
		OverlayPromoteMaxIterations:  lim.OverlayPromoteMaxIterations,
		MaxToolResultBytes:           lim.MaxToolResultBytes,
		SessionSpendCeilingNanoUSD:   nanoUSD,
		SpendWarningRatio:            lim.SpendWarningRatio,
		SpendCeilingEnabled:          lim.SpendCeilingEnabled,
		SpendSoftStop:                lim.SpendSoftStopEnabled(),
		CoordinatorLoop:              lim.CoordinatorLoop,
		MaxCoordinatorLoopCycles:     lim.MaxCoordinatorLoopCycles,
		LLMTurnTimeoutMs:             lim.LLMTurnTimeoutSec * 1000,
		CoordinatorHostTurnTimeoutMs: lim.CoordinatorHostTurnTimeoutSec * 1000,
		CoordinatorMaxSleepMs:        lim.CoordinatorMaxSleepSec * 1000,
		AwaitParentWorkersTimeoutMs:  lim.AwaitParentWorkersTimeoutSec * 1000,
		MergedFrom:                   mergedFrom,
		Rejected:                     RejectedRows(rejected),
	}
}

// SecurityScannersToDTO converts effective Security scanners settings to API response.
func SecurityScannersToDTO(cfg SecurityScannersConfig, mergedFrom []string) wire.SecurityScannersSettingsResponse {
	scope, ok := ParseLandedChangeScope(string(cfg.LandedChangeScope))
	if !ok {
		scope = wire.LandedChangeScopePathScoped
	}
	verify := wire.SourceVerify(cfg.SourceVerify)
	if !wire.IsKnownSourceVerify(verify) {
		verify = wire.SourceVerifyStat
	}
	return wire.SecurityScannersSettingsResponse{
		Enabled:           cfg.Enabled,
		MergedFrom:        mergedFrom,
		LandedChangeScope: scope,
		SourceVerify:      verify,
	}
}

// ReviewSnapshotToDTO converts a single-snapshot review read into an API response
// preserving effective review_paths while exposing owned, inherited, revision,
// and skip fields from the same snapshot.
func ReviewSnapshotToDTO(scope wire.SettingsScope, snap ReviewSnapshot, skips []wire.ContentReviewSkip) wire.ReviewSettingsResponse {
	inherited := make([]wire.InheritedContentReviewRule, 0, len(snap.Inherited))
	for _, rule := range snap.Inherited {
		inherited = append(inherited, wire.InheritedContentReviewRule{
			Rule:   reviewRuleToDTO(rule.Rule),
			Origin: string(rule.Origin),
			File:   rule.File,
		})
	}
	return wire.ReviewSettingsResponse{
		Scope:                scope,
		ReviewPaths:          reviewRulesToDTO(snap.Effective.ReviewPaths),
		OwnedReviewPaths:     reviewRulesToDTO(snap.Owned.ReviewPaths),
		InheritedReviewPaths: inherited,
		Skips:                append([]wire.ContentReviewSkip{}, skips...),
		Revision:             snap.Revision,
		MergedFrom:           snap.MergedFrom,
		Rejected:             RejectedRows(snap.Rejected),
	}
}

func reviewRulesToDTO(in []ContentReviewRule) []wire.ContentReviewRule {
	rules := make([]wire.ContentReviewRule, 0, len(in))
	for _, r := range in {
		rules = append(rules, reviewRuleToDTO(r))
	}
	return rules
}

func reviewRuleToDTO(r ContentReviewRule) wire.ContentReviewRule {
	return wire.ContentReviewRule{Tool: r.Tool, Path: r.Path, Reason: r.Reason, DisabledUntilAt: r.DisabledUntil}
}

// ReviewFromDTO converts API request to internal review config.
func ReviewFromDTO(req wire.UpdateReviewSettingsRequest) ReviewConfig {
	rules := make([]ContentReviewRule, 0, len(req.ReviewPaths))
	for _, r := range req.ReviewPaths {
		rules = append(rules, ContentReviewRule{
			Tool:          r.Tool,
			Path:          r.Path,
			Reason:        r.Reason,
			DisabledUntil: r.DisabledUntilAt,
		})
	}
	return ReviewConfig{ReviewPaths: rules}
}

// VerifyToDTO converts internal verify config to API response.
func VerifyToDTO(scope wire.SettingsScope, projectDir string, cfg VerifyConfig, detect VerifyDetectCandidate, hasDetect bool, rejected []ProjectRejection) wire.VerifySettingsResponse {
	resp := wire.VerifySettingsResponse{
		Scope:             scope,
		Test:              cfg.Test,
		VerifyPath:        settingsoverlay.Rel("verify.yaml"),
		BackendConfigured: true,
		Rejected:          RejectedRows(rejected),
	}
	// Suggestion semantics are per-project; global scope carries no nudge state.
	// Nothing is suggested over a verify.yaml that must be fixed first.
	if scope == wire.SettingsScopeProject && strings.TrimSpace(projectDir) != "" && len(rejected) == 0 {
		declared := strings.TrimSpace(cfg.Test) != ""
		hasCommand := hasDetect && strings.TrimSpace(detect.Command) != ""
		// Surface the detected command (for the nudge, and so Settings can show a
		// dismissed suggestion) whenever one exists and none is declared.
		if !declared && hasCommand {
			resp.DetectedCommand = detect.Command
			resp.DetectedSource = detect.Source
		}
		resp.Dismissed = detect.Dismissed
		switch {
		case declared:
			resp.SuggestionState = wire.VerifySuggestionStateAccepted
		case detect.Dismissed:
			resp.SuggestionState = wire.VerifySuggestionStateDismissed
		case hasCommand:
			resp.SuggestionState = wire.VerifySuggestionStateSuggest
		case hasDetect:
			resp.SuggestionState = wire.VerifySuggestionStateWaiting
		default:
			resp.SuggestionState = wire.VerifySuggestionStateUnknown
		}
	}
	return resp
}

// RejectedRows reports project settings files the host did not apply.
func RejectedRows(rejected []ProjectRejection) []wire.ProjectSettingsRejectedRow {
	if len(rejected) == 0 {
		return nil
	}
	rows := make([]wire.ProjectSettingsRejectedRow, 0, len(rejected))
	for _, r := range rejected {
		rows = append(rows, wire.ProjectSettingsRejectedRow{Code: r.Code, Detail: r.Detail})
	}
	return rows
}

// VerifyFromDTO converts API request to internal verify config.
func VerifyFromDTO(req wire.UpdateVerifySettingsRequest) VerifyConfig {
	return normalizeVerifyConfig(VerifyConfig{Test: req.Test})
}
