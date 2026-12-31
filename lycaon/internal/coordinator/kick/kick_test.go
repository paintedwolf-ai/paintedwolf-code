package kick

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
)

// stubEngine captures kick renders without reading template files.
type stubEngine struct {
	render     func(name string, data map[string]any) (string, error)
	lastReader prompts.Reader
	lastName   string
	lastData   map[string]any
}

func TestRenderPendingNudgeRetainsKickAcrossRenderFailure(t *testing.T) {
	failed := true
	engine := &stubEngine{render: func(name string, _ map[string]any) (string, error) {
		if failed {
			return "", errors.New("temporary render failure")
		}
		return "rendered:" + name, nil
	}}
	kicks := &KickEngine{}
	kicks.SetPromptEngine(engine)
	kicks.QueueDeferred("s1", "coordinator-gate-blocked")
	if id := kicks.TakePendingKickIDUnless("s1", nil); id != "coordinator-gate-blocked" {
		t.Fatalf("staged id = %q", id)
	}
	if _, _, ok, err := kicks.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)}); ok || err == nil {
		t.Fatalf("failed render = ok %v, err %v", ok, err)
	}
	if id, ok := kicks.PeekPendingKickID("s1"); !ok || id != "coordinator-gate-blocked" {
		t.Fatalf("failed render consumed kick: %q, %v", id, ok)
	}
	failed = false
	text, lease, ok, err := kicks.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)})
	if err != nil || !ok || text != "rendered:coordinator-gate-blocked" {
		t.Fatalf("retry = %q, %v, %v", text, ok, err)
	}
	kicks.AckPendingNudge("s1", lease)
	if _, ok := kicks.PeekPendingKickID("s1"); ok {
		t.Fatal("acknowledged kick remained pending")
	}
}

func TestAckPendingNudgeDoesNotConsumeReplacement(t *testing.T) {
	kicks := &KickEngine{}
	kicks.QueuePendingGuidance("s1", "first", api.ToolFeedback{Code: "kick-1"})
	if id := kicks.TakePendingKickIDUnless("s1", nil); id != api.RepairSignal(api.ToolFeedback{Code: "kick-1"}) {
		t.Fatalf("staged id = %q", id)
	}
	_, lease, ok, err := kicks.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)})
	if err != nil || !ok {
		t.Fatalf("render = ok %v, err %v", ok, err)
	}
	kicks.DropKickID("s1", api.RepairSignal(api.ToolFeedback{Code: "kick-1"}))
	kicks.QueueEager("s1", "kick-2", nil)

	kicks.AckPendingNudge("s1", lease)
	if id, ok := kicks.PeekPendingKickID("s1"); !ok || id != "kick-2" {
		t.Fatalf("replacement consumed as %q,%v", id, ok)
	}
}

func (s *stubEngine) Render(context.Context, string, map[string]any) (string, error) {
	return "", nil
}

func (s *stubEngine) RenderInject(context.Context, string, map[string]any) (string, error) {
	return "", nil
}

func (s *stubEngine) RenderGuidance(context.Context, string, map[string]any) (string, error) {
	return "", nil
}

func (s *stubEngine) RenderKick(_ context.Context, reader prompts.Reader, name string, data map[string]any) (string, error) {
	s.lastReader = reader
	s.lastName = name
	s.lastData = data
	if s.render != nil {
		return s.render(name, data)
	}
	return "rendered:" + name, nil
}

func (s *stubEngine) Register(string, string) error { return nil }

func (s *stubEngine) LoadFromDir(context.Context, string) error { return nil }

func TestFormatKickRelativeAgo(t *testing.T) {
	now := time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		t    time.Time
		want string
	}{
		{"just now", now.Add(-30 * time.Second), "just now"},
		{"minutes", now.Add(-5 * time.Minute), "5m ago"},
		{"hours", now.Add(-3 * time.Hour), "3h ago"},
		{"days", now.Add(-50 * time.Hour), "2d ago"},
		{"future clamps to absolute", now.Add(2 * time.Minute), "2m ago"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatKickRelativeAgo(now, tc.t); got != tc.want {
				t.Errorf("FormatKickRelativeAgo = %q want %q", got, tc.want)
			}
		})
	}
}

