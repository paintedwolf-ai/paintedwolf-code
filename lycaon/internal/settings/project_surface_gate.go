package settings

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/project"
)

// ProjectLookup is the narrow project-registry port the overlay gate needs.
type ProjectLookup interface {
	Get(ctx context.Context, id string) (*project.Project, error)
	List(ctx context.Context) ([]project.Project, error)
}

// ProjectSurfaceGate checks whether project settings may be merged.
type ProjectSurfaceGate struct {
	Surface  string
	Surfaces *TrustSurfacesStore
	Projects ProjectLookup
}

// Applies reports whether projectID's tree settings may be merged.
func (g *ProjectSurfaceGate) Applies(ctx context.Context, projectID string) bool {
	if g == nil || g.Surfaces == nil || g.Projects == nil || g.Surface == "" {
		return false
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return false
	}
	p, err := g.Projects.Get(ctx, projectID)
	if err != nil || p == nil {
		return false
	}
	return g.Surfaces.Applies(g.Surface, *p)
}

// Dir returns projectDir when the project's tree settings apply, "" otherwise.
// Stores keyed by directory take this in place of a raw workspace path.
func (g *ProjectSurfaceGate) Dir(ctx context.Context, projectID, projectDir string) string {
	if !g.Applies(ctx, projectID) {
		return ""
	}
	return projectDir
}

// AppliesPath is PathApplies for callers that leave the surface out while the
// projects can't be read.
func (g *ProjectSurfaceGate) AppliesPath(ctx context.Context, rootPath string) bool {
	applies, err := g.PathApplies(ctx, rootPath)
	return err == nil && applies
}

// PathApplies resolves a path through its most specific project root. An error
// says that the projects can't be read.
func (g *ProjectSurfaceGate) PathApplies(ctx context.Context, rootPath string) (bool, error) {
	if g == nil || g.Surfaces == nil || g.Projects == nil || g.Surface == "" {
		return false, nil
	}
	rootPath = strings.TrimSpace(rootPath)
	if rootPath == "" {
		return false, nil
	}
	target := pathgrant.Canonical(rootPath)
	if target == "" {
		return false, nil
	}
	projects, err := g.Projects.List(ctx)
	if err != nil {
		return false, err
	}
	containingProject, ok := projectForPath(projects, target)
	if !ok {
		return false, nil
	}
	return g.Surfaces.Applies(g.Surface, containingProject), nil
}

// projectForPath returns the project with the most specific containing root.
func projectForPath(projects []project.Project, target string) (project.Project, bool) {
	best := -1
	var containingProject project.Project
	tied := false
	for _, p := range projects {
		match := -1
		for _, root := range p.Roots {
			dir := pathgrant.Canonical(root.Path)
			if dir == "" {
				continue
			}
			if !pathgrant.Covers(pathgrant.Path{Path: dir, Access: pathgrant.AccessRead, Tree: true}, target, pathgrant.AccessRead) {
				continue
			}
			// Both roots contain target, so the longer string is the deeper directory.
			if len(dir) > match {
				match = len(dir)
			}
		}
		if match < 0 {
			continue
		}
		switch {
		case match > best:
			best, containingProject, tied = match, p, false
		case match == best:
			tied = true
		}
	}
	if best < 0 || tied {
		return project.Project{}, false
	}
	return containingProject, true
}

// FilterPaths keeps only root paths whose project has this surface applying.
func (g *ProjectSurfaceGate) FilterPaths(ctx context.Context, rootPaths []string) []string {
	if len(rootPaths) == 0 {
		return nil
	}
	out := make([]string, 0, len(rootPaths))
	for _, p := range rootPaths {
		if g.AppliesPath(ctx, p) {
			out = append(out, p)
		}
	}
	return out
}
