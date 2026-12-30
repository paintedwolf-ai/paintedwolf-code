package project

import (
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
)

// ProjectScope binds child-table writes to project identity and optional active root path.
type ProjectScope struct {
	ProjectID       string
	WorkspaceRootID string
	WorkspacePath   string
	Roots           []projectroot.RootRef
	HasRoots        bool
}

// ScopeFromToolContext builds scope from tool invocation context (roots already resolved).
func ScopeFromToolContext(projectID, activeRootID string, roots []projectroot.RootRef, activePath string) ProjectScope {
	projectID = strings.TrimSpace(projectID)
	if len(roots) == 0 {
		if strings.TrimSpace(activePath) == "" {
			return ProjectScope{ProjectID: projectID, HasRoots: false}
		}
		return ProjectScope{
			ProjectID:     projectID,
			WorkspacePath: activePath,
			HasRoots:      true,
		}
	}
	rootID := strings.TrimSpace(activeRootID)
	path := activePath
	if strings.TrimSpace(path) == "" {
		path = ""
		if r, err := projectroot.ActiveRoot(roots, activeRootID); err == nil {
			rootID = r.ID
			path = r.Path
		}
	} else if rootID == "" {
		if r, err := projectroot.ActiveRoot(roots, activeRootID); err == nil {
			rootID = r.ID
		}
	}
	return ProjectScope{
		ProjectID:       projectID,
		WorkspaceRootID: rootID,
		WorkspacePath:   path,
		Roots:           append([]projectroot.RootRef(nil), roots...),
		HasRoots:        true,
	}
}
