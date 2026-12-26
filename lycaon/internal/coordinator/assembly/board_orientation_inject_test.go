package assembly

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func assemblyTestReader(t *testing.T, profileID string) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	r, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: profileID,
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader "+profileID, err)
	return r
}

func TestBoardEngineWorkerBoardRefreshesEachRequest(t *testing.T) {
	renderer := promptstest.InjectRenderer(t)
	engine := NewBoardEngine(orientationStubBoardBuilder{hash: "abc"}, nil, nil)
	engine.SetInjectRenderer(renderer)
	ctx := context.Background()
	reader := assemblyTestReader(t, "implement")
	sess := &api.Session{ID: "w1", ParentSessionID: "p1", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(), AgentType: "implementer"}
	block, ok, _ := engine.WorkerBoard(ctx, sess, reader)
	if !ok || !strings.Contains(block, packboard.PackBoardSentinel) {
		t.Fatalf("block = %q ok=%v", block, ok)
	}
	block2, ok2, _ := engine.WorkerBoard(ctx, sess, reader)
	if !ok2 || !strings.Contains(block2, packboard.PackBoardSentinel) {
		t.Fatalf("expected refreshed worker board, got %q", block2)
	}
}

func TestBoardEnginePrependUsesInjectRenderer(t *testing.T) {
	renderer := promptstest.InjectRenderer(t)
	engine := NewBoardEngine(orientationStubBoardBuilder{hash: "abc"}, nil, nil)
	engine.SetInjectRenderer(renderer)
	ctx := context.Background()
	reader := assemblyTestReader(t, prompts.CoordinatorProfileID)
	sess := &api.Session{ID: "s1", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(), AgentType: "coordinator"}
	block, ok, _ := engine.PrependBoardIfChanged(ctx, sess, reader, api.CoordinatorRunContext{CurrentPhase: "plan"})
	if !ok || !strings.Contains(block, inject.BoardOrientationInjectSentinel) {
		t.Fatalf("block = %q ok=%v", block, ok)
	}
}

type orientationStubBoardBuilder struct{ hash string }

func (s orientationStubBoardBuilder) BuildBoardSnapshot(_ context.Context, _, _, _ string, _ api.BoardDetailLevel, _ []projectroot.RootRef) (*api.BoardSnapshot, error) {
	return &api.BoardSnapshot{PackContentHash: s.hash}, nil
}

func TestBoardEngineReplacesEmptyOrientationWhenFreshnessChanges(t *testing.T) {
	snapshot := &api.BoardSnapshot{Repo: api.RepoBrief{GeneratedAt: time.Unix(1, 0)}}
	engine := NewBoardEngine(changingOrientationBuilder{snapshot}, nil, nil)
	engine.SetInjectRenderer(promptstest.InjectRenderer(t))
	reader := assemblyTestReader(t, prompts.CoordinatorProfileID)
	sess := &api.Session{ID: "freshness", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(), AgentType: "coordinator"}
	run := api.CoordinatorRunContext{CurrentPhase: "work"}
	block, ok, _ := engine.PrependBoardIfChanged(t.Context(), sess, reader, run)
	if !ok || !strings.Contains(block, packboard.RepoEmptyOrientationLine) {
		t.Fatalf("initial empty orientation: ok=%v block=%q", ok, block)
	}
	snapshot.Repo.Incomplete, snapshot.Repo.Refreshing = true, true
	block, ok, _ = engine.PrependBoardIfChanged(t.Context(), sess, reader, run)
	if !ok || !strings.Contains(block, "Repo: file inventory incomplete") || strings.Contains(block, packboard.RepoEmptyOrientationLine) {
		t.Fatalf("stale empty orientation not replaced: ok=%v block=%q", ok, block)
	}
	if block, ok, _ = engine.PrependBoardIfChanged(t.Context(), sess, reader, run); ok  {
		t.Fatalf("unchanged freshness reinjected: %q", block)
	}
	snapshot.Repo.Incomplete, snapshot.Repo.Refreshing = false, false
	block, ok, _ = engine.PrependBoardIfChanged(t.Context(), sess, reader, run)
	if !ok || !strings.Contains(block, packboard.RepoEmptyOrientationLine) {
		t.Fatalf("settled empty orientation not restored: ok=%v block=%q", ok, block)
	}
}

type changingOrientationBuilder struct{ snapshot *api.BoardSnapshot }

func (b changingOrientationBuilder) BuildBoardSnapshot(context.Context, string, string, string, api.BoardDetailLevel, []projectroot.RootRef) (*api.BoardSnapshot, error) {
	return b.snapshot, nil
}

type flakySnapshotBuilder struct {
	snapshot *api.BoardSnapshot
	err      error
	failOnce bool
}

