package preview

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"
	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func configurePreviewProjection(c *Controller) {
	c.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	c.projectFrame = func(
		_ context.Context, _ *captureprojection.Projector, _ captureprojection.Scope,
		_ browser.PageRegions, _ string, raw []byte,
	) ([]byte, error) {
		return append([]byte(nil), raw...), nil
	}
}

func TestActionOverlayFromStructuredAction(t *testing.T) {
	got := actionOverlay(browser.CaptureAction{
		Type: "click", ActionLocator: browser.ActionLocator{Selector: "#next"},
	}, nil)
	if got == nil || got.Label != "click · #next" || got.Target != "#next" {
		t.Fatalf("overlay=%+v", got)
	}
}

func TestResultRectFromTheBoxTheActionReported(t *testing.T) {
	got := resultRect(json.RawMessage(`{"ok":true,"point":{"x":60,"y":30},"rect":{"x":10,"y":20,"width":100,"height":20}}`))
	if got == nil || *got != (rect{X: 10, Y: 20, W: 100, H: 20}) {
		t.Fatalf("rect=%+v", got)
	}
	for _, raw := range []string{`{"ok":true}`, `{"rect":{"x":1,"y":1,"width":0,"height":5}}`, `not json`} {
		if got := resultRect(json.RawMessage(raw)); got != nil {
			t.Fatalf("resultRect(%s)=%+v, want nil", raw, got)
		}
	}
}

func TestSetWatchingWithoutPagesIsNoop(t *testing.T) {
	var mu sync.Mutex
	var events []api.PreviewEvent
	c := NewController(DefaultConfig(), func(_ context.Context, _, _ string, ev api.PreviewEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	out := c.SetWatching(context.Background(), "sess-1", true, "page-1")
	if !out.Watching {
		t.Fatal("expected watching true")
	}
	mu.Lock()
	n := len(events)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("unexpected events: %d", n)
	}
}

func TestSetWatchingRequiresPageID(t *testing.T) {
	c := NewController(DefaultConfig(), nil)
	out := c.SetWatching(context.Background(), "session-1", true, "")
	if out.Watching || len(c.watching) != 0 {
		t.Fatalf("watch result=%+v state=%v want inactive", out, c.watching)
	}
}

func TestPageWatchesRemainIndependent(t *testing.T) {
	c := NewController(DefaultConfig(), nil)
	c.SetWatching(context.Background(), "session-1", true, "page-1")
	c.SetWatching(context.Background(), "session-1", true, "page-2")
	c.SetWatching(context.Background(), "session-1", false, "page-1")

	if c.watching[streamKey("session-1", "page-1")] {
		t.Fatal("page-1 watch remained active")
	}
	if !c.watching[streamKey("session-1", "page-2")] {
		t.Fatal("page-2 watch was removed")
	}
}

func TestFPSCoalesceDropsIntermediateFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxFPS = 2 // 500ms
		var mu sync.Mutex
		var frames int
		c := NewController(cfg, func(_ context.Context, _, _ string, ev api.PreviewEvent) {
			if ev.Op == api.PreviewEventOpFrame {
				mu.Lock()
				frames++
				mu.Unlock()
			}
		})
		configurePreviewProjection(c)
		h := &castHandle{cancel: func() {}, done: make(chan struct{})}
		st := &stream{
			projectID:   "p",
			sessionID:   "s",
			pageID:      "page-1",
			cast:        h,
			minInterval: time.Second / time.Duration(cfg.MaxFPS),
			held:        &browser.HeldPage{Width: 100, Height: 80},
		}
		c.mu.Lock()
		c.pages[streamKey("s", "page-1")] = st
		c.mu.Unlock()

		jpeg := []byte{0xff, 0xd8, 0xff, 0xd9} // minimal jpeg markers
		c.offerFrame(context.Background(), st, h, jpeg, "", "", browser.PageRegions{})
		c.offerFrame(context.Background(), st, h, jpeg, "", "", browser.PageRegions{})
		c.offerFrame(context.Background(), st, h, jpeg, "", "", browser.PageRegions{})
		mu.Lock()
		first := frames
		mu.Unlock()
		if first != 1 {
			t.Fatalf("first burst frames=%d want 1", first)
		}
		time.Sleep(st.minInterval + 20*time.Millisecond)
		synctest.Wait()
		c.flushPending(context.Background(), st, h)
		mu.Lock()
		second := frames
		mu.Unlock()
		if second != 2 {
			t.Fatalf("after interval frames=%d want 2", second)
		}
	})
}

