package invocation

import (
	"testing"

	"github.com/google/uuid"
)

// Every reference a producer builds satisfies the grammar consumers check,
// and nothing outside the grammar does.
func TestOutputReferencesFollowTheirGrammar(t *testing.T) {
	id := uuid.NewString()
	for _, ref := range []string{
		ProgramOutputReference(id, "stdout"),
		ProgramOutputReference(id, "stderr"),
		ProgramSourceReference(id),
		ProgressReference(id),
		ExecutionOutputReference(id, "stdout"),
		deliveryWindowReference(id, "stderr"),
		executionTransportReference(id),
		operationInputReference(id),
	} {
		if !IsOutputReference(ref) {
			t.Errorf("producer reference %q fails the output reference grammar", ref)
		}
	}
	for _, ref := range []string{
		"", "output:", "output:program::stdout", "output:program:" + id + ":", "output:program:a b:stdout",
		"tool-output/" + id + ".txt", "artifact:" + id, "program:" + id,
	} {
		if IsOutputReference(ref) {
			t.Errorf("%q passes the output reference grammar", ref)
		}
	}
}