func TestKickOptionsPopulateMeta(t *testing.T) {
	completed := time.Date(2026, 6, 14, 11, 0, 0, 0, time.FixedZone("x", 3600))
	var m kickMeta
	opts := []KickOption{
		WithLegCompletedAt(completed),
		WithTopologyOutput("  topo out  "),
		WithWorkerDigest("  digest  "),
		WithScanFinished("  scan-1  ", "  complete  ", "  sast  ", 7),
		WithPromotedPaths([]string{" x.go ", "", "  ", "y.go"}),
	}
	for _, opt := range opts {
		opt(&m)
	}

	if m.completedAt == nil || !m.completedAt.Equal(completed.UTC()) {
		t.Errorf("completedAt = %v want %v (UTC normalized)", m.completedAt, completed.UTC())
	}
	if m.completedAt.Location() != time.UTC {
		t.Errorf("completedAt not normalized to UTC: %v", m.completedAt.Location())
	}
	if m.topologyOutput != "topo out" {
		t.Errorf("topologyOutput = %q want trimmed", m.topologyOutput)
	}
	if m.workerDigest != "digest" {
		t.Errorf("workerDigest = %q want trimmed", m.workerDigest)
	}
	if m.scanID != "scan-1" || m.scanStatus != "complete" || m.scanCategories != "sast" || m.scanFindingsCount != 7 {
		t.Errorf("scan meta = %+v", m)
	}
	wantPaths := []string{"x.go", "y.go"}
	if len(m.promotedPaths) != len(wantPaths) {
		t.Fatalf("promotedPaths = %v want %v (empties skipped, trimmed)", m.promotedPaths, wantPaths)
	}
	for i, p := range wantPaths {
		if m.promotedPaths[i] != p {
			t.Errorf("promotedPaths[%d] = %q want %q", i, m.promotedPaths[i], p)
		}
	}
}

func TestWithLegCompletedAtZeroIsNoop(t *testing.T) {
	var m kickMeta
	WithLegCompletedAt(time.Time{})(&m)
	if m.completedAt != nil {
		t.Errorf("zero time should not set completedAt, got %v", m.completedAt)
	}
}

func TestBuildKickRenderDataPreservesCapturedPromotedPaths(t *testing.T) {
	meta := kickMeta{}
	WithPromotedPaths([]string{"captured.go"})(&meta)
	data := buildKickRenderData(t.Context(), meta, CoordinatorKickRenderContext{PromotedPaths: []string{"live.go"}}, time.Now().UTC())
	paths, ok := data["promoted_paths"].([]string)
	if !ok || len(paths) != 1 || paths[0] != "captured.go" {
		t.Fatalf("promoted paths = %#v, want captured event paths", data["promoted_paths"])
	}
}

func TestNilEngineMethodsAreSafe(t *testing.T) {
	var k *KickEngine
	k.SetPromptEngine(&stubEngine{})
	k.QueuePendingGuidance("s", "t", api.ToolFeedback{Code: "id"})
	k.QueueDeferred("s", "coordinator-gate-blocked")
	k.QueueEager("s", "worker-task-started", nil)
	k.ClearPending("s")
	if id, ok := k.PeekPendingKickID("s"); id != "" || ok {
		t.Errorf("nil PeekPendingKickID = %q,%v", id, ok)
	}
	if id := k.TakePendingKickIDUnless("s", nil); id != "" {
		t.Errorf("nil TakePendingKickIDUnless = %q", id)
	}
	if n, _, ok, _ := k.RenderPendingNudge(t.Context(), "s", CoordinatorKickRenderContext{Reader: kickTestReader(t)}); n != "" || ok {
		t.Errorf("nil RenderPendingNudge = %q,%v", n, ok)
	}
	if cfg := k.config(); cfg.engine != nil {
		t.Errorf("nil config = %+v", cfg)
	}
}

