package query

import (
	"errors"
	"fmt"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// An expression that asks for more than the command may hold is refused by the
// command's own account, before it holds it, and leaves nothing reserved.
func TestQueriesAreRefusedByTheCommandsMemory(t *testing.T) {
	const working = 8 << 20
	doubled := ". + ."
	for _, args := range [][]string{
		{"jq", "-n", `"x" * 2000000000`},
		{"jq", "-n", `.[500000000] = 1`},
		{"jq", "-n", `[range(1000000000)]`},
		{"jq", "-n", `reduce range(60) as $i ([1]; [., .]) | debug`},
		{"yq", "-n", `[1] | .[500000000]`},
		{"yq", "-n", `[1] | .[500000000] = 2`},
		{"yq", "-n", `"x" * 10000000`},
		{"yq", "-n", `["x" * 1000000, 1, 1, 1] | join("y" * 4000000)`},
		{"yq", "-n", `"x" * 3000 | sub("", "y" * 3000)`},
		{"yq", "-n", `"[" + ("1," * 1000000) + "1]" | from_json`},
		{"yq", "-n", `"x" * 1000000 | split("")`},
		{"yq", "-n", fmt.Sprintf(`"x" * 1000000 | %s | %[1]s | %[1]s | %[1]s | %[1]s`, doubled)},
		{"yq", "-n", `[1, 2] | ([.[], .[]] | [.[], .[]] | [.[], .[]] | [.[], .[]] | [.[], .[]] | [.[], .[]] | [.[], .[]] | [.[], .[]] | [.[], .[]] | [.[], .[]] | [.[], .[]] | [.[], .[]] | [.[], .[]] | [.[], .[]] | [.[], .[]] | [.[], .[]])`},
	} {
		t.Run(args[0]+" "+args[len(args)-1], func(t *testing.T) {
			h := newHarness(t, nil)
			memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: working, State: working})
			testutil.FailErr(t, "account for the command", err)
			h.owners.Revisions.Memory = memory
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			result := h.exec("", args...)
			runtime.ReadMemStats(&after)
			var refused *toolcontract.ProgramMemoryLimitError
			if !errors.As(result.err, &refused) {
				t.Errorf("ended with %v and %+v, want the command's memory limit", result.err, result)
			}
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 32*working {
				t.Errorf("allocated %d bytes with room for %d", allocated, working)
			}
			if held := memory.InUse(); held != (toolcontract.ProgramMemoryUsage{}) {
				t.Errorf("still holds %+v", held)
			}
		})
	}
}

// Copies that an expression has dropped do not count: far more passes through
// the account than fits in it.
func TestDroppedNodesFreeTheCommandsMemory(t *testing.T) {
	h := newHarness(t, nil)
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 32 << 20, State: 32 << 20})
	testutil.FailErr(t, "account for the command", err)
	h.owners.Revisions.Memory = memory
	expression := `("1," * 5000 | split(","))`
	for range 60 {
		expression += ` | map(. + "0")`
	}
	h.exec("", "yq", "-n", expression+" | length").expect(t, "sixty copies in turn", "5001\n", 0)
}
