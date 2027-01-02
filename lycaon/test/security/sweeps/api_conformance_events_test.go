package sweeps

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// conformanceHostIDs answers whether an id names a registered project or
// chat; remember, when set, keeps every id registered so far, so an event
// about a resource the sweep deletes later still names a real one.
type conformanceHostIDs struct {
	project  func(ctx context.Context, id string) (bool, error)
	session  func(ctx context.Context, id string) (bool, error)
	remember func(ctx context.Context)
}

// checkEventScopes: every event scoped to a project carries a UUID naming a
// registered project, and every chat-scoped event also names a real chat.
func (s *conformanceSweep) checkEventScopes(published []wire.EventEnvelope, ids conformanceHostIDs) {
	ctx := context.Background()
	for _, env := range published {
		topic, scope := string(env.Topic), env.Scope
		switch scope.Kind {
		case wire.EventScopeProject, wire.EventScopeSession:
			s.checkScopeID(ctx, topic, "project_id", scope.ProjectID, ids.project)
		case wire.EventScopeDevice:
			if scope.ProjectID != "" || scope.SessionID != "" {
				s.findings.add(ruleEventScopesAreHostIDs, topic, "device scope", "carries project %q session %q", scope.ProjectID, scope.SessionID)
			}
		default:
			s.findings.add(ruleEventScopesAreHostIDs, topic, "scope", "unknown scope kind %q", scope.Kind)
		}
		if scope.Kind == wire.EventScopeSession {
			s.checkScopeID(ctx, topic, "session_id", scope.SessionID, ids.session)
		}
	}
}

func (s *conformanceSweep) checkScopeID(ctx context.Context, topic, field, id string, exists func(context.Context, string) (bool, error)) {
	if _, err := uuid.Parse(id); err != nil {
		s.findings.add(ruleEventScopesAreHostIDs, topic, "scope "+field, "%q is not a UUID", id)
		return
	}
	s.outcomes.mu.Lock()
	created := s.outcomes.created[id]
	s.outcomes.mu.Unlock()
	ok, err := exists(ctx, id)
	ok = ok || created
	switch {
	case err != nil:
		s.findings.add(ruleEventScopesAreHostIDs, topic, "scope "+field, "could not look up %s: %v", id, err)
	case !ok:
		s.findings.add(ruleEventScopesAreHostIDs, topic, "scope "+field, "%s names nothing the host registered", id)
	}
}

