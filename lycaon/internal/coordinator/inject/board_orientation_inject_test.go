package inject_test

import (
	"github.com/lycaon/lycaon/internal/coordinator/inject"

	"context"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func boardTestCoordReader(t *testing.T) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	r, err := prompts.NewReader(promptstest.WithRecords(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		HasGit:      true,
		WebSearch:   true,
		SessionMode: "agent",
	}), prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader coordinator", err)
	return r
}

func TestRenderBoardOrientationInject(t *testing.T) {
	renderer := promptstest.InjectRenderer(t)
	reader := boardTestCoordReader(t)
	block, err := inject.RenderBoardOrientationInject(
		context.Background(),
		renderer,
		reader,
		"sess-inject-test",
		api.BoardSnapshot{PackContentHash: "h1"},
		packboard.InjectScopeFull,
		false,
		true,
		time.Now().UTC(),
	)
	testutil.FailErr(t, "inject.RenderBoardOrientationInject failed", err)
	for _, want := range []string{inject.BoardOrientationInjectSentinel, packboard.PackBoardSentinel} {
		if !strings.Contains(block, want) {
			t.Fatalf("missing %q in block = %q", want, block)
		}
	}
}

func TestRenderBoardOrientationInject_WorkerSnapshotOmitsScanLegend(t *testing.T) {
	renderer := promptstest.InjectRenderer(t)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	reader, err := prompts.NewReader(promptstest.WithRecords(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		WebSearch:   true,
		SessionMode: "agent",
	}), prompts.TurnProjection{
		ProfileID: "implement",
		Declared:  true,
	})
	testutil.FailErr(t, "worker reader", err)
	block, err := inject.RenderBoardOrientationInject(
		context.Background(),
		renderer,
		reader,
		"sess-inject-test",
		api.BoardSnapshot{PackContentHash: "h1"},
		packboard.InjectScopeFull,
		true,
		false,
		time.Now().UTC(),
	)
	testutil.FailErr(t, "inject.RenderBoardOrientationInject failed", err)
	if strings.Contains(block, "scan_runs") {
		t.Fatalf("worker snapshot inject must omit scan legend: %q", block)
	}
}

func TestRenderBoardOrientationInject_MissingSentinel(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	if err := engine.Register("inject/board-orientation.md", "## broken"); err != nil {
		testutil.FailErr(t, "engine.Register failed", err)
	}
	renderer := prompts.NewInjectRenderer(engine)
	reader := boardTestCoordReader(t)
	_, err := inject.RenderBoardOrientationInject(context.Background(), renderer, reader, "sess-inject-test", api.BoardSnapshot{}, packboard.InjectScopeFull, false, true, time.Now())
	if err == nil || !strings.Contains(err.Error(), inject.BoardOrientationInjectSentinel) {
		t.Fatalf("err = %v", err)
	}
}

// A board that leaves workers out says where the others are, to a reader who can
// read them there.
func TestBoardSendsToTheWorkersItLeavesOut(t *testing.T) {
	renderer := promptstest.InjectRenderer(t)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	var named []api.BoardWorker
	for range packboard.MaxOrientationWorkers + 2 {
		named = append(named, api.BoardWorker{Name: "w", AgentType: "implementer", State: api.WorkerStateWorking})
	}
	snap := api.BoardSnapshot{Workers: &api.BoardWorkersSlice{"workers": named}}
	for _, roots := range []int{0, 1} {
		host := prompts.HostFacts{Profiles: profiles, RootCount: roots, SessionMode: "agent"}
		unreadable := host
		unreadable.RecordsUnreadable = true
		for readable, facts := range map[bool]prompts.HostFacts{true: promptstest.WithRecords(host), false: unreadable, SessionMode: "agent"} {
			reader, err := prompts.NewReader(facts, prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, Declared: true})
			testutil.FailErr(t, "reader", err)
			block, err := inject.RenderBoardOrientationInject(t.Context(), renderer, reader, "s", snap, packboard.InjectScopeFull, false, false, time.Now().UTC())
			testutil.FailErr(t, "render board", err)
			if got := strings.Contains(block, "`workers`"); got != readable {
				t.Errorf("%d folders, records readable = %t: names the workers relation = %t:\n%s", roots, readable, got, block)
			}
		}
	}
}