func TestQueuePendingGuidanceWithKickID(t *testing.T) {
	k := &KickEngine{}
	k.QueuePendingGuidance("s1", "  do the thing  ", api.ToolFeedback{Code: "  kick-7  "})

	if id, ok := k.PeekPendingKickID("s1"); !ok || id != api.RepairSignal(api.ToolFeedback{Code: "kick-7"}) {
		t.Fatalf("PeekPendingKickID = %q,%v want the guidance signal", id, ok)
	}
	if id := k.TakePendingKickIDUnless("s1", nil); id != api.RepairSignal(api.ToolFeedback{Code: "kick-7"}) {
		t.Fatalf("TakePendingKickIDUnless = %q want the guidance signal", id)
	}
	if id, ok := k.PeekPendingKickID("s1"); !ok || id != api.RepairSignal(api.ToolFeedback{Code: "kick-7"}) {
		t.Errorf("staged PeekPendingKickID = %q,%v want the guidance signal", id, ok)
	}
	n, _, ok, _ := k.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)})
	if !ok || n != "do the thing" {
		t.Errorf("RenderPendingNudge = %q,%v want trimmed nudge", n, ok)
	}
}

func TestQueuePendingGuidanceRequiresKickID(t *testing.T) {
	k := &KickEngine{}
	k.QueuePendingGuidance("s1", "  bare nudge  ", api.ToolFeedback{Code: "   "})
	if id, ok := k.PeekPendingKickID("s1"); ok || id != "" {
		t.Errorf("id-less nudge queued as %q,%v", id, ok)
	}
	if n, _, ok, _ := k.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)}); ok || n != "" {
		t.Errorf("id-less nudge rendered as %q,%v", n, ok)
	}
}

func TestRenderPendingNudgeDropsStaleBatchSeq(t *testing.T) {
	eng := &stubEngine{}
	k := &KickEngine{}
	k.SetPromptEngine(eng)
	k.QueueDeferred("s1", "coordinator-scheduled", WithBatchSeq(2))
	if id := k.TakePendingKickIDUnless("s1", nil); id != "coordinator-scheduled" {
		t.Fatalf("TakePendingKickIDUnless = %q want %s", id, "coordinator-scheduled")
	}
	if _, _, ok, _ := k.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t), BatchSeq: 3}); ok {
		t.Fatal("stale batch_seq kick should drop at render")
	}
	if eng.lastName != "" {
		t.Fatalf("stale kick should not render, got %q", eng.lastName)
	}
	k.QueueDeferred("s1", "coordinator-scheduled", WithBatchSeq(3))
	if id := k.TakePendingKickIDUnless("s1", nil); id != "coordinator-scheduled" {
		t.Fatalf("TakePendingKickIDUnless = %q", id)
	}
	if _, _, ok, _ := k.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t), BatchSeq: 3}); !ok {
		t.Fatal("live batch_seq kick should render")
	}
}

func TestQueuePendingGuidanceIgnoresBlankInput(t *testing.T) {
	k := &KickEngine{}
	k.QueuePendingGuidance("  ", "text", api.ToolFeedback{Code: "id"})
	k.QueuePendingGuidance("s1", "   ", api.ToolFeedback{Code: "id"})
	if _, _, ok, _ := k.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)}); ok {
		t.Errorf("blank session/text should not queue anything")
	}
}

func TestQueueCoordinatorKickWithoutEngineReturnsRetryableError(t *testing.T) {
	k := &KickEngine{}
	k.QueueDeferred("s1", "coordinator-gate-blocked")
	if id, ok := k.PeekPendingKickID("s1"); !ok || id != "coordinator-gate-blocked" {
		t.Errorf("without engine kick should still queue, got %q,%v", id, ok)
	}
	if id := k.TakePendingKickIDUnless("s1", nil); id != "coordinator-gate-blocked" {
		t.Fatalf("TakePendingKickIDUnless = %q want %s", id, "coordinator-gate-blocked")
	}
	if _, _, ok, err := k.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)}); ok || err == nil {
		t.Errorf("RenderPendingNudge = ok %v, error %v", ok, err)
	}
	if id, ok := k.PeekPendingKickID("s1"); !ok || id != "coordinator-gate-blocked" {
		t.Fatalf("pending kick after render failure = (%q, %v)", id, ok)
	}
}

