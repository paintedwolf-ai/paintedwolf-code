package commandprogram

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// joiningForms are the ways one program holds a refused statement beside
// others. R is refused; E, F and G each write their own name.
var joiningForms = []string{
	"R; E", "E; R; F", "R\nE\nF", "R && E", "R || E; F", "E && R || F", "! R; E",
	"{ R; E; }; F", "( R; E ); F", "( E; R ) && F",
	"if R; then E; else F; fi; G", "if true; then R; E; else F; fi; G", "if false; then E; elif R; then F; else G; fi",
	"for x in 1 2; do R; E; done; F", "for x in 1 2; do E; R; F; done",
	"while R; do E; done; F", "until E; do F; done; R; G", "while true; do R; E; done",
	"case a in b) E;; a) R; F;; esac; G",
	"f() { R; E; }; f; F", "f() { E; }; f; R; f", "f() { E; R; F; }; f & f; G",
	"R | E; F", "E | R | F; G", "E | ( R; F ); G",
	"E & R; F", "{ R; E; } & F", "{ E; F; } & R; G",
	"echo \"$(R; E)\"; F", "cat <(R; E); F", "time R; E", "eval 'R; E'; F", "source -- unit.sh; F",
	"trap 'E' 0; R; F", "R > out; E", "{ echo \"$(E)\"; F; } > refused; G", "{ E; F; } > refused; G", "( E ) > refused || F",
	"for x in 1 2; do { [[ $x = 1 ]] || R; E; } & done; G", "for x in 1 2; do { [[ $x = 2 ]] || R; E; F; } & done; R; G",
	"f() { [[ $1 = go ]] || R; E; }; f go; f x & G", "f() { [[ $1 = go ]] || R; E; }; f go & f x; G",
	"{ E & } > refused; F", "for x in 1 2; do [[ $x = 1 ]] || R; E & done; F", "{ for x in 1 2; do [[ $x = 1 ]] || R; E & done; F; } & G", "{ { E; F; } & } > refused", "{ E & F; } & R; G", "( E & R; F ) & G",
	"for x in 1 2; do eval '[[ $x = 1 ]] || R; E'; done; F", "for x in 1 2; do eval '[[ $x = 1 ]] || R; E' & done; F",
	"for x in 1 2; do if [[ $x = 1 ]]; then E; else R; F; fi; done", "eval \"trap 'E' 0\"; R; F", "( trap 'E' 0; R ); F", "f() { trap 'E' 0; F; }; f; f & R", "for x in 1 2; do { trap 'E' 0; [[ $x = 2 ]] || R; F; } & done; G", "trap 'E; R; F' 0; G", `trap "E; [[ x = \"x\" ]]; R; F" 0; G`,
}

// unitRecorder keeps the text of every source unit the program reaches and the
// nodes its ledger is told of.
type unitRecorder struct {
	mu      sync.Mutex
	texts   map[string]string
	reached map[commandsurface.NodeID]bool
}

func newUnitRecorder(program string) *unitRecorder {
	return &unitRecorder{texts: map[string]string{"program": program}, reached: map[commandsurface.NodeID]bool{}}
}

func (r *unitRecorder) ReachNode(_ context.Context, node commandsurface.NodeID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reached[node] = true
	return nil
}

func (*unitRecorder) BeginExecution(context.Context, toolcontract.OperationInvocation, string) error {
	return nil
}

func (*unitRecorder) SettleExecution(context.Context, toolcontract.OperationInvocation, ChildRecord) error {
	return nil
}

func (r *unitRecorder) RegisterSourceUnit(_ context.Context, _ toolcontract.OperationInvocation, source CapturedSource, _ commandsurface.ProgramSnapshot) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.texts[source.Pin.SourceID] = string(source.Bytes)
	return nil
}

