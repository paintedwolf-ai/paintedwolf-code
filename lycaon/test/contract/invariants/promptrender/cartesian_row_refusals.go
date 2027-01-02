package promptrender

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// rowRefusal is a new row whose columns do not take what was written in them.
type rowRefusal struct {
	state    string
	relation recordrelations.Name
	row      map[string]any
}

// rowRefusals reach every kind of fault, one fault and several, more than a
// refusal lists, and columns with and without members that have to be there.
func rowRefusals() []rowRefusal {
	return []rowRefusal{
		{"no JSON", recordrelations.Workers, map[string]any{"brief": "do it"}},
		{"unclosed", recordrelations.Deliveries, map[string]any{"leg_status": "complete", "summary": "s", "coverage_gaps": `[{"id": "a"`}},
		{"text after the value", recordrelations.Notes, map[string]any{"reply_to": `[1] 2`}},
		{"one of two columns", recordrelations.Workers, map[string]any{"agent_type": "reader"}},
		{"several faults", recordrelations.Deliveries, map[string]any{"coverage_gaps": `["a", {"id": "b"}]`, "verification": `{"method": "look"}`}},
		{"more faults than are listed", recordrelations.Deliveries, map[string]any{"leg_status": "complete", "summary": "s", "coverage_gaps": `[1, 2, 3, 4, 5, 6, 7, 8, 9, 10]`}},
		{"type", recordrelations.Notes, map[string]any{"reply_to": `7`}},
		{"too small", recordrelations.Notes, map[string]any{"reply_to": `[0]`}},
		{"not allowed", recordrelations.ScanRequests, map[string]any{"categories": `["everything"]`}},
		{"too few", recordrelations.ScanRequests, map[string]any{"paths": `[]`}},
		{"too long", recordrelations.UserQuestions, map[string]any{"secret": `{"name": "` + strings.Repeat("n", 81) + `"}`}},
		{"unknown member", recordrelations.FanoutLegs, map[string]any{"scope": `{"folder": "app"}`}},
		{"unknown column", recordrelations.Workers, map[string]any{"agent_type": "reader", "brief": `{"goal": "g", "done_when": ["d"]}`, "stop": int64(1)}},
		{"open object", recordrelations.WorkflowCompositions, map[string]any{"params": `[]`}},
		{"pattern", recordrelations.StandingWatches, map[string]any{"conditions": `[{"kind": "git_ref", "root": "app", "ref": "main"}]`}},
		{"none of the forms", recordrelations.StandingWatches, map[string]any{"conditions": `[{"kind": "moon"}]`}},
	}
}

// runRowRefusals delivers each refused row to every recipient that may write its
// relation. The text names each column at fault with its form.
func runRowRefusals(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	view, err := catalogview.Build(ctx, configlayout.FindModuleRoot(), s.Catalog)
	if err != nil {
		return err
	}
	type refused struct {
		rowRefusal
		forms   []catalogview.ColumnForm
		columns []string
		facts   map[string]any
	}
	var rows []refused
	for _, one := range rowRefusals() {
		r := recordrelations.WriteRequest{Relation: one.relation, Op: recordrelations.RequestInsert, Position: 1, Values: one.row}
		for column := range one.row {
			r.Columns = append(r.Columns, column)
		}
		found, err := view.CheckRow(r)
		if err != nil {
			return err
		}
		if len(found.Faults) == 0 {
			return fmt.Errorf("the row %q has no fault", one.state)
		}
		facts, err := found.Facts(ctx)
		if err != nil {
			return err
		}
		facts["record_relation"], facts["database_row"] = string(one.relation), r.Position
		rows = append(rows, refused{rowRefusal: one, forms: found.Forms, columns: found.Columns, facts: facts})
	}
	faults := make([]error, len(cells))
	err = runCellSweeps(ctx, cells, sum, func(ctx context.Context, i int, cell oarproducers.AuthCell, part *CartesianSummary) error {
		if cell.Reach.Status("command") != toolreach.Callable {
			return nil
		}
		for _, row := range rows {
			if !cell.Auth.Reader.CanWriteRecordRelation(row.relation, recordrelations.WriteFormInsert) {
				continue
			}
			obs := h.ObserveRejectedTool(ctx, cell, "command", nil, &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: row.facts})
			label := fmt.Sprintf("row/%s/%s/%s", row.relation, row.state, cell.Label)
			for _, form := range row.forms {
				if !strings.Contains(obs.Body, form.Form.String()) {
					faults[i] = errors.Join(faults[i], fmt.Errorf("%s: the refusal does not give the form of %s: %+v", label, form.Column, obs))
				}
			}
			for _, column := range row.columns {
				if !strings.Contains(obs.HostActions, column) {
					faults[i] = errors.Join(faults[i], fmt.Errorf("%s: the refusal does not name the column %s: %+v", label, column, obs))
				}
			}
			part.Violations = append(part.Violations, remedyMissing(label, obs)...)
			part.Violations = append(part.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
		}
		return nil
	})
	return errors.Join(append(faults, err)...)
}
