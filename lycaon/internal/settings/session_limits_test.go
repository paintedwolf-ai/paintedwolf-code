package settings_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settings"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestBundledSessionLimits(t *testing.T) {
	cfg := settings.DefaultSessionLimits()
	if cfg.MaxIterations != 500 {
		t.Fatalf("max_iterations = %d", cfg.MaxIterations)
	}
	// Bundled session.yaml omits continuous budget fields; zeros
	// mean "derive at resolve time".
	if cfg.MaxToolResultBytes != 0 {
		t.Fatalf("max_tool_result_bytes = %d want 0 (derive later)", cfg.MaxToolResultBytes)
	}
	if cfg.MaxCoordinatorLoopCycles != 0 {
		t.Fatalf("max_coordinator_loop_cycles = %d want 0 (derive later)", cfg.MaxCoordinatorLoopCycles)
	}
	derived := settings.ApplyDerivedSessionLimits(cfg, llm.ScaleLimitsFromTrueWindow(262144))
	if derived.MaxToolResultBytes != 524288 {
		t.Fatalf("derived max_tool_result_bytes = %d want 524288", derived.MaxToolResultBytes)
	}
	if derived.MaxCoordinatorLoopCycles != 256 {
		t.Fatalf("derived max_coordinator_loop_cycles = %d want 256", derived.MaxCoordinatorLoopCycles)
	}
	if cfg.MaxToolSpillBytes != 67108864 {
		t.Fatalf("max_tool_spill_bytes = %d", cfg.MaxToolSpillBytes)
	}
	if cfg.OverlayPromoteMaxIterations != 150 {
		t.Fatalf("overlay_promote_max_iterations = %d want 150", cfg.OverlayPromoteMaxIterations)
	}
	if cfg.SpendWarningRatio != 0.8 {
		t.Fatalf("spend_warning_ratio = %v want 0.8", cfg.SpendWarningRatio)
	}
	if !cfg.SpendSoftStopEnabled() {
		t.Fatal("spend soft stop should default on")
	}
	// llm_turn_timeout_sec measures from the send, so an approval hold does not
	// spend it and the ceiling stays hour-scale. Hung streams hit the stall
	// guard first.
	const wantLLMTurnSec = 4 * 60 * 60
	if cfg.LLMTurnTimeoutSec != wantLLMTurnSec {
		t.Fatalf("llm_turn_timeout_sec = %d want %d", cfg.LLMTurnTimeoutSec, wantLLMTurnSec)
	}
	const wantTimeoutSec = 3 * 60 * 60
	if cfg.CoordinatorMaxSleepSec != wantTimeoutSec {
		t.Fatalf("coordinator_max_sleep_sec = %d want %d", cfg.CoordinatorMaxSleepSec, wantTimeoutSec)
	}
	// coordinator_host_turn_timeout_sec wraps every tool iteration of one host turn,
	// so it is day-scale: it must outlast max_iterations rounds of real work and only
	// catches a wedged turn. Per-call hangs are caught by the stream stall guard.
	const wantHostTurnSec = 24 * 60 * 60
	if cfg.CoordinatorHostTurnTimeoutSec != wantHostTurnSec {
		t.Fatalf("coordinator_host_turn_timeout_sec = %d want %d", cfg.CoordinatorHostTurnTimeoutSec, wantHostTurnSec)
	}
	// await_parent_workers_timeout_sec is lower than the host turn cap
	// but sized above the wall clock a worker spending its full default tool budget
	// needs, so a busy worker is not reported unfinished while still working.
	const wantAwaitWorkersSec = 60 * 60
	if cfg.AwaitParentWorkersTimeoutSec != wantAwaitWorkersSec {
		t.Fatalf("await_parent_workers_timeout_sec = %d want %d", cfg.AwaitParentWorkersTimeoutSec, wantAwaitWorkersSec)
	}
}

