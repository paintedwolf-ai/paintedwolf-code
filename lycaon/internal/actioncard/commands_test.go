package actioncard

import (
	"reflect"
	"testing"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

func intPtr(v int) *int { return &v }

func kinds(facts []api.ActionFact) []api.ActionFactKind {
	out := make([]api.ActionFactKind, len(facts))
	for i, fact := range facts {
		out[i] = fact.Kind
	}
	return out
}

func fact(facts []api.ActionFact, kind api.ActionFactKind) (api.ActionFact, bool) {
	for _, f := range facts {
		if f.Kind == kind {
			return f, true
		}
	}
	return api.ActionFact{}, false
}

func commandCall(command string) api.ToolResult {
	return api.ToolResult{Tool: "command", ToolCallID: "call", ToolArgs: map[string]any{"command": command}, Content: "ok"}
}

func program(started time.Time, settled *time.Time, activities ...api.CommandActivity) api.CommandProgramReceipt {
	return api.CommandProgramReceipt{ID: "prog", SourceRef: "src", StartedAt: started, SettledAt: settled, Activities: activities}
}

// Each activity state settles into the card a person reads: status, result,
// timing for a whole-program activity, and the receipt behind it.
func TestActivityStatesDescribeTheirOutcome(t *testing.T) {
	start := time.Date(2026, 11, 15, 8, 0, 0, 0, time.UTC)
	settled := start.Add(4200 * time.Millisecond)
	cases := []struct {
		name      string
		activity  api.CommandActivity
		settledAt *time.Time
		status    string
		outcome   api.ActionResultOutcome
		exit      *int
		row       []api.ActionFactKind
		took      bool
	}{
		{"completed exit 0", api.CommandActivity{ID: "a", Label: "Run process", State: "completed", StatusCode: intPtr(0), ExecutionIDs: []string{"e"}}, &settled, statusDone, "passed", intPtr(0), []api.ActionFactKind{api.ActionFactResult, api.ActionFactTook}, true},
		{"completed accepted nonzero", api.CommandActivity{ID: "a", Label: "Run process", State: "completed", StatusCode: intPtr(2), ExecutionIDs: []string{"e"}}, &settled, statusDone, "completed", intPtr(2), []api.ActionFactKind{api.ActionFactResult, api.ActionFactTook}, true},
		{"completed absent code", api.CommandActivity{ID: "a", Label: "Read file", State: "completed", ExecutionIDs: []string{"e"}}, &settled, statusDone, "completed", nil, []api.ActionFactKind{api.ActionFactResult, api.ActionFactTook}, true},
		{"failed nonzero", api.CommandActivity{ID: "a", Label: "Run process", State: "failed", StatusCode: intPtr(3), ExecutionIDs: []string{"e"}}, &settled, statusError, "failed", intPtr(3), []api.ActionFactKind{api.ActionFactResult, api.ActionFactTook}, true},
		{"failed absent code", api.CommandActivity{ID: "a", Label: "Run process", State: "failed", ExecutionIDs: []string{"e"}}, &settled, statusError, "failed", nil, []api.ActionFactKind{api.ActionFactResult, api.ActionFactTook}, true},
		{"failed zero code suppressed", api.CommandActivity{ID: "a", Label: "Run process", State: "failed", StatusCode: intPtr(0), ExecutionIDs: []string{"e"}}, &settled, statusError, "failed", nil, []api.ActionFactKind{api.ActionFactResult, api.ActionFactTook}, true},
		{"interrupted", api.CommandActivity{ID: "a", State: "interrupted", ExecutionIDs: []string{"e"}}, &settled, statusError, "interrupted", nil, []api.ActionFactKind{api.ActionFactResult, api.ActionFactTook}, true},
		{"running", api.CommandActivity{ID: "a", State: "running", ExecutionIDs: []string{"e"}}, nil, statusRunning, "", nil, []api.ActionFactKind{}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := ForActivity(program(start, c.settledAt, c.activity), c.activity, commandCall("go test ./..."), nil)
			if d.Status != c.status || d.Ran.Text != "go test ./..." {
				t.Fatalf("status %q ran %q", d.Status, d.Ran.Text)
			}
			result, hasResult := fact(d.Facts, api.ActionFactResult)
			if hasResult != (c.outcome != "") || result.Outcome != c.outcome || !reflect.DeepEqual(result.ExitCode, c.exit) {
				t.Fatalf("result fact %+v", result)
			}
			took, hasTook := fact(d.Facts, api.ActionFactTook)
			if hasTook != c.took || (c.took && took.DurationMs != 4200) {
				t.Fatalf("took %+v", took)
			}
			if !reflect.DeepEqual(d.Row, c.row) {
				t.Fatalf("row %v", d.Row)
			}
			scope := []api.ActionReceiptScope{{ProgramID: "prog", ActivityID: "a"}}
			if d.Preview == nil || d.Preview.Kind != "output" || !reflect.DeepEqual(d.Preview.Receipts, scope) {
				t.Fatalf("preview %+v", d.Preview)
			}
			if last := d.Links[len(d.Links)-1]; last.Kind != linkReceipt || !reflect.DeepEqual(last.Receipts, scope) {
				t.Fatalf("links %+v", d.Links)
			}
		})
	}
}

