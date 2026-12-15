package command_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type jobOutputSink struct{ session, dir string }

func (s jobOutputSink) SessionOutputDir(session string) (string, bool) {
	return s.dir, session == s.session
}
func (jobOutputSink) MaxSessionBytes() int64 { return 1 << 20 }
func (jobOutputSink) RetainEndedFiles(context.Context, bgprocess.LiveEndedRetention) error {
	return nil
}

type handoffRegistrar struct{ cursor int64 }

func (h handoffRegistrar) HandoffCommand(_ context.Context, _ tools.ToolContext, handle string, _ int64) (command.DerivedCommandHandoff, bool, error) {
	if h.cursor < 0 {
		return command.DerivedCommandHandoff{}, false, errors.New("watch unavailable")
	}
	watch := "watch-" + handle
	return command.DerivedCommandHandoff{Handle: handle, WatchHandle: watch, WaitCondition: awaitstore.Condition{Kind: "watch_match", Handles: []string{watch}}, OutputCursor: h.cursor}, true, nil
}
func (handoffRegistrar) ReconcileShellJoin(context.Context, tools.ToolContext, string) error {
	return nil
}

func TestBackgroundJobHandoffReachesProviderWithAndWithoutWatch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		registrar command.DerivedWatchRegistrar
		publish   bool
		cursor    int64
	}{
		{"unwatched", nil, true, 0},
		{"failed watch", handoffRegistrar{-1}, true, 0},
		{"resumed cursor", handoffRegistrar{2}, true, 2},
		{"no output storage", nil, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, _, _, _ := newDerivedWatchProgramHarness(t)
			f.Runtime.SetDerivedWatches(tc.registrar)
			if tc.publish {
				f.Background.SetLiveOutputSink(jobOutputSink{f.Session, f.OutputDir})
			}
			var inv api.InvocationReceipt
			out := &tools.ToolInvocationOut{}
			f.Configure = func(ctx *tools.ToolContext) {
				ctx.Effects.Out = out
				inv = api.InvocationReceipt{ID: ctx.Invocation.ID, Tool: "command", ToolCallID: ctx.Identity.ToolCallID, Invoked: true}
			}
			raw, err := f.Call(t, t.Context(), "(echo amber) & (echo teal) &")
			testutil.FailErr(t, "launch two jobs", err)
			original := decodeOutcome(t, raw)
			jobs := projectJobs(t, raw, &inv, out.CommandProgram)
			if len(jobs) != 2 || jobs[0].Handle == jobs[1].Handle || !reflect.DeepEqual(original.BackgroundJobs, jobs) {
				t.Fatalf("handoff lost in projection: %+v -> %+v", original.BackgroundJobs, jobs)
			}
			for i, job := range jobs {
				requireJobRequest(t, job, tc.cursor)
				if (job.WatchHandle != "") != (tc.cursor > 0) || (job.WaitCondition != nil) != (tc.cursor > 0) {
					t.Fatalf("unexpected watch %+v", job)
				}
				_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, job.Handle)
				testutil.FailErr(t, "wait for job", err)
				if !tc.publish {
					if job.OutputPath != "" {
						t.Fatalf("unpublished path %q", job.OutputPath)
					}
					continue
				}
				if job.OutputPath != "@output/jobs/"+job.Handle+"/" {
					t.Fatalf("unexpected path %q", job.OutputPath)
				}
				data, err := os.ReadFile(filepath.Join(f.OutputDir, strings.TrimPrefix(job.OutputPath, "@output/"), "output.txt"))
				testutil.FailErr(t, "read job projection", err)
				want := []string{"amber\n", "teal\n"}[i]
				if string(data) != want {
					t.Fatalf("job %s data %q, want %q", job.Handle, data, want)
				}
			}
		})
	}
}

func requireJobRequest(t *testing.T, job command.ProgramBackgroundJob, cursor int64) {
	t.Helper()
	if job.Handle == "" || job.OutputCursor != cursor || job.NextRequest == nil || job.NextRequest.Record.View != "job.output" || job.NextRequest.Record.Params["handle"] != job.Handle || job.NextRequest.Record.Params["cursor"] != float64(cursor) {
		t.Fatalf("invalid job handoff %+v next %+v", job, job.NextRequest)
	}
}

func projectJobs(t *testing.T, body string, inv *api.InvocationReceipt, program *api.CommandProgramReceipt) []command.ProgramBackgroundJob {
	t.Helper()
	msg := api.Message{ID: "result", Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, Content: body, ToolResult: &api.ToolResult{
		Tool: "command", ToolCallID: inv.ToolCallID, Content: body, Outcome: api.ToolResultOutcomeCompleted, Invocation: inv, CommandProgram: program,
	}}
	projected := transcript.Project([]api.Message{msg})
	wire := projected[len(projected)-1].Content
	var metadata command.ProgramOutcome
	for _, line := range strings.Split(wire, "\n") {
		if start := strings.IndexByte(line, '{'); start >= 0 && json.Unmarshal([]byte(line[start:]), &metadata) == nil && metadata.ProgramID == "" && metadata.State != "" {
			return metadata.BackgroundJobs
		}
	}
	t.Fatalf("no projected command metadata: %s", wire)
	return nil
}

func TestProgramParkPromotionExposesLiveOutputAndContinuation(t *testing.T) {
	program := programtest.NewWaitingProgram(programtest.NewManualClock(), programtest.SleepState(120*time.Second))
	f := newParkFixture(t, program)
	f.Background.SetLiveOutputSink(jobOutputSink{f.Session, f.OutputDir})
	refuse := make(chan func(), 1)
	f.Runtime.Evaluate = func(ctx context.Context, plan commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		refuse <- command.HoldStageForRefusal(ctx)
		return program.Evaluate(ctx, plan, ports)
	}
	result := <-f.start(t, map[string]any{"command": "sleep 120; echo done"})
	testutil.FailErr(t, "park program", result.err)
	var pending command.ParkedProgramResult
	testutil.FailErr(t, "decode park", json.Unmarshal([]byte(result.content), &pending))
	if pending.State != "parked" {
		t.Fatalf("program did not park: %s", result.content)
	}
	parked := <-f.parking.parked
	(<-refuse)()
	var promoted settledProgram
	testutil.WaitFor(t, "refusal promotes parked program", func() bool {
		select {
		case promoted = <-parked.settled:
			return true
		default:
			return false
		}
	})
	testutil.FailErr(t, "promote park", promoted.err)
	var job command.RunningProgramResult
	testutil.FailErr(t, "decode promotion", json.Unmarshal([]byte(promoted.result), &job))
	requireJobRequest(t, job.ProgramBackgroundJob, 0)
	if job.ProgramID != pending.ProgramID || job.OutputPath != "@output/jobs/"+job.Handle+"/" || job.WatchHandle != "" {
		t.Fatalf("incorrect promotion: %+v", job)
	}
	program.EndWait()
	_, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, job.Handle)
	testutil.FailErr(t, "finish promoted job", err)
	data, err := os.ReadFile(filepath.Join(f.OutputDir, strings.TrimPrefix(job.OutputPath, "@output/"), "output.txt"))
	testutil.FailErr(t, "read promoted output", err)
	if string(data) != "start\ndone\n" {
		t.Fatalf("promoted output = %q", data)
	}
}
