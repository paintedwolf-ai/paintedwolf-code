package recordrelations

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// WriteOwnerScope names the run-graph ownership rule for a writable relation.
// Ownership derives solely from Topology, never from runner or sandbox identity.
type WriteOwnerScope string

const (
	OwnerWorkerLeg          WriteOwnerScope = "worker_leg"
	OwnerCoordinatorWorkers WriteOwnerScope = "coordinator_workers"
	OwnerCoordinatorSession WriteOwnerScope = "coordinator_session"
	OwnerSelfSession        WriteOwnerScope = "self_session"
)

var validWriteOwnerScopes = []WriteOwnerScope{
	OwnerWorkerLeg,
	OwnerCoordinatorWorkers,
	OwnerCoordinatorSession,
	OwnerSelfSession,
}

// ValidWriteOwnerScope reports whether s is one of the closed ownership rules.
func ValidWriteOwnerScope(s WriteOwnerScope) bool {
	return slices.Contains(validWriteOwnerScopes, s)
}

// WriteOwnerRule declares one owner role that may write rows of a relation and
// any role-specific column constraints.
type WriteOwnerRule struct {
	Role             WriteOwnerScope `yaml:"role"`
	RequiredColumns  []string        `yaml:"required_columns,omitempty"`
	HostColumns      []string        `yaml:"host_columns,omitempty"`
	ForbiddenColumns []string        `yaml:"forbidden_columns,omitempty"`
}

// WriteFormKind is one form in the closed write-form catalog.
type WriteFormKind string

const (
	WriteFormInsert       WriteFormKind = "insert"
	WriteFormInsertSelect WriteFormKind = "insert_select"
	WriteFormUpdate       WriteFormKind = "update"
	WriteFormDelete       WriteFormKind = "delete"
)

// WriteFormSpec is one admitted write form on a relation. For WriteFormUpdate,
// Columns lists the exact agent-writable columns that may be updated.
type WriteFormSpec struct {
	Kind    WriteFormKind
	Columns []string
}

// String renders the canonical form token (for example "insert" or "update(stop)").
func (f WriteFormSpec) String() string {
	if f.Kind == WriteFormUpdate {
		return "update(" + strings.Join(f.Columns, ",") + ")"
	}
	return string(f.Kind)
}

// ParseWriteForm parses a canonical write-form string.
func ParseWriteForm(raw string) (WriteFormSpec, error) {
	s := strings.TrimSpace(raw)
	switch s {
	case string(WriteFormInsert):
		return WriteFormSpec{Kind: WriteFormInsert}, nil
	case string(WriteFormInsertSelect):
		return WriteFormSpec{Kind: WriteFormInsertSelect}, nil
	case string(WriteFormDelete):
		return WriteFormSpec{Kind: WriteFormDelete}, nil
	}
	if strings.HasPrefix(s, "update(") && strings.HasSuffix(s, ")") {
		inner := strings.TrimSpace(s[len("update(") : len(s)-1])
		if inner == "" {
			return WriteFormSpec{}, fmt.Errorf("update form requires at least one column")
		}
		parts := strings.Split(inner, ",")
		cols := make([]string, 0, len(parts))
		seen := map[string]bool{}
		for _, part := range parts {
			col := strings.TrimSpace(part)
			if col == "" {
				return WriteFormSpec{}, fmt.Errorf("update form %q contains an empty column", raw)
			}
			if seen[col] {
				return WriteFormSpec{}, fmt.Errorf("update form %q repeats column %q", raw, col)
			}
			seen[col] = true
			cols = append(cols, col)
		}
		return WriteFormSpec{Kind: WriteFormUpdate, Columns: cols}, nil
	}
	return WriteFormSpec{}, fmt.Errorf("unknown write form %q", raw)
}

// UnmarshalYAML decodes a write form string such as "insert" or "update(stop)".
func (f *WriteFormSpec) UnmarshalYAML(node *yaml.Node) error {
	var raw string
	if err := node.Decode(&raw); err != nil {
		return err
	}
	parsed, err := ParseWriteForm(raw)
	if err != nil {
		return err
	}
	*f = parsed
	return nil
}

