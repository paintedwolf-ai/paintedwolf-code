package commands

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func pythonTemplate(code string) pathTemplate {
	return pathTemplate{covers: code, tool: "python", args: map[string]any{"code": code}}
}

// A walk of the python tool passes over covered files as a search does.
func TestPortablePythonFromAboveLeavesCoveredFilesOut(t *testing.T) {
	requirePythonRuntime(t, newProgramHost(t).h.Commands.PortablePython())
	searchesLeaveCoveredFilesOut(t, nil, []pathTemplate{
		pythonTemplate(`import os; print([(f, open(os.path.join(d, f)).read()) for d, _, fs in os.walk('{d}') for f in fs])`),
		pythonTemplate(`import glob; print(glob.glob('{d}/**/*.go', recursive=True))`),
	})
}

// A program that opens a covered file asks at that file, once however often it
// opens it. A declined card and a deny rule end the program.
func TestPortablePythonAsksAtTheCoveredFileItOpens(t *testing.T) {
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	requirePythonRuntime(t, host.h.Commands.PortablePython())
	const twice = "open('{f}').read(); print(open('{f}').read())"
	calls := []coveredCall{
		{pathTemplate: pythonTemplate(twice)},
		{pathTemplate: folderCommand("cat > test_read.py <<'EOF'\ndef test_read():\n    " + twice + "\nEOF\npytest -q -s test_read.py")},
	}
	for _, answer := range []struct {
		name, effect string
		decide       func(*testing.T, *commandProgramSession, wire.CheckpointEvent)
		cards        int
		code         policycode.Code
	}{
		{name: "approved", effect: "ask", decide: approveCard, cards: 1},
		{name: "declined", effect: "ask", decide: declineCard, cards: 1, code: policycode.ApprovalDenied},
		{name: "denied", effect: "deny", decide: approveCard, code: policycode.ApprovalRuleDenied},
	} {
		for _, call := range calls {
			t.Run(answer.name+"/"+call.tool, func(t *testing.T) {
				s, changed, delivered, cards := call.run(t, host, template, coveredPlaces[0], answer.effect, answer.decide)
				result := resultText(t, s, "witness-1")
				if delivered != answer.code.IsZero() || len(changed) > 0 || cards != answer.cards {
					t.Errorf("delivered = %v, changed = %v, approvals = %d:\n%s", delivered, changed, cards, result)
				}
				if !answer.code.IsZero() && !strings.Contains(result, answer.code.String()) {
					t.Errorf("does not say %s:\n%s", answer.code, result)
				}
			})
		}
	}
}
