package worker

import (
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

// authorizedPromoteGitDirs maps each registered promotion root ID to its exact verified
// linked-worktree Git metadata directories (worktree gitdir and shared commondir).
// Only roots whose .git gitlink is structurally proven by privategit.LinkedWorktreeGitDirs
// are authorized, and each authorization is scoped strictly to its own root ID so one root
// cannot authorize another root's metadata or widen prefix matches.
func authorizedPromoteGitDirs(task *api.WorkerTask, roots []projectroot.RootRef) map[string]checkpoint.AuthorizedGitDir {
	type rootTarget struct {
		id   string
		path string
	}
	var targets []rootTarget
	hasPrimary := false
	for _, r := range roots {
		if r.Outside {
			continue
		}
		if r.IsPrimary {
			hasPrimary = true
		}
		id := strings.TrimSpace(r.ID)
		p := strings.TrimSpace(r.Path)
		if id != "" && p != "" {
			targets = append(targets, rootTarget{id: id, path: p})
		}
	}
	if !hasPrimary && task != nil {
		id := strings.TrimSpace(task.WorkspaceRootID)
		p := strings.TrimSpace(task.WorkspacePath)
		if id != "" && p != "" {
			targets = append(targets, rootTarget{id: id, path: p})
		}
	}
	var allowed map[string]checkpoint.AuthorizedGitDir
	for _, t := range targets {
		if gitDir, commonDir, ok := privategit.LinkedWorktreeGitDirs(t.path); ok {
			if allowed == nil {
				allowed = make(map[string]checkpoint.AuthorizedGitDir, len(targets))
			}
			allowed[t.id] = checkpoint.AuthorizedGitDir{
				GitDir:    gitDir,
				CommonDir: commonDir,
			}
		}
	}
	return allowed
}
