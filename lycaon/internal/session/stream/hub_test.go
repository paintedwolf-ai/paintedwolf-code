package stream

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Deferred projection persists after the turn is canceled.
func TestScheduleLiveProjectionSurvivesCallerContextCancellation(t *testing.T) {
	mgr := New(nil)
	sessionStore := storetest.New(t, "proj-1")
	ctx := context.Background()
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, "proj-1")
	testutil.FailErr(t, "Create session", err)
	testutil.FailErr(t, "AppendMessages", sessionStore.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID:   "msg-live",
		Role: api.MessageRoleAssistant,
	}))
	mgr.store = sessionStore.Transcript

	turnCtx, cancel := context.WithCancel(ctx)
	mgr.Schedule(turnCtx, sess.ID, api.Message{ID: "msg-live", Content: "partial before stop"})
	// Simulate Stop canceling the in-flight turn's context inside the debounce window.
	cancel()

	testutil.WaitFor(t, "the live projection is stored", func() bool {
		msg, err := sessionStore.Transcript.GetMessage(context.Background(), sess.ID, "msg-live")
		return err == nil && msg.Content == "partial before stop"
	})
}

func TestLiveStreamFansContentAndDone(t *testing.T) {
	mgr := New(nil)
	ctx := context.Background()
	msgID := "live-1"
	sessionID := "sess-1"

	ch, unsub := mgr.Subscribe(msgID)
	t.Cleanup(unsub)

	mgr.SetActive(sessionID, msgID, 1)
	testutil.FailErr(t, "project live", mgr.Project(ctx, sessionID, api.Message{
		ID:      msgID,
		Role:    api.MessageRoleAssistant,
		Content: "hello world",
	}))
	mgr.Flush(ctx, sessionID)

	select {
	case frame := <-ch:
		if frame.Content != "hello world" {
			t.Fatalf("frame = %+v", frame)
		}
	case <-t.Context().Done():
		t.Fatal("timeout waiting for live stream frame")
	}

	mgr.Finish(ctx, sessionID)
	if active := mgr.ActiveMessageID(sessionID); active != "" {
		t.Fatalf("active message after clear = %q", active)
	}

	select {
	case frame := <-ch:
		if !frame.Done {
			t.Fatalf("expected Done, got %+v", frame)
		}
	case <-t.Context().Done():
		t.Fatal("timeout waiting for Done")
	}
}

// Generation can pause after any frame, so a reader that fell behind still
// ends at the newest snapshot, however many it missed.
func TestLiveStreamSlowReaderReachesTheNewestSnapshot(t *testing.T) {
	const messageID = "live-paused"
	for missed := range 24 {
		mgr := New(nil)
		ch, unsub := mgr.Subscribe(messageID)
		newest := fmt.Sprintf("snapshot-%d", missed)
		for i := range missed + 1 {
			mgr.hub.publish(api.Message{ID: messageID, Content: fmt.Sprintf("snapshot-%d", i)})
		}
		var last Frame
		for len(ch) > 0 {
			last = <-ch
		}
		unsub()
		if last.Content != newest {
			t.Fatalf("after %d frames the reader stands at %q, want %q", missed+1, last.Content, newest)
		}
	}
}

func TestLiveStreamDoneDisplacesStaleContentWithLatestSnapshot(t *testing.T) {
	mgr := New(nil)
	sessionID := "sess-slow"
	messageID := "live-slow"
	ch, unsub := mgr.Subscribe(messageID)
	t.Cleanup(unsub)
	mgr.SetActive(sessionID, messageID, 1)

	hub := mgr.hub
	for i := 0; i < cap(ch); i++ {
		hub.mu.Lock()
		hub.deliver(messageID, Frame{Content: fmt.Sprintf("snapshot-%d", i)})
		hub.mu.Unlock()
	}
	hub.publish(api.Message{ID: messageID, Content: "latest snapshot"})
	mgr.signalDone(sessionID, messageID)

	latest := <-ch
	if latest.Done || latest.Content != "latest snapshot" {
		t.Fatalf("final content frame = %+v, want latest snapshot", latest)
	}
	if done := <-ch; !done.Done {
		t.Fatalf("terminal frame = %+v, want done", done)
	}
}

func TestLiveStreamClearFlushesLatestProjectionBeforeDone(t *testing.T) {
	mgr := New(nil)
	ctx := context.Background()
	msgID := "live-final"
	sessionID := "sess-final"

	ch, unsub := mgr.Subscribe(msgID)
	t.Cleanup(unsub)
	mgr.SetActive(sessionID, msgID, 1)
	testutil.FailErr(t, "project final live frame", mgr.Project(ctx, sessionID, api.Message{
		ID:      msgID,
		Role:    api.MessageRoleAssistant,
		Content: "complete answer",
	}))

	mgr.Finish(ctx, sessionID)

	content := <-ch
	if content.Content != "complete answer" || content.Done {
		t.Fatalf("content frame = %+v", content)
	}
	done := <-ch
	if !done.Done {
		t.Fatalf("terminal frame = %+v", done)
	}
}