func TestMergeSessionLimitsProjectOverlay(t *testing.T) {
	base := settings.DefaultSessionLimits()
	overlay := settings.SessionLimits{MaxIterations: 3, SpendWarningRatio: 0.65}
	merged := settings.MergeSessionLimits(base, overlay)
	if merged.MaxIterations != 3 {
		t.Fatalf("max_iterations = %d want 3", merged.MaxIterations)
	}
	if merged.SpendWarningRatio != 0.65 {
		t.Fatalf("spend_warning_ratio = %v want 0.65", merged.SpendWarningRatio)
	}
}

func TestMergeSessionLimitsSoftStopCanOnlyTighten(t *testing.T) {
	base := settings.DefaultSessionLimits()
	off := false
	merged := settings.MergeSessionLimits(base, settings.SessionLimits{SpendSoftStop: &off})
	if merged.SpendSoftStopEnabled() {
		t.Fatal("overlay should be able to require an immediate closeout")
	}
	on := true
	merged = settings.MergeSessionLimits(merged, settings.SessionLimits{SpendSoftStop: &on})
	if merged.SpendSoftStopEnabled() {
		t.Fatal("lower layer must not re-enable a device hard stop")
	}
}

func TestSessionLimitsAccessorsDefaultTrue(t *testing.T) {
	lim := settings.SessionLimits{}
	if !lim.CoordinatorLoopEnabled() {
		t.Fatal("coordinator loop should default on")
	}
	if lim.EffectiveMaxCoordinatorLoopCycles() != 256 {
		t.Fatalf("max auto continue = %d want 256", lim.EffectiveMaxCoordinatorLoopCycles())
	}
}

// spendPatch is one project patch over the spend fields; nil leaves a field out.
type spendPatch struct {
	enabled *bool
	ceiling *float64
	ratio   *float64
	soft    *bool
}

func (p spendPatch) apply(current settings.SessionLimits) (settings.SessionLimits, []string) {
	var fields []string
	if p.enabled != nil {
		current.SpendCeilingEnabled = *p.enabled
		fields = append(fields, "spend_ceiling_enabled")
	}
	if p.ceiling != nil {
		current.SessionSpendCeilingUSD = *p.ceiling
		fields = append(fields, "session_spend_ceiling_nano_usd")
	}
	if p.ratio != nil {
		current.SpendWarningRatio = *p.ratio
		fields = append(fields, "spend_warning_ratio")
	}
	if p.soft != nil {
		current.SpendSoftStop = p.soft
		fields = append(fields, "spend_soft_stop")
	}
	return current, fields
}

func armed(lim settings.SessionLimits) (float64, bool) {
	return lim.SessionSpendCeilingUSD, lim.SpendCeilingEnabled && lim.SessionSpendCeilingUSD > 0
}

// Every project spend patch either takes effect exactly as sent or is refused
// with the reason: loosening the device's guardrail, or needing the project's
// own ceiling on. Nothing is dropped, and nothing loosens the device.
func TestProjectSpendPatchTakesEffectOrIsRefused(t *testing.T) {
	bools := []*bool{nil, new(false), new(true)}
	ceilings := []*float64{nil, new(5.0), new(10.0), new(20.0)}
	ratios := []*float64{nil, new(0.5), new(0.8)}
	seen := map[wire.ApiErrorCode]int{}
	for _, deviceArmed := range []bool{false, true} {
		for _, deviceSoft := range []bool{false, true} {
			device := settings.DefaultSessionLimits()
			device.SpendCeilingEnabled, device.SessionSpendCeilingUSD, device.SpendWarningRatio = deviceArmed, 10, 0.8
			device.SpendSoftStop = new(deviceSoft)
			for _, enabled := range bools {
				for _, ceiling := range ceilings {
					for _, ratio := range ratios {
						for _, soft := range bools {
							patch := spendPatch{enabled, ceiling, ratio, soft}
							request, fields := patch.apply(device)
							name := fmt.Sprintf("device armed=%t soft=%t patch %s", deviceArmed, deviceSoft, describe(patch))
							overlay, refusal := settings.ProjectSpendOverlay(request, device, fields)
							if refusal != nil {
								seen[refusal.Code()]++
								requireRefusalReason(t, name, refusal, request, device, fields)
								continue
							}
							seen[""]++
							requireHeld(t, name, request, settings.MergeSessionLimits(device, overlay), device, fields)
						}
					}
				}
			}
		}
	}
	for _, code := range []wire.ApiErrorCode{"", wire.ApiErrorCodeProjectSpendLooser, wire.ApiErrorCodeProjectSpendCeilingRequired} {
		if seen[code] == 0 {
			t.Fatalf("no patch produced %q; outcomes %v", code, seen)
		}
	}
}

