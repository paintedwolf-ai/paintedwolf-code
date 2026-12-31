package command

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/navigationref"
	"github.com/lycaon/lycaon/internal/outputspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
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

// Whatever a program prints and however little of it is kept, a recorded line
// is the line the program printed at that number, and complete means that none
// is missing.
func TestRecordedLinesAreThoseOfTheWindow(t *testing.T) {
	reach := sedDeliveryReach(t)
	var outputs func(rest int) []string
	outputs = func(rest int) []string {
		all := []string{""}
		if rest > 0 {
			for _, tail := range outputs(rest - 1) {
				for _, token := range []string{"a", "\n", "\x1b[0m"} {
					all = append(all, token+tail)
				}
			}
		}
		return all
	}
	for _, output := range outputs(5) {
		for _, budget := range []int{1, 4, 6, 64} {
			for _, ended := range []bool{true, false} {
				if fault := recordedLinesFault(t, reach, output, budget, ended); fault != "" {
					t.Errorf("%q in %d bytes, ended %v: %s", output, budget, ended, fault)
				}
			}
		}
	}
}

func recordedLinesFault(t *testing.T, reach toolreach.Request, output string, budget int, ended bool) string {
	t.Helper()
	windowed := func(data, stream string, complete bool) (string, api.CommandProgramOutputWindow) {
		sample, err := sampleOutput(strings.NewReader(data), budget)
		testutil.FailErr(t, "sample "+stream, err)
		shown, window, _, err := sample.window(t.Context(), reach, stream, "", "$output/prog-1."+stream, complete)
		testutil.FailErr(t, "window "+stream, err)
		return shown, window
	}
	stdout, first := windowed(output, evidence.StreamStdout, ended)
	stderr, second := windowed("e", evidence.StreamStderr, true)
	status := 0
	receipt := &api.CommandProgramReceipt{ID: "prog-1", ParentReceiptID: "receipt-1", State: api.CommandProgramStateCompleted, StatusCode: &status}
	outcome, err := json.Marshal(map[string]any{
		"program_id": receipt.ID, "state": receipt.State, "status": status, "stdout": stdout, "stderr": stderr,
		"outputs": []api.CommandProgramOutputWindow{first, second},
	})
	testutil.FailErr(t, "encode outcome", err)
	recorded, complete := evidence.BuildProgramObservation(toolcontract.ToolCommand, receipt, string(outcome)).RecordedLines()

	printed := textfile.SplitLines(output)
	if first.TotalLines != len(printed) {
		return fmt.Sprintf("the window counts %d lines, want %d", first.TotalLines, len(printed))
	}
	kept, last := 0, int64(0)
	for _, line := range recorded {
		want := evidence.RecordedLine{Number: line.Number, Stream: evidence.StreamStderr, Text: "e"}
		if line.Number >= 1 && line.Number <= int64(len(printed)) {
			want.Stream, want.Text = evidence.StreamStdout, ansi.Strip(printed[line.Number-1])
			kept++
		} else if line.Number != int64(len(printed))+1 {
			return fmt.Sprintf("line %d does not exist", line.Number)
		}
		if line != want || line.Number <= last {
			return fmt.Sprintf("line after %d is %+v, want %+v", last, line, want)
		}
		last = line.Number
	}
	switch {
	case last != int64(len(printed))+1:
		return "the line of stderr is missing"
	case kept != len(printed)-first.OmittedLines:
		return fmt.Sprintf("%d lines are recorded, the window omits %d of %d", kept, first.OmittedLines, len(printed))
	case complete != (ended && kept == len(printed)):
		return fmt.Sprintf("complete %v with %d of %d lines", complete, kept, len(printed))
	}
	return ""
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
	// Beside the captured stream and the room for the next command, less than the
	// stream's full published size is free so retention keeps a screened prefix.
	const total = 6 << 20
	LimitSessionSpill(runtime, "session", total)
	account := runtime.sessionResources("session")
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
	if spill.Complete || limit == nil || limit.LimitID != "session_spill_bytes" || limit.Maximum != total-commandStartBytes || limit.Observed <= limit.Maximum {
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
	hold := account.NewKeptHold()
	testutil.FailErr(t, "reserve the whole space again", hold.ReserveKept(t.Context(), tooloutput.KeptEntry, total))
	hold.Close()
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
			if reject == nil || reject.Code != policycode.CommandOutputScreenLimit {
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
	parent.MergeChild(t.Context(), child, tools.MergeProgram)
	if !parent.CommandStarted || parent.CommandDeliveryReject == nil || parent.CommandDeliveryReject.Data["command_exit_status"] != 7 {
		t.Fatalf("call lost the program's invocation or delivery facts: %+v", parent.CommandDeliveryReject)
	}
}

func TestFitChangedFilesExactBoundaryAndEscapedBytes(t *testing.T) {
	base := ProgramOutcome{
		ProgramID:        "prog-budget",
		DetailRef:        "output:program-source:prog-budget",
		State:            "completed",
		Status:           0,
		ExecutedChildren: 1,
		CompletedEffects: 3,
	}
	// Include quotes, backslashes, tabs, newlines, and multibyte Unicode to verify
	// literaljson.Marshal exact byte accounting.
	effects := []string{
		`$scratch/a"quote.yml`,
		`$scratch/b\slash.yml`,
		"$scratch/c\ttab-λ.yml",
		"$scratch/d\nnewline-entry.yml",
		"$scratch/nested/directory/longer-filename-01.yml",
		"$scratch/nested/directory/longer-filename-02.yml",
	}
	full := base
	full.ChangedFiles = effects
	fullEncoded, err := literaljson.Marshal(full)
	testutil.FailErr(t, "marshal exact fit", err)
	exactBudget := len(fullEncoded)

	// Exact fit: all effects included, no omission or truncation metadata.
	gotExact, err := fitChangedFiles(base, effects, 0, false, exactBudget, "$output/prog-budget.effects")
	testutil.FailErr(t, "fit exact", err)
	if !slices.Equal(gotExact.ChangedFiles, effects) {
		t.Fatalf("exact fit changed_files = %v, want %v", gotExact.ChangedFiles, effects)
	}
	if gotExact.OmittedChangedFiles != 0 || gotExact.ChangedFilesTruncated || gotExact.ChangedFilesPath != "" {
		t.Fatalf("exact fit set overflow metadata: %+v", gotExact)
	}

	// 1 byte over: overflow triggers, longest prefix including overflow metadata fits exactBudget-1.
	gotOver, err := fitChangedFiles(base, effects, 0, false, exactBudget-1, "$output/prog-budget.effects")
	testutil.FailErr(t, "fit 1 byte over", err)
	if !gotOver.ChangedFilesTruncated || gotOver.OmittedChangedFiles == 0 || gotOver.ChangedFilesPath != "$output/prog-budget.effects" {
		t.Fatalf("1 byte over did not mark overflow: %+v", gotOver)
	}
	if len(gotOver.ChangedFiles)+gotOver.OmittedChangedFiles != len(effects) {
		t.Fatalf("prefix %d + omitted %d != total %d", len(gotOver.ChangedFiles), gotOver.OmittedChangedFiles, len(effects))
	}
	overEncoded, err := literaljson.Marshal(gotOver)
	testutil.FailErr(t, "marshal overflow", err)
	if len(gotOver.ChangedFiles) > 0 && len(overEncoded) > exactBudget-1 {
		t.Fatalf("overflow receipt %d bytes exceeds budget %d", len(overEncoded), exactBudget-1)
	}
	// Verify prefix is maximal: adding one more effect would exceed exactBudget-1.
	if len(gotOver.ChangedFiles) < len(effects) {
		next := gotOver
		next.ChangedFiles = effects[:len(gotOver.ChangedFiles)+1]
		next.OmittedChangedFiles = len(effects) - len(next.ChangedFiles)
		nextEncoded, err := literaljson.Marshal(next)
		testutil.FailErr(t, "marshal next prefix", err)
		if len(nextEncoded) <= exactBudget-1 {
			t.Fatalf("prefix was not maximal: prefix %d fit in %d bytes (budget %d)", len(next.ChangedFiles), len(nextEncoded), exactBudget-1)
		}
	}

	// Upstream pre-omitted count forces truncation even when retained slice fits budget.
	gotPre, err := fitChangedFiles(base, effects[:1], 5, false, exactBudget+512, "$output/prog-budget.effects")
	testutil.FailErr(t, "fit pre-omitted", err)
	if !gotPre.ChangedFilesTruncated || gotPre.OmittedChangedFiles != 5 || !slices.Equal(gotPre.ChangedFiles, effects[:1]) {
		t.Fatalf("pre-omitted fit = %+v, want truncated with 5 omitted and 1 retained", gotPre)
	}

	// Zero-prefix tight-budget edge case: even when 0-prefix + full overflow metadata
	// exceeds budget, serialized output must still respect <= budget whenever base fits.
	baseEncoded, err := literaljson.Marshal(base)
	testutil.FailErr(t, "marshal base", err)
	for _, tightBudget := range []int{len(baseEncoded), len(baseEncoded) + 32, len(baseEncoded) + 64} {
		gotTight, err := fitChangedFiles(base, effects, 0, false, tightBudget, "$output/prog-budget.effects")
		testutil.FailErr(t, "fit tight budget", err)
		tightBytes, err := literaljson.Marshal(gotTight)
		testutil.FailErr(t, "marshal tight budget", err)
		if len(tightBytes) > tightBudget {
			t.Fatalf("tight budget %d exceeded: serialized %d bytes (%s)", tightBudget, len(tightBytes), tightBytes)
		}
		if len(gotTight.ChangedFiles) != 0 {
			t.Fatalf("tight budget %d unexpectedly kept changed_files: %+v", tightBudget, gotTight.ChangedFiles)
		}
	}
}

func TestSnapshotChangedFilesUsesCanonicalDisplayAndDeduplicatesInOrder(t *testing.T) {
	tctx, app, lib, scratchDir, outputDir := dirDisplayContext(t)
	tctx.Effects.Out = &tools.ToolInvocationOut{}
	ctx := t.Context()
	tctx.RecordChangedFile(ctx, filepath.Join(scratchDir, "docker-compose.yml"))
	tctx.RecordChangedFile(ctx, filepath.Join(app, "src", "main.go"))
	tctx.RecordChangedFile(ctx, filepath.Join(lib, "pkg", "util.go"))
	tctx.RecordChangedFile(ctx, filepath.Join(outputDir, "report.txt"))
	tctx.RecordChangedFile(ctx, filepath.Join(scratchDir, "docker-compose.yml"))

	got, preOmitted, incomplete := snapshotChangedFiles(tctx)
	want := []string{
		"$scratch/docker-compose.yml",
		"src/main.go",
		"@lib/pkg/util.go",
		"$output/report.txt",
	}
	if preOmitted != 0 || incomplete || !slices.Equal(got, want) {
		t.Fatalf("snapshotChangedFiles = (%v, %d, %v), want (%v, 0, false)", got, preOmitted, incomplete, want)
	}
	for _, entry := range got {
		if filepath.IsAbs(entry) {
			t.Fatalf("canonical address leaked machine-absolute path: %q", entry)
		}
	}
}

// recordedChangedFiles states the recorded paths as the receipt would, without
// the screening and retention that program_changed_files_test.go exercises.
func recordedChangedFiles(tc tools.ToolContext) changedFiles {
	paths, omitted, incomplete := snapshotChangedFiles(tc)
	return changedFiles{paths: paths, total: len(paths) + omitted, incomplete: incomplete}
}

// watchBound is the widest handoff the watch store can register for handle.
func watchBound(handle string) DerivedCommandHandoff {
	h := watch.DerivedCommandHandoffBound(handle, 0)
	return DerivedCommandHandoff{Handle: h.Handle, WatchHandle: h.WatchHandle, WaitCondition: h.WaitCondition, OutputCursor: h.OutputCursor}
}

// deliverChangedFiles fits files onto base with no inline streams and states
// them as the delivered receipt does.
func deliverChangedFiles(run *programRun, base ProgramOutcome, files changedFiles) (ProgramOutcome, error) {
	fitted, err := fitReceipt(context.Background(), run, nil, base, files, receiptFacts{})
	if err != nil {
		return ProgramOutcome{}, err
	}
	return applyChangedFiles(base, fitted), nil
}

func TestCommandEffectsEndToEndSessionFolderAmbiguityTrimmedFailureAndUncertain(t *testing.T) {
	appDir := resolvedTempDir(t)
	proj := &project.Project{
		ID:    "proj-e2e",
		Roots: []project.Root{{ID: "root-app", Label: "app", Path: appDir, IsPrimary: true}},
	}

	makeToolMsg := func(msgID, callID, progID string, status int, state string, outcome ProgramOutcome, sc *api.SourceContext) api.Message {
		raw, err := literaljson.Marshal(outcome)
		testutil.FailErr(t, "marshal outcome", err)
		st := status
		return api.Message{
			ID:            msgID,
			Role:          api.MessageRoleTool,
			Origin:        api.MessageOriginTool,
			Authority:     api.ContentAuthorityNone,
			TrustTier:     api.ContentTrustTierUntrusted,
			Content:       string(raw),
			SourceContext: sc,
			ToolResult: &api.ToolResult{
				Tool:       "command",
				ToolCallID: callID,
				Content:    string(raw),
				Outcome:    api.ToolResultOutcomeCompleted,
				Invocation: &api.InvocationReceipt{ID: "inv-" + callID, Tool: "command", ToolCallID: callID, Invoked: true},
				CommandProgram: &api.CommandProgramReceipt{
					ID:              progID,
					ParentReceiptID: "inv-" + callID,
					State:           api.CommandProgramState(state),
					StatusCode:      &st,
				},
			},
		}
	}

	runReplyPipeline := func(msgs []api.Message, reply string) (*api.SourceContext, []api.NavigationReference) {
		projected := transcript.ProjectFor(transcript.AudiencePublisher, msgs)
		req, capture := modelcall.CaptureSourceRequest(modelcall.CompletionRequest{Messages: projected})
		req.CaptureSources()
		completionCtx := capture.ForCompletion(&modelcall.Completion{Content: reply})
		replyCtx := sourceref.Mentioned(completionCtx, reply)
		refs := navigationref.BuildProjectPathReferences(proj, reply, replyCtx, "root-app")
		return replyCtx, refs
	}

	// 1. Session-folder write + bare-name reply resolves through fitted request.
	out1 := &tools.ToolInvocationOut{}
	tc1 := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: proj.ID, SessionID: "sess-1"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root-app", Label: "app", Path: appDir, IsPrimary: true}}, ActiveRootID: "root-app"},
		Effects:  tools.InvocationEffects{Out: out1},
	}
	fileA := filepath.Join(appDir, "dir1", "config.yaml")
	tc1.RecordSourcePath(fileA, api.NavigationEntryKindFile)
	tc1.RecordChangedFile(t.Context(), fileA)
	run1 := &programRun{tc: tc1, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-1"}}}
	outcome1, err := deliverChangedFiles(run1, ProgramOutcome{ProgramID: "prog-1", State: "completed", Status: 0, CompletedEffects: 1}, recordedChangedFiles(run1.tc))
	testutil.FailErr(t, "applyChangedFiles 1", err)
	msg1 := makeToolMsg("msg-1", "call-1", "prog-1", 0, "completed", outcome1, out1.SourceContext)

	replyCtx, refs := runReplyPipeline([]api.Message{msg1}, "Updated `config.yaml`.")
	if len(replyCtx.Locations) != 1 || replyCtx.Locations[0].Path != "dir1/config.yaml" {
		t.Fatalf("replyCtx = %+v, want dir1/config.yaml", replyCtx)
	}
	if len(refs) != 1 || refs[0].Status != api.NavigationResolved || refs[0].Path != "dir1/config.yaml" {
		t.Fatalf("refs = %+v, want 1 resolved ref to dir1/config.yaml", refs)
	}

	// 2. Two commands writing same basename in different folders -> bare name ambiguous; distinguishing path resolves.
	out2 := &tools.ToolInvocationOut{}
	tc2 := tc1
	tc2.Effects = tools.InvocationEffects{Out: out2}
	fileB := filepath.Join(appDir, "dir2", "config.yaml")
	tc2.RecordSourcePath(fileB, api.NavigationEntryKindFile)
	tc2.RecordChangedFile(t.Context(), fileB)
	run2 := &programRun{tc: tc2, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-2"}}}
	outcome2, err := deliverChangedFiles(run2, ProgramOutcome{ProgramID: "prog-2", State: "completed", Status: 0, CompletedEffects: 1}, recordedChangedFiles(run2.tc))
	testutil.FailErr(t, "applyChangedFiles 2", err)
	msg2 := makeToolMsg("msg-2", "call-2", "prog-2", 0, "completed", outcome2, out2.SourceContext)

	_, ambigRefs := runReplyPipeline([]api.Message{msg1, msg2}, "Updated `config.yaml` and `dir2/config.yaml`.")
	if len(ambigRefs) != 2 {
		t.Fatalf("expected 2 refs (1 ambiguous, 1 resolved), got %+v", ambigRefs)
	}
	if ambigRefs[0].Status != api.NavigationAmbiguous || len(ambigRefs[0].Candidates) != 2 {
		t.Fatalf("bare name ref = %+v, want ambiguous with 2 candidates", ambigRefs[0])
	}
	if ambigRefs[1].Status != api.NavigationResolved || ambigRefs[1].Path != "dir2/config.yaml" {
		t.Fatalf("distinguishing path ref = %+v, want resolved dir2/config.yaml", ambigRefs[1])
	}

	// 3. Trimmed control: tool result trimmed out of fitted request -> reply keeps no location.
	trimmedCtx, trimmedRefs := runReplyPipeline([]api.Message{
		{ID: "msg-user", Role: api.MessageRoleUser, Content: "Summarize what changed."},
	}, "Updated `config.yaml`.")
	if len(trimmedCtx.Locations) != 0 || len(trimmedRefs) != 0 {
		t.Fatalf("trimmed request retained locations=%+v refs=%+v", trimmedCtx, trimmedRefs)
	}

	// 4. Command failing after a completed write still lists the completed write.
	parentOut := &tools.ToolInvocationOut{}
	stageOut := &tools.ToolInvocationOut{}
	stageOut.RecordChangedFile(t.Context(), filepath.Join(appDir, "partial.txt"))
	parentOut.MergeChild(t.Context(), stageOut, tools.MergeStageFailed)
	tcFail := tc1
	tcFail.Effects = tools.InvocationEffects{Out: parentOut}
	runFail := &programRun{tc: tcFail, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-fail"}}}
	outcomeFail, err := deliverChangedFiles(runFail, ProgramOutcome{ProgramID: "prog-fail", State: "failed", Status: 1, CompletedEffects: 1}, recordedChangedFiles(runFail.tc))
	testutil.FailErr(t, "applyChangedFiles failed", err)
	if !slices.Equal(outcomeFail.ChangedFiles, []string{"partial.txt"}) {
		t.Fatalf("failed command after completed write ChangedFiles = %v, want [partial.txt]", outcomeFail.ChangedFiles)
	}

	// 5. Command with uncertain effect (not committed) does not list it as changed.
	uncertainOut := &tools.ToolInvocationOut{}
	tcUncertain := tc1
	tcUncertain.Effects = tools.InvocationEffects{Out: uncertainOut}
	runUncertain := &programRun{tc: tcUncertain, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-uncertain"}}}
	outcomeUncertain, err := deliverChangedFiles(runUncertain, ProgramOutcome{ProgramID: "prog-uncertain", State: "failed", Status: 1, UncertainEffects: 1}, recordedChangedFiles(runUncertain.tc))
	testutil.FailErr(t, "applyChangedFiles uncertain", err)
	if len(outcomeUncertain.ChangedFiles) != 0 || outcomeUncertain.OmittedChangedFiles != 0 || outcomeUncertain.ChangedFilesTruncated {
		t.Fatalf("uncertain effect listed changed files: %+v", outcomeUncertain)
	}
}

func TestExternalMergeSortDedupLargeSkewedMultiChunk(t *testing.T) {
	// More runs than one merge takes forces an intermediate merge level.
	totalInputs := spillDedupChunk*(spillMergeFanIn+2) + spillDedupChunk/2
	distinct := totalInputs / 3
	inputs := make([]string, 0, totalInputs)
	want := make([]string, 0, distinct)
	seen := make(map[string]struct{}, distinct)
	prefixSeen := map[string]struct{}{
		"prefix/already-in-memory.go": {},
	}

	for i := range totalInputs {
		var p string
		switch {
		case i%17 == 0:
			p = "prefix/already-in-memory.go"
		case i%3 == 0:
			// Heavy skew: 50 hot paths repeated many times.
			p = fmt.Sprintf("hot/skew-%02d.go", i%50)
		default:
			p = fmt.Sprintf("pkg/mod-%06d/file.go", i%distinct)
		}
		inputs = append(inputs, "/abs/"+p)
		if _, inPrefix := prefixSeen[p]; inPrefix {
			continue
		}
		if _, dup := seen[p]; !dup {
			seen[p] = struct{}{}
			want = append(want, p)
		}
	}

	displayCalls := 0
	var got []string
	uniqueCount, err := dedupSpilledChangedFiles(
		t.Context(),
		func(fn func(string) error) error {
			for _, in := range inputs {
				if err := fn(in); err != nil {
					return err
				}
			}
			return nil
		},
		func(abs string) string {
			displayCalls++
			return strings.TrimPrefix(abs, "/abs/")
		},
		prefixSeen,
		func(display string) error {
			got = append(got, display)
			return nil
		},
	)
	testutil.FailErr(t, "dedupSpilledChangedFiles", err)

	if displayCalls != len(inputs) {
		t.Fatalf("displayFn called %d times, want exact single canonicalization pass (%d)", displayCalls, len(inputs))
	}
	if uniqueCount != len(want) || !slices.Equal(got, want) {
		t.Fatalf("dedup mismatch: uniqueCount=%d got=%d want=%d", uniqueCount, len(got), len(want))
	}
}

func TestExternalMergeSortDedupHonorsCanceledContext(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := dedupSpilledChangedFiles(
		canceledCtx,
		func(fn func(string) error) error {
			// One entry past a chunk flushes a run on the canceled context.
			for i := range spillDedupChunk + 1 {
				if err := fn(fmt.Sprintf("/abs/f-%05d.go", i)); err != nil {
					return err
				}
			}
			return nil
		},
		func(abs string) string { return strings.TrimPrefix(abs, "/abs/") },
		nil,
		func(string) error { return nil },
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("dedupSpilledChangedFiles(canceled) err = %v, want context.Canceled", err)
	}
}

// changedFilesFixture is one recorded program with retained outputs, so its
// changed files take the production screening, retention and publication path.
type changedFilesFixture struct {
	rt      *ProgramRuntime
	outputs *invocation.ProgramOutputRetention
	run     *programRun
	out     *tools.ToolInvocationOut
	appDir  string
	folders scratch.Directories
	session string
	scope   captureprojection.Scope
}

func newChangedFilesFixture(t *testing.T, session, programID string, contextWindow int) *changedFilesFixture {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	folders, err := scratch.New(cfg).Ensure(session)
	testutil.FailErr(t, "ensure session folders", err)
	ctx := t.Context()

	database := testdbfixture.Open(t, session+".db")
	testdbseed.InsertWorkflowRun(t, database, "run-"+session, session, testdbseed.DefaultProjectID)
	recorder := invocation.NewSQLRecorder(database)
	blobs := blobstore.Store{Root: t.TempDir()}
	rt := &ProgramRuntime{Recorder: recorder, Blobs: blobs, Projector: captureprojection.New(&secretmatch.Matcher{}, nil)}

	appDir := resolvedTempDir(t)
	out := &tools.ToolInvocationOut{}
	t.Cleanup(func() { _ = out.CloseChangedFilesSpool() })
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: testdbseed.DefaultProjectID, SessionID: session},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "app", Path: appDir, IsPrimary: true}}, ActiveRootID: "r1"},
		Host:     tools.InvocationHost{ModelContextWindow: contextWindow, SessionScratchDir: folders.Scratch, SessionOutputDir: folders.Output},
		Effects:  tools.InvocationEffects{Out: out},
	}

	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 32 << 20, State: 64 << 20})
	testutil.FailErr(t, "NewProgramMemory", err)
	contract, _ := toolcontract.Lookup("command")
	parent, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: session, ToolCallID: "call-" + session, ToolName: "command",
		Args: map[string]any{"command": "touch"}, Contract: contract,
	})
	testutil.FailErr(t, "recorder.Begin", err)
	digest := strings.Repeat("a", 64)
	source := "output:program-source:" + programID
	testutil.FailErr(t, "recorder.BeginProgram", recorder.BeginProgram(ctx, toolcontract.ProgramStart{
		Version: toolcontract.ProgramVersion{
			ProgramID: programID, ParentReceiptID: parent.ID, RootExecutionID: "00000000-0000-0000-0000-0000000000ff",
			LanguageVersion: toolcontract.LanguageVersion, CatalogDigest: toolcontract.LanguageCatalogDigest(),
			SourceUnitID: "submitted", SourceDigest: digest, SourceReference: source,
		},
		PlanReference: "output:validated-plan", SourceExact: true, SyntaxValidated: true,
		Sources: []toolcontract.ProgramSource{{
			UnitID:          "submitted",
			Pin:             toolcontract.SourcePin{SourceID: "submitted-program", Revision: digest, Representation: toolcontract.UTF8SourceBytes, SHA256: digest, EndByte: 5},
			DetailReference: source,
		}},
		Nodes: []toolcontract.ProgramNode{{ID: "node-1", SourceUnitID: "submitted", Span: toolcontract.SourceSpan{StartByte: 0, EndByte: 5, Line: 1, Column: 1}}},
	}))
	outputs, err := invocation.NewProgramOutputRetention(ctx, recorder, blobs, session, folders.Output, rt.sessionResources(session))
	testutil.FailErr(t, "NewProgramOutputRetention", err)
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load command catalog", err)

	return &changedFilesFixture{
		rt: rt, outputs: outputs, out: out, appDir: appDir, folders: folders, session: session,
		run:   &programRun{tc: tc, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: programID}}, memory: memory, catalog: catalog},
		scope: captureprojection.Scope{SessionID: session},
	}
}

