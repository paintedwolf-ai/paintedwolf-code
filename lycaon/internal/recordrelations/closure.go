package recordrelations

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Column is one DDL column of a record relation.
type Column struct {
	Name     string
	Type     string // TEXT or INTEGER
	Required bool
	Hidden   bool
}

// Table is a record relation as the DDL declares it.
type Table struct {
	Database Database
	Columns  []Column
}

// Vocabulary is the platform vocabulary an entry may use.
type Vocabulary struct {
	Owners        map[string]bool
	Tools         map[string]bool
	EvidenceKinds map[string]bool
}

// Close joins the catalog with the DDL. Every entry must have exactly one
// table in its database and every record table one entry; every column an
// entry names must be declared, and hidden columns only follow visible ones.
func Close(c Catalog, tables map[Name]Table, vocab Vocabulary) ([]Relation, error) {
	var errs []error
	for name := range tables {
		if _, ok := c.Relations[name]; !ok {
			errs = append(errs, fmt.Errorf("record table %s has no catalog entry", name))
		}
	}
	out := make([]Relation, 0, len(c.Relations))
	for _, name := range c.Names() {
		e := c.Relations[name]
		t, ok := tables[name]
		if !ok {
			errs = append(errs, fmt.Errorf("record relation %s has no DDL", name))
			continue
		}
		if t.Database != e.Database {
			errs = append(errs, fmt.Errorf("record relation %s is declared in the %s database, catalog says %s", name, t.Database, e.Database))
		}
		if !vocab.Owners[e.Owner] && !slices.Contains(c.Owners, e.Owner) {
			errs = append(errs, fmt.Errorf("record relation %s: owner %q is not a subsystem owner", name, e.Owner))
		}
		if e.RequiresTool != "" && !vocab.Tools[e.RequiresTool] {
			errs = append(errs, fmt.Errorf("record relation %s: required tool %q is not a native tool", name, e.RequiresTool))
		}
		if e.Evidence.Kind != NoEvidence && !vocab.EvidenceKinds[e.Evidence.Kind] {
			errs = append(errs, fmt.Errorf("record relation %s: unknown evidence kind %q", name, e.Evidence.Kind))
		}
		if strings.TrimSpace(e.Label) == "" {
			errs = append(errs, fmt.Errorf("record relation %s has no label", name))
		}
		r := Relation{Name: name, Database: e.Database, Kind: e.Kind, FurtherKinds: e.FurtherKinds, Owner: e.Owner, ExecutionCapability: e.ExecutionCapability, RequiresTool: e.RequiresTool, WorkerRows: e.WorkerRows, Evidence: e.Evidence, ReadColumns: e.ReadColumns, ShowsEnd: e.ShowsEnd,
			Untrusted: e.Untrusted, FileText: e.FileText, Persistable: *e.Persistable, Completeness: e.Completeness, Subject: e.compiledSubject(), Requires: e.Requires, Disambiguates: e.Disambiguates, Pattern: e.Pattern, ReadsFrom: e.ReadsFrom, Label: e.Label, Presentation: e.Presentation, ReleasedReads: e.ReleasedReads, Watch: e.Watch, Write: e.Write}
		for _, col := range t.Columns {
			if col.Hidden {
				r.Arguments = append(r.Arguments, col.Name)
				continue
			}
			if len(r.Arguments) > 0 {
				errs = append(errs, fmt.Errorf("record relation %s: visible column %s follows an argument", name, col.Name))
			}
			if col.Type != "TEXT" && col.Type != "INTEGER" {
				errs = append(errs, fmt.Errorf("record relation %s: visible column %s has unsupported type %q", name, col.Name, col.Type))
			}
			if col.Name == "untrusted" && (col.Type != "INTEGER" || !col.Required) {
				errs = append(errs, fmt.Errorf("record relation %s: untrusted marker column must be INTEGER NOT NULL (got type %q required=%t)", name, col.Type, col.Required))
			}
			r.Columns = append(r.Columns, col.Name)
		}
		all := append(slices.Clone(r.Columns), r.Arguments...)
		named := slices.Concat(e.Evidence.Identity, e.Evidence.Content, e.ReadColumns.Identity, e.ReadColumns.Content, e.Untrusted)
		if e.ShowsEnd.Declared() {
			named = append(append(named, e.ShowsEnd.ID), e.ShowsEnd.By...)
		}
		for _, q := range e.pins() {
			named = append(named, q.Column)
		}
		if total := e.Presentation.Total; total != nil {
			named = append(named, total.Sum, total.Level, total.Whole)
		}
		mappedCols := make(map[string]bool, len(e.Fields))
		for _, f := range e.Fields {
			if f.Column != "" {
				named = append(named, f.Column)
				mappedCols[f.Column] = true
			}
		}
		for _, f := range e.Fields {
			if f.Drop != DropDerived && f.Drop != DropUnhomed {
				continue
			}
			if idx := strings.LastIndex(f.Field, "."); idx >= 0 {
				colName := f.Field[idx+1:]
				if slices.Contains(r.Columns, colName) && !mappedCols[colName] {
					errs = append(errs, fmt.Errorf("record relation %s drops %q (%s), but column %s exists", name, f.Field, f.Drop, colName))
				}
			}
		}
		if e.Pattern != "" {
			named = append(named, e.Pattern)
		}
		if e.ReadsFrom != "" {
			named = append(named, e.ReadsFrom)
		}
		named = append(named, e.Watch.namedColumns()...)
		for _, col := range named {
			if !slices.Contains(all, col) {
				errs = append(errs, fmt.Errorf("record relation %s names undeclared column %s", name, col))
			}
		}
		for _, col := range slices.Concat(e.Evidence.Content, e.ReadColumns.Content, e.Untrusted) {
			if slices.Contains(r.Arguments, col) {
				errs = append(errs, fmt.Errorf("record relation %s: argument %s cannot carry content", name, col))
			}
		}
		if e.Write != nil {
			for _, col := range t.Columns {
				if spec, ok := e.Write.Columns[col.Name]; ok && spec.Authority == ColumnAgent {
					spec.Shape = effectiveWriteShape(spec, col.Type)
					e.Write.Columns[col.Name] = spec
				}
			}
			errs = append(errs, validateWriteClosure(name, e.Write, r.Columns, r.Arguments)...)
		}
		out = append(out, r)
	}
	errs = append(errs, validateCrossRelationWriteShapes(out, tables)...)
	errs = append(errs, validateUniqueWriteOperationIDs(out)...)
	errs = append(errs, validateDatabaseLabels(c.DatabaseLabels)...)
	toolToOps, err := ResolveReleasedToolOperations(out, nil, nil)
	if err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, validateRetiredNoEffect(c.RetiredNoEffect, out, toolToOps)...)
	for _, r := range out {
		if r.Write != nil {
			errs = append(errs, validateReferences(r, tables)...)
		}
		for _, q := range r.Pins() {
			if q.Example != "" {
				continue
			}
			src, ok := tables[q.From.Relation]
			if !ok || src.Database != r.Database {
				errs = append(errs, fmt.Errorf("record relation %s takes %s from %s, outside its database", r.Name, q.Column, q.From.Relation))
				continue
			}
			for _, col := range []string{q.From.Column, q.From.Order} {
				if !slices.ContainsFunc(src.Columns, func(c Column) bool { return c.Name == col && !c.Hidden }) {
					errs = append(errs, fmt.Errorf("record relation %s takes %s from undeclared %s.%s", r.Name, q.Column, q.From.Relation, col))
				}
			}
		}
	}
	errs = append(errs, checkReleasedReads(out))
	return out, errors.Join(errs...)
}

