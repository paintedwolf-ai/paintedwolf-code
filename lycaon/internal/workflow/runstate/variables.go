package runstate

import (
	"context"
	"database/sql"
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
	AcknowledgeWake(context.Context, *api.WorkflowRun, map[string]any) error
	UpdateTopologyVars(context.Context, *api.WorkflowRun, string, map[string]any, map[string]string, map[string][]string, string) error
	ActiveVarsTx(context.Context, *sql.Tx, string) (*api.WorkflowRun, map[string]any, error)
	UpdateVarsTx(context.Context, *sql.Tx, *api.WorkflowRun, map[string]any) error
}

type Variables struct {
	reads         VarsReader
	writes        VarsWriter
	sessions      Sessions
	guards        sync.Map
	sessionGuards sync.Map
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

// LockSession acquires a per-session mutex ordered strictly outside per-run
// Lock/LockOnce so lineage-wide SQL cancellations (CancelActiveRootWorkflowLineage
// and CancelActiveWorkflowLineage) serialize with child-run obligation admission
// without blocking unrelated sessions.
func (m *Variables) LockSession(sessionID string) func() {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return func() {}
	}
	value, _ := m.sessionGuards.LoadOrStore(sessionID, &sync.Mutex{})
	mutex := value.(*sync.Mutex)
	mutex.Lock()
	return mutex.Unlock
}

func (m *Variables) LockSessionOnce(sessionID string) func() {
	unlock := m.LockSession(sessionID)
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

// StampLocked is Stamp for callers whose critical section is wider
// than the write itself and that already hold the run's vars lock. It still
// loads the run and vars itself, so the caller cannot supply a stale revision
// even when it loaded the run earlier for its own decisions.
func (m *Variables) StampLocked(ctx context.Context, runID string, mutate VarsMutation) (*api.WorkflowRun, error) {
	run, _, err := m.stampLocked(ctx, runID, "", mutate)
	return run, err
}

// StampActiveTx applies mutate to the vars of a session's active run inside the
// caller's transaction, which alone writes the run, so nothing is retried. It
// returns no run when the session has none.
func (m *Variables) StampActiveTx(ctx context.Context, tx *sql.Tx, sessionID string, mutate VarsMutation) (*api.WorkflowRun, error) {
	run, vars, err := m.writes.ActiveVarsTx(ctx, tx, sessionID)
	if err != nil || run == nil {
		return nil, err
	}
	next, changed, err := mutate(ctx, run, vars)
	if err != nil || !changed {
		return run, err
	}
	return run, m.writes.UpdateVarsTx(ctx, tx, run, next)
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
	return m.stampLocked(ctx, runID, projectDir, mutate)
}

func (m *Variables) stampLocked(ctx context.Context, runID, projectDir string, mutate VarsMutation) (*api.WorkflowRun, bool, error) {
	return m.writeVarsLocked(ctx, runID, mutate, func(ctx context.Context, run *api.WorkflowRun, next map[string]any) error {
		dir := projectDir
		if strings.TrimSpace(dir) == "" {
			var err error
			if dir, err = m.projectDirForSession(ctx, run.SessionID); err != nil {
				return err
			}
		}
		return m.writes.UpdateVars(ctx, run, dir, next)
	})
}

// writeVarsLocked applies mutate to the stored variables and hands the result to write.
func (m *Variables) writeVarsLocked(ctx context.Context, runID string, mutate VarsMutation, write func(context.Context, *api.WorkflowRun, map[string]any) error) (*api.WorkflowRun, bool, error) {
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
		err = write(ctx, run, next)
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

// StampForPhaseEntry applies a phase-entry bookkeeping mutation while the
// stored run still stands in expectedEntryID and expectedPhase, retrying
// cleanly across unrelated variable writes in the same phase entry.
// It reports committed == true only when this call actually committed a write.
func (m *Variables) StampForPhaseEntry(ctx context.Context, runID string, expectedEntryID int64, expectedPhase string, mutate VarsMutation) (*api.WorkflowRun, bool, error) {
	if m == nil || mutate == nil {
		return nil, false, nil
	}
	phase := strings.TrimSpace(expectedPhase)
	return m.stampWithStatus(ctx, runID, "", func(ctx context.Context, current *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		if current == nil || current.Status != api.WorkflowRunStatusRunning {
			return vars, false, nil
		}
		if phase != "" && strings.TrimSpace(current.CurrentPhase) != phase {
			return vars, false, nil
		}
		if expectedEntryID > 0 && PhaseWakeFromVars(vars, current).EntryID != expectedEntryID {
			return vars, false, nil
		}
		return mutate(ctx, current, vars)
	})
}

// AcknowledgePhaseWake records that the coordinator was told of the phase entry
// entryID. The revision of the run stays as it is.
func (m *Variables) AcknowledgePhaseWake(ctx context.Context, runID string, entryID int64, phase string) error {
	if m == nil || m.writes == nil {
		return nil
	}
	unlock := m.Lock(runID)
	defer unlock()
	_, _, err := m.writeVarsLocked(ctx, runID, func(_ context.Context, current *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		if current.Status != api.WorkflowRunStatusRunning {
			return vars, false, nil
		}
		updated, changed := ClearPhaseWakeOwed(vars, current, entryID, phase)
		return updated, changed, nil
	}, m.writes.AcknowledgeWake)
	return err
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
			return nil, NotWritten(err)
		}
		if err := RefuseEnded(run); err != nil {
			return nil, err
		}
		vars, err := m.reads.GetScaffoldVars(ctx, runID)
		if err != nil {
			return nil, NotWritten(err)
		}
		dir, err := m.projectDirForSession(ctx, run.SessionID)
		if err != nil {
			return nil, NotWritten(err)
		}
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
func (m *Variables) projectDirForSession(ctx context.Context, sessionID string) (string, error) {
	if m == nil || m.sessions == nil {
		return "", nil
	}
	sess, err := m.sessions.Get(ctx, strings.TrimSpace(sessionID))
	if err != nil || sess == nil {
		return "", err
	}
	return sess.WorkspacePath, nil
}

func (m *Variables) Forget(runID string) {
	if m != nil {
		m.guards.Delete(runID)
	}
}
