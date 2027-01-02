package catalogview

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/tools/argdiag"
)

// maxStatedFaults bounds the faults that a refusal lists. A row with more repeats
// few kinds of them, and the forms cover all.
const maxStatedFaults = 8

// RowFaults are all faults of one row, and the forms of the columns they are in.
type RowFaults struct {
	Faults []argdiag.Fault
	Forms  []ColumnForm
	// Columns are all that the row may have, where a fault is about the row and
	// no column corrects it.
	Columns []string
}

// Facts are what a refusal of the row states: each fault and the form of each
// column concerned, as data and as text.
func (found RowFaults) Facts(ctx context.Context) (map[string]any, error) {
	facts := map[string]any{"shape_faults": found.Faults, "shape_forms": found.Forms}
	var missing []string
	faults := make([]map[string]any, 0, maxStatedFaults)
	for i, fault := range found.Faults {
		if i == 0 {
			facts["reason"] = string(fault.Kind)
			if fault.Field != "" {
				facts["field"] = fault.Field
			}
		}
		if fault.Kind == argdiag.FaultMissing && fault.Column == "" {
			missing = append(missing, fault.Names...)
		}
		if i < maxStatedFaults {
			faults = append(faults, map[string]any{
				"kind": string(fault.Kind), "field": fault.Field, "names": fault.Names, "got": fault.Got, "want": fault.Want,
				"size": fault.Size, "limit": fault.Limit, "defect": string(fault.Defect.Kind), "at": fault.Defect.Offset + 1,
			})
		}
	}
	if len(found.Columns) > 0 {
		facts["record_columns"] = found.Columns
	}
	if len(missing) > 0 {
		facts["missing_required_paths"] = missing
	}
	forms := make([]map[string]any, len(found.Forms))
	for i, form := range found.Forms {
		forms[i] = map[string]any{"column": form.Column, "form": form.Form.String()}
	}
	for _, text := range []struct {
		fact, template string
		vars           map[string]any
	}{
		{"row_faults", "enrich/row-faults", map[string]any{"faults": faults, "more": len(found.Faults) - len(faults)}},
		{"column_forms", "enrich/column-forms", map[string]any{"forms": forms}},
	} {
		rendered, err := guidance.RenderGuidance(ctx, text.template, text.vars)
		if err != nil {
			return nil, err
		}
		facts[text.fact] = strings.TrimSpace(rendered)
	}
	return facts, nil
}
