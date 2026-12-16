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
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/navigationref"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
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
	gotExact, err := fitChangedFiles(base, effects, 0, exactBudget, "$output/prog-budget.effects")
	testutil.FailErr(t, "fit exact", err)
	if !slices.Equal(gotExact.ChangedFiles, effects) {
		t.Fatalf("exact fit changed_files = %v, want %v", gotExact.ChangedFiles, effects)
	}
	if gotExact.OmittedChangedFiles != 0 || gotExact.ChangedFilesTruncated || gotExact.ChangedFilesPath != "" {
		t.Fatalf("exact fit set overflow metadata: %+v", gotExact)
	}

	// 1 byte over: overflow triggers, longest prefix including overflow metadata fits exactBudget-1.
	gotOver, err := fitChangedFiles(base, effects, 0, exactBudget-1, "$output/prog-budget.effects")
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
	gotPre, err := fitChangedFiles(base, effects[:1], 5, exactBudget+512, "$output/prog-budget.effects")
	testutil.FailErr(t, "fit pre-omitted", err)
	if !gotPre.ChangedFilesTruncated || gotPre.OmittedChangedFiles != 5 || !slices.Equal(gotPre.ChangedFiles, effects[:1]) {
		t.Fatalf("pre-omitted fit = %+v, want truncated with 5 omitted and 1 retained", gotPre)
	}

	// Zero-prefix tight-budget edge case: even when 0-prefix + full overflow metadata
	// exceeds budget, serialized output must still respect <= budget whenever base fits.
	baseEncoded, err := literaljson.Marshal(base)
	testutil.FailErr(t, "marshal base", err)
	for _, tightBudget := range []int{len(baseEncoded), len(baseEncoded) + 32, len(baseEncoded) + 64} {
		gotTight, err := fitChangedFiles(base, effects, 0, tightBudget, "$output/prog-budget.effects")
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
					State:           state,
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
	outcome1, err := applyChangedFiles(run1, ProgramOutcome{ProgramID: "prog-1", State: "completed", Status: 0, CompletedEffects: 1}, recordedChangedFiles(run1.tc))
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
	outcome2, err := applyChangedFiles(run2, ProgramOutcome{ProgramID: "prog-2", State: "completed", Status: 0, CompletedEffects: 1}, recordedChangedFiles(run2.tc))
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
	outcomeFail, err := applyChangedFiles(runFail, ProgramOutcome{ProgramID: "prog-fail", State: "failed", Status: 1, CompletedEffects: 1}, recordedChangedFiles(runFail.tc))
	testutil.FailErr(t, "applyChangedFiles failed", err)
	if !slices.Equal(outcomeFail.ChangedFiles, []string{"partial.txt"}) {
		t.Fatalf("failed command after completed write ChangedFiles = %v, want [partial.txt]", outcomeFail.ChangedFiles)
	}

	// 5. Command with uncertain effect (not committed) does not list it as changed.
	uncertainOut := &tools.ToolInvocationOut{}
	tcUncertain := tc1
	tcUncertain.Effects = tools.InvocationEffects{Out: uncertainOut}
	runUncertain := &programRun{tc: tcUncertain, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-uncertain"}}}
	outcomeUncertain, err := applyChangedFiles(runUncertain, ProgramOutcome{ProgramID: "prog-uncertain", State: "failed", Status: 1, UncertainEffects: 1}, recordedChangedFiles(runUncertain.tc))
	testutil.FailErr(t, "applyChangedFiles uncertain", err)
	if len(outcomeUncertain.ChangedFiles) != 0 || outcomeUncertain.OmittedChangedFiles != 0 || outcomeUncertain.ChangedFilesTruncated {
		t.Fatalf("uncertain effect listed changed files: %+v", outcomeUncertain)
	}
}

func TestProductionSmallContextBudgetAlwaysPreservesOverflowPointer(t *testing.T) {
	appDir := resolvedTempDir(t)
	outputDir := resolvedTempDir(t)
	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "app", Path: appDir, IsPrimary: true}}, ActiveRootID: "r1"},
		Host:     tools.InvocationHost{ModelContextWindow: 16384, SessionOutputDir: outputDir}, // smallest budget
		Effects:  tools.InvocationEffects{Out: out},
	}
	for i := range 200 {
		p := filepath.Join(appDir, fmt.Sprintf("pkg-%03d/file-%03d.go", i, i))
		tc.RecordChangedFile(t.Context(), p)
	}

	// Simulate production stream budget reservation from screenProgramOutputs:
	// CommandOutputBudget(16384) - minChangedFilesReceiptReserve = 10 KiB split across stdout/stderr.
	totalBudget := CommandOutputBudget(tc.Host.ModelContextWindow)
	stdoutBudget, stderrBudget := splitStreamBudgets(totalBudget-minChangedFilesReceiptReserve, 8<<10, 8<<10)
	base := ProgramOutcome{
		ProgramID:        "00000000-0000-0000-0000-000000000001",
		DetailRef:        "output:program-source:00000000-0000-0000-0000-000000000001",
		State:            "completed",
		Status:           0,
		Stdout:           strings.Repeat("a", stdoutBudget),
		Stderr:           strings.Repeat("b", stderrBudget),
		ExecutedChildren: 1,
		CompletedEffects: 200,
	}
	run := &programRun{tc: tc, root: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: base.ProgramID}}}
	files := recordedChangedFiles(tc)
	files.listPath = "$output/" + base.ProgramID + ".effects"
	fitted, err := applyChangedFiles(run, base, files)
	testutil.FailErr(t, "applyChangedFiles under full small-context stdout+stderr", err)

	wantPath := "$output/" + base.ProgramID + ".effects"
	if fitted.ChangedFilesPath != wantPath || !fitted.ChangedFilesTruncated || fitted.OmittedChangedFiles == 0 {
		t.Fatalf("small-context full-stream outcome lost overflow pointer: %+v", fitted)
	}
	encoded, err := literaljson.Marshal(fitted)
	testutil.FailErr(t, "marshal small-context outcome", err)
	if len(encoded) > totalBudget {
		t.Fatalf("serialized outcome %d bytes exceeds small context budget %d", len(encoded), totalBudget)
	}
}