// ColumnAuthority marks whether a column is agent-writable or host-owned.
type ColumnAuthority string

const (
	ColumnAgent ColumnAuthority = "agent"
	ColumnHost  ColumnAuthority = "host"
)

// ColumnShape is the semantic wire/storage shape of an agent-written column.
type ColumnShape string

const (
	ShapeText    ColumnShape = "text"
	ShapeInteger ColumnShape = "integer"
	ShapeJSON    ColumnShape = "json"
)

var validColumnShapes = []ColumnShape{ShapeText, ShapeInteger, ShapeJSON}

// WriteColumnSpec declares one column's authority and optional semantic shape.
type WriteColumnSpec struct {
	Authority ColumnAuthority `yaml:"authority"`
	// Shape is checked when the catalog is generated: one column name has one
	// shape in every relation.
	Shape ColumnShape `yaml:"shape,omitempty" archlint:"unread"`
	// References names the existing row that a value of this column stands for.
	// The value is refused unless the actor can read that row.
	References *ColumnReference `yaml:"references,omitempty"`
	// Values closes the column to these texts. A write of any other fails as a
	// CHECK constraint does.
	Values []string `yaml:"values,omitempty"`
}

// Lists reports whether value is one of the column's declared values.
func (c WriteColumnSpec) Lists(value any) bool {
	text, ok := value.(string)
	return ok && slices.Contains(c.Values, text)
}

// KeepsText reports whether some value of the column can carry text that a
// command has read.
func (c WriteColumnSpec) KeepsText() bool {
	return c.Authority != ColumnAgent || c.References == nil && len(c.Values) == 0 && c.Shape != ShapeInteger
}

// ColumnReference is a column of a relation in the same database.
type ColumnReference struct {
	Relation Name   `yaml:"relation"`
	Column   string `yaml:"column"`
}

// UnmarshalYAML accepts either a scalar ("agent" | "host") or a mapping
// ({authority: agent, shape: json}).
func (c *WriteColumnSpec) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		var auth string
		if err := node.Decode(&auth); err != nil {
			return err
		}
		c.Authority = ColumnAuthority(strings.TrimSpace(auth))
		c.Shape = ""
		return nil
	}
	type plain WriteColumnSpec
	var p plain
	if err := node.Decode(&p); err != nil {
		return err
	}
	*c = WriteColumnSpec(p)
	return nil
}

// SettlePoint declares when an admitted request row takes effect.
type SettlePoint string

const (
	SettleCommit        SettlePoint = "commit"
	SettleInvocationEnd SettlePoint = "invocation_end"
)

var validSettlePoints = []SettlePoint{SettleCommit, SettleInvocationEnd}

// EffectClass classifies the side-effect boundary of a write service.
type EffectClass string

const (
	EffectHostState  EffectClass = "host_state"
	EffectWorkspace  EffectClass = "workspace"
	EffectEgress     EffectClass = "egress"
	EffectCredential EffectClass = "credential"
)

var validEffectClasses = []EffectClass{
	EffectHostState,
	EffectWorkspace,
	EffectEgress,
	EffectCredential,
}

// AskRule says what an operation admits while the session may only read.
type AskRule string

const (
	// AskNone admits nothing.
	AskNone AskRule = ""
	// AskReadScope admits a row that the service proves read-only when it
	// prepares the request.
	AskReadScope AskRule = "read_scope"
	// AskAllowed admits every row, because the operation starts no work and
	// changes nothing outside the session's own records.
	AskAllowed AskRule = "allowed"
)

var validAskRules = []AskRule{AskNone, AskReadScope, AskAllowed}

// WriteDiscriminator selects between operations on the same relation and form
// by a closed set of typed string values on an agent column (for example
// secret vs ordinary user questions). Without values of its own it stands for
// every value of its column.
type WriteDiscriminator struct {
	Column string   `yaml:"column"`
	Values []string `yaml:"values,omitempty"`
	// Omitted also selects the operation for a row without a value there.
	Omitted bool `yaml:"omitted,omitempty"`
}

