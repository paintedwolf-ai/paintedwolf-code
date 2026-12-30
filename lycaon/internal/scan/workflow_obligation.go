package scan

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/pkg/api"
)

const WorkflowObligationKind = "scan"

type WorkflowRunScanLister interface {
	ListByWorkflowRunID(ctx context.Context, workflowRunID string) ([]api.CodeScan, error)
}

// WorkflowPassReader supplies a run's full passes with the frozen records and
// per-root proofs its gate is checked against.
type WorkflowPassReader interface {
	FullPassesForWorkflowRun(ctx context.Context, workflowRunID string) ([]FullPass, error)
	FullPassesForWorkflowEntry(ctx context.Context, workflowRunID string, entryID int64) ([]FullPass, error)
	RequiredRootsForPass(ctx context.Context, passID string) ([]RequiredRoot, bool, error)
	PassWithScans(ctx context.Context, passID string) (*PassWithScans, error)
	ListPassRootProofs(ctx context.Context, passID string) ([]PassRootProof, error)
}

type WorkflowRunLookup func(ctx context.Context, workflowRunID string) (*api.WorkflowRun, error)

// ProjectDirLookup resolves a project id to its primary root.
type ProjectDirLookup func(ctx context.Context, projectID string) (string, error)

type WorkflowObligation struct {
	Triggers        *TriggerService
	Reads           WorkflowRunScanLister
	Passes          WorkflowPassReader
	Settings        *settings.SecurityScannersStore
	Full            FullScanRequester
	Runs            WorkflowRunLookup
	Projects        ProjectDirLookup
	ProjectRoots    func(ctx context.Context, projectID string) ([]string, error)
	History         FindingHistoryReader
	Params          func(ctx context.Context, workflowRunID, phase, kind string) (map[string]any, error)
	EntryID         func(ctx context.Context, workflowRunID, phase string) (int64, bool, error)
	ReconcileProofs func(ctx context.Context, passID string) error
}

// FindingHistoryReader counts what a project's deltas introduced.
type FindingHistoryReader interface {
	IntroducedSince(ctx context.Context, canonicalPaths []string, since time.Time, minLevel api.FindingLevel) (int, error)
}

type obligationParams struct {
	Categories []api.ScanCategory
	Full       bool
	Gate       string
}

const (
	obligationGateResultsAvailable = "results_available"
	obligationGateComplete         = "complete"
	obligationGateNoNew            = "no_new"
)

// NewWorkflowObligationSpec returns a validation-only obligation.
func NewWorkflowObligationSpec() *WorkflowObligation {
	return &WorkflowObligation{}
}

func (o *WorkflowObligation) Kind() string { return WorkflowObligationKind }

func (o *WorkflowObligation) ValidateParams(params map[string]any) error {
	parsed, err := parseObligationParams(params)
	if err != nil {
		return err
	}
	if len(parsed.Categories) == 0 {
		return fmt.Errorf("categories required")
	}
	return nil
}

// OnPhaseEnter starts declared full passes. Other phases use automatic delta results.
func (o *WorkflowObligation) OnPhaseEnter(ctx context.Context, run *api.WorkflowRun, entryID int64, projectDir string, params map[string]any) error {
	if o == nil {
		return fmt.Errorf("scan obligation unavailable")
	}
	parsed, err := parseObligationParams(params)
	if err != nil {
		return err
	}
	if !parsed.Full {
		return nil
	}
	if o.Full == nil {
		return fmt.Errorf("full scan requester unavailable")
	}
	if strings.TrimSpace(projectDir) == "" || (o.Settings != nil && !o.Settings.Effective().Enabled) {
		return nil
	}
	bind := FullScanContext{}
	if run != nil {
		bind.WorkflowRunID = run.ID
		bind.WorkflowEntryID = entryID
		bind.SessionID = strings.TrimSpace(run.SessionID)
		bind.ProjectID = strings.TrimSpace(run.ProjectID)
	}
	if bind.ProjectID != "" {
		if o.ProjectRoots == nil {
			return fmt.Errorf("project roots unavailable")
		}
		if bind.AdditionalRootPaths, err = o.ProjectRoots(ctx, bind.ProjectID); err != nil {
			return fmt.Errorf("read project roots: %w", err)
		}
	}
	bind.Categories = parsed.Categories
	if guard := workflowAdmissionGuardFromContext(ctx); guard != nil {
		bind.GuardAdmission = guard
	} else if run != nil && strings.TrimSpace(run.ID) != "" && (o.Runs != nil || o.EntryID != nil) {
		expectedRunID := strings.TrimSpace(run.ID)
		expectedPhase := strings.TrimSpace(run.CurrentPhase)
		expectedEntryID := entryID
		bind.GuardAdmission = func(checkCtx context.Context, admit func(context.Context) error) (bool, error) {
			if o.Runs != nil {
				current, getErr := o.Runs(checkCtx, expectedRunID)
				if getErr != nil {
					return false, getErr
				}
				if current == nil || (current.Status != "" && current.Status != api.WorkflowRunStatusRunning) {
					return false, nil
				}
				if expectedPhase != "" && strings.TrimSpace(current.CurrentPhase) != expectedPhase {
					return false, nil
				}
			}
			if o.EntryID != nil && expectedEntryID > 0 {
				curEntry, legacy, entryErr := o.EntryID(checkCtx, expectedRunID, expectedPhase)
				if entryErr != nil {
					return false, entryErr
				}
				if !legacy && curEntry != expectedEntryID {
					return false, nil
				}
			}
			return true, admit(checkCtx)
		}
	}
	_, err = o.Full.RequestFull(ctx, projectDir, nil, api.ScanTriggerPhaseEnter, bind)
	return err
}

