package promptrender

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

func mustCommandEffects(t *testing.T, classes ...toolcontract.CommandEffectClass) toolcontract.CommandEffects {
	t.Helper()
	eff, err := toolcontract.NewCommandEffects(classes...)
	if err != nil {
		t.Fatalf("NewCommandEffects(%v): %v", classes, err)
	}
	return eff
}

func makeTestReaderWithEffects(t *testing.T, surfaceID string, effects toolcontract.CommandEffects) prompts.Reader {
	t.Helper()
	profiles := []sandbox.ToolProfile{
		{
			ID:             prompts.CoordinatorProfileID,
			CommandEffects: effects,
		},
	}
	plan := toolsurface.Compile([]string{"command"}, nil)
	reader, err := prompts.NewReader(
		prompts.HostFacts{Profiles: profiles, RootCount: 1},
		prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			SurfaceID: surfaceID,
			Plan:      plan,
			Offered:   []string{"command"},
		},
	)
	if err != nil {
		t.Fatalf("prompts.NewReader(%q): %v", surfaceID, err)
	}
	return reader
}

func TestCheckCoordinatingReadOnlyRender(t *testing.T) {
	t.Parallel()
	roEff := mustCommandEffects(t, toolcontract.CommandReadOnly)
	roAndExecEff := mustCommandEffects(t, toolcontract.CommandReadOnly, toolcontract.CommandExternalExec)
	allEff := mustCommandEffects(t, toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec)

	cmdPlan := toolsurface.Compile([]string{"command"}, nil)
	croState := hoststate.CoordinatorState{
		TurnProfile:    surface.TurnProfile{SurfaceID: "implement_dispatch"},
		Plan:           cmdPlan,
		CommandEffects: roEff,
	}
	if !croState.CoordinatingReadOnly() {
		t.Fatal("expected croState.CoordinatingReadOnly() to be true")
	}

	nonCROState := hoststate.CoordinatorState{
		TurnProfile:    surface.TurnProfile{SurfaceID: "implement_investigate"},
		Plan:           cmdPlan,
		CommandEffects: roEff,
	}
	if nonCROState.CoordinatingReadOnly() {
		t.Fatal("expected implement_investigate state not to be CoordinatingReadOnly")
	}

	roReader := makeTestReaderWithEffects(t, "implement_dispatch", roEff)
	mutReader := makeTestReaderWithEffects(t, "implement_investigate", allEff)
	execReader := makeTestReaderWithEffects(t, "implement_overlay_promote", roAndExecEff)

	t.Run("non-CRO state skips check", func(t *testing.T) {
		t.Parallel()
		got := checkCoordinatingReadOnlyRender("lbl", "use `edit` here", nonCROState, hoststate.TurnAuthority{Reader: roReader}, []string{"claim"})
		if len(got) != 0 {
			t.Fatalf("expected nil violations for non-CRO state, got %v", got)
		}
	})

	t.Run("CRO clean render passes", func(t *testing.T) {
		t.Parallel()
		got := checkCoordinatingReadOnlyRender("lbl", "read files with `command` only", croState, hoststate.TurnAuthority{Reader: roReader}, nil)
		if len(got) != 0 {
			t.Fatalf("expected no violations for clean CRO render, got %v", got)
		}
	})

	t.Run("CRO catches mutation mention and claim violations", func(t *testing.T) {
		t.Parallel()
		got := checkCoordinatingReadOnlyRender("lbl", "line1\nrun `edit` now", croState, hoststate.TurnAuthority{Reader: roReader}, []string{"claim-viol"})
		if len(got) != 2 {
			t.Fatalf("expected 2 violations, got %v", got)
		}
		if got[0] != "claim-viol" || !strings.Contains(got[1], "names a mutating command at line 2") {
			t.Fatalf("unexpected violations: %v", got)
		}
	})

	t.Run("CRO catches reader effects mismatch and command_mutation", func(t *testing.T) {
		t.Parallel()
		got := checkCoordinatingReadOnlyRender("lbl", "clean text", croState, hoststate.TurnAuthority{Reader: mutReader}, nil)
		joined := strings.Join(got, "\n")
		if !strings.Contains(joined, "disagree with state CommandEffects") {
			t.Fatalf("expected effects disagreement violation, got %v", got)
		}
		if !strings.Contains(joined, "holds command_mutation") {
			t.Fatalf("expected command_mutation violation, got %v", got)
		}
		if !strings.Contains(joined, "holds command_external_exec") {
			t.Fatalf("expected command_external_exec violation, got %v", got)
		}
	})

	t.Run("CRO catches command_external_exec when excluded", func(t *testing.T) {
		t.Parallel()
		got := checkCoordinatingReadOnlyRender("lbl", "clean text", croState, hoststate.TurnAuthority{Reader: execReader}, nil)
		joined := strings.Join(got, "\n")
		if !strings.Contains(joined, "holds command_external_exec") {
			t.Fatalf("expected command_external_exec violation, got %v", got)
		}
	})
}

