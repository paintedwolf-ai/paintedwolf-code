package toolhost_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/briefing"
	"github.com/lycaon/lycaon/internal/briefingstore"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolapproval"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type memCause struct {
	read briefing.CausalRead
	refs chan briefing.ActionRef
	hold func(context.Context)
}

func (m memCause) ReadActionCause(ctx context.Context, ref briefing.ActionRef) (briefing.CausalRead, error) {
	if m.refs != nil {
		m.refs <- ref
	}
	if m.hold != nil {
		m.hold(ctx)
	}
	return m.read, nil
}

type memWorkers struct{ task *api.WorkerTask }

func (m memWorkers) Get(string) (*api.WorkerTask, bool) { return m.task, m.task != nil }

type memProgress struct{ rows []progress.Row }

func (m memProgress) Snapshot(_ context.Context, _ string) (progress.Snapshot, error) {
	return progress.Snapshot{Rows: m.rows}, nil
}

type rootID struct{}

func (rootID) RootSessionID(_ context.Context, sessionID string) string { return sessionID }

type scriptedGenerator struct {
	mu          sync.Mutex
	out         string
	invocations []briefing.Invocation
}

func (g *scriptedGenerator) Generate(_ context.Context, invocation briefing.Invocation) (string, string, string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.invocations = append(g.invocations, invocation)
	return g.out, "", "", nil
}

func (g *scriptedGenerator) calls() []briefing.Invocation {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]briefing.Invocation(nil), g.invocations...)
}

// checkpointEvent is a patch (text) or a clear (empty).
type checkpointEvent struct{ text string }

type patchCapture struct {
	events   chan checkpointEvent
	patchErr error
	resolved bool
}

func newPatchCapture() *patchCapture { return &patchCapture{events: make(chan checkpointEvent, 4)} }

func (p *patchCapture) next(t *testing.T) checkpointEvent {
	t.Helper()
	var expired <-chan time.Time
	if deadline, ok := t.Deadline(); ok {
		expired = time.After(time.Until(deadline) - 5*time.Second)
	}
	select {
	case event := <-p.events:
		return event
	case <-expired:
		t.Fatal("checkpoint was never patched or cleared")
		return checkpointEvent{}
	}
}

func (p *patchCapture) PatchPendingToolApprovalAIRationale(_ context.Context, _, text, _ string) (bool, error) {
	p.events <- checkpointEvent{text: text}
	return !p.resolved && p.patchErr == nil, p.patchErr
}
func (p *patchCapture) ClearPendingToolApprovalAIRationale(context.Context, string) error {
	p.events <- checkpointEvent{}
	return nil
}
func (p *patchCapture) RequestCheckpoint(context.Context, hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	return nil, nil
}
func (p *patchCapture) PollCheckpoint(context.Context, string) (*hitl.CheckpointResponse, error) {
	return nil, nil
}
func (p *patchCapture) ResolveCheckpoint(context.Context, string, string, api.CheckpointKind, *hitl.DecisionResult, *hitl.ContentApplyResolve) (*hitl.CheckpointResponse, error) {
	return nil, nil
}
func (p *patchCapture) ListPending(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}
func (p *patchCapture) ListPendingForParent(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}
func (p *patchCapture) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}
func (p *patchCapture) OldestPendingCheckpoints(context.Context) (map[string]time.Time, error) {
	return nil, nil
}
func (p *patchCapture) PatchPendingToolApprovalJoined(context.Context, string, int, []string, string, string) error {
	return nil
}
func (p *patchCapture) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

type pinLog struct{ pins chan string }

func (p pinLog) PinCheckpoint(_ context.Context, projectID, checkpointID, recordID string) error {
	p.pins <- projectID + "/" + checkpointID + "/" + recordID
	return nil
}

type harness struct {
	scheduler *briefing.Scheduler
	caps      *patchCapture
	pins      pinLog
	deps      toolhost.ApprovalRationaleDeps
}

