package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// InventoryAccounting answers scan_query's accounting views from a run's
// accepted evidence and its latest candidate submission.
type InventoryAccounting struct {
	Runs            runstate.RunsRepository
	Vars            *runstate.Variables
	Resolver        *workflowcatalog.Resolver
	TranscriptStore reviewTranscript
	Coverage        *workflowreview.Coverage
	Verdicts        *workflowreview.Verdicts
}

// ScanAccountingNotInWorkflowCode rejects scan_accounting() when the session
// has no active workflow run.
const ScanAccountingNotInWorkflowCode = "SCAN_ACCOUNTING_NOT_IN_WORKFLOW"

// InventoryAccountRow is one group's accounting status in a workflow run.
type InventoryAccountRow struct {
	ID             string `json:"id"`
	Status         string `json:"status"`
	Selected       bool   `json:"selected"`
	Locationless   bool   `json:"locationless"`
	Candidate      bool   `json:"candidate"`
	MixedLocations bool   `json:"mixed_locations"`
}

// InventoryAccountingResult is the typed result of scan accounting preview.
type InventoryAccountingResult struct {
	PassID                 string                  `json:"-"`
	ScopeComplete          bool                    `json:"-"`
	IsSubtotal             bool                    `json:"-"`
	ScanIDs                []string                `json:"scan_ids"`
	InventoryRevision      string                  `json:"inventory_revision"`
	WorkflowRevision       int64                   `json:"workflow_revision"`
	TotalGroups            int                     `json:"total_groups"`
	CandidateState         string                  `json:"candidate_state"`
	CandidateGroups        int                     `json:"candidate_groups"`
	MixedLocationGroups    int                     `json:"mixed_location_groups"`
	AcceptedClaimGroups    int                     `json:"accepted_claim_groups"`
	AcceptedSetAsideGroups int                     `json:"accepted_set_aside_groups"`
	UnaccountedGroups      int                     `json:"unaccounted_groups"`
	SelectedGroups         int                     `json:"selected_groups"`
	LocationlessGroups     int                     `json:"locationless_groups"`
	Groups                 []InventoryAccountRow   `json:"groups"`
	Offset                 int                     `json:"offset"`
	NextOffset             *int                    `json:"next_offset,omitempty"`
	Truncated              bool                    `json:"truncated,omitempty"`
	PageContract           tooloutput.PageContract `json:"page_contract"`
}

