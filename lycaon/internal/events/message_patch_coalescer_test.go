package events

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMessagePatchCoalescerCoalescesBursts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewMemoryHub()
		pub := &Publisher{Hub: hub}
		ctx := context.Background()

		ch, unsub, err := hub.Subscribe(ctx, Subscription{Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003", Viewer: testutil.HostOwner()})
		testutil.FailErr(t, "hub.Subscribe failed", err)
		defer unsub()

		key := PublishKey{Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003", Session: "sess-1"}
		for i := 1; i <= 5; i++ {
			pub.PublishMessagePatch(ctx, key.Project, key.Session, api.Message{
				ID:      "msg-1",
				Role:    api.MessageRoleAssistant,
				Content: fmt.Sprintf("partial-%d", i),
			})
		}

		time.Sleep(DebounceMessagePatch)
		synctest.Wait()

		select {
		case envelope := <-ch:
			if envelope.Topic != api.EventTopicMessage {
				t.Fatalf("topic = %q want message", envelope.Topic)
			}
			var ev api.MessageEvent
			if err := json.Unmarshal(envelope.Data, &ev); err != nil {
				testutil.FailErr(t, "unmarshal JSON document", err)
			}
			if ev.Message.Content != "partial-5" {
				t.Fatalf("content = %q, want partial-5", ev.Message.Content)
			}
		case <-t.Context().Done():
			t.Fatal("timeout waiting for coalesced patch")
		}

		time.Sleep(2 * DebounceMessagePatch)
		synctest.Wait()

		select {
		case envelope := <-ch:
			t.Fatalf("unexpected extra event: %+v", envelope)
		default:
		}
	})
}

func TestMessagePatchCoalescerStaleTimerDoesNotExtractReplacementEarly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewMemoryHub()
		ctx := context.Background()
		const project = "84a676a3-ccd2-5967-97ed-fd384c0b9003"

		ch, unsub, err := hub.Subscribe(ctx, Subscription{Project: project, Viewer: testutil.HostOwner()})
		testutil.FailErr(t, "hub.Subscribe failed", err)
		defer unsub()

		firstFired := make(chan struct{})
		releaseFirst := make(chan struct{})
		var once sync.Once
		c := newMessagePatchCoalescer(hub)
		c.onTimerFire = func() {
			once.Do(func() {
				close(firstFired)
				<-releaseFirst
			})
		}

		key := PublishKey{Project: project, Session: "sess-1"}
		c.schedule(ctx, key, api.MessageEvent{
			Message: api.Message{ID: "msg-1", Role: api.MessageRoleAssistant, Content: "first-patch"},
		})

		time.Sleep(DebounceMessagePatch)
		<-firstFired

		// Replace while the expired first timer callback is still waiting to acquire the mutex.
		c.schedule(ctx, key, api.MessageEvent{
			Message: api.Message{ID: "msg-1", Role: api.MessageRoleAssistant, Content: "latest-patch"},
		})
		close(releaseFirst)
		synctest.Wait()

		select {
		case envelope := <-ch:
			t.Fatalf("stale timer callback delivered replacement early: %+v", envelope)
		default:
		}

		time.Sleep(DebounceMessagePatch)
		synctest.Wait()

		select {
		case envelope := <-ch:
			var ev api.MessageEvent
			testutil.FailErr(t, "unmarshal replacement patch", json.Unmarshal(envelope.Data, &ev))
			if ev.Message.Content != "latest-patch" {
				t.Fatalf("content = %q, want latest-patch", ev.Message.Content)
			}
		default:
			t.Fatal("replacement patch was not delivered after its debounce window")
		}

		time.Sleep(2 * DebounceMessagePatch)
		synctest.Wait()
		select {
		case extra := <-ch:
			t.Fatalf("unexpected extra event after replacement delivery: %+v", extra)
		default:
		}
	})
}

func TestMessagePatchCoalescerSurvivesCallerContextCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewMemoryHub()
		pub := &Publisher{Hub: hub}

		ch, unsub, err := hub.Subscribe(context.Background(), Subscription{Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003", Viewer: testutil.HostOwner()})
		testutil.FailErr(t, "hub.Subscribe failed", err)
		defer unsub()

		turnCtx, cancel := context.WithCancel(context.Background())
		pub.PublishMessagePatch(turnCtx, "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.Message{
			ID:      "msg-1",
			Role:    api.MessageRoleAssistant,
			Content: "partial before stop",
		})
		// Cancel before the debounce fires.
		cancel()
		time.Sleep(DebounceMessagePatch)
		synctest.Wait()

		select {
		case envelope := <-ch:
			if envelope.Topic != api.EventTopicMessage {
				t.Fatalf("topic = %q want message", envelope.Topic)
			}
			var ev api.MessageEvent
			if err := json.Unmarshal(envelope.Data, &ev); err != nil {
				testutil.FailErr(t, "unmarshal JSON document", err)
			}
			if ev.Message.Content != "partial before stop" {
				t.Fatalf("content = %q", ev.Message.Content)
			}
		case <-t.Context().Done():
			t.Fatal("debounced patch was dropped after caller context cancellation")
		}
	})
}