func (f *changedFilesFixture) record(t *testing.T, rel string) {
	abs := filepath.Join(f.appDir, filepath.FromSlash(rel))
	f.run.tc.RecordSourcePath(abs, api.NavigationEntryKindFile)
	f.run.tc.RecordChangedFile(t.Context(), abs)
}

// retain screens and retains the list, then publishes the program's outputs.
func (f *changedFilesFixture) retain(t *testing.T) changedFiles {
	t.Helper()
	files, err := f.rt.retainChangedFiles(t.Context(), f.run, f.outputs, f.scope)
	testutil.FailErr(t, "retainChangedFiles", err)
	damaged, err := f.rt.materializeProgramOutputs(t.Context(), f.outputs, f.session, f.run.root.Identity.ProgramID, f.folders.Output)
	testutil.FailErr(t, "materializeProgramOutputs", err)
	if damaged != "" {
		t.Fatalf("unexpected damaged outputs: %s", damaged)
	}
	return files
}

func (f *changedFilesFixture) listFile() string {
	return filepath.Join(f.folders.Output, f.run.root.Identity.ProgramID+".effects")
}

func readEffectsList(t *testing.T, r interface{ Read([]byte) (int, error) }) []string {
	t.Helper()
	var paths []string
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		var entry string
		testutil.FailErr(t, "decode effects line", json.Unmarshal(scanner.Bytes(), &entry))
		paths = append(paths, entry)
	}
	testutil.FailErr(t, "scan effects list", scanner.Err())
	return paths
}

