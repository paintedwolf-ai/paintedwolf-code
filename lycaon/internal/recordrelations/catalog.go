// Package recordrelations holds the platform relation catalog: one entry per
// host record relation that sqlite3 reads through the record module. The
// typed form is generated from tools/record-relations.yaml.
package recordrelations

import (
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/lycaon/lycaon/config"
)

// Name is a relation name, shared by the catalog entry, the DDL and the reader.
type Name string

// Database is where a relation is declared.
type Database string

const (
	RootDatabase    Database = "root"
	RecordsDatabase Database = "records"
)

// Kind is the record kind, the permission axis for records. The set is closed:
// a sixth kind is a design change, never a catalog edit.
type Kind string

const (
	SessionKind      Kind = "session"
	SandboxKind      Kind = "sandbox"
	RootKind         Kind = "root"
	CoordinationKind Kind = "coordination"
	ReviewKind       Kind = "review"
)

// Kinds lists every record kind.
var Kinds = []Kind{SessionKind, SandboxKind, RootKind, CoordinationKind, ReviewKind}

// Completeness names when a read of the relation is incomplete.
type Completeness string

const (
	DeliveryOnly      Completeness = "delivery_only"
	RetainedBody      Completeness = "retained_body"
	LedgerWindow      Completeness = "ledger_window"
	GitHistory        Completeness = "git_history"
	InventoryRevision Completeness = "inventory_revision"
)

var completenessRules = []Completeness{DeliveryOnly, RetainedBody, LedgerWindow, GitHistory, InventoryRevision}

// NoEvidence marks a relation whose rows ground no citation.
const NoEvidence = "none"

// Evidence declares how a delivered row is credited.
type Evidence struct {
	Kind     string   `yaml:"kind"`
	Identity []string `yaml:"identity,omitempty"`
	Content  []string `yaml:"content,omitempty"`
}

// Source names where a host-built example takes a required value from.
type Source struct {
	Relation Name   `yaml:"relation"`
	Column   string `yaml:"column"`
	Order    string `yaml:"order"`
}

// Require is a column a read must pin by equality.
type Require struct {
	Column string `yaml:"column"`
	From   Source `yaml:"from"`
}

// Field accounts for one reader result field that is not a same-named column.
type Field struct {
	Field  string `yaml:"field"`
	Column string `yaml:"column,omitempty"`
	Drop   string `yaml:"drop,omitempty"`
}

// Entry is one catalog entry as authored.
type Entry struct {
	Database     Database     `yaml:"database"`
	Kind         Kind         `yaml:"kind"`
	Owner        string       `yaml:"owner"`
	Evidence     Evidence     `yaml:"evidence"`
	Untrusted    []string     `yaml:"untrusted"`
	Persistable  *bool        `yaml:"persistable"`
	Completeness Completeness `yaml:"completeness"`
	Requires     []Require    `yaml:"requires,omitempty"`
	Fields       []Field      `yaml:"fields,omitempty"`
}

// Catalog is the authored relation catalog.
type Catalog struct {
	Relations map[Name]Entry `yaml:"relations"`
}

// Load reads and validates the platform relation catalog.
func Load() (Catalog, error) {
	data, err := config.Read(config.RecordRelations)
	if err != nil {
		return Catalog{}, err
	}
	return Parse(data)
}

// Parse decodes a relation catalog and checks every entry is fully set.
func Parse(data []byte) (Catalog, error) {
	var c Catalog
	if err := config.DecodeYAML(data, &c); err != nil {
		return Catalog{}, fmt.Errorf("record relations: %w", err)
	}
	if len(c.Relations) == 0 {
		return Catalog{}, errors.New("record relations: empty catalog")
	}
	for _, name := range c.Names() {
		if err := c.Relations[name].validate(); err != nil {
			return Catalog{}, fmt.Errorf("record relation %s: %w", name, err)
		}
	}
	for _, name := range c.Names() {
		for _, r := range c.Relations[name].Requires {
			if _, ok := c.Relations[r.From.Relation]; !ok {
				return Catalog{}, fmt.Errorf("record relation %s: %s takes values from unknown relation %s", name, r.Column, r.From.Relation)
			}
		}
	}
	return c, nil
}

// Names lists entries in name order.
func (c Catalog) Names() []Name {
	names := make([]Name, 0, len(c.Relations))
	for name := range c.Relations {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool { return names[i] < names[j] })
	return names
}

func (e Entry) validate() error {
	switch e.Database {
	case RootDatabase:
		if e.Kind != RootKind {
			return errors.New("a root database relation must be of the root kind")
		}
	case RecordsDatabase:
	default:
		return fmt.Errorf("unknown database %q", e.Database)
	}
	if !slices.Contains(Kinds, e.Kind) {
		return fmt.Errorf("unknown record kind %q", e.Kind)
	}
	if !slices.Contains(completenessRules, e.Completeness) {
		return fmt.Errorf("unknown completeness rule %q", e.Completeness)
	}
	if e.Owner == "" {
		return errors.New("owner is required")
	}
	if e.Persistable == nil {
		return errors.New("persistable is required")
	}
	if e.Untrusted == nil {
		return errors.New("untrusted is required; write [] for none")
	}
	switch {
	case e.Evidence.Kind == "":
		return errors.New("evidence kind is required")
	case e.Evidence.Kind == NoEvidence && (len(e.Evidence.Identity) > 0 || len(e.Evidence.Content) > 0):
		return errors.New("evidence kind none declares no identity or content")
	case e.Evidence.Kind != NoEvidence && (len(e.Evidence.Identity) == 0 || len(e.Evidence.Content) == 0):
		return errors.New("evidence needs identity and content columns")
	}
	for _, r := range e.Requires {
		if r.Column == "" || r.From.Relation == "" || r.From.Column == "" || r.From.Order == "" {
			return errors.New("a required column needs a value source with an order")
		}
	}
	for _, f := range e.Fields {
		if f.Field == "" || (f.Column == "") == (f.Drop == "") {
			return fmt.Errorf("field %q needs exactly one of column or drop", f.Field)
		}
	}
	return nil
}
