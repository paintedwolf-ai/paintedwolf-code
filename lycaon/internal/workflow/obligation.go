package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type Obligations struct {
	Runs     runstate.RunsRepository
	Vars     *runstate.Variables
	Resolver *catalog.Resolver
	Phases   *workflowphases.Service
	Kinds    map[string]ObligationKind
}

// ObligationKind identifies one host-observed phase wait.
type ObligationKind interface {
	Kind() string
	// ValidateParams checks declared parameters.
	ValidateParams(params map[string]any) error
	// OnPhaseEnter starts or adopts run-bound work for one committed phase entry.
	OnPhaseEnter(ctx context.Context, run *api.WorkflowRun, entryID int64, projectDir string, params map[string]any) error
	// Status reports run-scoped ledger state for the obligation phase declares.
	Status(ctx context.Context, workflowRunID, phase string) (api.WorkflowRunObligation, error)
}

// Register adds a kind to the obligation registry.
func (m *Obligations) Register(kind ObligationKind) {
	if m == nil || kind == nil || strings.TrimSpace(kind.Kind()) == "" {
		return
	}
	if m.Kinds == nil {
		m.Kinds = map[string]ObligationKind{}
	}
	m.Kinds[kind.Kind()] = kind
}

// ObligationParams returns the parameters a run's phase declares for an
// obligation kind. The phase is named, not read from the run, so a status read
// racing a phase advance still resolves the phase it was asked about.
func (m *Obligations) ObligationParams(ctx context.Context, workflowRunID, phaseID, kind string) (map[string]any, error) {
	run, err := m.Runs.Get(ctx, workflowRunID)
	if err != nil {
		return nil, err
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return nil, err
	}
	phase, ok := manifest.PhaseForRun(run, phaseID)
	if !ok {
		return nil, fmt.Errorf("workflow phase %q unavailable", phaseID)
	}
	for _, obligation := range phase.OnEnter.Obligations {
		if obligation.Kind == kind {
			return obligation.Params, nil
		}
	}
	return nil, fmt.Errorf("workflow phase %q has no %q obligation", phase.ID, kind)
}

// EntryID returns the committed phase-entry identity for workflowRunID when the
// run is in phaseID. legacy is true only for genuine legacy rows that predate
// phase_wake; a mismatched phase returns (0, false, nil) so callers never fall
// through to run-wide legacy results.
func (m *Obligations) EntryID(ctx context.Context, workflowRunID, phaseID string) (int64, bool, error) {
	if m == nil || m.Runs == nil {
		return 0, true, nil
	}
	run, err := m.Runs.Get(ctx, strings.TrimSpace(workflowRunID))
	if err != nil {
		return 0, false, err
	}
	if run == nil {
		return 0, false, nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return 0, false, err
	}
	if !runstate.HasPhaseWakeVar(vars) {
		return 0, true, nil
	}
	wake, ok := runstate.CommittedPhaseWakeFromVars(vars, run)
	if !ok {
		return 0, false, nil
	}
	if phaseID = strings.TrimSpace(phaseID); phaseID != "" && wake.Phase != phaseID {
		return 0, false, nil
	}
	return wake.EffectiveObligationEntryID(), false, nil
}

// RecordObligationTerminal refreshes a gate after ledger work settles.
func (m *Obligations) RecordObligationTerminal(ctx context.Context, workflowRunID, kind string) error {
	if m == nil {
		return nil
	}
	runID := strings.TrimSpace(workflowRunID)
	kind = strings.TrimSpace(kind)
	if runID == "" || kind == "" {
		return nil
	}
	run, err := m.Runs.Get(ctx, runID)
	if errors.Is(err, runstate.ErrNotFound) {
		return nil
	}
	if err != nil || run == nil {
		return err
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return err
	}
	def, err := manifest.CurrentPhase(run)
	if err != nil {
		return err
	}
	if !workflowdef.PhaseHasGate(def, workflowdef.ObligationGateLeaf(kind)) {
		return nil
	}
	if err := m.stampObligationVars(ctx, run, 0, def); err != nil {
		return err
	}
	_, err = m.Phases.TryAutoAdvance(ctx, run.ID)
	return err
}

// stampObligationFailed settles work that failed before enqueue.
func (m *Obligations) stampObligationFailed(ctx context.Context, run *api.WorkflowRun, entryID, obligationEntryID int64, phaseID, kind string, cause error) error {
	if m == nil || run == nil || cause == nil {
		return nil
	}
	summary := map[string]any{
		"status": api.ObligationStatusFailed,
		"error":  strings.TrimSpace(cause.Error()),
	}
	if obligationEntryID <= 0 {
		obligationEntryID = entryID
	}
	if obligationEntryID > 0 {
		summary["entry_id"] = obligationEntryID
	}
	_, _, err := m.Vars.StampForPhaseEntry(ctx, run.ID, entryID, phaseID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		return runstate.SetHostVar(vars, runstate.ObligationsVarKey+"."+kind, summary), true, nil
	})
	return err
}