func validateWriteClosure(name Name, w *WriteSpec, visible, args []string) []error {
	var errs []error
	if err := w.validate(); err != nil {
		errs = append(errs, fmt.Errorf("record relation %s: %w", name, err))
	}
	for _, col := range visible {
		if _, ok := w.Columns[col]; !ok {
			errs = append(errs, fmt.Errorf("record relation %s: write block omits visible column %s", name, col))
		}
	}
	for col := range w.Columns {
		if slices.Contains(args, col) {
			errs = append(errs, fmt.Errorf("record relation %s: write block cannot classify hidden argument %s", name, col))
		} else if !slices.Contains(visible, col) {
			errs = append(errs, fmt.Errorf("record relation %s: write block names undeclared column %s", name, col))
		}
	}
	for _, op := range w.Operations {
		for _, f := range op.Forms {
			if f.Kind != WriteFormUpdate {
				continue
			}
			for _, col := range f.Columns {
				spec, ok := w.Columns[col]
				if !ok {
					errs = append(errs, fmt.Errorf("record relation %s: operation %s update form names undeclared column %s", name, op.ID, col))
					continue
				}
				if spec.Authority != ColumnAgent {
					errs = append(errs, fmt.Errorf("record relation %s: operation %s update form cannot target host column %s", name, op.ID, col))
				}
			}
		}
		for _, owner := range op.Owner {
			for _, col := range slices.Concat(owner.RequiredColumns, owner.HostColumns, owner.ForbiddenColumns) {
				if !slices.Contains(visible, col) {
					errs = append(errs, fmt.Errorf("record relation %s: operation %s owner %s names undeclared column %s", name, op.ID, owner.Role, col))
				}
			}
		}
	}
	return errs
}

