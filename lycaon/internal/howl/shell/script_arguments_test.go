package shell

import (
	"errors"
	"strings"
	"testing"
)

func TestScriptArgumentsKeepBinaryValuesSeparateFromText(t *testing.T) {
	for _, bad := range []string{"SELECT '\xff'", ".parameter set :key '\xfe'"} {
		h := fixtureHost(t)
		var out strings.Builder
		result, err := Run(t.Context(), Invocation{
			Args:   []string{mainPath, ".mode list", "SELECT hex(x'ff');", bad, "SELECT 2;"},
			Broker: h, Budget: h, Stdout: &out,
		})
		var stop *StatementError
		if !errors.As(err, &stop) || Kind(err) != Syntax || stop.At.Line != 3 || out.String() != "FF\n" {
			t.Fatalf("argument %q: stop %+v, error %v, output %q", bad, stop, err, out.String())
		}
		if len(result.Statements) != 1 || result.Statements[0].Index != 2 || stop.Index != result.Statements[0].Index+1 {
			t.Fatalf("completed statements %+v, stopped at %d", result.Statements, stop.Index)
		}
	}
}
