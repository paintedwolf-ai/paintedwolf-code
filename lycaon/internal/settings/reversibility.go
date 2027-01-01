package settings

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/ingestion"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// ReversibilityTier classifies how hard an action is to undo.
type ReversibilityTier int

const (
	TierReversible ReversibilityTier = iota
	TierRecoverable
	TierIrreversible
)

// Tiers come from native-tools.yaml.

func tierSet(lists ...[]string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, names := range lists {
		for _, name := range names {
			out[name] = struct{}{}
		}
	}
	return out
}

// An approval names the tool it invokes or the native operation command reached.
var (
	reversibleSet   = tierSet(reversibleTools, reversibleOperations)
	recoverableSet  = tierSet(recoverableTools, recoverableOperations)
	irreversibleSet = tierSet(irreversibleTools, irreversibleOperations)
)

// ClassifyTier maps a proposed action to a reversibility tier.
func ClassifyTier(action hitl.ProposedAction) ReversibilityTier {
	if action.Mutations.RecoveryLoss {
		return TierIrreversible
	}
	// Writes outside the execution roots are irreversible.
	if PathEscapesWorkspace(action) {
		return TierIrreversible
	}

	tool := strings.TrimSpace(action.Invocation.Tool)

	// Commands require both confinement boundaries to be recoverable.
	if IsCommandToolName(tool) {
		if boundaryHolds(action.Execution.Contained) {
			return TierRecoverable
		}
		return TierIrreversible
	}

	if base, ok := baseToolTier(tool); ok {
		return base
	}
	return TierIrreversible
}

// TierLabel returns the wire/detail_json tier vocabulary for a reversibility tier.
func TierLabel(tier ReversibilityTier) string {
	switch tier {
	case TierReversible:
		return "reversible"
	case TierRecoverable:
		return "recoverable"
	default:
		return "irreversible"
	}
}

func baseToolTier(tool string) (ReversibilityTier, bool) {
	if _, ok := irreversibleSet[tool]; ok {
		return TierIrreversible, true
	}
	if _, ok := recoverableSet[tool]; ok {
		return TierRecoverable, true
	}
	if _, ok := reversibleSet[tool]; ok {
		return TierReversible, true
	}
	if ingestion.IsMCPToolName(tool) {
		return TierRecoverable, true
	}
	if standsForHostRow(tool) {
		return TierReversible, true
	}
	return 0, false
}

// standsForHostRow reports the name of a retired tool under which a row of the
// host records is reviewed. Writing such a row can be undone.
func standsForHostRow(tool string) bool {
	for _, relation := range recordrelations.All() {
		if relation.Write == nil {
			continue
		}
		for _, op := range relation.Write.Operations {
			if op.Effect == recordrelations.EffectHostState && slices.Contains(op.ReleasedTools, tool) {
				return true
			}
		}
	}
	return false
}

// workspaceRoots combines confinement and project roots for escape checks.
func workspaceRoots(action hitl.ProposedAction) []string {
	roots := make([]string, 0, len(action.Execution.Contained.Roots)+1)
	for _, raw := range action.Execution.Contained.Roots {
		if root := normalizeApprovalPath(raw); root != "" {
			roots = append(roots, root)
		}
	}
	if root := normalizeApprovalPath(action.Scope.ProjectDir); root != "" {
		roots = append(roots, root)
	}
	return roots
}

// PathEscapesWorkspace reports whether any file path this action names falls outside the
// roots it runs under.
func PathEscapesWorkspace(action hitl.ProposedAction) bool {
	files := action.Invocation.Files
	if len(files) == 0 {
		return false
	}
	roots := workspaceRoots(action)
	if len(roots) == 0 {
		for _, f := range files {
			if strings.TrimSpace(f) != "" {
				return true
			}
		}
		return false
	}
	for _, raw := range files {
		if PathEscapesRoots(roots, raw) {
			return true
		}
	}
	return false
}

// PathEscapesRoots reports whether one path leaves every execution root.
func PathEscapesRoots(roots []string, raw string) bool {
	file := normalizeApprovalPath(raw)
	if file == "" {
		return false
	}
	if rootsContain(roots, file) {
		return false
	}
	if !strings.HasPrefix(file, "/") && !isWindowsAbsPath(file) {
		return relPathEscapes(file)
	}
	return true
}

func rootsContain(roots []string, file string) bool {
	// Compare lexical and canonical spellings.
	canonicalFile := canonicalApprovalPath(file)
	for _, root := range roots {
		if pathUnder(file, root) || pathUnder(canonicalFile, canonicalApprovalPath(root)) {
			return true
		}
	}
	return false
}

func pathUnder(file, root string) bool {
	if file == "" || root == "" {
		return false
	}
	return file == root || strings.HasPrefix(file, root+"/")
}

// canonicalApprovalPath resolves aliases for absolute paths.
func canonicalApprovalPath(path string) string {
	if !strings.HasPrefix(path, "/") && !isWindowsAbsPath(path) {
		return path
	}
	return normalizeApprovalPath(fspath.CanonicalPath(path))
}

// relPathEscapes cleans traversal before checking the workspace boundary.
func relPathEscapes(rel string) bool {
	cleaned := filepath.ToSlash(filepath.Clean(rel))
	return cleaned == ".." || strings.HasPrefix(cleaned, "../")
}

func normalizeApprovalPath(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	path = filepath.ToSlash(path)
	return strings.TrimSuffix(path, "/")
}

func isWindowsAbsPath(path string) bool {
	if len(path) < 2 {
		return false
	}
	return path[1] == ':'
}

// ApprovalRecoverableIDs returns recoverable-tier tool and operation names.
func ApprovalRecoverableIDs() []string {
	return append(slices.Clone(recoverableTools), recoverableOperations...)
}

// ApprovalIrreversibleIDs returns irreversible-tier tool and operation names.
func ApprovalIrreversibleIDs() []string {
	return append(slices.Clone(irreversibleTools), irreversibleOperations...)
}

// boundaryHolds reports whether filesystem and egress confinement both apply.
func boundaryHolds(c hitl.Contained) bool {
	return c.FSJailed &&
		(c.Egress == hitl.ContainedEgressDeny || c.Egress == hitl.ContainedEgressProxy)
}
