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

// A worker whose chat cannot be read does not start beside a stop of that
// chat, and starts once the read works and the stop is over.
func TestWorkOfAnUnreadChatWaitsForTheRead(t *testing.T) {
	unread := errors.New("store unavailable")
	store := &interruptedSessions{treeSessions: treeSessions{
		"chat":   {ID: "chat"},
		"worker": {ID: "worker", ParentSessionID: "chat", RootSessionID: "chat"},
		"nested": {ID: "nested", ParentSessionID: "worker", RootSessionID: "chat"},
	}}
	gate := New(store)
	flight, _ := gate.Begin("chat")
	for _, stopping := range []bool{true, false} {
		if !stopping {
			gate.Finish("chat", flight, nil)
		}
		for _, id := range []string{"chat", "worker", "nested"} {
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

// The question alone answers "no" without a read only while nothing stops.
func TestAStopUnderWayIsNeverDeniedByAFailedRead(t *testing.T) {
	unread := errors.New("store unavailable")
	store := &interruptedSessions{treeSessions: treeSessions{"other": {ID: "other"}}, err: unread}
	gate := New(store)
	stopping, err := gate.InProgress(t.Context(), "other")
	testutil.FailErr(t, "ask while nothing stops", err)
	if stopping {
		t.Fatal("a stop is reported although none began")
	}
	flight, _ := gate.Begin("chat")
	if _, err := gate.InProgress(t.Context(), "other"); !errors.Is(err, unread) {
		t.Fatalf("ask during a stop: %v", err)
	}
	store.err = nil
	stopping, err = gate.InProgress(t.Context(), "other")
	testutil.FailErr(t, "ask with the store back", err)
	if stopping {
		t.Fatal("another chat's stop counts for this one")
	}
	gate.Finish("chat", flight, nil)
}