func TestClaimEmitsAndSnapshotsInvocationAssociation(t *testing.T) {
	var events []api.PreviewEvent
	c := NewController(DefaultConfig(), func(_ context.Context, _, _ string, ev api.PreviewEvent) {
		events = append(events, ev)
	})
	configurePreviewProjection(c)
	c.pages[streamKey("s", "page-1")] = &stream{
		projectID:          "project",
		sessionID:          "s",
		pageID:             "page-1",
		assistantMessageID: "assistant-1",
		toolCallID:         "call-1",
		held:               &browser.HeldPage{TargetURL: "https://example.test"},
	}

	c.Claim(context.Background(), "s", "page-1", "assistant-2", "call-2")

	if len(events) != 1 {
		t.Fatalf("events=%d want 1", len(events))
	}
	if events[0].AssistantMessageID != "assistant-2" || events[0].ToolCallID != "call-2" {
		t.Fatalf("event association=%+v", events[0])
	}
	attachments := c.SnapshotForSession(context.Background(), "s")
	if len(attachments) != 1 || attachments[0].AssistantMessageID != "assistant-2" || attachments[0].ToolCallID != "call-2" {
		t.Fatalf("attachments=%+v", attachments)
	}
}

func TestSnapshotProjectsMetadataInTheAttachmentProject(t *testing.T) {
	var primedProject string
	c := NewController(DefaultConfig(), nil)
	c.SetCaptureProjector(captureprojection.New(
		&secretmatch.Matcher{},
		func(_ context.Context, projectID, _ string) error {
			primedProject = projectID
			return nil
		},
	))
	c.pages[streamKey("s", "page-1")] = &stream{
		projectID: "project-1", sessionID: "s", parentSessionID: "root-1", pageID: "page-1",
		held: &browser.HeldPage{TargetURL: "https://example.test"},
	}

	attachments := c.SnapshotForSession(context.Background(), "s")
	if len(attachments) != 1 {
		t.Fatalf("attachments=%d want 1", len(attachments))
	}
	if primedProject != "project-1" {
		t.Fatalf("primed project=%q want project-1", primedProject)
	}
}

