package promptloop

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type workerToolPlanTestLister struct {
	metas      []tools.ToolMeta
	lastFilter platform.ToolFilter
}

func (l *workerToolPlanTestLister) Invoke(context.Context, string, map[string]any, tools.ToolContext) (string, error) {
	return "", nil
}

func (l *workerToolPlanTestLister) List(_ context.Context, filter platform.ToolFilter) ([]tools.ToolMeta, error) {
	l.lastFilter = filter
	return l.metas, nil
}

type allowAllRules struct{}

func (allowAllRules) Evaluate(context.Context, rules.EvalContext) (*rules.RuleOutcome, error) {
	return &rules.RuleOutcome{Allowed: true}, nil
}

func testWorkerSessionAndMetas() (*api.Session, []tools.ToolMeta) {
	return &api.Session{
			ID:              "worker-1",
			ParentSessionID: "coord-1",
			ProjectID:       "proj-1",
			AgentType:       "implementer",
			WorkspacePath:   "/tmp/project",
		}, []tools.ToolMeta{
			{Name: "read"},
			{Name: "write"},
			{Name: "complete_leg"},
		}
}

func TestWorkerToolListingRootCountFailureStopsAndRecovers(t *testing.T) {
	workerSess, metas := testWorkerSessionAndMetas()
	readErr := errors.New("project root read failed")
	rootCalls := 0
	failOnce := true
	reconcileCalls := 0
	standing := map[string]bool{"write": true}

	lister := &workerToolPlanTestLister{metas: metas}
	policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
		ToolLister: lister,
		Rules:      allowAllRules{},
		ProjectRootCount: func(context.Context, *api.Session) (int, error) {
			t.Fatal("ListForPrompt should reuse the request root count instead of re-reading")
			return 0, nil
		},
	})
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: policy,
			ProjectRootCount: func(context.Context, *api.Session) (int, error) {
				rootCalls++
				if failOnce {
					failOnce = false
					return 0, readErr
				}
				return 2, nil
			},
			ReconcileStandingTools: func(_ context.Context, _ *api.Session, offered []tools.ToolMeta) {
				reconcileCalls++
				allowed := map[string]bool{}
				for _, m := range offered {
					allowed[m.Name] = true
				}
				for name := range standing {
					if !allowed[name] {
						delete(standing, name)
					}
				}
			},
		},
	})

	_, _, err := loop.Model.buildTurnCandidate(
		t.Context(), workerSess, workerSess.ID, nil, nil, "implementer", 0, 5, false,
		inject.CoordinatorTurnFrame{}, &promptLoopTurnState{},
		func(*api.Session) map[string]bool { return standing },
	)
	if !errors.Is(err, readErr) {
		t.Fatalf("first attempt err = %v, want %v", err, readErr)
	}
	if reconcileCalls != 0 {
		t.Fatalf("ReconcileStandingTools called %d times on error, want 0", reconcileCalls)
	}
	if !standing["write"] {
		t.Fatal("standing tool was withdrawn on root count read failure")
	}
	if rootCalls != 1 {
		t.Fatalf("first attempt rootCalls = %d, want 1", rootCalls)
	}

	cand, _, err := loop.Model.buildTurnCandidate(
		t.Context(), workerSess, workerSess.ID, nil, nil, "implementer", 0, 5, false,
		inject.CoordinatorTurnFrame{}, &promptLoopTurnState{},
		func(*api.Session) map[string]bool { return standing },
	)
	if err != nil {
		t.Fatalf("second attempt err = %v, want nil", err)
	}
	if reconcileCalls != 1 {
		t.Fatalf("ReconcileStandingTools called %d times after retry, want 1", reconcileCalls)
	}
	if rootCalls != 2 {
		t.Fatalf("total rootCalls = %d, want 2 (1 per request)", rootCalls)
	}
	if lister.lastFilter.ProjectRootCount != 2 || lister.lastFilter.Rootless {
		t.Fatalf("filter = %+v, want ProjectRootCount=2 Rootless=false", lister.lastFilter)
	}
	if !containsMeta(cand.turnTools, "read") || !containsMeta(cand.turnTools, "write") || !containsMeta(cand.turnTools, "complete_leg") {
		t.Fatalf("retry tools = %v, want read, write, complete_leg", namesOf(cand.turnTools))
	}
}

