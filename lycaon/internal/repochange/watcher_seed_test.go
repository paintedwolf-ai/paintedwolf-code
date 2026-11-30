package repochange

import "context"

// Seed starts a fixture watch before adding catalog-discovered directories.
func (r *watcherRegistry) Seed(ctx context.Context, root string, directories []WatchDirectory) {
	r.Ensure(ctx, root)
	r.SeedExisting(ctx, root, directories)
}
