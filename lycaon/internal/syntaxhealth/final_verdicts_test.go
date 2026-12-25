package syntaxhealth

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/tsparse"
)

func TestAVerdictIsKeptForItsNameAndContents(t *testing.T) {
	verdicts := newFinalVerdicts(10)
	parsed := 0
	const clean, broken = "package a\n\nfunc b() { return }\n", "package a\nfunc ("
	fresh := func(name, src string) Report { return Analyze(t.Context(), "", name, []byte(src), tsparse.Validation) }
	ask := func(name, src string) Report {
		return verdicts.report(name, []byte(src), func() Report { parsed++; return fresh(name, src) })
	}
	for _, c := range []struct {
		name, src string
		parsed    int
	}{
		{"a.go", clean, 1}, {"other/a.go", clean, 1}, {"a.py", clean, 2}, {"a.go", broken, 3}, {"a.go", broken, 3}, {"a.go", clean, 3},
	} {
		if got, want := ask(c.name, c.src), fresh(c.name, c.src); !reflect.DeepEqual(got, want) || parsed != c.parsed {
			t.Errorf("%s with %q is %+v after %d parses, want %+v after %d", c.name, c.src, got, parsed, want, c.parsed)
		}
	}
	first := ask("a.go", broken)
	want := cloneReport(first)
	first.Diagnostics[0].Snippet = "changed by a caller"
	if got := ask("a.go", broken); !reflect.DeepEqual(got, want) {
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

// Results are looked at for many chats at once, and their parses share the processors.
func TestAFinalParseWaitsForAFreeProcessor(t *testing.T) {
	src := []byte("package waits\n\nfunc onlyThere() {}\n")
	synctest.Test(t, func(t *testing.T) {
		broker, cpu := backgroundwork.Process(), backgroundwork.ResourceCPU
		release, err := broker.Acquire(t.Context(), backgroundwork.Request{
			Resources: []backgroundwork.Resource{cpu},
			Units:     map[backgroundwork.Resource]int{cpu: int(broker.Capacity()[string(cpu)])},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		done := make(chan Change, 1)
		go func() { done <- EvaluateFinal(t.Context(), "a.go", src) }()
		synctest.Wait()
		if len(done) != 0 {
			t.Error("a file was parsed while every processor was taken")
		}
		release()
		if got := <-done; got.Transition != TransitionAllowed {
			t.Errorf("with a free processor: %+v", got)
		}
	})
}
