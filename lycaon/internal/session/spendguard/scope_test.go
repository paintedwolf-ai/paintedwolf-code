package spendguard

import (
	"context"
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

func (oneDollar) Effective(context.Context, *api.Session) (settings.SessionLimits, error) {
	return settings.SessionLimits{SpendCeilingEnabled: true, SessionSpendCeilingUSD: 1}, nil
}

// The ceiling of a chat holds for every worker in it, at any depth.
func TestAWorkersCeilingIsItsChats(t *testing.T) {
	guard := New(oneDollar{}, chatSpend{"chat": 2_000_000_000, "worker": 1, "nested": 1})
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
	}
	if state, err := guard.State(t.Context(), "lost", &api.Session{ID: "lost", ParentSessionID: "worker"}); err == nil {
		t.Errorf("a worker that names no chat answers %+v", state)
	}
}
