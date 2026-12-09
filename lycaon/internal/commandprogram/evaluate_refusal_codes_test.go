package commandprogram

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

// Each refused program form reaches its caller with the code that names the
// refusal, whether it stops the program or is reported for one command.
func TestEvaluateRefusalsCarryTheirCode(t *testing.T) {
	oversized := "echo " + strings.Repeat("a", int(commandsurface.SyntaxUnitByteLimit(true))) + "\n"
	secret := func(p *EvaluationPorts) {
		p.SecretBindings = map[string]string{"TOKEN": secretmatch.ReferenceToken("fixture")}
	}
	storeDown := func(p *EvaluationPorts) {
		p.SecretBindingLoader = func() (map[string]string, error) { return nil, errors.New("secret store unavailable") }
	}
	noPublication := func(p *EvaluationPorts) { p.Publication = nil }
	credentialSlot := func(p *EvaluationPorts) {
		p.CredentialEnvKey = func(name string) bool { return name == "GH_TOKEN" }
	}
	for _, tc := range []struct {
		name    string
		program string
		setup   func(*EvaluationPorts)
		code    policycode.Code
	}{
		{"read into an invalid name", "read 1bad < input.txt", nil, policycode.CommandOperandInvalid},
		{"assignment to PIPESTATUS", "PIPESTATUS=1", nil, policycode.CommandSyntaxUnsupported},
		{"comma in an arithmetic expansion", "echo $((1, 2))", nil, policycode.CommandSyntaxUnsupported},
		{"increment in an arithmetic expansion", "x=1; echo $((x++))", nil, policycode.CommandSyntaxUnsupported},
		{"compound assignment in an arithmetic expansion", "x=1; echo $((x += 1))", nil, policycode.CommandSyntaxUnsupported},
		{"unsupported ps option", "ps -z", nil, policycode.CommandOptionUnsupported},
		{"sourced unit beyond its byte bound", "source -- ./big.sh", nil, policycode.CommandLimitExceeded},
		{"eval body needing an absent publication", "eval 'echo b > out'", noPublication, policycode.CommandSyntaxUnsupported},
		{"sourced body needing an absent publication", "source -- ./write.sh", noPublication, policycode.CommandSyntaxUnsupported},
		{"secret in arithmetic", "echo $((TOKEN + 1))", secret, policycode.SecretValueOpaque},
		{"secret as a subscript", "a=(x y); echo ${a[TOKEN]}", secret, policycode.SecretValueOpaque},
		{"export while the secret store is unavailable", "export UNBOUND", storeDown, policycode.SecretStoreUnavailable},
		{"unset variable in a credential slot", "GH_TOKEN=$MISSING echo hi", credentialSlot, policycode.SecretVariableUnset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvalFixture(t)
			f.sources.files["./big.sh"] = oversized
			f.sources.files["./write.sh"] = "echo b > out\n"
			if tc.setup != nil {
				tc.setup(&f.ports)
			}
			var reported []policycode.Code
			f.ports.Refusals = func(_ io.Writer, report RefusalReport) { reported = append(reported, report.Code) }
			_, err := f.run(t, t.Context(), tc.program)
			var refusal *EvaluationRefusal
			stopped := errors.As(err, &refusal) && refusal.Code == tc.code
			if !stopped && (len(reported) != 1 || reported[0] != tc.code) {
				t.Fatalf("err %v reported %v, want %v", err, reported, tc.code)
			}
		})
	}
}