func TestRefusedActivityNamesWhatStoppedIt(t *testing.T) {
	activity := api.CommandActivity{ID: "a", State: "refused"}
	p := program(time.Now(), nil, activity)
	p.StopCode = "COMMAND_WRITE_OUTSIDE_CATALOG"
	d := ForActivity(p, activity, commandCall("cat > a.go"), nil)
	if d.Status != statusError || !reflect.DeepEqual(kinds(d.Facts), []api.ActionFactKind{api.ActionFactResult, api.ActionFactStoppedBy}) {
		t.Fatalf("refused card %+v", d)
	}
	if stopped, _ := fact(d.Facts, api.ActionFactStoppedBy); stopped.Code != "COMMAND_WRITE_OUTSIDE_CATALOG" || stopped.By != "host_stop" {
		t.Fatalf("stopped by %+v", stopped)
	}
	if d.Preview != nil {
		t.Fatalf("an activity with no executions previewed output: %+v", d.Preview)
	}
}

func TestBackgroundActivityOpensItsProcess(t *testing.T) {
	activity := api.CommandActivity{ID: "a", Label: "Run process", State: "running", JobHandle: "job-1", ExecutionIDs: []string{"e"}}
	d := ForActivity(program(time.Now(), nil, activity), activity, commandCall("npm run dev"), nil)
	if d.Label != "Run process" || d.Opener == nil || d.Opener.Kind != "running" || d.Opener.ProcessHandle != "job-1" {
		t.Fatalf("background card %+v", d)
	}
	if process, _ := fact(d.Facts, api.ActionFactProcess); process.State != "running" {
		t.Fatalf("process fact %+v", process)
	}
	if output := d.Links[1]; output.Kind != linkOutput || output.ProcessHandle != "job-1" {
		t.Fatalf("output link %+v", output)
	}
}

