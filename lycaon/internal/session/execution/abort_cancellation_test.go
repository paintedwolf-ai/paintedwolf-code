package execution

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromptCancelPropagatesAbort(t *testing.T) {
	ctx := context.Background()
	parent, cancel := context.WithCancel(ctx)
	defer cancel()

	lifetime := &Lifetime{}
	promptCtx, err := lifetime.Attach(parent, "sess-1")
	testutil.FailErr(t, "attach", err)
	done := make(chan error, 1)
	go func() {
		<-promptCtx.Done()
		done <- promptCtx.Err()
	}()

	lifetime.Cancel("sess-1")
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

type unreadableSessions struct{ err error }

func (s unreadableSessions) Get(context.Context, string) (*api.Session, error) { return nil, s.err }

// A turn that cannot tell whether its chat is stopping says so and leaves
// nothing registered.
func TestATurnDoesNotBeginDuringAnUnreadStop(t *testing.T) {
	unread := errors.New("store unavailable")
	gate := lifecycle.New(unreadableSessions{err: unread})
	gate.Begin("chat")
	lifetime := NewLifetime(gate)
	if _, err := lifetime.Attach(t.Context(), "worker"); !errors.Is(err, unread) {
		t.Fatalf("attach during an unread stop: %v", err)
	}
	if lifetime.Running("worker") {
		t.Fatal("a turn that did not begin counts as running")
	}
}
