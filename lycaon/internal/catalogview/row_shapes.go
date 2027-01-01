package catalogview

import (
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/argdiag"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// RowShape names a record relation whose new rows are checked against an
// operation schema. Every shape is declared here, so that loading a catalog
// proves that it has the schema.
type RowShape struct{ relation recordrelations.Name }

var rowShapes []RowShape

var (
	WorkerShape   = declareRowShape(recordrelations.Workers)
	LandingShape  = declareRowShape(recordrelations.Landings)
	DeliveryShape = declareRowShape(recordrelations.Deliveries)
)

func declareRowShape(relation recordrelations.Name) RowShape {
	shape := RowShape{relation: relation}
	rowShapes = append(rowShapes, shape)
	return shape
}

func (s RowShape) schema() string { return string(s.relation) + "_insert" }

func (s RowShape) in(operations *toolschema.Config) (map[string]any, error) {
	meta, ok := operations.ToolMeta(s.schema())
	if !ok || !tools.SchemaRequiresValidation(meta.ArgsSchema) {
		return nil, fmt.Errorf("no operation schema %s for the rows of %s", s.schema(), s.relation)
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
	for _, shape := range rowShapes {
		_, missing := shape.in(operations)
		err = errors.Join(err, missing)
	}
	return operations, err
}

// ValidateRow checks the columns of a new row against its shape.
func (v *View) ValidateRow(shape RowShape, columns map[string]any) error {
	if v == nil {
		return errors.New("session tool catalog unavailable")
	}
	if v.Unavailable != nil {
		return v.Unavailable
	}
	schema, err := shape.in(v.OperationSchemas)
	if err != nil {
		return err
	}
	if reject := tools.ValidateCallArguments(string(shape.relation), columns, schema, tools.ToolContext{}); reject != nil {
		nameColumn(reject.Data)
		return reject
	}
	return nil
}

// nameColumn states the first violation by the column, or the part of it, that
// the row's author wrote. A finding that already names its field stays.
func nameColumn(data map[string]any) {
	issues, _ := data["schema_issues"].([]argdiag.SchemaIssue)
	if len(issues) == 0 || data["field"] != nil || data["conflict_keys"] != nil {
		return
	}
	data["reason"] = issues[0].Problem
	if field := issues[0].Field(); field != "" {
		data["field"] = field
	}
}
