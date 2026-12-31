package anchor_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every session notice reaches exactly the sessions its bindings name, and an
// unread session gets only those that name none.
func TestNoticesGoToTheSessionsTheirBindingsName(t *testing.T) {
	reg := loadTestRegistry(t)
	sessions := func(_ context.Context, id string) (*api.Session, error) {
		switch id {
		case "chat":
			return &api.Session{ID: id}, nil
		case "worker":
			return &api.Session{ID: id, ParentSessionID: "chat"}, nil
		}
		return nil, errors.New("not readable")
	}
	surfaces := map[string]string{"chat": "coordinator", "worker": "worker", "unread": ""}
	limited, open := 0, 0
	seen := map[anchor.ID]bool{}
	for _, b := range reg.AllInform() {
		id := b.On
		if seen[id] {
			continue
		}
		seen[id] = true
		bindings := reg.BindingsOn(id)
		if slices.ContainsFunc(bindings, func(b *anchor.Binding) bool {
			s := b.Selector
			return s.Surface == "phase" || s.Phase != nil || s.Workflow != nil || s.Tool != nil || b.When != "" ||
				len(s.Tools)+len(s.Profiles)+len(s.Surfaces)+len(s.SessionPosture) > 0
		}) {
			continue
		}
		for session, surface := range surfaces {
			want := slices.ContainsFunc(bindings, func(b *anchor.Binding) bool {
				return b.IsInform() && b.Render != "" && (b.Selector.Surface == "" || b.Selector.Surface == surface)
			})
			if want {
				open++
			} else {
				limited++
			}
			kicks := &kick.KickEngine{}
			bus := anchor.NewBus(kicks)
			bus.SetSessions(sessions)
			bus.Emit(t.Context(), session, id, anchor.Envelope{})
			if got, queued := kicks.PeekPendingKickID(session); queued != want {
				t.Errorf("%s for %s: queued %t (%q), want %t", id, session, queued, got, want)
			}
		}
	}
	if limited == 0 || open == 0 {
		t.Fatalf("checked %d limited and %d open deliveries, want both", limited, open)
	}
}
