package lifecycle

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type interruptedSessions struct {
	treeSessions
	err error
}

func (s *interruptedSessions) Get(ctx context.Context, id string) (*api.Session, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.treeSessions.Get(ctx, id)
}

// Work whose chat cannot be read is not admitted, whether or not that chat is
// stopping. The next attempt decides on the chat as it is then.
func TestWorkOfAnUnreadChatWaitsForTheRead(t *testing.T) {
	unread := errors.New("store unavailable")
	for _, stopping := range []bool{true, false} {
		for _, id := range []string{"chat", "worker", "nested"} {
			store := chatWithWorkers()
			gate := New(store)
			if stopping {
				gate.Begin("chat")
			}
			store.err = unread
			admit := func() error { t.Fatalf("%s admitted without knowing its chat", id); return nil }
			if err := gate.WithSessionTreeAdmission(t.Context(), id, admit); !errors.Is(err, unread) {
				t.Fatalf("admit %s: %v", id, err)
			}
			if _, err := gate.Capture(t.Context(), id); !errors.Is(err, unread) {
				t.Fatalf("capture a turn of %s: %v", id, err)
			}
			store.err = nil
			admitted := false
			err := gate.WithSessionTreeAdmission(t.Context(), id, func() error { admitted = true; return nil })
			if admitted == stopping || errors.Is(err, ErrStopping) != stopping {
				t.Fatalf("stopping %v: %s admitted %v, %v", stopping, id, admitted, err)
			}
		}
	}
}

// A turn that began knows its chat, so an outage neither hides a stop from it
// nor ends or delays it.
func TestARunningTurnSeesAStopWithoutTheStore(t *testing.T) {
	for _, id := range []string{"chat", "worker", "nested"} {
		store := chatWithWorkers()
		gate := New(store)
		token, err := gate.Capture(t.Context(), id)
		testutil.FailErr(t, "begin a turn", err)
		store.err = errors.New("store unavailable")
		for _, stopped := range []string{"another", "chat"} {
			flight, _ := gate.Begin(stopped)
			stopping, err := gate.InProgress(t.Context(), id)
			testutil.FailErr(t, "ask during a stop", err)
			if stopping != (stopped == "chat") || gate.MayDrain(token) == stopping {
				t.Fatalf("%s while %s stops: stopping %v", id, stopped, stopping)
			}
			gate.Finish(stopped, flight, nil)
			admitted := false
			err = gate.WithSessionTreeAdmission(t.Context(), id, func() error { admitted = true; return nil })
			if err != nil || !admitted {
				t.Fatalf("%s after the stop: admitted %v, %v", id, admitted, err)
			}
		}
		gate.Forget("chat")
		if _, err := gate.Capture(t.Context(), id); !errors.Is(err, store.err) {
			t.Fatalf("%s still counts as part of a deleted chat: %v", id, err)
		}
	}
}

func TestAnUnknownSessionIsNotTakenAsRunningDuringAStop(t *testing.T) {
	store := chatWithWorkers()
	store.err = errors.New("store unavailable")
	gate := New(store)
	stopping, err := gate.InProgress(t.Context(), "worker")
	testutil.FailErr(t, "ask while nothing stops", err)
	if stopping {
		t.Fatal("a stop is reported although none began")
	}
	gate.Begin("another")
	if _, err := gate.InProgress(t.Context(), "worker"); !errors.Is(err, store.err) {
		t.Fatalf("ask during a stop: %v", err)
	}
}

func chatWithWorkers() *interruptedSessions {
	return &interruptedSessions{treeSessions: treeSessions{
		"chat":   {ID: "chat"},
		"worker": {ID: "worker", ParentSessionID: "chat", RootSessionID: "chat"},
		"nested": {ID: "nested", ParentSessionID: "worker", RootSessionID: "chat"},
	}}
}