func TestChangedFilesOverflowListIsRetainedInFirstSeenOrderAndSessionScoped(t *testing.T) {
	const programID = "00000000-0000-0000-0000-000000000011"
	f := newChangedFilesFixture(t, "sess-overflow", programID, 16384)

	// More paths than the in-memory cap, a name with a literal newline, and
	// repeated post-cap writes interleaved with new post-cap paths.
	var wantAll []string
	for i := range tools.MaxChangedFiles {
		rel := fmt.Sprintf("nested/module-%04d/very-long-component-name-file-%04d.go", i, i)
		if i == 1 {
			rel = "nested/with\nnewline/file-001.go"
		}
		f.record(t, rel)
		wantAll = append(wantAll, rel)
	}
	postCap := make([]string, 9)
	for i := range postCap {
		postCap[i] = fmt.Sprintf("nested/postcap-%02d/very-long-component-name-post-%02d.go", i, i)
	}
	wantAll = append(wantAll, postCap...)
	for _, rel := range []string{
		postCap[0], postCap[1], postCap[0], postCap[2], wantAll[0], postCap[1], postCap[3], postCap[4],
		postCap[2], postCap[5], postCap[6], postCap[0], postCap[7], postCap[8], postCap[8], postCap[3],
	} {
		f.record(t, rel)
	}

	files := f.retain(t)
	if files.total != len(wantAll) || files.incomplete || files.listPath != "$output/"+programID+".effects" {
		t.Fatalf("retained list = total %d incomplete %v path %q, want %d complete at $output/%s.effects", files.total, files.incomplete, files.listPath, len(wantAll), programID)
	}
	fitted, err := deliverChangedFiles(f.run, ProgramOutcome{ProgramID: programID, DetailRef: "output:program-source:" + programID, State: "completed", ExecutedChildren: 1, CompletedEffects: len(wantAll)}, files)
	testutil.FailErr(t, "applyChangedFiles", err)
	if !fitted.ChangedFilesTruncated || fitted.ChangedFilesPath != files.listPath || len(fitted.ChangedFiles)+fitted.OmittedChangedFiles != len(wantAll) {
		t.Fatalf("receipt = %d inline + %d omitted at %q truncated %v, want %d at %q", len(fitted.ChangedFiles), fitted.OmittedChangedFiles, fitted.ChangedFilesPath, fitted.ChangedFilesTruncated, len(wantAll), files.listPath)
	}
	encoded, err := literaljson.Marshal(fitted)
	testutil.FailErr(t, "marshal receipt", err)
	if budget := CommandOutputBudget(f.run.tc.Host.ModelContextWindow); len(encoded) > budget {
		t.Fatalf("receipt %d bytes exceeds budget %d", len(encoded), budget)
	}

	reads := projectpaths.NewReadSession(nil, f.run.tc)
	defer reads.Close()
	resolved, err := reads.Resolve(t.Context(), "@output/"+programID+".effects")
	testutil.FailErr(t, "resolve own effects list", err)
	file, err := reads.Open(t.Context(), resolved)
	testutil.FailErr(t, "open own effects list", err)
	got := readEffectsList(t, file)
	testutil.FailErr(t, "close effects list", file.Close())
	if !slices.Equal(got, wantAll) {
		t.Fatalf("effects list has %d entries, want %d in first-seen order", len(got), len(wantAll))
	}

	otherFolders, err := scratch.New(os.Getenv("LYCAON_CONFIG_DIR")).Ensure("sess-other")
	testutil.FailErr(t, "other session folders", err)
	other := f.run.tc
	other.Identity.SessionID = "sess-other"
	other.Host.SessionScratchDir, other.Host.SessionOutputDir = otherFolders.Scratch, otherFolders.Output
	otherReads := projectpaths.NewReadSession(nil, other)
	defer otherReads.Close()
	if _, err := otherReads.Resolve(t.Context(), f.listFile()); err == nil {
		t.Fatal("another session resolved this session's effects list")
	}

	// A truncated context binds no bare names, on the first page or past it.
	proj := &project.Project{ID: testdbseed.DefaultProjectID, Roots: []project.Root{{ID: "r1", Label: "app", Path: f.appDir, IsPrimary: true}}}
	reply := fmt.Sprintf("Updated `%s` and `%s`.", filepath.Base(wantAll[0]), filepath.Base(wantAll[len(wantAll)-1]))
	if refs := navigationref.BuildProjectPathReferences(proj, reply, f.out.SourceContext, "r1"); len(refs) != 0 {
		t.Fatalf("truncated context bound bare names: %+v", refs)
	}
}

