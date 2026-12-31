package cadence

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/pkg/api"
)

type dispatchGeneration struct {
	canonical       string
	snapshot        sourcesnapshot.Snapshot
	headSHA         string
	executions      map[string]dispatchExecution
	executionErrors map[string]error
	selections      map[string]dispatchSelection
}

// A cohort shares one assessment for a full pass or a generation's deltas.
type dispatchCohort struct {
	passID string
	rows   []scanbase.SeriesRow
}

func dispatchCohorts(claimed []scanbase.SeriesRow, selections map[string]dispatchSelection) []dispatchCohort {
	type cohortKey struct {
		passID string
		kind   api.ScanTargetKind
	}
	order := make([]cohortKey, 0, 1)
	byKey := make(map[cohortKey][]scanbase.SeriesRow)
	for _, row := range claimed {
		key := cohortKey{passID: row.DispatchPassID}
		if key.passID == "" {
			if sel := selections[row.ScannerID].target; sel != nil {
				key.kind = sel.Kind
			}
		}
		if _, seen := byKey[key]; !seen {
			order = append(order, key)
		}
		byKey[key] = append(byKey[key], row)
	}
	out := make([]dispatchCohort, 0, len(order))
	for _, key := range order {
		out = append(out, dispatchCohort{passID: key.passID, rows: byKey[key]})
	}
	return out
}

type cohortAssessment struct {
	id                 string
	required           []string
	trigger            api.ScanTrigger
	draft              *scanbase.AssessmentDraft
	multiRootSecondary bool
}

func hasExecutableMember(rows []scanbase.SeriesRow, executionErrors map[string]error) bool {
	for _, row := range rows {
		if executionErrors[row.ScannerID] == nil {
			return true
		}
	}
	return false
}

func (d rootDispatcher) enqueueCohort(ctx context.Context, generation dispatchGeneration, cohort dispatchCohort) ([]*api.CodeScan, []dispatchFailure) {
	claims := claimBook(d)
	if cohort.passID == "" && !hasExecutableMember(cohort.rows, generation.executionErrors) {
		failures := make([]dispatchFailure, 0, len(cohort.rows))
		for _, row := range cohort.rows {
			executionErr := generation.executionErrors[row.ScannerID]
			failures = append(failures, newDispatchFailure(row.ScannerID, executionErr))
			claims.releaseUndispatched(ctx, generation.canonical, row, executionErr)
		}
		return nil, failures
	}
	assessment, err := d.ensureCohortAssessment(ctx, generation, cohort)
	if err != nil {
		d.logDispatch(ctx, "requeued", generation.canonical, cohort.rows, err)
		if cohort.passID != "" && errors.Is(err, scanbase.ErrAssessmentIdentityMismatch) {
			// Members cannot join a pass that started over another generation.
			for _, row := range cohort.rows {
				claims.leavePass(ctx, row)
			}
		} else {
			claims.requeueDispatches(ctx, cohort.rows)
		}
		return nil, []dispatchFailure{newDispatchFailure("", err)}
	}
	if cohort.passID != "" {
		if err := d.c.fullPasses.MarkFullPassStarted(ctx, cohort.passID, nowUTC(d.c)); err != nil {
			slog.WarnContext(ctx, "mark full pass started", "component", "scan_cadence", "pass_id", cohort.passID, "error", err)
		}
	}
	records := make([]*api.CodeScan, 0, len(cohort.rows))
	failures := make([]dispatchFailure, 0)
	for _, row := range cohort.rows {
		if executionErr := generation.executionErrors[row.ScannerID]; executionErr != nil {
			failures = append(failures, newDispatchFailure(row.ScannerID, executionErr))
			claims.releaseUndispatched(ctx, generation.canonical, row, executionErr)
			continue
		}
		execution := generation.executions[row.ScannerID]
		selection := generation.selections[row.ScannerID].target
		// Pass members carry the pass's trigger; a delta keeps what armed its scanner.
		trigger := row.DispatchTrigger
		if cohort.passID != "" {
			trigger = assessment.trigger
		}
		record, enqueueErr := d.c.Coordinator.Enqueue(ctx, scanbase.EnqueueRequest{
			ProjectDir: generation.canonical, Categories: row.Categories, ScannerID: row.ScannerID,
			Paths: selection.Paths, DeletedPaths: selection.DeletedPaths, TargetKind: selection.Kind,
			HeadSHA: generation.headSHA, SourceSnapshotID: generation.snapshot.ID, Trigger: trigger,
			AssessmentID: assessment.id, RequiredScanners: assessment.required,
			ExecutionManifest: &execution.Manifest, ExecutionFingerprint: execution.Fingerprint,
			BaseSnapshotID: selection.BaseSnapshotID, Assessment: assessment.draft,
			MultiRootPass: assessment.multiRootSecondary,
		})
		if enqueueErr != nil {
			failures = append(failures, newDispatchFailure(row.ScannerID, enqueueErr))
			claims.releaseUndispatched(ctx, generation.canonical, row, enqueueErr)
			continue
		}
		if err := claims.finishDispatch(ctx, row, record); err != nil {
			failures = append(failures, newDispatchFailure(row.ScannerID, err))
			continue
		}
		if cohort.passID != "" {
			if err := d.c.fullPasses.BindFullPassScan(ctx, cohort.passID, record.ID); err != nil {
				slog.WarnContext(ctx, "bind full pass requesters", "component", "scan_cadence",
					"pass_id", cohort.passID, "scan_id", record.ID, "error", err)
			} else if d.c.ReportEnded != nil {
				d.c.ReportEnded(ctx, record.ID)
			}
		}
		records = append(records, record)
	}
	return records, failures
}