func TestPublishDrivingEmitsStateAndMarksFramesBusy(t *testing.T) {
	var mu sync.Mutex
	var events []api.PreviewEvent
	c := NewController(DefaultConfig(), func(_ context.Context, _, _ string, ev api.PreviewEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	configurePreviewProjection(c)
	h := &castHandle{cancel: func() {}, done: make(chan struct{})}
	st := &stream{
		sessionID:   "s",
		pageID:      "page-1",
		cast:        h,
		minInterval: time.Millisecond,
		held:        &browser.HeldPage{Width: 100, Height: 80},
	}
	c.mu.Lock()
	c.pages[streamKey("s", "page-1")] = st
	c.mu.Unlock()

	c.PublishDriving(context.Background(), "s", "page-1", true)
	c.offerFrame(context.Background(), st, h, []byte{0xff, 0xd8, 0xff, 0xd9}, "", "", browser.PageRegions{})
	c.PublishDriving(context.Background(), "s", "page-1", false)

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 3 {
		t.Fatalf("events=%d want 3", len(events))
	}
	if events[0].Op != api.PreviewEventOpState || events[0].Idle == nil || *events[0].Idle {
		t.Fatalf("driving-start state=%+v want idle=false", events[0])
	}
	if events[1].Op != api.PreviewEventOpFrame || events[1].Idle == nil || *events[1].Idle {
		t.Fatalf("mid-drive frame=%+v want idle=false", events[1])
	}
	if events[2].Op != api.PreviewEventOpState || events[2].Idle == nil || !*events[2].Idle {
		t.Fatalf("driving-end state=%+v want idle=true", events[2])
	}
}

func TestStopCastClearsPendingFrame(t *testing.T) {
	c := NewController(DefaultConfig(), func(_ context.Context, _, _ string, _ api.PreviewEvent) {
		t.Fatal("no event expected after stop")
	})
	done := make(chan struct{})
	close(done)
	h := &castHandle{cancel: func() {}, done: done}
	st := &stream{
		sessionID:   "s",
		pageID:      "page-1",
		cast:        h,
		minInterval: time.Hour, // hold the frame pending
		held:        &browser.HeldPage{},
		lastPublish: time.Now(),
	}
	c.mu.Lock()
	c.pages[streamKey("s", "page-1")] = st
	c.mu.Unlock()

	c.offerFrame(context.Background(), st, h, []byte{0xff, 0xd8}, "", "", browser.PageRegions{})
	c.mu.Lock()
	stop := c.stopCastLocked(t.Context(), st)
	pendingCleared := st.pending == nil
	castCleared := st.cast == nil
	c.mu.Unlock()
	stop()
	if !pendingCleared || !castCleared {
		t.Fatalf("pendingCleared=%v castCleared=%v want both true", pendingCleared, castCleared)
	}
	c.flushPending(context.Background(), st, h)
}

func TestPendingFrameIsMaskedAgainstItsOwnPageState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxFPS = 2
		c := NewController(cfg, func(context.Context, string, string, api.PreviewEvent) {})
		c.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
		var mu sync.Mutex
		var seen []browser.PageRegions
		c.projectFrame = func(
			_ context.Context, _ *captureprojection.Projector, _ captureprojection.Scope,
			regions browser.PageRegions, _ string, raw []byte,
		) ([]byte, error) {
			mu.Lock()
			seen = append(seen, regions)
			mu.Unlock()
			return append([]byte(nil), raw...), nil
		}
		h := &castHandle{cancel: func() {}, done: make(chan struct{})}
		st := &stream{
			projectID: "p", sessionID: "s", pageID: "page-1", cast: h,
			minInterval: time.Second / time.Duration(cfg.MaxFPS),
			held:        &browser.HeldPage{Width: 100, Height: 80},
			lastPublish: time.Now(),
		}
		c.mu.Lock()
		c.pages[streamKey("s", "page-1")] = st
		c.mu.Unlock()

		captured := browser.PageRegions{
			Regions: []captureprojection.Region{{
				Text: "token", Spans: []captureprojection.TextSpan{{
					Start: 0, End: 1, Rects: []captureprojection.Rect{{X: 1, Y: 2, Width: 3, Height: 4}},
				}},
			}},
			Complete: true, Width: 100, Height: 80,
		}
		c.offerFrame(context.Background(), st, h, []byte{0xff, 0xd8}, "", "", captured)
		time.Sleep(st.minInterval + 20*time.Millisecond)
		synctest.Wait()
		c.flushPending(context.Background(), st, h)

		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 1 {
			t.Fatalf("projected frames = %d, want 1", len(seen))
		}
		if len(seen[0].Regions) != 1 || seen[0].Regions[0].Text != "token" {
			t.Fatalf("frame was masked against %+v, want the geometry captured with it", seen[0])
		}
		if seen[0].Width != captured.Width || seen[0].Height != captured.Height {
			t.Fatalf("mask extent = %vx%v, want %vx%v", seen[0].Width, seen[0].Height, captured.Width, captured.Height)
		}
	})
}

