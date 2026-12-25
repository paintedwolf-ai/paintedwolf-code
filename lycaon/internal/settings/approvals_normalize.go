package settings

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
)

const legacyCategoryWriteRoot ApprovalCategory = "write_root"

// normalizeApprovalRule gives one approval rule its stored spelling, rewriting
// legacy write_root rules with an absolute path to path rules.
func normalizeApprovalRule(r ApprovalRule) ApprovalRule {
	r.Category = ApprovalCategory(strings.TrimSpace(string(r.Category)))
	r.Pattern = strings.TrimSpace(r.Pattern)
	r.Effect = ApprovalEffect(strings.TrimSpace(string(r.Effect)))
	if r.Category == legacyCategoryWriteRoot && filepath.IsAbs(r.Pattern) {
		if canonical := pathgrant.Canonical(r.Pattern); canonical != "" {
			r.Category = ApprovalCategoryPath
			r.Pattern = canonical
		}
	}
	return r
}

// normalizeApprovalConfig gives each entry its stored spelling. It keeps an
// incomplete one, which validation then refuses by name.
func normalizeApprovalConfig(cfg ApprovalConfig) ApprovalConfig {
	out := make([]ApprovalRule, 0, len(cfg.Rules))
	for _, r := range cfg.Rules {
		out = append(out, normalizeApprovalRule(r))
	}
	cfg.Rules = out
	grants := make([]ApprovalGrant, 0, len(cfg.Grants))
	for _, grant := range cfg.Grants {
		grant.ExpiresAt = copySocketExpiry(grant.ExpiresAt)
		grant.Unavailable = false
		grant.ID = strings.TrimSpace(grant.ID)
		grant.Category = ApprovalCategory(strings.TrimSpace(string(grant.Category)))
		grant.Pattern = strings.TrimSpace(grant.Pattern)
		grant.ProjectID = strings.TrimSpace(grant.ProjectID)
		grant.ProjectDir = strings.TrimSpace(grant.ProjectDir)
		grant.OwnerOperationID = strings.TrimSpace(grant.OwnerOperationID)
		grant.GrantedByPersonID = strings.TrimSpace(grant.GrantedByPersonID)
		grant = normalizeMachineGrant(normalizePathGrant(grant))
		grants = append(grants, grant)
	}
	cfg.Grants = grants
	return cfg
}

// normalizeMachineGrant frees a device grant of something of the machine from the
// project it was once saved with. A file grant keeps it: its card named the project.
func normalizeMachineGrant(grant ApprovalGrant) ApprovalGrant {
	spec, _ := hitl.ApprovalGrantCategorySpecFor(hitl.ApprovalGrantCategory(grant.Category))
	if grant.Scope == hitl.ApprovalGrantScopeDevice && spec.NamesMachine && grant.Category != ApprovalCategoryPath {
		grant.ProjectID, grant.ProjectDir = "", ""
	}
	return grant
}

func normalizePathGrant(grant ApprovalGrant) ApprovalGrant {
	if grant.Category == legacyCategoryWriteRoot {
		if grant.Path != nil || grant.LegacyGrantedPath != nil {
			return grant
		}
		if canonical := pathgrant.Canonical(grant.Pattern); canonical != "" {
			grant.Category = ApprovalCategoryPath
			grant.Pattern = canonical
			grant.Path = &pathgrant.Path{Path: canonical, Access: pathgrant.AccessWrite, Tree: true}
		}
		return grant
	}
	if grant.Category != ApprovalCategoryPath {
		return grant
	}
	switch {
	case grant.LegacyGrantedPath != nil:
		if grant.Path != nil {
			return grant
		}
		if canonical := pathgrant.Canonical(grant.LegacyGrantedPath.Path); canonical != "" {
			access := pathgrant.AccessRead
			if grant.LegacyGrantedPath.Write {
				access = pathgrant.AccessWrite
			}
			grant.Path = &pathgrant.Path{Path: canonical, Access: access, Tree: grant.LegacyGrantedPath.Tree}
			grant.Pattern = canonical
			grant.LegacyGrantedPath = nil
		}
	case grant.Path != nil:
		if canonical := pathgrant.Canonical(grant.Path.Path); canonical != "" {
			cp := *grant.Path
			cp.Path = canonical
			grant.Path = &cp
			grant.Pattern = canonical
		}
	default:
		if canonical := resolveGrantPath(grant.Pattern, grant.ProjectDir); canonical != "" {
			grant.Pattern = canonical
			grant.Path = &pathgrant.Path{Path: canonical, Access: pathgrant.AccessWrite, Tree: false}
		}
	}
	return grant
}

// Grants expire on both load and write.
func pruneExpiredGrants(grants []ApprovalGrant, now time.Time) []ApprovalGrant {
	out := make([]ApprovalGrant, 0, len(grants))
	for _, grant := range grants {
		if grant.ExpiresAt != nil && !grant.ExpiresAt.After(now) {
			continue
		}
		out = append(out, grant)
	}
	return out
}
