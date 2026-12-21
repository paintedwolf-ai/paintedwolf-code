package oarproducers

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/internal/toolreach"
)

// An indirect call through a production predicate must report the calling
// package and line, even when the test binary omits the checkout path.
func TestIndirectProducerIdentities(t *testing.T) {
	root := testpath.ModuleRoot()
	facts := []string{"paintedwolf.command_operation_reachable", "paintedwolf.admitted_command_forms"}
	observe := func(string) bool {
		_, file, line, ok := runtime.Caller(1)
		if !ok {
			t.Fatal("missing predicate caller")
		}
		var want []string
		for _, fact := range facts {
			want = append(want, fmt.Sprintf("%s@internal/toolreach/%s:%d#indirect_function_value_call", fact, filepath.Base(file), line))
		}
		if got := ObserveIndirectProducerCall(root, facts...); !slices.Equal(got, want) {
			t.Fatalf("producer identities %v, want %v", got, want)
		}
		return true
	}
	request := toolreach.Offered([]string{toolreach.ProgramTool}).WithPrograms(observe)
	if !request.Program("read") || !toolreach.TableFromPrograms(observe).Program("read") {
		t.Fatal("expected both program predicates to admit read")
	}
	if got := ObserveIndirectProducerCall(root, facts...); len(got) != 0 {
		t.Fatalf("test-only stack attributed producers %v", got)
	}
}
