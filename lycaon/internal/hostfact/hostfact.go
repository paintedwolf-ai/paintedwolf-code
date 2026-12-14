package hostfact

import (
	"slices"
	"sort"
	"strings"
)

// Canonical session role identities shared by OAR and prompt Reader bindings.
const (
	RoleCoordinator = "coordinator"
	RoleWorker      = "worker"
)

var validRoles = map[string]bool{
	RoleCoordinator: true,
	RoleWorker:      true,
}

// AllRoles returns the closed list of session roles in canonical order.
func AllRoles() []string {
	return []string{RoleCoordinator, RoleWorker}
}

// ValidRole reports whether role is a declared session role.
func ValidRole(role string) bool {
	return validRoles[strings.TrimSpace(role)]
}

// NormalizeSortedUnique trims, deduplicates, and sorts non-empty strings.
func NormalizeSortedUnique(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// CloneValue deep-copies mutable slices and maps while preserving nil vs empty
// []string fidelity for published host observations.
func CloneValue(value any) any {
	switch v := value.(type) {
	case []string:
		if v == nil {
			return []string(nil)
		}
		out := make([]string, len(v))
		copy(out, v)
		return out
	case []any:
		if v == nil {
			return []any(nil)
		}
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = CloneValue(item)
		}
		return out
	case []map[string]any:
		if v == nil {
			return []map[string]any(nil)
		}
		out := make([]map[string]any, len(v))
		for i, item := range v {
			out[i], _ = CloneValue(item).(map[string]any)
		}
		return out
	case map[string]any:
		if v == nil {
			return map[string]any(nil)
		}
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = CloneValue(item)
		}
		return out
	case map[string]bool:
		if v == nil {
			return map[string]bool(nil)
		}
		out := make(map[string]bool, len(v))
		for k, item := range v {
			out[k] = item
		}
		return out
	default:
		return value
	}
}

// RolesCoverAll reports whether covered includes every declared session role.
func RolesCoverAll(covered map[string]bool) bool {
	return slices.IndexFunc(AllRoles(), func(r string) bool { return !covered[r] }) == -1
}
