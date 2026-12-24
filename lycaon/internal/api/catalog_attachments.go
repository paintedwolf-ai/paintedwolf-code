package api

import (
	"context"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
)

// registerCatalogAttachments answers the source catalog from this host's
// registry, so a catalog caller holding a detached root opens no watch on it.
func registerCatalogAttachments(projects project.Registry) func() {
	return sourcecatalog.Process().Trees.SetAttachments(func(ctx context.Context, root string) (bool, error) {
		return project.RootAttached(ctx, projects, root)
	})
}
