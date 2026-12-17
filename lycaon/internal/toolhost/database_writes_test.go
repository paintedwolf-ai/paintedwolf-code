package toolhost

import (
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// Database write authority, shared by the command and Python staging, holds
// only when no source restriction applies and the profile allows mutation.
func TestDatabaseWriteAuthority(t *testing.T) {
	for _, missing := range []string{"none", "ask", "source-read-only", "mutation", "profile"} {
		t.Run(missing, func(t *testing.T) {
			classes := []toolcontract.CommandEffectClass{toolcontract.CommandReadOnly}
			if missing != "mutation" {
				classes = append(classes, toolcontract.CommandMutation)
			}
			effects, err := toolcontract.NewCommandEffects(classes...)
			testutil.FailErr(t, "effects", err)
			boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: "implement", Tools: map[string]bool{"command": true}, CommandEffects: effects}})
			var tc tools.ToolContext
			tc.Identity.Agent = "implement"
			if missing == "profile" {
				tc.Identity.Agent = "unknown"
			}
			tc.Source.AskMode = missing == "ask"
			tc.Source.ReadOnly = missing == "source-read-only"
			if got := databaseWrites(t.Context(), boundary, tc); got != (missing == "none") {
				t.Fatalf("write authority %t", got)
			}
		})
	}
}
