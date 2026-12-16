package settings_test

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/settings"
	wire "github.com/lycaon/lycaon/pkg/api"
)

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
								seen[refusal.Code]++
								requireRefusalReason(t, name, refusal, request, device)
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

func requireRefusalReason(t *testing.T, name string, refusal *settings.ProjectSpendRefusal, request, device settings.SessionLimits) {
	t.Helper()
	deviceCeiling, deviceArmed := armed(device)
	requestCeiling, requestArmed := armed(request)
	loosens := map[string]bool{
		"spend_ceiling_enabled":          deviceArmed,
		"session_spend_ceiling_nano_usd": deviceArmed && (!requestArmed || requestCeiling > deviceCeiling),
		"spend_warning_ratio":            false,
		"spend_soft_stop":                request.SpendSoftStopEnabled() && !device.SpendSoftStopEnabled(),
	}
	want := wire.ApiErrorCodeProjectSpendCeilingRequired
	if loosens[refusal.Field] {
		want = wire.ApiErrorCodeProjectSpendLooser
	} else if requestArmed {
		t.Fatalf("%s: refused %s as %s with the project ceiling on", name, refusal.Field, refusal.Code)
	}
	if refusal.Code != want {
		t.Fatalf("%s: refused %s as %s, want %s", name, refusal.Field, refusal.Code, want)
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
