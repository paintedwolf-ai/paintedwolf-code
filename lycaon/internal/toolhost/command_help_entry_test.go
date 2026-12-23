//go:build darwin || linux

package toolhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Help reaches none of a command's declared effects, so every command that
// binds --help prints its catalog help, however many effect modes it has.
func TestEveryCommandPrintsItsCatalogHelp(t *testing.T) {
	env := newPipeSemanticsEnv(t)
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load the command catalog", err)
	multiMode := 0
	for _, spec := range catalog.Commands {
		if spec.ProgramSelector {
			continue
		}
		argv := commandprogram.Fields{}
		for _, word := range append(strings.Fields(spec.Name), "--help") {
			argv = append(argv, commandprogram.Field{Value: word})
		}
		if bound, err := (commandprogram.CatalogBinder{}).Bind(spec, argv); err != nil || !bound.Help {
			continue
		}
		if len(spec.Effects) > 1 {
			multiMode++
		}
		t.Run(spec.Name, func(t *testing.T) {
			out, err := env.Call(t, t.Context(), spec.Name+" --help")
			testutil.FailErr(t, "print help", err)
			if got := decodePipeOutcome(t, out); got.Status != 0 || got.Refusal != nil || !strings.HasPrefix(got.Stdout, spec.Name+"\n"+spec.Argv+"\n") {
				t.Fatalf("help = %+v", got)
			}
		})
	}
	if multiMode == 0 {
		t.Fatal("no multi-mode command binds help")
	}

	out, err := env.Call(t, t.Context(), "curl --help > help.txt")
	testutil.FailErr(t, "redirect help", err)
	written, readErr := os.ReadFile(filepath.Join(env.Dir, "help.txt"))
	testutil.FailErr(t, "read redirected help", readErr)
	if got := decodePipeOutcome(t, out); got.Status != 0 || !strings.HasPrefix(string(written), "curl\n") {
		t.Fatalf("redirected help = %+v, file %q", got, written)
	}
}
