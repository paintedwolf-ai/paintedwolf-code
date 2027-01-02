package inject_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The ledger names every job and offers to stop one exactly when its reader can.
func TestRenderCommandJobsBlockFollowsItsReader(t *testing.T) {
	now := time.Now().UTC()
	renderer := promptstest.InjectRenderer(t)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	plans, err := surface.CompileToolPlans(1)
	testutil.FailErr(t, "CompileToolPlans", err)
	host := prompts.HostFacts{Profiles: profiles, RootCount: 1, WebSearch: true, SessionMode: "agent"}
	jobs := []bgprocess.JobSnapshot{{
		Handle: "command-1", Mode: bgprocess.JobModeAwaited, OriginTool: "command",
		StartedAt: now.Add(-time.Minute), Timeout: 10 * time.Minute,
		Stages: []hostcmd.StageResult{{Command: "./task check-fast"}},
	}}
	turns := map[string]prompts.TurnProjection{"worker": {ProfileID: "implement", Declared: true}}
	for _, id := range []string{"implement_investigate", "implement_park", "workflow_compose"} {
		turns[id] = prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, SurfaceID: id, Plan: plans[id], Offered: plans[id].ImmediateNames()}
	}
	for name, turn := range turns {
		t.Run(name, func(t *testing.T) {
			reader, err := prompts.NewReader(host, turn)
			testutil.FailErr(t, "reader", err)
			recipient := "coordinator"
			if name == "worker" {
				recipient = name
			}
			block := inject.RenderCommandJobsBlock(t.Context(), renderer, reader, "sess-inject-test", jobs, now, recipient)
			if !strings.Contains(block, "handle=command-1") {
				t.Fatalf("ledger lost the job: %q", block)
			}
			if strings.Contains(block, "`kill ") != reader.CanReachProgram("kill") {
				t.Fatalf("the ledger offers to stop a job and the reader can=%t:\n%s", reader.CanReachProgram("kill"), block)
			}
		})
	}
}

func TestCommandJobsBoundCommandPreviewWithoutDroppingHandle(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	coordReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		WebSearch:   true,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
		Offered:   []string{"command"},
	})
	testutil.FailErr(t, "coord reader", err)
	block := inject.RenderCommandJobsBlock(context.Background(), promptstest.InjectRenderer(t), coordReader, "sess-inject-test", []bgprocess.JobSnapshot{{
		Handle: "live-check", Mode: bgprocess.JobModeAwaited, OriginTool: "command", StartedAt: time.Now(),
		Stages: []hostcmd.StageResult{{Command: strings.Repeat("long-command-", 100)}},
	}}, time.Now(), "coordinator")
	if !strings.Contains(block, "handle=live-check") || strings.Contains(block, strings.Repeat("long-command-", 20)) {
		t.Fatalf("unbounded preview or missing recovery handle: %q", block)
	}
}