func (o *WorkflowObligation) entryPasses(ctx context.Context, workflowRunID, phase string) ([]FullPass, int64, bool, error) {
	workflowRunID = strings.TrimSpace(workflowRunID)
	if o.EntryID == nil {
		passes, err := o.Passes.FullPassesForWorkflowRun(ctx, workflowRunID)
		return passes, 0, true, err
	}
	entryID, legacy, err := o.EntryID(ctx, workflowRunID, strings.TrimSpace(phase))
	if err != nil {
		return nil, 0, false, err
	}
	if entryID > 0 {
		passes, err := o.Passes.FullPassesForWorkflowEntry(ctx, workflowRunID, entryID)
		return passes, entryID, false, err
	}
	if legacy {
		passes, err := o.Passes.FullPassesForWorkflowRun(ctx, workflowRunID)
		return passes, 0, true, err
	}
	// Mismatched phase: never fall through to legacy run-wide passes.
	return nil, 0, false, nil
}

// ExplainFullPass names the run's full pass for the current committed entry.
func (o *WorkflowObligation) ExplainFullPass(ctx context.Context, run *api.WorkflowRun, params map[string]any) (*api.WorkflowExplainFullPass, error) {
	if o == nil || o.Passes == nil || run == nil {
		return nil, nil
	}
	parsed, err := parseObligationParams(params)
	if err != nil {
		return nil, err
	}
	projectID := strings.TrimSpace(run.ProjectID)
	if !parsed.Full || projectID == "" {
		return nil, nil
	}
	passes, _, _, err := o.entryPasses(ctx, run.ID, run.CurrentPhase)
	if err != nil || len(passes) == 0 {
		return nil, err
	}
	return &api.WorkflowExplainFullPass{AssessmentID: passes[0].ID, ProjectID: projectID}, nil
}

// Status reports bound scan coverage or evaluates deltas since the run began.
func (o *WorkflowObligation) Status(ctx context.Context, workflowRunID, phase string) (api.WorkflowRunObligation, error) {
	out := api.WorkflowRunObligation{Kind: WorkflowObligationKind}
	if o != nil && o.Settings != nil && !o.Settings.Effective().Enabled {
		out.Status = api.ObligationStatusOff
		return out, nil
	}
	if o == nil || o.Reads == nil || o.Passes == nil {
		return out, fmt.Errorf("scan ledger unavailable")
	}
	if o.Params == nil {
		return out, fmt.Errorf("workflow obligation parameters unavailable")
	}
	params, err := o.Params(ctx, strings.TrimSpace(workflowRunID), strings.TrimSpace(phase), WorkflowObligationKind)
	if err != nil {
		return out, err
	}
	parsed, err := parseObligationParams(params)
	if err != nil {
		return out, err
	}
	if parsed.Full {
		out, err = o.fullStatus(ctx, workflowRunID, phase, parsed.Gate)
		if err != nil || out.Status != api.ObligationStatusComplete {
			return out, err
		}
	}
	if parsed.Gate == obligationGateNoNew {
		return o.noNewStatus(ctx, workflowRunID, phase, parsed.Full, out)
	}
	return out, nil
}

