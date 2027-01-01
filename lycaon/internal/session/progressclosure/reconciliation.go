package progressclosure

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// Reconciliation exposes the settled worker finishes awaiting acknowledgement.
func (m *Service) Reconciliation(root string) *progress.Reconciliation {
	if m == nil {
		return nil
	}
	root = strings.TrimSpace(root)
	m.mu.Lock()
	defer m.mu.Unlock()
	baseline, armed := m.baselines.Load(root)
	if !armed {
		return nil
	}
	jobs := slices.Clone(baseline.JobIDs)
	slices.Sort(jobs)
	unaccounted := slices.Clone(baseline.Unaccounted)
	if unaccounted == nil {
		unaccounted = []progress.UnaccountedResult{}
	}
	return &progress.Reconciliation{
		Jobs:        jobs,
		Settled:     baseline.SettledWork(),
		Unaccounted: unaccounted,
	}
}

// stoppedWorker names the worker behind a result when it stopped with work left.
func (m *Service) stoppedWorker(ctx context.Context, actor workerrecords.Actor, handle string) (string, error) {
	if m.stoppedWithWorkLeft == nil {
		return "", nil
	}
	name, stopped, err := m.stoppedWithWorkLeft(ctx, actor, handle)
	if err != nil || !stopped {
		return "", err
	}
	return name, nil
}
