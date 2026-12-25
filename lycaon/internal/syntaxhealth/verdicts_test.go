package syntaxhealth

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
)

// An edit, a landing and several looks ask about the same contents, one after the
// other or at once. Each is parsed once for its language, and all get its verdict.
func TestNoContentIsParsedTwice(t *testing.T) {
	const clean, broken = "package once\n\nfunc b() { return }\n", "package once\nfunc ("
	var mu sync.Mutex
	parses := map[string]int{}
	ctx := tsparse.WithParseObserver(t.Context(), func(lang *gotreesitter.Language, src []byte) {
		mu.Lock()
		defer mu.Unlock()
		parses[lang.Name+" "+string(src)]++
	})
	want := map[string]Report{}
	for _, name := range []string{"a.go", "a.py"} {
		for _, src := range []string{clean, broken} {
			want[name+src] = Analyze(t.Context(), "", name, []byte(src), tsparse.Validation)
		}
	}
	for range 2 {
		var asking sync.WaitGroup
		for range 4 {
			for _, name := range []string{"a.go", "a.py"} {
				for _, src := range []string{clean, broken} {
					asking.Go(func() {
						edit, final := Evaluate(ctx, name, nil, false, []byte(src)).After, EvaluateFinal(ctx, "other/"+name, []byte(src)).After
						if !reflect.DeepEqual(edit, want[name+src]) || !reflect.DeepEqual(final, want[name+src]) {
							t.Errorf("%s with %q: edit %+v, landing %+v, want %+v", name, src, edit, final, want[name+src])
						}
						for i := range final.Diagnostics {
							final.Diagnostics[i].Snippet = "changed by a caller"
						}
					})
				}
			}
		}
		asking.Wait()
	}
	if len(parses) != len(want) {
		t.Errorf("parsed %d contents, want %d", len(parses), len(want))
	}
	for content, times := range parses {
		if times != 1 {
			t.Errorf("parsed %q %d times", content, times)
		}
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
	for _, status := range []Status{StatusIncomplete, StatusFailed} {
		kept, parsed := newVerdicts(2), 0
		for range 2 {
			kept.report(t.Context(), verdictKey{language: "go"}, func() Report { parsed++; return Report{Status: status} })
		}
		if parsed != 2 {
			t.Errorf("a parse that ended as %s was asked for %d times, want 2", status, parsed)
		}
	}
}

func TestVerdictsLeastRecentlyAskedForGoFirst(t *testing.T) {
	kept := newVerdicts(2)
	parsed := map[string]int{}
	for _, name := range []string{"a", "b", "a", "c", "a", "b"} {
		kept.report(t.Context(), verdictKey{language: name}, func() Report { parsed[name]++; return Report{Status: StatusClean} })
	}
	if got := fmt.Sprint(parsed); got != "map[a:1 b:2 c:1]" || len(kept.known) != 2 || kept.used.Len() != 2 {
		t.Fatalf("parsed %s and kept %d, %d", got, len(kept.known), kept.used.Len())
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
