package loopwake

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

type guidanceCapture struct {
	prompts.PromptTemplateEngine
	digest   string
	decision bool
}

func (c *guidanceCapture) RenderKick(_ context.Context, _ prompts.Reader, id string, data map[string]any) (string, error) {
	c.digest, _ = data["worker_digest"].(string)
	_, c.decision = data["last_worker_decision_request"]
	// Like the catalog template, emit the part boundary when the kick asks for it.
	boundary, _ := data["split_parts"].(string)
	return id + boundary + c.digest, nil
}

type guidanceFixture struct {
	*queuedWaitFixture
	kicks    kick.KickEngine
	registry *anchor.Registry
	capture  guidanceCapture
	reader   prompts.Reader
}

func newGuidanceFixture(t *testing.T) *guidanceFixture {
	t.Helper()
	registry, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load guidance", err)
	f := &guidanceFixture{queuedWaitFixture: newQueuedWaitFixture(t), registry: registry, reader: declaredRequestReader(t)}
	f.kicks.SetPromptEngine(&f.capture)
	bus := anchor.NewBus(&f.kicks)
	bus.SetSessions(testutil.ChatSession)
	bus.SetRegistry(registry)
	f.deps.QueueInform = bus.Emit
	f.deps.ParentWorkerReading = idleParentReading
	f.loop.SetDeps(f.deps)
	finish := f.loop.Admission.BeginPromptExecution(t.Context(), "session")
	t.Cleanup(func() { f.drain(t, finish) })
	return f
}

func TestPhaseWakePreservesDistinctGuidance(t *testing.T) {
	f := newGuidanceFixture(t)
	for _, inform := range []anchor.ID{anchor.FeedbackReceived, anchor.GateBlocked, anchor.FeedbackReceived} {
		f.loop.Nudges.Nudge(t.Context(), "session", anchor.PhaseAdvanced, inform, "", anchor.Envelope{})
	}
	want := []string{f.registry.InformRender(anchor.FeedbackReceived), f.registry.InformRender(anchor.GateBlocked)}
	if ids := f.kicks.PendingKickIDsUnless("session", nil); !slices.Equal(ids, want) {
		t.Fatalf("phase guidance %v want %v", ids, want)
	}
}
