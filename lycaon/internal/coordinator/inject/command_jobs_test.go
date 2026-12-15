package inject_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func projectedWaitSchemaForTest(t *testing.T, allowed []string) map[string]any {
	t.Helper()
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "CatalogForConsumers", err)
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	testutil.FailErr(t, "LoadEffectiveToolSchemas", err)
	meta, ok := schemas.ToolMeta("wait")
	if !ok {
		t.Fatal("wait schema missing")
	}
	return toolschema.ProjectToolArgsSchema("wait", meta.ArgsSchema, toolschema.ProjectOptions{
		PruneWaitConditions: true,
		WaitConditions:      allowed,
	})
}

func TestRenderCommandJobsBlockUsesSurfaceControls(t *testing.T) {
	now := time.Now().UTC()
	renderer := promptstest.InjectRenderer(t)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	plans, err := surface.CompileToolPlans(1)
	testutil.FailErr(t, "CompileToolPlans", err)

	fullCoord, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_investigate",
		Plan:      plans["implement_investigate"].Promote("recall", "command_stop", "held_stop", "wait"),
		Offered:   (plans["implement_investigate"].Promote("recall", "command_stop", "held_stop", "wait")).ImmediateNames(),
	})
	testutil.FailErr(t, "fullCoord reader", err)
	workerReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: "implement",
		Declared:  true,
	})
	testutil.FailErr(t, "worker reader", err)

	jobs := []bgprocess.JobSnapshot{{
		Handle: "command-1", Mode: bgprocess.JobModeAwaited, OriginTool: "verify",
		StartedAt: now.Add(-time.Minute), Timeout: 10 * time.Minute,
		Stages: []hostcmd.StageResult{{Command: "./task check-fast"}},
	}}

	processDoneWait := projectedWaitSchemaForTest(t, []string{"process_done"})
	workerDoneOnlyWait := projectedWaitSchemaForTest(t, []string{"next_worker_done"})
	timerOnlyWait := projectedWaitSchemaForTest(t, nil)

	coordinator := inject.RenderCommandJobsBlock(
		context.Background(), renderer, fullCoord, processDoneWait, "sess-inject-test", jobs, nil, now, "coordinator",
	)
	worker := inject.RenderCommandJobsBlock(
		context.Background(), renderer, workerReader, processDoneWait, "sess-inject-test", jobs, nil, now, "worker",
	)
	for name, block := range map[string]string{"coordinator": coordinator, "worker": worker} {
		if !strings.Contains(block, "handle=command-1") || !strings.Contains(block, `recall(record={view:"job.output"`) || !strings.Contains(block, "command_stop(handle=") {
			t.Fatalf("%s ledger missing job controls: %q", name, block)
		}
		if !strings.Contains(block, `wait(until_complete=true,conditions=[{"kind":"process_done","handles":["<handle>"]}])`) {
			t.Fatalf("%s ledger missing exact wait control: %q", name, block)
		}
	}

	narrowedWorker := inject.RenderCommandJobsBlock(
		context.Background(), renderer, workerReader, timerOnlyWait, "sess-inject-test", jobs, nil, now, "worker",
	)
	if strings.Contains(narrowedWorker, "process_done") {
		t.Fatalf("timer-only wait schema leaked process_done guidance:\n%s", narrowedWorker)
	}

	// Paired witness 2: on a surface where the job controls are only loadable,
	// the live job promotes them, so the ledger names them directly.
	promoted := plans["implement_investigate"].Promote(toolcontract.Implied(toolcontract.ResourcePresence{CommandJobs: true})...)
	floorCoord, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_investigate",
		Plan:      promoted,
		Offered:   promoted.ImmediateNames(),
	})
	testutil.FailErr(t, "floorCoord reader", err)
	promotedBlock := inject.RenderCommandJobsBlock(
		context.Background(), renderer, floorCoord, processDoneWait, "sess-inject-test", jobs, nil, now, "coordinator",
	)
	if !strings.Contains(promotedBlock, `recall(record={view:"job.output"`) || !strings.Contains(promotedBlock, "command_stop(handle=") || strings.Contains(promotedBlock, "request_tools") {
		t.Fatalf("promoted witness must name the job controls directly:\n%s", promotedBlock)
	}

	// Empty-baseline park omits job controls; active/retained jobs promote them
	// even when wait cannot observe process completion.
	if plans["implement_park"].Immediate("command_stop") {
		t.Fatalf("empty-baseline park unexpectedly offered job controls: %v", plans["implement_park"].ImmediateNames())
	}
	parkPromoted := plans["implement_park"].Promote(toolcontract.Implied(toolcontract.ResourcePresence{CommandJobs: true})...)
	parkCoord, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_park",
		Plan:      parkPromoted,
		Offered:   parkPromoted.ImmediateNames(),
	})
	testutil.FailErr(t, "parkCoord reader", err)
	parkBlock := inject.RenderCommandJobsBlock(
		context.Background(), renderer, parkCoord, workerDoneOnlyWait, "sess-inject-test", jobs, nil, now, "coordinator",
	)
	if !strings.Contains(parkBlock, "handle=command-1") || !strings.Contains(parkBlock, `recall(record={view:"job.output"`) || !strings.Contains(parkBlock, "command_stop(handle=") {
		t.Fatalf("park ledger missing offered job controls:\n%s", parkBlock)
	}
	if strings.Contains(parkBlock, "request_tools") || strings.Contains(parkBlock, "process_done") {
		t.Fatalf("park ledger leaked unavailable controls:\n%s", parkBlock)
	}

	waitOnly, err := parkCoord.Restricted([]string{"wait"})
	testutil.FailErr(t, "wait-only park reader", err)
	waitOnlyBlock := inject.RenderCommandJobsBlock(
		context.Background(), renderer, waitOnly, workerDoneOnlyWait, "sess-inject-test", jobs, nil, now, "coordinator",
	)
	if !strings.Contains(waitOnlyBlock, "handle=command-1") {
		t.Fatalf("wait-only park ledger lost the live job:\n%s", waitOnlyBlock)
	}
	if strings.Contains(waitOnlyBlock, "job.output") || strings.Contains(waitOnlyBlock, "command_stop") || strings.Contains(waitOnlyBlock, "request_tools") || strings.Contains(waitOnlyBlock, "process_done") {
		t.Fatalf("wait-only park ledger leaked unavailable controls:\n%s", waitOnlyBlock)
	}

	closedCoord, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "workflow_compose",
		Plan:      plans["workflow_compose"],
		Offered:   plans["workflow_compose"].ImmediateNames(),
	})
	testutil.FailErr(t, "workflow compose reader", err)
	closedBlock := inject.RenderCommandJobsBlock(
		context.Background(), renderer, closedCoord, workerDoneOnlyWait, "sess-inject-test", jobs, nil, now, "coordinator",
	)
	for _, name := range []string{"command_output", "command_stop", "request_tools", "process_done"} {
		if strings.Contains(closedBlock, name) {
			t.Fatalf("workflow compose ledger leaked unavailable %s:\n%s", name, closedBlock)
		}
	}
}

