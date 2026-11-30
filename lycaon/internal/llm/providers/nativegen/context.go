package nativegen

import (
	"context"
	"errors"
	"math"

	"github.com/lycaon/lycaon/internal/inference"
)

type windowRequest struct {
	minimum    int
	reuseLimit int
}

func (p *Runtime) admitContext(ctx context.Context, child *rpcProcess, available uint64, request windowRequest, warning *memoryEnvelope, underWarning bool) (command, error) {
	highest, err := p.loadWindow(request.minimum, warning, underWarning)
	if err != nil {
		return command{}, err
	}
	minimum := min(4096, highest)
	if request.minimum > 0 {
		minimum = highest
		reuseLimit := request.reuseLimit
		if underWarning && warning != nil {
			reuseLimit = min(reuseLimit, warning.MaxContext)
		}
		if reuseLimit > minimum {
			// Keep a small amount of room for tool results and follow-up turns
			// within the calibrated limit. Inspect still checks the real plan.
			highest = min(((minimum+4095)/4096)*4096, reuseLimit, p.config.ContextLimit)
		}
	}
	limits := command{Method: "inspect", ContextTokens: highest, PrefillChunk: p.config.PrefillChunk}
	low, high := (minimum+255)/256, (highest-1)/256
	var selected command
	var selectedPlan resourcePlan
	var blocked *liveLoadError
	for {
		var resources resourceResult
		if err := child.call(ctx, limits, "resources", inference.Foreground, false, &resources); err != nil {
			return command{}, err
		}
		plan := resources.Plan
		if plan.HostReservationBytes < startupHostBytes {
			return command{}, errors.New("native generation: runtime omitted its startup reservation")
		}
		err := p.contextFits(plan)
		if err == nil && !plan.fitsLiveBudget(available) {
			err = headroomRefusal("inspect", "macOS has too little memory headroom to load the model", available, plan.HostReservationBytes+plan.DeviceReservationBytes, underWarning)
		}
		if err != nil && !errors.Is(err, inference.ErrCapacity) {
			return command{}, err
		}
		if err != nil {
			blocked = nil
			errors.As(err, &blocked)
		} else {
			selected, selectedPlan = limits, plan
			if limits.ContextTokens == highest {
				break
			}
			low = limits.ContextTokens/256 + 1
		}
		if request.minimum > 0 {
			if selected.ContextTokens != 0 || limits.ContextTokens == minimum {
				break
			}
			limits.ContextTokens = minimum
			continue
		}
		if err != nil && limits.ContextTokens != highest {
			high = limits.ContextTokens/256 - 1
		}
		if low > high || highest <= minimum {
			break
		}
		// Cache reservations increase monotonically in 256-token blocks.
		limits.ContextTokens = ((low + high) / 2) * 256
	}
	if selected.ContextTokens == 0 {
		if blocked != nil {
			blocked.window = limits.ContextTokens
			return command{}, blocked
		}
		return command{}, inference.ErrCapacity
	}
	if err := reserveLoaded(child, &p.config, selectedPlan); err != nil {
		if errors.Is(err, inference.ErrCapacity) {
			need := p.ledgerRequirement(selectedPlan)
			need.window = selected.ContextTokens
			return command{}, need
		}
		return command{}, err
	}
	if warning != nil && selected.ContextTokens > warning.MaxContext {
		warning = nil
	}
	child.beforeLoad = func() error {
		return withMemoryWindow(p.checkLiveMemory(selectedPlan, warning), selected.ContextTokens)
	}
	if p.config.Backend == "mlx" {
		growthEnvelope := p.warningForArtifact(child, selected.ContextTokens)
		child.beforeGrowth = func(m memoryObservation, priority inference.Priority) error {
			allowed := growthEnvelope
			if priority != inference.Foreground {
				allowed = nil
			}
			return withMemoryWindow(p.checkGrowth(selectedPlan, m, allowed), selected.ContextTokens)
		}
	}
	selected.Method = "load"
	selected.DeviceBudgetBytes, selected.HostBudgetBytes = selectedPlan.DeviceReservationBytes, selectedPlan.HostReservationBytes
	return selected, nil
}

// Explicit warming probes the largest feasible context. A measured request uses
// its own rounded window because touching weights can change pressure before prefill.
func (p *Runtime) loadWindow(requested int, warning *memoryEnvelope, underWarning bool) (int, error) {
	highest := p.config.ContextLimit
	if requested > highest {
		return 0, ErrContextCapacityExceeded
	}
	if underWarning && warning != nil {
		highest = min(highest, warning.MaxContext)
		if requested > highest {
			return 0, &liveLoadError{phase: "inspect", pressure: "warning", reason: "the request exceeds the context measured under memory warning"}
		}
	}
	if requested > 0 {
		highest = min(highest, ((requested+255)/256)*256)
	}
	return highest, nil
}

