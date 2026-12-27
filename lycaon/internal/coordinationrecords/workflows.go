package coordinationrecords

import (
	"context"
	"sort"

	"github.com/lycaon/lycaon/internal/recordrelations"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

func (d Deps) readWorkflows(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkflowsRow, []recordrelations.Incomplete, error) {
	if d.IsWorker {
		// workflows is coordinator-only; always report withheld without revealing row presence.
		return nil, d.gap(recordrelations.ReasonWithheld, true), nil
	}
	filterID, _ := req.Equal["id"].(string)
	filterSource, _ := req.Equal["source"].(string)
	var out []recordrelations.WorkflowsRow
	unreadable := false
	appendRow := func(r recordrelations.WorkflowsRow) {
		if filterID != "" && r.Id != filterID {
			return
		}
		if filterSource != "" && r.Source != filterSource {
			return
		}
		out = append(out, r)
	}

	if d.WorkflowResolver != nil {
		bundled, err := d.WorkflowResolver.ListResolved(ctx, d.ActiveRootPath, d.SessionID)
		if err != nil {
			return nil, nil, err
		}
		for _, w := range bundled {
			appendRow(workflowRowFromSummary("bundled", w))
		}
	}
	if d.WorkflowDrafts != nil && d.SessionID != "" {
		drafts, err := d.WorkflowDrafts.ListBySession(ctx, d.SessionID)
		if err != nil {
			return nil, nil, err
		}
		for _, rec := range drafts {
			m, err := workflowdef.ParseManifestYAML([]byte(rec.ManifestYAML))
			if err != nil {
				unreadable = true
				continue
			}
			appendRow(workflowRowFromSummary("composed", m.Summary()))
		}
	}
	if d.WorkflowTemplates != nil {
		for _, tpl := range d.WorkflowTemplates.List() {
			appendRow(recordrelations.WorkflowsRow{
				Id:           tpl.ID,
				Source:       "template",
				Summary:      strPtr(tpl.Description),
				Parameters:   jsonPtr(tpl.Parameters),
				RowUntrusted: tpl.Description != "",
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].Id < out[j].Id
	})
	return out, d.gap(recordrelations.ReasonUnreadable, unreadable), nil
}

func workflowRowFromSummary(source string, w api.WorkflowSummary) recordrelations.WorkflowsRow {
	return recordrelations.WorkflowsRow{
		Id:                 w.ID,
		Source:             source,
		Version:            strPtr(w.Version),
		Name:               strPtr(w.Name),
		Summary:            strPtr(w.Description),
		Trigger:            strPtr(w.Trigger),
		Topology:           strPtr(w.Topology),
		InitialPosture:     strPtr(w.InitialPosture),
		RequiresAgent:      boolInt64Ptr(w.RequiresAgent),
		RequiresRepo:       boolInt64Ptr(w.RequiresRepo),
		SupportsBlueprints: boolInt64Ptr(w.SupportsBlueprints),
		ReportEnabled:      boolInt64Ptr(w.ReportEnabled),
		Phases:             jsonPtr(w.Phases),
		Presets:            jsonPtr(w.Presets),
		Request:            jsonPtr(w.Request),
		RowUntrusted:       w.Description != "",
	}
}

func (d Deps) readWorkflowRunDetails(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkflowRunDetailsRow, []recordrelations.Incomplete, error) {
	runs, err := d.WorkflowRuns.Runs(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, nil, err
	}
	filterID, _ := req.Equal["id"].(string)
	out := make([]recordrelations.WorkflowRunDetailsRow, 0, len(runs))
	for _, r := range runs {
		if filterID != "" && r.ID != filterID {
			continue
		}
		row := recordrelations.WorkflowRunDetailsRow{
			Id:              r.ID,
			WorkflowId:      r.WorkflowID,
			WorkflowVersion: r.WorkflowVersion,
			CurrentPhase:    strPtr(r.CurrentPhase),
			ParentRunId:     r.ParentRunID,
			Revision:        r.Revision,
			PauseReason:     strPtr(r.PauseReason),
			AttachPolicy:    strPtr(r.AttachPolicy),
			BlueprintPath:   strPtr(r.BlueprintPath),
			StartMessageId:  strPtr(r.StartMessageID),
			EndMessageId:    strPtr(r.EndMessageID),
		}
		if r.Failure != nil {
			row.FailureCode = strPtr(r.Failure.Code)
			row.FailurePhase = strPtr(r.Failure.Phase)
			row.FailureStage = strPtr(r.Failure.Stage)
			row.FailureRetryable = boolInt64Ptr(r.Failure.Retryable)
			row.FailureMessage = strPtr(r.Failure.Message)
		}
		row.RowUntrusted = row.PauseReason != nil || row.FailureMessage != nil
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Id < out[j].Id })
	return out, nil, nil
}

func (d Deps) readWorkflowPhases(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkflowPhasesRow, []recordrelations.Incomplete, error) {
	runs, err := d.WorkflowRuns.Runs(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, nil, err
	}
	filterRunID, _ := req.Equal["run_id"].(string)
	var out []recordrelations.WorkflowPhasesRow
	for _, r := range runs {
		if filterRunID != "" && r.ID != filterRunID {
			continue
		}
		phases, err := d.WorkflowRuns.Phases(ctx, r.ID)
		if err != nil {
			return nil, nil, err
		}
		for _, p := range phases {
			out = append(out, recordrelations.WorkflowPhasesRow{
				RunId:                 p.RunID,
				PhaseId:               p.PhaseID,
				Ordinal:               p.Ordinal,
				IsCurrent:             boolInt64(p.IsCurrent),
				Terminal:              boolInt64(p.Terminal),
				NextPhase:             strPtr(p.NextPhase),
				HumanApproval:         boolInt64(p.HumanApproval),
				AdvancesAutomatically: boolInt64(p.AdvancesAutomatically),
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RunId != out[j].RunId {
			return out[i].RunId < out[j].RunId
		}
		return out[i].Ordinal < out[j].Ordinal
	})
	return out, nil, nil
}
