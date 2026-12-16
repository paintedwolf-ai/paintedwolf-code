package repochangetest

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
)

type publicationMark struct{}

// Publish delivers ev through the shared publication path to every observer
// registered now and returns the normalized event.
func Publish(t testing.TB, ev repochange.Event) repochange.Event {
	t.Helper()
	mark := new(int)
	ctx := context.WithValue(t.Context(), publicationMark{}, mark)
	var got repochange.Event
	stop := repochange.RegisterObserver(func(ctx context.Context, ev repochange.Event) {
		if ctx.Value(publicationMark{}) == mark {
			got = ev
		}
	})
	defer stop()
	repochange.Notify(ctx, ev)
	if got.WorktreeEpoch == 0 {
		t.Fatalf("publication for %s was not delivered", ev.ProjectDir)
	}
	return got
}

// Touch publishes an unspecified working-tree change under root.
func Touch(t testing.TB, root string) repochange.Event {
	t.Helper()
	return Publish(t, repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged})
}
