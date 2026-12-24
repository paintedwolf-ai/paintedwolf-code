package settings

import (
	"context"
	"log/slog"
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

// Applies reports whether projectID's tree settings may be merged. An error
// means that is unknown, so the caller must not act as if there were none.
func (g *ProjectSurfaceGate) Applies(ctx context.Context, projectID string) (bool, error) {
	if g == nil || g.Surfaces == nil || g.Projects == nil || g.Surface == "" {
		return false, nil
	}
	p, found, err := project.Read(ctx, g.Projects, projectID)
	if err != nil || !found {
		return false, err
	}
	return g.Surfaces.Applies(g.Surface, *p)
}

// Dir returns projectDir when the project's tree settings apply, "" otherwise.
// Stores keyed by directory take this in place of a raw workspace path.
func (g *ProjectSurfaceGate) Dir(ctx context.Context, projectID, projectDir string) (string, error) {
	applies, err := g.Applies(ctx, projectID)
	if err != nil || !applies {
		return "", err
	}
	return projectDir, nil
}

// AppliesPath resolves a path through its most specific project root. What a
// project brings is withheld while trust in it cannot be read.
func (g *ProjectSurfaceGate) AppliesPath(ctx context.Context, rootPath string) bool {
	if g == nil || g.Surfaces == nil || g.Projects == nil || g.Surface == "" {
		return false
	}
	rootPath = strings.TrimSpace(rootPath)
	if rootPath == "" {
		return false
	}
	target := pathgrant.Canonical(rootPath)
	if target == "" {
		return false
	}
	projects, err := g.Projects.List(ctx)
	if err != nil {
		slog.WarnContext(ctx, "project settings withheld", "surface", g.Surface, "error", err)
		return false
	}
	containingProject, ok := projectForPath(projects, target)
	if !ok {
		return false
	}
	applies, err := g.Surfaces.Applies(g.Surface, containingProject)
	if err != nil {
		slog.WarnContext(ctx, "project settings withheld", "surface", g.Surface, "error", err)
	}
	return applies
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