func TestAcceptFrameBoundsGeometryReads(t *testing.T) {
	c := NewController(DefaultConfig(), nil)
	h := &castHandle{cancel: func() {}, done: make(chan struct{})}
	st := &stream{sessionID: "s", pageID: "page-1", cast: h, minInterval: time.Hour}
	c.mu.Lock()
	c.pages[streamKey("s", "page-1")] = st
	c.mu.Unlock()
	if !c.acceptFrame(st, h) {
		t.Fatal("first frame was not accepted")
	}
	if c.acceptFrame(st, h) {
		t.Fatal("second frame inside the window was accepted")
	}
}

type fakeCastEvent struct {
	kind   string
	stream *stream
	id     int
}

type fakeCastDriver struct {
	mu      sync.Mutex
	nextID  int
	active  int
	events  []fakeCastEvent
	onStart func(ctx context.Context, id int, st *stream) error
	onStop  func(id int, st *stream)
}

func (f *fakeCastDriver) Start(
	ctx context.Context,
	castCtx context.Context,
	st *stream,
	_ *castHandle,
	_ proto.PageStartScreencast,
) (func(), func(context.Context), error) {
	f.mu.Lock()
	f.nextID++
	id := f.nextID
	onStart := f.onStart
	f.mu.Unlock()

	if onStart != nil {
		if err := onStart(ctx, id, st); err != nil {
			return nil, nil, err
		}
	}

	f.mu.Lock()
	f.active++
	f.events = append(f.events, fakeCastEvent{kind: "start", stream: st, id: id})
	f.mu.Unlock()

	run := func() {
		<-castCtx.Done()
	}
	stop := func(context.Context) {
		f.mu.Lock()
		onStop := f.onStop
		f.mu.Unlock()
		if onStop != nil {
			onStop(id, st)
		}
		f.mu.Lock()
		f.active--
		f.events = append(f.events, fakeCastEvent{kind: "stop", stream: st, id: id})
		f.mu.Unlock()
	}
	return run, stop, nil
}

func (f *fakeCastDriver) snapshot() (int, []fakeCastEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeCastEvent, len(f.events))
	copy(out, f.events)
	return f.active, out
}

func TestSetWatchingSerializesDelayedStopAgainstReacquire(t *testing.T) {
	c := NewController(DefaultConfig(), nil)
	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})
	driver := &fakeCastDriver{
		onStop: func(id int, _ *stream) {
			if id == 1 {
				close(stopEntered)
				<-releaseStop
			}
		},
	}
	c.driver = driver
	st := &stream{sessionID: "s1", pageID: "p1", minInterval: time.Millisecond, held: &browser.HeldPage{TargetURL: "https://example.test"}}
	c.mu.Lock()
	c.pages[streamKey("s1", "p1")] = st
	c.mu.Unlock()

	c.SetWatching(t.Context(), "s1", true, "p1")
	if active, _ := driver.snapshot(); active != 1 {
		t.Fatalf("active casts after initial watch = %d, want 1", active)
	}

	// Start SetWatching(false) and block inside Stop outside c.mu.
	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		c.SetWatching(t.Context(), "s1", false, "p1")
	}()
	<-stopEntered

	// While Stop is blocked, issue a concurrent reacquire on the same page.
	reacquireDone := make(chan struct{})
	go func() {
		defer close(reacquireDone)
		c.SetWatching(t.Context(), "s1", true, "p1")
	}()

	// Wait briefly until reacquire has updated c.watching under c.mu (verifying
	// c.mu is NOT held during the blocked external Stop call).
	deadline := time.Now().Add(2 * time.Second)
	for !c.IsWatching("s1", "p1") {
		if time.Now().After(deadline) {
			t.Fatal("SetWatching(true) blocked on c.mu while external Stop was in progress")
		}
		time.Sleep(time.Millisecond)
	}

	close(releaseStop)
	<-stopDone
	<-reacquireDone

	active, evs := driver.snapshot()
	if active != 1 {
		t.Fatalf("active casts after delayed stop + reacquire = %d, want 1 (events=%+v)", active, evs)
	}
	if len(evs) != 3 || evs[0].kind != "start" || evs[1].kind != "stop" || evs[2].kind != "start" {
		t.Fatalf("cast event order = %+v, want [start, stop, start]", evs)
	}
	c.Close(t.Context())
}

