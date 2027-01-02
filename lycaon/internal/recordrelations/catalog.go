// Package recordrelations holds the platform relation catalog: one entry per
// host record relation that sqlite3 reads through the record module. The
// typed form is generated from tools/record-relations.yaml.
package recordrelations

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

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

var allKinds = []Kind{SessionKind, SandboxKind, RootKind, CoordinationKind, ReviewKind}

// ValidKind reports whether k is one of the five closed record kinds.
func ValidKind(k Kind) bool { return slices.Contains(allKinds, k) }

// ExecutionCapability marks a relation whose admitted statement starts a
// host producer (command runner or readiness prober). Empty means passive.
type ExecutionCapability string

const (
	ExecutionNone          ExecutionCapability = ""
	ExecutionCommand       ExecutionCapability = "command_execution"
	ExecutionLoopbackProbe ExecutionCapability = "loopback_probe"
)

var executionCapabilities = []ExecutionCapability{ExecutionNone, ExecutionCommand, ExecutionLoopbackProbe}

// Completeness names when a read of the relation is incomplete.
type Completeness string

const (
	DeliveryOnly      Completeness = "delivery_only"
	RetainedBody      Completeness = "retained_body"
	LedgerWindow      Completeness = "ledger_window"
	GitHistory        Completeness = "git_history"
	InventoryRevision Completeness = "inventory_revision"
	// HostSnapshot is one capture of the host, which can omit facts the
	// platform withholds.
	HostSnapshot Completeness = "host_snapshot"
)

var completenessRules = []Completeness{DeliveryOnly, RetainedBody, LedgerWindow, GitHistory, InventoryRevision, HostSnapshot}

// NoSubject marks a records relation that only qualifies what others hold.
const NoSubject = "none"

// TimeSubject is the subject of the relations that hold the clock.
const TimeSubject = "time"

// NoEvidence marks a relation whose rows ground no citation.
const NoEvidence = "none"

// Evidence declares how a delivered row is credited.
type Evidence struct {
	Kind     string   `yaml:"kind"`
	Identity []string `yaml:"identity,omitempty"`
	Content  []string `yaml:"content,omitempty"`
}

// Carried reports a relation whose delivered rows can ground a citation.
func (e Evidence) Carried() bool { return e.Kind != "" && e.Kind != NoEvidence }

// Columns are the columns a read selects unchanged to earn credit.
func (e Evidence) Columns() []string {
	out := slices.Clone(e.Identity)
	for _, column := range e.Content {
		if !slices.Contains(out, column) {
			out = append(out, column)
		}
	}
	return out
}

// Presentation is what the card of a read of the relation counts.
type Presentation struct {
	// Noun is what a complete read states it found. Empty states no number.
	Noun string `yaml:"noun,omitempty"`
	// Total counts through columns instead of rows.
	Total *Total `yaml:"total,omitempty"`
}

// Total declares a relation whose rows are counts: Sum is added up by Level,
// and Whole is 1 on a row that counts its whole scope.
type Total struct {
	Sum   string `yaml:"sum"`
	Level string `yaml:"level"`
	Whole string `yaml:"whole"`
}

// ReadColumns declares the columns whose complete delivery is their
// recipient's read of the row's message. It grounds no citation.
type ReadColumns struct {
	Identity []string `yaml:"identity"`
	Content  []string `yaml:"content"`
}

// Declared reports whether the relation records reads.
func (r ReadColumns) Declared() bool { return len(r.Content) > 0 }

// Work is a kind of work whose end a session is owed, as the owed results name it.
type Work string

const (
	// ScanWork is one security scan.
	ScanWork Work = "scan"
	// WorkerWork is one round of a worker.
	WorkerWork Work = "worker_result"
)

// ShowsEnd declares that a delivered row shows how a piece of work ended.
type ShowsEnd struct {
	Work Work `yaml:"work"`
	// ID is the column or argument that names the work.
	ID string `yaml:"id"`
	// By are further columns and arguments that choose the rows of whole pieces
	// of work.
	By []string `yaml:"by,omitempty"`
}

// Declared reports whether the relation shows how work ended.
func (s ShowsEnd) Declared() bool { return s.Work != "" }

// End names one piece of work whose end was shown.
type End struct {
	Work Work
	ID   string
}

// Source names where a host-built example takes a required value from.
type Source struct {
	Relation Name   `yaml:"relation"`
	Column   string `yaml:"column"`
	Order    string `yaml:"order"`
}

// Require is a column a read must pin by equality. Its value in an example comes
// from a record, or is Example when no record holds one.
type Require struct {
	Column  string `yaml:"column"`
	From    Source `yaml:"from,omitempty"`
	Example string `yaml:"example,omitempty"`
}

// Field accounts for one field of a reader's typed result that is not a
// same-named column of the relation its declaring type becomes rows of. Field is the Go type and the JSON name, as in
// recall.Hit.observed_at. A column mapping still accounts for the fields
// below it; a drop accounts for the whole field.
type Field struct {
	Field  string `yaml:"field"`
	Column string `yaml:"column,omitempty"`
	Drop   Drop   `yaml:"drop,omitempty"`
}