func (b *flakySnapshotBuilder) BuildBoardSnapshot(context.Context, string, string, string, api.BoardDetailLevel, []projectroot.RootRef) (*api.BoardSnapshot, error) {
	if b.failOnce {
		b.failOnce = false
		return nil, b.err
	}
	return b.snapshot, nil
}

func TestPrepareCoordinatorBoardPropagatesReaderAndSnapshotErrorsAndRecovers(t *testing.T) {
	sess := &api.Session{ID: "board-err", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(), AgentType: prompts.CoordinatorProfileID}
	validReader := assemblyTestReader(t, prompts.CoordinatorProfileID)

	t.Run("turn_reader_fails_once_after_roster", func(t *testing.T) {
		readerErr := errors.New("turn reader read failed")
		failOnce := true
		boardEngine := NewBoardEngine(orientationStubBoardBuilder{hash: "h1"}, nil, nil)
		boardEngine.SetInjectRenderer(promptstest.InjectRenderer(t))
		eng := &AssemblyEngine{}
		eng.SetDeps(AssemblyDeps{
			Board: boardEngine,
			TurnReader: func(context.Context, *api.Session, []api.Message, inject.CoordinatorTurnFrame) (prompts.Reader, error) {
				if failOnce {
					failOnce = false
					return prompts.Reader{}, readerErr
				}
				return validReader, nil
			},
		})
		assembler := testTurnContext(eng)
		frame := inject.CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{CurrentPhase: "plan"}}
		turn := &TurnAssemblyScratch{}

		if _, block, err := assembler.prepareCoordinatorBoard(t.Context(), sess, frame, nil, turn); !errors.Is(err, readerErr) || block != "" {
			t.Fatalf("first prepareCoordinatorBoard = (%q, %v), want (\"\", %v)", block, err, readerErr)
		}
		_, block, err := assembler.prepareCoordinatorBoard(t.Context(), sess, frame, nil, turn)
		if err != nil || !strings.Contains(block, inject.BoardOrientationInjectSentinel) {
			t.Fatalf("retry prepareCoordinatorBoard = (%q, %v), want board inject without error", block, err)
		}
	})

	t.Run("snapshot_fails_once_and_does_not_mark_shown", func(t *testing.T) {
		snapErr := errors.New("board snapshot read failed")
		builder := &flakySnapshotBuilder{snapshot: &api.BoardSnapshot{PackContentHash: "h2"}, err: snapErr, failOnce: true}
		boardEngine := NewBoardEngine(builder, nil, nil)
		boardEngine.SetInjectRenderer(promptstest.InjectRenderer(t))
		eng := &AssemblyEngine{}
		eng.SetDeps(AssemblyDeps{
			Board: boardEngine,
			TurnReader: func(context.Context, *api.Session, []api.Message, inject.CoordinatorTurnFrame) (prompts.Reader, error) {
				return validReader, nil
			},
		})
		assembler := testTurnContext(eng)
		frame := inject.CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{CurrentPhase: "plan"}}
		turn := &TurnAssemblyScratch{}

		if _, block, err := assembler.prepareCoordinatorBoard(t.Context(), sess, frame, nil, turn); !errors.Is(err, snapErr) || block != "" {
			t.Fatalf("first prepareCoordinatorBoard = (%q, %v), want (\"\", %v)", block, err, snapErr)
		}
		_, block, err := assembler.prepareCoordinatorBoard(t.Context(), sess, frame, nil, turn)
		if err != nil || !strings.Contains(block, inject.BoardOrientationInjectSentinel) {
			t.Fatalf("retry prepareCoordinatorBoard = (%q, %v), want board inject without error", block, err)
		}
	})

	t.Run("invalid_reader_returns_error_for_coordinator_and_worker", func(t *testing.T) {
		boardEngine := NewBoardEngine(orientationStubBoardBuilder{hash: "h3"}, nil, nil)
		boardEngine.SetInjectRenderer(promptstest.InjectRenderer(t))
		if _, ok, err := boardEngine.PrependBoardIfChanged(t.Context(), sess, prompts.Reader{}, api.CoordinatorRunContext{CurrentPhase: "plan"}); err == nil || ok {
			t.Fatalf("PrependBoardIfChanged(invalid reader) = (%v, %v), want (false, error)", ok, err)
		}
		workerSess := &api.Session{ID: "w-err", ParentSessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(), AgentType: "implementer"}
		if _, ok, err := boardEngine.WorkerBoard(t.Context(), workerSess, prompts.Reader{}); err == nil || ok {
			t.Fatalf("WorkerBoard(invalid reader) = (%v, %v), want (false, error)", ok, err)
		}
	})
}
