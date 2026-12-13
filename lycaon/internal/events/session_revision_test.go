package events

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// Clients apply session snapshots newest revision first, so every session
// event the hub delivers carries a revision and one that lacks it is refused.
func TestDeliveredSessionEventsCarryIncreasingRevisions(t *testing.T) {
	pub, hub, ch, unsub := testPublisher(t)
	defer unsub()
	ctx := context.Background()
	const project = "84a676a3-ccd2-5967-97ed-fd384c0b9003"

	published := 0
	for _, status := range api.AllSessionStatusValues() {
		pub.PublishSession(ctx, project, "sess-1", status, "")
		published++
	}
	pub.PublishSessionIdle(ctx, project, "sess-1", "", api.SessionIdleDispositionTurnError)
	published++
	pub.PublishSessionHostError(ctx, project, "sess-1", api.NewSessionHostError(api.NoticeCodeSessionPreparationFailed))
	published++

	direct := hub.Publish(ctx, api.EventTopicSession, PublishKey{Project: project, Session: "sess-1"},
		api.SessionEvent{ID: "sess-1", ProjectID: project, Action: api.SessionEventActionUpdated, Status: api.SessionStatusIdle})
	if !errors.Is(direct, PublishRefusalSessionRevisionMissing) {
		t.Fatalf("unrevisioned session publish = %v, want %q", direct, PublishRefusalSessionRevisionMissing)
	}
	hub.FlushDebounced()

	var last uint64
	delivered := 0
	for {
		select {
		case envelope := <-ch:
			if envelope.Topic != api.EventTopicSession {
				continue
			}
			delivered++
			if envelope.EntityRevision <= last {
				t.Fatalf("session event %d revision %d follows %d", delivered, envelope.EntityRevision, last)
			}
			last = envelope.EntityRevision
		default:
			if delivered != published {
				t.Fatalf("delivered %d session events, want the %d revisioned publishes", delivered, published)
			}
			return
		}
	}
}
