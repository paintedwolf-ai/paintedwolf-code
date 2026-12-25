package commandprogram

import (
	"slices"
	"strings"
	"testing"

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
	"echo \"$(R; E)\"; F", "cat <(R; E); F", "time R; E", "eval 'R; E'; F", ". unit.sh; F",
	"trap E EXIT; R; F", "R > out; E", "{ E; F; } > refused; G", "( E ) > refused || F",
}

// TestUnstartedStatementsLeaveNoTrace holds over every joining form: what the
// outcome names was never dispatched, by the program or by its jobs.
func TestUnstartedStatementsLeaveNoTrace(t *testing.T) {
	t.Parallel()
	expand := strings.NewReplacer("R", "rm x", "E", "echo one", "F", "echo two", "G", "echo three")
	for _, form := range joiningForms {
		t.Run(form, func(t *testing.T) {
			t.Parallel()
			f := newEvalFixture(t)
			f.sources.files["unit.sh"] = expand.Replace("R; E")
			source := expand.Replace(form)
			out, _ := f.run(t, t.Context(), source)
			f.runJobs(t)
			dispatched := map[string]bool{}
			for _, argv := range f.log.argv() {
				dispatched[argv] = true
			}
			if out.Stop == nil {
				if len(out.Unstarted) != 0 {
					t.Fatalf("a program nothing stopped names %v", out.Unstarted)
				}
				return
			}
			named := make([]string, 0, len(out.Unstarted))
			for _, left := range out.Unstarted {
				if left.SourceUnitID != "program" {
					continue
				}
				named = append(named, source[left.Span.StartByte:left.Span.EndByte])
			}
			for _, statement := range []string{"echo one", "echo two", "echo three"} {
				holds := func(text string) bool { return strings.Contains(text, statement) }
				if slices.ContainsFunc(named, holds) && dispatched[statement] {
					t.Errorf("%q ran although the outcome names %q", statement, named)
				}
			}
		})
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

// runJobs runs the started background jobs to their end after the program's.
// A job may itself be refused.
func (f *evalFixture) runJobs(t *testing.T) {
	t.Helper()
	for _, run := range f.jobs.runs {
		_, _ = run(t.Context(), Streams{})
	}
}
