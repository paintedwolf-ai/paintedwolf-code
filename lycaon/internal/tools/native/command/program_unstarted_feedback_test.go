package command_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestRefusalStatesWhatItKeptFromStarting runs whole commands: the refusal
// carries the first unstarted statement of the submitted text and their number,
// and none when nothing was left or nothing had run.
func TestRefusalStatesWhatItKeptFromStarting(t *testing.T) {
	f := newAskComposedFixture(t)
	testutil.FailErr(t, "write notes", os.WriteFile(filepath.Join(f.Dir, "notes.txt"), []byte("alpha\n"), 0o644))
	long := "cat " + strings.Repeat("notes.txt ", 20)
	for _, tc := range []struct {
		name, command, first string
		count                any
		said                 bool
	}{
		{"sequence", "cat notes.txt; mkdir new; wc -l notes.txt; pwd", "wc -l notes.txt", 2, true},
		{"newlines", "cat notes.txt\nmkdir new\nwc -l notes.txt", "wc -l notes.txt", 1, true},
		{"long statement", "cat notes.txt\nmkdir new\n" + long, "cat notes.txt", 1, true},
		{"last statement", "cat notes.txt; mkdir new", "", nil, false},
		{"nothing ran", "mkdir new; wc -l notes.txt", "wc -l notes.txt", 1, false},
		{"evaluated text", "cat notes.txt; eval 'mkdir new; wc -l notes.txt'", "wc -l notes.txt", 1, true},
		{"joined job", "cat notes.txt; { mkdir new; wc -l notes.txt; } & wait", "wc -l notes.txt", 1, true},
		{"one of the joined jobs refused", "for d in a b; do { [[ $d = a ]] || mkdir new; cat notes.txt; } & done; wait", "", nil, false},
		{"one joined job refused beside another", "{ mkdir new; wc -l notes.txt; } & cat notes.txt & wait %2; wait %1", "wc -l notes.txt", 1, true},
		{"joined call of a function that ran", "run() { [[ $1 = go ]] || mkdir new; cat notes.txt; }; run go; run x & wait", "", nil, false},
		{"text evaluated twice", "for d in a b; do eval '[[ $d = a ]] || mkdir new; cat notes.txt'; done", "", nil, false},
		{"exit trap", "trap 'wc -l notes.txt' EXIT; cat notes.txt; mkdir new", "wc -l notes.txt", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := f.Call(t, t.Context(), tc.command)
			testutil.FailErr(t, "call", err)
			out := decodeOutcome(t, raw)
			if out.Refusal == nil {
				t.Fatalf("no refusal: %+v", out)
			}
			if got := out.Refusal.Details["program_unstarted"]; fmt.Sprint(got) != fmt.Sprint(tc.count) {
				t.Errorf("count = %v, want %v:\n%s", got, tc.count, out.Refusal.Feedback)
			}
			first, _ := out.Refusal.Details["program_unstarted_first"].(string)
			if !strings.HasPrefix(first, tc.first) || (tc.first == "") != (first == "") || len(first) > 90 {
				t.Errorf("first = %q, want %q", first, tc.first)
			}
			if first != "" && strings.Contains(out.Refusal.Feedback, first) != tc.said {
				t.Errorf("feedback names %q: want %t:\n%s", first, tc.said, out.Refusal.Feedback)
			}
		})
	}
}

// TestJobResultStatesItsOwnRest covers a job the program does not wait for:
// its own result names what its refusal left.
func TestJobResultStatesItsOwnRest(t *testing.T) {
	f := newAskComposedFixture(t)
	_, err := f.Call(t, t.Context(), "{ mkdir new; pwd; cat notes.txt; } & pwd")
	testutil.FailErr(t, "call", err)
	jobs := f.Background.LedgerJobs(f.Session)
	if len(jobs) != 1 {
		t.Fatalf("background jobs = %+v", jobs)
	}
	_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, jobs[0].Handle)
	testutil.FailErr(t, "wait for the job", err)
	snapshot, err := f.Background.Output.ReadCommandOutput(t.Context(), f.Session, jobs[0].Handle, 0)
	testutil.FailErr(t, "read the job", err)
	if want := (bgprocess.UnstartedStatements{First: "pwd", Count: 2}); snapshot.Unstarted != want {
		t.Fatalf("the job names %+v, want %+v", snapshot.Unstarted, want)
	}
}