// stampObligationVars refreshes phase obligation summaries only when changed.
func (m *Obligations) stampObligationVars(ctx context.Context, run *api.WorkflowRun, entryID int64, def workflowdef.PhaseDef) error {
	if m == nil || run == nil || !def.HasOnEnterObligations() {
		return nil
	}
	_, _, err := m.Vars.StampForPhaseEntry(ctx, run.ID, entryID, def.ID, func(ctx context.Context, current *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		effectiveEntryID := entryID
		if wake, ok := runstate.CommittedPhaseWakeFromVars(vars, current); ok {
			if eff := wake.EffectiveObligationEntryID(); eff > 0 {
				effectiveEntryID = eff
			}
		}
		changed := false
		for _, ob := range def.OnEnter.Obligations {
			kind := m.Kinds[ob.Kind]
			if kind == nil {
				continue
			}
			status, err := kind.Status(ctx, current.ID, def.ID)
			if err != nil {
				return nil, false, err
			}
			summary := obligationSummaryVar(status, effectiveEntryID)
			if status.Status == api.ObligationStatusEmpty && conditions.ObligationFailedInVars(vars, ob.Kind) {
				// Keep failures that have no ledger row.
				continue
			}
			if obligationSummariesEqual(existingObligationSummary(vars, ob.Kind), summary) {
				continue
			}
			vars = runstate.SetHostVar(vars, runstate.ObligationsVarKey+"."+ob.Kind, summary)
			changed = true
		}
		return vars, changed, nil
	})
	return err
}

func existingObligationSummary(vars map[string]any, kind string) map[string]any {
	raw, ok := vars[runstate.ObligationsVarKey].(map[string]any)
	if !ok {
		return nil
	}
	existing, _ := raw[kind].(map[string]any)
	return existing
}

func obligationSummariesEqual(a, b map[string]any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	aj, aErr := json.Marshal(a)
	bj, bErr := json.Marshal(b)
	if aErr != nil || bErr != nil {
		return false
	}
	return bytes.Equal(aj, bj)
}

// obligationSummaryVar flattens detail beside status, error, and effective entry_id.
func obligationSummaryVar(status api.WorkflowRunObligation, effectiveEntryID int64) map[string]any {
	out := map[string]any{}
	for k, v := range status.Detail {
		if k == "status" || k == "error" || k == "entry_id" {
			continue
		}
		out[k] = v
	}
	out["status"] = status.Status
	if strings.TrimSpace(status.Error) != "" {
		out["error"] = strings.TrimSpace(status.Error)
	}
	if effectiveEntryID > 0 {
		out["entry_id"] = effectiveEntryID
	}
	return out
}

