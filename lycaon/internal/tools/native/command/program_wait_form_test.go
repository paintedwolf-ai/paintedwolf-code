package command_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// A reader that may not wait for the host is refused however the words of the
// wait were written, and still waits for its own jobs.
func TestTheRightToWaitFollowsTheFormThatRuns(t *testing.T) {
	effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "compile effects", err)
	options := programtest.Options{Effects: effects, Natives: func(string) map[string]command.NativeOperation {
		return map[string]command.NativeOperation{"echo": echoLineOperation()}
	}}
	for _, program := range []string{
		`wait "SELECT 1 AS n"`,
		`q="SELECT 1 AS n"; wait "$q"`,
		`hold() { wait "$@"; }; hold "SELECT 1 AS n"`,
		`w=wait; $w "SELECT 1 AS n"`,
		`q="SELECT 1 AS n"; eval 'wait "$q"'`,
	} {
		f := programtest.New(t, options)
		out, err := f.Call(t, t.Context(), program+"; echo after")
		text := out
		if err != nil {
			text += err.Error()
		}
		if !strings.Contains(text, policycode.CommandEffectNotAllowed.String()) || strings.Contains(text, `after\n`) {
			t.Errorf("%s: %s", program, text)
		}
	}
	f := programtest.New(t, options)
	out, err := f.Call(t, t.Context(), `true & job=$!; wait "$job"; echo "ended $?"`)
	if err != nil || !strings.Contains(out, "ended 0") {
		t.Fatalf("a wait for the program's own job: %s %v", out, err)
	}
}
