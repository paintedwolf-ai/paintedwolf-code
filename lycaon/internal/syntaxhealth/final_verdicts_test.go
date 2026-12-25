package syntaxhealth

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/tsparse"
)

func TestAVerdictIsKeptForItsNameAndContents(t *testing.T) {
	verdicts := newFinalVerdicts(10)
	parsed := 0
	ask := func(name, src string) Report {
		return verdicts.report(name, []byte(src), func() Report {
			parsed++
			return Analyze(t.Context(), "", name, []byte(src), tsparse.Validation)
		})
	}
	for _, c := range []struct {
		name, src string
		status    Status
		parsed    int
	}{
		{"a.go", "package a\n", StatusClean, 1},
		{"other/a.go", "package a\n", StatusClean, 1},
		{"a.py", "package a\n", StatusBroken, 2},
		{"a.go", "package a\nfunc (", StatusBroken, 3},
		{"a.go", "package a\nfunc (", StatusBroken, 3},
		{"a.go", "package a\n", StatusClean, 3},
	} {
		if got := ask(c.name, c.src); got.Status != c.status || parsed != c.parsed {
			t.Errorf("%s with %q is %s after %d parses, want %s after %d", c.name, c.src, got.Status, parsed, c.status, c.parsed)
		}
	}
	first := ask("a.go", "package a\nfunc (")
	want := cloneReport(first)
	first.Diagnostics[0].Snippet = "changed by a caller"
	if got := ask("a.go", "package a\nfunc ("); !reflect.DeepEqual(got, want) {
		t.Errorf("a caller changed the kept verdict to %+v", got)
	}
}

func TestAParseThatDidNotFinishIsNotKept(t *testing.T) {
	src := []byte("package kept\n\nfunc onlyHere() {}\n")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if got := EvaluateFinal(canceled, "a.go", src); got.Transition != TransitionParseIncomplete {
		t.Fatalf("canceled: %+v", got)
	}
	if got := EvaluateFinal(t.Context(), "a.go", src); got.Transition != TransitionAllowed {
		t.Fatalf("after the canceled one: %+v", got)
	}
	if got := EvaluateFinal(canceled, "a.go", src); got.Transition != TransitionParseIncomplete {
		t.Fatalf("canceled with a verdict known: %+v", got)
	}
}

func TestVerdictsLeastRecentlyAskedForGoFirst(t *testing.T) {
	verdicts := newFinalVerdicts(2)
	parsed := map[string]int{}
	for _, name := range []string{"a", "b", "a", "c", "a", "b"} {
		verdicts.report(name, nil, func() Report { parsed[name]++; return Report{Status: StatusClean} })
	}
	if got := fmt.Sprint(parsed); got != "map[a:1 b:2 c:1]" || len(verdicts.known) != 2 || verdicts.used.Len() != 2 {
		t.Fatalf("parsed %s and kept %d, %d", got, len(verdicts.known), verdicts.used.Len())
	}
}
