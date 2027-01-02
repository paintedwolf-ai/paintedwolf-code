package commandprogram

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const testDeclaredCheck = "echo declared"

// runChecked evaluates a program the way the host does: its checks are read
// first, and a check without a pipe runs the declared text.
func runChecked(t *testing.T, f *evalFixture, program, declared string) (ProgramOutcome, *Checks, error) {
	t.Helper()
	f.ports.Invocation.SourceUnitID = submittedUnit
	f.ports.Checks = readTestChecks(t, f, program)
	for _, check := range f.ports.Checks.All() {
		if !check.Piped {
			check.Text = declared
		}
	}
	out, err := f.run(t, t.Context(), program)
	return out, f.ports.Checks, err
}

func readTestChecks(t *testing.T, f *evalFixture, program string) *Checks {
	t.Helper()
	checks, err := parseTestChecks(t, f, program)
	testutil.FailErr(t, "read checks", err)
	return checks
}

func parseTestChecks(t *testing.T, f *evalFixture, program string) (*Checks, error) {
	t.Helper()
	parsed, err := commandsurface.ParseAdmitted(t.Context(), f.ports.Memory, []byte(program), commandsurface.ParseOptions{SourceName: "program"})
	testutil.FailErr(t, "parse checks", err)
	defer parsed.Close()
	lease, err := parsed.SnapshotWithMemory(t.Context(), f.ports.Memory)
	testutil.FailErr(t, "snapshot checks", err)
	defer lease.Close()
	return ReadChecks(program, lease.Plan.Statements)
}

