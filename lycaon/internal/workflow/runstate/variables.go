package runstate

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/pkg/api"
)

type VarsReader interface {
	Get(context.Context, string) (*api.WorkflowRun, error)
	GetScaffoldVars(context.Context, string) (map[string]any, error)
}

type VarsWriter interface {
	UpdateVars(context.Context, *api.WorkflowRun, string, map[string]any) error
	UpdateTopologyVars(context.Context, *api.WorkflowRun, string, map[string]any, map[string]string, map[string][]string, string) error
}

type Variables struct {
	reads    VarsReader
	writes   VarsWriter
	sessions Sessions
	guards   sync.Map
}

func NewVariables(reads VarsReader, writes VarsWriter, sessions Sessions) *Variables {
	return &Variables{reads: reads, writes: writes, sessions: sessions}
}

func (m *Variables) Lock(runID string) func() {
	value, _ := m.guards.LoadOrStore(runID, &sync.Mutex{})
	mutex := value.(*sync.Mutex)
	mutex.Lock()
	return mutex.Unlock
}

func (m *Variables) LockOnce(runID string) func() {
	unlock := m.Lock(runID)
	var once sync.Once
	return func() { once.Do(unlock) }
}

// runVarsCommitAttempts bounds re-reads when a writer outside the vars lock
// wins the compare-and-set between our load and our commit.
const runVarsCommitAttempts = 4

// VarsMutation modifies a run's scaffold vars under the per-run vars lock.
// Returning false skips the write; returning an error aborts the mutation.
type VarsMutation func(ctx context.Context, run *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error)

// Stamp applies mutate to a run's scaffold vars under the per-run vars
// lock, retrying the read-modify-write when another writer bumps the revision.
// It returns the run as of the commit, or as loaded when mutate declined. The
// project dir stamped beside the row is derived from the run's session.
func (m *Variables) Stamp(ctx context.Context, runID string, mutate VarsMutation) (*api.WorkflowRun, error) {
	return m.stamp(ctx, runID, "", mutate)
}

// StampInProject is Stamp for callers that carry the project dir
// from their request rather than reading it back off the session.
func (m *Variables) StampInProject(ctx context.Context, runID, projectDir string, mutate VarsMutation) (*api.WorkflowRun, error) {
	return m.stamp(ctx, runID, projectDir, mutate)
}

// StampLocked is Stamp for callers whose critical section is wider
// than the write itself and that already hold the run's vars lock. It still
// loads the run and vars itself, so the caller cannot supply a stale revision
// even when it loaded the run earlier for its own decisions.
func (m *Variables) StampLocked(ctx context.Context, runID string, mutate VarsMutation) (*api.WorkflowRun, error) {
	return m.stampLocked(ctx, runID, "", mutate)
}

func (m *Variables) stamp(ctx context.Context, runID, projectDir string, mutate VarsMutation) (*api.WorkflowRun, error) {
	run, _, err := m.stampWithStatus(ctx, runID, projectDir, mutate)
	return run, err
}

func (m *Variables) stampWithStatus(ctx context.Context, runID, projectDir string, mutate VarsMutation) (*api.WorkflowRun, bool, error) {
	if m == nil || m.reads == nil || m.writes == nil || mutate == nil {
		return nil, false, nil
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, false, nil
	}
	unlock := m.Lock(runID)
	defer unlock()
	return m.stampLockedWithStatus(ctx, runID, projectDir, mutate)
}

func (m *Variables) stampLocked(ctx context.Context, runID, projectDir string, mutate VarsMutation) (*api.WorkflowRun, error) {
	run, _, err := m.stampLockedWithStatus(ctx, runID, projectDir, mutate)
	return run, err
}