func TestWorkerToolListingCaptureFactsFailureStopsAndRecovers(t *testing.T) {
	workerSess, metas := testWorkerSessionAndMetas()
	captureErr := errors.New("workflow facts read failed")
	failOnce := true
	reconcileCalls := 0
	standing := map[string]bool{"write": true}

	lister := &workerToolPlanTestLister{metas: metas}
	policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
		ToolLister: lister,
		Rules:      allowAllRules{},
		Workflows: func(context.Context, string) (toolpolicy.WorkflowSnapshot, error) {
			if failOnce {
				failOnce = false
				return toolpolicy.WorkflowSnapshot{}, captureErr
			}
			return toolpolicy.WorkflowSnapshot{}, nil
		},
	})
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: policy,
			ProjectRootCount: func(context.Context, *api.Session) (int, error) {
				return 1, nil
			},
			ReconcileStandingTools: func(_ context.Context, _ *api.Session, offered []tools.ToolMeta) {
				reconcileCalls++
				allowed := map[string]bool{}
				for _, m := range offered {
					allowed[m.Name] = true
				}
				for name := range standing {
					if !allowed[name] {
						delete(standing, name)
					}
				}
			},
		},
	})

	_, _, err := loop.Model.buildTurnCandidate(
		t.Context(), workerSess, workerSess.ID, nil, nil, "implementer", 0, 5, false,
		inject.CoordinatorTurnFrame{}, &promptLoopTurnState{},
		func(*api.Session) map[string]bool { return standing },
	)
	if !errors.Is(err, captureErr) {
		t.Fatalf("first attempt err = %v, want %v", err, captureErr)
	}
	if reconcileCalls != 0 {
		t.Fatalf("ReconcileStandingTools called %d times on capture error, want 0", reconcileCalls)
	}
	if !standing["write"] {
		t.Fatal("standing tool was withdrawn on capturePolicyFacts failure")
	}

	cand, _, err := loop.Model.buildTurnCandidate(
		t.Context(), workerSess, workerSess.ID, nil, nil, "implementer", 0, 5, false,
		inject.CoordinatorTurnFrame{}, &promptLoopTurnState{},
		func(*api.Session) map[string]bool { return standing },
	)
	if err != nil {
		t.Fatalf("second attempt err = %v, want nil", err)
	}
	if reconcileCalls != 1 {
		t.Fatalf("ReconcileStandingTools called %d times after retry, want 1", reconcileCalls)
	}
	if !containsMeta(cand.turnTools, "read") || !containsMeta(cand.turnTools, "write") || !containsMeta(cand.turnTools, "complete_leg") {
		t.Fatalf("retry tools = %v, want read, write, complete_leg", namesOf(cand.turnTools))
	}
}