func (o *WorkflowObligation) fullStatusScans(ctx context.Context, workflowRunID string, passes []FullPass, entryID int64, legacy bool) ([]api.CodeScan, bool, error) {
	if !legacy {
		if entryID <= 0 || len(passes) == 0 {
			return nil, true, nil
		}
		var scans []api.CodeScan
		for _, member := range passes[0].Members {
			if member.Scan != nil {
				scans = append(scans, *member.Scan)
			}
		}
		return scans, false, nil
	}
	scans, err := o.Reads.ListByWorkflowRunID(ctx, strings.TrimSpace(workflowRunID))
	if err != nil {
		return nil, false, err
	}
	return scans, len(scans) == 0 && len(passes) == 0, nil
}

func (o *WorkflowObligation) fullStatus(ctx context.Context, workflowRunID, phase, gate string) (api.WorkflowRunObligation, error) {
	out := api.WorkflowRunObligation{Kind: WorkflowObligationKind}
	passes, entryID, legacy, err := o.entryPasses(ctx, workflowRunID, phase)
	if err != nil {
		return out, err
	}
	scans, empty, err := o.fullStatusScans(ctx, workflowRunID, passes, entryID, legacy)
	if err != nil {
		return out, err
	}
	if empty {
		out.Status = api.ObligationStatusEmpty
		return out, nil
	}
	// The run's latest pass says which scanners have not started; earlier
	// passes are represented by the scans they bound.
	var waitingScanners, missingScanners []string
	if len(passes) > 0 {
		for _, member := range passes[0].Members {
			switch member.Phase {
			case api.FullPassMemberWaitingForScanner, api.FullPassMemberWaitingForPass:
				waitingScanners = append(waitingScanners, member.ScannerID)
			case api.FullPassMemberNotStarted:
				missingScanners = append(missingScanners, member.ScannerID)
			case api.FullPassMemberStarted:
			}
		}
		waitingScanners = UniqueSortedStrings(waitingScanners)
		missingScanners = UniqueSortedStrings(missingScanners)
	}
	var (
		findings       int
		terminal       int
		failed         bool
		warming        bool
		errMsg         string
		enginesPending []string
		perScan        []map[string]any
		scanIDs        []string
	)
	for i := range scans {
		s := &scans[i]
		scanIDs = append(scanIDs, s.ID)
		row := map[string]any{
			"id": s.ID, "scanner_id": s.ScannerID, "status": s.Status, "findings_count": s.FindingsCount,
		}
		if s.CoverageStatus != "" {
			row["coverage_status"] = s.CoverageStatus
		}
		if msg := strings.TrimSpace(s.Error); msg != "" {
			row["error"] = msg
		}
		perScan = append(perScan, row)
		findings += s.FindingsCount
		switch s.Status {
		case api.CodeScanStatusComplete:
			terminal++
			if gate == obligationGateResultsAvailable {
				if !CoverageUsable(s.CoverageStatus) {
					failed = true
					if errMsg == "" {
						errMsg = fmt.Sprintf("scanner %s coverage is %s", s.ScannerID, s.CoverageStatus)
					}
				}
			} else if s.CoverageStatus != api.ScanCoverageComplete {
				failed = true
				if errMsg == "" {
					errMsg = fmt.Sprintf("scanner %s coverage is %s", s.ScannerID, s.CoverageStatus)
				}
			}
		case api.CodeScanStatusFailed, api.CodeScanStatusTimedOut,
			api.CodeScanStatusCanceled, api.CodeScanStatusSuperseded:
			terminal++
			failed = true
			if errMsg == "" {
				errMsg = strings.TrimSpace(s.Error)
			}
		case api.CodeScanStatusPending, api.CodeScanStatusRunning:
			engine := strings.TrimSpace(s.ScannerID)
			if engine == "" {
				engine = scanCategoryLabel(s.Categories)
			}
			enginesPending = append(enginesPending, engine)
			if s.SourceSnapshotID == api.SourceSnapshotWarming {
				warming = true
			}
		default:
			terminal++
			failed = true
			if errMsg == "" {
				errMsg = fmt.Sprintf("unknown code scan status %q for %s", s.Status, s.ID)
			}
		}
	}
	if len(missingScanners) > 0 {
		failed = true
		if errMsg == "" {
			errMsg = fmt.Sprintf("scanner(s) %s did not start", strings.Join(missingScanners, ", "))
		}
	}
	if len(passes) > 0 {
		for _, root := range passes[0].RequiredRoots {
			if len(root.MissingCategories) == 0 {
				continue
			}
			if gate != obligationGateResultsAvailable || len(root.Scanners) == 0 {
				failed = true
				if errMsg == "" {
					errMsg = fmt.Sprintf("root %s has no selected scanner for %s", root.RootID, scanCategoryLabel(root.MissingCategories))
				}
			}
		}
	}
	detail := map[string]any{
		"findings_count": findings,
		"scans_total":    len(scans),
		"scans_terminal": terminal,
		"scan_ids":       scanIDs,
		"per_scan":       perScan,
	}
	if len(passes) > 0 && passes[0].Finished() {
		detail["coverage_status"] = passes[0].Coverage()
	}
	switch {
	case terminal < len(scans) || len(waitingScanners) > 0:
		out.Status = api.ObligationStatusPending
		enginesPending = append(enginesPending, waitingScanners...)
		sort.Strings(enginesPending)
		detail["engines_pending"] = enginesPending
		if len(waitingScanners) > 0 {
			detail["waiting_for_pass"] = waitingScanners
		}
		if warming {
			detail["warming"] = true
		}
	case failed:
		out.Status = api.ObligationStatusFailed
		out.Error = errMsg
	default:
		var unproven *GateProofError
		switch err := o.verifyPassGateOnCompletion(ctx, workflowRunID, passes, gate); {
		case err == nil:
			out.Status = api.ObligationStatusComplete
		case errors.As(err, &unproven), errors.Is(err, ErrCorruptPassRoots):
			out.Status = api.ObligationStatusFailed
			out.Error = err.Error()
		default:
			// What could not be read has not failed.
			return out, err
		}
	}
	out.Detail = detail
	return out, nil
}

