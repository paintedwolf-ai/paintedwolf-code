package session

import "github.com/lycaon/lycaon/internal/progress"

// SetProgressStore connects the session progress store.
func (m *Host) SetProgressStore(store progress.Store) {
	if m == nil {
		return
	}
	m.RewindRuntime.Progress = store
	m.Coordinator.Guards.SetProgress(store)
	m.Runner.PostTurn.SetProgress(store)
	m.Coordinator.Batch.SetProgress(store)
	m.Coordinator.Guidance.SetProgress(store)
	m.Coordinator.ProgressClosure.SetProgress(store)
	m.Stops.SetProgress(store)
	m.Workers.State.SetProgress(store)
	m.Workers.State.SetProgressReconciliation(m.Coordinator.ProgressClosure)
	m.Coordinator.Closeout.SetProgress(store)
	m.Runner.Instructions.SetProgress(store)
	m.Runner.Settlement.SetProgress(store)
	m.Coordinator.Context.Progress = store
}