func requireRefusalReason(t *testing.T, name string, refusal *settings.ProjectSpendRefusal, request, device settings.SessionLimits, fields []string) {
	t.Helper()
	if !slices.Contains(fields, refusal.Field) {
		t.Fatalf("%s: refused unpatched field %q (patched %v)", name, refusal.Field, fields)
	}
	deviceCeiling, deviceArmed := armed(device)
	requestCeiling, requestArmed := armed(request)
	loosens := map[string]bool{
		"spend_ceiling_enabled":          deviceArmed && !request.SpendCeilingEnabled,
		"session_spend_ceiling_nano_usd": deviceArmed && (!requestArmed || requestCeiling > deviceCeiling),
		"spend_warning_ratio":            false,
		"spend_soft_stop":                request.SpendSoftStopEnabled() && !device.SpendSoftStopEnabled(),
	}
	want := wire.ApiErrorCodeProjectSpendCeilingRequired
	if loosens[refusal.Field] {
		want = wire.ApiErrorCodeProjectSpendLooser
	} else if requestArmed {
		t.Fatalf("%s: refused %s as %s with the project ceiling on", name, refusal.Field, refusal.Code())
	}
	if refusal.Code() != want {
		t.Fatalf("%s: refused %s as %s, want %s", name, refusal.Field, refusal.Code(), want)
	}
}

func requireHeld(t *testing.T, name string, request, effective, device settings.SessionLimits, fields []string) {
	t.Helper()
	for _, field := range fields {
		var same bool
		switch field {
		case "spend_ceiling_enabled":
			same = effective.SpendCeilingEnabled == request.SpendCeilingEnabled
		case "session_spend_ceiling_nano_usd":
			same = effective.SessionSpendCeilingUSD == request.SessionSpendCeilingUSD
		case "spend_warning_ratio":
			same = effective.SpendWarningRatio == request.SpendWarningRatio
		case "spend_soft_stop":
			same = effective.SpendSoftStopEnabled() == request.SpendSoftStopEnabled()
		}
		if !same {
			t.Fatalf("%s: %s dropped; request %+v effective %+v", name, field, request, effective)
		}
	}
	deviceCeiling, deviceArmed := armed(device)
	if ceiling, on := armed(effective); deviceArmed && (!on || ceiling > deviceCeiling) {
		t.Fatalf("%s: effective ceiling %v (on=%t) looser than the device's %v", name, ceiling, on, deviceCeiling)
	}
	if effective.SpendSoftStopEnabled() && !device.SpendSoftStopEnabled() {
		t.Fatalf("%s: effective soft landing restored over the device's", name)
	}
}

func describe(p spendPatch) string {
	out := ""
	if p.enabled != nil {
		out += fmt.Sprintf(" enabled=%t", *p.enabled)
	}
	if p.ceiling != nil {
		out += fmt.Sprintf(" ceiling=%v", *p.ceiling)
	}
	if p.ratio != nil {
		out += fmt.Sprintf(" ratio=%v", *p.ratio)
	}
	if p.soft != nil {
		out += fmt.Sprintf(" soft=%t", *p.soft)
	}
	return out
}
