package contract

import (
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// What the roster says a worker's command can do is what command admission
// answers for that worker's profile, for every agent under every effect set a
// profile can declare.
func TestRosterCommandLimitsAreTheAdmissionAnswer(t *testing.T) {
	t.Parallel()
	shipped, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load shipped tool profiles", err)
	agents, err := agentdef.LoadEffective()
	contractcheck.FailErr(t, "load agents", err)
	ids := make([]string, 0, len(agents))
	for _, a := range agents {
		ids = append(ids, a.ID)
	}
	external, err := toolcontract.ExternalLaunchEffects()
	contractcheck.FailErr(t, "external launch effects", err)

	classes := []toolcontract.CommandEffectClass{toolcontract.CommandMutation, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress}
	sets := [][]sandbox.ToolProfile{shipped}
	for mask := range 1 << len(classes) {
		declared := []toolcontract.CommandEffectClass{toolcontract.CommandReadOnly}
		for i, class := range classes {
			if mask&(1<<i) != 0 {
				declared = append(declared, class)
			}
		}
		effects, err := toolcontract.NewCommandEffects(declared...)
		contractcheck.FailErr(t, "effect set", err)
		profiles := append([]sandbox.ToolProfile(nil), shipped...)
		for i := range profiles {
			profiles[i].CommandEffects = effects
		}
		sets = append(sets, profiles)
	}

	for _, profiles := range sets {
		roster, err := prompts.LoadSpawnRosterSurface(ids, spawn.MaxInFlightTaskWorkers, nil, nil, profiles)
		contractcheck.FailErr(t, "load roster", err)
		policy := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(sandbox.NewBoundary(sandbox.Config{}, profiles)), nil)
		commands := 0
		for _, a := range roster.SpawnAgents {
			if !a.CanCommand || a.ToolProfile == toolcontract.CoordinatorProfileID {
				continue
			}
			commands++
			executor := toolexecution.NewExecutor(policy, tools.NewDefaultRegistry(), a.ToolProfile)
			filter := platform.ToolFilter{ProfileID: a.ToolProfile}
			reach, err := executor.Metadata.ProgramReach(t.Context(), filter)
			contractcheck.FailErr(t, "program reach "+a.ToolProfile, err)
			_, allowed, err := executor.Metadata.FreezeCommandEffects(t.Context(), filter)
			contractcheck.FailErr(t, "command effects "+a.ToolProfile, err)
			if !a.RunsPrograms && reach("git clone") {
				t.Errorf("%s under %v: roster says it cannot clone, admission lets it", a.ID, allowed.Names())
			}
			for _, fact := range []struct {
				name         string
				said, answer bool
			}{
				{"downloads", a.Downloads, reach("curl")},
				{"runs programs", a.RunsPrograms, allowed.Allows(external)},
			} {
				if fact.said != fact.answer {
					t.Errorf("%s under %v: roster says %s = %t, admission answers %t", a.ID, allowed.Names(), fact.name, fact.said, fact.answer)
				}
			}
		}
		if commands == 0 {
			t.Fatal("no agent holds command")
		}
	}
}
