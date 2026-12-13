package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func sedDeliveryReach(t testing.TB) toolreach.Request {
	t.Helper()
	return promptstest.StockToolReach(t, toolreach.ProgramTool).WithPrograms(func(name string) bool {
		return name == "sed"
	})
}

func TestCommandOutputBudgetAndStreamSplitting(t *testing.T) {
	if got := CommandOutputBudget(0); got != 64<<10 {
		t.Fatalf("0 token budget = %d, want %d", got, 64<<10)
	}
	if got := CommandOutputBudget(16384); got != 12<<10 {
		t.Fatalf("16k token budget = %d, want %d", got, 12<<10)
	}
	if got := CommandOutputBudget(32768); got != 12<<10 {
		t.Fatalf("32k token budget = %d, want %d", got, 12<<10)
	}
	if got := CommandOutputBudget(64000); got != 32<<10 {
		t.Fatalf("64k token budget = %d, want %d", got, 32<<10)
	}
	if got := CommandOutputBudget(128000); got != 64<<10 {
		t.Fatalf("128k token budget = %d, want %d", got, 64<<10)
	}
	if got := CommandOutputBudget(200000); got != 64<<10 {
		t.Fatalf("200k token budget = %d, want %d", got, 64<<10)
	}

	if out, errB := splitStreamBudgets(12<<10, 4096, 0); out != 12<<10 || errB != 0 {
		t.Fatalf("stdout-only split = (%d, %d)", out, errB)
	}
	if out, errB := splitStreamBudgets(12<<10, 0, 4096); out != 0 || errB != 12<<10 {
		t.Fatalf("stderr-only split = (%d, %d)", out, errB)
	}
	if out, errB := splitStreamBudgets(12<<10, 4096, 4096); out != 6<<10 || errB != 6<<10 {
		t.Fatalf("dual-stream split = (%d, %d)", out, errB)
	}
}

func TestWindowStreamOutputSnapsToLineBoundariesAndRendersNotice(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&b, "line-%04d: abcdefghijklmnopqrstuvwxyz0123456789\n", i)
	}
	data := []byte(b.String())
	outputPath := "$output/prog-1.stdout"
	delivered, win, ranges, err := windowStreamOutput(t, t.Context(), data, 12<<10, "stdout", "output:program:prog-1:stdout", outputPath)
	testutil.FailErr(t, "windowStreamOutput", err)

	if !win.Truncated || len(ranges) != 2 {
		t.Fatalf("expected truncated window with 2 ranges, got win=%+v ranges=%v", win, ranges)
	}
	if data[win.HeadEndByte-1] != '\n' || data[win.TailStartByte-1] != '\n' {
		t.Fatalf("head/tail did not snap to newline boundary: headEnd=%d tailStart=%d", win.HeadEndByte, win.TailStartByte)
	}
	wantNoticeSub := fmt.Sprintf("(sed -n '%d,%dp' %q) ...", win.HeadEndLine+1, win.HeadEndLine+150, outputPath)
	if !strings.Contains(delivered, wantNoticeSub) {
		t.Fatalf("delivered output missing expected notice %q:\n%s", wantNoticeSub, delivered)
	}
}

func TestRetainOutcomePublicationEligibility(t *testing.T) {
	clean := &tooloutput.StreamSpill{Complete: true}
	limited := &tooloutput.StreamSpill{Complete: false, Failure: &tooloutput.StreamSpillLimitError{Maximum: 256 << 20, Observed: 300 << 20}}
	failed := &tooloutput.StreamSpill{Complete: false, Failure: errors.New("blob copy failed mid-stream")}
	screenErr := errors.New("screening aborted")

	spill, err := retainOutcome(clean, nil)
	if err != nil || spill != clean {
		t.Fatalf("clean spill = (%v, %v), want (spill, nil)", spill, err)
	}
	spill, err = retainOutcome(limited, nil)
	if err != nil || spill != limited {
		t.Fatalf("limit-bounded spill = (%v, %v), want (spill, nil)", spill, err)
	}
	spill, err = retainOutcome(failed, nil)
	if spill != nil || err == nil || !errors.Is(err, failed.Failure) {
		t.Fatalf("failed spill = (%v, %v), want (nil, failure)", spill, err)
	}
	spill, err = retainOutcome(failed, screenErr)
	if spill != nil || err == nil || !errors.Is(err, failed.Failure) || !errors.Is(err, screenErr) {
		t.Fatalf("failed spill with screen error = (%v, %v), want (nil, joined)", spill, err)
	}
	spill, err = retainOutcome(nil, screenErr)
	if spill != nil || !errors.Is(err, screenErr) {
		t.Fatalf("missing spill = (%v, %v), want (nil, screenErr)", spill, err)
	}
	spill, err = retainOutcome(nil, nil)
	if spill != nil || err != nil {
		t.Fatalf("missing spill without error = (%v, %v), want (nil, nil)", spill, err)
	}
}