// WriteOperation is one typed operation variant in a relation's write block.
// Authorization and dispatch are generated from the same declaration.
type WriteOperation struct {
	ID            string              `yaml:"id"`
	Owner         []WriteOwnerRule    `yaml:"owner"`
	Forms         []WriteFormSpec     `yaml:"forms"`
	Discriminator *WriteDiscriminator `yaml:"discriminator,omitempty"`
	Settles       SettlePoint         `yaml:"settles"`
	Turn          api.TurnEffectKind  `yaml:"turn,omitempty"`
	Service       string              `yaml:"service"`
	Effect        EffectClass         `yaml:"effect"`
	Ask           AskRule             `yaml:"ask,omitempty"`
	StableKey     []string            `yaml:"stable_key,omitempty"`
	IDColumn      string              `yaml:"id_column,omitempty"`
	// KeyAtCommit marks an insert whose row may turn out to be an existing one, so
	// its host key is known, and RETURNING gives it, only once it has applied.
	KeyAtCommit bool           `yaml:"key_at_commit,omitempty"`
	Defaults    map[string]any `yaml:"defaults,omitempty"`
	// HostDefaults names NOT NULL agent columns that the service defaults when
	// omitted on insert. Omitted columns arrive as nil so the service alone owns
	// their defaults; an explicit NULL is still refused.
	HostDefaults []string `yaml:"host_defaults,omitempty"`
	// PermanentRows and ImmutableRows say why the operation has no delete and
	// no update form.
	PermanentRows      bool `yaml:"permanent_rows,omitempty"`
	ImmutableRows      bool `yaml:"immutable_rows,omitempty"`
	ReadBackStagedOnly bool `yaml:"read_back_staged_only,omitempty"`
	OpensNewRound      bool `yaml:"opens_new_round,omitempty"`
	// Alone keeps every other change out of the row's transaction: its effect
	// lies outside the database, where a refusal of another row cannot undo it.
	Alone bool `yaml:"alone,omitempty"`
	// Facts are what rules of a workflow, a posture or a project can be about.
	// Every operation states them, if only as an empty list.
	Facts []OperationFact `yaml:"facts"`
	// Label names a step that asked for one row, where the approval has no title.
	Label string `yaml:"label,omitempty"`
	// Several names a step that asked for more than one row.
	Several string `yaml:"several,omitempty"`
	// Chat is what shows the row in the chat.
	Chat ChatItem `yaml:"chat"`
	// Approval is what the gate and the card know the operation as.
	Approval RowApproval `yaml:"approval"`
	// ReleasedTools declares the proven shipped/retiring tool names whose
	// write permission this catalog operation supersedes, and whose rules hold
	// for it. Overlay translation joins released selectors directly to these
	// validated operation IDs. The first is the tool whose call one row stands for.
	ReleasedTools []string `yaml:"released_tools,omitempty"`
	// ReleasedCalls describes how a call of a released tool is written as the
	// operation, where its arguments are not the inserted columns.
	ReleasedCalls map[string]ReleasedCall `yaml:"released_calls,omitempty"`
}

// Request completes r, a row of the relation, with what the operation declares.
func (op WriteOperation) Request(relation Name, r WriteRequest) WriteRequest {
	r.Relation, r.Operation = relation, op.ID
	r.Service, r.Settles, r.Turn, r.Effect = op.Service, op.Settles, op.Turn, op.Effect
	return r
}

func (op WriteOperation) inserts() bool {
	return slices.ContainsFunc(op.Forms, func(f WriteFormSpec) bool {
		return f.Kind == WriteFormInsert || f.Kind == WriteFormInsertSelect
	})
}