// Drop is why a result field has no column of its own.
type Drop string

const (
	// DropDerived is computed by a query over columns: counts, groupings,
	// presence and values read from the file a column names.
	DropDerived Drop = "derived"
	// DropEcho repeats the request or its mode.
	DropEcho Drop = "echo"
	// DropPaging is a cursor, page bound or truncation flag that keyset
	// predicates and LIMIT replace.
	DropPaging Drop = "paging"
	// DropProse is a note, hint or next step written for the model.
	DropProse Drop = "prose"
	// DropReceipt is the survey receipt the prompt loop reads.
	DropReceipt Drop = "receipt"
	// DropRelated is carried by the rows of another relation.
	DropRelated Drop = "related"
	// DropUnhomed has no column in the schema.
	DropUnhomed Drop = "unhomed"
)

var drops = []Drop{DropDerived, DropEcho, DropPaging, DropProse, DropReceipt, DropRelated, DropUnhomed}

// WorkerRows names the workers that can have rows of a relation.
type WorkerRows string

const (
	// WorkerRowsAny is a relation any worker can have rows of.
	WorkerRowsAny WorkerRows = ""
	// WorkerRowsNone is a relation only the coordinator has rows of.
	WorkerRowsNone WorkerRows = "none"
	// WorkerRowsReviewAssignment is a relation only a worker holding a review
	// assignment has rows of.
	WorkerRowsReviewAssignment WorkerRows = "review_assignment"
)

var workerRows = []WorkerRows{WorkerRowsAny, WorkerRowsNone, WorkerRowsReviewAssignment}

// Reader marks a relation that no current tool reads.
type Reader string

// ReaderNone is the only reader marker.
const ReaderNone Reader = "none"

// Entry is one catalog entry as authored.
type Entry struct {
	Database Database `yaml:"database"`
	Kind     Kind     `yaml:"kind"`
	// FurtherKinds are the kinds of rows that do not have the relation's own
	// kind. Each row has exactly one kind.
	FurtherKinds        []Kind              `yaml:"further_kinds,omitempty"`
	Owner               string              `yaml:"owner"`
	ExecutionCapability ExecutionCapability `yaml:"execution_capability,omitempty"`
	// RequiresTool is a native tool the reader's profile must allow besides the kind.
	RequiresTool string      `yaml:"requires_tool,omitempty"`
	WorkerRows   WorkerRows  `yaml:"worker_rows,omitempty"`
	Evidence     Evidence    `yaml:"evidence"`
	ReadColumns  ReadColumns `yaml:"read_columns,omitempty"`
	Untrusted    []string    `yaml:"untrusted"`
	// FileText names the columns that carry text of files. Its delivery is
	// recorded before the rows are returned.
	FileText     []string     `yaml:"file_text,omitempty"`
	ShowsEnd     ShowsEnd     `yaml:"shows_end,omitempty"`
	Persistable  *bool        `yaml:"persistable"`
	Completeness Completeness `yaml:"completeness"`
	Subject      string       `yaml:"subject,omitempty"`
	Requires     []Require    `yaml:"requires,omitempty"`
	// Disambiguates lists columns a query must read when the required values
	// name more than one record.
	Disambiguates []Require `yaml:"disambiguates,omitempty"`
	// Label is what a step that read only this relation is called.
	Label        string       `yaml:"label"`
	Presentation Presentation `yaml:"presentation,omitempty"`
	// Pattern is the column whose LIKE and GLOB patterns reach the reader.
	Pattern string `yaml:"pattern,omitempty"`
	// ReadsFrom is the integer column whose lower bound the reader applies, so
	// that a statement about the last rows does not read all of them. The owner of
	// the rows also binds how far they reach.
	ReadsFrom string  `yaml:"reads_from,omitempty"`
	Fields    []Field `yaml:"fields,omitempty"`
	// Reader is none for a relation that no current tool reads. Every entry
	// states either fields or reader none.
	Reader Reader `yaml:"reader,omitempty"`
	// ReleasedReads says, for each released tool that read these rows, which of
	// them a call asked for.
	ReleasedReads map[string][]ReleasedRead `yaml:"released_reads,omitempty"`
	// Watch declares subscription watchability metadata for this relation.
	Watch *Watch `yaml:"watch,omitempty"`
	// Write declares how a relation may be written. Nil means read-only.
	Write *WriteSpec `yaml:"write,omitempty"`
}

// Catalog is the authored relation catalog.
type Catalog struct {
	// Owners are the subsystems that own relations and no tool.
	Owners []string `yaml:"owners"`
	// OutcomeNoticesUnknown is told when the outcomes of written records cannot
	// be read.
	OutcomeNoticesUnknown string           `yaml:"outcome_notices_unknown"`
	RowCounts             RowCountText     `yaml:"row_counts"`
	Unmatched             UnmatchedText    `yaml:"unmatched"`
	ResultWorker          ResultWorkerText `yaml:"result_worker"`
	AfterCommand          AfterCommandText `yaml:"after_command"`
	// DatabaseLabels name the steps that no single relation can name.
	DatabaseLabels map[Database]DatabaseLabels `yaml:"database_labels"`
	// RetiredNoEffect names released tools whose feature is gone or that
	// performed no state change, so a saved denial or grant translates to nothing.
	RetiredNoEffect []string       `yaml:"retired_no_effect,omitempty"`
	Relations       map[Name]Entry `yaml:"relations"`
}