// verifyPassGateOnCompletion checks durable per-root proofs for every pass
// bound to the workflow run against its frozen required roots and independently
// computed per-root expectations before allowing completion. Missing pass
// records fail closed. Historical rows without frozen required roots remain
// distinguishable.
func (o *WorkflowObligation) verifyPassGateOnCompletion(ctx context.Context, workflowRunID string, passes []FullPass, gate string) error {
	if len(passes) == 0 {
		return nil
	}
	allowPartial := gate == obligationGateResultsAvailable
	audience := ""
	if o.Runs != nil {
		run, err := o.Runs(ctx, workflowRunID)
		if err != nil {
			return fmt.Errorf("read workflow run: %w", err)
		}
		if run != nil {
			audience = SessionProofAudience(run.SessionID)
		}
	}
	for _, fp := range passes {
		passID := fp.ID
		bundle, err := o.Passes.PassWithScans(ctx, passID)
		if err != nil {
			return err
		}
		if bundle == nil {
			return &GateProofError{Reason: "pass_record_missing"}
		}
		passRec := bundle.Pass
		passScans := bundle.Scans
		if !passRec.HasFrozenRoots {
			// Genuine historical row without frozen required roots.
			continue
		}
		storedProofs, err := o.Passes.ListPassRootProofs(ctx, passID)
		if err != nil {
			return err
		}
		// A failed write can leave this recipient's proof missing or behind a
		// settled pass; reconcile once and read again.
		var unrecorded error
		if o.ReconcileProofs != nil && countCompleteProofs(storedProofs, audience) < len(passRec.RequiredRoots) {
			unrecorded = o.ReconcileProofs(ctx, passID)
			if storedProofs, err = o.Passes.ListPassRootProofs(ctx, passID); err != nil {
				return err
			}
			refreshed, err := o.Passes.PassWithScans(ctx, passID)
			if err != nil {
				return err
			}
			if refreshed == nil {
				return &GateProofError{Reason: "pass_record_missing"}
			}
			passRec = refreshed.Pass
			passScans = refreshed.Scans
		}
		// Filter strictly to the requesting recipient's bound audience so another
		// recipient's proof cannot satisfy this workflow gate.
		proofs := make([]PassProof, 0, len(passRec.RequiredRoots))
		settled := 0
		for _, sp := range storedProofs {
			if audience != "" && sp.Audience != audience {
				continue
			}
			if sp.Complete || sp.Withheld || (allowPartial && sp.ProofDigest != "") {
				settled++
			}
			proofs = append(proofs, PassProof{
				Operation:         sp.Operation,
				ResultDigest:      sp.ResultDigest,
				Audience:          sp.Audience,
				PassID:            sp.PassID,
				RootID:            sp.RootID,
				RootIncarnation:   sp.Incarnation,
				InventoryRevision: sp.InventoryRevision,
				ScopeComplete:     sp.Complete,
				Withheld:          sp.Withheld,
				IsSubtotal:        !sp.Complete || sp.Withheld,
				Digest:            sp.ProofDigest,
			})
		}
		if unrecorded != nil && settled < len(passRec.RequiredRoots) {
			return fmt.Errorf("record pass proofs: %w", unrecorded)
		}
		scansByRoot := map[string][]api.CodeScan{}
		for _, sc := range passScans {
			if root, found := FrozenRootAt(passRec.RequiredRoots, sc.CanonicalPath); found {
				scansByRoot[root.RootID] = append(scansByRoot[root.RootID], sc)
			}
		}
		uncovered := ""
		expectedResults := make(map[string]string, len(passRec.RequiredRoots))
		expectedRevisions := make(map[string]string, len(passRec.RequiredRoots))
		for _, req := range passRec.RequiredRoots {
			if rootScans := scansByRoot[req.RootID]; len(rootScans) > 0 {
				answer, err := AnswerRequiredRoot(passID, req, rootScans)
				if err != nil {
					return err
				}
				expectedResults[req.RootID] = answer.ResultDigest
				expectedRevisions[req.RootID] = answer.InventoryRevision
				satisfied := answer.Complete
				if allowPartial {
					satisfied = answer.ResultsAvailable
				}
				if !satisfied {
					uncovered = req.RootID
				}
			}
		}
		if err := VerifyProjectWideGate(passRec, proofs, GateExpectation{
			Operation:             "scan_totals_for_pass",
			Audience:              audience,
			ExpectedRootResults:   expectedResults,
			ExpectedRootRevisions: expectedRevisions,
			AllowPartialCoverage:  allowPartial,
		}); err != nil {
			return err
		}
		if uncovered != "" {
			return &GateProofError{Reason: "partial_scope", RootID: uncovered}
		}
	}
	return nil
}

