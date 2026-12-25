package repochange

import (
	"context"
	"fmt"
	"testing"
)

// The first observer withdraws the second while the event is being delivered,
// on every stream and for every kind of event.
func TestNoEventReachesAWithdrawnObserver(t *testing.T) {
	for _, bus := range []*eventBus{sharedBus, credentialBus} {
		for kind := HeadMoved; kind <= IndexChanged; kind++ {
			t.Run(fmt.Sprintf("%s kind %d", bus.name, kind), func(t *testing.T) {
				root := canonicalDir(t.TempDir())
				var reached []string
				observe := func(name string, during func()) func() {
					return bus.register(func(_ context.Context, event Event) {
						if event.ProjectDir == root {
							reached = append(reached, name)
							during()
						}
					})
				}
				var withdrawSecond func()
				t.Cleanup(observe("first", func() { withdrawSecond() }))
				withdrawSecond = observe("second", func() {})
				t.Cleanup(observe("third", func() {}))
				bus.notify(t.Context(), Event{ProjectDir: root, Kind: kind, Paths: []string{"changed.go"}})
				if got := fmt.Sprint(reached); got != "[first third]" {
					t.Fatalf("reached %s, want first and third", got)
				}
			})
		}
	}
}