// conformanceHostLookup reads the durable store the server writes.
func conformanceHostLookup(t *testing.T, h *wiring.Harness) conformanceHostIDs {
	t.Helper()
	var mu sync.Mutex
	remembered := map[string]bool{}
	exists := func(table string) func(context.Context, string) (bool, error) {
		return func(ctx context.Context, id string) (bool, error) {
			mu.Lock()
			known := remembered[table+"/"+id]
			mu.Unlock()
			if known {
				return true, nil
			}
			var found bool
			err := h.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE id = ?)`, id).Scan(&found)
			return found, err
		}
	}
	remember := func(ctx context.Context) {
		for _, table := range []string{"projects", "sessions"} {
			func() {
				rows, err := h.DB.QueryContext(ctx, `SELECT id FROM `+table)
				testutil.FailErr(t, "list registered "+table, err)
				defer func() { _ = rows.Close() }()
				for rows.Next() {
					var id string
					testutil.FailErr(t, "read a registered id", rows.Scan(&id))
					mu.Lock()
					remembered[table+"/"+id] = true
					mu.Unlock()
				}
				testutil.FailErr(t, "list registered "+table, rows.Err())
			}()
		}
	}
	return conformanceHostIDs{project: exists("projects"), session: exists("sessions"), remember: remember}
}

// conformanceEventCapture records every event the hub delivers while the
// sweep runs.
type conformanceEventCapture struct {
	hub           *events.MemoryHub
	unsubscribe   func()
	done          chan struct{}
	mu            sync.Mutex
	events        []wire.EventEnvelope
	stopMarkerID  string
	sawStopMarker bool
}

func startConformanceEventCapture(t *testing.T, hub *events.MemoryHub) *conformanceEventCapture {
	t.Helper()
	return newConformanceEventCapture(t, hub, nil)
}

func newConformanceEventCapture(t *testing.T, hub *events.MemoryHub, onFirstEvent func()) *conformanceEventCapture {
	t.Helper()
	ch, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe to every event", err)
	c := &conformanceEventCapture{hub: hub, unsubscribe: unsubscribe, done: make(chan struct{})}
	go func() {
		defer close(c.done)
		first := true
		for env := range ch {
			if first && onFirstEvent != nil {
				first = false
				onFirstEvent()
			}
			c.mu.Lock()
			if c.stopMarkerID != "" && env.EventID == c.stopMarkerID {
				c.sawStopMarker = true
			} else {
				c.events = append(c.events, env)
			}
			c.mu.Unlock()
		}
	}()
	t.Cleanup(unsubscribe)
	return c
}

// finish publishes a final marker event, closes the subscription, waits for
// the reader to drain, and reports whether the capture received the marker.
// A subscriber dropped by the hub on overflow never receives the marker.
func (c *conformanceEventCapture) finish(ctx context.Context, afterUnsubscribe func()) ([]wire.EventEnvelope, bool, error) {
	markerID := uuid.NewString()
	c.mu.Lock()
	c.stopMarkerID = markerID
	c.mu.Unlock()
	if err := c.hub.Publish(ctx, wire.EventTopicAttention, events.PublishKey{EventID: markerID}, map[string]string{"conformance_stop_marker": markerID}); err != nil {
		c.unsubscribe()
		if afterUnsubscribe != nil {
			afterUnsubscribe()
		}
		<-c.done
		return nil, false, err
	}
	c.unsubscribe()
	if afterUnsubscribe != nil {
		afterUnsubscribe()
	}
	<-c.done
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.sawStopMarker {
		return nil, false, nil
	}
	return append([]wire.EventEnvelope(nil), c.events...), true, nil
}

// stop ends the capture and returns every event. The hub closes a subscriber
// whose buffer overflows; a capture that ended early would silently miss
// events, so it fails the sweep.
func (c *conformanceEventCapture) stop(t *testing.T) []wire.EventEnvelope {
	t.Helper()
	got, ok, err := c.finish(t.Context(), nil)
	testutil.FailErr(t, "publish conformance stop marker", err)
	if !ok {
		t.Fatal("the event capture fell behind and the hub dropped it")
	}
	return got
}

func TestConformanceEventCaptureDetectsOverflowBeforeDrain(t *testing.T) {
	t.Parallel()
	hub := events.NewMemoryHub()
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	capture := newConformanceEventCapture(t, hub, func() {
		close(entered)
		<-release
	})
	projectID := "00000000-0000-4000-8000-000000000001"
	testutil.FailErr(t, "publish first event", hub.Publish(t.Context(), wire.EventTopicProject, events.PublishKey{Project: projectID}, map[string]int{"i": 0}))
	<-entered

	// Fill past SubscriberBufferSize while the reader is blocked so the hub
	// drops the subscriber while buffered events remain unread.
	for i := 1; i <= events.SubscriberBufferSize+4; i++ {
		testutil.FailErr(t, "publish", hub.Publish(t.Context(), wire.EventTopicProject, events.PublishKey{Project: projectID}, map[string]int{"i": i}))
	}

	_, ok, err := capture.finish(t.Context(), unblock)
	testutil.FailErr(t, "finish overflowed capture", err)
	if ok {
		t.Fatal("conformanceEventCapture.finish reported complete after subscriber buffer overflow")
	}

	// Control: a non-overflowing capture receives the stop marker and succeeds.
	healthy := startConformanceEventCapture(t, hub)
	testutil.FailErr(t, "publish control event", hub.Publish(t.Context(), wire.EventTopicProject, events.PublishKey{Project: projectID}, map[string]int{"i": 999}))
	got := healthy.stop(t)
	if len(got) != 1 {
		t.Fatalf("healthy capture events = %d, want 1", len(got))
	}
}