// A check fails exactly when something it judges failed and nothing there
// handled the failure, whatever the program does before or after it.
func TestCheckVerdictFollowsWhatItJudges(t *testing.T) {
	const passed, failed, unverifiable = api.SourceVerdictPassed, api.SourceVerdictFailed, api.SourceVerdictUnverifiable
	cases := []struct {
		program, verdict, text string
		checkStatus, status    int
		stdout                 string
	}{
		{"echo ok | verify", passed, "echo ok", 0, 0, "ok\n"},
		{"echo ok | cat | verify", passed, "echo ok | cat", 0, 0, "ok\n"},
		{"external dev fail 3 | verify", failed, "external dev fail 3", 3, 3, ""},
		{"external dev fail 3 | cat | verify", failed, "external dev fail 3 | cat", 3, 3, ""},
		{"{ external dev fail 3; echo later; } | verify", failed, "{ external dev fail 3; echo later; }", 3, 3, "later\n"},
		{"{ external dev fail 3 || echo handled; } | verify", passed, "{ external dev fail 3 || echo handled; }", 0, 0, "handled\n"},
		{"{ if external dev fail 3; then echo a; else echo b; fi; } | verify", passed, "{ if external dev fail 3; then echo a; else echo b; fi; }", 0, 0, "b\n"},
		{"{ ! external dev fail 3; } | verify", passed, "{ ! external dev fail 3; }", 0, 0, ""},
		{"external dev fail 3 | verify || echo handled", failed, "external dev fail 3", 3, 0, "handled\n"},
		{"external dev fail 3 | verify; echo later", failed, "external dev fail 3", 3, 0, "later\n"},
		{"external dev fail 3; echo ok | verify", passed, "echo ok", 0, 0, "ok\n"},
		{"{ echo first; echo second; } | verify | head", passed, "{ echo first; echo second; }", 0, 0, "first\n"},
		{"out=$(external dev fail 3 | verify); echo $out", failed, "external dev fail 3", 3, 0, "\n"},
		{"rm a | verify", unverifiable, "rm a", 2, 2, ""},
		{"external dev fail 3 && echo never | verify", unverifiable, "echo never", 0, 3, ""},
		{"echo a | verify; external dev fail 4 | verify; echo b | verify", failed, "echo a\nexternal dev fail 4\necho b", 4, 0, "a\nb\n"},
		// A here-document's text stands after what follows its command on the line.
		{"cat <<'EOF' | verify\nbody\nEOF\n", passed, "cat <<'EOF'\nbody\nEOF", 0, 0, "body\n"},
		{"cat <<A 2>&1 | cat | verify && echo later\nbody\nA\n", passed, "cat <<A 2>&1 | cat\nbody\nA", 0, 0, "body\nlater\n"},
		{"{ cat <<A; cat <<-B; external dev fail 3; } | verify\none\nA\n\ttwo\n\tB\n", failed, "{ cat <<A; cat <<-B; external dev fail 3; }\none\nA\n\ttwo\n\tB", 3, 3, "one\ntwo\n"},
		{"cat <<A |\nbody\nA\nverify", passed, "cat <<A\nbody\nA", 0, 0, "body\n"},
		{"cat <<A | verify; echo more | verify\nbody\nA\n", passed, "cat <<A\nbody\nA\necho more", 0, 0, "body\nmore\n"},
		{"verify", passed, testDeclaredCheck, 0, 0, "declared\n"},
		{"cd elsewhere; X=1; verify; pwd", passed, testDeclaredCheck, 0, 0, "declared\n/elsewhere\n"},
		{"for p in 0 3 0; do external dev fail $p | verify; done", failed, "external dev fail $p", 3, 0, ""},
		{"for p in 0 0; do external dev fail $p | verify; done", passed, "external dev fail $p", 0, 0, ""},
		{"for p in; do echo $p | verify; done", unverifiable, "echo $p", 0, 0, ""},
		{"while external dev fail 3 | verify; do echo never; done", failed, "external dev fail 3", 3, 0, ""},
		{"if verify; then echo yes; fi", passed, testDeclaredCheck, 0, 0, "declared\nyes\n"},
		{"case a in a) external dev fail 3 | verify;; esac", failed, "external dev fail 3", 3, 3, ""},
		{"check() { external dev fail $1 | verify; }; check 0; check 3; check 0", failed, "external dev fail $1", 3, 0, ""},
		{"check() { verify; }; check", passed, testDeclaredCheck, 0, 0, "declared\n"},
		{"check() { echo a | verify; }; echo never called", unverifiable, "echo a", 0, 0, "never called\n"},
		{"trap 'external dev fail 3 | verify' EXIT; echo first", failed, "external dev fail 3", 3, 0, "first\n"},
		{"trap verify EXIT", passed, testDeclaredCheck, 0, 0, "declared\n"},
		{"echo `external dev fail 3 | verify`", failed, "external dev fail 3", 3, 3, ""},
		// A loop's condition counts by its last answer, and its body by every one.
		{"for p in 3 0; do external dev fail $p | verify; done", failed, "external dev fail $p", 3, 0, ""},
		{"n=3; until external dev fail $n | verify; do n=$((n-1)); done", passed, "external dev fail $n", 0, 0, ""},
		{"n=0; while external dev fail $n | verify; do n=$((n+1)); done", failed, "external dev fail $n", 1, 0, ""},
		{"n=2; until external dev fail $n | verify; do n=$((n-1)); external dev fail $n | verify || :; done", failed, "external dev fail $n", 1, 0, ""},
		{"n=2; until external dev fail $n | verify || external dev fail 1 | verify; do n=0; done", passed, "external dev fail $n", 0, 0, ""},
		{"n=2; until external dev fail $n | verify; do break; done", failed, "external dev fail $n", 2, 0, ""},
		{"for n in 1 0; do until external dev fail $n | verify; do break; done; done", failed, "external dev fail $n", 1, 0, ""},
		{"n=2; ready() { external dev fail $n | verify; }; until ready; do n=$((n-1)); done", passed, "external dev fail $n", 0, 0, ""},
	}
	for _, c := range cases {
		t.Run(c.program, func(t *testing.T) {
			f := newEvalFixture(t)
			out, checks, err := runChecked(t, f, c.program, testDeclaredCheck)
			if err != nil && c.verdict != unverifiable {
				testutil.FailErr(t, "run checked program", err)
			}
			got := checks.Verdict()
			if got.Verdict != c.verdict || got.Text != c.text || got.Status != c.checkStatus {
				t.Errorf("verdict = %+v, want %s %q status %d", got, c.verdict, c.text, c.checkStatus)
			}
			if out.Status != c.status || f.stdout.String() != c.stdout {
				t.Errorf("status = %d stdout = %q, want %d %q", out.Status, f.stdout.String(), c.status, c.stdout)
			}
		})
	}
}

