package toolexecution

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// postureEffectPolicy leaves effects to a profile whose posture withholds held.
type postureEffectPolicy struct {
	programEffectPolicy
	held toolcontract.CommandEffects
}

func (p postureEffectPolicy) EffectsHeldByPosture(context.Context, string) toolcontract.CommandEffects {
	return p.held
}

// A terminal is refused exactly where command refuses to start an installed
// program, with the same code and the same effect class, on every surface and
// under every set of effects a profile and a posture can leave. Both refusals
// name the posture or the step only when the profile itself grants the launch.
func TestATerminalIsAdmittedWhereCommandStartsPrograms(t *testing.T) {
	language, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "read command catalog", err)
	form, found, err := language.ProgramSelector()
	testutil.FailErr(t, "find external launch form", err)
	if !found {
		t.Fatal("the catalog declares no external launch form")
	}
	external, err := toolcontract.CatalogCommandOperation(form, language.Language.Limits)
	testutil.FailErr(t, "define external launch", err)
	invocation, _ := frameFixture(t)
	bound, err := toolcontract.BindOperation(external, invocation, form.Name, form.Effects[0].Mode, nil)
	testutil.FailErr(t, "bind external launch", err)
	catalog, err := surfacecatalog.Load()
	testutil.FailErr(t, "load surfaces", err)

	classes := []toolcontract.CommandEffectClass{toolcontract.CommandMutation, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress}
	launch, err := toolcontract.NewCommandEffects(toolcontract.CommandExternalExec)
	testutil.FailErr(t, "compile launch effect", err)
	codes := map[policycode.Code]int{}
	holders := map[string]int{}
	check := func(profile, surfaceID string, effects, held toolcontract.CommandEffects) {
		executor := NewExecutor(postureEffectPolicy{programEffectPolicy{effects: effects}, held}, tools.NewDefaultRegistry(), profile)
		filter := platform.ToolFilter{ProfileID: profile, SurfaceID: surfaceID}
		surface, err := executor.Metadata.FreezeProgramSurface(t.Context(), filter, []toolcontract.OperationDefinition{external})
		testutil.FailErr(t, "freeze command surface", err)
		want := toolrejection.AsToolReject(surface.ValidateOperation(bound))
		tc := tools.ToolContext{Turn: tools.InvocationTurn{TurnSurfaceID: surfaceID, WorkersInFlight: 2}}
		for _, tool := range toolcontract.ClassMembers(toolcontract.ClassTerminalProgram) {
			got, err := executor.Metadata.admitTerminalProgram(t.Context(), tool, profile, tc)
			testutil.FailErr(t, "admit terminal", err)
			if (got == nil) != (want == nil) {
				t.Errorf("%s as %s on %q with %v: refused %v, command refused %v", tool, profile, surfaceID, effects.Names(), got, want)
				continue
			}
			if got == nil {
				codes[policycode.Code{}]++
				continue
			}
			codes[got.Code]++
			holder := "profile"
			switch {
			case held.Allows(launch):
				holder = "posture"
			case effects.Allows(launch):
				holder = "step"
			}
			holders[holder]++
			for _, data := range []map[string]any{got.Data, want.Data} {
				if (data["denied_by_posture"] == true) != (holder == "posture") || (data["denied_by_step"] == true) != (holder == "step") {
					t.Errorf("%s as %s on %q with %v, posture holding %v: the %s withholds the launch, refusal says %v", tool, profile, surfaceID, effects.Names(), held.Names(), holder, data)
				}
			}
			if got.Code != want.Code || got.Data["class"] != want.Data["class"] || got.Data["tool"] != tool {
				t.Errorf("%s as %s on %q with %v: refusal %+v, command's %+v", tool, profile, surfaceID, effects.Names(), got, want)
			}
		}
	}
	for held := range 1 << len(classes) {
		effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
		testutil.FailErr(t, "compile reading", err)
		for i, class := range classes {
			if held&(1<<i) != 0 {
				bit, err := toolcontract.NewCommandEffects(class)
				testutil.FailErr(t, "compile effect", err)
				effects |= bit
			}
		}
		for _, posture := range []toolcontract.CommandEffects{0, launch &^ effects} {
			check("implement", "", effects, posture)
			for _, surfaceID := range catalog.SurfaceIDs() {
				check(toolcontract.CoordinatorProfileID, surfaceID, effects, posture)
			}
		}
	}
	for _, code := range []policycode.Code{{}, policycode.CommandEffectNotAllowed, policycode.CoordinatorOrchestrateWriteDenied} {
		if codes[code] == 0 {
			t.Errorf("no case ended with %q: %v", code, codes)
		}
	}

	for _, holder := range []string{"profile", "posture", "step"} {
		if holders[holder] == 0 {
			t.Errorf("no refusal was withheld by the %s: %v", holder, holders)
		}
	}

	// The same tools without a program to run stay free everywhere.
	executor := NewExecutor(programEffectPolicy{}, tools.NewDefaultRegistry(), "implement")
	for _, tool := range []string{toolcontract.ToolTerminalRead, toolcontract.ToolTerminalSnapshot, toolcontract.ToolTerminalClose} {
		if got, err := executor.Metadata.admitTerminalProgram(t.Context(), tool, "implement", tools.ToolContext{}); got != nil || err != nil {
			t.Errorf("%s was held: %v, %v", tool, got, err)
		}
	}
}