func TestQueueCoordinatorKickRendersAtTake(t *testing.T) {
	eng := &stubEngine{}
	k := &KickEngine{}
	k.SetPromptEngine(eng)

	completed := time.Now().UTC()
	k.QueueDeferred("s1", "coordinator-scan-finished",
		WithLegCompletedAt(completed),
		WithWorkerDigest("digest"),
		WithTopologyOutput("topo"),
		WithPromotedPaths([]string{"stale.go"}),
		WithScanFinished("scan-1", "complete", "sast", 3),
		nil,
	)
	if eng.lastName != "" {
		t.Fatalf("RenderKick at queue time = %q want deferred", eng.lastName)
	}

	if id := k.TakePendingKickIDUnless("s1", nil); id != "coordinator-scan-finished" {
		t.Fatalf("TakePendingKickIDUnless = %q want %s", id, "coordinator-scan-finished")
	}
	live := CoordinatorKickRenderContext{
		Reader:          kickTestReader(t),
		PendingOverlays: 1,
		PartialWorkers:  2,
		PromotedPaths:   []string{"x.go"},
	}
	n, _, ok, _ := k.RenderPendingNudge(t.Context(), "s1", live)
	if !ok || n != "rendered:coordinator-scan-finished" {
		t.Errorf("RenderPendingNudge = %q,%v", n, ok)
	}
	if eng.lastName != "coordinator-scan-finished" {
		t.Errorf("RenderKick name = %q want coordinator-scan-finished", eng.lastName)
	}
	for _, key := range []string{"completed_ago", "worker_digest", "topology_output", "pending_overlays", "partial_workers", "promoted_paths", "scan_id", "scan_status", "scan_categories", "scan_findings_count"} {
		if _, ok := eng.lastData[key]; !ok {
			t.Errorf("render data missing %q: %+v", key, eng.lastData)
		}
	}
	if eng.lastData["pending_overlays"] != 1 || eng.lastData["partial_workers"] != 2 {
		t.Errorf("counts = %v, %v want the live 1 and 2", eng.lastData["pending_overlays"], eng.lastData["partial_workers"])
	}
}

func TestQueueCoordinatorKickEmptyRenderIsNoop(t *testing.T) {
	eng := &stubEngine{render: func(string, map[string]any) (string, error) { return "   ", nil }}
	k := &KickEngine{}
	k.SetPromptEngine(eng)
	k.QueueDeferred("s1", "coordinator-gate-blocked")
	if id, ok := k.PeekPendingKickID("s1"); !ok || id != "coordinator-gate-blocked" {
		t.Errorf("deferred kick should queue before render, got %q,%v", id, ok)
	}
	if id := k.TakePendingKickIDUnless("s1", nil); id != "coordinator-gate-blocked" {
		t.Fatalf("TakePendingKickIDUnless = %q", id)
	}
	if _, _, ok, _ := k.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)}); ok {
		t.Errorf("empty render should not produce nudge")
	}
}

func TestQueueEagerRequiresInformRender(t *testing.T) {
	eng := &stubEngine{}
	k := &KickEngine{}
	k.SetPromptEngine(eng)

	k.QueueEager("s1", "   ", map[string]string{"task": "scan"})
	if eng.lastName != "" {
		t.Errorf("empty template must not render, got %q", eng.lastName)
	}
	if _, _, ok, _ := k.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)}); ok {
		t.Errorf("empty template must not queue nudge")
	}

	k.QueueEager("s1", "worker-task-started", map[string]string{"task": "scan"})
	n, _, ok, _ := k.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)})
	if !ok || n != "rendered:"+"worker-task-started" {
		t.Errorf("RenderPendingNudge = %q,%v", n, ok)
	}
	if got, _ := eng.lastData["task"].(string); got != "scan" {
		t.Errorf("worker data not forwarded: %+v", eng.lastData)
	}
}

func TestQueueEagerWithoutEngineReturnsRetryableError(t *testing.T) {
	k := &KickEngine{}
	k.QueueEager("s1", "worker-closeout", nil)
	if _, _, ok, err := k.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)}); ok || err == nil {
		t.Fatalf("unwired eager kick = ok %v, err %v", ok, err)
	}
	if id, ok := k.PeekPendingKickID("s1"); !ok || id != "worker-closeout" {
		t.Fatalf("failed eager kick was consumed: %q, %v", id, ok)
	}
}

