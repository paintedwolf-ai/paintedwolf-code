package recordrelations

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// CodeHostOwned is the typed rejection code emitted when a write names any
// host-owned column.
const CodeHostOwned = "COMMAND_DATABASE_HOST_OWNED"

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

// AllWriteForms lists every form in the write-form catalog.
var AllWriteForms = []WriteFormKind{
	WriteFormInsert,
	WriteFormInsertSelect,
	WriteFormUpdate,
	WriteFormDelete,
}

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
	Shape     ColumnShape     `yaml:"shape,omitempty"`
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

// WriteSpec declares how a relation may be written. It names no profile, role
// list or tool.
type WriteSpec struct {
	Owner   []WriteOwnerRule           `yaml:"owner"`
	Forms   []WriteFormSpec            `yaml:"forms"`
	Columns map[string]WriteColumnSpec `yaml:"columns"`
	Settles SettlePoint                `yaml:"settles"`
	Service string                     `yaml:"service"`
	Effect  EffectClass                `yaml:"effect"`
}

// DefaultWriteKinds returns a fresh set containing the default writable kinds
// when a profile omits record_writes: (session and coordination).
func DefaultWriteKinds() map[Kind]bool {
	return map[Kind]bool{
		SessionKind:      true,
		CoordinationKind: true,
	}
}