// ObligationsFromVars returns the host-stamped obligation summaries for injects.
func ObligationsFromVars(vars map[string]any) map[string]any {
	raw, ok := vars[runstate.ObligationsVarKey].(map[string]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	return raw
}

// TriggerOnEnter starts phase obligation work and refreshes summary vars.
// A failed write for a still-current obligation failure is surfaced so
// reconciliation can recover it; a failed summary-var write after work has
// already started is logged without failing the phase start.
func (m *Obligations) TriggerOnEnter(ctx context.Context, run *api.WorkflowRun, entryID int64, projectDir string, def workflowdef.PhaseDef) error {
	return m.runOnEnter(ctx, run, entryID, projectDir, def, false)
}

// EnsureOnEnter ensures phase obligation work is started once per committed
// entry during reconciliation/recovery, skipping kinds whose ledger status is
// already non-empty or whose enqueue failure is already stamped for this entry.
func (m *Obligations) EnsureOnEnter(ctx context.Context, run *api.WorkflowRun, entryID int64, projectDir string, def workflowdef.PhaseDef) error {
	return m.runOnEnter(ctx, run, entryID, projectDir, def, true)
}

type staleAdmissionError interface {
	StaleObligationAdmission() bool
}

func isStaleObligationAdmission(err error) bool {
	var stale staleAdmissionError
	return errors.As(err, &stale) && stale.StaleObligationAdmission()
}

func (m *Obligations) entryCurrent(ctx context.Context, runID, phaseID string, expectedEntryID, expectedObligationEntryID int64) (bool, error) {
	if m == nil || m.Runs == nil {
		return true, nil
	}
	current, err := m.Runs.Get(ctx, strings.TrimSpace(runID))
	if err != nil {
		return false, err
	}
	if current == nil || current.Status != api.WorkflowRunStatusRunning {
		return false, nil
	}
	if phaseID = strings.TrimSpace(phaseID); phaseID != "" && strings.TrimSpace(current.CurrentPhase) != phaseID {
		return false, nil
	}
	if expectedEntryID <= 0 && expectedObligationEntryID <= 0 {
		return true, nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, current.ID)
	if err != nil {
		return false, err
	}
	if !runstate.HasPhaseWakeVar(vars) {
		return true, nil
	}
	wake, ok := runstate.CommittedPhaseWakeFromVars(vars, current)
	if !ok {
		return false, nil
	}
	if expectedEntryID > 0 && wake.EntryID != expectedEntryID {
		return false, nil
	}
	if expectedObligationEntryID > 0 && wake.EffectiveObligationEntryID() != expectedObligationEntryID {
		return false, nil
	}
	return true, nil
}

// GuardAdmission serializes the run-liveness and entry-identity check with the
// caller's short durable admission callback using the session-level lineage
// mutex ordered strictly outside the per-run vars mutex.
// Lock order: LockSession(sessionID) -> Lock(runID) -> downstream admission
// mutex; all locks are released before preemption, dispatch, or waits.
func (m *Obligations) GuardAdmission(ctx context.Context, sessionID, runID, phaseID string, physicalEntryID, obligationEntryID int64, admit func(context.Context) error) (bool, error) {
	if m == nil || m.Runs == nil {
		if admit == nil {
			return true, nil
		}
		return true, admit(ctx)
	}
	sessionID = strings.TrimSpace(sessionID)
	runID = strings.TrimSpace(runID)
	if m.Vars != nil {
		if sessionID != "" {
			unlockSession := m.Vars.LockSessionOnce(sessionID)
			defer unlockSession()
		}
		if runID != "" {
			unlock := m.Vars.LockOnce(runID)
			defer unlock()
		}
	}
	current, err := m.entryCurrent(ctx, runID, phaseID, physicalEntryID, obligationEntryID)
	if err != nil || !current {
		return false, err
	}
	if admit == nil {
		return true, nil
	}
	return true, admit(ctx)
}

func (m *Obligations) runOnEnter(ctx context.Context, run *api.WorkflowRun, entryID int64, projectDir string, def workflowdef.PhaseDef, skipStarted bool) error {
	if m == nil || run == nil || !def.HasOnEnterObligations() {
		return nil
	}
	var currentVars map[string]any
	if m.Runs != nil {
		v, err := m.Runs.GetScaffoldVars(ctx, run.ID)
		if err != nil {
			return fmt.Errorf("read workflow vars before phase obligations: %w", err)
		}
		currentVars = v
	}
	obligationEntryID := entryID
	if wake, ok := runstate.CommittedPhaseWakeFromVars(currentVars, run); ok {
		obligationEntryID = wake.EffectiveObligationEntryID()
	}
	var firstErr error
	for _, ob := range def.OnEnter.Obligations {
		kind := m.Kinds[ob.Kind]
		if kind == nil {
			slog.WarnContext(ctx, "workflow phase declares unregistered obligation kind; gate will hold",
				"run_id", run.ID, "phase", def.ID, "kind", ob.Kind)
			continue
		}
		if skipStarted {
			status, statusErr := kind.Status(ctx, run.ID, def.ID)
			if statusErr != nil {
				return fmt.Errorf("read %s obligation status before ensuring work: %w", ob.Kind, statusErr)
			}
			if status.Status != api.ObligationStatusEmpty {
				continue
			}
			if conditions.ObligationFailedInVars(currentVars, ob.Kind) {
				continue
			}
		}
		if current, curErr := m.entryCurrent(ctx, run.ID, def.ID, entryID, obligationEntryID); curErr != nil {
			return curErr
		} else if !current {
			return nil
		}
		enterCtx := scan.WithWorkflowAdmissionGuard(ctx, func(admitCtx context.Context, admit func(context.Context) error) (bool, error) {
			return m.GuardAdmission(admitCtx, run.SessionID, run.ID, def.ID, entryID, obligationEntryID, admit)
		})
		if err := kind.OnPhaseEnter(enterCtx, run, obligationEntryID, projectDir, ob.Params); err != nil {
			if isStaleObligationAdmission(err) {
				return nil
			}
			if stampErr := m.stampObligationFailed(ctx, run, entryID, obligationEntryID, def.ID, ob.Kind, err); stampErr != nil {
				slog.WarnContext(ctx, "persist failed workflow phase obligation",
					"run_id", run.ID, "phase", def.ID, "kind", ob.Kind, "error", stampErr)
				if firstErr == nil {
					firstErr = stampErr
				}
			}
		}
	}
	if err := m.stampObligationVars(ctx, run, entryID, def); err != nil {
		slog.WarnContext(ctx, "refresh workflow phase obligation summary",
			"run_id", run.ID, "phase", def.ID, "entry_id", entryID, "error", err)
	}
	return firstErr
}

// Status returns current host waits.
func (m *Obligations) Status(ctx context.Context, run *api.WorkflowRun, def workflowdef.PhaseDef) []api.WorkflowRunObligation {
	if m == nil || run == nil || !def.HasOnEnterObligations() {
		return nil
	}
	out := make([]api.WorkflowRunObligation, 0, len(def.OnEnter.Obligations))
	for _, ob := range def.OnEnter.Obligations {
		kind := m.Kinds[ob.Kind]
		if kind == nil {
			out = append(out, api.WorkflowRunObligation{
				Kind: ob.Kind, Status: api.ObligationStatusPending, Error: "obligation kind not registered",
			})
			continue
		}
		status, err := kind.Status(ctx, run.ID, def.ID)
		if err != nil {
			out = append(out, api.WorkflowRunObligation{
				Kind: ob.Kind, Status: api.ObligationStatusPending, Error: err.Error(),
			})
			continue
		}
		status.Kind = ob.Kind
		out = append(out, status)
	}
	return out
}
