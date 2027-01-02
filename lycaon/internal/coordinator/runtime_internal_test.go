package coordinator_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubRuntimePolicy struct {
	toolpolicy.Engine
	label string
}

func (p stubRuntimePolicy) ListForPrompt(context.Context, *api.Session, string) ([]tools.ToolMeta, error) {
	return []tools.ToolMeta{{Name: p.label}}, nil
}

func TestRuntimePromptLoopRefreshesDeps(t *testing.T) {
	calls := 0
	current := stubRuntimePolicy{label: "policy-v1"}
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopDeps: func() promptloop.PromptLoopDeps {
			calls++
			return promptloop.PromptLoopDeps{
				Context: promptloop.ContextDeps{Policy: current},
			}
		},
	})
	first := rt.PromptLoop()
	if first == nil {
		t.Fatal("expected first loop")
	}
	if got, err := first.Context.Deps.Policy.ListForPrompt(t.Context(), nil, ""); err != nil || len(got) != 1 || got[0].Name != "policy-v1" {
		t.Fatalf("first loop policy = %+v, want policy-v1", got)
	}

	current = stubRuntimePolicy{label: "policy-v2"}
	second := rt.PromptLoop()
	if second == nil {
		t.Fatal("expected second loop")
	}
	if calls != 2 {
		t.Fatalf("loop deps calls = %d want 2", calls)
	}
	if got, err := second.Context.Deps.Policy.ListForPrompt(t.Context(), nil, ""); err != nil || len(got) != 1 || got[0].Name != "policy-v2" {
		t.Fatalf("second loop policy = %+v, want policy-v2", got)
	}
}