// PreviewAccounting computes the pure read-only set-aside preview for the
// session's active workflow run under the workflow lock and revision check,
// resolving root scope before computing groups and rows. It records nothing.
func (m *InventoryAccounting) PreviewAccounting(ctx context.Context, sessionID, rootCanonicalPath string, selector scanfindings.SetAside, expectedRevision string) (InventoryAccountingResult, error) {
	if m == nil || m.Runs == nil {
		return InventoryAccountingResult{}, &toolrejection.ToolReject{
			Code: ScanAccountingNotInWorkflowCode,
			Data: map[string]any{"reason": "no_active_workflow_run"},
		}
	}
	run, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil {
		return InventoryAccountingResult{}, err
	}
	if run == nil {
		return InventoryAccountingResult{}, &toolrejection.ToolReject{
			Code: ScanAccountingNotInWorkflowCode,
			Data: map[string]any{"reason": "no_active_workflow_run"},
		}
	}
	unlock := m.Vars.Lock(run.ID)
	defer unlock()
	run, err = m.Runs.Get(ctx, run.ID)
	if err != nil {
		return InventoryAccountingResult{}, err
	}
	if m.Coverage == nil || m.Coverage.Inventory == nil {
		return InventoryAccountingResult{}, fmt.Errorf("workflow scan ledger unavailable")
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return InventoryAccountingResult{}, err
	}
	inventory, err := workflowreview.LoadRunInventory(ctx, m.Coverage.Inventory, run.ID)
	if err != nil {
		return InventoryAccountingResult{}, err
	}
	if !inventory.Settled {
		return InventoryAccountingResult{}, &toolrejection.ToolReject{Code: workflowreview.SubmitVerdictScansPendingCode}
	}
	// Resolve root scope BEFORE computing groups and accounting rows.
	scopedScans := inventory.Scans
	scopeComplete := true
	isSubtotal := false
	if rootCanonicalPath != "" {
		filtered := make([]api.CodeScan, 0, len(inventory.Scans))
		for _, sc := range inventory.Scans {
			if sc.CanonicalPath == rootCanonicalPath {
				filtered = append(filtered, sc)
			} else {
				isSubtotal = true
			}
		}
		scopedScans = filtered
		if len(scopedScans) == 0 && len(inventory.Scans) > 0 {
			scopeComplete = false
			isSubtotal = true
		}
	}
	var passID string
	ids := make([]string, 0, len(scopedScans))
	for _, sc := range scopedScans {
		ids = append(ids, sc.ID)
		if passID == "" && sc.AssessmentID != "" {
			passID = sc.AssessmentID
		}
		if sc.CoverageStatus != api.ScanCoverageComplete {
			scopeComplete = false
			isSubtotal = true
		}
	}
	slices.Sort(ids)
	revision, err := scanfindings.InventoryRevision(scopedScans)
	if err != nil {
		return InventoryAccountingResult{}, err
	}
	if expectedRevision != "" && expectedRevision != revision {
		return InventoryAccountingResult{}, &toolrejection.ToolReject{
			Code: "SCAN_INVENTORY_STALE",
			Data: map[string]any{"inventory_revision": revision},
		}
	}
	scopedGroups := inventory.Groups
	if rootCanonicalPath != "" {
		scopedFindings := scanfindings.InventoryFindings(scopedScans)
		built := scanfindings.GroupFindings(scopedFindings, 10)
		scopedGroups = make([]scanfindings.InventoryGroup, 0, len(built))
		for _, g := range built {
			paths := make([]string, 0, len(g.Locations))
			for _, loc := range g.Locations {
				if loc.URI != "" {
					paths = append(paths, loc.URI)
				}
			}
			scopedGroups = append(scopedGroups, scanfindings.InventoryGroup{
				ID:      g.ID,
				Scanner: g.Scanner,
				Paths:   paths,
			})
		}
	}
	verdicts, err := workflowpresentation.ReviewVerdicts(ctx, m.Verdicts, run, manifest)
	if err != nil {
		return InventoryAccountingResult{}, err
	}
	var linked []string
	for _, claim := range workflowpresentation.ReconcileClaims(verdicts) {
		linked = append(linked, claim.ScanGroupIDs...)
	}
	account := scanfindings.AccountInventory(scopedGroups, linked, workflowpresentation.RunSetAsides(verdicts))
	scopedInventory := inventory
	scopedInventory.Scans = scopedScans
	scopedInventory.Groups = scopedGroups
	candidate, candidateState, err := m.candidateInventory(ctx, run, manifest, scopedInventory)
	if err != nil {
		return InventoryAccountingResult{}, err
	}
	rows := make([]InventoryAccountRow, 0, len(scopedGroups))
	selected, locationless, mixed := 0, 0, 0
	for _, g := range scopedGroups {
		status := "unaccounted"
		if account.Linked[g.ID] {
			status = "accepted_claim"
		} else if _, ok := account.SetAsideBy[g.ID]; ok {
			status = "accepted_set_aside"
		}
		matches := selector.HasSelector() && selector.Selects(g)
		if matches {
			selected++
		}
		if len(g.Paths) == 0 {
			locationless++
		}
		partial := selectorPartlyMatches(selector, g)
		if partial {
			mixed++
		}
		_, candidateAside := candidate.SetAsideBy[g.ID]
		rows = append(rows, InventoryAccountRow{
			ID:             g.ID,
			Status:         status,
			Selected:       matches,
			Locationless:   len(g.Paths) == 0,
			Candidate:      candidate.Linked[g.ID] || candidateAside,
			MixedLocations: partial,
		})
	}
	return InventoryAccountingResult{
		PassID:                 passID,
		ScopeComplete:          scopeComplete,
		IsSubtotal:             isSubtotal,
		ScanIDs:                ids,
		InventoryRevision:      revision,
		WorkflowRevision:       run.Revision,
		TotalGroups:            len(rows),
		CandidateState:         candidateState,
		CandidateGroups:        candidate.LinkedCount() + candidate.SetAsideCount(),
		MixedLocationGroups:    mixed,
		AcceptedClaimGroups:    account.LinkedCount(),
		AcceptedSetAsideGroups: account.SetAsideCount(),
		UnaccountedGroups:      len(account.Unaccounted()),
		SelectedGroups:         selected,
		LocationlessGroups:     locationless,
		Groups:                 rows,
		PageContract:           tooloutput.PageContract{Collection: "groups", Revision: revision},
	}, nil
}