// A check that judged only changes of the session's own records does not count,
// and takes nothing from one that did judge something.
func TestCheckOfOnlyRecordChangesDoesNotCount(t *testing.T) {
	const passed, failed, unverifiable = api.SourceVerdictPassed, api.SourceVerdictFailed, api.SourceVerdictUnverifiable
	for _, c := range []struct {
		program, verdict string
		bookkeeping      bool
	}{
		{"sqlite3 records | verify", unverifiable, true},
		{"sqlite3 records-fail | verify", unverifiable, true},
		{"(sqlite3 records && { sqlite3 records; }) | verify", unverifiable, true},
		{"keep() { sqlite3 records; }; keep | verify; echo later", unverifiable, true},
		{"for p in 1 2; do sqlite3 records | verify; done", unverifiable, true},
		{"sqlite3 records | verify; echo ok | verify", passed, false},
		{"sqlite3 records | verify; external dev fail 3 | verify", failed, false},
		{"sqlite3 records | verify; false && echo never | verify", unverifiable, false},
		{"{ sqlite3 records; external dev fail 3; } | verify", failed, false},
		{"{ sqlite3 records; echo ok; } | verify", passed, false},
		{"{ (( 1 )); sqlite3 records; } | verify", passed, false},
		{"{ [[ a = a ]]; sqlite3 records; } | verify", passed, false},
		{"{ out=$(echo ok); sqlite3 records; } | verify", passed, false},
		{"sqlite3 records; echo ok | verify", passed, false},
	} {
		t.Run(c.program, func(t *testing.T) {
			_, checks, err := runChecked(t, newEvalFixture(t), c.program, testDeclaredCheck)
			testutil.FailErr(t, "run checked program", err)
			if got := checks.Verdict().Verdict; got != c.verdict || checks.OnlyBookkeeping() != c.bookkeeping {
				t.Errorf("verdict %s, only bookkeeping %v", got, checks.OnlyBookkeeping())
			}
		})
	}
	_, checks, err := runChecked(t, newEvalFixture(t), "verify", "sqlite3 records")
	testutil.FailErr(t, "run a check of its own text", err)
	if !checks.OnlyBookkeeping() {
		t.Error("a check whose own text only changes records counts")
	}
}

// A check's own text starts where the program did, whatever ran before it.
func TestCheckTextStartsFromTheProgramsStart(t *testing.T) {
	f := newEvalFixture(t)
	f.ports.Environment = []string{"KEPT=start"}
	_, checks, err := runChecked(t, f, "cd elsewhere; KEPT=changed; added() { echo no; }; ADDED=1; ONLY=here verify; echo after=$ONLY$KEPT", "pwd; echo $KEPT$ADDED$ONLY; { external dev fail 5; echo x; }")
	testutil.FailErr(t, "evaluate", err)
	if got := f.stdout.String(); got != "/project\nstarthere\nx\nafter=changed\n" {
		t.Fatalf("stdout = %q", got)
	}
	if got := checks.Verdict(); got.Verdict != api.SourceVerdictFailed || got.Status != 5 {
		t.Fatalf("verdict = %+v", got)
	}
}