// TestUnstartedStatementsLeaveNoTrace holds over every joining form: what a
// program names as unstarted, neither it nor any of its jobs ever dispatches,
// however many of the jobs had ended and been joined when it was asked; and
// what a job names of itself, that job never dispatched. The ledger never calls
// a statement reached that the program names as unstarted.
func TestUnstartedStatementsLeaveNoTrace(t *testing.T) {
	t.Parallel()
	expand := strings.NewReplacer("R", "rm x", "E", "echo one", "F", "echo two", "G", "echo three")
	for _, form := range joiningForms {
		t.Run(form, func(t *testing.T) {
			t.Parallel()
			f := newEvalFixture(t)
			units := newUnitRecorder(expand.Replace(form))
			f.ports.Executions = units
			f.sources.files["unit.sh"] = expand.Replace("R; E")
			out, _ := f.run(t, t.Context(), units.texts["program"])
			if named := out.Starts.Unstarted(); out.Stop == nil && len(named) != 0 {
				t.Errorf("a program nothing stopped names %v", named)
			}
			// A job can start another, so the list grows as they run.
			var sentences [][]UnstartedStatement
			var ended int
			for {
				jobs := make([]JobStarts, len(f.jobs.runs))
				for i := range jobs {
					jobs[i] = JobStarts{Starts: f.jobs.starts[i], Joined: i < ended, Ended: i < ended}
				}
				sentences = append(sentences, out.Starts.Unstarted(jobs...))
				if ended == len(f.jobs.runs) {
					break
				}
				before := len(f.log.argv())
				_, _ = f.jobs.runs[ended](t.Context(), Streams{})
				wantNoTrace(t, units.texts, f.jobs.starts[ended].Unstarted(), f.log.argv()[before:])
				ended++
			}
			runs := append([]*StatementStarts{out.Starts}, f.jobs.starts...)
			for _, named := range sentences {
				wantNoTrace(t, units.texts, named, f.log.argv())
				for _, run := range runs {
					for key, left := range run.behind {
						if units.reached[key.node] && slices.Contains(named, left.UnstartedStatement) {
							t.Errorf("the ledger calls the unstarted %v reached", left)
						}
					}
				}
				seen := map[UnstartedStatement]bool{}
				for _, left := range named {
					if seen[left] {
						t.Errorf("names %v twice", left)
					}
					seen[left] = true
				}
			}
		})
	}
}

// TestADecidedTurnEndsTheProgramWithoutAFailure holds over every joining form: an
// operation that decides the turn stops the program where a refusal would, and
// the program still succeeded.
func TestADecidedTurnEndsTheProgramWithoutAFailure(t *testing.T) {
	t.Parallel()
	others := []string{"E", "echo one", "F", "echo two", "G", "echo three"}
	for _, form := range joiningForms {
		t.Run(form, func(t *testing.T) {
			t.Parallel()
			ends := func(operation string) (ProgramOutcome, []string, error) {
				f := newEvalFixture(t)
				expand := strings.NewReplacer(append([]string{"R", operation}, others...)...)
				units := newUnitRecorder(expand.Replace(form))
				f.ports.Executions = units
				f.sources.files["unit.sh"] = expand.Replace("R; E")
				out, err := f.run(t, t.Context(), units.texts["program"])
				left := []string{}
				for _, l := range out.Starts.Unstarted() {
					left = append(left, strings.ReplaceAll(units.texts[l.SourceUnitID][l.Span.StartByte:l.Span.EndByte], operation, "R"))
				}
				return out, left, err
			}
			refused, want, _ := ends("rm x")
			decided, got, err := ends("sqlite3 x")
			stoppedHere := refused.Stop != nil && refused.Stop.Result.Terminal == toolcontract.ProducerRefused && refused.Stop.Result.StopCode == policycode.ToolNotOffered
			if decided.TurnDecided != stoppedHere || !slices.Equal(got, want) {
				t.Fatalf("decided %v and left %q; a refusal there stops %v and leaves %q", decided.TurnDecided, got, stoppedHere, want)
			}
			if stoppedHere && (err != nil || decided.Stop != nil || decided.Status != 0) {
				t.Fatalf("the program failed: status %d, stop %+v, %v", decided.Status, decided.Stop, err)
			}
		})
	}
}

func wantNoTrace(t *testing.T, texts map[string]string, unstarted []UnstartedStatement, ran []string) {
	t.Helper()
	for _, left := range unstarted {
		source, known := texts[left.SourceUnitID]
		if !known {
			t.Fatalf("names a statement of the unknown unit %q", left.SourceUnitID)
		}
		text := source[left.Span.StartByte:left.Span.EndByte]
		for _, argv := range ran {
			if strings.Contains(text, argv) {
				t.Errorf("%q ran although %q is named as unstarted", argv, text)
			}
		}
	}
}