func (p *Runtime) ledgerRequirement(plan resourcePlan) *liveLoadError {
	device := plan.DeviceReservationBytes - min(plan.WorkspaceBytes, p.config.SharedWorkspaceBytes)
	host := plan.HostReservationBytes
	if p.config.UnifiedMemory {
		host += device
	}
	return &liveLoadError{phase: "reservation", reason: "another local model holds memory needed for this request", host: host, device: device}
}

func (p *Runtime) contextFits(plan resourcePlan) error {
	host, device := p.config.HostMemory.Snapshot(), p.config.DeviceMemory.Snapshot()
	if host.Closed || device.Closed {
		return inference.ErrClosed
	}
	need := p.ledgerRequirement(plan)
	if need.host > host.CapacityBytes || need.device > device.CapacityBytes {
		return inference.ErrCapacity
	}
	// The child already holds its startup reservation while inspecting windows.
	if need.host-startupHostBytes > host.CapacityBytes-host.ReservedBytes || need.device > device.CapacityBytes-device.ReservedBytes {
		return need
	}
	return nil
}

// Leave room for system activity between the sample and model allocation.
const liveLoadHeadroomBytes = 1 << 30

type liveLoadError struct {
	window          int
	renderer        bool
	phase, pressure string
	available       *uint64
	reason          string
	required        uint64
	host, device    uint64
}

func (e *liveLoadError) Error() string { return e.reason + ": " + inference.ErrCapacity.Error() }
func (e *liveLoadError) Unwrap() error { return inference.ErrCapacity }

func (plan resourcePlan) fitsLiveBudget(available uint64) bool {
	return plan.HostReservationBytes <= available && plan.DeviceReservationBytes <= available-plan.HostReservationBytes
}

func (p *Runtime) liveLoadBudget() (uint64, error) {
	available, _, err := p.loadBudget(nil, 0)
	return available, err
}

func (p *Runtime) loadBudget(warning *memoryEnvelope, resident uint64) (uint64, bool, error) {
	if !p.config.UnifiedMemory || (p.config.SystemMemory == nil && p.config.Backend != "mlx") {
		return math.MaxUint64, false, nil
	}
	memory, err := p.systemMemory()
	if err != nil {
		return 0, false, err
	}
	margin := uint64(liveLoadHeadroomBytes)
	switch memory.Pressure {
	case inference.PressureNormal:
	case inference.PressureWarning:
		if warning == nil {
			available := memory.AvailableBytes - min(memory.AvailableBytes, margin)
			return 0, true, headroomRefusal("cold_load", "macOS is under memory pressure", available, 0, true)
		}
		margin = max(margin, warning.MarginBytes)
		available := memory.AvailableBytes - min(memory.AvailableBytes, margin)
		if resident == 0 && !warning.ColdWarningQualified {
			return 0, true, headroomRefusal("cold_load", "cold load has no measured macOS warning admission", available, warning.PeakBytes, true)
		}
		required := warning.PeakBytes - min(warning.PeakBytes, resident)
		if required > available {
			return 0, true, headroomRefusal("cold_load", "macOS warning headroom is below the measured peak", available, required, true)
		}
	default:
		available := memory.AvailableBytes - min(memory.AvailableBytes, margin)
		return 0, false, &liveLoadError{phase: "cold_load", pressure: "critical", available: &available, reason: "macOS is under critical memory pressure"}
	}
	return memory.AvailableBytes - min(memory.AvailableBytes, margin), memory.Pressure == inference.PressureWarning, nil
}

func (p *Runtime) checkLiveMemory(plan resourcePlan, warning *memoryEnvelope) error {
	available, underWarning, err := p.loadBudget(warning, 0)
	if err != nil {
		return atMemoryPhase(err, "load", plan.HostReservationBytes+plan.DeviceReservationBytes)
	}
	if !plan.fitsLiveBudget(available) {
		return headroomRefusal("load", "macOS has too little memory headroom to load the model", available, plan.HostReservationBytes+plan.DeviceReservationBytes, underWarning)
	}
	return nil
}

func (p *Runtime) systemMemory() (inference.LiveMemory, error) {
	sample := p.config.SystemMemory
	if sample == nil {
		sample = inference.ReadLiveMemory
	}
	memory, err := sample()
	if err != nil || memory.AvailableBytes > p.config.PhysicalBytes {
		return inference.LiveMemory{}, errors.Join(inference.ErrCapacity, ErrMemoryProbe)
	}
	return memory, nil
}