// TestReceiptStatesWhichStatementsBegan covers every kind of statement that
// can hold others or runs no operation: the receipt calls it reached exactly
// when the shell came to it.
func TestReceiptStatesWhichStatementsBegan(t *testing.T) {
	const reached, notStarted = "reached", "not_started"
	for source, want := range map[string]map[string]string{
		"if true; then x=1; else y=2; fi": {
			"if true; then x=1; else y=2; fi": reached, "true": reached, "x=1": reached, "y=2": notStarted,
		},
		"for n in 1 2; do echo one; done; while false; do echo two; done": {
			"for n in 1 2; do echo one; done": reached, "echo one": reached,
			"while false; do echo two; done": reached, "false": reached, "echo two": notStarted,
		},
		"case a in a) x=1;; b) y=2;; esac": {
			"case a in a) x=1;; b) y=2;; esac": reached, "x=1": reached, "y=2": notStarted,
		},
		"false && echo one; true || { echo two; }": {
			"false && echo one": reached, "false": reached, "echo one": notStarted,
			"true || { echo two; }": reached, "{ echo two; }": notStarted, "echo two": notStarted,
		},
		"f() { echo one; }; g() { echo two; }; g": {
			"f() { echo one; }": reached, "echo one": notStarted, "g() { echo two; }": reached, "echo two": reached, "g": reached,
		},
		"{ echo one; } & wait; (exit 0; echo two)": {
			"echo one": reached, "wait": reached, "(exit 0; echo two)": reached, "exit 0": reached, "echo two": notStarted,
		},
		"trap 'echo one' EXIT; echo two": {
			"trap 'echo one' EXIT": reached, "echo one": reached, "echo two": reached,
		},
		"eval 'echo one'; exit 3; echo two": {
			"eval 'echo one'": reached, "echo one": reached, "exit 3": reached, "echo two": notStarted,
		},
		"echo ${missing?}; echo two": {
			"echo ${missing?}": reached, "echo two": notStarted,
		},
	} {
		t.Run(source, func(t *testing.T) {
			f := newProgramFixture(t)
			raw, err := f.call(t, t.Context(), source)
			testutil.FailErr(t, "call", err)
			got := storedStates(t, f.Database, decodeOutcome(t, raw).ProgramID, source)
			for text, state := range want {
				if got[text] != state {
					t.Errorf("%q is %q, want %q (all: %v)", text, got[text], state, got)
				}
			}
		})
	}

	// Identical statement text in both arms must keep per-occurrence unit, span, and state.
	for _, tc := range []struct {
		name        string
		source      string
		firstState  string
		secondState string
	}{
		{
			name:        "repeated_arm_true",
			source:      "if true; then\nx=1\nelse\nx=1\nfi",
			firstState:  reached,
			secondState: notStarted,
		},
		{
			name:        "repeated_arm_false",
			source:      "if false; then\nx=1\nelse\nx=1\nfi",
			firstState:  notStarted,
			secondState: reached,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProgramFixture(t)
			raw, err := f.call(t, t.Context(), tc.source)
			testutil.FailErr(t, "call", err)
			nodes := storedNodeSpans(t, f.Database, decodeOutcome(t, raw).ProgramID)

			firstStart := strings.Index(tc.source, "x=1")
			secondStart := strings.LastIndex(tc.source, "x=1")
			if firstStart < 0 || secondStart <= firstStart {
				t.Fatalf("expected two distinct x=1 spans in %q", tc.source)
			}
			wantFirst := storedNodeSpan{unit: "submitted", start: firstStart, end: firstStart + len("x=1"), state: tc.firstState}
			wantSecond := storedNodeSpan{unit: "submitted", start: secondStart, end: secondStart + len("x=1"), state: tc.secondState}

			var matched []storedNodeSpan
			for _, n := range nodes {
				if n.unit == "submitted" && n.start >= 0 && n.end <= len(tc.source) && tc.source[n.start:n.end] == "x=1" {
					matched = append(matched, n)
				}
			}
			if len(matched) != 2 || matched[0] != wantFirst || matched[1] != wantSecond {
				t.Fatalf("x=1 node spans = %+v, want [%+v %+v] (all nodes: %+v)", matched, wantFirst, wantSecond, nodes)
			}
		})
	}
}