func TestChangedFilesScreenSecretShapedPathsInlineAndInTheList(t *testing.T) {
	const programID = "00000000-0000-0000-0000-000000000012"
	secret := "sk-live-changed-file-secret-0123456789"
	f := newChangedFilesFixture(t, "sess-secret", programID, 16384)
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{Name: "token", Secret: secret, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle, Source: secretmatch.SourceRememberedMatch, NonDisclosable: true}}
	})
	f.rt.Projector = captureprojection.New(matcher, nil)

	// The secret lands both in the in-memory prefix and past the cap.
	f.record(t, "config/"+secret+"/first.env")
	for i := range tools.MaxChangedFiles {
		f.record(t, fmt.Sprintf("pkg-%04d/file.go", i))
	}
	f.record(t, "late/"+secret+".env")

	files := f.retain(t)
	if files.incomplete || files.listPath == "" || files.total != tools.MaxChangedFiles+2 {
		t.Fatalf("retained list = %+v, want a complete published list of %d", files, tools.MaxChangedFiles+2)
	}
	fitted, err := deliverChangedFiles(f.run, ProgramOutcome{ProgramID: programID, State: "completed", CompletedEffects: files.total}, files)
	testutil.FailErr(t, "applyChangedFiles", err)
	encoded, err := literaljson.Marshal(fitted)
	testutil.FailErr(t, "marshal receipt", err)
	if len(fitted.ChangedFiles) == 0 || !strings.HasPrefix(fitted.ChangedFiles[0], "config/") {
		t.Fatalf("receipt lost the screened first path: %v", fitted.ChangedFiles[:min(1, len(fitted.ChangedFiles))])
	}
	exposure.Absent(t, string(encoded), secret)
	list, err := os.ReadFile(f.listFile())
	testutil.FailErr(t, "read effects list", err)
	exposure.Absent(t, string(list), secret)
	if lines := strings.Count(string(list), "\n"); lines != files.total {
		t.Fatalf("effects list has %d lines, want %d", lines, files.total)
	}
}