func TestWindowStreamOutputMarksIncompleteCapture(t *testing.T) {
	data := []byte("alpha one\nalpha two\nalpha three\n")
	outputPath := "$output/prog-1.stdout"
	sample, err := sampleOutput(bytes.NewReader(data), 12<<10)
	testutil.FailErr(t, "sample output", err)
	delivered, win, parts, err := sample.window(t.Context(), sedDeliveryReach(t), "stdout", "output:program:prog-1:stdout", outputPath, false)
	testutil.FailErr(t, "window incomplete capture", err)

	if win.Complete || !win.Truncated {
		t.Fatalf("window = %+v, want complete=false truncated=true", win)
	}
	if !strings.HasPrefix(delivered, string(data)) {
		t.Fatalf("delivered output lost captured prefix:\n%s", delivered)
	}
	if !strings.Contains(delivered, "saved output is incomplete") {
		t.Fatalf("delivered output missing incomplete notice:\n%s", delivered)
	}
	if len(parts) != 1 || parts[0].start != 0 || !bytes.Equal(parts[0].data, data) {
		t.Fatalf("parts = %+v, want the full captured prefix", parts)
	}

	var large strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&large, "line-%04d: abcdefghijklmnopqrstuvwxyz0123456789\n", i)
	}
	largeData := []byte(large.String())
	sample, err = sampleOutput(bytes.NewReader(largeData), 12<<10)
	testutil.FailErr(t, "sample large output", err)
	delivered, win, _, err = sample.window(t.Context(), sedDeliveryReach(t), "stdout", "output:program:prog-1:stdout", outputPath, false)
	testutil.FailErr(t, "window large incomplete capture", err)
	if win.Complete || !win.Truncated {
		t.Fatalf("large window = %+v, want complete=false truncated=true", win)
	}
	if !strings.Contains(delivered, "saved output is incomplete") {
		t.Fatalf("large delivered output missing incomplete notice:\n%s", delivered)
	}
}

func TestPublishOutputAndParseSource(t *testing.T) {
	outputDir := t.TempDir()
	testutil.FailErr(t, "publishOutputCopy", scratch.PublishCommandOutput(outputDir, scratch.CommandOutput{ProgramID: "prog-42", Stream: "stdout"}, strings.NewReader("alpha\nbeta\n")))
	target := filepath.Join(outputDir, "prog-42.stdout")
	info, err := os.Stat(target)
	testutil.FailErr(t, "stat output copy", err)
	if info.Mode().Perm() != 0o444 {
		t.Fatalf("mode = %o, want 0444", info.Mode().Perm())
	}

	prog, stream, ok := parseOutputSource("disk:"+target, outputDir)
	if !ok || prog != "prog-42" || stream != "stdout" {
		t.Fatalf("parseOutputSource(%q) = (%q, %q, %v)", target, prog, stream, ok)
	}
	prog2, stream2, ok2 := parseOutputSource("disk:/@output/prog-42.stderr", outputDir)
	if !ok2 || prog2 != "prog-42" || stream2 != "stderr" {
		t.Fatalf("parseOutputSource(@output) = (%q, %q, %v)", prog2, stream2, ok2)
	}

}

func windowStreamOutput(t testing.TB, ctx context.Context, data []byte, budget int, streamName, ref, outputPath string) (string, api.CommandProgramOutputWindow, [][2]int64, error) {
	t.Helper()
	sample, err := sampleOutput(bytes.NewReader(data), budget)
	if err != nil {
		return "", api.CommandProgramOutputWindow{}, nil, err
	}
	delivered, window, parts, err := sample.window(ctx, sedDeliveryReach(t), streamName, ref, outputPath, true)
	var ranges [][2]int64
	for _, part := range parts {
		if len(part.data) > 0 {
			ranges = append(ranges, [2]int64{part.start, part.start + int64(len(part.data))})
		}
	}
	return delivered, window, ranges, err
}

