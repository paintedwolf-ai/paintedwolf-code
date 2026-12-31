package commandprogram

import (
	"context"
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
	secret := func(f *evalFixture) {
		f.ports.SecretBindings = map[string]string{"TOKEN": secretmatch.ReferenceToken("01234567-89ab-cdef-0123-456789abcdef")}
	}
	storeDown := func(f *evalFixture) {
		f.ports.SecretBindingLoader = func() (map[string]string, error) { return nil, errors.New("secret store unavailable") }
	}
	unresolvable := func(f *evalFixture) {
		f.ports.DocumentUnresolvable = func(text string) bool { return strings.Contains(text, "managed-reference") }
	}
	noPublication := func(f *evalFixture) { f.log.bindings.Publication = nil }
	credentialSlot := func(f *evalFixture) {
		f.ports.CredentialEnvKey = func(name string) bool { return name == "GH_TOKEN" }
	}
	for _, tc := range []struct {
		name    string
		program string
		setup   func(*evalFixture)
		code    policycode.Code
	}{
		{"read into an invalid name", "read 1bad < input.txt", nil, policycode.CommandOperandInvalid},
		{"attached value for a delimited option", "zip -r out.zip dir --exclude=a", nil, policycode.CommandOperandInvalid},
		{"unsupported ps option", "ps -z", nil, policycode.CommandOptionUnsupported},
		{"sourced unit beyond its byte bound", "source -- ./big.sh", nil, policycode.CommandLimitExceeded},
		{"eval body needing an absent publication", "eval 'echo b > out'", noPublication, policycode.CommandSyntaxUnsupported},
		{"sourced body needing an absent publication", "source -- ./write.sh", noPublication, policycode.CommandSyntaxUnsupported},
		{"reference in a here-string", "cat <<< managed-reference", unresolvable, policycode.SecretReferenceOutsideSink},
		{"reference in a redirect target", "echo a > managed-reference", unresolvable, policycode.SecretReferenceOutsideSink},
		{"reference read from a here-string", "read x <<< managed-reference", unresolvable, policycode.SecretValueOpaque},
		{"secret in arithmetic", "echo $((TOKEN + 1))", secret, policycode.SecretValueOpaque},
		{"secret as a subscript", "a=(x y); echo ${a[TOKEN]}", secret, policycode.SecretValueOpaque},
		{"secret as an assignment subscript", "a[TOKEN]=x", secret, policycode.SecretValueOpaque},
		{"length of a secret", "echo ${#TOKEN}", secret, policycode.SecretValueOpaque},
		{"export while the secret store is unavailable", "export UNBOUND", storeDown, policycode.SecretStoreUnavailable},
		{"unset variable in a credential slot", "GH_TOKEN=$MISSING echo hi", credentialSlot, policycode.SecretVariableUnset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvalFixture(t)
			f.sources.files["./big.sh"] = oversized
			f.sources.files["./write.sh"] = "echo b > out\n"
			if tc.setup != nil {
				tc.setup(f)
			}
			var reported []policycode.Code
			f.ports.Refusals = func(_ context.Context, _ io.Writer, report RefusalReport) { reported = append(reported, report.Code) }
			_, err := f.run(t, t.Context(), tc.program)
			var refusal *EvaluationRefusal
			stopped := errors.As(err, &refusal) && refusal.Code == tc.code
			if !stopped && (len(reported) != 1 || reported[0] != tc.code) {
				t.Fatalf("err %v reported %v, want %v", err, reported, tc.code)
			}
		})
	}
}