func TestChangedFilesThatCannotBeListedWholeStateTheirPrefixWithoutAList(t *testing.T) {
	t.Run("recording lost paths", func(t *testing.T) {
		f := newChangedFilesFixture(t, "sess-incomplete", "00000000-0000-0000-0000-000000000013", 16384)
		f.out.ChangedFiles.Incomplete = true
		for i := range 20 {
			f.record(t, fmt.Sprintf("f-%02d.go", i))
		}
		f.out.ChangedFiles.Omitted = 5

		files := f.retain(t)
		fitted, err := deliverChangedFiles(f.run, ProgramOutcome{ProgramID: f.run.root.Identity.ProgramID, State: "completed", CompletedEffects: 25}, files)
		testutil.FailErr(t, "applyChangedFiles", err)
		if fitted.ChangedFilesPath != "" || !fitted.ChangedFilesTruncated || fitted.OmittedChangedFiles != 5 || len(fitted.ChangedFiles) != 20 {
			t.Fatalf("receipt = %+v, want 20 inline, 5 omitted, truncated, no list", fitted)
		}
		if f.out.SourceContext == nil || f.out.SourceContext.Truncated || len(f.out.SourceContext.Locations) != 20 {
			t.Fatalf("receipt fitting changed the navigation context: %+v", f.out.SourceContext)
		}
		if _, err := os.Stat(f.listFile()); !os.IsNotExist(err) {
			t.Fatalf("an incomplete list was published: %v", err)
		}
	})

	t.Run("list exceeds the retained stream bound", func(t *testing.T) {
		f := newChangedFilesFixture(t, "sess-bounded", "00000000-0000-0000-0000-000000000014", 16384)
		var prefixBytes int
		for i := range tools.MaxChangedFiles + 64 {
			rel := fmt.Sprintf("dir-%04d/file-%04d.go", i, i)
			f.record(t, rel)
			if i < tools.MaxChangedFiles {
				prefixBytes += len(rel) + len(`""`) + 1
			}
		}
		// The bound holds the recorded prefix but not the whole list.
		f.run.catalog.Language.Limits = []toolcontract.ResourceLimit{{ID: "spill_bytes", Maximum: int64(prefixBytes + 16)}}

		files := f.retain(t)
		if !files.incomplete || files.listPath != "" || len(files.paths) != tools.MaxChangedFiles || files.total != tools.MaxChangedFiles+64 {
			t.Fatalf("bounded list = %d inline of %d, incomplete %v, path %q; want the whole prefix, a lower bound and no list", len(files.paths), files.total, files.incomplete, files.listPath)
		}
		if _, err := os.Stat(f.listFile()); !os.IsNotExist(err) {
			t.Fatalf("a bounded list was published: %v", err)
		}
	})
}

