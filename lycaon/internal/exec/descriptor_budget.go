package exec

import "github.com/lycaon/lycaon/internal/descriptors"

// A pipeline group has simultaneous pipes, stream copies, inherited inputs
// and supervisor endpoints. Sequenced groups never overlap.
func pipelineLease(stages []Stage) (*descriptors.Lease, error) {
	largest := 1
	for _, g := range GroupStages(stages) {
		largest = max(largest, g.Len())
	}
	lease, ok := descriptors.Process().TryAcquire(descriptors.Child, 8+16*largest)
	if !ok {
		return nil, descriptors.ErrCapacity
	}
	return lease, nil
}