// AlwaysHostColumns are authority, identity, state, provenance and reach
// columns that may never be declared agent-writable.
var AlwaysHostColumns = map[string]bool{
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

func (w *WriteSpec) validate() error {
	if w == nil {
		return nil
	}
	if len(w.Owner) == 0 {
		return errors.New("write block requires at least one owner rule")
	}
	seenOwner := map[WriteOwnerScope]bool{}
	for _, rule := range w.Owner {
		if !ValidWriteOwnerScope(rule.Role) {
			return fmt.Errorf("write owner %q is outside run-graph ownership", rule.Role)
		}
		if seenOwner[rule.Role] {
			return fmt.Errorf("write owner %q is declared twice", rule.Role)
		}
		seenOwner[rule.Role] = true
	}
	if len(w.Forms) == 0 {
		return errors.New("write block requires at least one form")
	}
	seenForm := map[string]bool{}
	for _, f := range w.Forms {
		key := f.String()
		if seenForm[key] {
			return fmt.Errorf("write form %q is declared twice", key)
		}
		seenForm[key] = true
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
		if spec.Authority == ColumnAgent && AlwaysHostColumns[col] {
			return fmt.Errorf("authority column %q cannot be agent-writable", col)
		}
	}
	if !slices.Contains(validSettlePoints, w.Settles) {
		return fmt.Errorf("unknown write settle point %q", w.Settles)
	}
	if strings.TrimSpace(w.Service) == "" || !strings.Contains(w.Service, ".") {
		return fmt.Errorf("write service %q must name a qualified host function", w.Service)
	}
	if !slices.Contains(validEffectClasses, w.Effect) {
		return fmt.Errorf("unknown write effect class %q", w.Effect)
	}
	return nil
}

// WriteContext identifies the execution context attempting a records write.
type WriteContext string

const (
	WriteContextForegroundSQLite WriteContext = "foreground_sqlite3"
	WriteContextForegroundPython WriteContext = "foreground_python"
	WriteContextBackgroundJob    WriteContext = "background_job"
	WriteContextSavedView        WriteContext = "saved_view"
	WriteContextWait             WriteContext = "wait"
	WriteContextSubscribe        WriteContext = "subscribe"
	WriteContextTrigger          WriteContext = "trigger"
)

// AllWriteContexts lists every execution context in the authority matrix.
var AllWriteContexts = []WriteContext{
	WriteContextForegroundSQLite,
	WriteContextForegroundPython,
	WriteContextBackgroundJob,
	WriteContextSavedView,
	WriteContextWait,
	WriteContextSubscribe,
	WriteContextTrigger,
}

// AdmitsWrite reports whether ctx is an interactive foreground context that may
// stage record writes.
func (c WriteContext) AdmitsWrite() bool {
	return c == WriteContextForegroundSQLite || c == WriteContextForegroundPython
}

// WriteMode captures the session approval/read-only mode for a statement.
type WriteMode string

const (
	WriteModeNormal   WriteMode = "normal"
	WriteModeAsk      WriteMode = "ask"
	WriteModeReadOnly WriteMode = "read_only"
)

// AllWriteModes lists every session mode in the authority matrix.
var AllWriteModes = []WriteMode{
	WriteModeNormal,
	WriteModeAsk,
	WriteModeReadOnly,
}

// WriteRefusalReason is the closed typed reason why a write statement was refused.
type WriteRefusalReason string

const (
	ReasonReadOnlyRelation  WriteRefusalReason = "read_only_relation"
	ReasonWithheldKind      WriteRefusalReason = "withheld_kind"
	ReasonRoleDenied        WriteRefusalReason = "role_denied"
	ReasonContextNotAllowed WriteRefusalReason = "write_context_not_allowed"
	ReasonReadOnlyMode      WriteRefusalReason = "read_only"
	ReasonFormNotAllowed    WriteRefusalReason = "form_not_allowed"
	ReasonHostOwnedColumn   WriteRefusalReason = "host_owned_column"
	ReasonNotOwnWorker      WriteRefusalReason = "not_own_worker"
	ReasonColumnNotAllowed  WriteRefusalReason = "column_not_allowed"
)

// WriteError is a typed refusal from write authorization.
type WriteError struct {
	Code     string
	Reason   WriteRefusalReason
	Relation Name
	Column   string
	Form     WriteFormKind
	Context  WriteContext
}

func (e *WriteError) Error() string {
	if e.Code != "" && e.Column != "" {
		return fmt.Sprintf("%s: column %s on %s is host-owned", e.Code, e.Column, e.Relation)
	}
	if e.Column != "" {
		return fmt.Sprintf("write to %s.%s refused: %s", e.Relation, e.Column, e.Reason)
	}
	return fmt.Sprintf("write to %s refused: %s", e.Relation, e.Reason)
}

// WriteRequest describes one candidate write statement for authorization.
type WriteRequest struct {
	Form       WriteFormKind
	Columns    []string
	TargetRow  map[string]any
	Context    WriteContext
	Mode       WriteMode
	RoleDenied bool
}

// WriteDecision is the typed outcome of authorizing a write against Reach and
// the relation's WriteSpec.
type WriteDecision struct {
	Allowed   bool
	OwnerRole WriteOwnerScope
	Settles   SettlePoint
	Service   string
	Effect    EffectClass
	Refusal   *WriteError
}

// AuthorizeWrite decides whether this actor may execute req on rel using only
// the actor's pinned Reach, Topology and rel.Write.
func (r Reach) AuthorizeWrite(rel Relation, req WriteRequest) WriteDecision {
	refuse := func(reason WriteRefusalReason, code, col string) WriteDecision {
		return WriteDecision{
			Allowed: false,
			Refusal: &WriteError{
				Code:     code,
				Reason:   reason,
				Relation: rel.Name,
				Column:   col,
				Form:     req.Form,
				Context:  req.Context,
			},
		}
	}
	if !req.Context.AdmitsWrite() {
		return refuse(ReasonContextNotAllowed, "", "")
	}
	if req.Mode == WriteModeAsk || req.Mode == WriteModeReadOnly {
		return refuse(ReasonReadOnlyMode, "", "")
	}
	if rel.Write == nil {
		return refuse(ReasonReadOnlyRelation, "", "")
	}
	if req.RoleDenied {
		return refuse(ReasonRoleDenied, "", "")
	}
	if !r.AllowedWriteKind(rel.Kind) {
		return refuse(ReasonWithheldKind, "", "")
	}
	ownerRule, ok := r.matchWriteOwner(rel.Write.Owner)
	if !ok {
		return refuse(ReasonNotOwnWorker, "", "")
	}
	if !writeFormAdmitted(rel.Write.Forms, req.Form, req.Columns) {
		// Check whether the refusal is actually a host-owned column first so
		// callers get COMMAND_DATABASE_HOST_OWNED whenever a host column is named.
		if col, isHost := firstHostColumn(rel.Write, ownerRule, req.Columns); isHost {
			return refuse(ReasonHostOwnedColumn, CodeHostOwned, col)
		}
		return refuse(ReasonFormNotAllowed, "", "")
	}
	if col, isHost := firstHostColumn(rel.Write, ownerRule, req.Columns); isHost {
		return refuse(ReasonHostOwnedColumn, CodeHostOwned, col)
	}
	for _, col := range req.Columns {
		if slices.Contains(ownerRule.ForbiddenColumns, col) {
			return refuse(ReasonColumnNotAllowed, "", col)
		}
		if _, known := rel.Write.Columns[col]; !known {
			return refuse(ReasonColumnNotAllowed, "", col)
		}
	}
	if req.Form == WriteFormInsert || req.Form == WriteFormInsertSelect {
		for _, reqCol := range ownerRule.RequiredColumns {
			if !slices.Contains(req.Columns, reqCol) {
				return refuse(ReasonColumnNotAllowed, "", reqCol)
			}
		}
	}
	if !r.Topology.ownsWriteTarget(ownerRule.Role, req.TargetRow) {
		return refuse(ReasonNotOwnWorker, "", "")
	}
	return WriteDecision{
		Allowed:   true,
		OwnerRole: ownerRule.Role,
		Settles:   rel.Write.Settles,
		Service:   rel.Write.Service,
		Effect:    rel.Write.Effect,
	}
}

func (r Reach) matchWriteOwner(rules []WriteOwnerRule) (WriteOwnerRule, bool) {
	top := r.Topology
	for _, rule := range rules {
		switch rule.Role {
		case OwnerWorkerLeg:
			if top.IsWorker && top.WorkerID != "" && top.LegID != "" && top.SessionID != "" {
				return rule, true
			}
		case OwnerCoordinatorWorkers:
			if !top.IsWorker && top.SessionID != "" {
				return rule, true
			}
		case OwnerCoordinatorSession:
			if !top.IsWorker && top.SessionID != "" {
				return rule, true
			}
		case OwnerSelfSession:
			if top.SessionID != "" {
				return rule, true
			}
		}
	}
	return WriteOwnerRule{}, false
}

func writeFormAdmitted(forms []WriteFormSpec, form WriteFormKind, cols []string) bool {
	for _, spec := range forms {
		if spec.Kind != form {
			continue
		}
		if form != WriteFormUpdate {
			return true
		}
		if len(cols) == 0 {
			return false
		}
		allAllowed := true
		for _, col := range cols {
			if !slices.Contains(spec.Columns, col) {
				allAllowed = false
				break
			}
		}
		if allAllowed {
			return true
		}
	}
	return false
}

func firstHostColumn(w *WriteSpec, owner WriteOwnerRule, cols []string) (string, bool) {
	for _, col := range cols {
		if slices.Contains(owner.HostColumns, col) {
			return col, true
		}
		if spec, ok := w.Columns[col]; ok && spec.Authority == ColumnHost {
			return col, true
		}
	}
	return "", false
}

func rowString(row map[string]any, key string) string {
	if row == nil {
		return ""
	}
	v, ok := row[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

// ownsWriteTarget verifies that targetRow belongs to this principal under role.
// A worker's task/worker_id, leg_id and session_id are checked as one bound
// tuple so a swapped sibling is always refused. Runner/sandbox identity is
// never consulted.
func (top Topology) ownsWriteTarget(role WriteOwnerScope, targetRow map[string]any) bool {
	if len(targetRow) == 0 {
		return true
	}
	sid := rowString(targetRow, "session_id")
	wid := rowString(targetRow, "worker_id")
	lid := rowString(targetRow, "leg_id")

	switch role {
	case OwnerWorkerLeg:
		if !top.IsWorker || top.SessionID == "" || top.WorkerID == "" || top.LegID == "" {
			return false
		}
		if sid != "" && sid != top.SessionID {
			return false
		}
		if wid != "" && wid != top.WorkerID {
			return false
		}
		if lid != "" && lid != top.LegID {
			return false
		}
		return true
	case OwnerCoordinatorWorkers:
		if top.IsWorker || top.SessionID == "" {
			return false
		}
		if wid == "" {
			return false
		}
		if sid != "" {
			return top.ownsSessionWorkerPair(sid, wid)
		}
		return top.ownsWorker(wid)
	case OwnerCoordinatorSession:
		if top.IsWorker || top.SessionID == "" {
			return false
		}
		if sid != "" && sid != top.SessionID {
			return false
		}
		if wid != "" {
			return false
		}
		return true
	case OwnerSelfSession:
		if top.SessionID == "" {
			return false
		}
		if sid != "" && sid != top.SessionID {
			return false
		}
		if top.IsWorker {
			if wid != "" && wid != top.WorkerID {
				return false
			}
			if lid != "" && lid != top.LegID {
				return false
			}
		}
		return true
	default:
		return false
	}
}
