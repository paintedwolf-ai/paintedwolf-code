package inject

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// Every ledger state carries exactly the facts its sentences need, and every
// state renders.
func TestCommandJobsFactsFollowEachLedgerState(t *testing.T) {
	now := time.Now().UTC()
	coordReader := testCoordReader(t)
	workerReader := testWorkerReader(t)
	running := bgprocess.JobSnapshot{Handle: "server", Mode: bgprocess.JobModeBackground, OriginTool: "command", StartedAt: now.Add(-time.Minute)}
	watched := bgprocess.JobSnapshot{Handle: "watched-build", WatchHandle: "watch-3", Mode: bgprocess.JobModeBackground, OriginTool: "command", StartedAt: now.Add(-time.Minute)}
	exited := bgprocess.JobSnapshot{Handle: "crashed", OriginTool: "command", StartedAt: now.Add(-time.Minute), Exited: true, ExitCode: 1}
	refused := exited
	refused.Handle, refused.Refusals = "refused", 2
	for _, tc := range []struct {
		name                                   string
		jobs                                   []bgprocess.JobSnapshot
		running, exits, hasWatched, unwatchedW bool
	}{
		{"running only", []bgprocess.JobSnapshot{running}, true, false, false, true},
		{"watched only", []bgprocess.JobSnapshot{watched}, true, false, true, false},
		{"watched and unwatched", []bgprocess.JobSnapshot{watched, running}, true, false, true, true},
		{"exited only", []bgprocess.JobSnapshot{exited}, false, true, false, false},
		{"exited with refusals", []bgprocess.JobSnapshot{refused}, false, true, false, false},
		{"running and exited", []bgprocess.JobSnapshot{running, exited}, true, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars := commandJobsVars(tc.jobs, now, true)
			if vars["has_running"] != tc.running || vars["has_exited"] != tc.exits || vars["wait_process_done_allowed"] != true ||
				vars["has_watched"] != tc.hasWatched || vars["has_unwatched_wait"] != tc.unwatchedW {
				t.Fatalf("facts = %+v", vars)
			}
			rows := vars["jobs"].([]map[string]any)
			for i, job := range tc.jobs {
				row := rows[i]
				if row["handle"] != job.Handle || row["exited"] != job.Exited {
					t.Fatalf("row %d = %+v for %+v", i, row, job)
				}
				_, hasElapsed := row["elapsed"]
				if job.Exited && (row["exit_code"] != job.ExitCode || row["refusals"] != job.Refusals || hasElapsed) {
					t.Fatalf("exited row %d = %+v", i, row)
				}
				if !job.Exited && (row["mode"] != job.Mode || !hasElapsed) {
					t.Fatalf("running row %d = %+v", i, row)
				}
			}
			eff, err := extpacks.CatalogForConsumers()
			testutil.FailErr(t, "CatalogForConsumers", err)
			schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
			testutil.FailErr(t, "LoadEffectiveToolSchemas", err)
			waitMeta, _ := schemas.ToolMeta("wait")
			waitSchema := toolschema.ProjectToolArgsSchema("wait", waitMeta.ArgsSchema, toolschema.ProjectOptions{
				PruneWaitConditions: true,
				WaitConditions:      []string{"process_done"},
			})
			if RenderCommandJobsBlock(context.Background(), promptstest.InjectRenderer(t), coordReader, waitSchema, "session", tc.jobs, now, "coordinator") == "" {
				t.Fatal("coordinator ledger did not render")
			}
			if RenderCommandJobsBlock(context.Background(), promptstest.InjectRenderer(t), workerReader, waitSchema, "session", tc.jobs, now, "worker") == "" {
				t.Fatal("worker ledger did not render")
			}
		})
	}
}