func TestClearPendingDropsEverything(t *testing.T) {
	k := &KickEngine{}
	k.QueuePendingGuidance("s1", "queued", api.ToolFeedback{Code: "kick-1"})

	k.ClearPending("s1")
	if id, ok := k.PeekPendingKickID("s1"); ok || id != "" {
		t.Errorf("ClearPending left kick id %q,%v", id, ok)
	}
	if _, _, ok, _ := k.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)}); ok {
		t.Errorf("ClearPending left a pending nudge")
	}
}

func TestSessionKickQueueDedupAndFIFO(t *testing.T) {
	k := &KickEngine{}
	q := k.sessionKickQueue("s1")
	q.push(kickQueueItem{kickID: "a", deferred: true})
	q.push(kickQueueItem{kickID: "a", deferred: true})
	q.push(kickQueueItem{kickID: "b", deferred: true})
	q.push(kickQueueItem{kickID: "", deferred: true})
	q.push(kickQueueItem{kickID: "c", nudge: ""})

	if item, ok := q.peek(); !ok || item.kickID != "a" {
		t.Fatalf("peek = %+v,%v want first push", item, ok)
	}

	if id := k.TakePendingKickIDUnless("s1", nil); id != "a" {
		t.Fatalf("first take = %q", id)
	}
	first := q.stagedItem()
	if first == nil {
		t.Fatal("first kick was not staged")
	}
	k.AckPendingNudge("s1", first.lease)
	if id := k.TakePendingKickIDUnless("s1", nil); id != "b" {
		t.Fatalf("second take = %q", id)
	}
	second := q.stagedItem()
	if second == nil {
		t.Fatal("second kick was not staged")
	}
	k.AckPendingNudge("s1", second.lease)
	if id := k.TakePendingKickIDUnless("s1", nil); id != "" {
		t.Errorf("queue retained %q", id)
	}
}

func TestQueueDeferredLatestReplacesStagedLifecycleGuidance(t *testing.T) {
	engine := &stubEngine{render: func(name string, _ map[string]any) (string, error) { return name, nil }}
	k := &KickEngine{}
	k.SetPromptEngine(engine)
	k.QueueDeferredLatest("s1", "phase.entered", "phase-old")
	if got := k.TakePendingKickIDUnless("s1", nil); got != "phase-old" {
		t.Fatalf("staged kick = %q want phase-old", got)
	}
	k.QueueDeferredLatest("s1", "phase.entered", "phase-current")
	text, lease, ok, err := k.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)})
	if err != nil {
		t.Fatalf("render latest phase: %v", err)
	}
	if !ok || text != "phase-current" {
		t.Fatalf("latest phase render = %q,%v", text, ok)
	}
	k.AckPendingNudge("s1", lease)
	if _, found := k.PeekPendingKickID("s1"); found {
		t.Fatal("superseded phase guidance remained queued")
	}
}

type callbackObservation struct {
	onObserve func()
	observed  bool
}

func (o *callbackObservation) Observe() {
	o.observed = true
	if o.onObserve != nil {
		o.onObserve()
	}
}

func (o *callbackObservation) Observed() bool { return o.observed }

func TestAckPendingNudgeReleasesLockBeforeObservingDelivery(t *testing.T) {
	k := &KickEngine{}
	obs := &callbackObservation{
		onObserve: func() {
			// Re-queuing the same subject synchronously from Observe must not
			// deadlock and must not be dropped as covered by the finished staged item.
			k.QueueDeferred("s1", "kick-a", WithSubject("cmd-1"))
		},
	}
	k.QueueDeferred("s1", "kick-a", WithSubject("cmd-1"), WithDeliveryObservation(obs))
	if got := k.TakePendingKickIDUnless("s1", nil); got != "kick-a" {
		t.Fatalf("staged = %q, want kick-a", got)
	}
	lease := k.sessionKickQueue("s1").stagedItem().lease
	k.AckPendingNudge("s1", lease)
	if !obs.observed {
		t.Fatal("AckPendingNudge did not call Observe")
	}
	if id, ok := k.PeekPendingKickID("s1"); !ok || id != "kick-a" {
		t.Fatalf("re-queued kick after Observe = (%q, %v), want (kick-a, true)", id, ok)
	}
}