func TestPublishSessionIdleFlushesPendingMessagePatchesFirst(t *testing.T) {
	hub := NewMemoryHub()
	pub := &Publisher{Hub: hub}
	ctx := context.Background()

	ch, unsub, err := hub.Subscribe(ctx, Subscription{Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003", Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "hub.Subscribe failed", err)
	defer unsub()

	pub.PublishMessagePatch(ctx, "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.Message{
		ID:      "msg-1",
		Role:    api.MessageRoleAssistant,
		Content: "final streaming chunk",
	})
	pub.PublishSession(ctx, "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.SessionStatusIdle, "preview")

	first := testutil.Receive(t, "message patch before idle", ch)
	if first.Topic != api.EventTopicMessage {
		t.Fatalf("first envelope topic = %q want message (idle must trail)", first.Topic)
	}
	var msg api.MessageEvent
	if err := json.Unmarshal(first.Data, &msg); err != nil {
		testutil.FailErr(t, "unmarshal message envelope", err)
	}
	if msg.Message.Content != "final streaming chunk" {
		t.Fatalf("message content = %q want final streaming chunk", msg.Message.Content)
	}

	second := testutil.Receive(t, "idle event after message patch", ch)
	if second.Topic != api.EventTopicSession {
		t.Fatalf("second envelope topic = %q want session", second.Topic)
	}
}

func TestPublishSessionHostErrorFlushesPendingMessagePatchesFirst(t *testing.T) {
	hub := NewMemoryHub()
	pub := &Publisher{Hub: hub}
	ctx := context.Background()

	ch, unsub, err := hub.Subscribe(ctx, Subscription{Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003", Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "hub.Subscribe failed", err)
	defer unsub()

	pub.PublishMessagePatch(ctx, "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.Message{
		ID:      "msg-1",
		Role:    api.MessageRoleAssistant,
		Content: "trailing chunk before host error",
	})
	pub.PublishSessionHostError(ctx, "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.SessionHostError{Code: "TEST_HOST_ERROR"})

	first := testutil.Receive(t, "message patch before host error", ch)
	if first.Topic != api.EventTopicMessage {
		t.Fatalf("first envelope topic = %q want message (host_error must trail)", first.Topic)
	}
	second := testutil.Receive(t, "host-error event after message patch", ch)
	if second.Topic != api.EventTopicSession {
		t.Fatalf("second envelope topic = %q want session", second.Topic)
	}
}

func TestCoalescerFlushSessionLeavesOtherSessionsPending(t *testing.T) {
	hub := NewMemoryHub()
	pub := &Publisher{Hub: hub}
	ctx := context.Background()

	pub.PublishMessagePatch(ctx, "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.Message{
		ID: "msg-1", Role: api.MessageRoleAssistant, Content: "sess-1 pending",
	})
	pub.PublishMessagePatch(ctx, "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-other", api.Message{
		ID: "msg-other", Role: api.MessageRoleAssistant, Content: "sess-other pending",
	})

	c := pub.messagePatchCoalescer()
	if c == nil {
		t.Fatal("coalescer not initialized")
	}
	c.flushSession(ctx, "sess-1")

	c.mu.Lock()
	_, sess1Pending := c.pending[messagePatchKey(PublishKey{Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003", Session: "sess-1"}, "msg-1")]
	_, otherPending := c.pending[messagePatchKey(PublishKey{Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003", Session: "sess-other"}, "msg-other")]
	c.mu.Unlock()

	if sess1Pending {
		t.Fatal("sess-1 patch still pending after flushSession(sess-1)")
	}
	if !otherPending {
		t.Fatal("sess-other patch was drained by flushSession(sess-1) — must remain coalescing")
	}
}

type blockingMessageHub struct {
	EventHub
	entered chan struct{}
	release chan struct{}
}

func (b *blockingMessageHub) Publish(ctx context.Context, topic api.EventTopic, key PublishKey, data any) error {
	if topic == api.EventTopicMessage {
		close(b.entered)
		<-b.release
	}
	return b.EventHub.Publish(ctx, topic, key, data)
}

func TestMessagePatchFlushSessionWaitsForInFlightTimerDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := NewMemoryHub()
		hub := &blockingMessageHub{
			EventHub: inner,
			entered:  make(chan struct{}),
			release:  make(chan struct{}),
		}
		c := newMessagePatchCoalescer(hub)
		ctx := context.Background()

		c.schedule(ctx, PublishKey{
			Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003",
			Session: "sess-1",
		}, api.MessageEvent{
			Message: api.Message{ID: "msg-1", Role: api.MessageRoleAssistant, Content: "late patch"},
		})

		time.Sleep(DebounceMessagePatch)
		<-hub.entered

		flushDone := make(chan struct{})
		go func() {
			defer close(flushDone)
			c.flushSession(ctx, "sess-1")
		}()
		synctest.Wait()

		select {
		case <-flushDone:
			close(hub.release)
			synctest.Wait()
			t.Fatal("flushSession returned while timer-triggered message patch delivery was still in flight")
		default:
		}

		close(hub.release)
		<-flushDone
	})
}

func TestMessagePatchConcurrentFlushSessionWaitsForFirstFlushDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := NewMemoryHub()
		hub := &blockingMessageHub{
			EventHub: inner,
			entered:  make(chan struct{}),
			release:  make(chan struct{}),
		}
		c := newMessagePatchCoalescer(hub)
		ctx := context.Background()

		c.schedule(ctx, PublishKey{
			Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003",
			Session: "sess-1",
		}, api.MessageEvent{
			Message: api.Message{ID: "msg-1", Role: api.MessageRoleAssistant, Content: "flushed patch"},
		})

		firstDone := make(chan struct{})
		go func() {
			defer close(firstDone)
			c.flushSession(ctx, "sess-1")
		}()
		<-hub.entered

		secondDone := make(chan struct{})
		go func() {
			defer close(secondDone)
			c.flushSession(ctx, "sess-1")
		}()
		synctest.Wait()

		select {
		case <-secondDone:
			close(hub.release)
			<-firstDone
			t.Fatal("second flushSession returned while first flushSession delivery was still in flight")
		default:
		}

		close(hub.release)
		<-firstDone
		<-secondDone
	})
}
