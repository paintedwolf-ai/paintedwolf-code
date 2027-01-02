package outputwindow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func sedDeliveryReach(t testing.TB) toolreach.Request {
	t.Helper()
	return promptstest.StockToolReach(t, toolreach.ProgramTool).WithPrograms(func(name string) bool {
		return name == "sed"
	})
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

func TestWindowStreamOutputMarksIncompleteCapture(t *testing.T) {
	data := []byte("alpha one\nalpha two\nalpha three\n")
	outputPath := "$output/prog-1.stdout"
	sample, err := Read(bytes.NewReader(data), 12<<10)
	testutil.FailErr(t, "sample output", err)
	delivered, win, parts, err := sample.Window(t.Context(), sedDeliveryReach(t), Stream{Name: "stdout", Ref: "output:program:prog-1:stdout", Path: outputPath, Complete: false})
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
	if len(parts) != 1 || parts[0].Start != 0 || !bytes.Equal(parts[0].Data, data) {
		t.Fatalf("parts = %+v, want the full captured prefix", parts)
	}

	var large strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&large, "line-%04d: abcdefghijklmnopqrstuvwxyz0123456789\n", i)
	}
	largeData := []byte(large.String())
	sample, err = Read(bytes.NewReader(largeData), 12<<10)
	testutil.FailErr(t, "sample large output", err)
	delivered, win, _, err = sample.Window(t.Context(), sedDeliveryReach(t), Stream{Name: "stdout", Ref: "output:program:prog-1:stdout", Path: outputPath, Complete: false})
	testutil.FailErr(t, "window large incomplete capture", err)
	if win.Complete || !win.Truncated {
		t.Fatalf("large window = %+v, want complete=false truncated=true", win)
	}
	if !strings.Contains(delivered, "saved output is incomplete") {
		t.Fatalf("large delivered output missing incomplete notice:\n%s", delivered)
	}
}