func validateReferences(r Relation, tables map[Name]Table) []error {
	var errs []error
	for _, col := range r.Columns {
		ref := r.Write.Columns[col].References
		if ref == nil {
			continue
		}
		target, ok := tables[ref.Relation]
		if !ok || target.Database != r.Database || !slices.ContainsFunc(target.Columns, func(c Column) bool { return c.Name == ref.Column && !c.Hidden }) {
			errs = append(errs, fmt.Errorf("record relation %s: %s references undeclared %s.%s in its database", r.Name, col, ref.Relation, ref.Column))
		}
	}
	return errs
}

func validateUniqueWriteOperationIDs(relations []Relation) []error {
	var errs []error
	seen := map[string]Name{}
	for _, r := range relations {
		if r.Write == nil {
			continue
		}
		for _, op := range r.Write.Operations {
			if prev, exists := seen[op.ID]; exists {
				errs = append(errs, fmt.Errorf("write operation id %q declared on both %s and %s", op.ID, prev, r.Name))
			} else {
				seen[op.ID] = r.Name
			}
		}
	}
	return errs
}

func effectiveWriteShape(spec WriteColumnSpec, ddlType string) ColumnShape {
	if spec.Shape != "" {
		return spec.Shape
	}
	if ddlType == "INTEGER" {
		return ShapeInteger
	}
	return ShapeText
}

func validateCrossRelationWriteShapes(relations []Relation, tables map[Name]Table) []error {
	var errs []error
	type seenShape struct {
		rel   Name
		shape ColumnShape
	}
	seen := map[string]seenShape{}
	for _, r := range relations {
		if r.Write == nil {
			continue
		}
		ddlByName := map[string]string{}
		for _, c := range tables[r.Name].Columns {
			ddlByName[c.Name] = c.Type
		}
		for _, col := range r.Columns {
			spec, ok := r.Write.Columns[col]
			if !ok || spec.Authority != ColumnAgent {
				continue
			}
			shape := effectiveWriteShape(spec, ddlByName[col])
			if prev, exists := seen[col]; exists && prev.shape != shape {
				errs = append(errs, fmt.Errorf("agent-written column %q has conflicting shapes: %s (%s) vs %s (%s)",
					col, prev.rel, prev.shape, r.Name, shape))
			} else if !exists {
				seen[col] = seenShape{rel: r.Name, shape: shape}
			}
		}
	}
	return errs
}

// Verify checks that the compiled catalog matches the DDL a session loads, so a
// binary built from a stale generation refuses to register the module.
func Verify(tables map[Name]Table) error {
	if len(tables) != len(compiled) {
		return fmt.Errorf("record module: %d DDL relations, %d catalog entries", len(tables), len(compiled))
	}
	for _, r := range compiled {
		t, ok := tables[r.Name]
		if !ok || t.Database != r.Database {
			return fmt.Errorf("record module: %s is not declared in the %s database", r.Name, r.Database)
		}
		var cols, args []string
		for _, c := range t.Columns {
			if c.Hidden {
				args = append(args, c.Name)
			} else {
				cols = append(cols, c.Name)
			}
		}
		if !slices.Equal(cols, r.Columns) || !slices.Equal(args, r.Arguments) {
			return fmt.Errorf("record module: %s columns differ from its catalog generation", r.Name)
		}
	}
	return nil
}

func validateRetiredNoEffect(names []string, relations []Relation, toolToOps map[string][]string) []error {
	if len(names) == 0 {
		return nil
	}
	inventory := toolcontract.ReleasedV102ToolInventory()
	inInventory := make(map[string]bool, len(inventory))
	for _, tool := range inventory {
		inInventory[tool] = true
	}
	readTools := map[string]bool{}
	for _, rel := range relations {
		for tool := range rel.ReleasedReads {
			readTools[tool] = true
		}
	}
	seen := map[string]bool{}
	var errs []error
	for _, raw := range names {
		tool := strings.TrimSpace(raw)
		switch {
		case tool == "" || !inInventory[tool]:
			errs = append(errs, fmt.Errorf("record relations: retired_no_effect entry %q is not in the frozen released tool inventory", raw))
		case seen[tool]:
			errs = append(errs, fmt.Errorf("record relations: duplicate retired_no_effect entry %q", tool))
		case len(toolToOps[tool]) > 0:
			errs = append(errs, fmt.Errorf("record relations: retired_no_effect entry %q conflicts with write operations %v", tool, toolToOps[tool]))
		case readTools[tool]:
			errs = append(errs, fmt.Errorf("record relations: retired_no_effect entry %q conflicts with released_reads", tool))
		}
		seen[tool] = true
	}
	return errs
}
