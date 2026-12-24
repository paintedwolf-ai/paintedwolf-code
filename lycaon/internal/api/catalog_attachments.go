package api

import (
	"context"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
)

// registerWatchAttachments answers the process watch registry from this host's
// project registry, so a caller holding a detached root opens no watch on it.
func registerWatchAttachments(projects project.Registry) func() {
	return repochange.SetAttachments(func(ctx context.Context, root string) (bool, error) {
		list, err := projects.List(ctx)
		return project.PathAttached(list, root), err
	})
}