func countCompleteProofs(proofs []PassRootProof, audience string) int {
	n := 0
	for _, p := range proofs {
		if p.Complete && (audience == "" || p.Audience == audience) {
			n++
		}
	}
	return n
}

func WorkflowEvidenceDigest(ledger WorkflowRunScanLister) func(ctx context.Context, workflowRunID string) string {
	return func(ctx context.Context, workflowRunID string) string {
		if ledger == nil {
			return ""
		}
		scans, err := ledger.ListByWorkflowRunID(ctx, workflowRunID)
		if err != nil || len(scans) == 0 {
			return ""
		}
		var b strings.Builder
		b.WriteString("## Scan ledger\n")
		for i := range scans {
			s := &scans[i]
			fmt.Fprintf(&b, "- `%s` %s\n", s.ID, ledgerFacts(*s))
		}
		return strings.TrimSpace(b.String())
	}
}

// runFolders returns the canonical folders this workflow run answers for.
// Full runs use the frozen folders of their newest pass (RequiredRootsForPass);
// non-full runs ask the project's scanned folders (ProjectRoots), the same set
// automatic delta scans cover.
func (o *WorkflowObligation) runFolders(ctx context.Context, workflowRunID, phase string, run *api.WorkflowRun, full bool) ([]string, error) {
	if full && o.Passes != nil {
		passes, _, _, err := o.entryPasses(ctx, workflowRunID, phase)
		if err != nil {
			return nil, err
		}
		if len(passes) > 0 {
			frozen, hasFrozen, err := o.Passes.RequiredRootsForPass(ctx, passes[0].ID)
			if err != nil {
				return nil, err
			}
			if hasFrozen {
				paths := make([]string, 0, len(frozen))
				for _, root := range frozen {
					paths = append(paths, root.CanonicalPath)
				}
				return uniqueNonEmptyPaths(paths), nil
			}
			if canonical := strings.TrimSpace(passes[0].CanonicalPath); canonical != "" {
				return []string{canonical}, nil
			}
		}
	}
	if o.ProjectRoots != nil && strings.TrimSpace(run.ProjectID) != "" {
		raw, err := o.ProjectRoots(ctx, run.ProjectID)
		if err != nil {
			return nil, err
		}
		return canonicalUniquePaths(raw)
	}
	if o.Projects == nil {
		return nil, nil
	}
	projectDir, err := o.Projects(ctx, run.ProjectID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(projectDir) == "" {
		return nil, nil
	}
	return canonicalUniquePaths([]string{projectDir})
}

// noNewStatus checks findings introduced since the workflow run began.
func (o *WorkflowObligation) noNewStatus(ctx context.Context, workflowRunID, phase string, full bool, out api.WorkflowRunObligation) (api.WorkflowRunObligation, error) {
	if o.Runs == nil || o.History == nil {
		out.Status = api.ObligationStatusEmpty
		return out, nil
	}
	run, err := o.Runs(ctx, strings.TrimSpace(workflowRunID))
	if err != nil {
		return out, err
	}
	if run == nil {
		out.Status = api.ObligationStatusEmpty
		return out, nil
	}
	folders, err := o.runFolders(ctx, workflowRunID, phase, run, full)
	if errors.Is(err, ErrCorruptPassRoots) {
		out.Status = api.ObligationStatusFailed
		out.Error = err.Error()
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if len(folders) == 0 {
		out.Status = api.ObligationStatusEmpty
		return out, nil
	}
	introduced, err := o.History.IntroducedSince(ctx, folders, run.CreatedAt, api.FindingLevelHigh)
	if err != nil {
		return out, err
	}
	if out.Detail == nil {
		out.Detail = map[string]any{}
	}
	out.Detail["gate"] = obligationGateNoNew
	out.Detail["introduced_since_run"] = introduced
	out.Detail["since"] = run.CreatedAt
	if introduced > 0 {
		out.Status = api.ObligationStatusFailed
		out.Error = fmt.Sprintf("%d finding(s) at or above high introduced since the run began", introduced)
		return out, nil
	}
	out.Status = api.ObligationStatusComplete
	return out, nil
}

func parseObligationParams(params map[string]any) (obligationParams, error) {
	var out obligationParams
	for key := range params {
		switch key {
		case "categories", "full", "gate":
		default:
			return out, fmt.Errorf("unknown param %q (want categories, full, gate)", key)
		}
	}
	cats, err := obligationCategories(params)
	if err != nil {
		return out, err
	}
	out.Categories = cats
	if raw, ok := params["full"]; ok {
		full, ok := raw.(bool)
		if !ok {
			return out, fmt.Errorf("full must be a boolean")
		}
		out.Full = full
	}
	out.Gate = obligationGateNoNew
	if out.Full {
		out.Gate = obligationGateComplete
	}
	if raw, ok := params["gate"]; ok {
		gate, ok := raw.(string)
		if !ok || (gate != obligationGateComplete && gate != obligationGateNoNew && gate != obligationGateResultsAvailable) {
			return out, fmt.Errorf("gate must be %q, %q, or %q", obligationGateComplete, obligationGateNoNew, obligationGateResultsAvailable)
		}
		if (gate == obligationGateComplete || gate == obligationGateResultsAvailable) && !out.Full {
			return out, fmt.Errorf("gate %q needs full: true", gate)
		}
		out.Gate = gate
	}
	return out, nil
}

func obligationCategories(params map[string]any) ([]api.ScanCategory, error) {
	raw, ok := params["categories"]
	if !ok {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("categories must be a list")
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("categories required")
	}
	cats := make([]api.ScanCategory, 0, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("categories entries must be non-empty strings")
		}
		cats = append(cats, api.ScanCategory(strings.TrimSpace(s)))
	}
	return ResolveScanCategories(cats)
}

func scanCategoryLabel(cats []api.ScanCategory) string {
	if len(cats) == 0 {
		return "scan"
	}
	parts := make([]string, 0, len(cats))
	for _, c := range cats {
		parts = append(parts, string(c))
	}
	return strings.Join(parts, "+")
}

// ledgerFacts states one scan for a ledger line: its scanner, status, the
// coverage a completed scan reached, its finding count, and any error.
func ledgerFacts(s api.CodeScan) string {
	var parts []string
	if id := strings.TrimSpace(s.ScannerID); id != "" {
		parts = append(parts, id)
	}
	parts = append(parts, string(s.Status))
	if s.Status == api.CodeScanStatusComplete && s.CoverageStatus != "" {
		parts = append(parts, "coverage "+string(s.CoverageStatus))
	}
	parts = append(parts, fmt.Sprintf("%d finding(s)", s.FindingsCount))
	if msg := strings.TrimSpace(s.Error); msg != "" {
		parts = append(parts, msg)
	}
	return strings.Join(parts, " · ")
}