func windowStreamOutput(t testing.TB, ctx context.Context, data []byte, budget int, streamName, ref, outputPath string) (string, api.CommandProgramOutputWindow, [][2]int64, error) {
	t.Helper()
	sample, err := Read(bytes.NewReader(data), budget)
	if err != nil {
		return "", api.CommandProgramOutputWindow{}, nil, err
	}
	delivered, window, parts, err := sample.Window(ctx, sedDeliveryReach(t), Stream{Name: streamName, Ref: ref, Path: outputPath, Complete: true})
	var ranges [][2]int64
	for _, part := range parts {
		if len(part.Data) > 0 {
			ranges = append(ranges, [2]int64{part.Start, part.Start + int64(len(part.Data))})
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
		sample, err := Read(bytes.NewReader(data), 12<<10)
		testutil.FailErr(t, "sample output", err)

		pos, win, _, err := sample.Window(t.Context(), sedAdmitted, Stream{Name: "stdout", Ref: "output:program:p1:stdout", Path: outputPath, Complete: true})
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
			neg, _, _, err := sample.Window(t.Context(), reach, Stream{Name: "stdout", Ref: "output:program:p1:stdout", Path: outputPath, Complete: true})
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

// A long line beside a whole one shows what fits of it, is said to be cut, and
// offers a read that works inside a line.
func TestOutputWindowShowsPartOfALongLine(t *testing.T) {
	data := strings.Repeat("x", 20000) + "\nsummary\n"
	reach := promptstest.StockToolReach(t, toolreach.ProgramTool).WithPrograms(func(name string) bool {
		return name == "head" || name == "tail"
	})
	sample, err := Read(strings.NewReader(data), 12<<10)
	testutil.FailErr(t, "sample long line", err)
	rendered, window, parts, err := sample.Window(t.Context(), reach, Stream{Name: "stdout", Ref: "output:fixture", Path: "$output/fixture.stdout", Complete: false})
	testutil.FailErr(t, "render long line", err)
	want := strings.Repeat("x", 6144) + "\n... 7,721 bytes omitted from line 1 (tail -c +6145 \"$output/fixture.stdout\" | head -c 7721) ...\n... saved 2 lines (20009 bytes); saved output is incomplete: $output/fixture.stdout ...\n" + data[20009-6144:]
	if rendered != want || window.HeadEndByte != 6144 || window.HeadEndLine != 0 || window.TailStartLine != 2 || window.OmittedLines != 1 || window.Complete {
		t.Fatalf("window=%+v rendered=%q", window, rendered)
	}
	for _, part := range parts {
		if strings.Contains(string(part.WholeLines().Data), "x") {
			t.Fatal("a line shown in part counts as whole")
		}
	}
}

func TestNoticeReportsExactWindowAndContinuation(t *testing.T) {
	for _, complete := range []bool{false, true} {
		sample, err := Read(strings.NewReader("one\ntwo\nthree\nfour\n"), 12)
		testutil.FailErr(t, "sample notice fixture", err)
		rendered, window, _, err := sample.Window(t.Context(), sedDeliveryReach(t), Stream{Name: "stdout", Ref: "output:fixture", Path: "$output/fixture.stdout", Complete: complete})
		testutil.FailErr(t, "render notice fixture", err)
		notice := "... 2 lines (10 bytes) omitted from 4 lines (19 bytes); full output: $output/fixture.stdout (sed -n '2,3p' \"$output/fixture.stdout\") ...\n"
		if !complete {
			notice = "... 2 lines (10 bytes) omitted (sed -n '2,3p' \"$output/fixture.stdout\") ...\n... saved 4 lines (19 bytes); saved output is incomplete: $output/fixture.stdout ...\n"
		}
		want := "one\n" + notice + "four\n"
		if rendered != want || window.HeadEndLine != 1 || window.TailStartLine != 4 || window.OmittedBytes != 10 || window.Complete != complete {
			t.Fatalf("output=%q window=%+v", rendered, window)
		}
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
		sample, err := Read(strings.NewReader(data), budget)
		testutil.FailErr(t, "sample "+stream, err)
		shown, window, _, err := sample.Window(t.Context(), reach, Stream{Name: stream, Path: "$output/prog-1." + stream, Complete: complete})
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

// A result that is cut again, once or twice, says which part of the stream it
// still shows, and its recorded lines are the lines of the stream.
func TestWindowsDescribeAResultCutAgain(t *testing.T) {
	reach := sedDeliveryReach(t)
	numbered := func(from, to int, format string) string {
		var b strings.Builder
		for i := from; i <= to; i++ {
			fmt.Fprintf(&b, format, i)
		}
		return b.String()
	}
	streams := map[string]string{
		"short lines":            numbered(1, 3000, "line %d\n"),
		"no last line break":     numbered(1, 3000, "line %d\n") + "the end",
		"wide characters":        numbered(1, 1500, "界 %d 🐺\n"),
		"one line":               strings.Repeat("0123456789", 3000),
		"a long first line":      strings.Repeat("x", 20000) + "\n" + numbered(2, 1500, "line %d\n"),
		"a long last line":       numbered(1, 1500, "line %d\n") + strings.Repeat("x", 20000),
		"a long line between":    numbered(1, 500, "line %d\n") + strings.Repeat("x", 90000) + "\n" + numbered(502, 900, "line %d\n"),
		"two long lines":         strings.Repeat("x", 50000) + "\n" + strings.Repeat("y", 50000) + "\n",
		"one line of records":    "[" + strings.Repeat(`{"name":"界","size":12},`, 4000) + "{}]\n",
		"empty lines":            strings.Repeat("\n", 20000),
		"bytes that are no text": strings.Repeat("\xff\xfe ok\n", 4000),
	}
	for name, stream := range streams {
		for _, budget := range []int{12 << 10, 64 << 10} {
			for _, ended := range []bool{true, false} {
				for _, limits := range [][]int{{2048}, {3000}, {9000}, {9000, 2048}, {2048, 1500}} {
					t.Run(fmt.Sprintf("%s/%d/%v/%v", name, budget, ended, limits), func(t *testing.T) {
						sample, err := Read(strings.NewReader(stream), budget)
						testutil.FailErr(t, "sample", err)
						stdout, window, _, err := sample.Window(t.Context(), reach, Stream{Name: evidence.StreamStdout, Path: "$output/prog-1.stdout", Complete: ended})
						testutil.FailErr(t, "window", err)
						describesDelivered(t, stream, stdout, window)
						raw, err := json.Marshal(map[string]any{"program_id": "prog-1", "state": api.CommandProgramStateCompleted, "status": 0, "stdout": stdout, "stderr": "",
							"outputs": []api.CommandProgramOutputWindow{window}})
						testutil.FailErr(t, "encode outcome", err)
						outcome := string(raw)
						if len(outcome) <= slices.Min(limits) {
							return
						}
						for _, limit := range limits {
							outcome, _ = tooloutput.FitWireJSON(outcome, limit)
						}
						incomplete := ""
						if !ended {
							from, to := int64(len(stream)), int64(len(stdout))
							if window.OmittedBytes > 0 {
								from, to = window.HeadEndByte, to-window.TotalBytes+window.TailStartByte
							}
							between := stdout[from:to]
							lines := strings.SplitAfter(strings.TrimSuffix(between, "\n"), "\n")
							incomplete = lines[len(lines)-1] + "\n"
						}
						describesShown(t, stream, outcome, incomplete, ended)
					})
				}
			}
		}
	}
}

// describesDelivered checks the first cut: the ends of the stream around a
// notice, at least half of the room used, and a notice that says a line is cut
// exactly when one is.
func describesDelivered(t *testing.T, stream, stdout string, window api.CommandProgramOutputWindow) {
	t.Helper()
	if window.OmittedBytes == 0 {
		if !strings.HasPrefix(stdout, stream) {
			t.Fatal("an output that fits is not shown whole")
		}
		return
	}
	head, tail := stream[:window.HeadEndByte], stream[window.TailStartByte:]
	notice, ok := strings.CutPrefix(stdout, head)
	notice, tailOK := strings.CutSuffix(notice, tail)
	if !ok || !tailOK || window.OmittedBytes != window.TailStartByte-window.HeadEndByte {
		t.Fatalf("window %+v does not describe %q", window, stdout)
	}
	if shown := len(head) + len(tail); shown > window.InlineBudgetBytes || shown < window.InlineBudgetBytes/2-8 {
		t.Fatalf("%d bytes shown in a room of %d", shown, window.InlineBudgetBytes)
	}
	printed := strings.SplitAfter(stream, "\n")
	headWhole := strings.Join(printed[:window.HeadEndLine], "")
	tailWhole := strings.Join(printed[window.TailStartLine-1:], "")
	if !strings.HasPrefix(head, headWhole) || !strings.HasSuffix(tail, tailWhole) || window.OmittedLines != window.TailStartLine-window.HeadEndLine-1 {
		t.Fatalf("lines in %+v", window)
	}
	cut := len(head) > len(headWhole) || len(tail) > len(tailWhole)
	if stated := strings.Contains(notice, "omitted from line") || strings.Contains(notice, "and part of line"); stated != cut {
		t.Fatalf("a line is cut: %v, notice %q", cut, notice)
	}
	var hidden []int
	start := int64(0)
	for i, line := range printed {
		end := start + int64(len(line))
		if line != "" && start >= window.HeadEndByte && end <= window.TailStartByte {
			hidden = append(hidden, i+1)
		}
		start = end
	}
	read := ""
	if len(hidden) > 0 {
		read = fmt.Sprintf("sed -n '%d,%dp'", hidden[0], hidden[min(len(hidden), 150)-1])
	}
	if offered := regexp.MustCompile(`sed -n '[^']*'`).FindString(notice); offered != read {
		t.Fatalf("offered %q to read the lines of which nothing is shown, want %q", offered, read)
	}
}

// describesShown checks a further cut. incomplete is the statement that the
// stream was not saved whole; it stays.
func describesShown(t *testing.T, stream, outcome, incomplete string, ended bool) {
	t.Helper()
	var shown struct {
		Stdout          string
		StdoutTruncated bool `json:"stdout_truncated"`
		Outputs         []map[string]any
	}
	testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(outcome), &shown))
	status := 0
	receipt := &api.CommandProgramReceipt{ID: "prog-1", ParentReceiptID: "receipt-1", State: api.CommandProgramStateCompleted, StatusCode: &status}
	recorded, complete := evidence.BuildProgramObservation(toolcontract.ToolCommand, receipt, outcome).RecordedLines()
	if !shown.StdoutTruncated || len(shown.Outputs) != 1 {
		t.Fatalf("the result was not cut: %.300s", outcome)
	}
	if complete {
		t.Fatal("a cut result counts as complete")
	}
	raw, err := json.Marshal(shown.Outputs[0])
	testutil.FailErr(t, "encode window", err)
	var window api.CommandProgramOutputWindow
	testutil.FailErr(t, "decode window", json.Unmarshal(raw, &window))
	if !window.Truncated || window.Complete != ended {
		t.Fatalf("window %+v", window)
	}
	if _, placed := shown.Outputs[0]["head_end_byte"]; !placed {
		if _, counted := shown.Outputs[0]["omitted_lines"]; counted || len(recorded) != 0 || !strings.Contains(stream, "\xff") {
			t.Fatalf("window without positions: %+v", window)
		}
		return
	}
	head, tail := stream[:window.HeadEndByte], stream[window.TailStartByte:]
	if incomplete != "" && shown.Stdout != head+"…\n"+incomplete+tail {
		t.Fatalf("%q does not say that the saved stream is incomplete", shown.Stdout)
	}
	if incomplete == "" && shown.Stdout != head+"…"+tail && shown.Stdout != head+"…\n"+tail {
		t.Fatalf("window %+v does not describe %q", window, shown.Stdout)
	}
	if window.OmittedBytes != window.TailStartByte-window.HeadEndByte {
		t.Fatalf("omitted bytes in %+v", window)
	}
	printed := textfile.SplitLines(stream)
	for _, line := range recorded {
		if line.Number > int64(len(printed)) || line.Text != printed[line.Number-1] {
			t.Fatalf("line %d is recorded as %q", line.Number, line.Text)
		}
	}
	if len(recorded) != len(printed)-window.OmittedLines {
		t.Fatalf("%d lines are recorded, the window omits %d of %d", len(recorded), window.OmittedLines, len(printed))
	}
}
