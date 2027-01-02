package workeroutcomes

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestAffordancesForSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sess := &api.Session{ID: "coord-1"}
	t.Run("failed affordance read marks ObservationFailed and leaves ObservedKnown false", func(t *testing.T) {
		t.Parallel()
		st := NewState(StatePorts{})
		st.SetWorkerAffordances(func(context.Context, string) (AffordanceSnapshot, error) {
			return AffordanceSnapshot{}, errors.New("db unavailable")
		})
		snap := st.AffordancesForSession(ctx, sess)
		if !snap.ObservationFailed || snap.ObservedKnown || len(snap.ObservedRounds) != 0 {
			t.Fatalf("failed read snapshot = %+v, want ObservationFailed=true ObservedKnown=false", snap)
		}
	})
}