func TestSetWatchingRespectsParentAndSiblingHolds(t *testing.T) {
	c := NewController(DefaultConfig(), nil)
	driver := &fakeCastDriver{}
	c.driver = driver
	p1 := &stream{sessionID: "child", parentSessionID: "parent", pageID: "p1", minInterval: time.Millisecond, held: &browser.HeldPage{}}
	p2 := &stream{sessionID: "child", parentSessionID: "parent", pageID: "p2", minInterval: time.Millisecond, held: &browser.HeldPage{}}
	c.mu.Lock()
	c.pages[streamKey("child", "p1")] = p1
	c.pages[streamKey("child", "p2")] = p2
	c.mu.Unlock()

	// Parent alone starts the child's stream for p1.
	c.SetWatching(t.Context(), "parent", true, "p1")
	if active, _ := driver.snapshot(); active != 1 {
		t.Fatalf("active casts after parent-only watch = %d, want 1", active)
	}

	// Adding child watch on p1 and sibling p2 brings active casts to 2.
	c.SetWatching(t.Context(), "child", true, "p1")
	c.SetWatching(t.Context(), "child", true, "p2")
	if active, _ := driver.snapshot(); active != 2 {
		t.Fatalf("active casts = %d, want 2", active)
	}

	// Releasing child hold on p1 first must keep p1 running because parent still watches it.
	c.SetWatching(t.Context(), "child", false, "p1")
	if active, _ := driver.snapshot(); active != 2 {
		t.Fatalf("active casts after releasing child hold = %d, want 2", active)
	}

	// Releasing parent hold on p1 stops p1 while sibling p2 stays active.
	c.SetWatching(t.Context(), "parent", false, "p1")
	if active, _ := driver.snapshot(); active != 1 {
		t.Fatalf("active casts after releasing parent hold = %d, want 1", active)
	}

	// Re-acquiring both holds and releasing parent first keeps p1 running until child releases too.
	c.SetWatching(t.Context(), "child", true, "p1")
	c.SetWatching(t.Context(), "parent", true, "p1")
	if active, _ := driver.snapshot(); active != 2 {
		t.Fatalf("active casts after re-watching p1 = %d, want 2", active)
	}
	c.SetWatching(t.Context(), "parent", false, "p1")
	if active, _ := driver.snapshot(); active != 2 {
		t.Fatalf("active casts after releasing parent hold first = %d, want 2", active)
	}
	c.SetWatching(t.Context(), "child", false, "p1")
	if active, _ := driver.snapshot(); active != 1 {
		t.Fatalf("active casts after releasing remaining child hold = %d, want 1", active)
	}
	c.Close(t.Context())
}