func TestRenderCommandJobsBlockListsHeldCallsWithTheirControls(t *testing.T) {
	now := time.Now().UTC()
	renderer := promptstest.InjectRenderer(t)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	plans, err := surface.CompileToolPlans(1)
	testutil.FailErr(t, "CompileToolPlans", err)
	withHeld, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_investigate",
		Plan:      plans["implement_investigate"].Promote("recall", "held_stop", "wait"),
		Offered:   (plans["implement_investigate"].Promote("recall", "held_stop", "wait")).ImmediateNames(),
	})
	testutil.FailErr(t, "withHeld reader", err)
	withoutHeld, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: "plan_write_only",
		Offered:   []string{"command"},
		Declared:  true,
	})
	testutil.FailErr(t, "withoutHeld reader", err)

	if withHeld.Facts()["profile_has_recall_held_call"] != true || withoutHeld.Facts()["profile_has_recall_held_call"] == true {
		t.Fatalf("unexpected held.call reader reach: withHeld=%v withoutHeld=%v",
			withHeld.Facts()["profile_has_recall_held_call"], withoutHeld.Facts()["profile_has_recall_held_call"])
	}
	deniedProfiles := make([]sandbox.ToolProfile, len(profiles))
	copy(deniedProfiles, profiles)
	for i := range deniedProfiles {
		if deniedProfiles[i].ID == prompts.CoordinatorProfileID {
			p := deniedProfiles[i]
			denies := map[string]bool{}
			for k, v := range p.RecallViewDenies {
				denies[k] = v
			}
			denies["held.call"] = true
			p.RecallViewDenies = denies
			deniedProfiles[i] = p
		}
	}
	heldViewDenied, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  deniedProfiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_investigate",
		Plan:      plans["implement_investigate"].Promote("recall", "held_stop", "wait"),
		Offered:   (plans["implement_investigate"].Promote("recall", "held_stop", "wait")).ImmediateNames(),
	})
	testutil.FailErr(t, "heldViewDenied reader", err)
	if heldViewDenied.Facts()["profile_has_recall_query"] != true || heldViewDenied.Facts()["profile_has_recall_held_call"] == true {
		t.Fatalf("expected generic recall without held.call view: query=%v held_call=%v",
			heldViewDenied.Facts()["profile_has_recall_query"], heldViewDenied.Facts()["profile_has_recall_held_call"])
	}

	held := []heldcall.Running{{Handle: "held-1", Tool: "find", Elapsed: 14 * time.Minute}}

	processDoneWait := projectedWaitSchemaForTest(t, []string{"process_done"})
	block := inject.RenderCommandJobsBlock(context.Background(), renderer, withHeld, processDoneWait, "sess-inject-test", nil, held, now, "coordinator")
	for _, want := range []string{"handle=held-1", "mode=held", "tool=find", `recall(record={view:"held.call"`, "held_stop", `"kind":"process_done"`} {
		if !strings.Contains(block, want) {
			t.Fatalf("held ledger missing %q: %q", want, block)
		}
	}
	if strings.Contains(block, "held_result") {
		t.Fatalf("held ledger still names retired held_result: %q", block)
	}
	if strings.Contains(block, "job.output") || strings.Contains(block, "command_output") || strings.Contains(block, "command=") {
		t.Fatalf("a held-only ledger names command controls: %q", block)
	}

	deniedBlock := inject.RenderCommandJobsBlock(context.Background(), renderer, heldViewDenied, processDoneWait, "sess-inject-test", nil, held, now, "coordinator")
	if !strings.Contains(deniedBlock, "handle=held-1") || strings.Contains(deniedBlock, "held.call") || strings.Contains(deniedBlock, "held_result") {
		t.Fatalf("generic recall with held.call denied must retain handle row without held.call advice: %q", deniedBlock)
	}

	neg := inject.RenderCommandJobsBlock(context.Background(), renderer, withoutHeld, nil, "sess-inject-test", nil, held, now, "worker")
	if !strings.Contains(neg, "handle=held-1") || strings.Contains(neg, "held.call") || strings.Contains(neg, "held_result") || strings.Contains(neg, "held_stop") || strings.Contains(neg, "process_done") {
		t.Fatalf("held ledger without held.call/held_stop leaked unoffered controls: %q", neg)
	}
}