// newHarness runs the attacher on a real engine and store, as the host does.
func newHarness(t *testing.T, generator briefing.Generator) harness {
	t.Helper()
	database := testdbfixture.Open(t, "approval-rationale.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	scheduler := briefing.NewScheduler(context.Background())
	t.Cleanup(func() { scheduler.Stop(); scheduler.Wait(context.Background()) })
	router := briefing.NewRouter()
	h := harness{scheduler: scheduler, caps: newPatchCapture(), pins: pinLog{pins: make(chan string, 4)}}
	h.deps = toolhost.ApprovalRationaleDeps{
		Cause: memCause{read: cause()}, Engine: briefing.NewEngine(scheduler, briefingstore.NewStore(database, t.TempDir()), generator, router, nil),
		Scheduler: scheduler,
		Router:    router, Pins: h.pins, Checkpoints: h.caps,
	}
	return h
}

func attachRequest(checkpointID string) toolapproval.AIRationaleAttachRequest {
	return toolapproval.AIRationaleAttachRequest{
		CheckpointID: checkpointID,
		ToolContext:  tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: testdbseed.DefaultProjectID, SessionID: "s1", WorkerJobID: "job-1", ToolCallID: "tc1"}},
		Tool:         "command", Args: map[string]any{"command": "git push"},
		Explanation: &hitl.ApprovalExplanation{What: "SUPPLIED_WHAT", Who: "SUPPLIED_WHO", IfWrong: "SUPPLIED_IF_WRONG"},
	}
}

func cause() briefing.CausalRead {
	return briefing.CausalRead{Found: true, OutputID: "out", Prose: "SUPPLIED_PROSE", IntentID: "u1", Intent: "SUPPLIED_INTENT",
		Reasoning: briefing.ReasoningRead{Present: true, TextChars: 18, Tail: "SUPPLIED_REASONING"}, CallsInOutput: 1,
		Results: []briefing.ResultExcerpt{{Tool: "read", Outcome: "success", Content: "SUPPLIED_RESULT"}}}
}

// settledPin returns the pin, if any, once the generation job has finished.
func (h harness) settledPin() string {
	h.scheduler.Wait(context.Background())
	select {
	case pin := <-h.pins.pins:
		return pin
	default:
		return ""
	}
}

func TestApprovalRationalePatchesOneSentenceFromLiveEvidence(t *testing.T) {
	refs := make(chan briefing.ActionRef, 1)
	generator := &scriptedGenerator{out: "Pushes the branch the user asked to ship. This advances the goal."}
	h := newHarness(t, generator)
	h.deps.Cause = memCause{read: cause(), refs: refs}
	h.deps.Workers, h.deps.Progress, h.deps.Root = memWorkers{task: &api.WorkerTask{Brief: "SUPPLIED_BRIEF"}}, memProgress{rows: []progress.Row{{ID: "p1", State: progress.ProgressStatePending, Label: "SUPPLIED_STEP"}}}, rootID{}
	toolhost.NewApprovalRationaleAttacher(h.deps).AttachAsync(context.Background(), attachRequest("chk"))
	if got := h.caps.next(t).text; got != "Pushes the branch the user asked to ship." {
		t.Fatalf("patched %q", got)
	}
	if pin := h.settledPin(); !strings.HasPrefix(pin, testdbseed.DefaultProjectID+"/chk/") || len(pin) == len(testdbseed.DefaultProjectID+"/chk/") {
		t.Fatalf("applied rationale was not pinned with its record: %q", pin)
	}
	if ref := <-refs; ref != (briefing.ActionRef{SessionID: "s1", WorkerJobID: "job-1", ToolCallID: "tc1"}) {
		t.Fatalf("read anchored on %+v", ref)
	}
	calls := generator.calls()
	if len(calls) != 1 || !calls[0].Requested || calls[0].Purpose != toolhost.ApprovalProfileID {
		t.Fatalf("invocations %+v", calls)
	}
	for _, supplied := range []string{"SUPPLIED_INTENT", "SUPPLIED_PROSE", "SUPPLIED_REASONING", "SUPPLIED_RESULT", "SUPPLIED_BRIEF", "SUPPLIED_STEP", "SUPPLIED_WHAT", "git push"} {
		if !strings.Contains(calls[0].Prompt.User, supplied) {
			t.Fatalf("prompt lost %s", supplied)
		}
	}
}

func TestApprovalRationaleReusesStoredResultForEqualEvidence(t *testing.T) {
	generator := &scriptedGenerator{out: "Pushes the branch."}
	h := newHarness(t, generator)
	attacher := toolhost.NewApprovalRationaleAttacher(h.deps)
	attacher.AttachAsync(context.Background(), attachRequest("first"))
	first := h.caps.next(t).text
	attacher.AttachAsync(context.Background(), attachRequest("second"))
	if second := h.caps.next(t).text; second != first || len(generator.calls()) != 1 {
		t.Fatalf("equal evidence cost another call: %q then %q, %d calls", first, second, len(generator.calls()))
	}
}

