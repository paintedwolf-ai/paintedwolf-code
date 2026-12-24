package toolhost

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// A recipient holding command whose reader fact disables command mutation is
// told that native programs cannot copy into $scratch. Every stock profile
// and coordinator surface admits the effects that gate the sentence, and
// dispatch under those effects must agree in both directions.
func TestScratchCopyClaimMatchesDispatch(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	surfaces, err := surfacecatalog.Load()
	testutil.FailErr(t, "load surface catalog", err)
	f := newComposedProgramFixture(t)
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(f.Dir, "source.txt"), []byte("source bytes\n"), 0o600))
	t.Cleanup(func() { f.Boundary.SetProfileSource(nil) })

	copied := map[toolcontract.CommandEffects]bool{}
	restricted, allowed := 0, 0
	for _, p := range profiles {
		surfaceIDs := []string{""}
		if p.ID == prompts.CoordinatorProfileID {
			surfaceIDs = surfaces.SurfaceIDs()
		}
		for _, surfaceID := range surfaceIDs {
			turn := prompts.TurnProjection{ProfileID: p.ID, Declared: true}
			if surfaceID != "" {
				var plan toolsurface.Plan
				plan, err = prompts.CompileSurfacePlan(surfaceID, 1)
				testutil.FailErr(t, "compile surface plan "+surfaceID, err)
				turn = prompts.TurnProjection{ProfileID: p.ID, SurfaceID: surfaceID, Plan: plan, Offered: plan.ImmediateNames()}
			}
			reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, SessionScratchDir: f.ScratchDir}, turn)
			testutil.FailErr(t, "reader "+p.ID+"/"+surfaceID, err)
			vars, err := prompts.Vars(reader, map[string]any{})
			testutil.FailErr(t, "reader vars "+p.ID+"/"+surfaceID, err)
			if vars["profile_has_command"] != true {
				continue
			}
			authority, err := surfacecatalog.AdmittedCommandAuthority(profiles, p.ID, surfaceID, false)
			testutil.FailErr(t, "admitted authority "+p.ID+"/"+surfaceID, err)
			if authority.Scope == recordrelations.CommandScopeRecords {
				continue
			}
			done, seen := copied[authority.Effects]
			if !seen {
				done = copyIntoScratch(t, f, authority.Effects, len(copied))
				copied[authority.Effects] = done
			}
			claim := vars["profile_command_mutation"] == false
			if claim == done {
				t.Errorf("%s/%s: copy restriction claimed=%t but native copy into $scratch completed=%t", p.ID, surfaceID, claim, done)
			}
			if claim {
				restricted++
			} else {
				allowed++
			}
		}
	}
	if restricted == 0 || allowed == 0 {
		t.Fatalf("stock recipients must reach both sides of the copy gate: restricted=%d allowed=%d", restricted, allowed)
	}
}

// copyIntoScratch runs one native copy under effects and reports whether it
// completed. A copy that does not complete must be a typed refusal with no
// effect and no file.
func copyIntoScratch(t *testing.T, f *programtest.Fixture, effects toolcontract.CommandEffects, n int) bool {
	t.Helper()
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{"command": true}, CommandEffects: effects}}
	})
	name := "copy-" + strconv.Itoa(n) + ".txt"
	out := callComposedProgram(t, f, `cp source.txt "$scratch/`+name+`"`)
	data, err := os.ReadFile(filepath.Join(f.ScratchDir, name))
	switch {
	case out.Status == 0 && out.Refusal == nil && err == nil && string(data) == "source bytes\n":
		return true
	case out.Refusal != nil && out.CompletedEffects == 0 && os.IsNotExist(err):
		return false
	}
	t.Fatalf("copy under effects %v neither completed nor refused cleanly: %+v (read %v)", effects, out, err)
	return false
}