// WriteSpec declares how a relation may be written. It names no profile, role
// list or tool. Each writable relation declares column ownership and one or
// more non-overlapping typed operation variants.
type WriteSpec struct {
	Columns map[string]WriteColumnSpec `yaml:"columns"`
	// OwnRows marks a relation whose reader returns only rows of the reading
	// session, so a change to a row needs no identity in the row itself.
	OwnRows bool `yaml:"own_rows,omitempty"`
	// JobColumn names the host column that holds the job a row belongs to, on a
	// relation whose reader also shows the rows of other workers. A worker
	// changes the rows of its running job and no others.
	JobColumn string `yaml:"job_column,omitempty"`
	// OutcomeNotices maps committed RowResult.Outcome values to the notice
	// written to the command output.
	// {other} stands for what else the outcome names, such as the row of
	// somebody else that caused it. Without that, such a notice is not written.
	OutcomeNotices map[string]string `yaml:"outcome_notices,omitempty"`
	// Label names a step that did several of the operations.
	Label      string           `yaml:"label,omitempty"`
	Operations []WriteOperation `yaml:"operations"`
}

// SettlesAfterCommand reports whether every write operation on w runs after the
// command has ended rather than during the statement commit.
func (w *WriteSpec) SettlesAfterCommand() bool {
	if w == nil || len(w.Operations) == 0 {
		return false
	}
	for _, op := range w.Operations {
		if op.Settles != SettleInvocationEnd {
			return false
		}
	}
	return true
}

// OutcomeNotice returns the caller-facing notice for a committed row outcome,
// or empty when that outcome needs no extra note. other is the row that its
// {other} names.
func (w *WriteSpec) OutcomeNotice(outcome, other string) string {
	if w == nil || outcome == "" {
		return ""
	}
	notice := w.OutcomeNotices[outcome]
	if notice == "" {
		return ""
	}
	if other == "" && strings.Contains(notice, "{other}") {
		return ""
	}
	text := strings.ReplaceAll(notice, "{other}", other)
	if w.SettlesAfterCommand() && AfterCommand.Outcome != "" {
		text = strings.ReplaceAll(AfterCommand.Outcome, "{notice}", text)
	}
	return text
}

// IsRowidAlias reports whether col is one of SQLite's built-in rowid aliases.
func IsRowidAlias(col string) bool {
	switch asciiFold(col) {
	case "rowid", "oid", "_rowid_":
		return true
	default:
		return false
	}
}

// IsHostColumn reports whether col is host-owned on this relation (including
// SQLite rowid aliases).
func (w *WriteSpec) IsHostColumn(col string) bool {
	if IsRowidAlias(col) {
		return true
	}
	if w == nil {
		return false
	}
	spec, ok := w.Columns[asciiFold(col)]
	return ok && spec.Authority == ColumnHost
}

// HostColumns returns the sorted list of host-owned column names for w.
func (w *WriteSpec) HostColumns() []string {
	if w == nil {
		return nil
	}
	var out []string
	for col, spec := range w.Columns {
		if spec.Authority == ColumnHost {
			out = append(out, col)
		}
	}
	sort.Strings(out)
	return out
}

