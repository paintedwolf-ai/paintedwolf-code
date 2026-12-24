package spendguard

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type chatSpend map[string]int64

func (c chatSpend) Summary(_ context.Context, _ api.CostScope, id, _ string) (api.CostSummary, error) {
	return api.CostSummary{EstimatedNanoUsd: c[id], EstimateCoverage: api.CostEstimateComplete}, nil
}
func (chatSpend) ClaimSpendWarning(context.Context, string, float64) (bool, error) { return true, nil }
func (chatSpend) ClearSpendWarning(context.Context, string) error                  { return nil }

type oneDollar struct{}

func (oneDollar) Effective(context.Context, *api.Session) settings.SessionLimits {
	return settings.SessionLimits{SpendCeilingEnabled: true, SessionSpendCeilingUSD: 1}
}

type unreadSessions struct{}

func (unreadSessions) Get(context.Context, string) (*api.Session, error) {
	return nil, errors.New("store unavailable")
}

// The ceiling of a chat holds for every worker in it. A caller that knows the
// worker needs no read; one that has only its id does not guess.
func TestAWorkersCeilingIsItsChats(t *testing.T) {
	guard := New(unreadSessions{}, oneDollar{}, chatSpend{"chat": 2_000_000_000, "worker": 1, "nested": 1})
	for _, sess := range []*api.Session{
		{ID: "chat"},
		{ID: "worker", ParentSessionID: "chat", RootSessionID: "chat"},
		{ID: "nested", ParentSessionID: "worker", RootSessionID: "chat"},
	} {
		state, err := guard.State(t.Context(), sess.ID, sess)
		testutil.FailErr(t, "read the ceiling", err)
		if !state.Reached {
			t.Errorf("%s spends past the ceiling of its chat", sess.ID)
		}
		if state, err := guard.State(t.Context(), sess.ID, nil); err == nil {
			t.Errorf("%s: an unread chat answers %+v", sess.ID, state)
		}
	}
}
