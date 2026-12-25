package stream

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestLiveStreamStopsAdvertisingActiveBeforeTerminalFanout(t *testing.T) {
	mgr := New()
	sessionID := "sess-finishing"
	messageID := "live-finishing"
	mgr.SetActive(sessionID, messageID, 1)

	hub := mgr.hub
	hub.mu.Lock()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		mgr.Finish(sessionID)
	}()

	for mgr.ActiveMessageID(sessionID) != "" {
		if t.Context().Err() != nil {
			hub.mu.Unlock()
			t.Fatal("stream stayed active while terminal fanout was blocked")
		}
		time.Sleep(time.Millisecond)
	}
	hub.mu.Unlock()
	<-finished
}

func TestLiveStreamDoneAndUnsubscribeAreSynchronized(t *testing.T) {
	const attempts = 1_000
	for i := 0; i < attempts; i++ {
		mgr := New()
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
			mgr.Finish(sessionID)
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
		subscribers, latest := len(mgr.hub.subs), len(mgr.hub.composing)
		mgr.hub.mu.Unlock()
		if subscribers != 0 || latest != 0 {
			t.Fatalf("attempt %d: hub kept %d subscriptions and %d counts", i, subscribers, latest)
		}
	}
}

// Generation can pause after any count, so a reader that fell behind still ends
// at the newest one, also when the text begins and the count ends.
func TestASlowReaderEndsAtTheNewestCount(t *testing.T) {
	const sessionID, messageID = "chat", "draft"
	for missed := 1; missed <= 24; missed++ {
		for _, textBegins := range []bool{false, true} {
			mgr := New()
			ch, unsubscribe := mgr.Subscribe(messageID)
			for i := range missed {
				mgr.CacheComposing(sessionID, messageID, 16*(i+1))
			}
			want := 16 * missed
			if textBegins {
				mgr.CacheLive(sessionID, messageID, "", nil, want)
				want = 0
			}
			var last Frame
			for len(ch) > 0 {
				last = <-ch
			}
			unsubscribe()
			if last.Done || last.ComposingTokens != want {
				t.Fatalf("after %d counts, text begins %t: the reader stands at %+v, want %d", missed, textBegins, last, want)
			}
		}
	}
}

func TestAFullSubscriptionStillEnds(t *testing.T) {
	mgr := New()
	const sessionID, messageID = "chat", "draft"
	ch, unsubscribe := mgr.Subscribe(messageID)
	defer unsubscribe()
	for i := range cap(ch) + 1 {
		mgr.CacheComposing(sessionID, messageID, 16*(i+1))
	}
	mgr.Finish(sessionID)
	if frame := <-ch; !frame.Done {
		t.Fatalf("frame = %+v, want the end of the stream", frame)
	}
}

func TestComposingProgressReconnectAndRetirement(t *testing.T) {
	mgr := New()
	const sessionID, messageID = "chat", "draft"
	ch, unsubscribe := mgr.Subscribe(messageID)
	defer unsubscribe()
	mgr.CacheComposing(sessionID, messageID, 1)
	first := <-ch
	if first.ComposingTokens != 1 {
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
	mgr.Finish(sessionID)
	if got := <-resumed; !got.Done || got.ComposingTokens != 0 {
		t.Fatalf("settled=%+v", got)
	}
	if got := mgr.StampMessage(sessionID, stamped); got.Status != api.MessageLiveStatusComplete || got.ComposingTokens != 0 {
		t.Fatalf("after retirement=%+v", got)
	}
}

// A reader that has not yet taken Done from an ended attempt still receives
// Done when a new attempt starts under the same message ID, while a reader
// subscribed for the new attempt receives its counts and its own Done.
func TestDoneBelongsToTheEndedAttempt(t *testing.T) {
	const sessionID, messageID = "chat", "draft"
	mgr := New()

	first, unsubFirst := mgr.Subscribe(messageID)
	mgr.SetActive(sessionID, messageID, 1)
	mgr.CacheComposing(sessionID, messageID, 32)
	mgr.Finish(sessionID)

	second, unsubSecond := mgr.Subscribe(messageID)
	defer unsubSecond()
	mgr.SetActive(sessionID, messageID, 2)
	mgr.CacheComposing(sessionID, messageID, 64)

	if frame := <-first; !frame.Done || frame.ComposingTokens != 0 {
		t.Fatalf("first reader got %+v, want Done from ended attempt", frame)
	}
	select {
	case extra := <-first:
		t.Fatalf("first reader received extra frame %+v from new attempt", extra)
	default:
	}

	if frame := <-second; frame.Done || frame.ComposingTokens != 64 {
		t.Fatalf("second reader got %+v, want count 64 from new attempt", frame)
	}

	// Unsubscribing the already-removed reader must be harmless and not disturb the new attempt.
	unsubFirst()
	mgr.Finish(sessionID)
	if frame := <-second; !frame.Done {
		t.Fatalf("second reader got %+v, want Done", frame)
	}
}
