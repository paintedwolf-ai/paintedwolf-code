package settings

import (
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/hostscope"
	"github.com/lycaon/lycaon/internal/pathgrant"
)

// EvaluateHostRule returns the winning host rule: a deny over any ask, then
// the most specific pattern, then the later rule.
func EvaluateHostRule(rules []ApprovalRule, host hostscope.Host) (ApprovalRule, bool) {
	var matches []ApprovalRule
	for _, r := range rules {
		if r.Category != ApprovalCategoryHost {
			continue
		}
		if pattern, err := hostscope.ParsePattern(r.Pattern); err == nil && pattern.Matches(host) {
			matches = append(matches, r)
		}
	}
	if len(matches) == 0 {
		return ApprovalRule{}, false
	}
	best := matches[0]
	for _, r := range matches[1:] {
		if !rulePrecedenceLess(r, best) {
			best = r
		}
	}
	return best, true
}

// EvaluateHostRuleLayers preserves deny precedence across policy layers.
func EvaluateHostRuleLayers(layers ApprovalRuleLayers, host hostscope.Host) (ApprovalRule, bool) {
	device, deviceOK := EvaluateHostRule(layers.Device, host)
	project, projectOK := EvaluateHostRule(layers.Project, host)
	if deviceOK && device.Effect == ApprovalEffectDeny {
		return device, true
	}
	if projectOK && project.Effect == ApprovalEffectDeny {
		return project, true
	}
	if deviceOK {
		return device, true
	}
	return project, projectOK
}

// EvaluateWriteRootRule returns the winning exact canonical rule.
func EvaluateWriteRootRule(rules []ApprovalRule, root string) (ApprovalRule, bool) {
	root = pathgrant.Canonical(root)
	if root == "" {
		return ApprovalRule{}, false
	}
	var matches []ApprovalRule
	for _, rule := range rules {
		if rule.Category != ApprovalCategoryPath {
			continue
		}
		if pathgrant.Covers(pathgrant.Path{Path: rule.Pattern, Access: pathgrant.AccessWrite, Tree: false}, root, pathgrant.AccessWrite) {
			matches = append(matches, rule)
		}
	}
	return winningRule(matches)
}

// EvaluateWriteRootRuleLayers preserves deny precedence across policy layers.
func EvaluateWriteRootRuleLayers(layers ApprovalRuleLayers, root string) (ApprovalRule, bool) {
	device, deviceOK := EvaluateWriteRootRule(layers.Device, root)
	project, projectOK := EvaluateWriteRootRule(layers.Project, root)
	if deviceOK && device.Effect == ApprovalEffectDeny {
		return device, true
	}
	if projectOK && project.Effect == ApprovalEffectDeny {
		return project, true
	}
	if deviceOK {
		return device, true
	}
	return project, projectOK
}

// HostPatternError is a host rule whose pattern names no host, so it can match
// no connection.
type HostPatternError struct {
	Pattern string
	Cause   error
}

func (e *HostPatternError) Error() string {
	return fmt.Sprintf("host pattern %q matches no connection: %v", e.Pattern, e.Cause)
}

func (e *HostPatternError) Unwrap() error { return e.Cause }

func hostPatternError(rule ApprovalRule) error {
	if rule.Category != ApprovalCategoryHost {
		return nil
	}
	if _, err := hostscope.ParsePattern(rule.Pattern); err != nil {
		return &HostPatternError{Pattern: rule.Pattern, Cause: err}
	}
	return nil
}

// ValidateDeviceRule validates a client-authored device rule. A rule already
// saved with an unreadable host stays accepted, so that saving another setting
// does not drop it.
func (s *ApprovalStore) ValidateDeviceRule(rule ApprovalRule) error {
	err := ValidatePolicyRules([]ApprovalRule{rule})
	var unreadable *HostPatternError
	if !errors.As(err, &unreadable) {
		return err
	}
	for _, saved := range s.OverlayRules() {
		if ruleKey(saved) == ruleKey(rule) && saved.Effect == rule.Effect {
			return nil
		}
	}
	return err
}

// DeviceRejected reports the saved device rules that can match nothing.
func (s *ApprovalStore) DeviceRejected() []ProjectApprovalRejection {
	var out []ProjectApprovalRejection
	for i, rule := range s.OverlayRules() {
		if err := hostPatternError(rule); err != nil {
			out = append(out, ProjectApprovalRejection{
				Entry: fmt.Sprintf("rules[%d]", i), Code: ProjectApprovalsInvalidEntry,
				Detail: fmt.Sprintf("%s: %v", rule.Effect, err),
			})
		}
	}
	return out
}