// TestCommandsRunWhereverAWordExpands puts one command at each place whose
// words the shell expands. The program succeeds, and its receipt has the
// command among the statements it reached.
func TestCommandsRunWhereverAWordExpands(t *testing.T) {
	const inner = "echo 1"
	for _, form := range []string{
		"echo $(@)", "echo \"$(@)\"", "echo `@`", "echo {$(@),2}", "$(@ >&2)", "cat <<< $(@)", "cat <<END\n$(@)\nEND",
		"cat < <(@)", "x=$(@)", "x+=$(@)", "x=$(@) true", "x=($(@) 2)", "x=(1 2); x[$(@)]=3",
		"export x=$(@)", "export \"x$(@)=2\"",
		"[[ -n $(@) ]]", "[[ $(@) == 1 ]]", "[[ 1 == $(@) ]]", "[[ 1 =~ $(@) ]]", "[[ $(@) -eq 1 ]]", "[[ ! ( -z $(@) ) ]]",
		"[[ -z 1 || -n $(@) ]]", "[[ \"$(@)\" == 1 ]] && true", "if [[ -n $(@) ]]; then true; fi",
		"(( $(@) ))", "(( x = $(@) + 1 ))", "echo $(( $(@) + 1 ))", "echo $(( -$(@) ))", "echo $(( 1 ? $(@) : 2 ))",
		"echo ${x:-$(@)}", "x=1; echo ${x:+$(@)}", "x=1; echo ${x#$(@)}", "x=1; echo ${x/$(@)/2}", "x=1; echo ${x/1/$(@)}",
		"x=12; echo ${x:$(@)}", "x=12; echo ${x:0:$(@)}", "x=(1 2); echo ${x[$(@)]}", "x=(1 2); echo ${#x[$(@)]}",
		"for x in $(@); do true; done", "for x in 1; do echo $(@); done", "case $(@) in 1) true;; esac", "case 1 in $(@)) true;; esac",
		"x=1; while [[ $x == $(@) ]]; do x=2; done", "until [[ -n $(@) ]]; do true; done", "if true; then echo $(@); fi",
		"if false; then true; elif [[ -n $(@) ]]; then true; fi", "{ echo $(@); }", "( echo $(@) )", "true && echo $(@)", "echo $(@) | cat",
		"time echo $(@)", "! [[ -z $(@) ]]", "f() { echo $(@); }; f", "trap 'echo $(@)' EXIT", "echo $(echo $(@))", "eval 'echo $(@)'", "eval '[[ -n $(@) ]]'",
		"echo $(@) & wait", "[[ -n $(@) ]] & wait",
	} {
		t.Run(form, func(t *testing.T) {
			f := newLoopFixture(t)
			source := strings.ReplaceAll(form, "@", inner)
			raw, err := f.call(t, t.Context(), source)
			testutil.FailErr(t, "call", err)
			out := decodeOutcome(t, raw)
			if out.Refusal != nil || out.Status != 0 {
				t.Fatalf("the program did not succeed: %s", raw)
			}
			got := storedStates(t, f.Database, out.ProgramID, source)
			for text, state := range got {
				if strings.HasPrefix(text, inner) && state == "reached" {
					return
				}
			}
			t.Errorf("%q is not among the statements reached: %v", inner, got)
		})
	}
}

type storedNodeSpan struct {
	unit  string
	start int
	end   int
	state string
}

