package inject

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/heldcall"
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
	exited := bgprocess.JobSnapshot{Handle: "crashed", OriginTool: "command", StartedAt: now.Add(-time.Minute), Exited: true, ExitCode: 1, Refusals: new(0)}
	refused := exited
	refused.Handle, refused.Refusals = "refused", new(2)
	lost := exited
	lost.Handle, lost.Refusals = "lost", nil
	held := heldcall.Running{Handle: "held", Tool: "find", Elapsed: time.Minute}
	for _, tc := range []struct {
		name                                   string
		jobs                                   []bgprocess.JobSnapshot
		held                                   []heldcall.Running
		running, exits, hasWatched, unwatchedW bool
	}{
		{"running only", []bgprocess.JobSnapshot{running}, nil, true, false, false, true},
		{"watched only", []bgprocess.JobSnapshot{watched}, nil, true, false, true, false},
		{"watched and unwatched", []bgprocess.JobSnapshot{watched, running}, nil, true, false, true, true},
		{"exited only", []bgprocess.JobSnapshot{exited}, nil, false, true, false, false},
		{"exited with refusals", []bgprocess.JobSnapshot{refused}, nil, false, true, false, false},
		{"exited with lost reports", []bgprocess.JobSnapshot{lost}, nil, false, true, false, false},
		{"running and exited", []bgprocess.JobSnapshot{running, exited}, nil, true, true, false, true},
		{"held only", nil, []heldcall.Running{held}, false, false, false, true},
		{"held and exited", []bgprocess.JobSnapshot{exited}, []heldcall.Running{held}, false, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars := commandJobsVars(tc.jobs, tc.held, now, true)
			if vars["has_running"] != tc.running || vars["has_exited"] != tc.exits || vars["wait_process_done_allowed"] != true ||
				vars["has_held"] != (len(tc.held) > 0) || vars["has_watched"] != tc.hasWatched || vars["has_unwatched_wait"] != tc.unwatchedW {
				t.Fatalf("facts = %+v", vars)
			}
			rows := vars["jobs"].([]map[string]any)
			for i, job := range tc.jobs {
				row := rows[i]
				if row["handle"] != job.Handle || row["exited"] != job.Exited {
					t.Fatalf("row %d = %+v for %+v", i, row, job)
				}
				_, hasElapsed := row["elapsed"]
				rawUnknown, hasUnknown := row["refusals_unknown"]
				unknown, unknownIsBool := rawUnknown.(bool)
				rawCount, hasCount := row["refusals"]
				count, countIsInt := rawCount.(int)
				if job.Exited {
					if row["exit_code"] != job.ExitCode || hasElapsed {
						t.Fatalf("exited row %d = %+v", i, row)
					}
					if !hasUnknown || !unknownIsBool {
						t.Fatalf("exited row %d refusals_unknown = %T (%#v), want typed bool", i, rawUnknown, rawUnknown)
					}
					if job.Refusals == nil {
						if !unknown || hasCount {
							t.Fatalf("unknown refusal row %d = %+v, want refusals_unknown=true and no refusals key", i, row)
						}
					} else {
						if unknown || !hasCount || !countIsInt || count != *job.Refusals {
							t.Fatalf("known refusal row %d = %+v, want refusals_unknown=false and typed int refusals=%d", i, row, *job.Refusals)
						}
					}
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
			for _, surface := range []struct {
				name   string
				render func() string
			}{
				{
					name: "coordinator",
					render: func() string {
						return RenderCommandJobsBlock(context.Background(), promptstest.InjectRenderer(t), coordReader, waitSchema, "session", tc.jobs, tc.held, now, "coordinator")
					},
				},
				{
					name: "worker",
					render: func() string {
						return RenderCommandJobsBlock(context.Background(), promptstest.InjectRenderer(t), workerReader, waitSchema, "session", tc.jobs, tc.held, now, "worker")
					},
				},
			} {
				rendered := surface.render()
				if rendered == "" {
					t.Fatalf("%s ledger did not render", surface.name)
				}
				lines := strings.Split(rendered, "\n")
				for _, job := range tc.jobs {
					if !job.Exited {
						continue
					}
					var jobLine string
					for _, line := range lines {
						if strings.Contains(line, job.Handle) {
							jobLine = line
							break
						}
					}
					if jobLine == "" {
						t.Fatalf("%s ledger missing line for %s:\n%s", surface.name, job.Handle, rendered)
					}
					switch {
					case job.Refusals == nil:
						if !regexp.MustCompile(`\bsandbox_refusals=unknown\b`).MatchString(jobLine) {
							t.Fatalf("%s ledger line for %s missing sandbox_refusals=unknown: %q", surface.name, job.Handle, jobLine)
						}
					case *job.Refusals == 0:
						if strings.Contains(jobLine, "sandbox_refusals=") {
							t.Fatalf("%s ledger line for %s unexpectedly rendered sandbox_refusals: %q", surface.name, job.Handle, jobLine)
						}
					default:
						wantRe := regexp.MustCompile(fmt.Sprintf(`\bsandbox_refusals=%d\b`, *job.Refusals))
						if !wantRe.MatchString(jobLine) {
							t.Fatalf("%s ledger line for %s missing exact sandbox_refusals=%d: %q", surface.name, job.Handle, *job.Refusals, jobLine)
						}
					}
				}
			}
		})
	}
}
