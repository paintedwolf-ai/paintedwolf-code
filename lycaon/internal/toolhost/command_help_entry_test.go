//go:build darwin || linux

package toolhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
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
	var findSpec toolcontract.CommandSpecification
	for _, spec := range catalog.Commands {
		if spec.Name == "find" {
			findSpec = spec
		}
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

	// BindHelp attributes the command and help mode while composing redirect child effects.
	if findSpec.Name == "" {
		t.Fatal("catalog missing find command")
	}
	def, err := toolcontract.CatalogCommandOperation(findSpec, catalog.Language.Limits)
	testutil.FailErr(t, "compile find operation", err)
	inv := toolcontract.OperationInvocation{
		Kind:          toolcontract.ProgramChildInvocation,
		Identity:      toolcontract.ExecutionIdentity{ProgramID: "p", NodeID: "n", ExecutionID: "e"},
		ActorID:       "actor",
		SessionID:     "s",
		Scope:         toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope},
		SourceUnitID:  "source",
		Span:          toolcontract.SourceSpan{Line: 1, Column: 1},
		CatalogDigest: toolcontract.LanguageCatalogDigest(),
	}
	readOnly, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "compile read-only effect", err)
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	testutil.FailErr(t, "compile mutation effect", err)

	plainHelp, err := toolcontract.BindHelp(def, inv, "find", nil)
	testutil.FailErr(t, "bind plain help", err)
	if plainHelp.Command() != "find" || plainHelp.Invocation() != inv || plainHelp.Definition().Digest() != def.Digest() || plainHelp.Mode() != toolcontract.HelpEffectMode || plainHelp.Effects() != readOnly {
		t.Fatalf("plain help binding = %+v, want find/help/read-only", plainHelp)
	}
	redirectHelp, err := toolcontract.BindHelp(def, inv, "find", &mutation)
	testutil.FailErr(t, "bind redirected help", err)
	if redirectHelp.Command() != "find" || redirectHelp.Invocation() != inv || redirectHelp.Definition().Digest() != def.Digest() || redirectHelp.Mode() != toolcontract.HelpEffectMode || redirectHelp.Effects() != mutation {
		t.Fatalf("redirected help binding = %+v, want find/help/mutation", redirectHelp)
	}
	for _, bad := range []toolcontract.CommandEffects{0, ^(toolcontract.AllCommandEffects() | toolcontract.AllCommandTokens())} {
		b := bad
		if _, err := toolcontract.BindHelp(def, inv, "find", &b); err == nil {
			t.Fatalf("BindHelp accepted invalid child effect bits %v", bad)
		}
	}

	// The redirection's own write still applies to a help stage.
	out, err := env.Call(t, t.Context(), "find --help > help.txt")
	testutil.FailErr(t, "redirect help", err)
	written, readErr := os.ReadFile(filepath.Join(env.Dir, "help.txt"))
	testutil.FailErr(t, "read redirected help", readErr)
	if got := decodePipeOutcome(t, out); got.Status != 0 || !strings.HasPrefix(string(written), "find\n") {
		t.Fatalf("redirected help = %+v, file %q", got, written)
	}

	// On a read-only surface, plain help succeeds while redirected help is refused.
	ro := newPipeSemanticsEnv(t)
	roBoundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true},
		[]sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{"command": true}, CommandEffects: readOnly}})
	ro.Runtime.Boundary = roBoundary
	ro.Runtime.Executor = toolexecution.NewExecutor(toolprofiles.NewProfilePolicyEngine(roBoundary), ro.Runtime.Registry, "fixture")
	roOwners, err := pipeSemanticsOwnerTools(ro.Fixture).compose(ro.Recorder)
	testutil.FailErr(t, "compose read-only program owners", err)
	ro.Runtime.Owners = roOwners

	roPlain, err := ro.Call(t, t.Context(), "find --help")
	testutil.FailErr(t, "read-only plain help", err)
	if got := decodePipeOutcome(t, roPlain); got.Status != 0 || got.Refusal != nil || !strings.HasPrefix(got.Stdout, "find\n") {
		t.Fatalf("read-only plain help = %+v", got)
	}
	roRedirect, err := ro.Call(t, t.Context(), "find --help > denied-help.txt")
	testutil.FailErr(t, "read-only redirected help", err)
	if got := decodePipeOutcome(t, roRedirect); got.State != "rejected" || got.Refusal == nil {
		t.Fatalf("read-only surface permitted redirected help: %+v", got)
	}
	if _, statErr := os.Stat(filepath.Join(ro.Dir, "denied-help.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("read-only surface wrote denied-help.txt: %v", statErr)
	}
}
