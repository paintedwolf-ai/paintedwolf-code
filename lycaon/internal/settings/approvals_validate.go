package settings

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

func cloneApprovalConfig(cfg ApprovalConfig) ApprovalConfig {
	out := cfg
	if cfg.Rules != nil {
		out.Rules = append([]ApprovalRule(nil), cfg.Rules...)
	}
	if cfg.Grants != nil {
		out.Grants = append([]ApprovalGrant(nil), cfg.Grants...)
		for i := range out.Grants {
			out.Grants[i] = cloneSecretPermissionGrant(out.Grants[i])
		}
	}
	if cfg.AIRationale != nil {
		v := *cfg.AIRationale
		out.AIRationale = &v
	}
	return out
}

var allowedPolicyCategories = map[ApprovalCategory]bool{
	ApprovalCategoryTool:         true,
	ApprovalCategoryCommand:      true,
	ApprovalCategoryMCP:          true,
	ApprovalCategoryPath:         true,
	ApprovalCategoryHost:         true,
	ApprovalCategoryHostResource: true,
}

var allowedDurableGrantCategories = map[ApprovalCategory]bool{
	ApprovalCategoryTool:              true,
	ApprovalCategoryMCP:               true,
	ApprovalCategoryPath:              true,
	ApprovalCategoryHost:              true,
	ApprovalCategorySocketPath:        true,
	ApprovalCategoryHostResource:      true,
	ApprovalCategorySecret:            true,
	ApprovalCategorySecretRedact:      true,
	ApprovalCategoryActionSet:         true,
	ApprovalCategoryPackageCoordinate: true,
	ApprovalCategoryLocalPort:         true,
}

var allowedEffects = map[ApprovalEffect]bool{
	ApprovalEffectDeny: true,
	ApprovalEffectAsk:  true,
}

// PathPatternError is a path rule whose pattern names no place to protect.
type PathPatternError struct{ Cause error }

func (e *PathPatternError) Error() string {
	return e.Cause.Error() + "; write the file or folder that the rule is for"
}

func (e *PathPatternError) Unwrap() error { return e.Cause }

// ValidatePolicyRules validates client-authored deny/ask policy without treating
// malformed authority as an internal persistence failure.
func ValidatePolicyRules(rules []ApprovalRule) error {
	for _, rule := range rules {
		// An unreadable pattern in a saved file does not stop the host from
		// loading it, so only a new rule is refused for it.
		if normalizeApprovalRule(rule).Category != ApprovalCategoryPath || strings.TrimSpace(rule.Pattern) == "" {
			continue
		}
		if err := pathrule.Readable(rule.Pattern); err != nil {
			return &PathPatternError{Cause: err}
		}
	}
	return validateApprovalConfig(normalizeApprovalConfig(ApprovalConfig{Rules: rules}))
}

