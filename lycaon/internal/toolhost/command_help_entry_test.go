//go:build darwin || linux

package toolhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Help reaches none of a command's declared effects, so a command with several
// effect modes prints its catalog help without selecting one of them.
func TestMultiModeCommandsPrintTheirCatalogHelp(t *testing.T) {
	env := newPipeSemanticsEnv(t)
	ownerTools := pipeSemanticsOwnerTools(env.Fixture)
	ownerTools.http = httpaction.Deps{Boundary: env.Runtime.Boundary}
	owners, err := ownerTools.compose(env.Recorder)
	testutil.FailErr(t, "compose program owners", err)
	env.Runtime.Owners = owners
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load the command catalog", err)
	for _, spec := range catalog.Commands {
		if len(spec.Effects) < 2 {
			continue
		}
		t.Run(spec.Name, func(t *testing.T) {
			out, err := env.Call(t, t.Context(), spec.Name+" --help")
			testutil.FailErr(t, "print help", err)
			if got := decodePipeOutcome(t, out); got.Status != 0 || got.Refusal != nil || !strings.HasPrefix(got.Stdout, spec.Name+"\n"+spec.Argv+"\n") {
				t.Fatalf("help = %+v", got)
			}
		})
	}

	// The redirection's own write still applies to a help stage.
	out, err := env.Call(t, t.Context(), "find --help > help.txt")
	testutil.FailErr(t, "redirect help", err)
	written, readErr := os.ReadFile(filepath.Join(env.Dir, "help.txt"))
	testutil.FailErr(t, "read redirected help", readErr)
	if got := decodePipeOutcome(t, out); got.Status != 0 || !strings.HasPrefix(string(written), "find\n") {
		t.Fatalf("redirected help = %+v, file %q", got, written)
	}
}