func TestCheckCoordinatingReadOnlyCellRender(t *testing.T) {
	t.Parallel()
	roEff := mustCommandEffects(t, toolcontract.CommandReadOnly)
	allEff := mustCommandEffects(t, toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec)
	roReader := makeTestReaderWithEffects(t, "implement_dispatch", roEff)
	mutReader := makeTestReaderWithEffects(t, "implement_investigate", allEff)

	nonCRO := oarproducers.AuthCell{CoordinatingReadOnly: false, Auth: hoststate.TurnAuthority{Reader: mutReader}}
	if got := checkCoordinatingReadOnlyCellRender("lbl", "call `replace_lines`", nonCRO, []string{"c"}); len(got) != 0 {
		t.Fatalf("expected nil for non-CRO cell, got %v", got)
	}

	croClean := oarproducers.AuthCell{CoordinatingReadOnly: true, Auth: hoststate.TurnAuthority{Reader: roReader}}
	if got := checkCoordinatingReadOnlyCellRender("lbl", "inspect only", croClean, nil); len(got) != 0 {
		t.Fatalf("expected nil for clean CRO cell, got %v", got)
	}

	croBad := oarproducers.AuthCell{CoordinatingReadOnly: true, Auth: hoststate.TurnAuthority{Reader: mutReader}}
	got := checkCoordinatingReadOnlyCellRender("lbl", "call `code_rewrite`", croBad, []string{"claim-err"})
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, "holds command_mutation") || !strings.Contains(joined, "claim-err") || !strings.Contains(joined, "names a mutating command") {
		t.Fatalf("expected mutation+claim+mention violations, got %v", got)
	}
}

func TestCheckDirectWorkReturnsInput(t *testing.T) {
	t.Parallel()
	if got := checkDirectWorkReturnsInput(true, "lbl", map[string]any{"direct_work_returns": true}); got != "" {
		t.Fatalf("expected empty when DirectWorkReturns=true, got %q", got)
	}
	if got := checkDirectWorkReturnsInput(false, "lbl", nil); got != "" {
		t.Fatalf("expected empty for nil vars, got %q", got)
	}
	if got := checkDirectWorkReturnsInput(false, "lbl", map[string]any{"direct_work_returns": false}); got != "" {
		t.Fatalf("expected empty when direct_work_returns=false, got %q", got)
	}
	if got := checkDirectWorkReturnsInput(false, "lbl", map[string]any{"direct_work_returns": true}); !strings.Contains(got, "sets direct_work_returns=true") {
		t.Fatalf("expected violation when DirectWorkReturns=false and var=true, got %q", got)
	}
}

func TestCoordinatingROAuthKeyPreventsCacheShadowing(t *testing.T) {
	t.Parallel()
	cache := hoststate.NewRenderCache()
	base := "digest-abc"
	nonCROKey := coordinatingROAuthKey(base, false)
	croKey := coordinatingROAuthKey(base, true)
	if nonCROKey == croKey {
		t.Fatalf("expected distinct keys, both %q", nonCROKey)
	}
	nonCRORuns, croRuns := 0, 0
	checkClaimsCached(cache, "render-1", nonCROKey, func(string) {}, func() []string {
		nonCRORuns++
		return nil
	})
	checkClaimsCached(cache, "render-1", croKey, func(string) {}, func() []string {
		croRuns++
		return nil
	})
	if nonCRORuns != 1 || croRuns != 1 {
		t.Fatalf("expected both non-CRO and CRO checks to run once, got nonCRO=%d cro=%d", nonCRORuns, croRuns)
	}
}