// The delivered receipt carries every settlement fact, both streams, the
// background job handoffs, the changed files and the verification verdict
// within the command output budget, and keeps the changed files list
// reachable whenever it is cut.
func TestDeliveredProgramReceiptFitsTheOutputBudget(t *testing.T) {
	escaped := strings.Repeat(`\"`+"\t", 21) + "\n"
	type receiptCase struct {
		refusal, drafts, verified, window bool
		changed                           int
		stdout, stderr                    string
	}
	var cases []receiptCase
	for _, changed := range []int{0, 3, 400} {
		for _, flags := range []int{0, 1, 2, 4, 8, 15} {
			cases = append(cases, receiptCase{
				refusal: flags&1 != 0, drafts: flags&2 != 0, verified: flags&4 != 0, window: flags&8 != 0,
				changed: changed, stdout: strings.Repeat(escaped, 400), stderr: strings.Repeat("plain stderr line\n", 50*(flags&1)),
			})
		}
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("case_%02d", i), func(t *testing.T) {
			programID := fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1)
			f := newChangedFilesFixture(t, fmt.Sprintf("sess-receipt-%02d", i), programID, 16384)
			f.rt.Provenance = noopProgramProvenance{}
			ctx := t.Context()
			for n := range tc.changed {
				f.record(t, fmt.Sprintf("pkg-%03d/escaped \"name\"\\%03d.go", n, n))
			}
			facts := receiptFacts{verified: tc.verified}
			if tc.refusal {
				facts.refusal = &ProgramRefusal{Code: "COMMAND_REFUSED", Feedback: strings.Repeat(escaped, 40)}
			}
			if tc.drafts {
				for n := range 20 {
					facts.drafts.UnsavedDocuments = append(facts.drafts.UnsavedDocuments, toolcontract.UnsavedDocument{Path: fmt.Sprintf("docs/draft-%02d.md", n), Cause: "unsaved_in_editor"})
				}
				facts.drafts.OmittedUnsavedDocuments = 7
			}
			if tc.window {
				facts.sourceWindow = &hostcmd.SourceWindow{ID: "window-1", Settled: true}
				facts.unlisted = []string{UnlistedExternalProcessWrites}
				for n := range 6 {
					handle := fmt.Sprintf("job-%02d", n)
					facts.backgroundJobs = append(facts.backgroundJobs, backgroundJob(handle, watchBound(handle)))
				}
			}
			stdout := newProgramStream(ctx, 64<<10, &outputSpillAccount{}, nil)
			defer func() { _ = stdout.Close() }()
			stderr := newProgramStream(ctx, 64<<10, &outputSpillAccount{}, nil)
			defer func() { _ = stderr.Close() }()
			_, err := stdout.Write([]byte(tc.stdout))
			testutil.FailErr(t, "write stdout", err)
			_, err = stderr.Write([]byte(tc.stderr))
			testutil.FailErr(t, "write stderr", err)

			out, _, err := f.rt.outcome(ctx, f.run, f.outputs, toolcontract.ProducerResult{}, stdout, stderr, f.scope, facts)
			testutil.FailErr(t, "outcome", err)

			budget := CommandOutputBudget(f.run.tc.Host.ModelContextWindow)
			verdicts := []string{""}
			if tc.verified {
				verdicts = []string{api.SourceVerdictPassed, api.SourceVerdictFailed, api.SourceVerdictUnverifiable}
			}
			for _, verdict := range verdicts {
				delivered := out
				delivered.BackgroundJobs = facts.backgroundJobs
				if verdict != "" {
					delivered.Outcome, delivered.Verification = verdict, programVerification(programID, verdict)
				}
				encoded, err := literaljson.Marshal(delivered)
				testutil.FailErr(t, "marshal delivered receipt", err)
				if len(encoded) > budget {
					t.Fatalf("delivered receipt is %d bytes, over the %d byte budget", len(encoded), budget)
				}
			}
			if out.Refusal != facts.refusal || len(out.UnsavedDocuments) != len(facts.drafts.UnsavedDocuments) || out.SourceWindow != facts.sourceWindow || !slices.Equal(out.UnlistedEffects, facts.unlisted) {
				t.Fatalf("delivered receipt lost settlement facts: %+v", out)
			}
			if out.Stdout == "" || len(out.Outputs) == 0 {
				t.Fatalf("delivered receipt lost the stdout window: %+v", out.Outputs)
			}
			if tc.changed > 0 && len(out.ChangedFiles)+out.OmittedChangedFiles != tc.changed {
				t.Fatalf("changed files listed %d and omitted %d, want %d", len(out.ChangedFiles), out.OmittedChangedFiles, tc.changed)
			}
			if out.ChangedFilesTruncated && out.ChangedFilesPath != "$output/"+programID+".effects" {
				t.Fatalf("cut changed files list has no reachable path: %+v", out)
			}
		})
	}
}

