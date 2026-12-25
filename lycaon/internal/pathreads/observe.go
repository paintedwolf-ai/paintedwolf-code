package pathreads

import (
	"context"
	"errors"
	"io/fs"
	"syscall"

	"github.com/lycaon/lycaon/internal/fspath"
)

// Observer sees each path before it is read. An error other than a missing
// path refuses the read. Nil sees nothing. Several goroutines may call one.
type Observer func(Kind, string) error

type observerKey struct{}

// WithObserver lets observe see every path read under ctx.
func WithObserver(ctx context.Context, observe Observer) context.Context {
	return context.WithValue(ctx, observerKey{}, observe)
}

// From returns the observer of ctx, or nil.
func From(ctx context.Context) Observer {
	observe, _ := ctx.Value(observerKey{}).(Observer)
	return observe
}

// Exact reports a path without looking for links on the way to it. What the
// observer says of a missing path is returned too, so that a reader can tell
// whether the path is followed.
func (o Observer) Exact(kind Kind, path string) error {
	if o == nil {
		return nil
	}
	return o(kind, path)
}

// Entry reports the file or folder an absolute path names, whether or not it
// exists, and every link that leads to it. It returns only a refusal.
func (o Observer) Entry(path string) error { return o.report(Entry, path) }

// Listing reports the names in the folder an absolute path names, and every
// link that leads to it. It returns only a refusal.
func (o Observer) Listing(path string) error { return o.report(Listing, path) }

// Child reports one entry of a folder by the folder's physical address. It
// returns only a refusal.
func (o Observer) Child(path string) error { return refusal(o.Exact(Entry, path)) }

// Repository reports that the result depends on the repository's state.
func (o Observer) Repository() { _ = o.Exact(Repository, "") }

// Unfollowed reports that the result depends on something no notice comes for.
func (o Observer) Unfollowed() { _ = o.Exact(Unknown, "") }

func (o Observer) report(kind Kind, path string) error {
	if o == nil {
		return nil
	}
	var refused error
	target, err := fspath.FollowLinks(path, func(link string) {
		refused = errors.Join(refused, refusal(o(Entry, link)))
	})
	if refused != nil {
		return refused
	}
	// Nothing exists below a file until that file becomes a folder.
	if err != nil && !Missing(err) {
		return refusal(o(Unknown, path))
	}
	return refusal(o(kind, target))
}

// Missing reports whether err says only that a path does not exist.
func Missing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func refusal(err error) error {
	if Missing(err) {
		return nil
	}
	return err
}