func TestCommandJobsBoundCommandPreviewWithoutDroppingHandle(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	coordReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
		// A live job promotes its control tools onto the request.
		Offered: append([]string{"command", "recall"}, toolcontract.Implied(toolcontract.ResourcePresence{CommandJobs: true})...),
	})
	testutil.FailErr(t, "coord reader", err)
	block := inject.RenderCommandJobsBlock(context.Background(), promptstest.InjectRenderer(t), coordReader, projectedWaitSchemaForTest(t, []string{"process_done"}), "sess-inject-test", []bgprocess.JobSnapshot{{
		Handle: "live-check", Mode: bgprocess.JobModeAwaited, OriginTool: "command", StartedAt: time.Now(),
		Stages: []hostcmd.StageResult{{Command: strings.Repeat("long-command-", 100)}},
	}}, nil, time.Now(), "coordinator")
	if !strings.Contains(block, "handle=live-check") || !strings.Contains(block, `recall(record={view:"job.output"`) || strings.Contains(block, strings.Repeat("long-command-", 20)) {
		t.Fatalf("unbounded preview or missing recovery handle: %q", block)
	}
}

func TestRenderCommandJobsBlockBranchesOnWatchedJobs(t *testing.T) {
	now := time.Now().UTC()
	renderer := promptstest.InjectRenderer(t)
	jobs := []bgprocess.JobSnapshot{{
		Handle: "cmd-bg-1", WatchHandle: "watch-2", Mode: bgprocess.JobModeBackground,
		OriginTool: "command", StartedAt: now.Add(-10 * time.Second),
		Stages: []hostcmd.StageResult{{Command: "go test ./... &"}},
	}}
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load profiles", err)
	host := prompts.HostFacts{Profiles: profiles, RootCount: 1}
	reader, err := prompts.NewReader(host, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
		Offered:   []string{"recall", "command_stop", "wait", "watch_control"},
	})
	testutil.FailErr(t, "watched reader", err)
	waitSchema := projectedWaitSchemaForTest(t, []string{"watch_match", "process_done"})
	block := inject.RenderCommandJobsBlock(context.Background(), renderer, reader, waitSchema, "sess-watched", jobs, nil, now, "coordinator")
	for _, want := range []string{"handle=cmd-bg-1", "watch=watch-2", "watch_match", "watch_control", "next_cursor"} {
		if !strings.Contains(block, want) {
			t.Fatalf("watched ledger missing %q: %q", want, block)
		}
	}
	if strings.Contains(block, `"kind":"process_done"`) {
		t.Fatalf("watched-only ledger should not instruct direct process_done wait: %q", block)
	}
	withoutControls, err := prompts.NewReader(host, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
		Offered:   []string{"wait"},
	})
	testutil.FailErr(t, "reader without Watch controls", err)
	narrowed := inject.RenderCommandJobsBlock(context.Background(), renderer, withoutControls, projectedWaitSchemaForTest(t, []string{"process_done"}), "sess-watched", jobs, nil, now, "coordinator")
	if !strings.Contains(narrowed, "watch=watch-2") || strings.Contains(narrowed, "watch_match") || strings.Contains(narrowed, "watch_control") {
		t.Fatalf("narrowed Watch ledger = %q", narrowed)
	}
}