func storedNodeSpans(t *testing.T, database *db.Store, programID string) []storedNodeSpan {
	t.Helper()
	rows, err := database.QueryContext(t.Context(),
		"SELECT source_unit_id, start_byte, end_byte, state FROM invocation_program_nodes WHERE program_id=? ORDER BY source_unit_id, start_byte, end_byte",
		programID)
	testutil.FailErr(t, "read node spans", err)
	defer func() { _ = rows.Close() }()
	var out []storedNodeSpan
	for rows.Next() {
		var n storedNodeSpan
		testutil.FailErr(t, "scan node span", rows.Scan(&n.unit, &n.start, &n.end, &n.state))
		out = append(out, n)
	}
	testutil.FailErr(t, "iterate node spans", rows.Err())
	return out
}

// storedStates returns the state of each statement by its text. The text of an
// eval in the source is a unit of its own.
func storedStates(t *testing.T, database *db.Store, programID, source string) map[string]string {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), "SELECT source_unit_id, start_byte, end_byte, state FROM invocation_program_nodes WHERE program_id=?", programID)
	testutil.FailErr(t, "read the statements", err)
	defer func() { _ = rows.Close() }()
	_, evaluated, _ := strings.Cut(source, "eval '")
	evaluated, _, _ = strings.Cut(evaluated, "'")
	states := map[string]string{}
	for rows.Next() {
		var start, end int
		var unit, state string
		testutil.FailErr(t, "read a statement", rows.Scan(&unit, &start, &end, &state))
		text := evaluated
		if unit == "submitted" {
			text = source
		}
		states[strings.TrimRight(text[start:end], "; &")] = state
	}
	testutil.FailErr(t, "read every statement", rows.Err())
	return states
}

// refusedOutput refuses every file, when it is checked or when it is opened.
type refusedOutput struct{ atCheck bool }

func (refusedOutput) refusal() error {
	return toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"reason": "refused_file"})
}

func (o refusedOutput) CheckOutput(context.Context, commandprogram.OutputDestination) error {
	if o.atCheck {
		return o.refusal()
	}
	return nil
}

func (o refusedOutput) Open(context.Context, commandprogram.OutputDestination) (commandprogram.StagedOutput, error) {
	return nil, o.refusal()
}

// TestRefusalAndReceiptAgreeOnARefusedFile covers what a group's refused file
// keeps from starting, for every way its first statement can run: the refusal
// and the receipt say the same of each statement.
func TestRefusalAndReceiptAgreeOnARefusedFile(t *testing.T) {
	for _, tc := range []struct {
		group, first      string
		count             int
		began, notStarted []string
	}{
		{"{ echo one; echo two; }", "echo one", 3, nil, []string{"echo one", "echo two"}},
		{"{ head -n 1; echo two; }", "head -n 1", 3, nil, []string{"head -n 1", "echo two"}},
		{"{ x=1; echo two; }", "x=1", 3, nil, []string{"x=1", "echo two"}},
		{"{ { echo one; }; echo two; }", "{ echo one; }", 3, nil, []string{"{ echo one; }", "echo one", "echo two"}},
		{"{ echo $(echo one); echo two; }", "echo two", 2, []string{"echo $(echo one)", "$(echo one)", "echo one"}, []string{"echo two"}},
		{"for n in 1 2; do echo $n; echo two; done", "echo $n", 3, nil, []string{"echo $n", "echo two"}},
	} {
		for name, output := range map[string]refusedOutput{"checked": {atCheck: true}, "opened": {}} {
			t.Run(name+" "+tc.group, func(t *testing.T) {
				f := &programFixture{programtest.New(t, programtest.Options{
					Natives: func(string) map[string]command.NativeOperation {
						return map[string]command.NativeOperation{"head": firstLineOperation()}
					},
					Publication: func(string) commandprogram.OutputPublication { return output },
				})}
				source := "true; " + tc.group + " > new.txt; pwd"
				raw, err := f.call(t, t.Context(), source)
				testutil.FailErr(t, "call", err)
				out := decodeOutcome(t, raw)
				if out.Refusal == nil {
					t.Fatalf("no refusal: %s", raw)
				}
				if first, count := out.Refusal.Details["program_unstarted_first"], out.Refusal.Details["program_unstarted"]; first != tc.first || fmt.Sprint(count) != fmt.Sprint(tc.count) {
					t.Errorf("the refusal names %v first of %v, want %q of %d", first, count, tc.first, tc.count)
				}
				got := storedStates(t, f.Database, out.ProgramID, source)
				for state, texts := range map[string][]string{"reached": append([]string{tc.group + " > new.txt", "> new.txt"}, tc.began...), "not_started": tc.notStarted} {
					for _, text := range texts {
						if got[text] != state {
							t.Errorf("%q is %q, want %q (all: %v)", text, got[text], state, got)
						}
					}
				}
			})
		}
	}
}

