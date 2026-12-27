package contract

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/toolfixture"
)

func TestProgramFilesRespectBothProfiles(t *testing.T) {
	open := sandbox.ToolProfile{ID: "implement", Tools: map[string]bool{"*": true}, CommandEffects: toolcontract.AllCommandEffects()}
	narrow := open
	narrow.CommandScope = recordrelations.CommandScopeRecords
	for _, pair := range []struct {
		name         string
		pinned, live sandbox.ToolProfile
	}{
		{"unrestricted", open, open},
		{"widened", narrow, open},
		{"narrowed", open, narrow},
	} {
		t.Run(pair.name, func(t *testing.T) {
			f := toolfixture.NewProgramFixture(t)
			current := pair.pinned
			f.Host.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
				return []sandbox.ToolProfile{current}
			})
			ctx, err := f.Host.Boundary.WithToolProfileSnapshot(sandbox.WithSessionID(t.Context(), f.Seed.Session), open.ID)
			contractcheck.FailErr(t, "pin command profile", err)
			current = pair.live
			root := f.Seed.Dir
			contractcheck.FailErr(t, "prepare script", os.WriteFile(filepath.Join(root, "unit"), []byte("value=one\n"), 0o600))
			for _, source := range []string{"source ./unit", "read value < unit", "echo updated > destination", "[[ -f unit ]]", "for name in un*; do value=$name; done"} {
				tc := gitProgramContext(root)
				tc.Identity.Agent = open.ID
				raw, err := f.InvokeToolContext(t, ctx, "command", map[string]any{"command": source}, tc)
				contractcheck.FailErr(t, source, err)
				var out command.ProgramOutcome
				contractcheck.FailErr(t, "command result", json.Unmarshal([]byte(raw), &out))
				if pair.pinned.CommandScope == narrow.CommandScope || pair.live.CommandScope == narrow.CommandScope {
					if out.Refusal == nil || out.Refusal.Code != policycode.CommandRecordsNotAvailable.String() {
						t.Errorf("%s: state=%s stop=%s refusal=%+v", source, out.State, out.StopCode, out.Refusal)
					}
				} else if out.State != "completed" || out.Status != 0 {
					t.Errorf("unrestricted %s: state=%s stop=%s refusal=%+v", source, out.State, out.StopCode, out.Refusal)
				}
			}
		})
	}
}