func TestToolListingReadsRootCountOnceAndHonorsBoundFrame(t *testing.T) {
	workerSess, metas := testWorkerSessionAndMetas()
	t.Run("coordinator_reads_root_count_once_per_request", func(t *testing.T) {
		rootCalls := 0
		lister := &workerToolPlanTestLister{metas: []tools.ToolMeta{{Name: "command"}, {Name: "request_tools"}}}
		policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
			ToolLister: lister,
			Rules:      allowAllRules{},
			ProjectRootCount: func(context.Context, *api.Session) (int, error) {
				t.Fatal("ListForPrompt should reuse the request root count")
				return 0, nil
			},
		})
		loop := NewPromptLoopForTest(PromptLoopDeps{
			Context: ContextDeps{
				Policy: policy,
				ProjectRootCount: func(context.Context, *api.Session) (int, error) {
					rootCalls++
					return 2, nil
				},
			},
		})
		coordSess := &api.Session{ID: "coord-1", ProjectID: "proj-1", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/tmp/project", Posture: api.SessionPostureBuild}
		_, err := loop.Context.coordinatorToolsForTurnWithLoaded(
			t.Context(), coordSess, prompts.CoordinatorProfileID, nil, 0, 5,
			inject.CoordinatorTurnFrame{Machine: inject.Machine{ProfileID: prompts.CoordinatorProfileID}},
			&promptLoopTurnState{}, nil,
		)
		if err != nil {
			t.Fatalf("coordinatorToolsForTurnWithLoaded: %v", err)
		}
		if rootCalls != 1 {
			t.Fatalf("coordinator rootCalls = %d, want 1", rootCalls)
		}
		if lister.lastFilter.ProjectRootCount != 2 {
			t.Fatalf("coordinator filter ProjectRootCount = %d, want 2", lister.lastFilter.ProjectRootCount)
		}
	})

	t.Run("worker_with_compiled_machine_and_ready_empty_frame_reads_real_root_count", func(t *testing.T) {
		rootCalls := 0
		lister := &workerToolPlanTestLister{metas: metas}
		policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
			ToolLister: lister,
			Rules:      allowAllRules{},
			ProjectRootCount: func(context.Context, *api.Session) (int, error) {
				t.Fatal("ListForPrompt should reuse the request root count")
				return 0, nil
			},
		})
		loop := NewPromptLoopForTest(PromptLoopDeps{
			Context: ContextDeps{
				Policy: policy,
				ProjectRootCount: func(context.Context, *api.Session) (int, error) {
					rootCalls++
					return 2, nil
				},
			},
		})
		frame := inject.CoordinatorTurnFrame{Machine: inject.Machine{ProfileID: "implementer"}}
		st := &promptLoopTurnState{coordinatorFrame: frame, coordinatorFrameReady: true}
		_, err := loop.Context.coordinatorToolsForTurnWithLoaded(
			t.Context(), workerSess, "implementer", nil, 0, 5, frame, st, nil,
		)
		if err != nil {
			t.Fatalf("worker coordinatorToolsForTurnWithLoaded: %v", err)
		}
		if rootCalls != 1 {
			t.Fatalf("worker rootCalls = %d, want 1", rootCalls)
		}
		if lister.lastFilter.ProjectRootCount != 2 || lister.lastFilter.Rootless {
			t.Fatalf("worker filter = %+v, want ProjectRootCount=2 Rootless=false", lister.lastFilter)
		}
	})

	t.Run("coordinator_with_measured_zero_in_ctx_keeps_zero_without_rereading", func(t *testing.T) {
		lister := &workerToolPlanTestLister{metas: []tools.ToolMeta{{Name: "command"}, {Name: "request_tools"}}}
		policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
			ToolLister: lister,
			Rules:      allowAllRules{},
			ProjectRootCount: func(context.Context, *api.Session) (int, error) {
				t.Fatal("ListForPrompt must not re-read when frame in ctx measured zero")
				return 0, nil
			},
		})
		loop := NewPromptLoopForTest(PromptLoopDeps{
			Context: ContextDeps{
				Policy: policy,
				ProjectRootCount: func(context.Context, *api.Session) (int, error) {
					t.Fatal("promptloop must not re-read when frame in ctx measured zero")
					return 0, nil
				},
			},
		})
		coordSess := &api.Session{ID: "coord-zero", AgentType: prompts.CoordinatorProfileID, Posture: api.SessionPostureBuild}
		frame := inject.CoordinatorTurnFrame{
			Machine:          inject.Machine{ProfileID: prompts.CoordinatorProfileID},
			ProjectRootCount: 0,
		}
		ctx := toolpolicy.WithCoordinatorTurnFrame(t.Context(), &frame)
		_, err := loop.Context.coordinatorToolsForTurnWithLoaded(
			ctx, coordSess, prompts.CoordinatorProfileID, nil, 0, 5, frame,
			&promptLoopTurnState{coordinatorFrame: frame, coordinatorFrameReady: true}, nil,
		)
		if err != nil {
			t.Fatalf("coordinator zero-root turn: %v", err)
		}
		if lister.lastFilter.ProjectRootCount != 0 || !lister.lastFilter.Rootless {
			t.Fatalf("coordinator zero-root filter = %+v, want ProjectRootCount=0 Rootless=true", lister.lastFilter)
		}
	})
}
