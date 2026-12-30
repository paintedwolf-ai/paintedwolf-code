package phases

import (
	"context"
	"errors"
	"fmt"
	"time"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) ActivateInitial(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, projectDir string, wake bool, cancelPreceding func()) (*api.WorkflowRun, error) {
	if err := m.checkAskPhase(ctx, run, manifest, run.CurrentPhase, inAskRound(ctx)); err != nil {
		if runstate.IsAmbientRun(run) && errors.Is(err, runstate.ErrAskWorkflowRequiresAgent) {
			return run, nil
		}
		return nil, err
	}
	if run.Status == api.WorkflowRunStatusComplete {
		if m.Settlement != nil {
			if _, err := m.Settlement.ReconcileRun(ctx, run.ID); err != nil {
				return run, err
			}
		}
		return run, nil
	}
	def, err := manifest.CurrentPhase(run)
	if err != nil {
		return nil, err
	}
	if def.Terminal && !run.Status.IsTerminal() {
		vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
		if err != nil {
			return nil, err
		}
		now := time.Now().UTC()
		runstate.CompleteTerminalPhaseEntry(run, def, now)
		run.UpdatedAt = now
		boundary := runstate.NewCommandBoundary(run, run.Revision, "completed", run.CurrentPhase, "")
		run.EndMessageID = boundary.ID
		if err := m.Journal.CommitMessages(ctx, run, "activate_initial_terminal", struct{}{}, vars, []api.Message{boundary}, "", runstate.WorkerMutation{}, nil); err != nil {
			return nil, err
		}
		if m.Settlement != nil {
			if _, err := m.Settlement.ReconcileRun(ctx, run.ID); err != nil {
				return run, err
			}
		}
		return run, nil
	}
	if def, ok := manifest.PhaseByID(run.CurrentPhase); ok && !run.Status.IsTerminal() {
		if m.Runs == nil {
			return nil, fmt.Errorf("workflow run store unavailable for initial phase entry %s", run.ID)
		}
		var unlock func()
		if m.Vars != nil {
			unlock = m.Vars.Lock(run.ID)
		}
		current, getErr := m.Runs.Get(ctx, run.ID)
		var vars map[string]any
		var varsErr error
		if getErr == nil && current != nil {
			vars, varsErr = m.Runs.GetScaffoldVars(ctx, current.ID)
		}
		if unlock != nil {
			unlock()
		}
		if getErr != nil {
			return nil, getErr
		}
		if varsErr != nil {
			return nil, varsErr
		}
		if current != nil && !current.Status.IsTerminal() && current.CurrentPhase == run.CurrentPhase {
			run = current
			entryID := runstate.PhaseWakeFromVars(vars, run).EntryID
			if entryID <= 0 {
				return nil, fmt.Errorf("missing committed phase entry identity for run %s phase %s", run.ID, run.CurrentPhase)
			}
			if err := m.Entries.Trigger(ctx, run, entryID, projectDir, def); err != nil {
				return nil, err
			}
			if m.PhaseEnterHook != nil {
				if err := m.PhaseEnterHook(ctx, &RunContext{
					SessionID:       run.SessionID,
					RunID:           run.ID,
					EntryID:         entryID,
					WorkflowID:      run.WorkflowID,
					WorkflowVersion: run.WorkflowVersion,
					Phase:           run.CurrentPhase,
					PreviousPhase:   "",
				}, def); err != nil {
					return nil, err
				}
			}
		}
	}
	var advanced *api.WorkflowRun
	var advancedEntryID int64
	if m.Settlement != nil {
		advanced, advancedEntryID, err = m.Settlement.ReconcileInitial(ctx, run.ID, cancelPreceding)
	} else {
		advanced, err = m.TryAutoAdvanceThroughCommittedGates(ctx, run.ID, len(manifest.Phases))
	}
	if err != nil {
		return nil, err
	}
	if advanced != nil {
		run = advanced
	}
	// Human starts receive a single initial-phase wake through the shared wake place.
	if wake && run.Status == api.WorkflowRunStatusRunning && m.Settlement != nil {
		if err := m.Settlement.WakePhase(ctx, run, advancedEntryID); err != nil {
			return run, err
		}
	}
	return run, nil
}