// A check's text says what ran only when it started as the program did.
func TestCheckRunsStateHowTheyStarted(t *testing.T) {
	cases := []struct {
		program        string
		moved, altered bool
	}{
		{"echo ok | verify", false, false},
		{"X=1; unset X; echo ok | verify", false, false},
		{"(cd elsewhere; X=1); set -e; echo ok | cat | verify", false, false},
		{"verify", false, false},
		{"cd elsewhere; X=1; verify", false, false},
		{"cd elsewhere; echo ok | verify", true, false},
		{"cd elsewhere && echo ok | verify", true, false},
		{"(cd elsewhere; echo ok | verify)", true, false},
		{"X=1; echo ok | verify", false, true},
		{"export KEPT=other; echo ok | verify", false, true},
		{"unset KEPT; echo ok | verify", false, true},
		{"KEPT=other; KEPT=start; echo ok | verify", false, false},
		{"IFS=:; echo ok | verify", false, true},
		{"set -u; echo ok | verify", false, true},
		{"added() { echo no; }; echo ok | verify", false, true},
		{"echo in | { cat | verify; }", false, true},
		{"{ cat | verify; } < input.txt", false, true},
		{"{ echo ok | verify; } > out.txt", false, false},
		{"ONLY=here verify", false, true},
		{"for i in 1; do echo ok | verify; done", false, true},
		{"for i in 1; do verify; done", false, false},
		{"if true; then echo ok | verify; fi", false, false},
		{"check() { echo ok | verify; }; check", false, true},
		{"trap 'echo ok | verify' EXIT", false, false},
		{"out=`echo ok | verify`", false, true},
		{"echo ok | ONLY=here verify", false, false},
	}
	for _, c := range cases {
		t.Run(c.program, func(t *testing.T) {
			f := newDirectoryFixture(t)
			f.ports.Environment = []string{"KEPT=start"}
			_, checks, err := runChecked(t, f, c.program, testDeclaredCheck)
			testutil.FailErr(t, "evaluate", err)
			if ran := checks.Ran(); len(ran) != 1 || ran[0].Moved != c.moved || ran[0].Altered != c.altered || ran[0].ExecutionID == "" {
				t.Fatalf("ran = %+v, want moved %v altered %v", ran, c.moved, c.altered)
			}
		})
	}
}

// Each check has its own reading of the source, opened before what it judges
// starts and ended when that has.
func TestEachCheckReadsTheSourceAroundWhatItJudges(t *testing.T) {
	for program, want := range map[string]string{
		"echo before; echo ok | verify; echo after":            "before\n<ok\n>after\n",
		"echo before; verify; echo after":                      "before\n<declared\n>after\n",
		"echo a | verify; echo b | verify":                     "<a\n><b\n>",
		"echo no | cat; echo a | { false && verify; } || true": "no\n<",
	} {
		t.Run(program, func(t *testing.T) {
			f := newEvalFixture(t)
			f.ports.Invocation.SourceUnitID = submittedUnit
			f.ports.Checks = readTestChecks(t, f, program)
			for _, check := range f.ports.Checks.All() {
				if !check.Piped {
					check.Text = testDeclaredCheck
				}
			}
			f.ports.Checks.Reading = func(context.Context) SourceReading {
				f.stdout.WriteString("<")
				return endMark{f}
			}
			_, err := f.run(t, t.Context(), program)
			testutil.FailErr(t, "evaluate", err)
			if got := f.stdout.String(); got != want {
				t.Fatalf("stdout = %q, want %q", got, want)
			}
		})
	}
}

type endMark struct{ f *evalFixture }

func (m endMark) Judged(ctx context.Context) context.Context { return ctx }

func (m endMark) End(context.Context) { m.f.stdout.WriteString(">") }

