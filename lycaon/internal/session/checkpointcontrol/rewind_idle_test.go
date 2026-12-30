package checkpointcontrol

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcerewind"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRewindRefusalTellsATurnFromWorkersAndUnknownState(t *testing.T) {
	workers := 0
	unknown := false
	rewinds := &Rewinds{runtime: Runtime{WorkersInFlight: func(context.Context, *api.Session) (int, bool) {
		return workers, unknown
	}}}
	for _, tc := range []struct {
		status          api.SessionStatus
		workers         int
		unknown         bool
		refused, worker bool
	}{
		{status: api.SessionStatusIdle},
		{status: api.SessionStatusBusy, workers: 1, refused: true},
		{status: api.SessionStatusIdle, workers: 1, refused: true, worker: true},
		{status: api.SessionStatusIdle, workers: 0, unknown: true, refused: true, worker: false},
	} {
		workers = tc.workers
		unknown = tc.unknown
		err := rewinds.assertRewindIdle(t.Context(), &api.Session{Status: tc.status})
		if errors.Is(err, ErrSessionNotIdle) != tc.refused || errors.Is(err, ErrWorkersInFlight) != tc.worker {
			t.Errorf("%s with %d workers (unknown=%v): %v", tc.status, tc.workers, tc.unknown, err)
		}
	}
}

func TestRewindPlanDigestBindsSessionAnchorAndMode(t *testing.T) {
	msgs := []api.Message{
		{ID: "msg-1", Seq: 1},
		{ID: "msg-2", Seq: 2},
	}
	op := &sourcerewind.Operation{}

	d1, err := rewindPlanDigest("sess-a", "msg-2", rewindModeBeforeTurn, msgs, op)
	if err != nil {
		t.Fatalf("digest msg-2: %v", err)
	}
	dEarlier, err := rewindPlanDigest("sess-a", "msg-1", rewindModeBeforeTurn, msgs, op)
	if err != nil {
		t.Fatalf("digest msg-1: %v", err)
	}
	if d1 == dEarlier {
		t.Fatalf("plan digest ignored anchor message ID: %s == %s", d1, dEarlier)
	}
	dOtherSession, err := rewindPlanDigest("sess-b", "msg-2", rewindModeBeforeTurn, msgs, op)
	if err != nil {
		t.Fatalf("digest sess-b: %v", err)
	}
	if d1 == dOtherSession {
		t.Fatalf("plan digest ignored session ID: %s == %s", d1, dOtherSession)
	}
	dOtherMode, err := rewindPlanDigest("sess-a", "msg-2", "after_turn", msgs, op)
	if err != nil {
		t.Fatalf("digest other mode: %v", err)
	}
	if d1 == dOtherMode {
		t.Fatalf("plan digest ignored mode: %s == %s", d1, dOtherMode)
	}
}