// QueryWorkflowInventory projects accounting from accepted run evidence. A
// selector previews complete group locations without changing their disposition.
func (m *InventoryAccounting) QueryWorkflowInventory(ctx context.Context, sessionID string, args map[string]any) (string, error) {
	for key := range args {
		switch key {
		case "scan_ids", "view", "inventory_revision", "selector", "offset", "limit", "project_dir":
		default:
			return "", &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{"tool": "scan_query", "field": key, "reason": "accounting_requires_complete_inventory"}}
		}
	}
	run, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if run == nil {
		return "", &toolrejection.ToolReject{Code: workflowreview.SubmitVerdictUnavailableCode, Data: map[string]any{"reason": "no_active_workflow_run"}}
	}
	unlock := m.Vars.Lock(run.ID)
	defer unlock()
	run, err = m.Runs.Get(ctx, run.ID)
	if err != nil {
		return "", err
	}
	if m.Coverage == nil || m.Coverage.Inventory == nil {
		return "", fmt.Errorf("workflow scan ledger unavailable")
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return "", err
	}
	inventory, err := workflowreview.LoadRunInventory(ctx, m.Coverage.Inventory, run.ID)
	if err != nil {
		return "", err
	}
	if !inventory.Settled {
		return "", &toolrejection.ToolReject{Code: workflowreview.SubmitVerdictScansPendingCode}
	}
	var ids []string
	for _, scan := range inventory.Scans {
		ids = append(ids, scan.ID)
	}
	slices.Sort(ids)
	var requested []string
	switch supplied := args["scan_ids"].(type) {
	case []string:
		requested = append(requested, supplied...)
	case []any:
		for _, id := range supplied {
			if value, ok := id.(string); ok {
				requested = append(requested, value)
			}
		}
	}
	slices.Sort(requested)
	requested = slices.Compact(requested)
	if !slices.Equal(ids, requested) {
		return "", &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{"field": "scan_ids", "reason": "run_bound_scan_set_required"}}
	}
	revision, err := scanfindings.InventoryRevision(inventory.Scans)
	if err != nil {
		return "", err
	}
	if expected, _ := args["inventory_revision"].(string); expected != "" && expected != revision {
		return "", &toolrejection.ToolReject{Code: "SCAN_INVENTORY_STALE", Data: map[string]any{"inventory_revision": revision}}
	}
	verdicts, err := workflowpresentation.ReviewVerdicts(ctx, m.Verdicts, run, manifest)
	if err != nil {
		return "", err
	}
	var linked []string
	for _, claim := range workflowpresentation.ReconcileClaims(verdicts) {
		linked = append(linked, claim.ScanGroupIDs...)
	}
	account := scanfindings.AccountInventory(inventory.Groups, linked, workflowpresentation.RunSetAsides(verdicts))
	candidate, candidateState, err := m.candidateInventory(ctx, run, manifest, inventory)
	if err != nil {
		return "", err
	}
	selector := scanfindings.SetAside{}
	if raw, ok := args["selector"].(map[string]any); ok {
		selector.Scanner, _ = raw["scanner"].(string)
		if paths, ok := raw["paths"].([]any); ok {
			for _, p := range paths {
				if path, ok := p.(string); ok {
					selector.Paths = append(selector.Paths, path)
				}
			}
		}
	}
	rows := make([]InventoryAccountRow, 0, len(inventory.Groups))
	selected, locationless, mixed := 0, 0, 0
	for _, g := range inventory.Groups {
		status := "unaccounted"
		if account.Linked[g.ID] {
			status = "accepted_claim"
		} else if _, ok := account.SetAsideBy[g.ID]; ok {
			status = "accepted_set_aside"
		}
		matches := selector.HasSelector() && selector.Selects(g)
		if matches {
			selected++
		}
		if len(g.Paths) == 0 {
			locationless++
		}
		partial := selectorPartlyMatches(selector, g)
		if partial {
			mixed++
		}
		_, candidateAside := candidate.SetAsideBy[g.ID]
		rows = append(rows, InventoryAccountRow{g.ID, status, matches, len(g.Paths) == 0, candidate.Linked[g.ID] || candidateAside, partial})
	}
	offset := max(0, inventoryInt(args, "offset", 0))
	offset = min(offset, len(rows))
	end := min(offset+min(max(1, inventoryInt(args, "limit", 50)), 100), len(rows))
	out := InventoryAccountingResult{
		ScanIDs:                ids,
		InventoryRevision:      revision,
		WorkflowRevision:       run.Revision,
		TotalGroups:            len(rows),
		CandidateState:         candidateState,
		CandidateGroups:        candidate.LinkedCount() + candidate.SetAsideCount(),
		MixedLocationGroups:    mixed,
		AcceptedClaimGroups:    account.LinkedCount(),
		AcceptedSetAsideGroups: account.SetAsideCount(),
		UnaccountedGroups:      len(account.Unaccounted()),
		SelectedGroups:         selected,
		LocationlessGroups:     locationless,
		Groups:                 rows[offset:end],
		Offset:                 offset,
		PageContract:           tooloutput.PageContract{Collection: "groups", Revision: revision},
	}
	if end < len(rows) {
		next := end
		out.NextOffset = &next
		out.Truncated = true
	}
	raw, err := literaljson.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("encode inventory accounting: %w", err)
	}
	return string(raw), nil
}

