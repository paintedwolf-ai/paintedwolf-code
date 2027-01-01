package prompts

import (
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// WorkspaceRootRows builds the prompt rows shared by live assembly and
// prompt_dump: one row per root with label, path, is_primary, and is_active
// matched by the active root ID, capped at the prompt collection limit while
// preserving project order and reserving a slot for the active root. The
// second return is the number of rows omitted by the cap.
func WorkspaceRootRows(roots []projectroot.RootRef, activeRootID string) ([]map[string]any, int) {
	active, _ := activeWorkspaceRoot(roots, activeRootID)
	selected := selectCappedRoots(roots, active.ID, pongoplain.MaxCollectionItems)
	rows := make([]map[string]any, 0, len(selected))
	for _, r := range selected {
		row := map[string]any{
			"id":         r.ID,
			"label":      r.Label,
			"variable":   r.Variable,
			"path":       r.Path,
			"is_primary": r.IsPrimary,
			"is_active":  active.ID != "" && r.ID == active.ID,
		}
		if confine.PathObservationRestricted(r.Path) {
			row["requires_exact_approval"] = true
		}
		rows = append(rows, row)
	}
	return rows, len(roots) - len(rows)
}

// selectCappedRoots preserves project order within limit, reserving the final
// displayed slot for the active root if it would otherwise be omitted.
func selectCappedRoots(roots []projectroot.RootRef, activeID string, limit int) []projectroot.RootRef {
	if limit <= 0 || len(roots) == 0 {
		return nil
	}
	if len(roots) <= limit {
		return roots
	}
	if activeID != "" {
		for i := limit; i < len(roots); i++ {
			if roots[i].ID == activeID {
				selected := make([]projectroot.RootRef, 0, limit)
				selected = append(selected, roots[:limit-1]...)
				selected = append(selected, roots[i])
				return selected
			}
		}
	}
	return roots[:limit]
}

// SiblingRootVariable returns the shell variable of the first displayed
// workspace root row a cross-root example can read without approval: not the
// session folder and not exact-approval only. It is "" when no such row is
// displayed.
func SiblingRootVariable(rows []map[string]any) string {
	if len(rows) <= 1 {
		return ""
	}
	for _, row := range rows {
		if row["is_active"] == true || row["requires_exact_approval"] == true {
			continue
		}
		if v, _ := row["variable"].(string); strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// activeWorkspaceRoot resolves the session's active root by ID, falling back
// to the primary root when the ID is empty or unknown.
func activeWorkspaceRoot(roots []projectroot.RootRef, activeRootID string) (projectroot.RootRef, bool) {
	if r, err := projectroot.ActiveRoot(roots, activeRootID); err == nil {
		return r, true
	}
	if r, err := projectroot.PrimaryRoot(roots); err == nil {
		return r, true
	}
	return projectroot.RootRef{}, false
}

// SetWorkspaceRootRows adds the prompt rows and the facts derived from them
// for workspace-roots.md.
func SetWorkspaceRootRows(vars map[string]any, rows []map[string]any, omitted int) {
	vars["workspace_roots"] = rows
	vars["workspace_roots_omitted_count"] = omitted
	setPythonScratch(vars, rows)
	vars["sibling_root_variable"] = SiblingRootVariable(rows)
}

// MergeWorkspaceRootsVars adds the workspace root rows, their derived facts,
// and project_dir for workspace-roots.md.
func MergeWorkspaceRootsVars(vars map[string]any, roots []projectroot.RootRef, activeRootID string) {
	if vars == nil {
		return
	}
	rows, omitted := WorkspaceRootRows(roots, activeRootID)
	SetWorkspaceRootRows(vars, rows, omitted)
	if active, ok := activeWorkspaceRoot(roots, activeRootID); ok && active.Path != "" && !confine.PathObservationRestricted(active.Path) {
		vars["project_dir"] = active.Path
	}
}

// RootsChangedKickData builds the root-change notice context: one row per
// added, removed, or renamed root in the change, then the root set the next
// turn resolves against. Rows carry variables and labels only: a host path
// move under an unchanged ID and label is not announced, and no row ever
// names a host path.
func RootsChangedKickData(change projectroot.RootChange, after []projectroot.RootRef, activeRootID string) map[string]any {
	rows := make([]map[string]any, 0, len(change.Added)+len(change.Retired)+len(change.Renamed))
	bound := make(map[string]bool, len(after))
	for _, r := range after {
		bound[r.Variable] = true
	}
	// A retired spelling stays usable when another current folder holds it.
	unbound := func(variable string) string {
		if variable == "" || bound[variable] {
			return ""
		}
		return variable
	}
	for _, r := range change.Added {
		rows = append(rows, map[string]any{"id": r.ID, "kind": "added", "label": r.Label, "variable": r.Variable})
	}
	for _, r := range change.Retired {
		if r.Reason != projectroot.RootDetached {
			continue
		}
		rows = append(rows, map[string]any{"kind": "removed", "label": r.Root.Label, "variable": r.Root.Variable, "unbound_variable": unbound(r.Root.Variable)})
	}
	for _, r := range change.Renamed {
		rows = append(rows, map[string]any{
			"id": r.ID, "kind": "renamed",
			"label":            r.NewLabel,
			"old_label":        r.OldLabel,
			"variable":         r.NewVariable,
			"old_variable":     r.OldVariable,
			"unbound_variable": unbound(r.OldVariable),
		})
	}
	omitted := 0
	if len(rows) > pongoplain.MaxCollectionItems {
		omitted = len(rows) - pongoplain.MaxCollectionItems
		rows = rows[:pongoplain.MaxCollectionItems]
	}
	activeID := ""
	data := map[string]any{
		"root_notice":     true,
		"changes":         rows,
		"changes_omitted": omitted,
		"generation":      change.Generation,
		"primary_changed": change.Primary.ID != "",
		"new_primary":     map[string]any{"label": change.Primary.Label, "variable": change.Primary.Variable},
		"after_count":     len(after),
	}
	if active, err := projectroot.ActiveRoot(after, activeRootID); err == nil {
		activeID = active.ID
		data["active_root"] = map[string]any{
			"id":                      active.ID,
			"label":                   active.Label,
			"variable":                active.Variable,
			"requires_exact_approval": confine.PathObservationRestricted(active.Path),
		}
	}
	afterRows := rootsKickRows(after, activeID)
	data["after"] = afterRows
	data["after_omitted_count"] = len(after) - len(afterRows)
	return data
}

func rootsKickRows(roots []projectroot.RootRef, activeID string) []map[string]any {
	selected := selectCappedRoots(roots, activeID, pongoplain.MaxCollectionItems)
	out := make([]map[string]any, 0, len(selected))
	for _, r := range selected {
		row := map[string]any{
			"id":                r.ID,
			"database_location": databaseLocation(r.Path),
			"label":             r.Label,
			"variable":          r.Variable,
			"is_active":         activeID != "" && r.ID == activeID,
		}
		if confine.PathObservationRestricted(r.Path) {
			row["requires_exact_approval"] = true
		}
		out = append(out, row)
	}
	return out
}

// PostureChangedKickNeeded reports whether a posture change alters whether
// writes to standard cache folders require review.
func PostureChangedKickNeeded(before, after gate.Posture) bool {
	return before.ReviewsConfinedWrites() != after.ReviewsConfinedWrites()
}