func (m *Variables) stampLockedWithStatus(ctx context.Context, runID, projectDir string, mutate VarsMutation) (*api.WorkflowRun, bool, error) {
	if m == nil || m.reads == nil || m.writes == nil || mutate == nil {
		return nil, false, nil
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, false, nil
	}
	var lastConflict error
	for attempt := 0; attempt < runVarsCommitAttempts; attempt++ {
		run, err := m.reads.Get(ctx, runID)
		if errors.Is(err, ErrNotFound) {
			// A run canceled underneath a background stamp has no row to write.
			return nil, false, nil
		}
		if err != nil || run == nil {
			return nil, false, err
		}
		vars, err := m.reads.GetScaffoldVars(ctx, runID)
		if err != nil {
			return nil, false, err
		}
		next, changed, err := mutate(ctx, run, vars)
		if err != nil {
			return nil, false, err
		}
		if !changed {
			return run, false, nil
		}
		dir := projectDir
		if strings.TrimSpace(dir) == "" {
			dir = m.projectDirForSession(ctx, run.SessionID)
		}
		err = m.writes.UpdateVars(ctx, run, dir, next)
		if err == nil {
			return run, true, nil
		}
		if !errors.Is(err, ErrRevisionConflict) {
			return nil, false, err
		}
		lastConflict = err
	}
	return nil, false, lastConflict
}

// StampPhaseEntry applies a phase-entry bookkeeping mutation only while the
// stored run still matches run.Revision and run.CurrentPhase, carrying the
// committed phase-wake record to the new revision in the same transaction.
// It updates *run only when this call actually committed a write.
func (m *Variables) StampPhaseEntry(ctx context.Context, run *api.WorkflowRun, mutate VarsMutation) (bool, error) {
	if m == nil || run == nil || mutate == nil {
		return false, nil
	}
	expectedRev := run.Revision
	expectedPhase := strings.TrimSpace(run.CurrentPhase)
	updated, committed, err := m.stampWithStatus(ctx, run.ID, "", func(ctx context.Context, current *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		if current == nil || current.Status != api.WorkflowRunStatusRunning {
			return vars, false, nil
		}
		if expectedRev > 0 && current.Revision != expectedRev {
			return vars, false, nil
		}
		if expectedPhase != "" && strings.TrimSpace(current.CurrentPhase) != expectedPhase {
			return vars, false, nil
		}
		next, changed, err := mutate(ctx, current, vars)
		if err != nil || !changed {
			return vars, false, err
		}
		return CarryPhaseWakeRevision(next, current), true, nil
	})
	if err != nil {
		return false, err
	}
	if committed && updated != nil {
		*run = *updated
	}
	return committed, nil
}

// StampTopologyStages records completed topology stages in one transaction,
// requiring worker IDs for every stage and skipping any stage whose worker is
// already closed or superseded.
func (m *Variables) StampTopologyStages(ctx context.Context, runID string, outputs map[string]string, workerIDs map[string][]string, designForkCriterion string) (*api.WorkflowRun, error) {
	if m == nil || m.reads == nil || m.writes == nil {
		return nil, nil
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, nil
	}
	unlock := m.Lock(runID)
	defer unlock()
	var lastConflict error
	for attempt := 0; attempt < runVarsCommitAttempts; attempt++ {
		run, err := m.reads.Get(ctx, runID)
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		if err != nil || run == nil {
			return nil, err
		}
		if err := RefuseEnded(run); err != nil {
			return nil, err
		}
		vars, err := m.reads.GetScaffoldVars(ctx, runID)
		if err != nil {
			return nil, err
		}
		dir := m.projectDirForSession(ctx, run.SessionID)
		err = m.writes.UpdateTopologyVars(ctx, run, dir, vars, outputs, workerIDs, designForkCriterion)
		if err == nil {
			return run, nil
		}
		if !errors.Is(err, ErrRevisionConflict) {
			return nil, err
		}
		lastConflict = err
	}
	return nil, lastConflict
}

// projectDirForSession resolves the workspace path stamped beside the vars row.
func (m *Variables) projectDirForSession(ctx context.Context, sessionID string) string {
	if m == nil || m.sessions == nil {
		return ""
	}
	sess, err := m.sessions.Get(ctx, strings.TrimSpace(sessionID))
	if err != nil || sess == nil {
		return ""
	}
	return sess.WorkspacePath
}

// Set replaces the vars blob wholesale under the lock, for callers that
// compute a complete replacement from the run alone.
func (m *Variables) Set(ctx context.Context, runID string, vars map[string]any) (*api.WorkflowRun, error) {
	return m.Stamp(ctx, runID, func(context.Context, *api.WorkflowRun, map[string]any) (map[string]any, bool, error) {
		return vars, true, nil
	})
}

func (m *Variables) Forget(runID string) {
	if m != nil {
		m.guards.Delete(runID)
	}
}