// asciiFold folds an identifier as SQLite does, which leaves other letters alone.
func asciiFold(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

// StableKey returns the columns that identify a row across reads. Every
// operation on a relation declares the same ones.
func (w *WriteSpec) StableKey() []string {
	if w == nil || len(w.Operations) == 0 {
		return nil
	}
	return w.Operations[0].StableKey
}

// ReadsBackStagedOnly reports whether a read shows only the rows the open
// transaction staged.
func (w *WriteSpec) ReadsBackStagedOnly() bool {
	return w != nil && slices.ContainsFunc(w.Operations, func(op WriteOperation) bool { return op.ReadBackStagedOnly })
}

// OperationByID returns the typed operation with id, if declared on w.
func (w *WriteSpec) OperationByID(id string) (WriteOperation, bool) {
	if w == nil {
		return WriteOperation{}, false
	}
	for _, op := range w.Operations {
		if op.ID == id {
			return op, true
		}
	}
	return WriteOperation{}, false
}

// OperationOf returns the declaration that r was admitted by. A nil relations
// stands for the compiled catalog.
func OperationOf(relations []Relation, r WriteRequest) (*WriteSpec, WriteOperation, bool) {
	if relations == nil {
		relations = compiled
	}
	for _, relation := range relations {
		if relation.Name == r.Relation {
			op, ok := relation.Write.OperationByID(r.Operation)
			return relation.Write, op, ok
		}
	}
	return nil, WriteOperation{}, false
}

// ResolveReleasedToolOperations validates every WriteOperation.ReleasedTools
// member against the frozen released tool inventory and resolves both
// ReleasedTools and retirement metadata into one authoritative mapping from
// released tool name to validated catalog operation IDs. Unknown released tool
// names, unknown permission operation IDs, and conflicting mappings fail
// closed; intentional multi-operation successors are preserved.
func ResolveReleasedToolOperations(
	relations []Relation,
	inventory []string,
	retiredLookup func(string) (toolcontract.Retirement, bool),
) (map[string][]string, error) {
	if len(inventory) == 0 {
		inventory = toolcontract.ReleasedV102ToolInventory()
	}
	if retiredLookup == nil {
		retiredLookup = toolcontract.Retired
	}
	inInventory := make(map[string]bool, len(inventory))
	for _, name := range inventory {
		inInventory[name] = true
	}

	validOps := map[string]bool{}
	direct := map[string][]string{}
	for _, rel := range relations {
		if rel.Write == nil {
			continue
		}
		for _, op := range rel.Write.Operations {
			validOps[op.ID] = true
			for _, rawTool := range op.ReleasedTools {
				tool := strings.TrimSpace(rawTool)
				if tool == "" || !inInventory[tool] {
					return nil, fmt.Errorf("record relation %s operation %s: released_tools entry %q is not in the frozen released tool inventory", rel.Name, op.ID, rawTool)
				}
				if !slices.Contains(direct[tool], op.ID) {
					direct[tool] = append(direct[tool], op.ID)
				}
			}
		}
	}
	for tool := range direct {
		sort.Strings(direct[tool])
	}

	toolToOps := make(map[string][]string, len(direct))
	for _, name := range inventory {
		directOps := direct[name]
		ret, retired := retiredLookup(name)
		if !retired {
			if len(directOps) > 0 {
				toolToOps[name] = slices.Clone(directOps)
			}
			continue
		}

		var retOps []string
		hasExplicitPermOps := len(ret.PermissionOperations) > 0
		if hasExplicitPermOps {
			for _, opID := range ret.PermissionOperations {
				if !validOps[opID] {
					return nil, fmt.Errorf("released tool %q declares unknown permission operation %q", name, opID)
				}
				if !slices.Contains(retOps, opID) {
					retOps = append(retOps, opID)
				}
			}
			sort.Strings(retOps)
		} else if ret.ContentContract == "" {
			for _, succ := range ret.Successors {
				for _, opID := range direct[succ] {
					if !slices.Contains(retOps, opID) {
						retOps = append(retOps, opID)
					}
				}
			}
			sort.Strings(retOps)
		}

		// Reject conflicting declarations when both ReleasedTools and retirement
		// metadata declare operation mappings for the same released tool.
		if len(directOps) > 0 && (hasExplicitPermOps || len(retOps) > 0) && !slices.Equal(directOps, retOps) {
			return nil, fmt.Errorf("released tool %q has conflicting operation mappings: catalog released_tools=%v vs retirement=%v", name, directOps, retOps)
		}
		switch {
		case len(retOps) > 0:
			toolToOps[name] = retOps
		case len(directOps) > 0:
			toolToOps[name] = slices.Clone(directOps)
		}
	}
	return toolToOps, nil
}

// alwaysHostColumns are authority, identity, state, provenance and reach
// columns that may never be declared agent-writable.
var alwaysHostColumns = map[string]bool{
	"session_id":        true,
	"root_session_id":   true,
	"parent_session_id": true,
	"leg_id":            true,
	"round":             true,
	"seq":               true,
	"created_at":        true,
	"started_at":        true,
	"ended_at":          true,
	"settled":           true,
	"settled_at":        true,
	"state":             true,
	"outcome":           true,
	"overlay_id":        true,
	"result_handle":     true,
	"finding_id":        true,
	"held_id":           true,
	"from_actor":        true,
	"read_at":           true,
	"read_state":        true,
	"reply_state":       true,
	"unread":            true,
	"opened_round":      true,
	"unread_messages":   true,
	"replies_waiting":   true,
}

// rowIdentityColumns are the always-host columns whose value names a row. An
// agent may write one where it is declared as a reference to an existing row,
// because it then chooses a row and mints no identity.
var rowIdentityColumns = map[string]bool{
	"overlay_id":    true,
	"result_handle": true,
	"finding_id":    true,
	"held_id":       true,
}

// opens reports whether the declaration lets an agent write an always-host
// column: a reference to an existing row, or a state whose values are closed.
func (c WriteColumnSpec) opens(col string) bool {
	return c.References != nil && rowIdentityColumns[col] || col == "state" && len(c.Values) > 0
}

// resolve gives a discriminator without values those of its column.
func (w *WriteSpec) resolve() {
	if w == nil {
		return
	}
	for _, op := range w.Operations {
		if d := op.Discriminator; d != nil && len(d.Values) == 0 {
			d.Values = slices.Clone(w.Columns[d.Column].Values)
		}
	}
}

func (w *WriteSpec) validate() error {
	if w == nil {
		return nil
	}
	if len(w.Columns) == 0 {
		return errors.New("write block requires column ownership declarations")
	}
	for col, spec := range w.Columns {
		if spec.Authority != ColumnAgent && spec.Authority != ColumnHost {
			return fmt.Errorf("write column %q has unknown authority %q", col, spec.Authority)
		}
		if spec.Shape != "" && !slices.Contains(validColumnShapes, spec.Shape) {
			return fmt.Errorf("write column %q has unknown shape %q", col, spec.Shape)
		}
		if ref := spec.References; ref != nil && (spec.Authority != ColumnAgent || ref.Relation == "" || ref.Column == "") {
			return fmt.Errorf("write column %q needs agent authority, a relation and a column to be a reference", col)
		}
		if len(spec.Values) > 0 && (spec.Authority != ColumnAgent || slices.Contains(spec.Values, "")) {
			return fmt.Errorf("write column %q needs agent authority and named values to be closed", col)
		}
		if spec.Authority == ColumnAgent && alwaysHostColumns[col] && !spec.opens(col) {
			return fmt.Errorf("authority column %q cannot be agent-writable", col)
		}
	}
	if len(w.Operations) == 0 {
		return errors.New("write block requires at least one typed operation")
	}
	if err := w.validateJobColumn(); err != nil {
		return err
	}
	for outcome, notice := range w.OutcomeNotices {
		if strings.TrimSpace(outcome) == "" {
			return errors.New("outcome notice requires a non-empty outcome name")
		}
		if strings.TrimSpace(notice) == "" {
			return fmt.Errorf("outcome notice %q requires a non-empty message", outcome)
		}
	}
	if len(w.Operations) > 1 && strings.TrimSpace(w.Label) == "" {
		return errors.New("write block with several operations requires a label for a mix of them")
	}
	seenID := map[string]bool{}
	for i := range w.Operations {
		op := &w.Operations[i]
		if err := validateWriteOperation(op, w.Columns); err != nil {
			return err
		}
		if err := op.validateLabels(); err != nil {
			return err
		}
		if err := op.validateReleasedCalls(w); err != nil {
			return err
		}
		if seenID[op.ID] {
			return fmt.Errorf("write operation %q is declared twice", op.ID)
		}
		seenID[op.ID] = true
		if !slices.Equal(op.StableKey, w.Operations[0].StableKey) {
			return fmt.Errorf("write operations %q and %q declare different stable keys", w.Operations[0].ID, op.ID)
		}
	}
	return validateNonOverlappingOperations(w.Operations)
}

func (w *WriteSpec) validateJobColumn() error {
	if w.JobColumn == "" {
		return nil
	}
	if w.Columns[w.JobColumn].Authority != ColumnHost {
		return fmt.Errorf("job column %q must be a declared host column", w.JobColumn)
	}
	if w.OwnRows {
		return fmt.Errorf("job column %q on a relation that shows only own rows", w.JobColumn)
	}
	for _, op := range w.Operations {
		for _, rule := range op.Owner {
			if rule.Role != OwnerWorkerLeg {
				return fmt.Errorf("write operation %q admits %s on rows that belong to a job", op.ID, rule.Role)
			}
		}
	}
	return nil
}

func validateWriteOperation(op *WriteOperation, cols map[string]WriteColumnSpec) error {
	if strings.TrimSpace(op.ID) == "" {
		return errors.New("write operation requires a non-empty id")
	}
	if len(op.Owner) == 0 {
		return fmt.Errorf("write operation %q requires at least one owner rule", op.ID)
	}
	seenOwner := map[WriteOwnerScope]bool{}
	for _, rule := range op.Owner {
		if !ValidWriteOwnerScope(rule.Role) {
			return fmt.Errorf("write operation %q owner %q is outside run-graph ownership", op.ID, rule.Role)
		}
		if seenOwner[rule.Role] {
			return fmt.Errorf("write operation %q declares owner %q twice", op.ID, rule.Role)
		}
		seenOwner[rule.Role] = true
	}
	if len(op.Forms) == 0 {
		return fmt.Errorf("write operation %q requires at least one form", op.ID)
	}
	seenForm := map[string]bool{}
	for _, f := range op.Forms {
		key := f.String()
		if seenForm[key] {
			return fmt.Errorf("write operation %q declares form %q twice", op.ID, key)
		}
		seenForm[key] = true
		if op.PermanentRows && f.Kind == WriteFormDelete || op.ImmutableRows && f.Kind == WriteFormUpdate {
			return fmt.Errorf("write operation %q admits %s on rows it declares unchangeable", op.ID, key)
		}
	}
	if op.Discriminator != nil {
		col := strings.TrimSpace(op.Discriminator.Column)
		spec, ok := cols[col]
		if !ok || spec.Authority != ColumnAgent {
			return fmt.Errorf("write operation %q discriminator column %q must be a declared agent column", op.ID, col)
		}
		if len(op.Discriminator.Values) == 0 {
			return fmt.Errorf("write operation %q discriminator %q requires at least one value", op.ID, col)
		}
		seenVal := map[string]bool{}
		for _, v := range op.Discriminator.Values {
			if strings.TrimSpace(v) == "" {
				return fmt.Errorf("write operation %q discriminator %q contains an empty value", op.ID, col)
			}
			if seenVal[v] {
				return fmt.Errorf("write operation %q discriminator %q repeats value %q", op.ID, col, v)
			}
			seenVal[v] = true
			if len(spec.Values) > 0 && !slices.Contains(spec.Values, v) {
				return fmt.Errorf("write operation %q discriminator %q names %q, which the column does not take", op.ID, col, v)
			}
		}
	}
	if !slices.Contains(validSettlePoints, op.Settles) {
		return fmt.Errorf("write operation %q has unknown settle point %q", op.ID, op.Settles)
	}
	if op.Turn != "" && !slices.Contains(api.AllTurnEffectKindValues(), op.Turn) {
		return fmt.Errorf("write operation %q has unknown turn rule %q", op.ID, op.Turn)
	}
	if op.Turn != "" && op.Settles != SettleInvocationEnd {
		return fmt.Errorf("write operation %q has turn rule %q and must settle at %s", op.ID, op.Turn, SettleInvocationEnd)
	}
	if strings.TrimSpace(op.Service) == "" || !strings.Contains(op.Service, ".") {
		return fmt.Errorf("write operation %q service %q must name a qualified host function", op.ID, op.Service)
	}
	if !slices.Contains(validEffectClasses, op.Effect) {
		return fmt.Errorf("write operation %q has unknown effect class %q", op.ID, op.Effect)
	}
	if !slices.Contains(validAskRules, op.Ask) {
		return fmt.Errorf("write operation %q has unknown ask rule %q", op.ID, op.Ask)
	}
	if op.IDColumn != "" {
		spec, ok := cols[op.IDColumn]
		if !ok || spec.Authority != ColumnHost {
			return fmt.Errorf("write operation %q id_column %q must be a declared host column", op.ID, op.IDColumn)
		}
	}
	if known := op.IDColumn != "" || !op.inserts() || !slices.ContainsFunc(op.StableKey, func(col string) bool {
		return cols[col].Authority == ColumnHost
	}); known == op.KeyAtCommit {
		return fmt.Errorf("write operation %q needs exactly one of id_column and key_at_commit for a key the host gives", op.ID)
	}
	for _, col := range op.StableKey {
		if _, ok := cols[col]; !ok {
			return fmt.Errorf("write operation %q stable_key names undeclared column %q", op.ID, col)
		}
	}
	for col, value := range op.Defaults {
		if _, ok := cols[col]; !ok {
			return fmt.Errorf("write operation %q defaults names undeclared column %q", op.ID, col)
		}
		switch v := value.(type) {
		case string, int64:
		case int:
			op.Defaults[col] = int64(v)
		default:
			return fmt.Errorf("write operation %q default for %q is neither text nor an integer", op.ID, col)
		}
	}
	seenHostDefaults := make(map[string]bool, len(op.HostDefaults))
	for _, col := range op.HostDefaults {
		spec, ok := cols[col]
		if !ok {
			return fmt.Errorf("write operation %q host_defaults names undeclared column %q", op.ID, col)
		}
		if spec.Authority != ColumnAgent {
			return fmt.Errorf("write operation %q host_defaults column %q must be an agent column", op.ID, col)
		}
		if seenHostDefaults[col] {
			return fmt.Errorf("write operation %q host_defaults repeats column %q", op.ID, col)
		}
		seenHostDefaults[col] = true
		if _, hasLiteral := op.Defaults[col]; hasLiteral {
			return fmt.Errorf("write operation %q column %q cannot appear in both defaults and host_defaults", op.ID, col)
		}
	}
	if err := op.validateFacts(cols); err != nil {
		return fmt.Errorf("write operation %q: %w", op.ID, err)
	}
	if err := op.Approval.validate(op.Effect, cols); err != nil {
		return fmt.Errorf("write operation %q: %w", op.ID, err)
	}
	return nil
}

// validateNonOverlappingOperations rejects any pair of operations on the same
// relation that could match the same (form, changed columns, discriminator).
func validateNonOverlappingOperations(ops []WriteOperation) error {
	for i := range ops {
		for j := i + 1; j < len(ops); j++ {
			a, b := ops[i], ops[j]
			if !operationsFormOverlap(a.Forms, b.Forms) {
				continue
			}
			if discriminatorsDisjoint(a.Discriminator, b.Discriminator) {
				continue
			}
			return fmt.Errorf("write operations %q and %q overlap on form/columns without disjoint discriminators", a.ID, b.ID)
		}
	}
	return nil
}

func operationsFormOverlap(a, b []WriteFormSpec) bool {
	for _, fa := range a {
		for _, fb := range b {
			if fa.Kind != fb.Kind {
				continue
			}
			if fa.Kind != WriteFormUpdate {
				return true
			}
			for _, col := range fa.Columns {
				if slices.Contains(fb.Columns, col) {
					return true
				}
			}
		}
	}
	return false
}

func discriminatorsDisjoint(a, b *WriteDiscriminator) bool {
	if a == nil || b == nil {
		return false
	}
	if a.Column != b.Column || a.Omitted && b.Omitted {
		return false
	}
	for _, va := range a.Values {
		if slices.Contains(b.Values, va) {
			return false
		}
	}
	return true
}
