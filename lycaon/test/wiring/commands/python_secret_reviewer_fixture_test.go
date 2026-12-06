package commands

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// Start a review of a sealed implementer result through the coordinator task tool.
func enqueuePythonSubjectReviewer(t *testing.T, run *secretSinkRun, parent *api.Session) string {
	t.Helper()
	h := run.h
	ctx := h.OwnerCtx(t, t.Context())
	h.SeedProgress(t, ctx, parent.ID)
	start := func(args map[string]any) string {
		t.Helper()
		tc := h.CoordinatorToolContext(t, ctx, parent, run.dir)
		tc.Effects.Out = &tools.ToolInvocationOut{}
		_, err := h.ToolRegistry.Run(ctx, "task", args, tc)
		testutil.FailErr(t, "start worker", err)
		if tc.Effects.Out.Dispatch == nil {
			t.Fatal("task returned no dispatch")
		}
		return tc.Effects.Out.Dispatch.WorkerID
	}
	run.seed(t, "subject.txt", "original\n")
	run.script.Steps = []wiring.CitableStep{
		{Command: "printf revised > subject.txt"},
		{Tool: "complete_leg", Args: map[string]any{"leg_status": "complete", "brief": "Updated the subject.", "objectives_met": []any{"Updated the subject."}}},
	}
	implementer := wiring.TaskToolArgs("implementer", "Update the subject.", "subject.txt")
	implementer["name"] = "subject-author"
	job := start(implementer)
	testutil.FailErr(t, "settle subject worker", wiring.DrainPendingWorkerJobs(ctx, h, parent.ProjectID, ""))
	round, ok, err := h.Workers.Records.RoundByJob(ctx, job)
	testutil.FailErr(t, "read sealed subject", err)
	if !ok || round.SettledAt == "" || round.CheckpointID == "" {
		t.Fatal("implementer produced no sealed subject")
	}
	names, ok, err := h.Workers.Records.NamesByJob(ctx, job)
	testutil.FailErr(t, "read sealed result handle", err)
	if !ok || names.Handle == "" {
		t.Fatal("settled round has no result handle")
	}
	reviewer := wiring.TaskToolArgs("code-reviewer", "Review the subject.")
	reviewer["name"], reviewer["review_of"] = "subject-reviewer", names.Handle
	reviewer["scope"] = map[string]any{"mode": "read"}
	return start(reviewer)
}
