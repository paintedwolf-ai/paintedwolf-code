//go:build darwin || linux

package toolhost

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Every program that uses the yq library can stand on either side of a pipe:
// none holds the library while it waits for its neighbor.
func TestQueryProgramsReadFromOneAnother(t *testing.T) {
	f := newPerfFixture(t, nil)
	programs := []string{"yq .", "yq ea .", "jq --yaml-input .", "yq -o json ."}
	for _, producer := range programs {
		for _, consumer := range programs {
			program := "printf 'a: 1\\n---\\na: 2\\n' | " + producer + " | " + consumer + " | grep -c a"
			t.Run(producer+" | "+consumer, func(t *testing.T) {
				out, err := f.Call(t, t.Context(), program)
				testutil.FailErr(t, program, err)
				if outcome := decodeProgramOutcome(t, out); outcome.Refusal != nil {
					t.Fatalf("%s was refused: %+v", program, outcome.Refusal)
				}
			})
		}
	}
}