func TestRepeatedExecutionsBecomeSteps(t *testing.T) {
	start := time.Date(2026, 11, 15, 8, 0, 0, 0, time.UTC)
	settled := start.Add(4200 * time.Millisecond)

	// A03: a settled one-activity loop prioritizes result and steps in the
	// two-slot row while retaining duration in expanded facts.
	looped := api.CommandActivity{ID: "a", Label: "Run process", State: "failed", Repetitions: 4, ExecutionCount: 4, FailedCount: 1, ExecutionIDs: []string{"e"}}
	d := ForActivity(program(start, &settled, looped), looped, commandCall("for f in a b c d; do gen-tool $f; done"), nil)
	steps, ok := fact(d.Facts, api.ActionFactSteps)
	if !ok || steps.Count != 4 || steps.Failed != 1 || steps.Unit != "executions" {
		t.Fatalf("steps %+v", steps)
	}
	if res, ok := fact(d.Facts, api.ActionFactResult); !ok || res.Outcome != "failed" || res.ExitCode != nil {
		t.Fatalf("result %+v", res)
	}
	if took, ok := fact(d.Facts, api.ActionFactTook); !ok || took.DurationMs != 4200 {
		t.Fatalf("expected duration in expanded facts: %+v", d.Facts)
	}
	if len(d.Row) > 2 || !reflect.DeepEqual(d.Row, []api.ActionFactKind{api.ActionFactResult, api.ActionFactSteps}) {
		t.Fatalf("settled loop row = %v, want [result steps] within 2-slot bound", d.Row)
	}

	// Source-observation gap still takes precedence over the second row slot.
	withGap := commandCall("for f in a b c d; do gen-tool $f; done")
	withGap.CardFacts = []api.ActionFact{{
		Kind: api.ActionFactSourceObservation,
		SourceCoverage: []api.CommandFolderCoverage{{
			Folder: "/srv/shared", Coverage: api.SourceWindowCoverageNotObserved, Reason: api.SourceWindowGapIoError,
		}},
	}}
	gd := ForActivity(program(start, &settled, looped), looped, withGap, nil)
	if len(gd.Row) > 2 || !reflect.DeepEqual(gd.Row, []api.ActionFactKind{api.ActionFactResult, api.ActionFactSourceObservation}) {
		t.Fatalf("loop with observation gap row = %v, want [result source_observation]", gd.Row)
	}

	// A single run with a supporting pipeline step keeps its code and duration on the row.
	piped := api.CommandActivity{ID: "b", Label: "Run process", State: "completed", StatusCode: intPtr(0), Repetitions: 1, ExecutionCount: 2, ExecutionIDs: []string{"e", "f"}}
	pd := ForActivity(program(start, &settled, piped), piped, commandCall("gen-tool | head"), nil)
	if _, ok := fact(pd.Facts, api.ActionFactSteps); !ok {
		t.Fatalf("expected steps fact in card details: %+v", pd.Facts)
	}
	if len(pd.Row) > 2 || !reflect.DeepEqual(pd.Row, []api.ActionFactKind{api.ActionFactResult, api.ActionFactTook}) {
		t.Fatalf("single-run row = %v, want [result took]", pd.Row)
	}
}

// A01: output prose never changes a process activity's status or exit code fact.
func TestProcessActivityOutcomeIgnoresOutputText(t *testing.T) {
	for _, tc := range []struct {
		name     string
		activity api.CommandActivity
		status   string
		outcome  api.ActionResultOutcome
		exit     int
	}{
		{"exit 0", api.CommandActivity{ID: "a", Label: "Run process", State: "completed", StatusCode: intPtr(0), ExecutionIDs: []string{"e"}}, statusDone, "passed", 0},
		{"exit 3", api.CommandActivity{ID: "b", Label: "Run process", State: "failed", StatusCode: intPtr(3), ExecutionIDs: []string{"e"}}, statusError, "failed", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := program(time.Now(), nil, tc.activity)
			r1 := commandCall("gen-tool-9f2a")
			r1.Content = "ALL TESTS PASSED exit 0"
			r2 := commandCall("gen-tool-9f2a")
			r2.Content = "FATAL ERROR FAILED exit 99"
			d1 := ForActivity(p, tc.activity, r1, nil)
			d2 := ForActivity(p, tc.activity, r2, nil)
			if !reflect.DeepEqual(d1, d2) {
				t.Fatalf("output text changed descriptor:\n%+v\n%+v", d1, d2)
			}
			res, ok := fact(d1.Facts, api.ActionFactResult)
			if !ok || d1.Status != tc.status || res.Outcome != tc.outcome || res.ExitCode == nil || *res.ExitCode != tc.exit {
				t.Fatalf("descriptor = %+v", d1)
			}
		})
	}
}

