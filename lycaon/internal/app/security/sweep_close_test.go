package security

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// waitedContext reports when somebody first waits on it.
type waitedContext struct {
	context.Context
	waited func()
}

func (c waitedContext) Done() <-chan struct{} {
	c.waited()
	return c.Context.Done()
}

const sweptValue = "orchard-close-secret-5c17"

// startHeldSweep stores a value in plaintext, starts the sweep that removes it, and holds the
// sweep before its first rewrite until release closes or its context ends.
func startHeldSweep(t *testing.T, release <-chan struct{}, ended *atomic.Bool) (*Runtime, func() string) {
	t.Helper()
	b, matcher, store, _ := managedScreeningFixture(t)
	testutil.FailErr(t, "append plaintext", store.Transcript.AppendMessages(t.Context(), "root-1",
		wire.Message{ID: "old-tool", Role: wire.MessageRoleTool, Content: "token=" + sweptValue}))
	mgr := session.NewHost(store, session.Models{Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	b.BindTranscript(matcher, mgr.Runner.Transcript)
	evidence := secretmatch.Remembered{Secret: sweptValue, Name: "token"}
	entered := make(chan struct{}, 1)
	mgr.Runner.Transcript.SetSweepEvidence(func(ctx context.Context, _, _ string) ([]secretmatch.Remembered, error) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			ended.Store(true)
		}
		return []secretmatch.Remembered{evidence}, ctx.Err()
	})
	b.Harvest.Remember("root-1", evidence)
	testutil.Receive(t, "the sweep starts", entered)
	return b, func() string {
		message, err := store.Transcript.GetMessage(t.Context(), "root-1", "old-tool")
		testutil.FailErr(t, "read stored message", err)
		return message.Content
	}
}

func TestCloseLetsARunningSweepRemoveTheSecret(t *testing.T) {
	release := make(chan struct{})
	b, stored := startHeldSweep(t, release, &atomic.Bool{})
	testutil.FailErr(t, "close sweeps", b.CloseSweeps(waitedContext{Context: t.Context(), waited: sync.OnceFunc(func() { close(release) })}))
	if strings.Contains(stored(), sweptValue) {
		t.Fatal("closing left the secret in the stored message")
	}
}

func TestCloseCancelsASweepWhenItsCallerStopsWaiting(t *testing.T) {
	var ended atomic.Bool
	b, stored := startHeldSweep(t, nil, &ended)
	given, stop := context.WithCancel(t.Context())
	stop()
	if err := b.CloseSweeps(given); !errors.Is(err, context.Canceled) {
		t.Fatalf("close with an ended context = %v, want context.Canceled", err)
	}
	testutil.FailErr(t, "close sweeps again", b.CloseSweeps(t.Context()))
	if !ended.Load() {
		t.Fatal("the sweep was still running after the close")
	}
	if !strings.Contains(stored(), sweptValue) {
		t.Fatal("the cancelled sweep still wrote a message")
	}
}
