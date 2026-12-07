package worker

import (
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestInstructWorkerQueuedStatesWorkerCardFact(t *testing.T) {
	f := newWorkerToolsFixture(t)
	// Fixture starts with surveyor running job-1, so instructing it queues onto the active round.
	effects := &tools.ToolInvocationOut{}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-queued"},
		Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
		Effects:  tools.InvocationEffects{Out: effects},
	}
	_, err := f.reg.Run(t.Context(), InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "also check imports"}, tctx)
	testutil.FailErr(t, "queued instruct_worker", err)
	if effects.Dispatch != nil {
		t.Fatalf("queued instruction should not set Dispatch: %+v", effects.Dispatch)
	}
	if len(effects.CardFacts) != 1 || effects.CardFacts[0].Kind != api.ActionFactWorker || effects.CardFacts[0].State != "queued" || effects.CardFacts[0].Role != "repo-researcher" {
		t.Fatalf("queued instruction card facts = %+v, want worker{role:repo-researcher, state:queued}", effects.CardFacts)
	}
}

func TestWorkerCancelStatesGracefulAndFinalCardFacts(t *testing.T) {
	t.Run("graceful cancel states cancellation_requested", func(t *testing.T) {
		f := newWorkerToolsFixture(t)
		graceful := workerresults.NewGracefulCancelRegistry()
		testutil.FailErr(t, "register cancel", RegisterWorkerCancelTool(f.reg, CancelToolDeps{
			Cancel:  &CancelService{Queue: f.queue, Graceful: graceful},
			Workers: f.ops,
		}))
		effects := &tools.ToolInvocationOut{}
		tctx := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-graceful"},
			Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
			Effects:  tools.InvocationEffects{Out: effects},
		}
		_, err := f.reg.Run(t.Context(), "worker_cancel", map[string]any{"worker": "surveyor", "reason": "changing plan"}, tctx)
		testutil.FailErr(t, "graceful worker_cancel", err)
		if len(effects.CardFacts) != 1 || effects.CardFacts[0].Kind != api.ActionFactResult || effects.CardFacts[0].Outcome != "cancellation_requested" {
			t.Fatalf("graceful cancel card facts = %+v, want result{outcome:cancellation_requested}", effects.CardFacts)
		}
	})

	t.Run("immediate cancel states canceled", func(t *testing.T) {
		f := newWorkerToolsFixture(t)
		testutil.FailErr(t, "register cancel", RegisterWorkerCancelTool(f.reg, CancelToolDeps{
			Cancel:  &CancelService{Queue: f.queue},
			Workers: f.ops,
		}))
		effects := &tools.ToolInvocationOut{}
		tctx := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-final"},
			Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
			Effects:  tools.InvocationEffects{Out: effects},
		}
		_, err := f.reg.Run(t.Context(), "worker_cancel", map[string]any{"worker": "surveyor", "reason": "done"}, tctx)
		testutil.FailErr(t, "immediate worker_cancel", err)
		if len(effects.CardFacts) != 1 || effects.CardFacts[0].Kind != api.ActionFactResult || effects.CardFacts[0].Outcome != "canceled" {
			t.Fatalf("immediate cancel card facts = %+v, want result{outcome:canceled}", effects.CardFacts)
		}
	})
}
