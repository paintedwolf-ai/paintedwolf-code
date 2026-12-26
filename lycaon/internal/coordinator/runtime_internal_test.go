package coordinator_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRuntimePromptLoopRefreshesDeps(t *testing.T) {
	calls := 0
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopDeps: func() promptloop.PromptLoopDeps {
			calls++
			return promptloop.PromptLoopDeps{}
		},
	})
	if rt.PromptLoop() == nil {
		t.Fatal("expected loop")
	}
	if calls != 1 {
		t.Fatalf("loop deps calls = %d want 1", calls)
	}
}

func TestRuntimeProjectionPropagatesRefreshRoundMachineError(t *testing.T) {
	wantErr := errors.New("project root read failed")
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopDeps: func() promptloop.PromptLoopDeps {
			return promptloop.PromptLoopDeps{
				Context: promptloop.ContextDeps{
					RefreshRoundMachine: func(context.Context, *api.Session, string) (inject.Machine, error) {
						return inject.Machine{}, wantErr
					},
				},
			}
		},
	})
	sess := &api.Session{ID: "coord-1", ProjectID: "proj-1"}
	if _, err := rt.ProjectTurnTools(t.Context(), sess, nil, inject.CoordinatorTurnFrame{}); !errors.Is(err, wantErr) {
		t.Fatalf("ProjectTurnTools err = %v, want %v", err, wantErr)
	}
	if _, err := rt.TurnReader(t.Context(), sess, nil, inject.CoordinatorTurnFrame{}); !errors.Is(err, wantErr) {
		t.Fatalf("TurnReader err = %v, want %v", err, wantErr)
	}
}
