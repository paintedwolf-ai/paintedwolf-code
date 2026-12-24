package coordinationrecords

import (
	"context"
	"sort"

	"github.com/lycaon/lycaon/internal/recordrelations"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

func (d Deps) readWorkflows(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkflowsRow, error) {
	if d.IsWorker {
		// workflows is coordinator-only.
		return nil, nil
	}
	filterID, _ := req.Equal["id"].(string)
	filterSource, _ := req.Equal["source"].(string)
	var out []recordrelations.WorkflowsRow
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
			return nil, err
		}
		for _, w := range bundled {
			appendRow(workflowRowFromSummary("bundled", w))
		}
	}
	if d.WorkflowDrafts != nil && d.SessionID != "" {
		drafts, err := d.WorkflowDrafts.ListBySession(ctx, d.SessionID)
		if err != nil {
			return nil, err
		}
		for _, rec := range drafts {
			m, err := workflowdef.ParseManifestYAML([]byte(rec.ManifestYAML))
			if err != nil {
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
	return out, nil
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
