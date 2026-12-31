package workeroutcomes

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

type stubTranscript struct{ messages []api.Message }

func (s stubTranscript) GetMessages(context.Context, string) ([]api.Message, error) {
	return s.messages, nil
}

func TestAffordancesForSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sess := &api.Session{ID: "coord-1"}
	first := time.Date(2026, 12, 12, 20, 0, 0, 0, time.UTC)
	second := first.Add(5 * time.Minute)

	t.Run("the current request dates the tools, also when compaction dropped it", func(t *testing.T) {
		t.Parallel()
		history := []api.Message{
			{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "first task", CreatedAt: first},
			{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "second task", CreatedAt: second},
			{ID: "late", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Visibility: api.MessageVisibilityInternal, CreatedAt: second.Add(time.Minute), WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "job-old"}},
		}
		compacted := []api.Message{{ID: "c1", Role: api.MessageRoleAssistant, CompactionCheckpoint: true, Content: "compacted summary"}}
		for name, window := range map[string][]api.Message{"whole": history, "compacted": compacted, "empty": nil} {
			var got time.Time
			st := NewState(StatePorts{TranscriptStore: stubTranscript{messages: history}})
			st.SetWorkerAffordances(func(_ context.Context, _ string, requestedAt time.Time) (AffordanceSnapshot, error) {
				got = requestedAt
				return AffordanceSnapshot{}, nil
			})
			if snap := st.AffordancesForSession(ctx, sess, window); !snap.ObservedKnown || !got.Equal(second) {
				t.Fatalf("%s window: requested at %v, snapshot %+v", name, got, snap)
			}
		}
	})

	t.Run("failed affordance read marks ObservationFailed and leaves ObservedKnown false", func(t *testing.T) {
		t.Parallel()
		st := NewState(StatePorts{})
		st.SetWorkerAffordances(func(context.Context, string, time.Time) (AffordanceSnapshot, error) {
			return AffordanceSnapshot{}, errors.New("db unavailable")
		})
		snap := st.AffordancesForSession(ctx, sess, nil)
		if !snap.ObservationFailed || snap.ObservedKnown || len(snap.Tools) != 0 {
			t.Fatalf("failed read snapshot = %+v, want ObservationFailed=true ObservedKnown=false", snap)
		}
	})
}
