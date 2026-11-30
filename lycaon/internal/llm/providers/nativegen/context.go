package nativegen

import (
	"context"
	"errors"
	"math"

	"github.com/lycaon/lycaon/internal/inference"
)

func (p *Runtime) admitContext(ctx context.Context, child *rpcProcess, available uint64, requested int) (command, error) {
	minimum := min(4096, p.config.ContextLimit)
	limits := command{Method: "inspect", ContextTokens: p.config.ContextLimit, PrefillChunk: p.config.PrefillChunk}
	if requested > p.config.ContextLimit {
		return command{}, ErrContextCapacityExceeded
	}
	minimum = max(minimum, requested)
	low, high := (minimum+255)/256, (p.config.ContextLimit-1)/256
	var selected command
	var selectedPlan resourcePlan
	var minimumLiveBytes uint64
	for {
		var resources resourceResult
		if err := child.call(ctx, limits, "resources", inference.Foreground, false, &resources); err != nil {
			return command{}, err
		}
		plan := resources.Plan
		if plan.HostReservationBytes < startupHostBytes {
			return command{}, errors.New("native generation: runtime omitted its startup reservation")
		}
		fits, err := p.contextFits(plan)
		if err != nil {
			return command{}, err
		}
		if fits && !plan.fitsLiveBudget(available) {
			minimumLiveBytes = plan.HostReservationBytes + plan.DeviceReservationBytes
			fits = false
		}
		if fits {
			selected, selectedPlan = limits, plan
			if limits.ContextTokens == p.config.ContextLimit {
				break
			}
			low = limits.ContextTokens/256 + 1
		} else if limits.ContextTokens != p.config.ContextLimit {
			high = limits.ContextTokens/256 - 1
		}
		if low > high || p.config.ContextLimit <= minimum {
			break
		}
		// Cache reservations increase monotonically in 256-token blocks.
		if requested > 0 && limits.ContextTokens == p.config.ContextLimit {
			// A cold generation only needs this request's rounded window.
			limits.ContextTokens = low * 256
			high = low
		} else {
			limits.ContextTokens = ((low + high) / 2) * 256
		}
	}
	if selected.ContextTokens == 0 {
		if minimumLiveBytes != 0 {
			return command{}, &liveLoadError{reason: "macOS has too little memory headroom to load the model", required: minimumLiveBytes}
		}
		return command{}, inference.ErrCapacity
	}
	if err := reserveLoaded(child, &p.config, selectedPlan); err != nil {
		return command{}, err
	}
	child.beforeLoad = func() error { return p.checkLiveMemory(selectedPlan) }
	if p.config.Backend == "mlx" {
		child.beforeGrowth = func(m memoryObservation) error { return p.checkGrowth(selectedPlan, m) }
	}
	selected.Method = "load"
	selected.DeviceBudgetBytes, selected.HostBudgetBytes = selectedPlan.DeviceReservationBytes, selectedPlan.HostReservationBytes
	return selected, nil
}

func (p *Runtime) contextFits(plan resourcePlan) (bool, error) {
	host, device := p.config.HostMemory.Snapshot(), p.config.DeviceMemory.Snapshot()
	if host.Closed || device.Closed {
		return false, inference.ErrClosed
	}
	deviceBytes := plan.DeviceReservationBytes - min(plan.WorkspaceBytes, p.config.SharedWorkspaceBytes)
	hostBytes := plan.HostReservationBytes - startupHostBytes
	if p.config.UnifiedMemory {
		hostBytes += deviceBytes
	}
	return hostBytes <= host.CapacityBytes-host.ReservedBytes && deviceBytes <= device.CapacityBytes-device.ReservedBytes, nil
}

// Leave room for system activity between the sample and model allocation.
const liveLoadHeadroomBytes = 1 << 30

type liveLoadError struct {
	reason   string
	required uint64
}

func (e *liveLoadError) Error() string { return e.reason + ": " + inference.ErrCapacity.Error() }
func (e *liveLoadError) Unwrap() error { return inference.ErrCapacity }

func (plan resourcePlan) fitsLiveBudget(available uint64) bool {
	return plan.HostReservationBytes <= available && plan.DeviceReservationBytes <= available-plan.HostReservationBytes
}

func (p *Runtime) liveLoadBudget() (uint64, error) {
	sample := p.config.SystemMemory
	if !p.config.UnifiedMemory || (sample == nil && p.config.Backend != "mlx") {
		return math.MaxUint64, nil
	}
	if sample == nil {
		sample = inference.ReadLiveMemory
	}
	memory, err := sample()
	if err != nil || memory.AvailableBytes > p.config.PhysicalBytes {
		return 0, errors.Join(inference.ErrCapacity, ErrMemoryProbe)
	}
	if memory.Pressure != inference.PressureNormal {
		return 0, &liveLoadError{reason: "macOS is under memory pressure"}
	}
	return memory.AvailableBytes - min(memory.AvailableBytes, liveLoadHeadroomBytes), nil
}

func (p *Runtime) checkLiveMemory(plan resourcePlan) error {
	available, err := p.liveLoadBudget()
	if err != nil {
		return err
	}
	if !plan.fitsLiveBudget(available) {
		return &liveLoadError{reason: "macOS has too little memory headroom to load the model", required: plan.HostReservationBytes + plan.DeviceReservationBytes}
	}
	return nil
}
