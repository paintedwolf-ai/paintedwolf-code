package sourceapi

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// keptFiles settles notes whose folder was away when the engine started, and
// returns the files kept in p. Each project addresses the files outside every
// root, so each returns the ones kept there.
func (s *Workspace) keptFiles(ctx context.Context, p *project.Project) ([]wire.KeptSourceFile, error) {
	kept, err := fseffect.SettleStaged(enginepaths.StagedNotesUnder(s.DataDir))
	if len(kept) == 0 {
		return nil, err
	}
	projects, listErr := s.ProjectRegistry.List(ctx)
	if listErr != nil {
		return nil, listErr
	}
	worktrees := enginepaths.ProjectWorktreeDir(enginepaths.SessionWorktreesRootUnder(s.DataDir), project.PrimaryRootPath(p))
	mine := []fspath.RootMatcher{fspath.NewRootMatcher(worktrees)}
	for _, root := range p.Roots {
		mine = append(mine, fspath.NewRootMatcher(root.Path))
	}
	others := []fspath.RootMatcher{fspath.NewRootMatcher(s.DataDir)}
	for _, other := range projects {
		for _, root := range other.Roots {
			others = append(others, fspath.NewRootMatcher(root.Path))
		}
	}
	var out []wire.KeptSourceFile
	for _, file := range kept {
		if within(mine, file.Path) || !within(others, file.Path) {
			out = append(out, wire.KeptSourceFile{Path: file.Path, TargetPath: file.Target})
		}
	}
	return out, err
}

func within(roots []fspath.RootMatcher, path string) bool {
	canonical := fspath.CanonicalPath(path)
	return slices.ContainsFunc(roots, func(root fspath.RootMatcher) bool { return root.Contains(path, canonical) })
}
