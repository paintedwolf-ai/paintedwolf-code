package recordrelations

import (
	"errors"
	"fmt"
	"slices"
	"strings"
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
	// HasCard reports whether a tool declares an action card.
	HasCard func(tool string) bool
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
		if !vocab.Owners[e.Owner] {
			errs = append(errs, fmt.Errorf("record relation %s: owner %q is not a subsystem owner", name, e.Owner))
		}
		if e.RequiresTool != "" && !vocab.Tools[e.RequiresTool] {
			errs = append(errs, fmt.Errorf("record relation %s: required tool %q is not a native tool", name, e.RequiresTool))
		}
		if e.Evidence.Kind != NoEvidence && !vocab.EvidenceKinds[e.Evidence.Kind] {
			errs = append(errs, fmt.Errorf("record relation %s: unknown evidence kind %q", name, e.Evidence.Kind))
		}
		if card := e.Presentation; card != (Presentation{}) && !vocab.HasCard(card.Tool) {
			errs = append(errs, fmt.Errorf("record relation %s: presentation %q names no action card", name, card.Tool))
		}
		r := Relation{Name: name, Database: e.Database, Kind: e.Kind, Owner: e.Owner, ExecutionCapability: e.ExecutionCapability, RequiresTool: e.RequiresTool, WorkerRows: e.WorkerRows, Evidence: e.Evidence,
			Untrusted: e.Untrusted, Persistable: *e.Persistable, Completeness: e.Completeness, Subject: e.compiledSubject(), Requires: e.Requires, Disambiguates: e.Disambiguates, Presentation: e.Presentation}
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
		named := slices.Concat(e.Evidence.Identity, e.Evidence.Content, e.Untrusted)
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
		for _, col := range named {
			if !slices.Contains(all, col) {
				errs = append(errs, fmt.Errorf("record relation %s names undeclared column %s", name, col))
			}
		}
		for _, col := range slices.Concat(e.Evidence.Content, e.Untrusted) {
			if slices.Contains(r.Arguments, col) {
				errs = append(errs, fmt.Errorf("record relation %s: argument %s cannot carry content", name, col))
			}
		}
		out = append(out, r)
	}
	for _, r := range out {
		for _, q := range r.Pins() {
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
	return out, errors.Join(errs...)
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