// TestUnstartedStatementsAreComplete covers which statements the outcome names.
func TestUnstartedStatementsAreComplete(t *testing.T) {
	t.Parallel()
	for source, want := range map[string][]string{
		"rm x; echo one; echo two":                                                                  {"echo one", "echo two"},
		"echo one && rm x || echo two; echo three":                                                  {"echo two", "echo three"},
		"if rm x; then echo one; else echo two; fi; echo three":                                     {"echo one", "echo two", "echo three"},
		"if true; then rm x; else echo one; fi; echo two":                                           {"echo two"},
		"if false; then echo a; echo b; elif rm x; then echo c; else echo d; fi":                    {"echo c", "echo d"},
		"for x in 1 2; do echo one; rm x; echo two; done":                                           {"echo two"},
		"f() { echo one; }; f; rm x; f":                                                             {"f"},
		"f() { rm x; echo one; }; f; echo two":                                                      {"echo one", "echo two"},
		"{ echo one; echo two; } > refused; echo three":                                             {"echo one", "echo two", "echo three"},
		"{ { x=1; echo $x; }; echo two; } > refused":                                                {"{ x=1; echo $x; }", "echo two"},
		"{ make; echo one; } > refused; echo two":                                                   {"make", "echo one", "echo two"},
		"{ echo $(echo one); echo two; } > refused":                                                 {"echo two"},
		"for x in 1 2; do echo $x; echo two; done > refused":                                        {"echo $x", "echo two"},
		"{ echo one > kept; } > refused; echo two":                                                  {"echo one > kept", "echo two"},
		"{ echo one 2> kept; } > refused; echo two":                                                 {"echo one 2> kept", "echo two"},
		"f() { echo one; }; { f; } > refused; echo two":                                             {"f", "echo two"},
		"f() { echo one; }; f; { f; } > refused; echo two":                                          {"f", "echo two"},
		"case a in b) echo one;; a) rm x; echo two;; esac; echo three":                              {"echo two", "echo three"},
		"case a in b|c) echo a; echo b;; d|$(rm x)) echo c;; *) echo d;; esac":                      {"echo c", "echo d"},
		"case a in b) echo one;; $(rm x)) echo two;; *) echo three;; esac; echo four":               {"echo two", "echo three", "echo four"},
		"echo one & rm x; echo two":                                                                 {"echo two"},
		"rm x":                                                                                      {},
		"trap 'echo one; echo two' 0; rm x":                                                         {"echo one", "echo two"},
		"trap 'echo one; rm x; echo two' 0; echo three":                                             {"echo two"},
		`trap "echo \"one\"; rm x; echo two" 0; echo three`:                                         {},
		"trap 'echo one' 0; rm x; echo two":                                                         {"echo two", "echo one"},
		"for x in 1 2; do if [[ $x = 1 ]] || rm x; then echo one; else echo two; fi; done":          {"echo two"},
		"for x in 1 2; do case $x$([[ $x = 1 ]] || rm x) in 1) echo one;; *) echo two;; esac; done": {"echo two"},
		"for x in 1 2; do eval '[[ $x = 1 ]] || rm x; echo one'; done; echo two":                    {"echo two"},
	} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			f := newEvalFixture(t)
			out, _ := f.run(t, t.Context(), source)
			if out.Stop == nil || out.Stop.Result.Terminal != toolcontract.ProducerRefused {
				t.Fatalf("the program was not refused: %+v", out.Stop)
			}
			got := []string{}
			for _, left := range out.Starts.Unstarted() {
				got = append(got, source[left.Span.StartByte:left.Span.EndByte])
			}
			if !slices.Equal(got, want) {
				t.Fatalf("named %q, want %q", got, want)
			}
		})
	}
}

// TestJobNamesItsOwnRest covers a background job: its end names what it left,
// and the program that started it does not unless it joined the job.
func TestJobNamesItsOwnRest(t *testing.T) {
	t.Parallel()
	for source, want := range map[string][]string{
		"run() { rm x; echo one; }; { run; echo two; } & echo three": {"echo one", "echo two"},
		"{ echo one & } > refused":                                   {"echo one"},
	} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			f := newEvalFixture(t)
			// A group's refused file stops the program too, once the job started.
			out, _ := f.run(t, t.Context(), source)
			_, _ = f.jobs.runs[0](t.Context(), Streams{})
			job := JobStarts{Starts: f.jobs.starts[0], Ended: true}
			if named := out.Starts.Unstarted(job); len(named) != 0 {
				t.Fatalf("the program names its job's rest: %v", named)
			}
			job.Joined = true
			for _, named := range [][]UnstartedStatement{job.Starts.Unstarted(), out.Starts.Unstarted(job)} {
				var got []string
				for _, left := range named {
					got = append(got, source[left.Span.StartByte:left.Span.EndByte])
				}
				if !slices.Equal(got, want) {
					t.Fatalf("named %q, want %q", got, want)
				}
			}
		})
	}
}

// TestRunningJobHidesOnlyWhatItCouldBegin covers a refused job the program
// joined while an earlier job still runs.
func TestRunningJobHidesOnlyWhatItCouldBegin(t *testing.T) {
	t.Parallel()
	for source, want := range map[string][]string{
		"echo three & { rm x; echo one; } &":                                        {"echo one"},
		"run() { rm x; echo one; }; echo three & { run; echo two; } &":              {"echo two"},
		"for x in 1 2; do { [[ $x = 1 ]] || rm x; echo one; } & done":               {},
		"for x in 1 2; do { trap 'echo one' 0; [[ $x = 1 ]] || rm x; pwd; } & done": {},
	} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			f := newEvalFixture(t)
			out, _ := f.run(t, t.Context(), source)
			_, _ = f.jobs.runs[1](t.Context(), Streams{})
			got := []string{}
			for _, left := range out.Starts.Unstarted(JobStarts{Starts: f.jobs.starts[0]}, JobStarts{Starts: f.jobs.starts[1], Joined: true, Ended: true}) {
				got = append(got, source[left.Span.StartByte:left.Span.EndByte])
			}
			if !slices.Equal(got, want) {
				t.Fatalf("named %q, want %q", got, want)
			}
		})
	}
}