// Full-pass assessments cover every requested scanner; delta cohorts get fresh assessments.
func (d rootDispatcher) ensureCohortAssessment(ctx context.Context, generation dispatchGeneration, cohort dispatchCohort) (cohortAssessment, error) {
	recorded := d.c.runs != nil
	if cohort.passID != "" {
		request, err := d.c.fullPasses.ReadFullPassRequest(ctx, cohort.passID)
		if err != nil {
			return cohortAssessment{}, err
		}
		assessment := cohortAssessment{id: request.ID, required: scanbase.UniqueSortedStrings(request.Scanners), trigger: request.Trigger}
		if !recorded {
			return assessment, nil
		}
		assessment.draft = &scanbase.AssessmentDraft{
			ID: assessment.id, CanonicalPath: generation.canonical, SourceSnapshotID: generation.snapshot.ID,
			RequiredScanners: assessment.required, Target: scanbase.FullTargetSelection(generation.snapshot),
			Trigger: request.Trigger,
		}
		if generation.canonical != request.CanonicalPath {
			frozenRoots, _, err := d.c.fullPasses.RequiredRootsForPass(ctx, cohort.passID)
			if err != nil {
				return cohortAssessment{}, err
			}
			if _, member := scanbase.FrozenRootAt(frozenRoots, generation.canonical); member && len(frozenRoots) > 1 {
				if err := d.c.fullPasses.BindPassRootSnapshot(ctx, cohort.passID, generation.canonical, generation.snapshot.ID); err != nil {
					return assessment, err
				}
				// The assessment belongs to the pass's own root, which may start later.
				assessment.draft.CanonicalPath, assessment.draft.SourceSnapshotID = request.CanonicalPath, ""
				assessment.draft.SnapshotPending = true
				_, err := d.c.runs.EnsureAssessment(ctx, *assessment.draft)
				assessment.draft = nil
				assessment.multiRootSecondary = true
				return assessment, err
			}
		}
		_, err = d.c.runs.EnsureAssessment(ctx, *assessment.draft)
		return assessment, err
	}
	if !recorded {
		return cohortAssessment{trigger: cohort.rows[0].DispatchTrigger}, nil
	}
	required := make([]string, 0, len(cohort.rows))
	for _, row := range cohort.rows {
		required = append(required, row.ScannerID)
	}
	assessment := cohortAssessment{id: uuid.NewString(), required: required, trigger: cohort.rows[0].DispatchTrigger}
	assessment.draft = &scanbase.AssessmentDraft{
		ID: assessment.id, CanonicalPath: generation.canonical, SourceSnapshotID: generation.snapshot.ID,
		RequiredScanners: required, Target: assessmentTarget(generation.snapshot, cohort.rows, generation.selections),
		Trigger: assessment.trigger,
	}
	_, err := d.c.runs.EnsureAssessment(ctx, *assessment.draft)
	return assessment, err
}