func TestApprovalRationaleOnASettledCardIsNotPinned(t *testing.T) {
	h := newHarness(t, &scriptedGenerator{out: "Pushes the branch."})
	h.caps.resolved = true
	toolhost.NewApprovalRationaleAttacher(h.deps).AttachAsync(context.Background(), attachRequest("chk"))
	h.caps.next(t)
	if pin := h.settledPin(); pin != "" {
		t.Fatalf("a card that never showed the sentence pinned it: %s", pin)
	}
}

func TestApprovalRationaleClearsTheSlotWhenOutputIsUnusable(t *testing.T) {
	h := newHarness(t, &scriptedGenerator{out: "  **  "})
	toolhost.NewApprovalRationaleAttacher(h.deps).AttachAsync(context.Background(), attachRequest("chk"))
	if event := h.caps.next(t); event.text != "" {
		t.Fatalf("unusable output patched %q", event.text)
	}
}

func TestApprovalRationaleClearsTheSlotWhenItsAttemptIsCooling(t *testing.T) {
	generator := &scriptedGenerator{out: "  **  "}
	h := newHarness(t, generator)
	attacher := toolhost.NewApprovalRationaleAttacher(h.deps)
	attacher.AttachAsync(t.Context(), attachRequest("chk"))
	if event := h.caps.next(t); event.text != "" {
		t.Fatalf("unusable output patched %q", event.text)
	}
	h.scheduler.Wait(t.Context())
	calls := len(generator.calls())
	attacher.AttachAsync(t.Context(), attachRequest("chk"))
	if event := h.caps.next(t); event.text != "" || len(generator.calls()) != calls {
		t.Fatalf("a cooling attempt answered %+v after %d calls, want a clear without a call", event, len(generator.calls()))
	}
}

func TestApprovalRationaleClearsTheSlotWhenTheCardRefusesTheSentence(t *testing.T) {
	h := newHarness(t, &scriptedGenerator{out: "Pushes the reviewed commit."})
	h.caps.patchErr = context.Canceled
	toolhost.NewApprovalRationaleAttacher(h.deps).AttachAsync(t.Context(), attachRequest("chk"))
	if event := h.caps.next(t); event.text == "" {
		t.Fatal("the sentence was never offered to the card")
	}
	if event := h.caps.next(t); event.text != "" {
		t.Fatalf("the card was patched again instead of cleared: %q", event.text)
	}
}

func TestApprovalRationaleDisabledClearsWithoutACall(t *testing.T) {
	generator := &scriptedGenerator{out: "Unused."}
	h := newHarness(t, generator)
	h.deps.EnabledFn = func() bool { return false }
	attacher := toolhost.NewApprovalRationaleAttacher(h.deps)
	if attacher.Enabled() {
		t.Fatal("Enabled ignored the setting")
	}
	attacher.AttachAsync(context.Background(), attachRequest("chk"))
	if event := h.caps.next(t); event.text != "" {
		t.Fatalf("disabled attacher explained the card: %q", event.text)
	}
	if len(generator.calls()) != 0 {
		t.Fatal("disabled attacher called the model")
	}
}

func TestApprovalRationaleNeedsTheEngine(t *testing.T) {
	if toolhost.NewApprovalRationaleAttacher(toolhost.ApprovalRationaleDeps{Cause: memCause{}, Checkpoints: newPatchCapture()}) != nil {
		t.Fatal("an attacher without an engine reserves slots it cannot fill")
	}
}

func TestStoppingBriefingsEndsAnApprovalEvidenceRead(t *testing.T) {
	generator := &scriptedGenerator{out: "Unused."}
	h := newHarness(t, generator)
	entered := make(chan struct{}, 1)
	var ended atomic.Bool
	h.deps.Cause = memCause{read: cause(), hold: func(ctx context.Context) {
		entered <- struct{}{}
		<-ctx.Done()
		ended.Store(true)
	}}
	attacher := toolhost.NewApprovalRationaleAttacher(h.deps)
	attacher.AttachAsync(t.Context(), attachRequest("chk"))
	testutil.Receive(t, "the evidence read starts", entered)
	h.scheduler.Stop()
	h.scheduler.Wait(t.Context())
	if !ended.Load() {
		t.Fatal("the evidence read was still running when the briefings had stopped")
	}
	if event := h.caps.next(t); event.text != "" {
		t.Fatalf("a stopped read explained the card: %q", event.text)
	}
	attacher.AttachAsync(t.Context(), attachRequest("later"))
	if event := h.caps.next(t); event.text != "" || len(generator.calls()) != 0 {
		t.Fatalf("a card raised after the stop kept its slot: %+v", event)
	}
}
