package toolhost

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// An option without its value is refused with the words of the parser that read
// it, on standard error and in the refusal, for every program of the catalog.
func TestOptionErrorsCarryTheParsersWords(t *testing.T) {
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load the command catalog", err)
	env := newPipeSemanticsEnv(t)
	checked := 0
	for _, spec := range catalog.Commands {
		for _, form := range spec.Forms {
			if form.Arity <= 0 || form.Scope != "" {
				continue
			}
			words := append(strings.Fields(spec.Name), form.Spellings[0])
			fields := make(commandprogram.Fields, len(words))
			for i, word := range words {
				fields[i].Value = word
			}
			var argvErr *commandprogram.ArgvError
			if _, err := (commandprogram.CatalogBinder{}).Bind(spec, fields); !errors.As(err, &argvErr) || argvErr.Code != policycode.CommandOperandInvalid {
				continue
			}
			checked++
			program := strings.Join(words, " ")
			out, err := env.Call(t, t.Context(), program)
			res := decodePipeOutcome(t, out)
			if res.Refusal == nil && res.Status != 0 && strings.Contains(res.Stderr, form.Spellings[0]) {
				// The program reports the error itself, as sqlite3 does.
				break
			}
			if res.Refusal == nil || res.Refusal.Code != argvErr.Code.String() || !strings.Contains(res.Refusal.Feedback, argvErr.Expected) || !strings.Contains(res.Stderr, argvErr.Expected) {
				t.Errorf("%s = %s (%v), want a refusal saying %q", program, out, err, argvErr.Expected)
			}
			break
		}
	}
	if checked == 0 {
		t.Fatal("no program of the catalog refused an option without its value")
	}
}