// TestWaitPassesOnTheJobsRefusal holds for every kind of refusal: a wait, bare
// or named, reports what the refused statement itself reports where nothing
// waits. Later programs still read the same command from the job, each at its
// own wait.
func TestWaitPassesOnTheJobsRefusal(t *testing.T) {
	for kind, refused := range map[string]string{
		"effect":      "mkdir new",
		"alternative": "sed -i s/a/b/ notes.txt",
		"external":    "wc -l notes.txt",
		"argument":    "wait --no-such-option",
		"redirect":    "cat notes.txt > new.txt",
		"unknown job": "wait %99",
		"expansion":   "cat ${missing?}",
	} {
		t.Run(kind, func(t *testing.T) {
			f := newAskComposedFixture(t)
			testutil.FailErr(t, "write notes", os.WriteFile(filepath.Join(f.Dir, "notes.txt"), []byte("alpha\n"), 0o644))
			refusal := func(source string) *command.ProgramRefusal {
				t.Helper()
				raw, err := f.Call(t, t.Context(), source)
				testutil.FailErr(t, "call "+source, err)
				out := decodeOutcome(t, raw)
				if out.Refusal == nil {
					t.Fatalf("%s was not refused: %s", source, raw)
				}
				return out.Refusal
			}
			said := func(r *command.ProgramRefusal) string {
				first, _, _ := strings.Cut(r.Feedback, "\n")
				return fmt.Sprintf("%s %v at %v-%v, instead %v: %s", r.Code, r.Details["command"], r.Details["source_start_byte"], r.Details["source_end_byte"], r.Details["code_instead"], first)
			}
			alone := refusal("{ " + refused + "; }")
			for _, wait := range []string{"wait", "wait $!"} {
				joined := refusal("{ " + refused + "; } & " + wait)
				if got, want := said(joined), said(alone); got != want {
					t.Errorf("%s reports %q, want %q\n%s", wait, got, want, joined.Feedback)
				}
			}
			waited := map[string]bool{}
			for _, job := range f.Background.LedgerJobs(f.Session) {
				waited[job.Handle] = true
			}
			_, err := f.Call(t, t.Context(), "{ "+refused+"; } & pwd")
			testutil.FailErr(t, "start a job nothing waits for", err)
			jobs := slices.DeleteFunc(f.Background.LedgerJobs(f.Session), func(job bgprocess.JobSnapshot) bool { return waited[job.Handle] })
			if len(jobs) != 1 {
				t.Fatalf("background jobs nothing waited for = %+v", jobs)
			}
			for range 2 {
				later := refusal("pwd; wait " + jobs[0].Handle)
				if later.Code != alone.Code || later.Details["command"] != alone.Details["command"] || later.Details["source_start_byte"] != float64(len("pwd; ")) {
					t.Errorf("a later wait reports %q, want the refusal of %q\n%s", said(later), said(alone), later.Feedback)
				}
			}
		})
	}
}

