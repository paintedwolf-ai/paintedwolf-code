package coordinationrecords

import (
	"context"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/resultdecisions"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResultSource reads what can be done with workers' results and what was.
type ResultSource interface {
	// Changes computes what landing the result would do now. What it returns
	// counts as looked at: a landing holds to it.
	Changes(ctx context.Context, sessionID, overlayID string) (api.WorkerMergeResult, error)
	// DecideWith names for each result the relations that still take it.
	DecideWith(ctx context.Context, sessionID string, w workerrecords.Worker, rounds []workerrecords.Round) (map[string][]recordrelations.Name, error)
	Decisions(ctx context.Context, sessionID string, relation resultdecisions.Relation) ([]resultdecisions.Decision, error)
}

func (d Deps) readResultChanges(ctx context.Context, req recordrelations.Request) ([]recordrelations.ResultChangesRow, []recordrelations.Incomplete, error) {
	overlayID, _ := req.Equal["overlay_id"].(string)
	changes, err := d.Results.Changes(ctx, d.effectiveRootSession(), overlayID)
	if err != nil {
		return nil, nil, err
	}
	conflicts := map[string]api.WorkerMergeConflict{}
	for _, c := range changes.Conflicts {
		conflicts[c.Path] = c
	}
	ready := map[string]api.WorkerReadyResolution{}
	for _, r := range changes.ReadyResolutions {
		ready[r.Path] = r
	}
	out := make([]recordrelations.ResultChangesRow, 0, len(changes.PathStatus))
	for _, status := range changes.PathStatus {
		row := recordrelations.ResultChangesRow{
			OverlayId: overlayID, Path: status.Path, Status: string(status.Status),
			ConflictTier: strPtr(string(status.ConflictTier)), RowUntrusted: true,
		}
		delta := changes.PathDeltas[status.Path]
		row.WorkerDelta, row.ProjectDelta = strPtr(delta.Worker), strPtr(delta.Project)
		if len(status.OverlapOverlayIDs) > 0 {
			row.OverlappingResults = jsonPtr(status.OverlapOverlayIDs)
		}
		if status.HunkCount > 0 {
			row.HunkCount = int64Ptr(int64(status.HunkCount))
		}
		if c, ok := conflicts[status.Path]; ok {
			row.Reason = strPtr(c.Reason)
			row.Base, row.Project, row.Worker = strPtr(c.Base), strPtr(c.Primary), strPtr(c.Branch)
		}
		if r, ok := ready[status.Path]; ok {
			row.Resolution = jsonPtr(resolutionOf(r))
		}
		out = append(out, row)
	}
	return out, d.unknownOverlaps(changes.UnknownOverlap), nil
}

// unknownOverlaps reports each pending result that overlapping_results may lack,
// because its own changes could not be read.
func (d Deps) unknownOverlaps(unknown *api.WorkerUnknownOverlap) []recordrelations.Incomplete {
	if unknown == nil {
		return nil
	}
	gaps := d.gap(recordrelations.ReasonUnreadable, unknown.ListUnread || unknown.UnnamedCount > 0)
	if unknown.UnnamedCount > 0 {
		gaps[0].Count = int64(unknown.UnnamedCount)
	}
	for _, worker := range unknown.Workers {
		gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadable, Subject: worker, Count: 1})
	}
	return gaps
}

// resolutionOf is the choice that the host worked out, in the form that the
// column resolutions of landings takes.
func resolutionOf(r api.WorkerReadyResolution) api.WorkerPromoteResolution {
	return api.WorkerPromoteResolution{Path: r.Path, Action: r.Action, Content: r.ProposedContent, Hunks: r.SuggestedHunks}
}

func (d Deps) readLandings(ctx context.Context, _ recordrelations.Request) ([]recordrelations.LandingsRow, []recordrelations.Incomplete, error) {
	decisions, err := d.Results.Decisions(ctx, d.effectiveRootSession(), resultdecisions.Landings)
	out := make([]recordrelations.LandingsRow, 0, len(decisions))
	for _, e := range decisions {
		row := recordrelations.LandingsRow{
			LandingId: e.ID, OverlayId: e.Request.ResultID,
			Resolutions: strPtr(string(e.Request.Resolutions)), DroppedPaths: strPtr(string(e.Request.DroppedPaths)),
			Outcome: string(e.Outcome), Code: strPtr(e.Code), Report: strPtr(string(e.Report)),
			RequestedAt: e.RequestedAt, SettledAt: strPtr(e.SettledAt), RowUntrusted: true,
		}
		if len(e.Conflicting) > 0 {
			row.ConflictingPaths = jsonPtr(e.Conflicting)
		}
		out = append(out, row)
	}
	return out, nil, err
}

func (d Deps) readRejections(ctx context.Context, _ recordrelations.Request) ([]recordrelations.RejectionsRow, []recordrelations.Incomplete, error) {
	decisions, err := d.Results.Decisions(ctx, d.effectiveRootSession(), resultdecisions.Rejections)
	out := make([]recordrelations.RejectionsRow, 0, len(decisions))
	for _, e := range decisions {
		out = append(out, recordrelations.RejectionsRow{
			RejectionId: e.ID, OverlayId: e.Request.ResultID, Reason: strPtr(e.Request.Reason),
			Outcome: string(e.Outcome), Code: strPtr(e.Code), Report: strPtr(string(e.Report)),
			RequestedAt: e.RequestedAt, SettledAt: strPtr(e.SettledAt), RowUntrusted: true,
		})
	}
	return out, nil, err
}

func (d Deps) readShelvings(ctx context.Context, _ recordrelations.Request) ([]recordrelations.ShelvingsRow, []recordrelations.Incomplete, error) {
	decisions, err := d.Results.Decisions(ctx, d.effectiveRootSession(), resultdecisions.Shelvings)
	out := make([]recordrelations.ShelvingsRow, 0, len(decisions))
	for _, e := range decisions {
		out = append(out, recordrelations.ShelvingsRow{
			ShelvingId: e.ID, OverlayId: e.Request.ResultID, Reason: e.Request.Reason,
			Outcome: string(e.Outcome), Code: strPtr(e.Code), Report: strPtr(string(e.Report)),
			RequestedAt: e.RequestedAt, SettledAt: strPtr(e.SettledAt), RowUntrusted: true,
		})
	}
	return out, nil, err
}