func inventoryInt(args map[string]any, key string, fallback int) int {
	switch n := args[key].(type) {
	case float64:
		return int(n)
	case int:
		return n
	case json.Number:
		if value, err := n.Int64(); err == nil {
			return int(value)
		}
	}
	return fallback
}

// candidateInventory never contributes to accepted accounting. Only a decoded,
// structurally valid candidate can supply the separately labeled draft view.
func (m *InventoryAccounting) candidateInventory(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, inventory workflowreview.RunInventory) (scanfindings.InventoryAccount, string, error) {
	empty := scanfindings.AccountInventory(inventory.Groups, nil, nil)
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return empty, "", err
	}
	repair, err := runstate.CurrentReviewRepair(vars, run.CurrentPhase)
	if err != nil {
		return empty, "", err
	}
	if repair == nil || repair.CandidateMessageID == "" || m.TranscriptStore == nil {
		return empty, "absent", nil
	}
	phase, ok := manifest.PhaseByID(run.CurrentPhase)
	if !ok || phase.ReviewLoop == nil {
		return empty, "absent", nil
	}
	messages, err := m.TranscriptStore.GetMessages(ctx, run.SessionID)
	if err != nil {
		return empty, "", err
	}
	for _, msg := range messages {
		if msg.ID != repair.CandidateMessageID || msg.ToolResult == nil {
			continue
		}
		account, err := m.candidateAccount(ctx, run, *phase.ReviewLoop, msg.ToolResult.ToolArgs, inventory.Groups)
		if errors.Is(err, errCandidateInvalid) {
			// A malformed candidate is a labeled draft state, not a read failure.
			return empty, "invalid", nil
		}
		if err != nil {
			return empty, "", err
		}
		return account, "draft", nil
	}
	return empty, "unavailable", nil
}

// errCandidateInvalid marks a defect in the model-authored candidate verdict.
var errCandidateInvalid = errors.New("candidate verdict invalid")

// candidateAccount accounts the inventory against a candidate's verdict
// arguments. Defects in those arguments wrap errCandidateInvalid; any other
// error is a host read failure.
func (m *InventoryAccounting) candidateAccount(ctx context.Context, run *api.WorkflowRun, def workflowdef.ReviewLoopDef, args map[string]any, groups []scanfindings.InventoryGroup) (scanfindings.InventoryAccount, error) {
	var none scanfindings.InventoryAccount
	verdict, _, _, err := workflowreview.ParseSubmitVerdictArgs(def, args)
	if err != nil {
		return none, fmt.Errorf("%w: %w", errCandidateInvalid, err)
	}
	rules, err := m.Verdicts.VerdictRulesFor(ctx, run)
	if err != nil {
		return none, err
	}
	if err := workflowvalidation.ValidateReviewLoopVerdict(def, verdict, rules); err != nil {
		return none, fmt.Errorf("%w: %w", errCandidateInvalid, err)
	}
	sets, err := workflowvalidation.ParseVerdictSetAsides(def, verdict)
	if err != nil {
		return none, fmt.Errorf("%w: %w", errCandidateInvalid, err)
	}
	byField, err := workflowvalidation.ParseVerdictClaims(def, verdict)
	if err != nil {
		return none, fmt.Errorf("%w: %w", errCandidateInvalid, err)
	}
	var linked []string
	for _, claims := range byField {
		for _, claim := range claims {
			linked = append(linked, claim.ScanGroupIDs...)
		}
	}
	account := scanfindings.AccountInventory(groups, linked, workflowpresentation.SetAsideSelectors(sets))
	if len(account.Unknown) > 0 {
		return none, fmt.Errorf("%w: unknown scan groups %v", errCandidateInvalid, account.Unknown)
	}
	return account, nil
}

func selectorPartlyMatches(selector scanfindings.SetAside, group scanfindings.InventoryGroup) bool {
	if !selector.HasSelector() || selector.Selects(group) {
		return false
	}
	for _, path := range group.Paths {
		one := group
		one.Paths = []string{path}
		if selector.Selects(one) {
			return true
		}
	}
	return false
}