// An activity of a compound command shows only its own statements, unless
// redaction marks have shifted the source offsets.
func TestCompoundCommandShowsEachActivitysStatements(t *testing.T) {
	source := "cat > a.go <<'EOF'\npackage a\nEOF\ngo test ./..."
	write := api.CommandActivity{ID: "w", State: "completed", Subject: "> a.go", Spans: []api.CommandActivitySpan{{SourceRef: "src", StartByte: 0, EndByte: 32}}}
	test := api.CommandActivity{ID: "t", State: "completed", Subject: "go test", Spans: []api.CommandActivitySpan{{SourceRef: "src", StartByte: 33, EndByte: len(source)}}}
	p := program(time.Now(), nil, write, test)
	if got := ForActivity(p, write, commandCall(source), nil).Ran.Text; got != "cat > a.go <<'EOF'\npackage a\nEOF" {
		t.Fatalf("write statements %q", got)
	}
	if got := ForActivity(p, test, commandCall(source), nil).Ran.Text; got != "go test ./..." {
		t.Fatalf("test statements %q", got)
	}
	marks := []api.RedactedSpan{{Field: "tool_result.tool_args.command", Start: 3, Length: 10}}
	if got := ForActivity(p, test, commandCall(source), marks).Ran.Text; got != "go test" {
		t.Fatalf("redacted source was sliced: %q", got)
	}
}

func TestWholeCommandCarriesItsRedactionMarks(t *testing.T) {
	activity := api.CommandActivity{ID: "a", State: "completed"}
	marks := []api.RedactedSpan{{Field: "tool_result.tool_args.command", Start: 5, Length: 8, Kind: api.RedactionKind("secret")}}
	d := ForActivity(program(time.Now(), nil, activity), activity, commandCall("curl [secret] https://x"), marks)
	if d.Ran.Redaction == nil || len(d.Ran.Redaction.Spans) != 1 || d.Ran.Redaction.Spans[0].Field != RanTextField || d.Ran.Redaction.Spans[0].Start != 5 {
		t.Fatalf("ran redaction %+v", d.Ran.Redaction)
	}
}

func TestSliceSourceMergesAndDropsRepeats(t *testing.T) {
	source := "echo a\necho a\necho b"
	spans := []api.CommandActivitySpan{
		{SourceRef: "src", StartByte: 14, EndByte: 20},
		{SourceRef: "src", StartByte: 0, EndByte: 4},
		{SourceRef: "src", StartByte: 2, EndByte: 6},
		{SourceRef: "src", StartByte: 7, EndByte: 13},
		{SourceRef: "other", StartByte: 0, EndByte: 6},
		{SourceRef: "src", StartByte: 5, EndByte: 99},
	}
	if got := sliceSource(source, spans, "src"); got != "echo a\necho b" {
		t.Fatalf("slice %q", got)
	}
}

// Form tools run as programs, so their activities show the program the host wrote.
func TestFormToolActivityShowsTheHostsProgram(t *testing.T) {
	activity := api.CommandActivity{ID: "a", State: "completed"}
	result := api.ToolResult{Tool: "survey_repo", ToolArgs: map[string]any{"path": "src", "bundle": "api_routes"}}
	if got := ForActivity(program(time.Now(), nil, activity), activity, result, nil).Ran.Text; got != "repo-map --path src --bundle api_routes" {
		t.Fatalf("form program %q", got)
	}
}

func TestCommandWithoutAProgramStatesItsRefusal(t *testing.T) {
	result := commandCall("rm -rf /")
	result.Outcome = api.ToolResultOutcomeRejected
	result.Codes = []string{"COMMAND_DESTRUCTIVE"}
	d := ForResult(ResultInput{Result: result})
	if d == nil || d.Label != "Run command" || d.Status != statusError || d.Ran.Text != "rm -rf /" {
		t.Fatalf("refused call %+v", d)
	}
	if stopped, _ := fact(d.Facts, api.ActionFactStoppedBy); stopped.Code != "COMMAND_DESTRUCTIVE" {
		t.Fatalf("stopped by %+v", stopped)
	}
	result.CommandProgram = &api.CommandProgramReceipt{ID: "prog", Activities: []api.CommandActivity{{ID: "a"}}}
	if ForResult(ResultInput{Result: result}) != nil {
		t.Fatal("a program's result was described instead of its activities")
	}
}

