package api

import (
	"context"

	"github.com/lycaon/lycaon/internal/api/projectadmin"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
)

// registerWatchAttachments answers the process watch registry from this host's
// project registry, so a caller holding a detached root opens no watch on it.
func registerWatchAttachments(projects project.Registry) func() {
	return repochange.SetAttachments(func(ctx context.Context, root string) (bool, error) {
		list, err := projects.List(ctx)
		if err != nil {
			return false, err
		}
		return project.HasPath(list, root) || projectadmin.StatusWatchRootAttached(list, root), nil
	})
}
