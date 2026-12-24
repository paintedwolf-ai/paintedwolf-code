package recordrelations

import "context"

type followerKey struct{}

// WithFollower lets follow see each native path a reader is about to read, so
// that a later change to it can be noticed.
func WithFollower(ctx context.Context, follow func(path string) error) context.Context {
	return context.WithValue(ctx, followerKey{}, follow)
}

// Follow announces path before a reader reads it. A missing path is an error
// that wraps fs.ErrNotExist. Without a follower nothing happens.
func Follow(ctx context.Context, path string) error {
	if follow, ok := ctx.Value(followerKey{}).(func(string) error); ok {
		return follow(path)
	}
	return nil
}