// retiredNoEffect is populated by relations.generated.go.
var retiredNoEffect map[string]bool

// RetiredNoEffect reports whether a released tool is explicitly declared as
// having no successor effect (its denial and grant translate to nothing).
func RetiredNoEffect(tool string) bool {
	return retiredNoEffect[strings.TrimSpace(tool)]
}

// Load reads and validates the platform relation catalog.
func Load() (Catalog, error) {
	data, err := config.Read(config.RecordRelations)
	if err != nil {
		return Catalog{}, err
	}
	c, err := Parse(data)
	if err == nil && strings.TrimSpace(c.OutcomeNoticesUnknown) == "" {
		err = errors.New("record relations: outcome_notices_unknown has no words")
	}
	for _, text := range []string{c.RowCounts.Changed, c.RowCounts.Same, c.Unmatched.Change, c.Unmatched.Add, c.Unmatched.Rows, c.ResultWorker.Stopped, c.ResultWorker.Unread, c.ResultWorker.Scratch, c.AfterCommand.Outcome, c.AfterCommand.ReadBeforeLanding} {
		if err == nil && strings.TrimSpace(text) == "" {
			err = errors.New("record relations: row_counts, unmatched, result_worker or after_command has no words")
		}
	}
	return c, err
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
		for _, r := range c.Relations[name].pins() {
			if r.Example != "" {
				continue
			}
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

// pins lists every column a read may have to name.
func (e Entry) pins() []Require { return slices.Concat(e.Requires, e.Disambiguates) }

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
	if !slices.Contains(allKinds, e.Kind) {
		return fmt.Errorf("unknown record kind %q", e.Kind)
	}
	for i, k := range e.FurtherKinds {
		if !slices.Contains(allKinds, k) || k == e.Kind || slices.Contains(e.FurtherKinds[:i], k) {
			return fmt.Errorf("further kind %q is unknown or named twice", k)
		}
	}
	if len(e.FurtherKinds) > 0 && (e.Database == RootDatabase || e.ExecutionCapability != ExecutionNone) {
		return errors.New("a root relation and one that starts an execution have a single kind")
	}
	if !slices.Contains(executionCapabilities, e.ExecutionCapability) {
		return fmt.Errorf("unknown execution_capability %q", e.ExecutionCapability)
	}
	if !slices.Contains(workerRows, e.WorkerRows) {
		return fmt.Errorf("unknown worker_rows %q", e.WorkerRows)
	}
	if !slices.Contains(completenessRules, e.Completeness) {
		return fmt.Errorf("unknown completeness rule %q", e.Completeness)
	}
	if e.Owner == "" {
		return errors.New("owner is required")
	}
	if err := e.validateReleasedReads(); err != nil {
		return err
	}
	if (e.Subject != "") != (e.Database == RecordsDatabase) {
		return errors.New("a records relation states its subject or none, and a root relation states no subject")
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
	if (len(e.ReadColumns.Identity) > 0) != (len(e.ReadColumns.Content) > 0) {
		return errors.New("read_columns needs identity and content columns")
	}
	if e.ReadColumns.Declared() && e.Evidence.Kind != NoEvidence {
		return errors.New("a relation declares evidence or read_columns, not both")
	}
	if end := e.ShowsEnd; !slices.Contains([]Work{"", ScanWork, WorkerWork}, end.Work) || end.Declared() != (end.ID != "") || !end.Declared() && len(end.By) > 0 {
		return errors.New("shows_end needs a known work and the column that names it")
	}
	for _, r := range e.pins() {
		sourced := r.From.Relation != "" && r.From.Column != "" && r.From.Order != ""
		if r.Column == "" || sourced == (r.Example != "") {
			return errors.New("a pinned column needs either a value source with an order or an example")
		}
	}
	if e.Reader != "" && e.Reader != ReaderNone {
		return fmt.Errorf("unknown reader %q", e.Reader)
	}
	if (len(e.Fields) > 0) == (e.Reader != "") {
		return errors.New("state either fields or reader none")
	}
	seen := map[string]bool{}
	for _, f := range e.Fields {
		if f.Field == "" || (f.Column == "") == (f.Drop == "") {
			return fmt.Errorf("field %q needs exactly one of column or drop", f.Field)
		}
		if f.Drop != "" && !slices.Contains(drops, f.Drop) {
			return fmt.Errorf("field %q: unknown drop %q", f.Field, f.Drop)
		}
		if seen[f.Field] {
			return fmt.Errorf("field %q is accounted twice", f.Field)
		}
		seen[f.Field] = true
	}
	if err := e.Watch.validate(); err != nil {
		return err
	}
	e.Write.resolve()
	if err := e.Write.validate(); err != nil {
		return err
	}
	return nil
}

func (e Entry) compiledSubject() string {
	if e.Subject == NoSubject {
		return ""
	}
	return e.Subject
}