func TestCheckStoppedWithItsProgramPassesNothing(t *testing.T) {
	f := newEvalFixture(t)
	f.log.started = make(chan string, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.ports.Invocation.SourceUnitID = submittedUnit
	const program = "sleep 60 | verify"
	f.ports.Checks = readTestChecks(t, f, program)
	go func() {
		<-f.log.started
		cancel()
	}()
	_, _ = f.run(t, ctx, program)
	if got := f.ports.Checks.Verdict(); got.Verdict != api.SourceVerdictUnverifiable {
		t.Fatalf("verdict = %+v", got)
	}
}

func TestObservedCheckAnswersWithoutARun(t *testing.T) {
	for _, passed := range []bool{true, false} {
		f := newEvalFixture(t)
		f.ports.Invocation.SourceUnitID = submittedUnit
		const program = "verify p1 --execution earlier --inspection-note seen"
		f.ports.Checks = readTestChecks(t, f, program)
		check := f.ports.Checks.All()[0]
		if check.Objective != "p1" || check.Execution != "earlier" || check.InspectionNote != "seen" || check.Piped {
			t.Fatalf("check = %+v", check)
		}
		check.Observe = func(context.Context) (CheckObservation, error) {
			return CheckObservation{Text: "judged", Passed: passed}, nil
		}
		out, err := f.run(t, t.Context(), program)
		testutil.FailErr(t, "evaluate", err)
		if (out.Status == 0) != passed || f.stdout.String() != "judged\n" {
			t.Fatalf("passed %v: status %d stdout %q", passed, out.Status, f.stdout.String())
		}
	}
}

// The host must know what a check judges before anything runs.
func TestCheckPlacementIsReadFromTheSubmittedSource(t *testing.T) {
	cases := []struct {
		program string
		code    policycode.Code
	}{
		{"trap 'echo '\\''a'\\'' | verify' EXIT", policycode.CommandSyntaxUnsupported},
		{"echo a | verify | verify", policycode.CommandSyntaxUnsupported},
		{"cat <<A | verify\n$(echo b | verify)\nA\n", policycode.CommandSyntaxUnsupported},
		{"verify < input.txt", policycode.CommandSyntaxUnsupported},
		{"verify $row", policycode.CommandSyntaxUnsupported},
		{"echo a | verify p1 --execution e", policycode.CommandSyntaxUnsupported},
		{"verify p1 p2", policycode.CommandOperandInvalid},
		{"verify --execution e", policycode.CommandOperandInvalid},
		{"verify p1 --inspection-note seen", policycode.CommandOperandInvalid},
	}
	for _, c := range cases {
		t.Run(c.program, func(t *testing.T) {
			_, err := parseTestChecks(t, newEvalFixture(t), c.program)
			var diagnostic *commandsurface.SyntaxDiagnostic
			if !errors.As(err, &diagnostic) || diagnostic.Code != c.code || diagnostic.Span.EndByte <= diagnostic.Span.StartByte {
				t.Fatalf("err = %+v", err)
			}
		})
	}
	for _, program := range []string{"eval 'echo a | verify'", "eval verify", "run=verify; echo a | $run", "check() { verify; }; echo a | check"} {
		f := newEvalFixture(t)
		if _, _, err := runChecked(t, f, program, testDeclaredCheck); err == nil {
			t.Fatalf("%s judged a check the host never read", program)
		}
	}
}

func TestRecordedCheckReadsEachRecordedForm(t *testing.T) {
	const declared = "make check"
	cases := []struct {
		tool   string
		args   map[string]any
		text   string
		stated bool
	}{
		{"command", map[string]any{"command": "go test ./... | verify"}, "go test ./...", true},
		{"command", map[string]any{"command": "verify"}, declared, true},
		{"command", map[string]any{"command": "cd a && go test | verify"}, "cd a && go test | verify", true},
		{"command", map[string]any{"command": "echo verify"}, "echo verify", false},
		{"command", map[string]any{"command": "verify p1"}, "verify p1", true},
		{"command", map[string]any{"command": "go test", "verification": true}, "go test", true},
		{"verify", map[string]any{}, declared, true},
		{"verify", map[string]any{"pipeline": []any{"a", "b"}}, "a | b", true},
		{"terminal_open", map[string]any{"command": "verify"}, "verify", false},
	}
	for _, c := range cases {
		if text, stated := RecordedCheck(t.Context(), c.tool, c.args, declared); text != c.text || stated != c.stated {
			t.Errorf("%s %v = %q %v, want %q %v", c.tool, c.args, text, stated, c.text, c.stated)
		}
	}
}

func TestCheckedOutputReachesTheHostWhole(t *testing.T) {
	f := newEvalFixture(t)
	f.ports.Invocation.SourceUnitID = submittedUnit
	const program = "{ echo one; echo two; } | verify | head"
	f.ports.Checks = readTestChecks(t, f, program)
	var observed bytesLines
	f.ports.Checks.All()[0].Output = func() io.Writer { return &observed }
	_, err := f.run(t, t.Context(), program)
	testutil.FailErr(t, "evaluate", err)
	if !slices.Equal(observed, []string{"one\n", "two\n"}) {
		t.Fatalf("observed %q", observed)
	}
}

type bytesLines []string

func (l *bytesLines) Write(p []byte) (int, error) {
	*l = append(*l, string(p))
	return len(p), nil
}