// LimitSessionSpill gives one session a smaller output space than the catalog
// declares, divided in the same proportions. Call it before the first command.
func LimitSessionSpill(r *ProgramRuntime, sessionID string, maximum int64) {
	r.sessionResources(sessionID).space = r.Recorder.OutputSpace(sessionID, outputspace.Limits{Total: maximum, Result: max(int64(0), (maximum-commandStartBytes)/4), Start: commandStartBytes})
}

type trackingSpillAdmission struct {
	mu       sync.Mutex
	reserved int64
}

func (a *trackingSpillAdmission) ReserveSpill(_ context.Context, n int64) (func(), error) {
	a.mu.Lock()
	a.reserved += n
	a.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			a.reserved -= n
			a.mu.Unlock()
		})
	}, nil
}

func (a *trackingSpillAdmission) ReserveFreeSpill(ctx context.Context, n int64) (func(), error) {
	return a.ReserveSpill(ctx, n)
}

func (a *trackingSpillAdmission) ReserveKept(_ context.Context, _ tooloutput.KeptPart, n int64) (func(), error) {
	return a.ReserveSpill(context.Background(), n)
}

func (a *trackingSpillAdmission) ReserveFreeKept(_ context.Context, _ tooloutput.KeptPart, n int64) (func(), error) {
	return a.ReserveSpill(context.Background(), n)
}

func (a *trackingSpillAdmission) NewKeptHold() tooloutput.KeptHold {
	return testutil.NewKeptHold(a.ReserveKept, a.ReserveFreeKept)
}

func (a *trackingSpillAdmission) NewSpillHold() tooloutput.SpillHold {
	return testutil.NewSpillHold(a.ReserveSpill, a.ReserveFreeSpill)
}

func (a *trackingSpillAdmission) ReserveProgramState(_ context.Context, n int64) (func(), error) {
	return a.ReserveSpill(context.Background(), n)
}

func (a *trackingSpillAdmission) current() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reserved
}

