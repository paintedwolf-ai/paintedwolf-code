package extpacks

import "context"

// AcquireCacheMutationLock serializes package-cache writes across processes.
func AcquireCacheMutationLock(ctx context.Context) (func(), error) {
	root, err := CacheRoot()
	if err != nil {
		return nil, err
	}
	return lockExtensionPath(ctx, root)
}
