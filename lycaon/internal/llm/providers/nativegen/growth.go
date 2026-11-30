package nativegen

import "errors"

// MLX allocates the global KV banks at the first prefill and can restore a
// bank during begin. The remaining prefill grows the sliding layers. Sampling
// live memory at those boundaries runs under the same permit as the GPU work.
func mayGrowKV(method string, target any) bool {
	switch method {
	case "begin", "prepare", "advance_preparation":
		return true
	case "advance":
		step, ok := target.(*progressResult)
		return ok && step.expected != nil && step.expected.generated%64 == 0
	}
	return false
}

func (p *Runtime) checkGrowth(plan resourcePlan, m memoryObservation, warning *warningEnvelope) error {
	if m.AllocatedDeviceBytes > plan.DeviceReservationBytes || m.KVBytes > plan.KVCapacityBytes {
		return errors.New("native generation: measured allocation exceeds admitted memory")
	}
	// Weights have already loaded. Reserve only the remaining device growth,
	// including workspace and the allocator cache. Existing KV storage and
	// reusable device allocations are overlapping credits.
	growth := min(plan.KVCapacityBytes-m.KVBytes+plan.WorkspaceBytes+plan.AllocatorCacheBytes,
		plan.DeviceReservationBytes-m.AllocatedDeviceBytes)
	available, underWarning, err := p.loadBudget(warning, m.AllocatedDeviceBytes)
	if err != nil {
		return atMemoryPhase(err, "kv_growth", growth)
	}
	if available < growth {
		return headroomRefusal("kv_growth", "macOS has too little memory headroom for generation", available, growth, underWarning)
	}
	return nil
}