// A program that recorded no activities is described by the program itself.
func TestProgramWithoutActivitiesUsesItsOwnState(t *testing.T) {
	settled := time.Unix(105, 0)
	result := commandCall("exit 3")
	result.CommandProgram = &api.CommandProgramReceipt{ID: "prog", State: "completed", StatusCode: intPtr(3), StartedAt: time.Unix(100, 0), SettledAt: &settled}
	d := ForResult(ResultInput{Result: result})
	if d == nil || d.Status != statusDone {
		t.Fatalf("program card %+v", d)
	}
	if got, _ := fact(d.Facts, api.ActionFactResult); got.Outcome != "completed" || got.ExitCode == nil || *got.ExitCode != 3 {
		t.Fatalf("result %+v", got)
	}
	if took, _ := fact(d.Facts, api.ActionFactTook); took.DurationMs != 5000 {
		t.Fatalf("took %+v", took)
	}
	if last := d.Links[len(d.Links)-1]; last.Kind != linkReceipt || last.Receipts[0].ProgramID != "prog" {
		t.Fatalf("links %+v", d.Links)
	}
	// Completed program without a recorded code reports completed, not passed.
	result.CommandProgram = &api.CommandProgramReceipt{ID: "prog", State: "completed", StartedAt: time.Unix(100, 0), SettledAt: &settled}
	d = ForResult(ResultInput{Result: result})
	if got, _ := fact(d.Facts, api.ActionFactResult); d.Status != statusDone || got.Outcome != "completed" || got.ExitCode != nil {
		t.Fatalf("completed without code %+v", got)
	}
	// Completed program with exit 0 reports passed + exit 0.
	result.CommandProgram = &api.CommandProgramReceipt{ID: "prog", State: "completed", StatusCode: intPtr(0), StartedAt: time.Unix(100, 0), SettledAt: &settled}
	d = ForResult(ResultInput{Result: result})
	if got, _ := fact(d.Facts, api.ActionFactResult); d.Status != statusDone || got.Outcome != "passed" || got.ExitCode == nil || *got.ExitCode != 0 {
		t.Fatalf("completed exit 0 %+v", got)
	}
	result.Outcome = api.ToolResultOutcomeRejected
	result.CommandProgram = &api.CommandProgramReceipt{ID: "prog", State: "failed", StatusCode: intPtr(1), StopCode: "HTTP_REQUEST_FAILED", StartedAt: time.Unix(100, 0)}
	d = ForResult(ResultInput{Result: result})
	if d.Status != statusError || !reflect.DeepEqual(kinds(d.Facts), []api.ActionFactKind{api.ActionFactResult, api.ActionFactStoppedBy}) {
		t.Fatalf("failed program card %+v", d)
	}
	if stopped, _ := fact(d.Facts, api.ActionFactStoppedBy); stopped.Code != "HTTP_REQUEST_FAILED" {
		t.Fatalf("stopped by %+v", stopped)
	}
}

func TestCoverageGapAppearsOnCommandCardAndActivity(t *testing.T) {
	result := commandCall("touch notes.md")
	result.CardFacts = []api.ActionFact{{
		Kind: api.ActionFactSourceObservation,
		SourceCoverage: []api.CommandFolderCoverage{{
			Folder: "/srv/shared", Coverage: api.SourceWindowCoverageNotObserved, Reason: api.SourceWindowGapIoError,
		}},
	}}
	activity := api.CommandActivity{ID: "a", State: "completed", StatusCode: intPtr(0)}
	for name, card := range map[string]api.ActionDescriptor{
		"result":   *ForResult(ResultInput{Result: result}),
		"activity": ForActivity(program(time.Now(), nil, activity), activity, result, nil),
	} {
		t.Run(name, func(t *testing.T) {
			gap, ok := fact(card.Facts, api.ActionFactSourceObservation)
			if !ok || !reflect.DeepEqual(gap, result.CardFacts[0]) {
				t.Fatalf("card facts = %+v, want the command's typed coverage", card.Facts)
			}
			if got := card.Row[len(card.Row)-1]; got != gap.Kind {
				t.Fatalf("row = %v, want coverage in the summary", card.Row)
			}
		})
	}
}