func validateApprovalConfig(cfg ApprovalConfig) error {
	if cfg.Posture != "" {
		if _, err := gate.ParsePosture(string(cfg.Posture)); err != nil {
			return err
		}
	}
	for _, r := range cfg.Rules {
		if !allowedPolicyCategories[r.Category] {
			return fmt.Errorf("invalid approval category %q", r.Category)
		}
		if !allowedEffects[r.Effect] {
			return fmt.Errorf("invalid approval effect %q", r.Effect)
		}
		if r.Pattern == "" {
			return fmt.Errorf("approval pattern is required")
		}
	}
	for _, grant := range cfg.Grants {
		if !allowedDurableGrantCategories[grant.Category] {
			return fmt.Errorf("invalid grant category %q", grant.Category)
		}
		if grant.LegacyGrantedPath != nil {
			return fmt.Errorf("grant %q has invalid legacy granted_path", grant.ID)
		}
		if grant.Scope != hitl.ApprovalGrantScopeProject && grant.Scope != hitl.ApprovalGrantScopeDevice {
			return fmt.Errorf("invalid durable grant scope %q", grant.Scope)
		}
		if grant.ID == "" || grant.Pattern == "" || grant.Title == "" {
			return fmt.Errorf("grant id, pattern, and title are required")
		}
		if grant.Category == ApprovalCategoryPath {
			if grant.Path == nil || strings.TrimSpace(grant.Path.Path) == "" || !filepath.IsAbs(grant.Path.Path) || !grant.Path.Access.Valid() {
				return fmt.Errorf("path grant %q requires a canonical path predicate", grant.ID)
			}
		} else if grant.Path != nil {
			return fmt.Errorf("grant %q carries a path predicate for non-path category %q", grant.ID, grant.Category)
		}
		if grant.Category == ApprovalCategoryLocalPort {
			if grant.LocalPort == nil || !grant.LocalPort.Valid() {
				return fmt.Errorf("local_port grant %q requires a valid local_port predicate", grant.ID)
			}
		} else if grant.LocalPort != nil {
			return fmt.Errorf("grant %q carries a local_port predicate for non-local_port category %q", grant.ID, grant.Category)
		}
		if err := grant.ToDomain().ValidateDurableIdentity(); err != nil {
			return err
		}
		if grant.Category == ApprovalCategoryPackageCoordinate {
			if grant.ExpiresAt == nil {
				return fmt.Errorf("package_coordinate grant must be an expiring lease")
			}
		}
		if grant.Category == ApprovalCategorySocketPath {
			if strings.TrimSpace(grant.ApprovedPath) == "" || strings.TrimSpace(grant.ResolvedPath) == "" {
				return fmt.Errorf("socket_path grant requires approved_path and resolved_path")
			}
		}
		if grant.Category == ApprovalCategorySecretRedact {
			if grant.ExpiresAt == nil || strings.TrimSpace(grant.ProjectID) == "" {
				return fmt.Errorf("secret_redact grant must be an expiring rule bound to a canonical project")
			}
			if grant.Scope != hitl.ApprovalGrantScopeProject && grant.Scope != hitl.ApprovalGrantScopeDevice {
				return fmt.Errorf("secret_redact grant must be project or device scoped")
			}
		}
		if grant.Category == ApprovalCategorySecret {
			if grant.Scope != hitl.ApprovalGrantScopeProject || grant.ExpiresAt == nil || strings.TrimSpace(grant.ProjectID) == "" {
				return fmt.Errorf("secret grant must be an expiring lease bound to a canonical project")
			}
			if err := hitl.ValidateSecretRelease(grant.ToDomain()); err != nil {
				return fmt.Errorf("secret grant %q: %w", grant.ID, err)
			}
			fingerprints := make([]secretmatch.SecretFingerprint, 0, len(grant.SecretFingerprints))
			for _, fingerprint := range grant.SecretFingerprints {
				if fingerprint == "" || strings.TrimSpace(fingerprint) != fingerprint {
					return fmt.Errorf("secret grant fingerprints must be canonical non-empty identities")
				}
				fingerprints = append(fingerprints, secretmatch.SecretFingerprint(fingerprint))
			}
			if len(fingerprints) == 0 || grant.Pattern != secretmatch.FingerprintDigest(fingerprints) {
				return fmt.Errorf("secret grant requires an exact fingerprint set matching its pattern")
			}
		}
		if grant.Category == ApprovalCategoryActionSet {
			if len(grant.ExactActionSet) == 0 {
				return fmt.Errorf("action_set grant requires exact_action_set")
			}
			for _, key := range grant.ExactActionSet {
				if strings.TrimSpace(key) == "" || strings.TrimSpace(key) != key {
					return fmt.Errorf("action_set grant keys must be canonical non-empty identities")
				}
			}
		}
	}
	return nil
}

// bundledApprovalConfig reads the embedded defaults.
func bundledApprovalConfig() (ApprovalConfig, error) {
	data, err := config.Read(config.SecurityApprovals)
	if err != nil {
		return ApprovalConfig{}, err
	}
	var cfg ApprovalConfig
	if err := config.DecodeYAML(data, &cfg); err != nil {
		return ApprovalConfig{}, fmt.Errorf("parse bundled config: %w", err)
	}
	return normalizeApprovalConfig(cfg), nil
}

func cloneSecretPermissionGrant(grant ApprovalGrant) ApprovalGrant {
	grant.ElevatedEffects = append(grant.ElevatedEffects[:0:0], grant.ElevatedEffects...)
	grant.SecretFingerprints = append([]string(nil), grant.SecretFingerprints...)
	grant.SecretNames = append([]string(nil), grant.SecretNames...)
	grant.SecretRecipients = append([]secretmatch.Recipient(nil), grant.SecretRecipients...)
	grant.Path = clonePathPredicate(grant.Path)
	grant.LocalPort = grant.LocalPort.Clone()
	return grant
}

func clonePathPredicate(p *pathgrant.Path) *pathgrant.Path {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}
