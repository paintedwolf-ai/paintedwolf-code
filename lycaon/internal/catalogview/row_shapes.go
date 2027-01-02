package catalogview

import (
	"errors"
	"fmt"
	"slices"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/argdiag"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// formedByPhase are relations whose JSON columns take what the phase of the
// running workflow asks for. Its review checks them and states that form.
var formedByPhase = []recordrelations.Name{recordrelations.Verdicts}

// shapedRelations are the relations with a column for which the agent writes
// JSON. An operation schema states the form of these columns, and may state the
// whole row.
func shapedRelations() []recordrelations.Name {
	var out []recordrelations.Name
	for _, relation := range recordrelations.All() {
		if relation.Write == nil || slices.Contains(formedByPhase, relation.Name) {
			continue
		}
		for _, column := range relation.Write.Columns {
			if column.Authority == recordrelations.ColumnAgent && column.Shape == recordrelations.ShapeJSON {
				out = append(out, relation.Name)
				break
			}
		}
	}
	return out
}

func rowSchemaName(relation recordrelations.Name) string { return string(relation) + "_insert" }

func rowSchema(operations *toolschema.Config, relation recordrelations.Name) (map[string]any, error) {
	meta, ok := operations.ToolMeta(rowSchemaName(relation))
	if !ok || !tools.SchemaRequiresValidation(meta.ArgsSchema) {
		return nil, fmt.Errorf("no operation schema %s for the rows of %s", rowSchemaName(relation), relation)
	}
	return meta.ArgsSchema, nil
}

// loadOperationSchemas reads the schemas of the operations that a command
// reaches. They stay apart from the tools that the model can call.
func loadOperationSchemas(eff *extpacks.EffectiveCatalog) (*toolschema.Config, error) {
	operations, err := extpacks.LoadEffectiveOperationSchemas(eff)
	if err != nil {
		return nil, err
	}
	for _, relation := range shapedRelations() {
		schema, missing := rowSchema(operations, relation)
		err = errors.Join(err, missing)
		if missing != nil {
			continue
		}
		written, _ := recordrelations.Lookup(string(relation))
		for name, column := range written.Write.Columns {
			if column.Authority == recordrelations.ColumnAgent && column.Shape == recordrelations.ShapeJSON {
				_, missing = columnForm(schema, relation, name)
				err = errors.Join(err, missing)
			}
		}
	}
	return operations, err
}

// ColumnForm is the form of the values that a column of a new row takes.
type ColumnForm struct {
	Column string
	Form   argdiag.Form
}

func columnForm(schema map[string]any, relation recordrelations.Name, column string) (argdiag.Form, error) {
	properties, _ := schema["properties"].(map[string]any)
	property, ok := properties[column].(map[string]any)
	if !ok {
		return argdiag.Form{}, fmt.Errorf("the operation schema %s states no form for %s", rowSchemaName(relation), column)
	}
	return argdiag.FormOf(property), nil
}

func (v *View) rowSchema(relation recordrelations.Name) (map[string]any, error) {
	if v == nil {
		return nil, errors.New("session tool catalog unavailable")
	}
	if v.Unavailable != nil {
		return nil, v.Unavailable
	}
	return rowSchema(v.OperationSchemas, relation)
}

// ColumnForm returns the form that the check of a new row holds a column to.
func (v *View) ColumnForm(relation recordrelations.Name, column string) (argdiag.Form, error) {
	schema, err := v.rowSchema(relation)
	if err != nil {
		return argdiag.Form{}, err
	}
	return columnForm(schema, relation, column)
}

// CheckRow finds everything in a new row that its columns do not take. It checks
// no change of a row that exists.
func (v *View) CheckRow(r recordrelations.WriteRequest) (RowFaults, error) {
	var found RowFaults
	if r.Op != recordrelations.RequestInsert || !slices.Contains(shapedRelations(), r.Relation) {
		return found, nil
	}
	schema, err := v.rowSchema(r.Relation)
	if err != nil {
		return found, err
	}
	relation, _ := recordrelations.Lookup(string(r.Relation))
	row := map[string]any{}
	var unread []string
	for _, name := range slices.Sorted(slices.Values(r.Columns)) {
		value, column := r.Values[name], relation.Write.Columns[name]
		if value == nil || column.Authority != recordrelations.ColumnAgent {
			continue
		}
		if text, ok := value.(string); ok && column.Shape == recordrelations.ShapeJSON {
			decoded, valid := argdiag.ReadJSON(text)
			if !valid {
				unread = append(unread, name)
				found.Faults = append(found.Faults, argdiag.JSONFault(name, text))
				continue
			}
			value = decoded
		}
		row[name] = value
	}
	if err := tools.ValidateToolArgs(schema, row); err != nil {
		var invalid *jsonschema.ValidationError
		if !errors.As(err, &invalid) {
			return RowFaults{}, err
		}
		found.Faults = append(found.Faults, given(argdiag.Faults(invalid), unread)...)
	}
	for _, column := range argdiag.Columns(found.Faults) {
		form, err := columnForm(schema, r.Relation, column)
		if err != nil {
			return RowFaults{}, err
		}
		found.Forms = append(found.Forms, ColumnForm{Column: column, Form: form})
	}
	if argdiag.NeedsColumns(found.Faults) {
		properties, _ := schema["properties"].(map[string]any)
		for name := range properties {
			if relation.Write.Columns[name].Authority == recordrelations.ColumnAgent {
				found.Columns = append(found.Columns, name)
			}
		}
		slices.Sort(found.Columns)
	}
	return found, nil
}

// given leaves out that the row lacks a column which was written and could not
// be read.
func given(faults []argdiag.Fault, unread []string) []argdiag.Fault {
	out := faults[:0]
	for _, fault := range faults {
		if fault.Column == "" {
			switch fault.Kind {
			case argdiag.FaultMissing:
				fault.Names = slices.DeleteFunc(fault.Names, func(name string) bool { return slices.Contains(unread, name) })
				if len(fault.Names) == 0 {
					continue
				}
			case argdiag.FaultOneRequired:
				if slices.ContainsFunc(fault.Names, func(name string) bool { return slices.Contains(unread, name) }) {
					continue
				}
			}
		}
		out = append(out, fault)
	}
	return out
}