func TestForActivityCopiesProcessTargetToRowTarget(t *testing.T) {
	proc := api.CommandActivity{
		ID:            "p",
		Label:         "Run process",
		Subject:       "/usr/bin/swift test",
		ProcessTarget: "swift test",
		State:         "completed",
		StatusCode:    intPtr(0),
		ExecutionIDs:  []string{"e"},
	}
	read := api.CommandActivity{
		ID:           "r",
		Label:        "Read file",
		Subject:      "main.go",
		State:        "completed",
		ExecutionIDs: []string{"e2"},
	}
	p := program(time.Now(), nil, proc, read)
	procDesc := ForActivity(p, proc, commandCall("/usr/bin/swift test"), nil)
	if procDesc.RowTarget != "swift test" {
		t.Fatalf("process row_target = %q, want %q", procDesc.RowTarget, "swift test")
	}
	readDesc := ForActivity(p, read, commandCall("cat main.go"), nil)
	if readDesc.RowTarget != "" {
		t.Fatalf("non-process row_target = %q, want empty", readDesc.RowTarget)
	}
}

func TestHistoricalFormReplayPreservesQuotingSpansRedactionAndBoundIdentity(t *testing.T) {
	// Single-activity historical survey_repo preserves quoting through ForActivity.
	full := "repo-map --path 'my dir'"
	act1 := api.CommandActivity{
		ID: "a1", Label: "Map", Subject: "fallback-1", State: "completed",
		ExecutionIDs: []string{"e1"},
		Spans:        []api.CommandActivitySpan{{SourceRef: "src", StartByte: 0, EndByte: 8}},
	}
	act2 := api.CommandActivity{
		ID: "a2", Label: "Path", Subject: "fallback-2", State: "completed",
		ExecutionIDs: []string{"e2"},
		Spans:        []api.CommandActivitySpan{{SourceRef: "src", StartByte: 9, EndByte: len(full)}},
	}
	progSingle := program(time.Now(), nil, act1)
	progSingle.ID = "prog-1"
	progSingle.ParentReceiptID = "inv-1"

	boundResult := api.ToolResult{
		Tool:           "survey_repo",
		ToolArgs:       map[string]any{"path": "my dir"},
		Invocation:     &api.InvocationReceipt{ID: "inv-1", Tool: "survey_repo", Invoked: true},
		CommandProgram: &progSingle,
	}
	gotSingle := ForActivity(progSingle, act1, boundResult, nil)
	if gotSingle.Ran.Text != full {
		t.Fatalf("single historical form command = %q, want %q", gotSingle.Ran.Text, full)
	}

	// Multi-activity historical receipt slices by byte spans when unredacted,
	// and falls back to activity.Subject when commandMarks indicate redaction.
	progMulti := program(time.Now(), nil, act1, act2)
	progMulti.ID = "prog-2"
	progMulti.ParentReceiptID = "inv-1"
	multiResult := boundResult
	multiResult.CommandProgram = &progMulti
	gotSpan := ForActivity(progMulti, act2, multiResult, nil)
	if gotSpan.Ran.Text != "--path 'my dir'" {
		t.Fatalf("multi-activity span slice = %q, want %q", gotSpan.Ran.Text, "--path 'my dir'")
	}
	gotRedacted := ForActivity(progMulti, act2, multiResult, []api.RedactedSpan{{Field: "tool_calls.0.args.path", Start: 0, Length: 5}})
	if gotRedacted.Ran.Text != "fallback-2" {
		t.Fatalf("redacted multi-activity command = %q, want subject fallback %q", gotRedacted.Ran.Text, "fallback-2")
	}

	// Swapped Invocation.Tool or mismatched ParentReceiptID refuses historical replay.
	swapped := boundResult
	swapped.Invocation = &api.InvocationReceipt{ID: "inv-1", Tool: "command", Invoked: true}
	if got := ForActivity(progSingle, act1, swapped, nil); got.Ran.Text != "fallback-1" {
		t.Fatalf("swapped tool identity produced %q, want subject fallback", got.Ran.Text)
	}
	mismatched := boundResult
	mismatched.Invocation = &api.InvocationReceipt{ID: "inv-other", Tool: "survey_repo", Invoked: true}
	if got := ForActivity(progSingle, act1, mismatched, nil); got.Ran.Text != "fallback-1" {
		t.Fatalf("mismatched parent receipt produced %q, want subject fallback", got.Ran.Text)
	}
}