func TestSessionKickQueueClearAndEmptyPeek(t *testing.T) {
	var q sessionKickQueue
	if _, ok := q.peek(); ok {
		t.Errorf("empty peek should be false")
	}
	q.push(kickQueueItem{kickID: "a", deferred: true})
	q.clear()
	if _, ok := q.peek(); ok {
		t.Errorf("peek after clear should be false")
	}
}

func TestDropKickIDRemovesQueuedAndStaged(t *testing.T) {
	k := &KickEngine{}
	k.QueueDeferred("s1", "coordinator-feedback-pending")
	k.QueueDeferred("s1", "coordinator-feedback-received")
	k.DropKickID("s1", "coordinator-feedback-pending")
	if id := k.TakePendingKickIDUnless("s1", nil); id != "coordinator-feedback-received" {
		t.Fatalf("TakePendingKickIDUnless = %q want %s", id, "coordinator-feedback-received")
	}
	k.DropKickID("s1", "coordinator-feedback-received")
	if id := k.TakePendingKickIDUnless("s1", nil); id != "" {
		t.Fatalf("extra kick %q", id)
	}

	k.QueueDeferred("s2", "coordinator-feedback-pending")
	if id := k.TakePendingKickIDUnless("s2", nil); id != "coordinator-feedback-pending" {
		t.Fatalf("stage pending = %q", id)
	}
	k.DropKickID("s2", "coordinator-feedback-pending")
	if id, ok := k.PeekPendingKickID("s2"); ok {
		t.Fatalf("staged pending survived DropKickID: %q", id)
	}
	if _, _, ok, _ := k.RenderPendingNudge(t.Context(), "s2", CoordinatorKickRenderContext{Reader: kickTestReader(t)}); ok {
		t.Fatal("RenderPendingNudge must not render dropped staged kick")
	}
}

func TestTakePendingKickIDUnlessSkipsStale(t *testing.T) {
	k := &KickEngine{}
	k.QueueDeferred("s1", "coordinator-feedback-pending")
	k.QueueDeferred("s1", "coordinator-feedback-received")
	id := k.TakePendingKickIDUnless("s1", func(kickID, _ string) KickStanding {
		if kickID == "coordinator-feedback-pending" {
			return KickCleared
		}
		return KickDue
	})
	if id != "coordinator-feedback-received" {
		t.Fatalf("TakePendingKickIDUnless = %q want %s", id, "coordinator-feedback-received")
	}
}

func TestSessionKickQueueIsPerSession(t *testing.T) {
	k := &KickEngine{}
	q1 := k.sessionKickQueue("s1")
	q2 := k.sessionKickQueue("s1")
	if q1 != q2 {
		t.Errorf("sessionKickQueue should return the same queue per session id")
	}
	if k.sessionKickQueue("s2") == q1 {
		t.Errorf("distinct sessions should get distinct queues")
	}
}

func TestDropPendingKicksForBatchSeq(t *testing.T) {
	k := &KickEngine{}
	k.sessionKickQueue("s1").push(kickQueueItem{kickID: "scheduled", deferred: true, batchSeq: 2, hasSeq: true})
	k.sessionKickQueue("s1").push(kickQueueItem{kickID: "other", deferred: true, batchSeq: 3, hasSeq: true})
	k.DropPendingKicksForBatchSeq("s1", 2)
	if id := k.TakePendingKickIDUnless("s1", nil); id != "other" {
		t.Fatalf("take = %q want surviving kick", id)
	}
	item := k.sessionKickQueue("s1").stagedItem()
	if item == nil {
		t.Fatal("surviving kick was not staged")
	}
	k.AckPendingNudge("s1", item.lease)
	if id := k.TakePendingKickIDUnless("s1", nil); id != "" {
		t.Fatal("expected only one kick after drop")
	}
}

func TestDropPendingKicksBeforeBatchSeq(t *testing.T) {
	k := &KickEngine{}
	k.sessionKickQueue("s1").push(kickQueueItem{kickID: "old", deferred: true, batchSeq: 1, hasSeq: true})
	k.sessionKickQueue("s1").push(kickQueueItem{kickID: "live", deferred: true, batchSeq: 3, hasSeq: true})
	k.DropPendingKicksBeforeBatchSeq("s1", 3)
	if id := k.TakePendingKickIDUnless("s1", nil); id != "live" {
		t.Fatalf("take = %q want live kick", id)
	}
}