func TestWindowStreamOutputQuotesPathAndFollowsConcreteSedReach(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&b, "line-%04d: abcdefghijklmnopqrstuvwxyz0123456789\n", i)
	}
	data := []byte(b.String())

	sedAdmitted := promptstest.StockToolReach(t, toolreach.ProgramTool).WithPrograms(func(name string) bool {
		return name == "sed"
	})
	sedDenied := promptstest.StockToolReach(t, toolreach.ProgramTool).WithPrograms(func(name string) bool {
		return name != "sed"
	})
	cmdMissingSchema := toolreach.Offered([]string{toolreach.ProgramTool}).WithPrograms(func(name string) bool {
		return name == "sed"
	})
	cmdNarrowedNoCommandArg := toolreach.Offered([]string{toolreach.ProgramTool}).WithPrograms(func(name string) bool {
		return name == "sed"
	}).WithSchemas(map[string]map[string]any{
		toolreach.ProgramTool: {
			"type":       "object",
			"properties": map[string]any{"description": map[string]any{"type": "string"}},
		},
	})
	cmdUnoffered := promptstest.StockToolReach(t, "recall")

	for _, outputPath := range []string{"$output/my file's.stdout", "sub dir/it's here.stdout"} {
		sample, err := sampleOutput(bytes.NewReader(data), 12<<10)
		testutil.FailErr(t, "sample output", err)

		pos, win, _, err := sample.window(t.Context(), sedAdmitted, "stdout", "output:program:p1:stdout", outputPath, true)
		testutil.FailErr(t, "window sed admitted", err)
		if !strings.Contains(pos, "full output: "+outputPath) {
			t.Fatalf("sed-admitted output lost raw saved path %q:\n%s", outputPath, pos)
		}
		prefix := fmt.Sprintf("(sed -n '%d,%dp' ", win.HeadEndLine+1, win.HeadEndLine+150)
		idx := strings.Index(pos, prefix)
		if idx < 0 {
			t.Fatalf("sed-admitted output missing %q:\n%s", prefix, pos)
		}
		endIdx := strings.Index(pos[idx:], ") ...")
		if endIdx < 0 {
			t.Fatalf("sed-admitted output missing closing paren:\n%s", pos[idx:])
		}
		emittedCmd := pos[idx+1 : idx+endIdx]
		plan, err := commandsurface.ParsePlan(map[string]any{"command": emittedCmd})
		testutil.FailErr(t, "ParsePlan "+emittedCmd, err)
		stages := plan.Stages
		if len(stages) != 1 || stages[0].Name != "sed" || len(stages[0].Args) != 3 || stages[0].Args[0] != "-n" {
			t.Fatalf("emitted command %q parsed into unexpected argv %+v", emittedCmd, stages)
		}
		if stages[0].Args[2] != outputPath {
			t.Fatalf("emitted command %q path operand = %q, want %q", emittedCmd, stages[0].Args[2], outputPath)
		}

		for label, reach := range map[string]toolreach.Request{
			"sed denied":                  sedDenied,
			"command missing schema":      cmdMissingSchema,
			"command narrowed no command": cmdNarrowedNoCommandArg,
			"command unoffered":           cmdUnoffered,
		} {
			neg, _, _, err := sample.window(t.Context(), reach, "stdout", "output:program:p1:stdout", outputPath, true)
			testutil.FailErr(t, "window "+label, err)
			if strings.Contains(neg, "sed -n") {
				t.Fatalf("%s leaked sed command:\n%s", label, neg)
			}
			if !strings.Contains(neg, "full output: "+outputPath) {
				t.Fatalf("%s lost raw saved path %q:\n%s", label, outputPath, neg)
			}
		}
	}
}

