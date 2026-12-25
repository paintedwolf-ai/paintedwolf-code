package commandprogram

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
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
}

// TestUnstartedStatementsLeaveNoTrace holds over every joining form: what a
// run names as unstarted, that run never dispatched. The program is one run
// and each of its background jobs another.
func TestUnstartedStatementsLeaveNoTrace(t *testing.T) {
	t.Parallel()
	expand := strings.NewReplacer("R", "rm x", "E", "echo one", "F", "echo two", "G", "echo three")
	for _, form := range joiningForms {
		t.Run(form, func(t *testing.T) {
			t.Parallel()
			f := newEvalFixture(t)
			sources := map[string]string{"program": expand.Replace(form), "unit.sh": expand.Replace("R; E")}
			f.sources.files["unit.sh"] = sources["unit.sh"]
			out, _ := f.run(t, t.Context(), sources["program"])
			if out.Stop == nil && len(out.Unstarted) != 0 {
				t.Errorf("a program nothing stopped names %v", out.Unstarted)
			}
			ran := f.log.argv()
			wantNoTrace(t, sources, out.Unstarted, ran)
			for _, run := range f.jobs.runs {
				before := len(f.log.argv())
				_, err := run(t.Context(), Streams{})
				var stopped *StoppedJobError
				if errors.As(err, &stopped) {
					wantNoTrace(t, sources, stopped.Unstarted, f.log.argv()[before:])
				}
			}
		})
	}
}

func wantNoTrace(t *testing.T, sources map[string]string, unstarted []UnstartedStatement, ran []string) {
	t.Helper()
	for _, left := range unstarted {
		source, known := sources[left.SourceUnitID]
		if !known {
			continue
		}
		text := source[left.Span.StartByte:left.Span.EndByte]
		for _, argv := range ran {
			if strings.Contains(text, argv) {
				t.Errorf("%q ran although the run names %q as unstarted", argv, text)
			}
		}
	}
}

// TestUnstartedStatementsAreComplete covers which statements the outcome names.
func TestUnstartedStatementsAreComplete(t *testing.T) {
	t.Parallel()
	for source, want := range map[string][]string{
		"rm x; echo one; echo two":                                     {"echo one", "echo two"},
		"echo one && rm x || echo two; echo three":                     {"echo two", "echo three"},
		"if rm x; then echo one; else echo two; fi; echo three":        {"echo one", "echo two", "echo three"},
		"if true; then rm x; else echo one; fi; echo two":              {"echo two"},
		"for x in 1 2; do echo one; rm x; echo two; done":              {"echo two"},
		"f() { echo one; }; f; rm x; f":                                {"f"},
		"f() { rm x; echo one; }; f; echo two":                         {"echo one", "echo two"},
		"{ echo one; echo two; } > refused; echo three":                {"echo one", "echo two", "echo three"},
		"{ { x=1; echo $x; }; echo two; } > refused":                   {"x=1", "echo $x", "echo two"},
		"{ echo one > kept; } > refused; echo two":                     {"echo one > kept", "echo two"},
		"{ echo one 2> kept; } > refused; echo two":                    {"echo one 2> kept", "echo two"},
		"f() { echo one; }; { f; } > refused; echo two":                {"echo one", "echo two"},
		"f() { echo one; }; f; { f; } > refused; echo two":             {"echo two"},
		"case a in b) echo one;; a) rm x; echo two;; esac; echo three": {"echo two", "echo three"},
		"echo one & rm x; echo two":                                    {"echo two"},
		"rm x":                                                         {},
	} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			f := newEvalFixture(t)
			out, _ := f.run(t, t.Context(), source)
			if out.Stop == nil || out.Stop.Result.Terminal != toolcontract.ProducerRefused {
				t.Fatalf("the program was not refused: %+v", out.Stop)
			}
			got := []string{}
			for _, left := range out.Unstarted {
				got = append(got, source[left.Span.StartByte:left.Span.EndByte])
			}
			if !slices.Equal(got, want) {
				t.Fatalf("named %q, want %q", got, want)
			}
		})
	}
}

// TestJobNamesItsOwnRest covers a background job: its end names what it left,
// and the program that started it does not.
func TestJobNamesItsOwnRest(t *testing.T) {
	t.Parallel()
	f := newEvalFixture(t)
	source := "run() { rm x; echo one; }; { run; echo two; } & echo three"
	out, err := f.run(t, t.Context(), source)
	testutil.FailErr(t, "run the program", err)
	if len(out.Unstarted) != 0 {
		t.Fatalf("the program names its job's rest: %v", out.Unstarted)
	}
	_, err = f.jobs.runs[0](t.Context(), Streams{})
	var stopped *StoppedJobError
	if !errors.As(err, &stopped) {
		t.Fatalf("the job's end names nothing: %v", err)
	}
	var got []string
	for _, left := range stopped.Unstarted {
		got = append(got, source[left.Span.StartByte:left.Span.EndByte])
	}
	if want := []string{"echo one", "echo two"}; !slices.Equal(got, want) {
		t.Fatalf("named %q, want %q", got, want)
	}
}
