package security

import (
	"context"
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

var sweptEvidence = secretmatch.Remembered{Secret: sweptValue, Name: "token"}

func learnSweptValue(b *Runtime) { b.Harvest.Remember("root-1", sweptEvidence) }

// startHeldSweep stores a value in plaintext, starts a sweep that would remove it, and holds the
// sweep before its first rewrite until release closes or its context ends.
func startHeldSweep(t *testing.T, start func(*Runtime), release <-chan struct{}, ended *atomic.Bool) (*Runtime, func() string) {
	t.Helper()
	b, matcher, store, _ := managedScreeningFixture(t)
	testutil.FailErr(t, "append plaintext", store.Transcript.AppendMessages(t.Context(), "root-1",
		wire.Message{ID: "old-tool", Role: wire.MessageRoleTool, Content: "token=" + sweptValue}))
	mgr := session.NewHost(store, session.Models{Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	b.BindTranscript(matcher, mgr.Runner.Transcript)
	entered := make(chan struct{}, 1)
	mgr.Runner.Transcript.SetSweepEvidence(func(ctx context.Context, _, _ string) ([]secretmatch.Remembered, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
			ended.Store(true)
		}
		return []secretmatch.Remembered{sweptEvidence}, ctx.Err()
	})
	start(b)
	testutil.Receive(t, "the sweep starts", entered)
	return b, func() string {
		message, err := store.Transcript.GetMessage(t.Context(), "root-1", "old-tool")
		testutil.FailErr(t, "read stored message", err)
		return message.Content
	}
}

func TestCloseLetsASweepForALearnedValueFinish(t *testing.T) {
	for name, start := range map[string]func(*Runtime){
		"learned": learnSweptValue,
		// The running sweep also covers the value learned while it runs.
		"learned during a repeatable sweep": func(b *Runtime) { b.Harvest.Invalidate("root-1"); learnSweptValue(b) },
	} {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			b, stored := startHeldSweep(t, start, release, &atomic.Bool{})
			b.CloseSweeps(waitedContext{Context: t.Context(), waited: sync.OnceFunc(func() { close(release) })})
			if strings.Contains(stored(), sweptValue) {
				t.Fatal("closing left the secret in the stored message")
			}
		})
	}
}

func TestCloseCancelsAndJoinsASweepThatMayNotGoOn(t *testing.T) {
	spent, stop := context.WithCancel(t.Context())
	stop()
	for name, tc := range map[string]struct {
		start func(*Runtime)
		given context.Context
	}{
		"the next start repeats it":    {func(b *Runtime) { b.Harvest.Invalidate("root-1") }, t.Context()},
		"the release has no time left": {learnSweptValue, spent},
	} {
		t.Run(name, func(t *testing.T) {
			var ended atomic.Bool
			b, stored := startHeldSweep(t, tc.start, nil, &ended)
			b.CloseSweeps(tc.given)
			if !ended.Load() {
				t.Fatal("the sweep was still running after the close")
			}
			if !strings.Contains(stored(), sweptValue) {
				t.Fatal("the cancelled sweep still wrote a message")
			}
		})
	}
}