// The host adds its one line after what the command printed itself, which may
// say nothing of the refusal.
func TestStatementStopDeliversOneDiagnostic(t *testing.T) {
	for route, tool := range map[string]string{"native": "head", "hosted": ""} {
		for _, stage := range []string{"admission", "refused", "failed", "already printed"} {
			t.Run(route+"/"+stage, func(t *testing.T) {
				const printed = "partial input\n"
				code := policycode.CommandOperandInvalid
				reject := func() error {
					return toolrejection.RejectInvalidArguments(code, map[string]any{"operand_reason": "arguments"})
				}
				invoked := false
				f := programtest.New(t, programtest.Options{Natives: func(string) map[string]command.NativeOperation {
					op := firstLineOperation()
					op.Tool = tool
					prepare := op.Prepare
					op.Prepare = func(ctx context.Context, paths *projectpaths.ProgramPaths, d commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
						p, err := prepare(ctx, paths, d, req)
						if stage == "admission" {
							p.CheckAdmission = func(context.Context) error { return reject() }
						}
						p.Invoke = func(_ context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
							invoked = true
							result := toolcontract.ProducerResult{Terminal: toolcontract.ProducerFailed, Status: 1, StopCode: code, EffectCertainty: toolcontract.EffectNone}
							if stage == "refused" {
								result.Terminal = toolcontract.ProducerRefused
							}
							if stage == "already printed" {
								if _, err := io.WriteString(streams.Error, printed); err != nil {
									return result, err
								}
							}
							return result, reject()
						}
						return p, err
					}
					return map[string]command.NativeOperation{"head": op}
				}})
				raw, err := f.Call(t, t.Context(), "head -n 1; printf unreachable")
				testutil.FailErr(t, "run stopped command", err)
				out := decodeOutcome(t, raw)
				if invoked != (stage != "admission") || out.Refusal == nil || out.Refusal.Code != code.String() || out.Stdout != "" {
					t.Fatalf("invoked=%v, outcome=%s", invoked, raw)
				}
				own := ""
				if stage == "already printed" {
					own = printed
				}
				if stop, kept := strings.CutPrefix(out.Stderr, own); !kept || strings.Count(stop, "\n") != 1 {
					t.Fatalf("stderr %q, want %q and one line for the stop", out.Stderr, own)
				}
			})
		}
	}
}

func refusingHeadOperation(code policycode.Code) command.NativeOperation {
	op := firstLineOperation()
	prepare := op.Prepare
	op.Prepare = func(ctx context.Context, paths *projectpaths.ProgramPaths, d commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
		p, err := prepare(ctx, paths, d, req)
		if err != nil {
			return p, err
		}
		p.Invoke = func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error) {
			reject := toolrejection.RejectInvalidArguments(code, map[string]any{"operand_reason": "arguments"})
			return toolcontract.ProducerResult{
				Status:          2,
				Terminal:        toolcontract.ProducerRefused,
				StopCode:        code,
				EffectCertainty: toolcontract.EffectNone,
			}, reject
		}
		return p, nil
	}
	return op
}

func customTailOperation(onInvoke func(ctx context.Context, streams commandprogram.Streams) error) command.NativeOperation {
	return command.NativeOperation{Tool: "read", Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
		bound, err := commandprogram.CatalogBinder{}.Bind(catalogSpec("tail"), request.Argv)
		if err != nil {
			return command.NativePrepared{}, err
		}
		return command.NativePrepared{Review: bound.Review("read"), Invoke: func(ctx context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
			if err := onInvoke(ctx, streams); err != nil {
				return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err
			}
			return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil
		}}, nil
	}}
}