func TestRetainOutcomeClosesSpillOnNonLimitOrScreenError(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name      string
		failure   error
		screenErr error
		wantText  string
	}{
		{name: "non_limit_spill_failure", failure: errors.New("db read error"), wantText: "db read error"},
		{name: "screen_error", screenErr: errors.New("screen failed"), wantText: "screen failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blobs := blobstore.Store{Root: t.TempDir(), Dir: "blobs"}
			admission := &trackingSpillAdmission{}
			limits, err := toolcontract.CatalogProgramMemoryLimits()
			testutil.FailErr(t, "catalog limits", err)
			memory, err := toolcontract.NewProgramMemory(limits)
			testutil.FailErr(t, "program memory", err)
			spill, err := tooloutput.RetainScreenedStream(ctx, tooloutput.ScreenedReader(io.NopCloser(bytes.NewReader([]byte("retained output bytes\n")))), tooloutput.StreamSpillOptions{
				Store:         blobs,
				ClaimID:       "claim-" + tc.name,
				MaximumBytes:  1 << 20,
				PreviewBytes:  1024,
				Admission:     admission,
				WorkingMemory: memory,
				RetainedState: admission,
			})
			testutil.FailErr(t, "retain screened stream", err)
			if admission.current() <= 0 {
				t.Fatalf("expected active reservation before retainOutcome, got %d", admission.current())
			}
			spill.Failure = tc.failure
			got, err := retainOutcome(spill, tc.screenErr)
			if got != nil {
				t.Fatalf("retainOutcome returned spill %+v on error; want nil", got)
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("retainOutcome error = %v; want %q", err, tc.wantText)
			}
			if admission.current() != 0 {
				t.Fatalf("spill reservation leaked: %d bytes still held", admission.current())
			}
			if err := blobs.Release("claim-"+tc.name, []string{spill.Blob.ID}); err != nil {
				t.Fatalf("blob release after spill.Close: %v", err)
			}
		})
	}
}

func TestSessionOutputsConnectsPerChatWithoutHoldingGlobalLock(t *testing.T) {
	ctx := t.Context()
	dbStore := testdbfixture.Open(t, "session-outputs")
	testdbseed.InsertProject(t, dbStore, "proj-1")
	testdbseed.InsertSession(t, dbStore, "chat-a", "proj-1")
	testdbseed.InsertSession(t, dbStore, "chat-b", "proj-1")
	testdbseed.InsertSession(t, dbStore, "chat-c", "proj-1")

	connectEntered := make(chan struct{})
	allowFinish := make(chan struct{})
	var enterOnce sync.Once
	blobs := blobstore.Store{
		Root: t.TempDir(),
		Dir:  "blobs",
		Released: func(string) error {
			enterOnce.Do(func() { close(connectEntered) })
			<-allowFinish
			return nil
		},
	}
	rec := invocation.NewSQLRecorder(dbStore)
	rt := &ProgramRuntime{Recorder: rec, Blobs: blobs}

	// Seed one unfinished releasing row in chat-a with a real blob so chat-a's
	// Connect invokes outputs.Remove -> blobs.Release -> blobs.Released.
	blob, err := blobs.Put("stdout.txt", strings.NewReader("output bytes"), bytebound.Materialization(1024))
	testutil.FailErr(t, "put blob", err)
	_, err = blobs.Retain("claim-a", []string{blob.ID})
	testutil.FailErr(t, "retain blob", err)
	blobJSON, err := json.Marshal(blob)
	testutil.FailErr(t, "marshal blob", err)
	_, err = dbStore.ExecContext(ctx, `INSERT INTO invocation_receipts (id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, started_at)
		VALUES ('rec-a', 'proj-1', 'chat-a', 'call-a', 'command', 'c', 'a', 'o', 'read_only', 'reversible', 'result', 'none', 'completed', '2026-01-01T00:00:00Z')`)
	testutil.FailErr(t, "seed receipt", err)
	_, err = dbStore.ExecContext(ctx, `INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, started_at, settled_at)
		VALUES ('prog-a', 'rec-a', 'exec-a', 1, 'cat', 'u', 'src', 'ref', 1, 'p', 1, 'completed', '2026-01-01T00:00:00Z', '2026-01-01T00:00:01Z')`)
	testutil.FailErr(t, "seed program", err)
	_, err = dbStore.ExecContext(ctx, `INSERT INTO invocation_program_outputs (id, program_id, stream, reference, retention_claim_id, initiating_claim_id, blob_id, blob_json, complete, redacted, mappings_json, created_at, state, retained_bytes)
		VALUES ('out-a', 'prog-a', 'stdout', 'ref-a', 'claim-a', 'claim-a', ?, ?, 1, 0, '[]', '2026-01-01T00:00:00Z', 'releasing', 100)`, blob.ID, string(blobJSON))
	testutil.FailErr(t, "seed releasing output", err)

	dirA := filepath.Join(t.TempDir(), "out-a")
	dirB := filepath.Join(t.TempDir(), "out-b")
	dirC := filepath.Join(t.TempDir(), "out-c")

	// Goroutine A actually invokes rt.sessionOutputs("chat-a") and blocks inside Connect.
	doneA := make(chan error, 1)
	go func() {
		_, err := rt.sessionOutputs(ctx, "chat-a", dirA)
		doneA <- err
	}()
	select {
	case <-connectEntered:
	case err := <-doneA:
		t.Fatalf("chat-a sessionOutputs returned before entering Connect: %v", err)
	case <-time.After(3 * time.Second):
		close(allowFinish)
		t.Fatal("chat-a sessionOutputs did not enter Connect")
	}

	// While chat-a is inside Connect, chat-b must complete without waiting on ProgramRuntime.mu.
	doneB := make(chan error, 1)
	go func() {
		_, err := rt.sessionOutputs(ctx, "chat-b", dirB)
		doneB <- err
	}()
	select {
	case err := <-doneB:
		testutil.FailErr(t, "chat-b sessionOutputs while chat-a connecting", err)
	case <-time.After(3 * time.Second):
		close(allowFinish)
		<-doneA
		t.Fatal("chat-b sessionOutputs stalled while chat-a was connecting")
	}

	close(allowFinish)
	testutil.FailErr(t, "chat-a sessionOutputs", <-doneA)

	var state string
	testutil.FailErr(t, "read output state", dbStore.QueryRowContext(ctx, `SELECT state FROM invocation_program_outputs WHERE id='out-a'`).Scan(&state))
	if state != "released" {
		t.Fatalf("out-a state = %q after Connect; want released", state)
	}

	// Verify retry after a real Connect failure (canceled context during Connect's DB query).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := rt.sessionOutputs(canceledCtx, "chat-c", dirC); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled chat-c Connect err = %v; want context.Canceled", err)
	}
	outC, err := rt.sessionOutputs(ctx, "chat-c", dirC)
	testutil.FailErr(t, "retry chat-c sessionOutputs after Connect failure", err)
	if outC == nil {
		t.Fatal("expected non-nil ProgramOutputRetention on retry")
	}
}
