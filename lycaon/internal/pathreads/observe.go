package pathreads

import (
	"context"

	"github.com/lycaon/lycaon/internal/fspath"
)

type observerKey struct{}

// WithObserver lets observe see each path before a program reads it. Several
// goroutines may call it at once.
func WithObserver(ctx context.Context, observe func(Kind, string)) context.Context {
	return context.WithValue(ctx, observerKey{}, Observer(observe))
}

// Observer sees the paths a program reads. Nil sees nothing.
type Observer func(Kind, string)

// From returns the observer of ctx, or nil.
func From(ctx context.Context) Observer {
	observe, _ := ctx.Value(observerKey{}).(Observer)
	return observe
}

// Entry reports the file or folder an absolute path names, whether or not it
// exists, and every link that leads to it.
func (o Observer) Entry(path string) { o.report(Entry, path) }

// Listing reports the names in the folder an absolute path names, and every
// link that leads to it.
func (o Observer) Listing(path string) { o.report(Listing, path) }

// Child reports one entry of a folder by the folder's physical address.
func (o Observer) Child(path string) {
	if o != nil {
		o(Entry, path)
	}
}

func (o Observer) report(kind Kind, path string) {
	if o == nil {
		return
	}
	target, err := fspath.FollowLinks(path, func(link string) { o(Entry, link) })
	if err != nil {
		o(Unknown, path)
		return
	}
	o(kind, target)
}