// TestBackgroundJobRefusalStaysOutOfForegroundAnswer holds the foreground
// statement until the background job has finished refusing, then verifies
// the foreground succeeds without a refusal and a later wait receives the
// job's refusal.
func TestBackgroundJobRefusalStaysOutOfForegroundAnswer(t *testing.T) {
	code := policycode.CommandOperandInvalid
	var f *programtest.Fixture
	f = programtest.New(t, programtest.Options{
		Natives: func(string) map[string]command.NativeOperation {
			return map[string]command.NativeOperation{
				"head": refusingHeadOperation(code),
				"tail": customTailOperation(func(ctx context.Context, _ commandprogram.Streams) error {
					jobs := f.Background.LedgerJobs(f.Session)
					if len(jobs) != 1 {
						return nil
					}
					_, _, err := f.Background.Lifecycle.Wait(ctx, f.Session, jobs[0].Handle)
					return err
				}),
			}
		},
	})

	raw, err := f.Call(t, t.Context(), "{ head; } & tail")
	testutil.FailErr(t, "foreground call with refused background job", err)
	out := decodeOutcome(t, raw)
	if out.State != api.CommandProgramStateCompleted || out.Status != 0 {
		t.Fatalf("foreground state=%q status=%d, want completed status 0: %s", out.State, out.Status, raw)
	}
	if out.Refusal != nil {
		t.Fatalf("foreground carried background refusal: %+v", out.Refusal)
	}

	jobs := f.Background.LedgerJobs(f.Session)
	if len(jobs) != 1 {
		t.Fatalf("background jobs = %+v, want 1", jobs)
	}
	waitedRaw, waitErr := f.Call(t, t.Context(), "wait "+jobs[0].Handle)
	testutil.FailErr(t, "wait for refused background job", waitErr)
	waited := decodeOutcome(t, waitedRaw)
	if waited.Refusal == nil || waited.Refusal.Code != code.String() || waited.Refusal.Details["command"] != "head" {
		t.Fatalf("wait refusal = %+v, want %s for head: %s", waited.Refusal, code, waitedRaw)
	}
}

// TestRefusedPipelineStageReachesForegroundAnswer verifies that a forked
// pipeline stage still delivers its refusal to the foreground answer after
// settling in the ledger.
func TestRefusedPipelineStageReachesForegroundAnswer(t *testing.T) {
	code := policycode.CommandOperandInvalid
	f := programtest.New(t, programtest.Options{
		Natives: func(string) map[string]command.NativeOperation {
			return map[string]command.NativeOperation{
				"head": refusingHeadOperation(code),
				"tail": customTailOperation(func(_ context.Context, streams commandprogram.Streams) error {
					_, err := io.Copy(io.Discard, streams.Input)
					return err
				}),
			}
		},
	})

	raw, err := f.Call(t, t.Context(), "head | tail")
	testutil.FailErr(t, "pipeline call", err)
	out := decodeOutcome(t, raw)
	if out.Refusal == nil || out.Refusal.Code != code.String() || out.Refusal.Details["command"] != "head" {
		t.Fatalf("pipeline refusal = %+v, want %s for head: %s", out.Refusal, code, raw)
	}
	execID, _ := out.Refusal.Details["execution_id"].(string)
	if execID == "" {
		t.Fatalf("pipeline refusal missing execution_id: %+v", out.Refusal.Details)
	}
	var state string
	err = f.Database.QueryRowContext(t.Context(), `SELECT state FROM invocation_program_executions WHERE id = ?`, execID).Scan(&state)
	testutil.FailErr(t, "read settled pipeline stage state", err)
	if state != "refused" {
		t.Fatalf("settled pipeline stage state = %q, want refused", state)
	}
}

// TestSettleAndNotePreservesBothErrorsWhenSettlementFails verifies that a
// child settlement failure keeps both the refusal and the settlement error
// visible.
func TestSettleAndNotePreservesBothErrorsWhenSettlementFails(t *testing.T) {
	code := policycode.CommandOperandInvalid
	f := programtest.New(t, programtest.Options{
		Natives: func(string) map[string]command.NativeOperation {
			return map[string]command.NativeOperation{
				"head": refusingHeadOperation(code),
			}
		},
	})
	_, err := f.Database.ExecContext(t.Context(), `CREATE TRIGGER fail_refused_settlement BEFORE UPDATE OF state ON invocation_program_executions
		WHEN NEW.state = 'refused'
		BEGIN SELECT RAISE(ABORT, 'cannot settle refused child'); END`)
	testutil.FailErr(t, "install settlement failure trigger", err)

	_, err = f.Call(t, t.Context(), "head")
	if err == nil {
		t.Fatal("expected error when settlement fails, got nil")
	}
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != code {
		t.Fatalf("expected refusal %s in error, got: %v", code, err)
	}
	if reject.Data["command_refusal_unrecorded"] != true {
		t.Fatalf("expected unrecorded settlement marker alongside refusal, got details=%+v err=%v", reject.Data, err)
	}
}