func TestForgetSessionReleasesTheQueueEntryNotJustItsContents(t *testing.T) {
	k := &KickEngine{}
	k.QueuePendingGuidance("s1", "nudge", api.ToolFeedback{Code: "kick-id"})
	if _, ok := k.kickQueues.Load("s1"); !ok {
		t.Fatal("expected a queue entry after queuing a kick")
	}
	k.ForgetSession("s1")
	if _, ok := k.kickQueues.Load("s1"); ok {
		t.Fatal("ForgetSession must delete the map entry, not just clear it")
	}
	// Contrast with ClearPending, which leaves the (now-empty) entry resident.
	k.QueuePendingGuidance("s1", "nudge", api.ToolFeedback{Code: "kick-id"})
	k.ClearPending("s1")
	if _, ok := k.kickQueues.Load("s1"); !ok {
		t.Fatal("ClearPending should leave the (now empty) queue entry resident, for contrast with ForgetSession")
	}
}

func TestWorkerDecisionsProjectOnceForCaptureAndDelivery(t *testing.T) {
	for _, class := range []api.WorkerBlockerClass{"", api.WorkerBlockerCheckpoint, api.WorkerBlockerSandbox} {
		req := api.WorkerDecisionRequest{
			WorkerID: " job ", ChildSessionID: " child ", Question: " choice ", BlockerClass: class,
			Options: []string{" a ", "", "b"}, ArtifactIDs: []string{" left ", " ", "right"},
		}
		captured := WorkerDecisionFacts(req, " worker ")
		engine := &stubEngine{}
		kicks := &KickEngine{}
		kicks.SetPromptEngine(engine)
		kicks.QueueDeferred("session", "coordinator-worker-task-finished", WithWorkerDecisionRequest(req, " worker "))
		req.Options[0], req.ArtifactIDs[0] = "other", "replaced"
		if id := kicks.TakePendingKickIDUnless("session", nil); id == "" {
			t.Fatal("decision not staged")
		}
		_, _, ok, err := kicks.RenderPendingNudge(t.Context(), "session", CoordinatorKickRenderContext{Reader: kickTestReader(t)})
		if !ok || err != nil {
			t.Fatalf("decision delivery: ok=%v err=%v", ok, err)
		}
		delivered, _ := engine.lastData["last_worker_decision_request"].(map[string]any)
		if delivered["job_id"] != "job" || delivered["worker"] != "worker" || delivered["child_session_id"] != "child" || delivered["question"] != "choice" {
			t.Fatalf("lost decision identity: %+v", delivered)
		}
		want := class
		if want == "" {
			want = api.WorkerBlockerDecision
		}
		if delivered["blocker_class"] != string(want) || captured["blocker_class"] != string(want) {
			t.Fatalf("unexpected blocker class for %q", class)
		}
		for key, raw := range map[string][]string{"options": {" a ", "", "b"}, "artifact_ids": {" left ", " ", "right"}} {
			before, _ := captured[key].([]string)
			after, _ := delivered[key].([]string)
			normalized := []string{strings.TrimSpace(raw[0]), raw[2]}
			if !slices.Equal(before, normalized) || !slices.Equal(after, normalized) {
				t.Fatalf("%s: captured %q delivered %q", key, before, after)
			}
		}
	}
}

func TestQueuedKickPreservesDesignForkCriterion(t *testing.T) {
	eng := &stubEngine{}
	k := &KickEngine{}
	k.SetPromptEngine(eng)

	const wantCriterion = "lowest latency under burst load"
	k.QueueDeferred("s1", "coordinator-debate-select", WithDesignForkCriterion("  "+wantCriterion+"  "))
	if id := k.TakePendingKickIDUnless("s1", nil); id != "coordinator-debate-select" {
		t.Fatalf("TakePendingKickIDUnless = %q, want coordinator-debate-select", id)
	}
	_, _, ok, err := k.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)})
	if !ok || err != nil {
		t.Fatalf("RenderPendingNudge: ok=%v err=%v", ok, err)
	}
	if got, _ := eng.lastData["options_criterion"].(string); got != wantCriterion {
		t.Fatalf("options_criterion = %q, want %q", got, wantCriterion)
	}
}