func TestEscapedStreamsReWindowToKeepTheChangedFilesPointerWithinTheSmallestBudget(t *testing.T) {
	programID := "00000000-0000-0000-0000-000000000002"
	f := newChangedFilesFixture(t, "sess-escaped", programID, 16384)
	rt, outputs, run, tc, recorder := f.rt, f.outputs, f.run, f.run.tc, f.rt.Recorder
	ctx := t.Context()
	for i := range 200 {
		f.record(t, fmt.Sprintf("pkg-%03d/file-%03d.go", i, i))
	}

	// 10 KiB of heavily escaped JSON characters (`"`, `\`, `\n`) encodes to ~20 KiB
	// in JSON, far exceeding the smallest budget if only raw stream bytes are bounded.
	line := strings.Repeat(`\"`, 31) + "\n" // 63 bytes -> 126 JSON bytes per line
	rawStdout := strings.Repeat(line, 165)  // ~10.4 KiB raw -> ~20.8 KiB JSON-encoded
	stdoutStream := newProgramStream(ctx, 64<<10, &outputSpillAccount{}, nil)
	defer func() { _ = stdoutStream.Close() }()
	_, err := stdoutStream.Write([]byte(rawStdout))
	testutil.FailErr(t, "write escaped stdout", err)
	stderrStream := newProgramStream(ctx, 64<<10, &outputSpillAccount{}, nil)
	defer func() { _ = stderrStream.Close() }()

	scope := f.scope
	staged, err := rt.screenProgramOutputs(ctx, run, stdoutStream, stderrStream, scope)
	testutil.FailErr(t, "screenProgramOutputs", err)
	defer staged.close()
	for i := range staged {
		testutil.FailErr(t, "attachProgramStream", attachProgramStream(ctx, rt.Recorder, run, outputs, &staged[i]))
	}
	files := f.retain(t)

	outcome := ProgramOutcome{
		ProgramID:        programID,
		DetailRef:        "output:program-source:" + programID,
		State:            "completed",
		Status:           0,
		ExecutedChildren: 1,
		CompletedEffects: 200,
	}
	populateOutcomeStreams(&outcome, staged)
	initialEncoded, err := literaljson.Marshal(outcome)
	testutil.FailErr(t, "marshal initial escaped-stream outcome", err)
	totalBudget := CommandOutputBudget(tc.Host.ModelContextWindow)
	if len(initialEncoded) <= totalBudget {
		t.Fatalf("expected initial escaped-stream outcome (%d bytes) to exceed budget (%d bytes)", len(initialEncoded), totalBudget)
	}
	testutil.FailErr(t, "fitStagedStreamsToReceiptBudget", fitStagedStreamsToReceiptBudget(ctx, run, staged, &outcome, files))
	for _, stream := range staged {
		testutil.FailErr(t, "AttachDeliveryWindow once after fitting", outputs.AttachDeliveryWindow(ctx, programID, stream.window))
	}
	fitted, err := applyChangedFiles(run, outcome, files)
	testutil.FailErr(t, "applyChangedFiles", err)

	encoded, err := literaljson.Marshal(fitted)
	testutil.FailErr(t, "marshal fitted escaped-stream outcome", err)
	if len(encoded) > totalBudget {
		t.Fatalf("serialized escaped-stream outcome %d bytes exceeds budget %d", len(encoded), totalBudget)
	}
	wantPath := "$output/" + programID + ".effects"
	if fitted.ChangedFilesPath != wantPath || !fitted.ChangedFilesTruncated || fitted.OmittedChangedFiles == 0 {
		t.Fatalf("escaped-stream outcome lost overflow pointer: path=%q truncated=%v omitted=%d", fitted.ChangedFilesPath, fitted.ChangedFilesTruncated, fitted.OmittedChangedFiles)
	}
	if len(fitted.Outputs) != 1 || !fitted.Outputs[0].Truncated || fitted.Outputs[0].TotalBytes != int64(len(rawStdout)) || fitted.Outputs[0].OmittedBytes <= 0 || fitted.Outputs[0].InlineBudgetBytes < 1 {
		t.Fatalf("re-windowed stdout metadata inaccurate: %+v", fitted.Outputs)
	}
	win := fitted.Outputs[0]
	if win.HeadEndByte+win.OmittedBytes != win.TailStartByte {
		t.Fatalf("inconsistent window ranges: head=%d omitted=%d tail=%d", win.HeadEndByte, win.OmittedBytes, win.TailStartByte)
	}

	// Verify the persisted delivery window descriptor in ProgramOutputRetention matches published Outputs.
	projected, err := recorder.ProjectProgram(ctx, "sess-escaped", programID, 4)
	testutil.FailErr(t, "ProjectProgram", err)
	if len(projected.Program.Outputs) != 1 || projected.Program.Outputs[0] != win {
		t.Fatalf("persisted delivery window = %+v, want %+v", projected.Program.Outputs, win)
	}

	// Verify $output/<programID>.effects is reachable through projectpaths.ReadSession.
	reads := projectpaths.NewReadSession(nil, tc)
	defer reads.Close()
	resolved, err := reads.Resolve(ctx, "@output/"+programID+".effects")
	testutil.FailErr(t, "resolve published effects file", err)
	f, err := reads.Open(ctx, resolved)
	testutil.FailErr(t, "open published effects file", err)
	_ = f.Close()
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
