package query

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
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

// A document is bounded by the values it holds, not only by its text, and its
// aliases by what they name.
func TestStructuredInputIsBoundedByItsValues(t *testing.T) {
	aliases := "a0: &a0 [x, x]\n"
	for i := range 40 {
		aliases += fmt.Sprintf("a%d: &a%d [*a%d, *a%d]\n", i+1, i+1, i, i)
	}
	dense := "[" + strings.Repeat("1,", 4<<20) + "1]"
	for name, input := range map[string]string{"values": dense, "aliases": aliases} {
		for _, args := range [][]string{
			{"yq", "-o", "json", "."},
			{"yq", "explode(.)"},
			{"yq", "-o", "props", "."},
			{"jq", "--yaml-input", "length"},
		} {
			t.Run(name+" "+strings.Join(args, " "), func(t *testing.T) {
				h := newHarness(t, nil)
				memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20})
				testutil.FailErr(t, "account for the command", err)
				h.owners.Revisions.Memory = memory
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				result := h.exec(input, args...)
				runtime.ReadMemStats(&after)
				if result.err == nil && result.stdout != "" {
					t.Errorf("succeeded with %d bytes of output", len(result.stdout))
				}
				if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 2<<30 {
					t.Errorf("allocated %d bytes for an input of %d", allocated, len(input))
				}
			})
		}
	}
}

func TestLongDocumentsAreRead(t *testing.T) {
	var document strings.Builder
	for i := range 25_000 {
		fmt.Fprintf(&document, "path%d:\n  summary: \"One, two: three\"\n  tags: [a, b]\n  count: %d\n", i, i)
	}
	for _, args := range [][]string{{"yq", "length"}, {"jq", "--yaml-input", "length"}} {
		h := newHarness(t, nil)
		h.exec(document.String(), args...).expect(t, strings.Join(args, " "), "25000\n", 0)
	}
}