func TestCastSynchronizationHandlesDetachReattachStaleCallbacksAndCancellation(t *testing.T) {
	protocol := &cleanupProtocol{events: make(chan *cdp.Event)}
	protoCtx, stopProto := context.WithCancel(t.Context())
	t.Cleanup(stopProto)
	t.Cleanup(func() { close(protocol.events) })
	client := rod.New().Context(protoCtx).NoDefaultDevice().Client(protocol)
	testutil.FailErr(t, "connect fixture protocol", client.Connect())
	page, err := client.PageFromTarget("page")
	testutil.FailErr(t, "attach fixture target", err)

	var emitted []api.PreviewEvent
	var emitMu sync.Mutex
	c := NewController(DefaultConfig(), func(_ context.Context, _, _ string, ev api.PreviewEvent) {
		emitMu.Lock()
		emitted = append(emitted, ev)
		emitMu.Unlock()
	})
	configurePreviewProjection(c)

	failFirstStart := true
	driver := &fakeCastDriver{
		onStart: func(ctx context.Context, _ int, _ *stream) error {
			if failFirstStart {
				failFirstStart = false
				return ctx.Err()
			}
			return nil
		},
	}
	c.driver = driver
	c.Attach(t.Context(), AttachOpts{
		ProjectID:          "proj",
		SessionID:          "s1",
		PageID:             "p1",
		AssistantMessageID: "m1",
		ToolCallID:         "t1",
		Held:               &browser.HeldPage{Page: page, TargetURL: "https://one.test"},
	})
	c.mu.Lock()
	st1 := c.pages[streamKey("s1", "p1")]
	c.mu.Unlock()
	if st1 == nil {
		t.Fatal("initial Attach did not register stream st1")
	}

	// Canceled Start clears st.cast cleanly and allows a subsequent watch to start.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	c.SetWatching(canceledCtx, "s1", true, "p1")
	if active, _ := driver.snapshot(); active != 0 {
		t.Fatalf("active casts after canceled start = %d, want 0", active)
	}
	c.SetWatching(t.Context(), "s1", true, "p1")
	if active, _ := driver.snapshot(); active != 1 {
		t.Fatalf("active casts after recovery start = %d, want 1", active)
	}
	c.mu.Lock()
	oldHandle := st1.cast
	c.mu.Unlock()

	// Reattaching via public Attach for the same page must stop st1 strictly
	// before starting st2, and stale callbacks for st1/oldHandle are ignored.
	c.Attach(t.Context(), AttachOpts{
		ProjectID:          "proj",
		SessionID:          "s1",
		PageID:             "p1",
		AssistantMessageID: "m2",
		ToolCallID:         "t2",
		Held:               &browser.HeldPage{Page: page, TargetURL: "https://two.test"},
	})
	c.mu.Lock()
	st2 := c.pages[streamKey("s1", "p1")]
	c.mu.Unlock()
	if st2 == nil || st2 == st1 || st2.held.TargetURL != "https://two.test" {
		t.Fatalf("reattached stream = %+v, want replacement for https://two.test", st2)
	}

	active, evs := driver.snapshot()
	if active != 1 {
		t.Fatalf("active casts after reattach = %d, want 1", active)
	}
	if len(evs) != 3 || evs[0].stream != st1 || evs[1].kind != "stop" || evs[1].stream != st1 || evs[2].kind != "start" || evs[2].stream != st2 {
		t.Fatalf("reattach cast sequence = %+v, want start(st1) -> stop(st1) -> start(st2)", evs)
	}

	// Stale frame callback from st1/oldHandle must be rejected.
	c.offerFrame(t.Context(), st1, oldHandle, []byte{0xff, 0xd8, 0xff, 0xd9}, "", "", browser.PageRegions{})
	emitMu.Lock()
	staleFrames := 0
	for _, ev := range emitted {
		if ev.Op == api.PreviewEventOpFrame {
			staleFrames++
		}
	}
	emitMu.Unlock()
	if staleFrames != 0 {
		t.Fatalf("stale callback emitted %d frames, want 0", staleFrames)
	}

	// Detach stops st2 and emits detach event.
	c.Detach(t.Context(), "s1", "p1")
	if active, _ := driver.snapshot(); active != 0 {
		t.Fatalf("active casts after detach = %d, want 0", active)
	}
	emitMu.Lock()
	detached := false
	for _, ev := range emitted {
		if ev.Op == api.PreviewEventOpDetach && ev.URL == "https://two.test" {
			detached = true
		}
	}
	emitMu.Unlock()
	if !detached {
		t.Fatal("Detach did not emit detach event for st2")
	}

	// Non-cancel Start failure on Attach also leaves cast inactive.
	driver.onStart = func(context.Context, int, *stream) error { return errors.New("cdp unavailable") }
	c.Attach(t.Context(), AttachOpts{
		ProjectID:          "proj",
		SessionID:          "s1",
		PageID:             "p1",
		AssistantMessageID: "m3",
		ToolCallID:         "t3",
		Held:               &browser.HeldPage{Page: page, TargetURL: "https://three.test"},
	})
	if active, _ := driver.snapshot(); active != 0 {
		t.Fatalf("active casts after failing start on attach = %d, want 0", active)
	}
	c.Close(t.Context())
}
