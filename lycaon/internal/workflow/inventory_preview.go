package workflow

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/policycode"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/pkg/api"
)

// ScopedInventory is the part of a run's scanner inventory one reader sees.
type ScopedInventory struct {
	Scans []api.CodeScan
	// Revision names this part; PreviewAccounting accepts it for the same scope.
	Revision string
	// Withheld reports that findings of the root were dropped for this reader.
	Withheld bool
}

// InventoryPreview is one reader's accounting of one root in a workflow run.
type InventoryPreview struct {
	ScopedInventory
	PassID           string
	WorkflowRevision int64
	ScopeComplete    bool
	IsSubtotal       bool
	Groups           []InventoryAccountRow
}

func scopeInventory(inventory workflowreview.RunInventory, scope scanfindings.InventoryScope) (ScopedInventory, error) {
	scans, withheld := scope.Scans(inventory.Scans)
	revision, err := scanfindings.InventoryRevision(scans)
	return ScopedInventory{Scans: scans, Revision: revision, Withheld: withheld}, err
}

// RunInventory reads the session's active run as scope sees it. It reports
// false outside a run and while the run's scans are still settling.
func (m *InventoryAccounting) RunInventory(ctx context.Context, sessionID string, scope scanfindings.InventoryScope) (ScopedInventory, bool, error) {
	if m == nil || m.Runs == nil || m.Coverage == nil || m.Coverage.Inventory == nil {
		return ScopedInventory{}, false, nil
	}
	run, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil || run == nil {
		return ScopedInventory{}, false, err
	}
	inventory, err := workflowreview.LoadRunInventory(ctx, m.Coverage.Inventory, run.ID)
	if err != nil || !inventory.Settled {
		return ScopedInventory{}, false, err
	}
	scoped, err := scopeInventory(inventory, scope)
	return scoped, err == nil, err
}

// PreviewAccounting computes the read-only accounting of the part of the
// session's active run that scope sees. It records nothing.
func (m *InventoryAccounting) PreviewAccounting(ctx context.Context, sessionID string, scope scanfindings.InventoryScope, selector scanfindings.SetAside, expectedRevision string) (InventoryPreview, error) {
	notInWorkflow := &toolrejection.ToolReject{
		Code: policycode.ScanAccountingNotInWorkflow,
		Data: map[string]any{"reason": "no_active_workflow_run"},
	}
	if m == nil || m.Runs == nil {
		return InventoryPreview{}, notInWorkflow
	}
	run, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil {
		return InventoryPreview{}, err
	}
	if run == nil {
		return InventoryPreview{}, notInWorkflow
	}
	unlock := m.Vars.Lock(run.ID)
	defer unlock()
	run, err = m.Runs.Get(ctx, run.ID)
	if err != nil {
		return InventoryPreview{}, err
	}
	if m.Coverage == nil || m.Coverage.Inventory == nil {
		return InventoryPreview{}, fmt.Errorf("workflow scan ledger unavailable")
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return InventoryPreview{}, err
	}
	inventory, err := workflowreview.LoadRunInventory(ctx, m.Coverage.Inventory, run.ID)
	if err != nil {
		return InventoryPreview{}, err
	}
	if !inventory.Settled {
		return InventoryPreview{}, &toolrejection.ToolReject{Code: workflowreview.SubmitVerdictScansPendingCode}
	}
	scoped, err := scopeInventory(inventory, scope)
	if err != nil {
		return InventoryPreview{}, err
	}
	if expectedRevision != "" && expectedRevision != scoped.Revision {
		return InventoryPreview{}, &toolrejection.ToolReject{
			Code: policycode.ScanInventoryStale,
			Data: map[string]any{"inventory_revision": scoped.Revision},
		}
	}
	verdicts, err := workflowpresentation.ReviewVerdicts(ctx, m.Verdicts, run, manifest)
	if err != nil {
		return InventoryPreview{}, err
	}
	var linked []string
	for _, claim := range workflowpresentation.ReconcileClaims(verdicts) {
		linked = append(linked, claim.ScanGroupIDs...)
	}
	// Verdicts and candidates account for the whole run, so they are judged
	// against it and only the reported rows are scoped.
	account := scanfindings.AccountInventory(inventory.Groups, linked, workflowpresentation.RunSetAsides(verdicts))
	candidate, _, err := m.candidateInventory(ctx, run, manifest, inventory)
	if err != nil {
		return InventoryPreview{}, err
	}
	out := InventoryPreview{
		ScopedInventory:  scoped,
		WorkflowRevision: run.Revision,
		ScopeComplete:    !scoped.Withheld && (len(scoped.Scans) > 0 || len(inventory.Scans) == 0),
		Groups:           accountRows(scanfindings.InventoryGroups(scanfindings.InventoryFindings(scoped.Scans)), account, candidate, selector),
	}
	for _, sc := range scoped.Scans {
		if out.PassID == "" {
			out.PassID = sc.AssessmentID
		}
		out.ScopeComplete = out.ScopeComplete && sc.CoverageStatus == api.ScanCoverageComplete
	}
	out.IsSubtotal = !out.ScopeComplete || len(scoped.Scans) < len(inventory.Scans)
	return out, nil
}