func TestLiveStreamStopsAdvertisingActiveBeforeTerminalFanout(t *testing.T) {
	mgr := New(nil)
	sessionID := "sess-finishing"
	messageID := "live-finishing"
	mgr.SetActive(sessionID, messageID, 1)

	hub := mgr.hub
	hub.flushMu.Lock()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		mgr.Finish(t.Context(), sessionID)
	}()

	for mgr.ActiveMessageID(sessionID) != "" {
		if t.Context().Err() != nil {
			hub.flushMu.Unlock()
			t.Fatal("stream stayed active while terminal fanout was blocked")
		}
		time.Sleep(time.Millisecond)
	}
	hub.flushMu.Unlock()
	<-finished
}

func TestLiveStreamSubscriptionStartsAtLatestPublishedSnapshot(t *testing.T) {
	mgr := New(nil)
	hub := mgr.hub
	hub.publish(api.Message{ID: "message", Content: "published"})

	ch, unsub := mgr.Subscribe("message")
	t.Cleanup(unsub)
	if frame := <-ch; frame.Content != "published" {
		t.Fatalf("initial frame = %+v", frame)
	}
}

func TestLiveStreamFlushesRemainOrdered(t *testing.T) {
	mgr := New(nil)
	hub := mgr.hub
	ch, unsub := mgr.Subscribe("message")
	t.Cleanup(unsub)
	hub.mu.Lock()
	hub.pending["message"] = livePending{msg: api.Message{ID: "message", Content: "first"}}
	hub.mu.Unlock()

	started := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		hub.flush(t.Context(), "message", func(context.Context, string, api.Message) error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started
	hub.mu.Lock()
	hub.pending["message"] = livePending{msg: api.Message{ID: "message", Content: "second"}}
	hub.mu.Unlock()
	go func() {
		defer wg.Done()
		hub.flush(t.Context(), "message", nil)
	}()
	close(release)
	wg.Wait()

	if first, second := <-ch, <-ch; first.Content != "first" || second.Content != "second" {
		t.Fatalf("frames = %+v, %+v", first, second)
	}
}

func TestLiveStreamDoneAndUnsubscribeAreSynchronized(t *testing.T) {
	const attempts = 1_000
	for i := 0; i < attempts; i++ {
		mgr := New(nil)
		sessionID := fmt.Sprintf("session-%d", i)
		messageID := fmt.Sprintf("message-%d", i)
		frames, unsub := mgr.Subscribe(messageID)
		mgr.SetActive(sessionID, messageID, 1)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			mgr.signalDone(sessionID, messageID)
		}()
		go func() {
			defer wg.Done()
			<-start
			unsub()
		}()
		close(start)
		wg.Wait()

		// Whichever side won, the subscription is closed and holds at most the terminal frame.
		var delivered []Frame
		for open := true; open; {
			select {
			case frame, ok := <-frames:
				if open = ok; ok {
					delivered = append(delivered, frame)
				}
			default:
				t.Fatalf("attempt %d: subscription still open after unsubscribe", i)
			}
		}
		if len(delivered) > 1 || (len(delivered) == 1 && !delivered[0].Done) {
			t.Fatalf("attempt %d: frames = %+v, want none or one terminal frame", i, delivered)
		}
		mgr.hub.mu.Lock()
		subscribers, latest := len(mgr.hub.subs), len(mgr.hub.latest)
		mgr.hub.mu.Unlock()
		if subscribers != 0 || latest != 0 {
			t.Fatalf("attempt %d: hub kept %d subscriptions and %d snapshots", i, subscribers, latest)
		}
	}
}

func TestComposingProgressReconnectAndRetirement(t *testing.T) {
	mgr := New(nil)
	const sessionID, messageID = "chat", "draft"
	ch, unsubscribe := mgr.Subscribe(messageID)
	defer unsubscribe()
	mgr.CacheComposing(sessionID, messageID, 1)
	first := <-ch
	if first.ComposingTokens != 1 || first.Content != "" || len(first.ToolCalls) > 0 {
		t.Fatalf("first=%+v", first)
	}
	for n := 2; n <= 1056; n++ {
		mgr.CacheComposing(sessionID, messageID, n)
	}
	stamped := mgr.StampMessage(sessionID, api.Message{ID: messageID})
	if stamped.ComposingTokens != 1056 || stamped.GeneratingTokens != 1056 {
		t.Fatalf("stamped=%+v", stamped)
	}
	resumed, detach := mgr.Subscribe(messageID)
	defer detach()
	if got := <-resumed; got.ComposingTokens != 1056 || got.Done {
		t.Fatalf("resumed=%+v", got)
	}
	mgr.CacheLive(sessionID, messageID, "", nil, 0)
	if got := <-resumed; got.ComposingTokens != 0 || got.Done {
		t.Fatalf("cleared=%+v", got)
	}
	mgr.Finish(t.Context(), sessionID)
	if got := <-resumed; !got.Done || got.ComposingTokens != 0 {
		t.Fatalf("settled=%+v", got)
	}
	if got := mgr.StampMessage(sessionID, stamped); got.Status != api.MessageLiveStatusComplete || got.ComposingTokens != 0 {
		t.Fatalf("after retirement=%+v", got)
	}
}
