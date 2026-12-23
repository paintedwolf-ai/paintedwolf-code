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
		if err != nil {
			return false, err
		}
		for i := range list {
			for _, attached := range list[i].Roots {
				if project.SamePath(attached.Path, root) {
					return true, nil
				}
			}
		}
		return false, nil
	})
}