func TestRetentionQuotaKeepsTypedScreenedPrefix(t *testing.T) {
	runtime := &ProgramRuntime{Recorder: invocation.NewSQLRecorder(testdbfixture.Open(t, "output.db")), Blobs: blobstore.Store{Root: t.TempDir()}, Projector: captureprojection.New(&secretmatch.Matcher{}, nil)}
	account := runtime.sessionResources("session")
	account.limit = 4 << 20
	stream := newProgramStream(t.Context(), 256<<20, account, nil)
	defer stream.Close()
	body := bytes.Repeat([]byte("screened line\n"), 100000)
	_, err := stream.Write(body)
	testutil.FailErr(t, "capture source stream", err)
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 32 << 20, State: 64 << 20})
	testutil.FailErr(t, "program memory", err)
	run := &programRun{memory: memory}
	run.root.Identity.ProgramID = "program"
	spill, _, err := runtime.retainProgramStream(t.Context(), run, stream, "stdout", captureprojection.Scope{SessionID: "session"})
	testutil.FailErr(t, "retain screened prefix", err)
	defer spill.Close()
	limit := outputDeliveryLimit(spill.Failure)
	if spill.Complete || limit == nil || limit.LimitID != "session_spill_bytes" || limit.Maximum != 4<<20 || limit.Observed <= limit.Maximum {
		t.Fatalf("spill=%+v limit=%+v", spill, limit)
	}
	reader, err := spill.Open(t.Context())
	testutil.FailErr(t, "open prefix", err)
	prefix, err := io.ReadAll(reader)
	testutil.FailErr(t, "read prefix", err)
	testutil.FailErr(t, "close prefix", reader.Close())
	if len(prefix) == 0 || len(prefix) >= len(body) || !bytes.Equal(prefix, body[:len(prefix)]) {
		t.Fatalf("prefix=%d input=%d", len(prefix), len(body))
	}
	testutil.FailErr(t, "release retained prefix", spill.Close())
	testutil.FailErr(t, "release raw stage", stream.Close())
	if account.spill != 0 {
		t.Fatalf("spill quota leaked %d", account.spill)
	}
}

func TestRejectOutputScreenLimitPreservesExitAndAvailableOutput(t *testing.T) {
	exit := 0
	paths := []api.CommandProgramOutputWindow{{OutputPath: "$output/program.stdout"}, {}}
	for _, cause := range []error{
		&captureprojection.LimitError{Resource: "screen_work_units", Maximum: 8, Observed: 9},
		&secretmatch.StreamLimitError{Resource: "screen_work_units", Maximum: 8, Observed: 9},
	} {
		t.Run(fmt.Sprintf("%T", cause), func(t *testing.T) {
			reject := rejectOutputScreenLimit(captureprojection.ScreeningLimit(fmt.Errorf("deliver output: %w", cause)), &exit, paths)
			if reject == nil || reject.Code != "COMMAND_OUTPUT_SCREEN_LIMIT" {
				t.Fatalf("limit classified as %+v", reject)
			}
			details := reject.Data
			if details["resource"] != "screen_work_units" || details["maximum"] != int64(8) || details["observed"] != int64(9) ||
				details["command_exit_recorded"] != true || details["command_exit_status"] != 0 ||
				!slices.Equal(details["saved_output_paths"].([]string), []string{"$output/program.stdout"}) {
				t.Fatalf("limit facts = %+v", details)
			}
			reject = rejectOutputScreenLimit(captureprojection.ScreeningLimit(cause), nil, nil)
			if reject.Data["command_exit_recorded"] != nil || reject.Data["saved_output_paths"] != nil {
				t.Fatalf("unobserved exit or path reported: %+v", reject.Data)
			}
		})
	}
	if reject := rejectOutputScreenLimit(captureprojection.ScreeningLimit(errors.New("other fault")), nil, nil); reject != nil {
		t.Fatalf("non-limit classified as %+v", reject)
	}
}

func TestProgramDeliveryLimitRetainsExecutionOutcome(t *testing.T) {
	child := &tools.ToolInvocationOut{CommandStarted: true}
	tc := tools.ToolContext{Effects: tools.InvocationEffects{Out: child}}
	out := ProgramOutcome{State: "completed", Status: 7}
	limit := &captureprojection.LimitError{Resource: "screen_work_units", Maximum: 8, Observed: 9}
	if !recordOutputScreenLimit(tc, &out, &out.Status, limit) {
		t.Fatal("output screen limit was not recorded")
	}
	if out.State != "completed" || out.Status != 7 || out.OutputLimit == nil || out.OutputLimit.Code != "COMMAND_OUTPUT_SCREEN_LIMIT" {
		t.Fatalf("output delivery rewrote the execution outcome: %+v", out)
	}
	parent := &tools.ToolInvocationOut{}
	parent.MergeChild(child, tools.MergeProgram)
	if !parent.CommandStarted || parent.CommandDeliveryReject == nil || parent.CommandDeliveryReject.Data["command_exit_status"] != 7 {
		t.Fatalf("call lost the program's invocation or delivery facts: %+v", parent.CommandDeliveryReject)
	}
}

type partialFailWriter struct {
	writes atomic.Int32
	prefix []byte
	err    error
}

func (w *partialFailWriter) Write(p []byte) (int, error) {
	w.writes.Add(1)
	take := min(len(p), 3)
	w.prefix = append(w.prefix, p[:take]...)
	return take, w.err
}

type stubManagedPythonRunner struct {
	fn func(context.Context, PythonExecutionRequest) (PythonExecutionResponse, error)
}

func (s stubManagedPythonRunner) ExecuteCommand(ctx context.Context, req PythonExecutionRequest) (PythonExecutionResponse, error) {
	return s.fn(ctx, req)
}

func TestPythonStageNeverDoubleWritesOnPartialWriteError(t *testing.T) {
	dir := t.TempDir()
	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-nodbl"
	tc.Identity.ToolCallID = "call-nodbl"
	tc.Source.ActiveRootID = "root-1"
	tc.Source.Roots = []projectroot.RootRef{{ID: "root-1", Label: "repo", Path: dir}}
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "new program paths", err)

	for _, tcCase := range []struct {
		name     string
		onStderr bool
		stopCode string
	}{
		{name: "stdout partial write error without stop", onStderr: false, stopCode: ""},
		{name: "stderr partial write error without stop", onStderr: true, stopCode: ""},
		{name: "stdout partial write error preserves guest stop", onStderr: false, stopCode: string(pythonruntime.StopWorkLimitExceeded)},
		{name: "stderr partial write error preserves guest stop", onStderr: true, stopCode: string(pythonruntime.StopWorkLimitExceeded)},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			sinkErr := errors.New("downstream broken after prefix")
			fw := &partialFailWriter{err: sinkErr}
			runner := stubManagedPythonRunner{
				fn: func(_ context.Context, req PythonExecutionRequest) (PythonExecutionResponse, error) {
					if tcCase.onStderr {
						_, werr := io.WriteString(req.Stderr, "stderr-prefix-data")
						return PythonExecutionResponse{
							ExitCode:        1,
							Stderr:          "stderr-prefix-data",
							StageStderrUsed: true,
							StageStderrErr:  werr,
							ExecutionID:     "py-exec-nodbl",
							ReceiptID:       "py-rcpt-nodbl",
							StopCode:        tcCase.stopCode,
							StopMsg:         "guest stop",
						}, nil
					}
					_, werr := io.WriteString(req.Stdout, "stdout-prefix-data")
					return PythonExecutionResponse{
						ExitCode:        1,
						Stdout:          "stdout-prefix-data",
						StageStdoutUsed: true,
						StageStdoutErr:  werr,
						ExecutionID:     "py-exec-nodbl",
						ReceiptID:       "py-rcpt-nodbl",
						StopCode:        tcCase.stopCode,
						StopMsg:         "guest stop",
					}, nil
				},
			}
			op := markdownItNativeOperation(toolcontract.CommandSpecification{Name: "markdown-it"}, runner, nil)
			prep, err := op.Prepare(t.Context(), paths, nil, commandprogram.OperationRequest{
				OperationID: "markdown-it",
				Argv:        commandprogram.Fields{{Value: "markdown-it"}, {Value: "in.md"}},
				Invocation:  toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: "p-nodbl", ExecutionID: "s-nodbl"}},
			})
			testutil.FailErr(t, "prepare", err)

			streams := commandprogram.Streams{Input: commandprogram.NullInput(), Output: io.Discard, Error: io.Discard}
			if tcCase.onStderr {
				streams.Error = fw
			} else {
				streams.Output = fw
			}
			res, invokeErr := prep.Invoke(t.Context(), tc, streams)
			if fw.writes.Load() != 1 {
				t.Fatalf("sink write count = %d, want 1 (must never double-write preview after partial failure)", fw.writes.Load())
			}
			if res.Evidence.OwnerRef != "py-rcpt-nodbl" || res.Evidence.EvidenceRef != "py-exec-nodbl" {
				t.Fatalf("receipt/execution evidence not preserved: %+v", res.Evidence)
			}
			if tcCase.stopCode != "" {
				reject := toolrejection.AsToolReject(invokeErr)
				if reject == nil || reject.Code != tcCase.stopCode {
					t.Fatalf("expected preserved guest stop %s, got %v", tcCase.stopCode, invokeErr)
				}
			} else if !errors.Is(invokeErr, sinkErr) {
				t.Fatalf("expected sink error %v, got %v", sinkErr, invokeErr)
			}
		})
	}
}
